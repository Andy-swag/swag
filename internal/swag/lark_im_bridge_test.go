package swag

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestLarkIMBridgeParseAndOwnerGate(t *testing.T) {
	ownerID := "ou_owner_test_1234"

	// Valid owner p2p text message.
	raw := `{"message_id":"om_123","chat_id":"oc_p2p","chat_type":"p2p","sender_id":"ou_owner_test_1234","sender_type":"user","message_type":"text","content":"帮我看下产线进度"}`
	ev, ok := parseLarkIMEvent(raw)
	if !ok {
		t.Fatalf("parseLarkIMEvent failed")
	}
	if !isAllowedOwnerLarkDM(ev, ownerID) {
		t.Fatalf("expected owner p2p message allowed")
	}
	if got := extractLarkIMText(ev.MessageType, ev.Content); got != "帮我看下产线进度" {
		t.Fatalf("unexpected text: %q", got)
	}

	// JSON-wrapped text with mention placeholder is unwrapped & stripped.
	if got := extractLarkIMText("text", `{"text":"@_user_1 查一下任务"}`); got != "查一下任务" {
		t.Fatalf("expected unwrapped text, got %q", got)
	}

	// Reject non-owner, group chats, and bot echoes (fail-closed).
	stranger := ev
	stranger.SenderID = "ou_stranger"
	if isAllowedOwnerLarkDM(stranger, ownerID) {
		t.Fatalf("stranger must be rejected")
	}
	grp := ev
	grp.ChatType = "group"
	if isAllowedOwnerLarkDM(grp, ownerID) {
		t.Fatalf("group chat must be rejected")
	}
	botMsg := ev
	botMsg.SenderType = "bot"
	if isAllowedOwnerLarkDM(botMsg, ownerID) {
		t.Fatalf("bot echo must be rejected")
	}
}

func TestLarkInboundEndpointDedupAndFastReplyWindow(t *testing.T) {
	srv, ts := newTestPeerHub(t, "LarkBridgeHub")
	larkDirectReplyUntil.Store(0)

	body, _ := json.Marshal(map[string]string{
		"message_id": "om_dedup_test_001",
		"text":       "从飞书私聊发给 Sasuke 的消息",
	})
	send := func() (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/super/lark/inbound", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+srv.token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post lark inbound: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	code1, out1 := send()
	if code1 != http.StatusOK || out1["ok"] != true {
		t.Fatalf("first send failed: %d %+v", code1, out1)
	}
	if !larkDirectReplyActive(time.Now()) {
		t.Fatalf("expected fast Feishu reply window active after inbound DM")
	}
	srv.sup.mu.Lock()
	trigCount1 := len(srv.sup.st.Triggers)
	lastTrig := srv.sup.st.Triggers[trigCount1-1]
	srv.sup.mu.Unlock()
	if lastTrig.Source != "chat" || lastTrig.Text != "从飞书私聊发给 Sasuke 的消息" {
		t.Fatalf("expected authentic chat trigger, got %+v", lastTrig)
	}

	// Duplicate message_id must be deduplicated without adding a second trigger.
	code2, out2 := send()
	if code2 != http.StatusOK || out2["duplicate"] != true {
		t.Fatalf("expected duplicate=true on replay, got %d %+v", code2, out2)
	}
	srv.sup.mu.Lock()
	trigCount2 := len(srv.sup.st.Triggers)
	srv.sup.mu.Unlock()
	if trigCount2 != trigCount1 {
		t.Fatalf("duplicate message_id created extra trigger (%d -> %d)", trigCount1, trigCount2)
	}

	// Verify quiet mode still enqueues plain Swag replies during active Feishu DM window.
	srv.sup.mu.Lock()
	srv.sup.st.Settings.NotifyLark = true
	srv.sup.st.Settings.NotifyLevel = "quiet"
	srv.sup.notifyBuf = nil
	srv.sup.queueNotifyLocked("swag", "已查清改写池状态", "", nil, false)
	gotActive := len(srv.sup.notifyBuf)
	larkDirectReplyUntil.Store(0)
	srv.sup.notifyBuf = nil
	srv.sup.queueNotifyLocked("swag", "普通安静消息", "", nil, false)
	gotQuiet := len(srv.sup.notifyBuf)
	srv.sup.mu.Unlock()
	if gotActive != 1 {
		t.Fatalf("expected plain swag reply enqueued during active Feishu DM window, got %d", gotActive)
	}
	if gotQuiet != 0 {
		t.Fatalf("expected plain swag reply suppressed in quiet mode outside Feishu DM window, got %d", gotQuiet)
	}
}
