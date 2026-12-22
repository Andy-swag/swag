package swag

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
		out = append(out, larkNoticeWire{Tone: n.tone, Text: n.text, EntryID: n.entryID, Ref: n.ref, Re: n.re, Options: n.options, OptionURLs: n.optionURLs, Check: n.check})
	}
	return out
}

func wireToNotices(ws []larkNoticeWire) []notice {
	out := make([]notice, 0, len(ws))
	for _, w := range ws {
		out = append(out, notice{tone: w.Tone, text: w.Text, entryID: w.EntryID, ref: w.Ref, re: w.Re, options: w.Options, optionURLs: w.OptionURLs, check: w.Check})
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

func (s *Server) startLarkCardCallbackLoop(ctx context.Context, hubBase string) {
	backoff := 5 * time.Second
	for ctx.Err() == nil {
		bin, _, _, problem := lark.get(false)
		if problem != "" || bin == "" {
			larkCallbackActive.Store(false)
			if sleepCtx(ctx, 2*time.Minute) != nil {
				return
			}
			continue
		}
		started := time.Now()
		err := s.runLarkCardConsumer(ctx, bin, hubBase)
		larkCallbackActive.Store(false)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			backoff = 5 * time.Second
		} else if backoff < 2*time.Minute {
			backoff *= 2
		}
		if err != nil {
			log.Printf("lark card callback consumer exited: %v (retry in %s)", err, backoff)
		}
		if sleepCtx(ctx, backoff) != nil {
			return
		}
	}
}

func (s *Server) runLarkCardConsumer(ctx context.Context, bin, hubBase string) error {
	cmd := exec.CommandContext(ctx, bin, "event", "consume", "card.action.trigger", "--as", "bot")
	stdinR, stdinW := io.Pipe()
	cmd.Stdin = stdinR
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdinW.Close()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		stdinW.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		stdinW.Close()
		return err
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			stdinW.Close()
		case <-done:
			stdinW.Close()
		}
	}()
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := sc.Text()
			if strings.Contains(line, "[event] ready") && strings.Contains(line, "card.action.trigger") {
				larkCallbackActive.Store(true)
				log.Printf("lark card callback consumer ready")
			}
		}
	}()
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), 2<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		go s.handleLarkCardEvent(ctx, bin, hubBase, line)
	}
	<-stderrDone
	err = cmd.Wait()
	close(done)
	return err
}

type larkCardAction struct {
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
	act.CardID, act.Re, act.Text, act.URL, act.Summary = val.CardID, val.Re, strings.TrimSpace(val.Opt), val.URL, val.Summary
	return act, true
}

func (s *Server) forwardLarkSay(ctx context.Context, hubBase, re, text string) error {
	base := strings.TrimRight(hubBase, "/")
	tok := ""
	if c, ok := loadNodeConfig(); ok {
		if base == "" {
			base = strings.TrimRight(c.Hub, "/")
		}
		tok = c.Token
	}
	if base == "" || tok == "" {
		return fmt.Errorf("missing hub base URL or node token")
	}
	b, _ := json.Marshal(map[string]any{"text": text, "re": re})
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, "POST", base+"/api/super/say", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	direct := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := direct.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("hub /api/super/say returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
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

	delivered := false
	if !s.node && s.sup != nil {
		s.applyQuickReply(act.Re, act.Text)
		delivered = true
	} else if hubBase != "" && act.URL != "" {
		if u, err := url.Parse(act.URL); err == nil && u.RawQuery != "" {
			target := strings.TrimRight(hubBase, "/") + "/api/super/quick-reply?" + u.RawQuery
			cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			req, _ := http.NewRequestWithContext(cctx, "GET", target, nil)
			direct := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil}}
			if resp, err := direct.Do(req); err == nil {
				delivered = resp.StatusCode < 300
				if !delivered {
					log.Printf("lark card callback forward HTTP %d", resp.StatusCode)
				}
				resp.Body.Close()
			} else {
				log.Printf("lark card callback forward failed: %v", err)
			}
			cancel()
		}
	} else if err := s.forwardLarkSay(ctx, hubBase, act.Re, act.Text); err != nil {
		log.Printf("lark card custom reply forward failed: %v", err)
	} else {
		delivered = true
	}

	if delivered && act.Token != "" {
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
