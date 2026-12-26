package swag

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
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
		expires_at INTEGER NOT NULL
	)`)
	rows, err := sp.db.Query(`SELECT token, entry_id, action, target, payload_sha256, approve_option, status, created_at, activated_at, consumed_at, expires_at FROM approval_tokens`)
	if err != nil {
		return sp.approvals
	}
	defer rows.Close()
	now := time.Now()
	for rows.Next() {
		var rec approvalToken
		var cAt, aAt, uAt, eAt int64
		if err := rows.Scan(&rec.Token, &rec.EntryID, &rec.Action, &rec.Target, &rec.PayloadSHA256, &rec.ApproveOption, &rec.Status, &cAt, &aAt, &uAt, &eAt); err != nil {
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
			continue
		}
		cp := rec
		sp.approvals.byTok[cp.Token] = &cp
		if cp.EntryID != "" {
			sp.approvals.byEnt[cp.EntryID] = &cp
		}
	}
	return sp.approvals
}

func (sp *Super) persistApprovalLocked(rec *approvalToken) {
	if sp.db == nil || rec == nil {
		return
	}
	var aAt, uAt int64
	if !rec.ActivatedAt.IsZero() {
		aAt = rec.ActivatedAt.Unix()
	}
	if !rec.ConsumedAt.IsZero() {
		uAt = rec.ConsumedAt.Unix()
	}
	_, _ = sp.db.Exec(`INSERT OR REPLACE INTO approval_tokens
		(token, entry_id, action, target, payload_sha256, approve_option, status, created_at, activated_at, consumed_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.Token, rec.EntryID, rec.Action, rec.Target, rec.PayloadSHA256, rec.ApproveOption, rec.Status,
		rec.CreatedAt.Unix(), aAt, uAt, rec.ExpiresAt.Unix())
}

func newApprovalTokenString() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "apv_" + hex.EncodeToString(b[:])
}

func normalizeApprovalScope(sc approvalScope, options []string) (approvalScope, error) {
	sc.Action = strings.ToLower(strings.TrimSpace(sc.Action))
	sc.Target = strings.TrimSpace(sc.Target)
	sc.PayloadSHA256 = strings.ToLower(strings.TrimSpace(sc.PayloadSHA256))
	sc.ApproveOption = strings.TrimSpace(sc.ApproveOption)
	if sc.Action == "" && sc.Target == "" && sc.PayloadSHA256 == "" {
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
	return sc, nil
}

// issueApprovalForEntry creates a pending one-time approval token bound to entryID.
func (sp *Super) issueApprovalForEntry(entryID string, sc approvalScope) error {
	if sc.Action == "" || entryID == "" {
		return nil
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	st := sp.ensureApprovalsLocked()
	now := time.Now()
	rec := &approvalToken{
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
	st.byTok[rec.Token] = rec
	st.byEnt[entryID] = rec
	sp.persistApprovalLocked(rec)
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
	if rec == nil || rec.Status != "pending" {
		return ""
	}
	now := time.Now()
	if now.After(rec.ExpiresAt) {
		rec.Status = "revoked"
		sp.persistApprovalLocked(rec)
		return ""
	}
	picked := strings.TrimSpace(pickedText)
	if picked != rec.ApproveOption || picked == "" || strings.Contains(picked, "自行拍板") {
		rec.Status = "revoked"
		sp.persistApprovalLocked(rec)
		return ""
	}
	rec.Status = "active"
	rec.ActivatedAt = now
	sp.persistApprovalLocked(rec)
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
	if rec.Status != "active" {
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
	rec.Status = "consumed"
	rec.ConsumedAt = now
	sp.persistApprovalLocked(rec)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"token":          rec.Token,
		"action":         rec.Action,
		"target":         rec.Target,
		"payload_sha256": rec.PayloadSHA256,
	})
}

const humanTurnApprovalWindow = 15 * time.Minute

// consumeFreshHumanChatTurnLocked proves the active Hub turn is grounded in an
// authentic owner `chat` message (within 15m) with no intervening `timer` or
// external untrusted trigger (`peer:*`, `webhook:*`). Returns the trigger ID.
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
			// Intervening timer, peer:*, or webhook:* trigger stops inheritance.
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
	if st.chatMintUses[latestChat.ID] >= 4 {
		return "", false
	}
	st.chatMintUses[latestChat.ID]++
	return latestChat.ID, true
}

// superApprovalMintHuman mints a single-use active approval token when the
// human owner explicitly asked to send in a fresh chat turn, eliminating
// redundant second-card double-checks for Feishu/peer outbound senders while
// keeping timers, webhooks, and external peers strictly fail-closed (403).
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
	trigID, ok := sp.consumeFreshHumanChatTurnLocked(now)
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"ok":    false,
			"code":  "human_chat_turn_required",
			"error": "当前不是主人直接发起/确认的对话回合，必须先向主人弹卡片确认一次",
		})
		return
	}
	st := sp.ensureApprovalsLocked()
	rec := &approvalToken{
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
	st.byTok[rec.Token] = rec
	sp.persistApprovalLocked(rec)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"token":          rec.Token,
		"action":         rec.Action,
		"target":         rec.Target,
		"payload_sha256": rec.PayloadSHA256,
		"trigger_id":     trigID,
	})
}

var _ = (*sql.DB)(nil)
