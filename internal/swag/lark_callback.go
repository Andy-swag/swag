package swag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	larkCallbackActive atomic.Bool
	larkCardSeenMu     sync.Mutex
	larkCardSeen       = map[string]time.Time{}
	larkCardSumMu      sync.Mutex
	larkCardSum        = map[string]string{}
	larkCardStateMu    sync.Mutex
	larkCardLoaded     bool
	larkCardLoadedPath string
	larkCardSeq        atomic.Int64
	larkCardStates     = map[string]*larkCardState{}
	larkCardByRe       = map[string]string{}
	larkCardInFlight   = map[string]int{}
)

type larkCardState struct {
	ID        string            `json:"id"`
	MessageID string            `json:"message_id,omitempty"`
	Notices   []larkNoticeWire  `json:"notices"`
	Link      string            `json:"link,omitempty"`
	Answered  map[string]string `json:"answered,omitempty"`
	At        time.Time         `json:"at"`
}

func larkCardStorePath() string { return filepath.Join(swagDir(), "lark-cards.json") }

func noticesToWire(ns []notice) []larkNoticeWire {
	out := make([]larkNoticeWire, 0, len(ns))
	for _, n := range ns {
		out = append(out, larkNoticeWire{Tone: n.tone, Text: n.text, EntryID: n.entryID, Ref: n.ref, Re: n.re, Options: n.options, OptionURLs: n.optionURLs, Check: n.check, Approval: n.approval, LarkOwner: n.larkOwner})
	}
	return out
}

func wireToNotices(ws []larkNoticeWire) []notice {
	out := make([]notice, 0, len(ws))
	for _, w := range ws {
		out = append(out, notice{tone: w.Tone, text: w.Text, entryID: w.EntryID, ref: w.Ref, re: w.Re, options: w.Options, optionURLs: w.OptionURLs, check: w.Check, approval: w.Approval, larkOwner: w.LarkOwner})
	}
	return out
}

func indexLarkCardLocked(st *larkCardState) {
	for _, n := range st.Notices {
		if n.EntryID != "" {
			larkCardByRe[n.EntryID] = st.ID
		}
		if n.Tone == "blocked" && n.Ref != "" {
			larkCardByRe["blocked:"+n.Ref] = st.ID
		}
	}
}

func ensureLarkCardsLoadedLocked() {
	p := larkCardStorePath()
	if larkCardLoaded && larkCardLoadedPath == p {
		return
	}
	larkCardLoaded, larkCardLoadedPath = true, p
	larkCardStates = map[string]*larkCardState{}
	larkCardByRe = map[string]string{}
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var list []*larkCardState
	if json.Unmarshal(b, &list) != nil {
		return
	}
	for _, st := range list {
		if st == nil || st.ID == "" || time.Since(st.At) > 48*time.Hour {
			continue
		}
		if st.Answered == nil {
			st.Answered = map[string]string{}
		}
		larkCardStates[st.ID] = st
		indexLarkCardLocked(st)
	}
}

func saveLarkCardsLocked() {
	list := make([]*larkCardState, 0, len(larkCardStates))
	for k, st := range larkCardStates {
		if time.Since(st.At) > 48*time.Hour {
			delete(larkCardStates, k)
			continue
		}
		list = append(list, st)
	}
	if len(list) > 100 {
		list = list[len(list)-100:]
	}
	if b, err := json.Marshal(list); err == nil {
		_ = writeFileAtomic(larkCardStorePath(), b, 0o600)
	}
}

func rememberLarkCardState(ns []notice, link string) string {
	hasAction := false
	for _, n := range ns {
		if n.needsYou() {
			hasAction = true
			break
		}
	}
	if !hasAction {
		return ""
	}
	cid := fmt.Sprintf("c%d_%d", time.Now().Unix(), larkCardSeq.Add(1))
	st := &larkCardState{ID: cid, Notices: noticesToWire(ns), Link: link, Answered: map[string]string{}, At: time.Now()}
	larkCardStateMu.Lock()
	ensureLarkCardsLoadedLocked()
	larkCardStates[cid] = st
	indexLarkCardLocked(st)
	saveLarkCardsLocked()
	larkCardStateMu.Unlock()
	return cid
}

func attachLarkCardMessageID(cid, msgID string) {
	if cid == "" || msgID == "" {
		return
	}
	var pendingPatch string
	larkCardStateMu.Lock()
	ensureLarkCardsLoadedLocked()
	if st := larkCardStates[cid]; st != nil {
		st.MessageID = msgID
		if len(st.Answered) > 0 {
			ansCopy := make(map[string]string, len(st.Answered))
			for k, v := range st.Answered {
				ansCopy[k] = v
			}
			pendingPatch = renderLarkCard(wireToNotices(st.Notices), st.Link, st.ID, ansCopy)
		}
		saveLarkCardsLocked()
	}
	larkCardStateMu.Unlock()
	if pendingPatch != "" {
		if bin, _, _, problem := lark.get(false); problem == "" && bin != "" {
			_ = patchLarkCardMessage(context.Background(), bin, msgID, pendingPatch)
		}
	}
}

func larkCardAlreadyAnswered(cid, re string) (prevAns, cardJSON string, ok bool) {
	if cid == "" && re == "" {
		return "", "", false
	}
	larkCardStateMu.Lock()
	defer larkCardStateMu.Unlock()
	ensureLarkCardsLoadedLocked()
	if cid == "" && re != "" {
		cid = larkCardByRe[re]
	}
	st := larkCardStates[cid]
	if st == nil || len(st.Answered) == 0 {
		return "", "", false
	}
	ns := wireToNotices(st.Notices)
	key := ""
	if strings.HasPrefix(re, "blocked:") {
		wantRef := strings.TrimPrefix(re, "blocked:")
		for i, n := range ns {
			if n.tone == "blocked" && n.ref == wantRef {
				key = larkNoticeKey(n, i)
				break
			}
		}
	} else if re != "" {
		key = re
	}
	if key == "" {
		return "", "", false
	}
	prev := st.Answered[key]
	if prev == "" {
		return "", "", false
	}
	ansCopy := make(map[string]string, len(st.Answered))
	for k, v := range st.Answered {
		ansCopy[k] = v
	}
	return prev, renderLarkCard(ns, st.Link, st.ID, ansCopy), true
}

func markLarkCardAnswered(cid, re, opt string) (string, bool) {
	card, _, ok := markLarkCardAnsweredState(cid, re, opt, false)
	return card, ok
}

func markLarkCardAnsweredState(cid, re, opt string, skipIfAnswered bool) (cardJSON, msgID string, ok bool) {
	larkCardStateMu.Lock()
	defer larkCardStateMu.Unlock()
	ensureLarkCardsLoadedLocked()
	if cid == "" && re != "" {
		cid = larkCardByRe[re]
	}
	st := larkCardStates[cid]
	if st == nil {
		return "", "", false
	}
	ns := wireToNotices(st.Notices)
	key := ""
	if strings.HasPrefix(re, "blocked:") {
		wantRef := strings.TrimPrefix(re, "blocked:")
		for i, n := range ns {
			if n.tone == "blocked" && n.ref == wantRef {
				key = larkNoticeKey(n, i)
				break
			}
		}
	} else if re != "" {
		key = re
	}
	if key == "" {
		for i, n := range ns {
			k := larkNoticeKey(n, i)
			if n.needsYou() && st.Answered[k] == "" {
				key = k
				break
			}
		}
	}
	if key == "" {
		return "", "", false
	}
	if skipIfAnswered && st.Answered[key] != "" {
		return "", "", false
	}
	st.Answered[key] = opt
	saveLarkCardsLocked()
	ansCopy := make(map[string]string, len(st.Answered))
	for k, v := range st.Answered {
		ansCopy[k] = v
	}
	return renderLarkCard(ns, st.Link, st.ID, ansCopy), st.MessageID, true
}

func larkResolveCards(ctx context.Context, keys []string, label string) int {
	bin, _, _, problem := lark.get(false)
	if problem != "" || bin == "" || len(keys) == 0 {
		return 0
	}
	updated := 0
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		larkCardStateMu.Lock()
		inFlight := larkCardInFlight[k] > 0
		larkCardStateMu.Unlock()
		if inFlight {
			continue
		}
		cardJSON, msgID, ok := markLarkCardAnsweredState("", k, label, true)
		if !ok || msgID == "" {
			continue
		}
		if patchLarkCardMessage(ctx, bin, msgID, cardJSON) == nil {
			updated++
		}
	}
	return updated
}

func patchLarkCardMessage(ctx context.Context, bin, msgID, cardJSON string) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]string{"content": cardJSON})
	payload := strings.TrimSuffix(buf.String(), "\n")
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, bin, "im", "messages", "patch", "--as", "bot", "--message-id", msgID, "--data", payload).CombinedOutput()
	if err != nil {
		log.Printf("lark card patch %s failed: %v (%s)", msgID, err, clip(string(out), 200))
		return err
	}
	return nil
}

func (sp *Super) pendingIDsLocked() map[string]bool {
	out := map[string]bool{}
	for _, p := range sp.pendingLocked(time.Now()) {
		if p.ID != "" {
			out[p.ID] = true
		}
	}
	return out
}

func (sp *Super) syncResolvedLarkLocked(before map[string]bool, userText string, re *Quote) {
	if !sp.st.Settings.NotifyLark || sp.s == nil {
		return
	}
	after := sp.pendingIDsLocked()
	var resolved []string
	seen := map[string]bool{}
	for id := range before {
		if !after[id] && !seen[id] {
			seen[id] = true
			resolved = append(resolved, id)
		}
	}
	if re != nil && re.Entry != "" && !seen[re.Entry] {
		resolved = append(resolved, re.Entry)
	}
	if len(resolved) == 0 {
		return
	}
	label := "已在 Swag 回复：" + clip(oneLine(userText), 40)
	go sp.s.larkResolve(context.Background(), resolved, label)
}

func (sp *Super) syncLarkResolve(keys []string, label string) {
	if sp == nil || sp.s == nil || len(keys) == 0 {
		return
	}
	go sp.s.larkResolve(context.Background(), keys, label)
}

func rememberLarkSummary(re, summary string) {
	if re == "" || summary == "" {
		return
	}
	larkCardSumMu.Lock()
	if len(larkCardSum) > 200 {
		larkCardSum = map[string]string{}
	}
	larkCardSum[re] = summary
	larkCardSumMu.Unlock()
}

func lookupLarkSummary(re string) string {
	larkCardSumMu.Lock()
	defer larkCardSumMu.Unlock()
	return larkCardSum[re]
}

func hubFallbackBaseURL() string {
	ifaces, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range ifaces {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		if ip4 := ipNet.IP.To4(); ip4 != nil {
			return "http://" + ip4.String() + ":7788"
		}
	}
	return ""
}

type larkCardAction struct {
	Button  bool
	EventID string
	Token   string
	CardID  string
	Re      string
	Text    string
	URL     string
	Summary string
}

func parseLarkCardAction(raw string) (larkCardAction, bool) {
	var ev struct {
		EventID     string `json:"event_id"`
		Token       string `json:"token"`
		ActionTag   string `json:"action_tag"`
		ActionValue string `json:"action_value"`
		FormValue   string `json:"form_value"`
		InputValue  string `json:"input_value"`
	}
	if json.Unmarshal([]byte(raw), &ev) != nil {
		return larkCardAction{}, false
	}
	act := larkCardAction{EventID: ev.EventID, Token: ev.Token}

	if strings.TrimSpace(ev.FormValue) != "" {
		var fm map[string]any
		if json.Unmarshal([]byte(ev.FormValue), &fm) == nil {
			for k, v := range fm {
				if !strings.HasPrefix(k, "reply_") {
					continue
				}
				txt, _ := v.(string)
				txt = strings.TrimSpace(txt)
				if txt == "" {
					continue
				}
				parts := strings.Split(strings.TrimPrefix(k, "reply_"), "_")
				reTag := parts[0]
				if reTag != "" && reTag != "free" {
					act.Re = reTag
				}
				act.Text = txt
				act.Summary = lookupLarkSummary(reTag)
				return act, true
			}
		}
		return larkCardAction{}, false
	}

	if ev.ActionTag == "input" && strings.TrimSpace(ev.InputValue) != "" {
		act.Text = strings.TrimSpace(ev.InputValue)
		var val struct {
			Re      string `json:"re"`
			Summary string `json:"summary"`
		}
		if ev.ActionValue != "" && json.Unmarshal([]byte(ev.ActionValue), &val) == nil {
			act.Re, act.Summary = val.Re, val.Summary
		}
		return act, true
	}

	if ev.ActionTag != "button" || ev.ActionValue == "" {
		return larkCardAction{}, false
	}
	var val struct {
		CardID  string `json:"cid"`
		Re      string `json:"re"`
		Opt     string `json:"opt"`
		URL     string `json:"url"`
		Summary string `json:"summary"`
	}
	if json.Unmarshal([]byte(ev.ActionValue), &val) != nil || strings.TrimSpace(val.Opt) == "" {
		return larkCardAction{}, false
	}
	act.Button = true
	act.CardID, act.Re, act.Text, act.URL, act.Summary = val.CardID, val.Re, strings.TrimSpace(val.Opt), val.URL, val.Summary
	return act, true
}

func forwardLarkCardAction(ctx context.Context, hubBase string, act larkCardAction, requestID string) error {
	cfg, ok := loadNodeConfig()
	if !ok {
		return errLarkWrongMachine
	}
	if hubBase == "" {
		hubBase = cfg.Hub
	}
	base := strings.TrimRight(hubBase, "/")
	var req *http.Request
	var err error
	if act.URL != "" {
		u, parseErr := url.Parse(act.URL)
		if parseErr != nil || u.RawQuery == "" {
			return errLarkRejected
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/super/quick-reply?"+u.RawQuery, nil)
	} else {
		b, _ := json.Marshal(map[string]string{"text": act.Text, "re": act.Re, "request_id": requestID})
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/super/say", bytes.NewReader(b))
	}
	if err != nil {
		return errLarkRejected
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := larkHubClient.Do(req)
	if err != nil {
		return fmt.Errorf("hub card delivery unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return errLarkCardUnavailable
	}
	return checkLarkResponse(resp.StatusCode)
}

func (s *Server) handleLarkCardEvent(ctx context.Context, bin, hubBase, raw string) {
	act, ok := parseLarkCardAction(raw)
	if !ok {
		return
	}
	dedupKey := act.EventID
	if dedupKey == "" {
		dedupKey = act.Re + "\n" + act.Text
	}
	larkCardSeenMu.Lock()
	if _, ok := larkCardSeen[dedupKey]; ok {
		larkCardSeenMu.Unlock()
		return
	}
	larkCardSeen[dedupKey] = time.Now()
	for k, ts := range larkCardSeen {
		if time.Since(ts) > 24*time.Hour {
			delete(larkCardSeen, k)
		}
	}
	larkCardSeenMu.Unlock()

	if act.Re != "" {
		if prev, cardJSON, already := larkCardAlreadyAnswered(act.CardID, act.Re); already {
			log.Printf("lark card callback skipped duplicate for %s (already answered: %s)", act.Re, clip(prev, 40))
			if act.Token != "" && cardJSON != "" {
				s.updateLarkCardRaw(ctx, bin, act.Token, json.RawMessage(cardJSON))
			}
			return
		}
		larkCardStateMu.Lock()
		larkCardInFlight[act.Re]++
		larkCardStateMu.Unlock()
		defer func() {
			larkCardStateMu.Lock()
			if larkCardInFlight[act.Re] <= 1 {
				delete(larkCardInFlight, act.Re)
			} else {
				larkCardInFlight[act.Re]--
			}
			larkCardStateMu.Unlock()
		}()
	}

	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	requestID := "lark:card:" + hashToken(dedupKey)
	err := retryLarkDelivery(cctx, func() error {
		owns, err := s.larkConsumerOwner(cctx, hubBase, "")
		if err != nil {
			return err
		}
		if !owns {
			return errLarkWrongMachine
		}
		if !s.node && s.sup != nil {
			_, err = s.acceptLarkReply(act.Re, act.Text, act.Button)
			return err
		}
		return forwardLarkCardAction(cctx, hubBase, act, requestID)
	})
	if err != nil {
		larkCardSeenMu.Lock()
		delete(larkCardSeen, dedupKey)
		larkCardSeenMu.Unlock()
		if errors.Is(err, errLarkCardUnavailable) && act.Token != "" {
			body := renderLarkCard([]notice{{text: "这张卡片已处理或已失效。本次操作未提交，请返回 Swag 查看最新状态。"}}, "", "", nil)
			s.updateLarkCardRaw(ctx, bin, act.Token, json.RawMessage(body))
		}
		log.Printf("lark card callback delivery failed: %v", err)
		return
	}
	if act.Token != "" {
		s.updateLarkCardConfirmed(ctx, bin, act)
	}
}

func (s *Server) updateLarkCardConfirmed(ctx context.Context, bin string, act larkCardAction) {
	var cardRaw json.RawMessage
	if updated, ok := markLarkCardAnswered(act.CardID, act.Re, act.Text); ok {
		cardRaw = json.RawMessage(updated)
	} else {
		panelSeq := 0
		var els []any
		if strings.TrimSpace(act.Summary) != "" {
			els = append(els, larkMarkdownElements(act.Summary, &panelSeq)...)
		}
		els = append(els, map[string]any{
			"tag":     "markdown",
			"content": "✅ **已确认：「" + larkEscape(act.Text) + "」**\n<font color='grey'>Swag 已收到并继续推进</font>",
		})
		b, _ := json.Marshal(map[string]any{
			"schema": "2.0",
			"config": map[string]any{
				"update_multi": true,
				"summary":      map[string]string{"content": "已确认：" + clip(act.Text, 40)},
			},
			"header": map[string]any{
				"title":    map[string]string{"tag": "plain_text", "content": "Swag · 已确认"},
				"template": "green",
			},
			"body": map[string]any{
				"elements": els,
			},
		})
		cardRaw = json.RawMessage(b)
	}
	s.updateLarkCardRaw(ctx, bin, act.Token, cardRaw)
}

func (s *Server) updateLarkCardRaw(ctx context.Context, bin, token string, cardRaw json.RawMessage) {
	if bin == "" || token == "" || len(cardRaw) == 0 {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"token": token,
		"card":  cardRaw,
	})
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(cctx, bin, "api", "POST", "/open-apis/interactive/v1/card/update", "--as", "bot", "--data", string(payload)).CombinedOutput(); err != nil {
		log.Printf("lark card update failed: %v (%s)", err, clip(string(out), 200))
	}
}
