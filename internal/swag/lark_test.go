package swag

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fake lark-cli: says who is logged in, and writes what it was asked to send.
func fakeLark(t *testing.T) string {
	dir := t.TempDir()
	sent := filepath.Join(dir, "sent")
	script := `#!/bin/sh
if [ "$1" = auth ]; then echo '{"identities":{"bot":{"available":true},"user":{"openId":"ou_test","userName":"T"}}}'; exit 0; fi
printf '%s\n' "$@" >> "` + sent + `"
`
	if err := os.WriteFile(filepath.Join(dir, "lark-cli"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	binCache.Delete("lark-cli")
	lark.get(true)
	t.Cleanup(func() { binCache.Delete("lark-cli"); lark.get(true) })
	return sent
}

func TestLarkNotify(t *testing.T) {
	sent := fakeLark(t)
	sp := &Super{st: &State{Settings: Settings{NotifyLark: true, NotifyLevel: "normal"}}}

	// Looking at Swag: held back.
	sp.Seen("http://hub:7788")
	sp.queueNotifyLocked("swag", "做完了", "", nil, false)
	sp.sendNotifications()
	if _, err := os.Stat(sent); err == nil {
		t.Fatal("sent while you were looking")
	}

	// Away: sent, as the bot, to the logged-in user, with a link.
	sp.seenAt = time.Now().Add(-5 * time.Minute)
	sp.notifyAt = time.Time{}
	sp.queueNotifyLocked("swag", "报告：都好了", "", nil, false)
	sp.sendNotifications()
	b, err := os.ReadFile(sent)
	if err != nil {
		t.Fatal("nothing sent")
	}
	got := string(b)
	wantURL := `"default_url":"http://hub:7788/?lk_mobile_jump_to_browser=true&lk_jump_to_browser=true#/swag"`
	for _, want := range []string{"--as\nbot", "--user-id\nou_test", "--msg-type\ninteractive", `"schema":"2.0"`, "报告：都好了", wantURL} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "做完了") {
		t.Error("the held-back message went out later")
	}
}

func TestLarkJumpURLAndTextFallback(t *testing.T) {
	cases := map[string]string{
		"":                                    "",
		"http://hub:7788/#/swag":            "http://hub:7788/?lk_mobile_jump_to_browser=true&lk_jump_to_browser=true#/swag",
		"http://hub:7788":                     "http://hub:7788/?lk_mobile_jump_to_browser=true&lk_jump_to_browser=true",
		"https://swag.example/app?x=1#/p/2": "https://swag.example/app?x=1&lk_mobile_jump_to_browser=true&lk_jump_to_browser=true#/p/2",
	}
	for in, want := range cases {
		got := larkJumpURL(in)
		if got != want {
			t.Fatalf("larkJumpURL(%q) = %q, want %q", in, got, want)
		}
		// Idempotent when called a second time.
		if got2 := larkJumpURL(got); got2 != want {
			t.Fatalf("second larkJumpURL(%q) = %q, want %q", got, got2, want)
		}
	}

	// Plain-text fallback when interactive card is rejected also carries jump params.
	dir := t.TempDir()
	sent := filepath.Join(dir, "sent")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = auth ]; then echo '{\"identities\":{\"bot\":{\"available\":true},\"user\":{\"openId\":\"ou_test\",\"userName\":\"T\"}}}'; exit 0; fi\n" +
		"for a in \"$@\"; do if [ \"$a\" = interactive ]; then echo 'card rejected' >&2; exit 1; fi; done\n" +
		"printf '%s\\n' \"$@\" >> \"" + sent + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "lark-cli"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	binCache.Delete("lark-cli")
	lark.get(true)
	t.Cleanup(func() { binCache.Delete("lark-cli"); lark.get(true) })

	if err := larkSend([]notice{{text: "降级纯文本"}}, "http://hub:7788/#/swag"); err != nil {
		t.Fatalf("larkSend fallback err = %v", err)
	}
	b, err := os.ReadFile(sent)
	if err != nil {
		t.Fatal(err)
	}
	wantLine := "打开 Swag：http://hub:7788/?lk_mobile_jump_to_browser=true&lk_jump_to_browser=true#/swag"
	if !strings.Contains(string(b), wantLine) {
		t.Fatalf("plain-text fallback missing %q in:\n%s", wantLine, string(b))
	}
}

func TestCardSummary(t *testing.T) {
	got := cardSummary([]notice{{text: "写完了"}, {tone: "blocked", text: "测试：**fix-flaky-test** 在等你批准 `go test`"}, {text: "### 后面的"}})
	if want := "测试：fix-flaky-test 在等你批准 go test"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := cardSummary([]notice{{text: "\n- **完成**：好了"}}); got != "完成：好了" {
		t.Errorf("got %q", got)
	}
}

func TestQuote(t *testing.T) {
	sp := &Super{st: &State{Workers: map[string]*Worker{"rn": {Name: "rn", Task: "写发布说明"}}}}
	sp.st.Entries = []*Entry{{ID: "e1", Role: "user", Text: "查一下分页\n\n附件：\n/x/a.png\n\n[The human picked where this runs: spawn with --kind codex]"}}
	sp.st.Triggers = []*Trigger{
		{ID: "t1", Source: "chat", Ref: "e1"},
		{ID: "t2", Source: "worker", From: "rn", Ref: "rn"},
		{ID: "t3", Source: "timer", Text: "每天看一眼 CI"},
	}
	cases := map[string]string{"#t1": "你：查一下分页 📎", "e1": "你：查一下分页 📎", "t2": "rn：写发布说明", "t3": "定时：每天看一眼 CI"}
	for id, want := range cases {
		q := sp.quoteLocked(id)
		if q == nil || q.line() != want {
			t.Errorf("%s: got %+v, want %q", id, q, want)
		}
	}
	if sp.quoteLocked("t99") != nil || sp.quoteLocked("") != nil {
		t.Error("unknown ids should give no quote")
	}
}

func TestSwagQuote(t *testing.T) {
	sp := &Super{st: &State{Entries: []*Entry{{ID: "e1", Role: "swag", Text: "要我开 PR 吗？"}, {ID: "e2", Role: "user", Text: "x"}}}}
	if q := sp.deckQuoteLocked("e1"); q == nil || q.line() != "Swag：要我开 PR 吗？" {
		t.Errorf("got %+v", q)
	}
	if sp.deckQuoteLocked("e2") != nil || sp.deckQuoteLocked("") != nil {
		t.Error("only Swag's messages are quoted")
	}
}

func TestLarkCardCustomPromptFormAndCallbackParse(t *testing.T) {
	prev := larkCallbackActive.Swap(true)
	t.Cleanup(func() { larkCallbackActive.Store(prev) })

	card := larkCard([]notice{{
		text:    "测试已通过，是否发布？",
		entryID: "e88",
		options: []string{"批准发布", "暂缓"},
	}}, "http://hub:7788/#/swag")
	for _, want := range []string{`"tag":"form"`, `"tag":"input"`, `"name":"reply_e88_0"`, `"form_action_type":"submit"`, `"type":"callback"`} {
		if !strings.Contains(card, want) {
			t.Fatalf("expected %s in card JSON: %s", want, card)
		}
	}

	rawForm := `{"event_id":"ev1","token":"tok1","action_tag":"button","form_value":"{\"reply_e88_0\":\"先改下版本号再发布\"}"}`
	act, ok := parseLarkCardAction(rawForm)
	if !ok || act.Re != "e88" || act.Text != "先改下版本号再发布" || act.Token != "tok1" {
		t.Fatalf("unexpected parsed form action: ok=%v act=%+v", ok, act)
	}
	if !strings.Contains(act.Summary, "测试已通过") {
		t.Fatalf("expected cached summary for e88, got %q", act.Summary)
	}

	rawBtn := `{"event_id":"ev2","token":"tok2","action_tag":"button","action_value":"{\"re\":\"e88\",\"opt\":\"批准发布\",\"summary\":\"s\"}"}`
	act2, ok := parseLarkCardAction(rawBtn)
	if !ok || act2.Re != "e88" || act2.Text != "批准发布" {
		t.Fatalf("unexpected parsed button action: ok=%v act=%+v", ok, act2)
	}
}

func TestSplitLarkBatchesSeparatesInteractiveItems(t *testing.T) {
	// Plain info notices stay coalesced in one card.
	plain := []notice{{text: "任务 A 完成"}, {text: "任务 B 完成"}}
	if got := splitLarkBatches(plain); len(got) != 1 || len(got[0]) != 2 {
		t.Fatalf("plain notices should stay in 1 card, got %d batches", len(got))
	}
	// Summary + 1 interactive item stays in 1 card.
	single := []notice{{text: "早报"}, {text: "待办 1", entryID: "e1", options: []string{"做", "跳过"}}}
	if got := splitLarkBatches(single); len(got) != 1 || len(got[0]) != 2 {
		t.Fatalf("single interactive item should stay in 1 card, got %d batches", len(got))
	}
	// Summary + 3 interactive items split into 1 summary card + 3 standalone interactive cards.
	multi := []notice{
		{text: "整理记忆完成"},
		{text: "可做成 skill：A", entryID: "e1", options: []string{"做成 skill", "先不用"}},
		{text: "可固化脚本：B", entryID: "e2", options: []string{"派人固化", "先不用"}},
		{text: "可更新文档：C", entryID: "e3", options: []string{"派人更新", "先不用"}},
	}
	batches := splitLarkBatches(multi)
	if len(batches) != 4 {
		t.Fatalf("expected 4 cards (1 summary + 3 interactive), got %d", len(batches))
	}
	for i := 1; i <= 3; i++ {
		if len(batches[i]) != 1 || !batches[i][0].needsYou() {
			t.Fatalf("batch %d should be 1 standalone interactive card, got %+v", i, batches[i])
		}
	}
}

func TestLarkCardPartialUpdatePreservesOtherItems(t *testing.T) {
	prev := larkCallbackActive.Swap(true)
	t.Cleanup(func() { larkCallbackActive.Store(prev) })

	ns := []notice{
		{text: "待办一：发布版本", entryID: "e201", options: []string{"批准", "暂缓"}},
		{text: "待办二：补写文档", entryID: "e202", options: []string{"派人写", "跳过"}},
	}
	initial := larkCard(ns, "http://hub:7788/#/swag")
	if !strings.Contains(initial, `"cid":"c`) {
		t.Fatalf("expected card state cid embedded in callback buttons: %s", initial)
	}

	// Answering e201 must keep e202 and its buttons intact, with orange remaining header.
	afterFirst, ok := markLarkCardAnswered("", "e201", "批准")
	if !ok {
		t.Fatalf("expected card state lookup by entryID e201")
	}
	for _, want := range []string{"还有 1 项待确认", `"template":"orange"`, "已确认：「批准」", "待办二：补写文档", `"opt":"派人写"`} {
		if !strings.Contains(afterFirst, want) {
			t.Fatalf("after first confirm missing %q in:\n%s", want, afterFirst)
		}
	}
	if strings.Contains(afterFirst, `"opt":"批准"`) {
		t.Fatalf("confirmed item e201 should no longer render action buttons:\n%s", afterFirst)
	}

	// Answering e202 flips card green while keeping both items' confirmations visible.
	afterSecond, ok := markLarkCardAnswered("", "e202", "派人写")
	if !ok {
		t.Fatalf("expected card state lookup by entryID e202")
	}
	for _, want := range []string{`"title":{"content":"已确认"`, `"template":"green"`, "已确认：「批准」", "已确认：「派人写」"} {
		if !strings.Contains(afterSecond, want) {
			t.Fatalf("after second confirm missing %q in:\n%s", want, afterSecond)
		}
	}
}

func TestSwagActionSyncsAndPatchesLarkCard(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SWAG_HOME", dir)
	patchLog := filepath.Join(dir, "patch.log")
	script := `#!/bin/sh
if [ "$1" = auth ]; then
  echo '{"identities":{"bot":{"available":true},"user":{"openId":"ou_test","userName":"T"}}}'
  exit 0
fi
if [ "$1" = im ] && [ "$2" = "+messages-send" ]; then
  echo '{"message_id":"om_msg_999","chat_id":"oc_1"}'
  exit 0
fi
if [ "$1" = im ] && [ "$2" = "messages" ] && [ "$3" = "patch" ]; then
  printf '%s\n' "$@" >> "` + patchLog + `"
  echo '{"code":0}'
  exit 0
fi
`
	if err := os.WriteFile(filepath.Join(dir, "lark-cli"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	binCache.Delete("lark-cli")
	lark.get(true)
	prevCB := larkCallbackActive.Swap(true)
	t.Cleanup(func() {
		larkCallbackActive.Store(prevCB)
		binCache.Delete("lark-cli")
		lark.get(true)
	})

	if err := larkSend([]notice{
		{text: "是否发布 v1.0？", entryID: "e501", options: []string{"同意发布", "暂缓"}},
		{tone: "blocked", text: "build-job 等你确认", entryID: "e502", ref: "build-job"},
	}, "http://hub:7788/#/swag"); err != nil {
		t.Fatalf("larkSend err = %v", err)
	}

	// Simulate node restart: force reload from persisted lark-cards.json.
	larkCardStateMu.Lock()
	larkCardLoaded = false
	larkCardStates = map[string]*larkCardState{}
	larkCardByRe = map[string]string{}
	larkCardStateMu.Unlock()

	if n := larkResolveCards(t.Context(), []string{"e501", "blocked:build-job"}, "已在 Swag 回复：同意发布"); n != 2 {
		t.Fatalf("expected 2 cards patched after reload, got %d", n)
	}
	// Idempotent: resolving already-answered keys must not patch again.
	if n := larkResolveCards(t.Context(), []string{"e501", "blocked:build-job"}, "已在 Swag 回复：同意发布"); n != 0 {
		t.Fatalf("expected 0 duplicate patches, got %d", n)
	}

	b, err := os.ReadFile(patchLog)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, want := range []string{"--message-id\nom_msg_999", `\"title\":{\"content\":\"已确认\"`, "已在 Swag 回复：同意发布", `\"template\":\"green\"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("patch log missing %q:\n%s", want, got)
		}
	}
}

func TestLarkCardIncludesDelegateButtonExceptApprovalGates(t *testing.T) {
	prev := larkCallbackActive.Swap(true)
	t.Cleanup(func() { larkCallbackActive.Store(prev) })

	// Normal 2+ option question must include the "你决定" delegate button matching Web UI.
	normal := larkCard([]notice{{
		text:    "发现预警，怎么处理？",
		entryID: "e9101",
		options: []string{"修掉误报", "暂不处理"},
	}}, "http://hub:7788/#/swag")
	for _, want := range []string{`"content":"你决定"`, `"opt":"` + larkDelegateReplyText + `"`} {
		if !strings.Contains(normal, want) {
			t.Fatalf("expected delegate button %q in normal card:\n%s", want, normal)
		}
	}

	// Explicit human send/delete approval gate must NOT offer "你决定".
	approval := larkCard([]notice{{
		text:    "请确认是否发送",
		entryID: "e9102",
		options: []string{"确认以我身份发送", "取消"},
	}}, "http://hub:7788/#/swag")
	if strings.Contains(approval, `"content":"你决定"`) {
		t.Fatalf("approval card must not include delegate button:\n%s", approval)
	}

	// The policy survives the Hub → node wire format even without a sensitive label,
	// while still allowing free-text feedback (which revokes the pending approval).
	scoped := wireToNotices(noticesToWire([]notice{{text: "确认这条草稿", entryID: "e9104", options: []string{"同意", "再看看"}, approval: true}}))
	scopedCard := larkCard(scoped, "")
	if strings.Contains(scopedCard, `"content":"你决定"`) {
		t.Fatal("approval metadata must suppress delegation on remote cards")
	}
	for _, want := range []string{`"tag":"form"`, `"name":"reply_e9104_0"`, `不会触发发送`} {
		if !strings.Contains(scopedCard, want) {
			t.Fatalf("approval card missing custom reply form %q:\n%s", want, scopedCard)
		}
	}

	// Single-option card must NOT offer "你决定".
	single := larkCard([]notice{{
		text:    "单项确认",
		entryID: "e9103",
		options: []string{"知道了"},
	}}, "http://hub:7788/#/swag")
	if strings.Contains(single, `"content":"你决定"`) {
		t.Fatalf("single-option card must not include delegate button:\n%s", single)
	}
}

func TestSendNotificationsDropsResolvedBufferedOptions(t *testing.T) {
	sent := fakeLark(t)
	sp := &Super{
		st: &State{
			Entries: []*Entry{
				{ID: "e1", Role: "swag", Thread: mainThread, Text: "需要调整吗？", Options: []string{"核对", "忽略"}},
				{ID: "e2", Role: "user", Thread: mainThread, Text: "核对", Re: &Quote{Entry: "e1"}},
			},
			Dismissed: map[string]bool{},
			Settings:  Settings{NotifyLark: true},
		},
		notifyBuf: []notice{
			{tone: "swag", text: "需要调整吗？", entryID: "e1", options: []string{"核对", "忽略"}},
		},
		notifyAt: time.Now().Add(-30 * time.Second),
	}
	sp.sendNotifications()
	if len(sp.notifyBuf) != 0 {
		t.Fatalf("expected notifyBuf cleared, got %d", len(sp.notifyBuf))
	}
	if _, err := os.Stat(sent); err == nil {
		t.Fatalf("resolved buffered option notice must not be sent to Lark")
	}
}

func TestAttachLarkCardMessageIDPatchesEarlyResolveAndDedupesCallback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	prevCB := larkCallbackActive.Swap(true)
	t.Cleanup(func() { larkCallbackActive.Store(prevCB) })
	larkCardStateMu.Lock()
	larkCardLoaded = false
	larkCardStates = map[string]*larkCardState{}
	larkCardByRe = map[string]string{}
	larkCardStateMu.Unlock()
	larkCardSeenMu.Lock()
	larkCardSeen = map[string]time.Time{}
	larkCardSeenMu.Unlock()

	sentLog := fakeLark(t)
	_, cid := larkCardWithID([]notice{{
		text:    "是否立即发布 v60？",
		entryID: "e9201",
		options: []string{"立即发布", "暂缓"},
	}}, "http://hub:7788/#/swag")

	// User answered on Web UI 1s later while lark-cli send was still in flight (MessageID empty).
	if n := larkResolveCards(t.Context(), []string{"e9201"}, "已在 Swag 回复：立即发布"); n != 0 {
		t.Fatalf("expected 0 immediate patches before MessageID arrives, got %d", n)
	}

	// Send finishes and attaches MessageID -> must immediately patch the card to green!
	attachLarkCardMessageID(cid, "om_early_race_9201")
	b, err := os.ReadFile(sentLog)
	if err != nil {
		t.Fatalf("expected early-resolve patch call, got read err: %v", err)
	}
	got := string(b)
	for _, want := range []string{"--message-id\nom_early_race_9201", "已在 Swag 回复：立即发布", `\"template\":\"green\"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("early-resolve patch missing %q:\n%s", want, got)
		}
	}

	// A delayed Feishu callback for the already-answered e9201 must NOT forward to Hub,
	// and should only refresh the stale card token with the prior confirmation.
	rawEvent := `{"event_id":"ev_dup_9201","token":"tok_dup_9201","action_tag":"button","action_value":"{\"cid\":\"` + cid + `\",\"re\":\"e9201\",\"opt\":\"立即发布\"}"}`
	var srv Server
	srv.node = true
	srv.handleLarkCardEvent(t.Context(), "lark-cli", "http://127.0.0.1:1", rawEvent)
	b2, err := os.ReadFile(sentLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b2), "tok_dup_9201") || !strings.Contains(string(b2), "已在 Swag 回复：立即发布") {
		t.Fatalf("expected duplicate callback to refresh card with prior answer:\n%s", string(b2))
	}
}
