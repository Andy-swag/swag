package swag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

const larkDirectReplyWindow = 45 * time.Minute

var (
	larkIMActive             atomic.Bool
	larkMentionPlaceholderRe = regexp.MustCompile(`@_user_\d+\s*`)
	errLarkWrongMachine      = errors.New("not the configured Lark machine")
)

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

var errLarkRejected = errors.New("hub rejected inbound message")

func checkLarkResponse(status int) error {
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests {
		return fmt.Errorf("%w (HTTP %d)", errLarkRejected, status)
	}
	if status != http.StatusOK {
		return fmt.Errorf("hub did not acknowledge delivery (HTTP %d)", status)
	}
	return nil
}

type larkInboundDM struct {
	MessageID string `json:"message_id"`
	Text      string `json:"text"`
	Owner     string `json:"owner,omitempty"`
}

// A dropped response is safe to retry because the Hub commits the message ID,
// chat entry and trigger in the same transaction.
func retryLarkDelivery(ctx context.Context, deliver func() error) error {
	for delay := time.Second; ; delay = min(delay*2, time.Minute) {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := deliver()
		if err == nil || errors.Is(err, errLarkWrongMachine) || errors.Is(err, errLarkRejected) || errors.Is(err, errLarkCardUnavailable) {
			return err
		}
		log.Printf("lark inbound delivery failed: %v (retry in %v)", err, delay)
		if err := sleepCtx(ctx, delay); err != nil {
			return err
		}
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

func (q *larkDMInbox) forward(ctx context.Context, dm larkInboundDM) error {
	b, _ := json.Marshal(dm)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.hubBase+"/api/super/lark/inbound", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+q.pair.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := larkHubClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := checkLarkResponse(resp.StatusCode); err != nil {
		return err
	}
	var result struct {
		OK        bool   `json:"ok"`
		MessageID string `json:"message_id"`
	}
	if json.NewDecoder(resp.Body).Decode(&result) != nil || !result.OK || (result.MessageID != "" && result.MessageID != dm.MessageID) {
		return fmt.Errorf("hub did not acknowledge delivery (HTTP %d)", resp.StatusCode)
	}
	return nil
}

func (s *Server) superLarkInbound(w http.ResponseWriter, r *http.Request) {
	_, device := s.identity(r)
	if device == nil || device.Kind != "machine" || device.ID == "" || device.ID == "hub" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "paired Lark machine required"})
		return
	}
	var dm larkInboundDM
	if !decode(w, r, &dm) {
		return
	}
	dm.MessageID, dm.Text = strings.TrimSpace(dm.MessageID), strings.TrimSpace(dm.Text)
	if dm.MessageID == "" || dm.Text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "message_id and text are required"})
		return
	}
	duplicate, err := s.acceptLarkInboundDM(device.ID, dm)
	switch {
	case errors.Is(err, errLarkWrongMachine):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
	case err != nil:
		log.Printf("lark inbound persistence: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "unable to save message"})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "duplicate": duplicate, "message_id": dm.MessageID})
	}
}

func (s *Server) acceptLarkInboundDM(machine string, dm larkInboundDM) (bool, error) {
	sp := s.sup
	sp.mu.Lock()
	defer sp.mu.Unlock()
	want := strings.TrimSpace(sp.st.Settings.LarkMachine)
	if want == "" || want == "hub" || want == "local" {
		want = "hub"
	} else {
		want = s.machineByName(want)
	}
	if machine != want {
		return false, errLarkWrongMachine
	}
	// Recall removes the visible entry but retains the original trigger.
	// Redelivery must not resurrect a recalled instruction.
	key := "lark:dm:" + hashToken(dm.MessageID)
	var duplicate bool
	if err := sp.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM triggers
		WHERE source='chat' AND json_valid(data) AND json_extract(data,'$.key') GLOB 'lark:dm:*'
		AND json_extract(data,'$.key') = ?)`, key).Scan(&duplicate); err != nil || duplicate {
		return duplicate, err
	}

	// Stage the additions separately so a failed commit cannot reach the
	// router or turn a retried delivery into an in-memory duplicate.
	next := *sp.st
	next.Threads = maps.Clone(sp.st.Threads)
	if th := next.Threads[mainThread]; th != nil {
		copied := *th
		next.Threads[mainThread] = &copied
	}
	stage := &Super{st: &next, db: sp.db, deletedTimers: sp.deletedTimers, approvals: sp.approvals}
	e := stage.addEntryLocked("user", mainThread, dm.Text, "", "")
	e.LarkMessageID, e.LarkMachine, e.LarkOwner = dm.MessageID, machine, dm.Owner
	if stage.ingestLocked("chat", mainThread, "you", dm.Text, key, "", e.ID) == nil {
		return true, nil
	}
	if err := stage.flushLocked(); err != nil {
		return false, err
	}
	*sp.st = next
	sp.changed()
	sp.dirty, sp.deletedTimers = false, nil
	return false, nil
}
