package swag

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func TestLarkConsumerReturnsWhenCLIExits(t *testing.T) {
	for _, event := range []string{larkDMEvent, larkCardEvent} {
		t.Run(event, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			var active atomic.Bool
			if err := runLarkConsumer(ctx, "/usr/bin/true", event, &active, nil, func(string) {}); err != nil || ctx.Err() != nil {
				t.Fatalf("consumer must return to the reconnect loop on CLI exit: run=%v ctx=%v", err, ctx.Err())
			}
		})
	}
}

func TestLarkInboundEndpointDedupAndRetry(t *testing.T) {
	if os.Getenv("SWAG_TEST_DM_CHILD") == "1" {
		(&Server{node: true}).startLarkIMReceiveLoop(t.Context(), "", "")
		return
	}
	t.Setenv("SWAG_HOME", t.TempDir())
	srv, ts := newTestPeerHub(t, "LarkBridgeHub")
	code, _ := srv.auths.newCode("machine")
	dev, tok, err := srv.auths.redeem(code, "machine", "Lark Node", "test")
	if err != nil {
		t.Fatal(err)
	}
	pair := nodeConfig{ID: dev.ID, Name: dev.Name, Token: tok, Hub: ts.URL}
	cfg, _ := json.Marshal(pair)
	if err := os.WriteFile(nodeConfigPath(), cfg, 0600); err != nil {
		t.Fatal(err)
	}
	node := &Server{node: true}
	client := &larkDMInbox{pair: pair, hubBase: pair.Hub}
	dm := larkInboundDM{MessageID: "om_dedup_test", Text: "帮我确认任务状态"}
	if err := client.forward(t.Context(), dm); err == nil {
		t.Fatal("unselected node accepted an owner DM")
	}
	srv.sup.mu.Lock()
	srv.sup.st.Settings.LarkMachine = dev.ID
	srv.sup.mu.Unlock()
	if owns, err := srv.larkConsumerOwner(t.Context(), "", ""); err != nil || owns {
		t.Fatalf("Hub must stand down when a node is selected: owned=%v err=%v", owns, err)
	}

	if owns, err := node.larkConsumerOwner(t.Context(), "", "renamed-node"); err != nil || !owns {
		t.Fatalf("selected node should be identified by its paired ID: owned=%v err=%v", owns, err)
	}
	if _, err := srv.sup.db.Exec(`CREATE TRIGGER fail_dm BEFORE INSERT ON entries BEGIN SELECT RAISE(ABORT,'failed test write'); END`); err != nil {
		t.Fatal(err)
	}
	if err := client.forward(t.Context(), dm); err == nil || len(srv.sup.st.Triggers) != 0 || len(srv.sup.st.Entries) != 0 {
		t.Fatalf("uncommitted DM acknowledged or published: %v", err)
	}
	if _, err := srv.sup.db.Exec(`DROP TRIGGER fail_dm`); err != nil {
		t.Fatal(err)
	}
	// The CLI emits exactly once. Kill the node after the transaction but
	// before the HTTP response, then replay from the same private directory.
	sent := fakeLark(t)
	cli := filepath.Join(filepath.Dir(sent), "lark-cli")
	script := `#!/bin/sh
case "$1" in
auth) echo '{"identities":{"bot":{"available":true},"user":{"openId":"ou_test"}}}' ;;
event)
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --jq) filter="$2"; shift ;;
      --output-dir) out="$2"; shift ;;
    esac
    shift
  done
  [ -n "$filter" ] && [ -d "$out" ] || exit 1
  echo '{"message_id":"om_dedup_test","chat_type":"p2p","sender_id":"ou_test","sender_type":"user","message_type":"text","content":"帮我确认任务状态"}' > "$out/1_2_3.json"
  ;;
api) echo OK >> "` + sent + `" ;;
esac
`
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var tries atomic.Int32
	committed := make(chan struct{})
	stop := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			srv.superLark(w, r)
			return
		}
		rec := httptest.NewRecorder()
		srv.superLarkInbound(rec, r)
		if rec.Code != http.StatusOK {
			t.Errorf("hub rejected a DM: HTTP %d", rec.Code)
		}
		switch tries.Add(1) {
		case 1:
			close(committed)
			select {
			case <-r.Context().Done():
			case <-stop:
			}
			return
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case 3:
			writeJSON(w, 200, map[string]any{"ok": true, "message_id": "wrong"})
			return
		}
		if _, err := os.Stat(sent); !os.IsNotExist(err) {
			t.Error("reaction sent before matching Hub acknowledgement")
		}
		w.WriteHeader(rec.Code)
		w.Write(rec.Body.Bytes())
	}))
	defer proxy.Close()
	defer close(stop)
	pair.Hub = proxy.URL
	cfg, _ = json.Marshal(pair)
	if err := os.WriteFile(nodeConfigPath(), cfg, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLarkInboundEndpointDedupAndRetry$")
	child.Env = append(os.Environ(), "SWAG_TEST_DM_CHILD=1")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-committed:
	case <-ctx.Done():
		_ = child.Wait()
		t.Fatal("node did not deliver CLI file before timeout")
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	inbox, err := node.openLarkDMInbox(cli, "ou_test", "", pair)
	if err != nil {
		t.Fatal(err)
	}
	inbox.start(ctx)
	defer inbox.close()
	for {
		if b, err := os.ReadFile(sent); err == nil && string(b) == "OK\n" {
			break
		}
		if sleepCtx(ctx, 20*time.Millisecond) != nil {
			t.Fatalf("no ACK after restart, attempts=%d", tries.Load())
		}
	}
	if files, err := os.ReadDir(inbox.dir); err != nil || len(files) != 0 || tries.Load() != 4 {
		t.Fatalf("expected only matching ACK to clear the inbox, tries=%d err=%v", tries.Load(), err)
	}

	sp := srv.sup
	loaded, err := loadState(sp.db, srv.home)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Triggers) != 1 || len(loaded.Entries) != 1 || loaded.Triggers[0].Source != "chat" || loaded.Triggers[0].Text != dm.Text || loaded.Triggers[0].Ref != loaded.Entries[0].ID {
		t.Fatal("DM must persist exactly one owner turn with a linked trigger")
	}
	sp.mu.Lock()
	sp.st = loaded
	sp.st.Settings.LarkMachine = ""
	sp.mu.Unlock()
	body, _ := json.Marshal(map[string]string{"id": loaded.Entries[0].ID})
	recalled := httptest.NewRecorder()
	srv.superRecall(recalled, httptest.NewRequest(http.MethodPost, "/api/super/recall", bytes.NewReader(body)))
	if recalled.Code != http.StatusOK || len(sp.st.Entries) != 0 {
		t.Fatal("failed to recall owner message")
	}
	sp.flush()
	sp.st.Entries, sp.st.Triggers = nil, nil
	if dup, err := srv.acceptLarkInboundDM("hub", dm); err != nil || !dup || len(sp.st.Triggers) != 0 {
		t.Fatalf("recalled DM lost durable dedup after moving to Hub: duplicate=%v, err=%v", dup, err)
	}
}

func TestLarkDirectReplyRouting(t *testing.T) {
	t.Setenv("SWAG_HOME", t.TempDir())
	sent := fakeLark(t)
	hook := make(chan string, 4)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hook <- string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer webhook.Close()
	srv, _ := newTestPeerHub(t, "PrivateReply")
	sp := srv.sup
	sp.st.Settings.NotifyLark = true
	sp.st.Settings.NotifyWebhook = webhook.URL
	sp.st.Settings.NotifyLevel = "quiet"
	dm := larkInboundDM{MessageID: "om_private", Text: "私人任务", Owner: hashToken("ou_test")}
	if _, err := srv.acceptLarkInboundDM("hub", dm); err != nil {
		t.Fatal(err)
	}
	ref := sp.st.Triggers[0].ID
	sp.Seen("https://hub.invalid")
	sp.notifyAt = time.Now()
	sp.Reply(mainThread, "无关任务", "", nil)
	sp.Reply(mainThread, "私聊结果", ref, nil)
	sp.sendNotifications()
	if got, err := os.ReadFile(sent); err != nil || !bytes.Contains(got, []byte("私聊结果")) || bytes.Contains(got, []byte("无关任务")) || len(hook) != 0 {
		t.Fatalf("quiet+visible fast path should send only the quoted DM to Lark, err=%v", err)
	}

	sp.seenAt, sp.notifyAt = time.Time{}, time.Time{}
	sp.st.Settings.NotifyLevel = "normal"
	sp.Reply(mainThread, "常规通知", "", nil)
	sp.Reply(mainThread, "第二条私聊", ref, nil)
	sp.sendNotifications()
	if len(hook) != 1 {
		t.Fatalf("expected only one mixed batch, got %d", len(hook))
	}
	if body := <-hook; !strings.Contains(body, "常规通知") || strings.Contains(body, "私聊") || strings.Contains(body, dm.Text) {
		t.Fatalf("mixed batch must exclude private replies and quotes from webhook")
	}

	sp.st.Settings.NotifyLark = false
	sp.Reply(mainThread, "只配置 Webhook", ref, nil)
	if len(sp.notifyBuf) != 0 {
		t.Fatal("private reply must not fall back to a webhook")
	}
	sp.st.Settings.NotifyLark = true
	sp.st.Settings.NotifyLevel = "quiet"
	sp.st.Entries[0].At = time.Now().Add(-larkDirectReplyWindow - time.Minute)
	sp.Reply(mainThread, "过期私聊", ref, nil)
	if len(sp.notifyBuf) != 0 {
		t.Fatal("direct reply exemption outlived the individual DM")
	}
}

func TestLarkApprovalChecksCardStateBeforeAcknowledging(t *testing.T) {
	sp := &Super{st: defaultState(t.TempDir())}
	srv := &Server{sup: sp, token: randomToken()}
	sc := approvalScope{Action: "plugin:send", Target: "test-target", PayloadSHA256: hashToken("draft"), ApproveOption: "确认发送"}
	card := func() *Entry {
		e, _ := sp.replyWithApproval(mainThread, "请确认这份草稿", "", []string{"确认发送", "取消"}, false, sc)
		return e
	}
	pick := func(url string) int {
		w := httptest.NewRecorder()
		srv.superQuickReply(w, httptest.NewRequest(http.MethodGet, url, nil))
		return w.Code
	}
	expired := card()
	link := srv.quickReplyURL("https://hub.invalid", expired.ID, sc.ApproveOption)
	sp.approvals.byEnt[expired.ID].ExpiresAt = time.Now().Add(-time.Minute)
	if pick(link) != http.StatusConflict || len(sp.st.Triggers) != 0 {
		t.Fatal("valid signed URL must not acknowledge an expired approval or queue a chat turn")
	}
	custom := card()
	if _, err := srv.acceptLarkReply(custom.ID, sc.ApproveOption, false); err != nil || sp.approvals.byEnt[custom.ID].Status != "revoked" {
		t.Fatal("custom reply input must not grant an approval by matching the button text")
	}
	if pick(srv.quickReplyURL("https://hub.invalid", custom.ID, sc.ApproveOption)) != http.StatusConflict {
		t.Fatal("a later button click cannot turn a free-text response into consent")
	}
	current := card()
	link = srv.quickReplyURL("https://hub.invalid", current.ID, sc.ApproveOption)
	if pick(link) != http.StatusOK || pick(link) != http.StatusOK || len(sp.st.Triggers) != 2 {
		t.Fatal("replaying the same signed choice must not queue a second turn")
	}
	if pick(srv.quickReplyURL("https://hub.invalid", current.ID, "取消")) != http.StatusConflict || len(sp.st.Triggers) != 2 {
		t.Fatal("a different choice on an answered card must not override the first one")
	}
}
