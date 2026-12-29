package swag

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const approvalTTL = 30 * time.Minute

var (
	approvalActionRe = regexp.MustCompile(`^[a-z0-9][a-z0-9:._-]{1,80}$`)
	approvalSHA256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// approvalToken binds a human quick-reply confirmation in Swag chat to a single
// one-time outbound plugin action (e.g. plugin:feishu-user-sender:reply).
type approvalToken struct {
	preview       *approvalPreview
	Token         string
	EntryID       string
	Action        string
	Target        string
	PayloadSHA256 string
	ApproveOption string
	Status        string // pending | active | consumed | revoked
	CreatedAt     time.Time
	ActivatedAt   time.Time
	ConsumedAt    time.Time
	ExpiresAt     time.Time
}

type approvalScope struct {
	Action        string `json:"approval_action"`
	Target        string `json:"approval_target"`
	PayloadSHA256 string `json:"approval_sha256"`
	ApproveOption string `json:"approve_option"`
	Body          string `json:"approval_body,omitempty"`
	peer          *approvalPreview
	inText        bool
}

type approvalStore struct {
	loaded       bool
	byTok        map[string]*approvalToken
	byEnt        map[string]*approvalToken
	chatMintUses map[string]int
}

func (sp *Super) ensureApprovalsLocked() *approvalStore {
	if sp.approvals == nil {
		sp.approvals = &approvalStore{
			byTok:        map[string]*approvalToken{},
			byEnt:        map[string]*approvalToken{},
			chatMintUses: map[string]int{},
		}
	}
	if sp.approvals.chatMintUses == nil {
		sp.approvals.chatMintUses = map[string]int{}
	}
	if sp.approvals.loaded {
		return sp.approvals
	}
	sp.approvals.loaded = true
	if sp.db == nil {
		return sp.approvals
	}
	_, _ = sp.db.Exec(`CREATE TABLE IF NOT EXISTS approval_tokens (
		token TEXT PRIMARY KEY,
		entry_id TEXT NOT NULL,
		action TEXT NOT NULL,
		target TEXT NOT NULL,
		payload_sha256 TEXT NOT NULL,
		approve_option TEXT NOT NULL,
		status TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		activated_at INTEGER NOT NULL,
		consumed_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		preview TEXT
	)`)
	var previewColumn int
	if err := sp.db.QueryRow(`SELECT count(*) FROM pragma_table_info('approval_tokens') WHERE name='preview'`).Scan(&previewColumn); err == nil && previewColumn == 0 {
		if _, err := sp.db.Exec(`ALTER TABLE approval_tokens ADD COLUMN preview TEXT`); err != nil {
			sp.approvals.loaded = false
			return sp.approvals
		}
	}
	now := time.Now()
	_, _ = sp.db.Exec(`UPDATE approval_tokens SET preview=NULL WHERE preview IS NOT NULL AND expires_at <= ?`, now.Unix())
	rows, err := sp.db.Query(`SELECT token, entry_id, action, target, payload_sha256, approve_option, status, created_at, activated_at, consumed_at, expires_at, coalesce(preview,'') FROM approval_tokens`)
	if err != nil {
		return sp.approvals
	}
	defer rows.Close()
	for rows.Next() {
		var rec approvalToken
		var preview string
		var cAt, aAt, uAt, eAt int64
		if err := rows.Scan(&rec.Token, &rec.EntryID, &rec.Action, &rec.Target, &rec.PayloadSHA256, &rec.ApproveOption, &rec.Status, &cAt, &aAt, &uAt, &eAt, &preview); err != nil {
			continue
		}
		// Grants from past chat turns were never bound to an approval card.
		if rec.EntryID == "" || strings.HasPrefix(rec.EntryID, "human:") || !affirmativeApprovalOption(rec.ApproveOption) {
			continue
		}
		rec.CreatedAt = time.Unix(cAt, 0)
		if aAt > 0 {
			rec.ActivatedAt = time.Unix(aAt, 0)
		}
		if uAt > 0 {
			rec.ConsumedAt = time.Unix(uAt, 0)
		}
		rec.ExpiresAt = time.Unix(eAt, 0)
		if now.After(rec.ExpiresAt) && (rec.Status == "pending" || rec.Status == "active") {
			rec.Status = "expired"
		}
		if rec.Status == "pending" && preview != "" {
			var p approvalPreview
			if json.Unmarshal([]byte(preview), &p) == nil {
				rec.preview = &p
			}
		}
		cp := rec
		sp.approvals.byTok[cp.Token] = &cp
		if cp.EntryID != "" {
			sp.approvals.byEnt[cp.EntryID] = &cp
		}
	}
	return sp.approvals
}

func (sp *Super) persistApprovalLocked(rec *approvalToken) error {
	if sp.db == nil || rec == nil {
		return nil
	}
	var aAt, uAt int64
	if !rec.ActivatedAt.IsZero() {
		aAt = rec.ActivatedAt.Unix()
	}
	if !rec.ConsumedAt.IsZero() {
		uAt = rec.ConsumedAt.Unix()
	}
	var preview any
	if rec.Status == "pending" && rec.preview != nil {
		b, err := json.Marshal(rec.preview)
		if err != nil {
			return err
		}
		preview = string(b)
	}
	_, err := sp.db.Exec(`INSERT OR REPLACE INTO approval_tokens
		(token, entry_id, action, target, payload_sha256, approve_option, status, created_at, activated_at, consumed_at, expires_at, preview)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.Token, rec.EntryID, rec.Action, rec.Target, rec.PayloadSHA256, rec.ApproveOption, rec.Status,
		rec.CreatedAt.Unix(), aAt, uAt, rec.ExpiresAt.Unix(), preview)
	if err == nil && rec.Status != "pending" {
		rec.preview = nil
	}
	return err
}

func newApprovalTokenString() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "apv_" + hex.EncodeToString(b[:])
}

// Button text is chosen by the caller. A cancel or delegation button must
// never issue a grant, even if it was supplied as the first option.
func affirmativeApprovalOption(opt string) bool {
	s := strings.ToLower(strings.TrimSpace(strings.TrimLeft(opt, "✅✔☑️ ")))
	if s == "" {
		return false
	}
	for _, neg := range []string{
		"取消", "不发", "暂不", "不要", "拒绝", "先不", "别发", "放弃",
		"你决定", "自行", "拍板", "交给",
		"cancel", "reject", "deny", "abort", "skip", "later", "delegate",
	} {
		if strings.Contains(s, neg) {
			return false
		}
	}
	switch s {
	case "确认", "同意", "批准", "允许", "发送", "回复", "执行", "删除",
		"yes", "approve", "confirm", "send", "ok":
		return true
	}
	for _, prefix := range []string{
		"确认发送", "确认以我身份", "确认回复", "确认删除", "确认执行", "确认提交", "确认同步", "确认发",
		"同意发送", "同意回复", "同意执行", "批准执行", "以我身份发送", "以我身份回复", "直接发送", "立即发送",
		"发送给", "回复给",
		"confirm ", "approve ", "send ",
	} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func normalizeApprovalScope(sc approvalScope, options []string) (approvalScope, error) {
	sc.Action = strings.ToLower(strings.TrimSpace(sc.Action))
	sc.Target = strings.TrimSpace(sc.Target)
	sc.PayloadSHA256 = strings.ToLower(strings.TrimSpace(sc.PayloadSHA256))
	sc.ApproveOption = strings.TrimSpace(sc.ApproveOption)
	if sc.Action == "" && sc.Target == "" && sc.PayloadSHA256 == "" && sc.Body == "" {
		return approvalScope{}, nil
	}
	if !approvalActionRe.MatchString(sc.Action) {
		return approvalScope{}, errors.New("invalid approval_action")
	}
	if sc.Target == "" || len(sc.Target) > 256 {
		return approvalScope{}, errors.New("invalid approval_target")
	}
	if !approvalSHA256Re.MatchString(sc.PayloadSHA256) {
		return approvalScope{}, errors.New("invalid approval_sha256")
	}
	if sc.Body != "" && (!validPreviewBody(sc.Body) || sha256HexString(sc.Body) != sc.PayloadSHA256) {
		return approvalScope{}, errors.New("预览正文无效或与外发摘要不匹配，未生成审批卡")
	}
	if len(options) == 0 {
		return approvalScope{}, errors.New("approval requires at least one --opt choice")
	}
	if sc.ApproveOption == "" {
		sc.ApproveOption = strings.TrimSpace(options[0])
	}
	matched := false
	for _, o := range options {
		if strings.TrimSpace(o) == sc.ApproveOption {
			matched = true
			break
		}
	}
	if !matched {
		return approvalScope{}, errors.New("approve_option must match one of options")
	}
	if !affirmativeApprovalOption(sc.ApproveOption) {
		return approvalScope{}, errors.New("请将 --approve-option 设为明确的确认按钮，例如「确认发送」或「确认执行」")
	}
	return sc, nil
}

// issueApprovalForEntry creates a pending one-time approval token bound to entryID.
func (sp *Super) issueApprovalForEntry(entryID string, sc approvalScope) error {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.issueApprovalForEntryLocked(entryID, sc)
}

func (sp *Super) issueApprovalForEntryLocked(entryID string, sc approvalScope) error {
	if sc.Action == "" || entryID == "" {
		return nil
	}
	st := sp.ensureApprovalsLocked()
	now := time.Now()
	rec := &approvalToken{
		preview:       sp.approvalPreviewLocked(sc),
		Token:         newApprovalTokenString(),
		EntryID:       entryID,
		Action:        sc.Action,
		Target:        sc.Target,
		PayloadSHA256: sc.PayloadSHA256,
		ApproveOption: sc.ApproveOption,
		Status:        "pending",
		CreatedAt:     now,
		ExpiresAt:     now.Add(approvalTTL),
	}
	if err := sp.persistApprovalLocked(rec); err != nil {
		return err
	}
	st.byTok[rec.Token] = rec
	st.byEnt[entryID] = rec
	return nil
}

func (sp *Super) revokeApprovalLocked(entryID string) error {
	rec := sp.ensureApprovalsLocked().byEnt[entryID]
	if rec == nil || rec.Status == "consumed" {
		return nil
	}
	rec.Status = "revoked"
	return sp.persistApprovalLocked(rec)
}

func (sp *Super) consumeApprovalLocked(rec *approvalToken, now time.Time) error {
	rec.Status = "consumed"
	rec.ConsumedAt = now
	if err := sp.persistApprovalLocked(rec); err != nil {
		rec.Status = "active"
		rec.ConsumedAt = time.Time{}
		return err
	}
	return nil
}

// handleApprovalPickLocked activates or revokes a pending approval when the human
// replies to an approval-bound entry. Never activates on delegate or free-text replies.
func (sp *Super) handleApprovalPickLocked(re *Quote, pickedText string) string {
	if re == nil || re.Entry == "" {
		return ""
	}
	st := sp.ensureApprovalsLocked()
	rec := st.byEnt[re.Entry]
	if rec == nil || (rec.Status != "pending" && rec.Status != "active") {
		return ""
	}
	now := time.Now()
	picked := strings.TrimSpace(pickedText)
	if !now.Before(rec.ExpiresAt) || sp.st.Dismissed[re.Entry] || picked != rec.ApproveOption ||
		!affirmativeApprovalOption(picked) {
		_ = sp.revokeApprovalLocked(re.Entry)
		return ""
	}
	if rec.Status != "pending" {
		return ""
	}
	rec.Status = "active"
	rec.ActivatedAt = now
	if err := sp.persistApprovalLocked(rec); err != nil {
		rec.Status = "revoked"
		return ""
	}
	return rec.deliveryNote()
}

func (rec *approvalToken) deliveryNote() string {
	return "\n[approval token=" + rec.Token + " action=" + rec.Action + " target=" + rec.Target + " payload_sha256=" + rec.PayloadSHA256 + "]"
}

func (s *Server) superApprovalConsume(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token         string `json:"token"`
		Action        string `json:"action"`
		Target        string `json:"target"`
		PayloadSHA256 string `json:"payload_sha256"`
	}
	if !decode(w, r, &body) {
		return
	}
	tok := strings.TrimSpace(body.Token)
	act := strings.ToLower(strings.TrimSpace(body.Action))
	tgt := strings.TrimSpace(body.Target)
	sha := strings.ToLower(strings.TrimSpace(body.PayloadSHA256))
	if tok == "" || act == "" || tgt == "" || !approvalSHA256Re.MatchString(sha) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "invalid_request", "error": "missing or invalid approval parameters"})
		return
	}
	sp := s.sup
	sp.mu.Lock()
	defer sp.mu.Unlock()
	st := sp.ensureApprovalsLocked()
	rec := st.byTok[tok]
	if rec == nil || subtle.ConstantTimeCompare([]byte(rec.Token), []byte(tok)) != 1 {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "code": "token_not_found", "error": "approval token not found"})
		return
	}
	if rec.Status == "consumed" {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "code": "token_already_consumed", "error": "approval token already consumed"})
		return
	}
	if rec.Status != "active" || sp.st.Dismissed[rec.EntryID] {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "code": "token_not_active", "error": "approval token is not active"})
		return
	}
	now := time.Now()
	if now.After(rec.ExpiresAt) {
		rec.Status = "revoked"
		sp.persistApprovalLocked(rec)
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "code": "token_expired", "error": "approval token expired"})
		return
	}
	if rec.Action != act || rec.Target != tgt || subtle.ConstantTimeCompare([]byte(rec.PayloadSHA256), []byte(sha)) != 1 {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "code": "scope_mismatch", "error": "approval token scope mismatch"})
		return
	}
	if err := sp.consumeApprovalLocked(rec, now); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存审批状态失败，未放行"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"token":          rec.Token,
		"action":         rec.Action,
		"target":         rec.Target,
		"payload_sha256": rec.PayloadSHA256,
	})
}

const humanTurnApprovalWindow = 15 * time.Minute

// humanTextAuthorizesSend reports whether the owner's own chat turn contains
// an explicit instruction or confirmation to send/reply/notify, rather than a
// read-only inquiry (e.g. "查看进展").
func humanTextAuthorizesSend(text string) bool {
	s := strings.ToLower(strings.TrimSpace(text))
	if s == "" {
		return false
	}
	// If this is a quoted reply to a Swag message, inspect only the owner's reply line
	// (never the original options like "取消"/"先不发" or the quoted Swag body).
	if strings.HasPrefix(s, "[reply to ") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
			for _, marker := range []string{"\n[original options:", "\n[quoted message, context only]"} {
				if cut := strings.Index(s, marker); cut >= 0 {
					s = s[:cut]
				}
			}
			s = strings.TrimSpace(s)
		}
	} else if idx := strings.LastIndex(s, "\n\n"); strings.HasPrefix(s, "[in reply to ") && idx >= 0 {
		s = strings.TrimSpace(s[idx+2:])
	}
	if s == "" {
		return false
	}
	for _, neg := range []string{"别发", "不要发", "暂不发", "先不发", "取消", "不回群", "暂不回", "别回", "don't send", "do not send", "cancel"} {
		if strings.Contains(s, neg) {
			return false
		}
	}
	for _, kw := range []string{
		"发送", "发吧", "发出去", "发给", "发一下", "发个", "发飞书", "发群", "发到", "直接发", "立刻发", "马上发", "帮我发", "代发",
		"回复", "回群", "回她", "回他", "回一下", "转告", "通知", "同步给", "同步一下", "确认", "同意", "批准", "可以发", "行，发", "好的发",
		"send", "reply", "notify", "confirm", "approve", "go ahead",
	} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

// consumeFreshHumanChatTurnLocked proves the active Hub turn is grounded in an
// authentic owner `chat` message (within 15m) expressing send/confirm intent,
// with no intervening `timer`, `peer:*`, `webhook:*`, or `external:*` trigger.
func (sp *Super) consumeFreshHumanChatTurnLocked(now time.Time) (string, bool) {
	if sp == nil || sp.routerInstructionsGuard != nil || sp.st == nil {
		return "", false
	}
	var latestChat *Trigger
	for i := len(sp.st.Triggers) - 1; i >= 0; i-- {
		t := sp.st.Triggers[i]
		if t == nil {
			continue
		}
		src := strings.ToLower(strings.TrimSpace(t.Source))
		switch src {
		case "chat":
			latestChat = t
		case "worker", "system", "router", "":
			continue
		default:
			// Intervening timer, peer:*, webhook:*, or external:* stops inheritance.
			return "", false
		}
		if latestChat != nil {
			break
		}
	}
	if latestChat == nil || now.Sub(latestChat.At) > humanTurnApprovalWindow {
		return "", false
	}
	st := sp.ensureApprovalsLocked()
	// A reply to an approval-bound card is strictly scoped to that card's own
	// approval grant — never let it fall through to mint for a different target
	// or re-mint after the card/reply is recalled.
	if reID := sp.quotedEntryIDLocked(latestChat); reID != "" {
		if st.byEnt[reID] != nil {
			return "", false
		}
		if orig := sp.entryForPinLocked(reID); orig != nil && orig.Approval {
			return "", false
		}
	}
	if !humanTextAuthorizesSend(latestChat.Text) {
		return "", false
	}
	if st.chatMintUses[latestChat.ID] >= 4 {
		return "", false
	}
	st.chatMintUses[latestChat.ID]++
	return latestChat.ID, true
}

func (sp *Super) quotedEntryIDLocked(t *Trigger) string {
	if t == nil {
		return ""
	}
	if t.Ref != "" {
		if e := sp.entryForPinLocked(t.Ref); e != nil && e.Re != nil && e.Re.Entry != "" {
			return e.Re.Entry
		}
	}
	if rest, ok := strings.CutPrefix(strings.TrimSpace(t.Text), "[Reply to "); ok {
		if end := strings.IndexAny(rest, " \t]\n"); end > 0 {
			return strings.TrimSpace(rest[:end])
		}
	}
	return ""
}

func (sp *Super) hasFreshHumanSendTurn(now time.Time) bool {
	if sp == nil {
		return false
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	_, ok := sp.consumeFreshHumanChatTurnLocked(now)
	return ok
}

// superApprovalMintHuman first returns any active card approval matching the
// requested scope, and otherwise mints a short-lived one-time token when the
// human owner explicitly asked to send/confirm in a fresh chat turn.
func (s *Server) superApprovalMintHuman(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Action        string `json:"action"`
		Target        string `json:"target"`
		PayloadSHA256 string `json:"payload_sha256"`
	}
	if !decode(w, r, &body) {
		return
	}
	act := strings.ToLower(strings.TrimSpace(body.Action))
	tgt := strings.TrimSpace(body.Target)
	sha := strings.ToLower(strings.TrimSpace(body.PayloadSHA256))
	if !approvalActionRe.MatchString(act) || tgt == "" || len(tgt) > 256 || !approvalSHA256Re.MatchString(sha) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "invalid_request", "error": "missing or invalid approval parameters"})
		return
	}
	sp := s.sup
	sp.mu.Lock()
	defer sp.mu.Unlock()
	now := time.Now()
	st := sp.ensureApprovalsLocked()
	var rec *approvalToken
	for _, candidate := range st.byEnt {
		if candidate.Action != act || candidate.Target != tgt || candidate.PayloadSHA256 != sha ||
			candidate.Status != "active" || !now.Before(candidate.ExpiresAt) || sp.st.Dismissed[candidate.EntryID] {
			continue
		}
		if rec == nil || candidate.ActivatedAt.After(rec.ActivatedAt) {
			rec = candidate
		}
	}
	if rec != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"token":          rec.Token,
			"action":         rec.Action,
			"target":         rec.Target,
			"payload_sha256": rec.PayloadSHA256,
			"entry_id":       rec.EntryID,
		})
		return
	}
	trigID, ok := sp.consumeFreshHumanChatTurnLocked(now)
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"ok":    false,
			"code":  "approval_required",
			"error": "没有与操作、收件人和正文匹配的有效确认，且当前不是主人明确发送的对话回合。请用 swag reply --approval-action、--approval-target、--approval-body-file（或 --approval-sha256）和 --opt 发起确认卡，等待主人点选后再发送。",
		})
		return
	}
	minted := &approvalToken{
		Token:         newApprovalTokenString(),
		EntryID:       "human:" + trigID,
		Action:        act,
		Target:        tgt,
		PayloadSHA256: sha,
		ApproveOption: "human_chat_turn",
		Status:        "active",
		CreatedAt:     now,
		ActivatedAt:   now,
		ExpiresAt:     now.Add(5 * time.Minute),
	}
	if err := sp.persistApprovalLocked(minted); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存审批状态失败，未放行"})
		return
	}
	st.byTok[minted.Token] = minted
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"token":          minted.Token,
		"action":         minted.Action,
		"target":         minted.Target,
		"payload_sha256": minted.PayloadSHA256,
		"trigger_id":     trigID,
	})
}
