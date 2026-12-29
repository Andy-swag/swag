package swag

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAffirmativeApprovalOptionAllowsRecipientNamesAndBlocksCancel(t *testing.T) {
	for _, okOpt := range []string{
		"确认发送", "确认以我身份发送", "确认发送给 colleague", "确认发到三人小群",
		"确认回复对方", "✅ 确认执行部署", "Confirm send to group", "approve release",
	} {
		if !affirmativeApprovalOption(okOpt) {
			t.Fatalf("expected affirmative approval option to pass: %q", okOpt)
		}
	}
	for _, badOpt := range []string{
		"", "取消", "暂不发送", "不要发", "拒绝", "你结合上下文自行拍板并执行即可",
		"确认取消", "cancel", "reject", "delegate to agent",
	} {
		if affirmativeApprovalOption(badOpt) {
			t.Fatalf("expected non-affirmative option to be rejected: %q", badOpt)
		}
	}
}

func TestApprovalMintHumanAllowsExplicitSendTurnAndBlocksReadOnlyOrTimer(t *testing.T) {
	sp := &Super{st: defaultState(t.TempDir())}
	srv := &Server{sup: sp}
	sha := sha256HexString("hello outbound")
	callMint := func(target string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]string{
			"action":         "plugin:feishu-user-sender:send",
			"target":         target,
			"payload_sha256": sha,
		})
		w := httptest.NewRecorder()
		srv.superApprovalMintHuman(w, httptest.NewRequest(http.MethodPost, "/api/super/approvals/mint-human", bytes.NewReader(b)))
		return w
	}

	// Read-only chat turn must NOT mint.
	sp.Ingest("chat", mainThread, "you", "查看一下当前进展", "", "", "")
	if w := callMint("oc_group1"); w.Code != http.StatusForbidden {
		t.Fatalf("read-only chat turn should be 403, got %d: %s", w.Code, w.Body.String())
	}

	// Explicit negative chat turn must NOT mint.
	sp.Ingest("chat", mainThread, "you", "仅知悉，暂不发群", "", "", "")
	if w := callMint("oc_group1"); w.Code != http.StatusForbidden {
		t.Fatalf("negative chat turn should be 403, got %d: %s", w.Code, w.Body.String())
	}

	// Explicit owner send turn mints a single-use token.
	sp.Ingest("chat", mainThread, "you", "发给群里同步一下进展吧", "", "", "")
	w := callMint("oc_group1")
	if w.Code != http.StatusOK {
		t.Fatalf("explicit send chat turn should be 200, got %d: %s", w.Code, w.Body.String())
	}
	var res struct {
		OK    bool   `json:"ok"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || !res.OK || !strings.HasPrefix(res.Token, "apv_") {
		t.Fatalf("unexpected mint response: %s", w.Body.String())
	}

	// Intervening timer trigger stops inheritance.
	sp.Ingest("timer", mainThread, "timer", "scheduled check", "", "", "")
	if w2 := callMint("oc_group1"); w2.Code != http.StatusForbidden {
		t.Fatalf("intervening timer must block human mint, got %d: %s", w2.Code, w2.Body.String())
	}
}

func TestMsgLifecycleBatchUnquotedReply(t *testing.T) {
	now := time.Now()
	sp := &Super{
		st: &State{
			Entries: []*Entry{
				{ID: "e1", Role: "user", Thread: mainThread, Text: "first question", At: now.Add(-10 * time.Minute)},
				{ID: "e2", Role: "user", Thread: mainThread, Text: "second question", At: now.Add(-9 * time.Minute)},
				{ID: "e3", Role: "swag", Thread: mainThread, Text: "old unquoted", At: now.Add(-8 * time.Minute)},
				{ID: "e4", Role: "swag", Thread: mainThread, Text: "answers both", At: now.Add(-5 * time.Minute)},
			},
			Triggers: []*Trigger{
				{ID: "t1", Source: "chat", Status: "delivered", Ref: "e1", At: now.Add(-10 * time.Minute), DeliveredAt: now.Add(-9 * time.Minute)},
				{ID: "t2", Source: "chat", Status: "delivered", Ref: "e2", At: now.Add(-9 * time.Minute), DeliveredAt: now.Add(-8 * time.Minute)},
			},
		},
	}
	states := sp.computeMsgStatesLocked(now, false)
	if states["e1"] != "" || states["e2"] != "" {
		t.Fatalf("expected both e1 and e2 answered by later unquoted reply e4, got %+v", states)
	}
}

func TestMachineByNameResolvesOfflinePairedDevice(t *testing.T) {
	auth := &Auth{
		devices: map[string]*Device{
			"h1": {ID: "m_abc123", Name: "workstation-1", Kind: "machine"},
		},
	}
	s := &Server{
		herdr: &Herdr{local: &Machine{Local: true}, remote: map[string]*Machine{}},
		auths: auth,
		sup: &Super{
			st: &State{Settings: Settings{LarkMachine: "workstation-1"}},
		},
	}
	if got := s.machineByName("workstation-1"); got != "m_abc123" {
		t.Fatalf("expected offline paired machine ID m_abc123, got %q", got)
	}
	if id, want := s.resolveLarkMachine(); id != "m_abc123" || want != "workstation-1" {
		t.Fatalf("resolveLarkMachine = (%q, %q), want (m_abc123, workstation-1)", id, want)
	}
	s.sup.st.Settings.LarkMachine = "local"
	if id, want := s.resolveLarkMachine(); id != "" || want != "" {
		t.Fatalf("resolveLarkMachine(local) = (%q, %q), want (\"\", \"\")", id, want)
	}
}

func TestPruneOldWorkerReceiptsAndRetireConfirmingWorker(t *testing.T) {
	dir := t.TempDir()
	oldFile := filepath.Join(dir, "0123456789abcdef0123456789abcdef")
	newFile := filepath.Join(dir, "fedcba9876543210fedcba9876543210")
	_ = os.WriteFile(oldFile, []byte("old"), 0600)
	_ = os.WriteFile(newFile, []byte("new"), 0600)
	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	_ = os.Chtimes(oldFile, oldTime, oldTime)
	receiptPruneState.Lock()
	receiptPruneState.last = time.Time{}
	receiptPruneState.Unlock()
	pruneOldWorkerReceipts(dir, time.Now())
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatal("expected >7d receipt file to be pruned")
	}
	if _, err := os.Stat(newFile); err != nil {
		t.Fatal("expected recent receipt file to remain")
	}

	now := time.Now()
	w := &Worker{Name: "w1", CreatedAt: now, BriefID: "t1", Thread: mainThread}
	d := &workerDelivery{Key: workerDeliveryKey{ID: "d1", Worker: "w1", Instance: now, TriggerIDs: []string{"t1", "t2"}}}
	sp := &Super{
		st: &State{
			Workers:          map[string]*Worker{"w1": w},
			Threads:          map[string]*Thread{mainThread: {ID: mainThread, Subscribers: []string{"w1"}}},
			workerDeliveries: map[string]*workerDelivery{"d1": d},
			Triggers: []*Trigger{
				{ID: "t1", Status: "confirming", DeliveryID: "d1", Targets: []string{"w1"}},
				{ID: "t2", Status: "confirming", DeliveryID: "d1", Targets: []string{"w1"}},
			},
		},
		noAgent: map[string]time.Time{},
	}
	sp.retireWorkerTargetsLocked(w)
	if len(sp.st.workerDeliveries) != 0 {
		t.Fatalf("expected workerDeliveries cleaned on retire, got %d", len(sp.st.workerDeliveries))
	}
	if sp.st.Triggers[0].Status != "ignored" || sp.st.Triggers[1].Status != "queued" || !contains(sp.st.Triggers[1].Targets, routerName) {
		t.Fatalf("unexpected trigger states after retire: %+v %+v", sp.st.Triggers[0], sp.st.Triggers[1])
	}
}

func TestLarkInboxDropsEmptyTextEvent(t *testing.T) {
	dir := t.TempDir()
	emptyPath := filepath.Join(dir, "0001.json")
	raw := `{"event_id":"ev1","event_type":"im.message.receive_v1","chat_type":"p2p","sender_type":"user","sender_id":"ou_owner","message_id":"om_empty","message_type":"text","content":"{\"text\":\"@_user_1   \"}"}`
	if err := os.WriteFile(emptyPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	q := &larkDMInbox{dir: dir, owner: "ou_owner"}
	if err := q.drain(context.Background()); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if _, err := os.Stat(emptyPath); !os.IsNotExist(err) {
		t.Fatal("expected empty-text DM event file to be deleted instead of leaking")
	}
}

func TestParseReplyAcceptsTrailingFlagsAndRespectsDoubleDash(t *testing.T) {
	body, err := parseReply([]string{
		"--re", "e22364",
		"下一步你想先做什么？",
		"--opt", "清洗数据",
		"--opt", "先测吞吐",
		"--opt=稍后定",
		"--check",
	}, nil, true)
	if err != nil {
		t.Fatalf("parseReply trailing flags: %v", err)
	}
	if body["text"] != "下一步你想先做什么？" {
		t.Fatalf("expected clean text without --opt, got %q", body["text"])
	}
	opts, _ := body["options"].([]string)
	if len(opts) != 3 || opts[0] != "清洗数据" || opts[1] != "先测吞吐" || opts[2] != "稍后定" {
		t.Fatalf("expected 3 parsed options, got %#v", body["options"])
	}
	if body["check"] != true || body["re"] != "e22364" {
		t.Fatalf("expected check=true re=e22364, got %+v", body)
	}

	// Literal --opt after "--" must stay in text.
	lit, err := parseReply([]string{"--", "用法：swag reply --opt A"}, nil, true)
	if err != nil {
		t.Fatalf("parseReply -- literal: %v", err)
	}
	if lit["text"] != "用法：swag reply --opt A" || lit["options"] != nil {
		t.Fatalf("unexpected literal result: %+v", lit)
	}
}

func TestUncertainWorkerGraceRecheckBeforeAlert(t *testing.T) {
	sp := &Super{st: defaultState(t.TempDir())}
	d := &workerDelivery{Key: workerDeliveryKey{ID: "0123456789abcdef0123456789abcdef", Worker: "w1", TriggerIDs: []string{"t1"}}}
	sp.st.workerDeliveries = map[string]*workerDelivery{d.Key.ID: d}
	sp.st.Triggers = []*Trigger{{ID: "t1", Status: "confirming", DeliveryID: d.Key.ID, Targets: []string{"w1"}}}

	// Initial transient timeout: schedules 10s silent recheck without emitting an error card.
	sp.applyWorkerReceiptLocked(d, workerReceipt{}, context.DeadlineExceeded, "")
	if len(sp.st.Entries) != 0 || d.alerted {
		t.Fatalf("expected silent first grace check, got entries=%d alerted=%v", len(sp.st.Entries), d.alerted)
	}
	if d.nextCheck.IsZero() || time.Until(d.nextCheck) > 12*time.Second {
		t.Fatalf("expected ~10s grace recheck, got %v", time.Until(d.nextCheck))
	}

	// If follow-up check still fails, emit error alert once.
	sp.applyWorkerReceiptLocked(d, workerReceipt{}, context.DeadlineExceeded, "check")
	if len(sp.st.Entries) != 1 || sp.st.Entries[0].Tone != "error" || !d.alerted {
		t.Fatalf("expected single error alert after failed recheck, got %+v", sp.st.Entries)
	}
	// Subsequent failed check does not spam another error entry.
	sp.applyWorkerReceiptLocked(d, workerReceipt{}, context.DeadlineExceeded, "check")
	if len(sp.st.Entries) != 1 {
		t.Fatalf("expected no duplicate error alert, got %d", len(sp.st.Entries))
	}

	// Silent self-heal case: first timeout then check returns received -> zero error/info noise.
	sp2 := &Super{st: defaultState(t.TempDir())}
	d2 := &workerDelivery{Key: workerDeliveryKey{ID: "fedcba9876543210fedcba9876543210", Worker: "w2", TriggerIDs: []string{"t2"}}}
	sp2.st.workerDeliveries = map[string]*workerDelivery{d2.Key.ID: d2}
	sp2.st.Triggers = []*Trigger{{ID: "t2", Status: "confirming", DeliveryID: d2.Key.ID, Targets: []string{"w2"}}}
	sp2.applyWorkerReceiptLocked(d2, workerReceipt{}, context.DeadlineExceeded, "")
	sp2.applyWorkerReceiptLocked(d2, workerReceipt{Status: "received", At: time.Now()}, nil, "check")
	if len(sp2.st.Entries) != 0 || len(sp2.st.workerDeliveries) != 0 {
		t.Fatalf("expected silent auto-heal with 0 entries, got entries=%d deliveries=%d", len(sp2.st.Entries), len(sp2.st.workerDeliveries))
	}
}

func TestThoughtSummaryNotMisclassifiedAsVerificationBlock(t *testing.T) {
	thought := "○ Thought for 10.8s (Timer expiration triggers review of run dv-f42b1e80 for DP2 v67. Verification required on batch output.) ● Ran (swag spawn ...)"
	if isAgentFatalError(thought) || isPermanentAuthBlock(thought) {
		t.Fatalf("agent thought summary must not trigger fatal/auth block: %q", thought)
	}
	prose := "Verification required on downstream parquet shards before merge."
	if isVerificationRequiredError(prose) {
		t.Fatalf("ordinary task prose must not match verificationReqRe: %q", prose)
	}
	for _, realErr := range []string{
		"Error: Verification Required — please verify your account in browser",
		"⚠ Verification Required: visit https://accounts.google.com/verify",
		"Account verification required to continue",
	} {
		if !isVerificationRequiredError(realErr) || !isPermanentAuthBlock(realErr) {
			t.Fatalf("real verification block must still match: %q", realErr)
		}
	}
}
