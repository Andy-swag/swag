package swag

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	larkDirectReplyWindow = 45 * time.Minute
	larkDirectNotifyPace  = 2 * time.Second
)

var (
	larkIMActive         atomic.Bool
	larkDirectReplyUntil atomic.Int64 // unix seconds until which Swag fast-routes replies back to Feishu

	larkIMSeenMu sync.Mutex
	larkIMSeen   = map[string]time.Time{}

	larkMentionPlaceholderRe = regexp.MustCompile(`@_user_\d+\s*`)
)

func markLarkDirectReplyActive(now time.Time) {
	until := now.Add(larkDirectReplyWindow).Unix()
	for {
		cur := larkDirectReplyUntil.Load()
		if cur >= until {
			return
		}
		if larkDirectReplyUntil.CompareAndSwap(cur, until) {
			return
		}
	}
}

func larkDirectReplyActive(now time.Time) bool {
	return now.Unix() < larkDirectReplyUntil.Load()
}

func markLarkIMSeen(msgID string, now time.Time) bool {
	if msgID == "" {
		return true
	}
	larkIMSeenMu.Lock()
	defer larkIMSeenMu.Unlock()
	if _, exists := larkIMSeen[msgID]; exists {
		return false
	}
	larkIMSeen[msgID] = now
	for k, ts := range larkIMSeen {
		if now.Sub(ts) > 24*time.Hour {
			delete(larkIMSeen, k)
		}
	}
	return true
}

type larkIMEvent struct {
	MessageID   string
	ChatID      string
	ChatType    string
	SenderID    string
	SenderType  string
	MessageType string
	Content     string
	ReplyTo     string
}

func parseLarkIMEvent(raw string) (larkIMEvent, bool) {
	var ev struct {
		MessageID   string `json:"message_id"`
		ID          string `json:"id"`
		ChatID      string `json:"chat_id"`
		ChatType    string `json:"chat_type"`
		SenderID    string `json:"sender_id"`
		SenderType  string `json:"sender_type"`
		MessageType string `json:"message_type"`
		Content     string `json:"content"`
		ReplyTo     string `json:"reply_to"`
	}
	if json.Unmarshal([]byte(raw), &ev) != nil {
		return larkIMEvent{}, false
	}
	mid := strings.TrimSpace(ev.MessageID)
	if mid == "" {
		mid = strings.TrimSpace(ev.ID)
	}
	return larkIMEvent{
		MessageID:   mid,
		ChatID:      strings.TrimSpace(ev.ChatID),
		ChatType:    strings.ToLower(strings.TrimSpace(ev.ChatType)),
		SenderID:    strings.TrimSpace(ev.SenderID),
		SenderType:  strings.ToLower(strings.TrimSpace(ev.SenderType)),
		MessageType: strings.ToLower(strings.TrimSpace(ev.MessageType)),
		Content:     ev.Content,
		ReplyTo:     strings.TrimSpace(ev.ReplyTo),
	}, true
}

func extractLarkIMText(msgType, rawContent string) string {
	s := strings.TrimSpace(rawContent)
	if s == "" {
		return ""
	}
	// If lark-cli passed raw JSON (e.g. {"text":"..."}), unwrap cleanly.
	if strings.HasPrefix(s, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(s), &obj) == nil {
			if t, ok := obj["text"].(string); ok && strings.TrimSpace(t) != "" {
				s = t
			} else if msgType == "interactive" {
				if parsed := parseFeishuInteractiveCardText(s); parsed != "" {
					s = parsed
				}
			}
		}
	}
	s = larkMentionPlaceholderRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func isAllowedOwnerLarkDM(ev larkIMEvent, ownerOpenID string) bool {
	if ownerOpenID == "" {
		return false
	}
	if ev.ChatType != "p2p" || ev.SenderType != "user" {
		return false
	}
	return ev.SenderID == ownerOpenID
}

// shouldRunLarkIMConsumer ensures only the Hub's active Lark host consumes
// im.message.receive_v1 when multiple nodes have lark-cli installed.
func (s *Server) shouldRunLarkIMConsumer(ctx context.Context, hubBase, nodeName string) bool {
	if !s.node {
		return true
	}
	base := strings.TrimRight(hubBase, "/")
	tok := ""
	if c, ok := loadNodeConfig(); ok {
		if base == "" {
			base = strings.TrimRight(c.Hub, "/")
		}
		tok = c.Token
	}
	if base == "" || tok == "" {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, base+"/api/super/lark", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	client := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var st struct {
		Ready bool   `json:"ready"`
		Via   string `json:"via"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&st) != nil {
		return false
	}
	if !st.Ready || st.Via == "" {
		return false
	}
	myName := strings.TrimSpace(nodeName)
	if myName == "" && s.herdr != nil && s.herdr.local != nil {
		myName = strings.TrimSpace(s.herdr.local.Name)
	}
	return myName != "" && strings.EqualFold(strings.TrimSpace(st.Via), myName)
}

func (s *Server) startLarkIMReceiveLoop(ctx context.Context, hubBase, nodeName string) {
	backoff := 5 * time.Second
	standbyWait := 10 * time.Second
	for ctx.Err() == nil {
		bin, ownerOpenID, _, problem := lark.get(false)
		if problem != "" || bin == "" || ownerOpenID == "" {
			larkIMActive.Store(false)
			if sleepCtx(ctx, 2*time.Minute) != nil {
				return
			}
			continue
		}
		if !s.shouldRunLarkIMConsumer(ctx, hubBase, nodeName) {
			larkIMActive.Store(false)
			if sleepCtx(ctx, standbyWait) != nil {
				return
			}
			if standbyWait < 2*time.Minute {
				standbyWait *= 2
			}
			continue
		}
		standbyWait = 10 * time.Second
		started := time.Now()
		err := s.runLarkIMConsumer(ctx, bin, ownerOpenID, hubBase)
		larkIMActive.Store(false)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			backoff = 5 * time.Second
		} else if backoff < 2*time.Minute {
			backoff *= 2
		}
		if err != nil {
			log.Printf("lark im consumer exited: %v (retry in %s)", err, backoff)
		}
		if sleepCtx(ctx, backoff) != nil {
			return
		}
	}
}

func (s *Server) runLarkIMConsumer(ctx context.Context, bin, ownerOpenID, hubBase string) error {
	cmd := exec.CommandContext(ctx, bin, "event", "consume", "im.message.receive_v1", "--as", "bot")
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
			if strings.Contains(line, "[event] ready") && strings.Contains(line, "im.message.receive_v1") {
				larkIMActive.Store(true)
				log.Printf("lark im.message.receive_v1 consumer ready (owner=%s)", ownerOpenID)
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
		go s.handleLarkIMEvent(ctx, bin, ownerOpenID, hubBase, line)
	}
	<-stderrDone
	err = cmd.Wait()
	close(done)
	return err
}

func (s *Server) handleLarkIMEvent(ctx context.Context, bin, ownerOpenID, hubBase, raw string) {
	ev, ok := parseLarkIMEvent(raw)
	if !ok || !isAllowedOwnerLarkDM(ev, ownerOpenID) {
		return
	}
	if !markLarkIMSeen(ev.MessageID, time.Now()) {
		return
	}
	text := extractLarkIMText(ev.MessageType, ev.Content)
	if text == "" {
		return
	}

	// Lightweight non-blocking OK reaction so the owner immediately knows Swag received the DM.
	if bin != "" && ev.MessageID != "" {
		go addLarkReaction(ctx, bin, ev.MessageID, "OK")
	}

	if !s.node && s.sup != nil {
		markLarkDirectReplyActive(time.Now())
		s.applyQuickReply("", text)
		return
	}
	if err := s.forwardLarkInboundDM(ctx, hubBase, ev.MessageID, text); err != nil {
		log.Printf("lark inbound dm forward failed (msg=%s): %v", ev.MessageID, err)
	}
}

func addLarkReaction(ctx context.Context, bin, msgID, emoji string) {
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	payload, _ := json.Marshal(map[string]any{
		"reaction_type": map[string]string{"emoji_type": emoji},
	})
	_ = exec.CommandContext(cctx, bin, "api", "POST", "/open-apis/im/v1/messages/"+msgID+"/reactions", "--as", "bot", "--data", string(payload)).Run()
}

func (s *Server) forwardLarkInboundDM(ctx context.Context, hubBase, msgID, text string) error {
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
	b, _ := json.Marshal(map[string]any{
		"message_id": msgID,
		"text":       text,
	})
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, base+"/api/super/lark/inbound", bytes.NewReader(b))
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
		return fmt.Errorf("hub /api/super/lark/inbound returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// superLarkInbound receives verified owner-only Feishu bot DMs forwarded from
// the Lark node, injects them as authentic human `chat` turns into chat:main,
// and activates fast 2-second Feishu reply mirroring for the next 15 minutes.
func (s *Server) superLarkInbound(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MessageID string `json:"message_id"`
		Text      string `json:"text"`
	}
	if !decode(w, r, &body) {
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "text is required"})
		return
	}
	now := time.Now()
	if body.MessageID != "" && !markLarkIMSeen("hub:"+strings.TrimSpace(body.MessageID), now) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "duplicate": true})
		return
	}
	markLarkDirectReplyActive(now)
	s.applyQuickReply("", text)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
