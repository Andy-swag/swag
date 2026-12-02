package swag

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNextEscalationHintLadder(t *testing.T) {
	cases := []struct {
		name string
		w    *Worker
		want string
	}{
		{"pool-fast", &Worker{Model: "tier-fast", AuthProfile: "swag-pool"}, "--auth-profile swag-pool --model tier-standard"},
		{"pool-standard", &Worker{Model: "tier-standard", AuthProfile: "swag-pool"}, "--auth-profile swag-pool --model tier-strong"},
		{"effort-low", &Worker{Model: "gpt-6.2-astra", Effort: "low"}, "--effort medium"},
		{"effort-medium", &Worker{Model: "gpt-6.2-astra", Effort: "medium"}, "--effort high"},
		{"effort-from-run", &Worker{Run: &[2]string{"gpt-6.2-astra", "high"}}, "--effort xhigh"},
	}
	for _, tc := range cases {
		if got := nextEscalationHint(tc.w); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDirectCodexExternalLookup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	sessID := "019a0000-0000-7000-8000-000000000099"
	dir := filepath.Join(home, ".codex", "sessions", "2026", "11", "26")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(dir, "rollout-2026-11-26-"+sessID+".jsonl")
	line := `{"type":"session_meta","payload":{"id":"` + sessID + `","cwd":"/tmp/demo-project"}}` + "\n"
	if err := os.WriteFile(rollout, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	// Ensure warm cache is empty so direct lookup path is exercised.
	externalCache.Lock()
	externalCache.at = time.Time{}
	externalCache.list = nil
	externalCache.Unlock()

	s := &Server{home: home}
	got := s.viewableByID("cx-" + sessID)
	if got == nil {
		t.Fatalf("expected direct Codex lookup to resolve cx-%s", sessID)
	}
	if got.path != rollout || got.Cwd != "/tmp/demo-project" || !got.desktop {
		t.Fatalf("unexpected resolved external session: %+v", got)
	}
}

func TestMemoryZipExportAndImportMergeReplace(t *testing.T) {
	srcDir := filepath.Join(t.TempDir(), "memory")
	if err := os.MkdirAll(filepath.Join(srcDir, "notes"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(srcDir, "instructions.md"), []byte("# Rules\nUse medium.\n"), 0o600)
	_ = os.WriteFile(filepath.Join(srcDir, "notes", "index.md"), []byte("- a.md\n"), 0o600)
	_ = os.WriteFile(filepath.Join(srcDir, "messages.md"), []byte("hub-managed\n"), 0o600)

	var buf bytes.Buffer
	n, err := exportMemoryZip(srcDir, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("expected 2 exported files (excluding messages.md), got %d", n)
	}

	// Append a malicious zip-slip entry and ensure it is skipped safely.
	var badBuf bytes.Buffer
	zw := zip.NewWriter(&badBuf)
	zr, _ := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	for _, f := range zr.File {
		w, _ := zw.Create(f.Name)
		rc, _ := f.Open()
		_, _ = bytes.NewBuffer(nil).ReadFrom(rc)
		rc.Close()
		rc2, _ := f.Open()
		b, _ := os.ReadFile(filepath.Join(srcDir, strings.TrimPrefix(f.Name, "memory/")))
		rc2.Close()
		_, _ = w.Write(b)
	}
	ew, _ := zw.Create("../escape.md")
	_, _ = ew.Write([]byte("bad"))
	_ = zw.Close()

	dstDir := filepath.Join(t.TempDir(), "memory")
	_ = os.MkdirAll(filepath.Join(dstDir, "notes"), 0o700)
	_ = os.WriteFile(filepath.Join(dstDir, "instructions.md"), []byte("# Rules\nOld.\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dstDir, "notes", "local-only.md"), []byte("keep in merge\n"), 0o600)

	dry, err := importMemoryZip(dstDir, badBuf.Bytes(), false, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.Added) != 1 || len(dry.Updated) != 1 || len(dry.Skipped) != 1 {
		t.Fatalf("unexpected dry-run diff: %+v", dry)
	}
	// Dry-run must not mutate disk.
	if b, _ := os.ReadFile(filepath.Join(dstDir, "instructions.md")); string(b) != "# Rules\nOld.\n" {
		t.Fatalf("dry-run modified file on disk")
	}

	// Merge keeps local-only.md.
	merged, err := importMemoryZip(dstDir, badBuf.Bytes(), false, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Removed) != 0 {
		t.Fatalf("merge should not remove files: %+v", merged)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "notes", "local-only.md")); err != nil {
		t.Fatalf("merge removed local-only.md")
	}

	// Replace removes local-only.md.
	rep, err := importMemoryZip(dstDir, badBuf.Bytes(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Removed) != 1 || rep.Removed[0] != "notes/local-only.md" {
		t.Fatalf("expected replace to remove notes/local-only.md, got %+v", rep)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "notes", "local-only.md")); !os.IsNotExist(err) {
		t.Fatalf("expected notes/local-only.md deleted on replace")
	}
}

func TestReadCursorMonotonicPersistence(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	st := defaultState(dir)
	sp := &Super{db: db, st: st, subs: map[chan struct{}]bool{}}
	s := &Server{sup: sp}

	post := func(payload string) string {
		req := httptest.NewRequest("POST", "/api/super/read", strings.NewReader(payload))
		rec := httptest.NewRecorder()
		s.superReadCursor(rec, req)
		if rec.Code != 200 {
			t.Fatalf("read cursor status %d: %s", rec.Code, rec.Body.String())
		}
		var out struct {
			ReadCursor string `json:"read_cursor"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.ReadCursor
	}

	if got := post(`{"cursor":"e120"}`); got != "e120" {
		t.Fatalf("want e120, got %q", got)
	}
	if got := post(`{"cursor":"e90"}`); got != "e120" {
		t.Fatalf("backward cursor should be ignored without force, got %q", got)
	}
	if got := post(`{"cursor":"e155"}`); got != "e155" {
		t.Fatalf("want e155, got %q", got)
	}

	if err := saveState(db, sp.st, nil); err != nil {
		t.Fatal(err)
	}
	reloaded, err := loadState(db, dir)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ReadCursor != "e155" {
		t.Fatalf("expected persisted ReadCursor e155, got %q", reloaded.ReadCursor)
	}
}

func TestParseApprovalStripsTickingWorkingLine(t *testing.T) {
	s1 := "Queued follow-up inputs?\nRan check command\n• Working (8m 16s · esc to interrupt)\n1 question shift+← to answer"
	s2 := "Queued follow-up inputs?\nRan check command\n• Working (8m 17s · esc to interrupt)\n1 question shift+← to answer"
	a1 := parseApproval(s1)
	a2 := parseApproval(s2)
	if a1.Question != a2.Question {
		t.Fatalf("ticking working line should not change approval question:\n a1=%q\n a2=%q", a1.Question, a2.Question)
	}
	if strings.Contains(a1.Question, "Working (8m") {
		t.Fatalf("expected Working timer line stripped from question, got %q", a1.Question)
	}
}

func TestCodexQueueSendInvokesOfficialCLI(t *testing.T) {
	dir := t.TempDir()
	codexHome := filepath.Join(dir, ".codex")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "queue_1.sqlite"), []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "codex-args.txt")
	fakeBin := filepath.Join(dir, "codex")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + logPath + "\"\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", codexHome)
	binCache.Delete("codex")
	t.Cleanup(func() { binCache.Delete("codex") })

	s := &Server{home: dir}
	if !s.hasCodexQueue() {
		t.Fatalf("expected hasCodexQueue() to detect queue_1.sqlite + codex bin")
	}
	if err := s.codexQueueSend(t.Context(), "01a0bd9b-0000-7000-8000-000000000001", "hello from swag", true); err != nil {
		t.Fatalf("codexQueueSend err = %v", err)
	}
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, want := range []string{"queue", "--thread", "01a0bd9b-0000-7000-8000-000000000001", "--message", "hello from swag", "--resume"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in codex queue args:\n%s", want, got)
		}
	}
}

func TestShouldRestartWedgedRouter(t *testing.T) {
	resetWatchdogState()
	t.Cleanup(resetWatchdogState)

	t0 := time.Date(2026, 11, 27, 4, 5, 0, 0, time.UTC)
	if shouldRestartWedgedRouter(t0, true) {
		t.Fatalf("should not restart on first wedged observation")
	}
	if shouldRestartWedgedRouter(t0.Add(3*time.Minute), true) {
		t.Fatalf("should not restart before 4m threshold")
	}
	if !shouldRestartWedgedRouter(t0.Add(4*time.Minute+time.Second), true) {
		t.Fatalf("expected restart once wedged > 4m")
	}
	// Cooldown prevents thrash-looping for 15m.
	if shouldRestartWedgedRouter(t0.Add(5*time.Minute), true) || shouldRestartWedgedRouter(t0.Add(10*time.Minute), true) {
		t.Fatalf("expected 15m cooldown after wedged restart")
	}
	// Clearing wedged resets timer cleanly.
	if shouldRestartWedgedRouter(t0.Add(20*time.Minute), false) {
		t.Fatalf("healthy router must not restart")
	}
}

func TestAgentStopLineSurfaces401EvenInFallbackSummary(t *testing.T) {
	screen := "■ unexpected status 401 Unauthorized: {\"detail\":\"Unauthorized\"}, url: https://example.com/responses\n› "
	// Even when summary fell back to the exact same screen text, hard 401 must surface.
	got := agentStopLine(screen, screen)
	if !strings.Contains(got, "401 Unauthorized") {
		t.Fatalf("expected 401 Unauthorized surfaced, got %q", got)
	}
}

func TestSplitDreamProposalListRespectsBrackets(t *testing.T) {
	raw := "tool-a（校验A、校验B；兼容模式）、tool-b【脚本X、脚本Y】；tool-c（单项）"
	got := splitDreamProposalList(raw)
	if len(got) != 3 {
		t.Fatalf("expected 3 top-level proposals, got %d: %#v", len(got), got)
	}
	if got[0] != "tool-a（校验A、校验B；兼容模式）" || got[1] != "tool-b【脚本X、脚本Y】" || got[2] != "tool-c（单项）" {
		t.Fatalf("unexpected split result: %#v", got)
	}
}

func TestReflowTerminalForCardJoinsWrapsAndKeepsMenus(t *testing.T) {
	raw := strings.Join([]string{
		"╭──────────────────────────────────────────╮",
		"│ This command wants to update your config │",
		"│ file before running the deployment check │",
		"│ ──────────────────────────────────────── │",
		"│ 1. Allow once                            │",
		"│ 2. Deny                                  │",
		"│ - old_line                               │",
		"│ + new_line                               │",
		"╰──────────────────────────────────────────╯",
	}, "\n")
	got := reflowTerminalForCard(raw, 1400)
	if !strings.Contains(got, "config file before running") {
		t.Fatalf("expected hard-wrapped paragraph joined, got:\n%s", got)
	}
	if !strings.Contains(got, "1. Allow once\n2. Deny") {
		t.Fatalf("expected menu items kept separate, got:\n%s", got)
	}
	if !strings.Contains(got, `\- old_line`) || !strings.Contains(got, `\+ new_line`) {
		t.Fatalf("expected diff prefixes escaped, got:\n%s", got)
	}
	if strings.Contains(got, "╭") || strings.Contains(got, "╰") {
		t.Fatalf("expected frame chrome stripped, got:\n%s", got)
	}
	// Budget cap trims tail safely.
	clipped := reflowTerminalForCard(strings.Repeat("line of output text here\n", 100), 200)
	if len(clipped) > 200 || !strings.HasPrefix(clipped, "…\n") {
		t.Fatalf("expected clipped tail <= 200 bytes, got len=%d: %q", len(clipped), clipped)
	}
}

func TestMachineOnlineGuardsOfflineRemoteWorkers(t *testing.T) {
	h := &Herdr{
		local: &Machine{ID: "hub-1", Local: true, Online: true},
		remote: map[string]*Machine{
			"node-up":   {ID: "node-up", Online: true},
			"node-down": {ID: "node-down", Online: false},
		},
	}
	if !h.MachineOnline("") || !h.MachineOnline("hub") || !h.MachineOnline("hub-1") {
		t.Fatal("expected local/hub machine to be online")
	}
	if !h.MachineOnline("node-up") {
		t.Fatal("expected connected remote node to be online")
	}
	if h.MachineOnline("node-down") {
		t.Fatal("expected disconnected remote node to be offline")
	}
	if h.MachineOnline("node-missing") {
		t.Fatal("expected unknown remote node to be offline")
	}
	sp := &Super{s: &Server{herdr: h}}
	if !sp.machineOnline("node-up") || sp.machineOnline("node-down") {
		t.Fatal("Super.machineOnline should delegate to Herdr.MachineOnline")
	}
}

func TestStartupBannerGraceExtendedTo45s(t *testing.T) {
	sp := &Super{st: &State{Workers: map[string]*Worker{}, Threads: map[string]*Thread{}}}
	wk := &Worker{Name: "w-boot", Thread: mainThread, CreatedAt: time.Now().Add(-30 * time.Second)}
	banner := "OpenAI Codex v0.172.0\nAsk Codex to do anything"
	sp.mu.Lock()
	before := len(sp.st.Entries)
	handled := sp.handleWorkerNonProgressLocked(wk, banner)
	after := len(sp.st.Entries)
	sp.mu.Unlock()
	if !handled {
		t.Fatal("expected startup banner at 30s to be handled silently")
	}
	if after != before {
		t.Fatalf("expected no false non-progress event at 30s, got %d new entries", after-before)
	}
}

func TestModelCacheNeverPoisonsAndPreservesLastGood(t *testing.T) {
	s := &Server{}
	kind := "test-cache-poison"
	modelCache.Lock()
	delete(modelCache.m, kind)
	delete(modelCache.inflight, kind)
	modelCache.Unlock()
	defer func() {
		modelCache.Lock()
		delete(modelCache.m, kind)
		delete(modelCache.inflight, kind)
		modelCache.Unlock()
	}()

	calls := 0
	emptyProbe := func(ctx context.Context, k string) *ModelInfo {
		calls++
		return &ModelInfo{Kind: k, Models: []ModelOpt{}, Efforts: []string{}}
	}
	info, ok := s.getModelsCached(context.Background(), kind, false, emptyProbe)
	if !ok || len(info.Models) != 0 {
		t.Fatalf("expected empty first probe, got ok=%v info=%#v", ok, info)
	}
	// Second call must retry because empty catalog must NOT be cached.
	_, _ = s.getModelsCached(context.Background(), kind, false, emptyProbe)
	if calls != 2 {
		t.Fatalf("expected empty catalog not cached (2 probe calls), got %d", calls)
	}
	// Succeed once, then fail on refresh: last known-good catalog must be preserved.
	goodProbe := func(ctx context.Context, k string) *ModelInfo {
		return &ModelInfo{Kind: k, Models: []ModelOpt{{ID: "m-good", Label: "Good"}}, Efforts: allEfforts}
	}
	info, ok = s.getModelsCached(context.Background(), kind, false, goodProbe)
	if !ok || len(info.Models) != 1 || info.Models[0].ID != "m-good" {
		t.Fatalf("expected good catalog, got %#v", info)
	}
	info, ok = s.getModelsCached(context.Background(), kind, true, emptyProbe)
	if !ok || len(info.Models) != 1 || info.Models[0].ID != "m-good" {
		t.Fatalf("expected last known-good catalog preserved on transient empty refresh, got %#v", info)
	}
}

func TestParseAgyModelsAndScreenIdleDetection(t *testing.T) {
	raw := "\x1b[1mID\tLABEL\x1b[0m\nmodel-a\tModel A\nmodel-b  Model B\nmodel-a\tDuplicate\nwarning: ignored\n"
	got := parseAgyModels(raw)
	if len(got) != 2 || got[0].ID != "model-a" || got[1].ID != "model-b" {
		t.Fatalf("unexpected parsed models: %#v", got)
	}

	if !screenLooksActivelyWorking("• Working (12s · esc to interrupt)") {
		t.Fatal("expected active interrupt cue to be detected as working")
	}
	if !screenLooksActivelyWorking("⠋ Thinking...") {
		t.Fatal("expected braille spinner to be detected as working")
	}
	idleScreen := "✻ Worked for 12s\n› Ask Codex to do anything\n? for shortcuts"
	if screenLooksActivelyWorking(idleScreen) {
		t.Fatal("completed summary should not look actively working")
	}
	if !screenLooksIdle(idleScreen) {
		t.Fatal("expected prompt + shortcut footer to be detected as idle")
	}
}

func TestHerdrForgetName(t *testing.T) {
	h := &Herdr{
		names: map[string]string{"swag": "w1:p1@n1"},
		named: map[string]string{"w1:p1@n1": "swag", "w2:p2@n1": "other"},
	}
	h.ForgetName("swag")
	if _, ok := h.names["swag"]; ok {
		t.Fatal("expected ForgetName to remove name mapping")
	}
	if _, ok := h.named["w1:p1@n1"]; ok {
		t.Fatal("expected ForgetName to remove pane reverse mapping")
	}
	if h.named["w2:p2@n1"] != "other" {
		t.Fatal("expected ForgetName to preserve unrelated panes")
	}
}

func TestSortDeliveryTriggersPrioritizesHumanChat(t *testing.T) {
	now := time.Now()
	list := []*Trigger{
		{ID: "t1", Source: "timer", At: now.Add(-3 * time.Minute)},
		{ID: "t2", Source: "worker", At: now.Add(-2 * time.Minute)},
		{ID: "t3", Source: "chat", At: now},
		{ID: "t4", Source: "webhook:feishu", Action: "candidate", At: now.Add(-4 * time.Minute)},
		{ID: "t5", Source: "chat", At: now.Add(-1 * time.Minute)},
	}
	sortDeliveryTriggers(list)
	got := []string{list[0].ID, list[1].ID, list[2].ID, list[3].ID, list[4].ID}
	want := []string{"t5", "t3", "t2", "t4", "t1"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("unexpected priority order: got=%v want=%v", got, want)
		}
	}
}

func TestLarkMarkdownTableSpacingAndSubtitle(t *testing.T) {
	raw := "**结论：全部就绪**\n| 节点 | 状态 |\n| --- | --- |\n| mac | 在线 |\n下一步：继续执行"
	norm := normalizeLarkMarkdown(raw)
	if !strings.Contains(norm, "**结论：全部就绪**\n\n| 节点 | 状态 |") {
		t.Fatalf("expected blank line before GFM table, got:\n%s", norm)
	}
	if !strings.Contains(norm, "| mac | 在线 |\n\n下一步：继续执行") {
		t.Fatalf("expected blank line after GFM table, got:\n%s", norm)
	}
	card := larkCard([]notice{{tone: "swag", text: raw}}, "https://example.invalid")
	if !strings.Contains(card, `"subtitle":{"content":"结论：全部就绪","tag":"plain_text"}`) {
		t.Fatalf("expected header subtitle in Lark Card 2.0, got:\n%s", card)
	}
}
