package swag

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAcpBridgeScreenStatusNeverRegressesToStarting(t *testing.T) {
	// Fresh bridge without ready banner is starting.
	if st, ready := acpBridgeScreenStatus("connecting...\n", false); st != "starting" || ready {
		t.Fatalf("fresh screen: got (%q, %v), want (starting, false)", st, ready)
	}
	// Once ready banner scrolled off the 25-line window, everReady keeps it working.
	longOutput := "line 1: inspecting logs\nline 2: querying api\n"
	if st, ready := acpBridgeScreenStatus(longOutput, true); st != "working" || !ready {
		t.Fatalf("scrolled working screen: got (%q, %v), want (working, true)", st, ready)
	}
	// Explicit turn-done marker or prompt chevron marks idle.
	if st, ready := acpBridgeScreenStatus("done output\n[swag-turn-done]\n", true); st != "idle" || !ready {
		t.Fatalf("turn-done screen: got (%q, %v), want (idle, true)", st, ready)
	}
	if st, ready := acpBridgeScreenStatus("done output\n›\n", true); st != "idle" || !ready {
		t.Fatalf("prompt screen: got (%q, %v), want (idle, true)", st, ready)
	}
	// Multi-turn bridge telemetry right after [swag-turn-done] is still idle.
	if st, ready := acpBridgeScreenStatus("done\n[swag-turn-done]\n› plugin-acp: prompt done sid=abc stop=end_turn\n", true); st != "idle" || !ready {
		t.Fatalf("prompt-done telemetry screen: got (%q, %v), want (idle, true)", st, ready)
	}
	// Previous turn's [swag-turn-done] still in the 25-line window while a new turn is running MUST be working.
	activeTurn2 := "prev reply\n[swag-turn-done]\n› plugin-acp: prompt done sid=abc stop=end_turn\n[swag] 1 new event\n• Bash: grep -rn foo\n"
	if st, ready := acpBridgeScreenStatus(activeTurn2, true); st != "working" || !ready {
		t.Fatalf("active turn after old turn-done: got (%q, %v), want (working, true)", st, ready)
	}
	if st, ready := acpBridgeScreenStatus(activeTurn2, false); st != "working" || !ready {
		t.Fatalf("active turn after old turn-done (everReady=false): got (%q, %v), want (working, true)", st, ready)
	}
}

func TestIsHerdrNotRunning(t *testing.T) {
	if !isHerdrNotRunning(os.ErrNotExist) {
		t.Fatalf("expected ENOENT to be not-running")
	}
	if !isHerdrNotRunning(syscall.ECONNREFUSED) {
		t.Fatalf("expected ECONNREFUSED to be not-running")
	}
	if isHerdrNotRunning(context.DeadlineExceeded) {
		t.Fatalf("transient deadline exceeded should not trigger duplicate herdr server start")
	}
	if isHerdrNotRunning(syscall.EAGAIN) {
		t.Fatalf("transient EAGAIN should not trigger duplicate herdr server start")
	}
}

func TestWalkCodexRolloutsRecentAndCache(t *testing.T) {
	root := t.TempDir()
	oldDir := filepath.Join(root, "sessions", "2024", "01", "05")
	newDir := filepath.Join(root, "sessions", "2026", "12", "09")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(oldDir, "rollout-2024-01-05-aaaa1111.jsonl")
	newFile := filepath.Join(newDir, "rollout-2026-12-09-bbbb2222.jsonl")
	if err := os.WriteFile(oldFile, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Date(2024, 1, 5, 12, 0, 0, 0, time.UTC)
	_ = os.Chtimes(oldFile, oldTime, oldTime)

	var seen []string
	walkCodexRolloutsRecent(root, time.Now().Add(-48*time.Hour), func(path string, _ time.Time) bool {
		seen = append(seen, path)
		return true
	})
	if len(seen) != 1 || seen[0] != newFile {
		t.Fatalf("pruned walk got %v, want [%s]", seen, newFile)
	}
	if got := findCodexRolloutByID(root, "bbbb2222"); got != newFile {
		t.Fatalf("findCodexRolloutByID first lookup = %q, want %q", got, newFile)
	}
	if got := findCodexRolloutByID(root, "bbbb2222"); got != newFile {
		t.Fatalf("findCodexRolloutByID cached lookup = %q, want %q", got, newFile)
	}
}

func TestQualityFirstRouterRotation(t *testing.T) {
	// Short 10m idle with 60K tokens should NOT rotate under quality-first policy.
	if reason := routerRotateReason("codex", ctxUsage{Used: 60000, Window: 400000}, 75, 10*time.Minute); reason != "" {
		t.Fatalf("unexpected short-idle rotation: %q", reason)
	}
	// 3h idle with 160K tokens SHOULD rotate.
	if reason := routerRotateReason("codex", ctxUsage{Used: 160000, Window: 400000}, 75, 3*time.Hour); reason == "" {
		t.Fatalf("expected long-idle rotation at 3h / 160K")
	}
	// 250K hard cap triggers regardless of window size.
	if reason := routerRotateReason("codex", ctxUsage{Used: 250000, Window: 1000000}, 75, 0); reason == "" {
		t.Fatalf("expected 250K hard cap rotation")
	}
}

func TestActivePluginWorkersByPane(t *testing.T) {
	sp := &Super{
		st: &State{
			Workers: map[string]*Worker{
				"active-plugin": {Name: "active-plugin", Kind: "ext-acp", PaneID: "w1:p1@nodeA", Status: "working"},
				"ended-plugin":  {Name: "ended-plugin", Kind: "ext-acp", PaneID: "w2:p1@nodeA", Ended: true},
				"builtin-codex": {Name: "builtin-codex", Kind: "codex", PaneID: "w3:p1@nodeA"},
			},
		},
	}
	got := sp.activePluginWorkersByPane()
	if len(got) != 1 || got["w1:p1@nodeA"] == nil || got["w1:p1@nodeA"].Name != "active-plugin" {
		t.Fatalf("unexpected activePluginWorkersByPane: %+v", got)
	}
}

func TestParseApprovalRuleBelowOptionsDoesNotLeakPriorOutput(t *testing.T) {
	screen := "PRIOR TOOL OUTPUT LINE 1\nPRIOR TOOL OUTPUT LINE 2\n" +
		"────────────────────────\n" +
		"Run shell command?\n" +
		"❯ 1. Yes\n" +
		"  2. No\n" +
		"────────────────────────\n" +
		"  3. Chat about this\n" +
		"────────────────────────\n"
	a := parseApproval(screen)
	if len(a.Choices) != 3 {
		t.Fatalf("expected 3 choices, got %d (%+v)", len(a.Choices), a.Choices)
	}
	if a.Question != "Run shell command?" {
		t.Fatalf("expected clean dialog question without prior tool output, got %q", a.Question)
	}
}

func TestHubRestartInterruptNotFatal(t *testing.T) {
	for _, line := range []string{
		"Error: unexpected EOF during hub reconnect",
		"hub 连接断开：EOF",
		"Error: read tcp: connection reset by peer",
		"Error: context canceled",
	} {
		if isAgentFatalError(line) {
			t.Fatalf("expected transient hub-restart line not to be fatal: %q", line)
		}
	}
	if !isAgentFatalError("API Error: unauthorized invalid api key") {
		t.Fatalf("expected real auth failure to remain fatal")
	}
	for _, line := range []string{
		"bash: warning: setlocale: LC_ALL: cannot change locale",
		"zsh: command not found: compdef",
		"direnv: error .envrc is blocked",
	} {
		if isAgentFatalError(line) {
			t.Fatalf("expected shell init noise not to be fatal: %q", line)
		}
	}
}

func TestReportOnEndedWorkerDoesNotIngest(t *testing.T) {
	sp := &Super{
		st: &State{
			Workers: map[string]*Worker{
				"done-wk": {Name: "done-wk", Thread: "chat:main", Ended: true},
			},
		},
	}
	if err := sp.Report("done-wk", "late ghost report"); err != nil {
		t.Fatalf("Report returned error: %v", err)
	}
	if sp.st.Workers["done-wk"].LastReport != "late ghost report" {
		t.Fatalf("expected LastReport updated")
	}
	if len(sp.st.Entries) != 0 || len(sp.st.Triggers) != 0 {
		t.Fatalf("ended worker report should not pollute entries or triggers: entries=%d trigs=%d", len(sp.st.Entries), len(sp.st.Triggers))
	}
}

func TestIsPaneGoneErr(t *testing.T) {
	if !isPaneGoneErr(&HerdrError{Code: "pane_not_found", Message: "closed"}) {
		t.Fatal("expected pane_not_found to be gone")
	}
	if !isPaneGoneErr(&HerdrError{Code: "agent_not_found", Message: "missing"}) {
		t.Fatal("expected agent_not_found to be gone")
	}
	if isPaneGoneErr(context.DeadlineExceeded) {
		t.Fatal("timeout must not be treated as pane gone")
	}
	if isPaneGoneErr(&HerdrError{Code: "machine_offline", Message: "offline"}) {
		t.Fatal("machine_offline must not be treated as pane gone")
	}
}

func TestReportRevivesTransientlyGoneWorker(t *testing.T) {
	sp := &Super{
		st: &State{
			Workers: map[string]*Worker{
				"gone-wk": {Name: "gone-wk", Thread: "chat:main", Ended: true, Status: "gone"},
			},
			Threads: map[string]*Thread{},
		},
	}
	if err := sp.Report("gone-wk", "audit finished with full evidence"); err != nil {
		t.Fatalf("Report returned error: %v", err)
	}
	w := sp.st.Workers["gone-wk"]
	if w.Ended || w.Status != "idle" {
		t.Fatalf("expected transiently-gone worker revived on report, got ended=%v status=%q", w.Ended, w.Status)
	}
	if len(sp.st.Entries) != 1 || len(sp.st.Triggers) != 1 {
		t.Fatalf("expected report ingested to entries and triggers, got entries=%d trigs=%d", len(sp.st.Entries), len(sp.st.Triggers))
	}
}

func TestWorkerConfirmedGoneHysteresisAndListFailure(t *testing.T) {
	h := newHerdr("/tmp/nonexistent.sock", "hub", "/tmp")
	sp := &Super{
		s:  &Server{herdr: h},
		st: &State{Workers: map[string]*Worker{}},
	}
	w := &Worker{Name: "wk-1", Machine: "nodeA", Status: "working"}

	// While agent.list recently failed for nodeA, worker is never marked gone.
	h.failedList["nodeA"] = time.Now()
	for i := 0; i < 5; i++ {
		if sp.workerConfirmedGoneLocked(w) {
			t.Fatalf("must not mark worker gone while machine list failed (iter %d)", i)
		}
	}
	delete(h.failedList, "nodeA")

	// Requires workerGoneMissThreshold consecutive healthy misses.
	if sp.workerConfirmedGoneLocked(w) {
		t.Fatal("first miss should not mark gone")
	}
	if sp.workerConfirmedGoneLocked(w) {
		t.Fatal("second miss should not mark gone")
	}
	// Seeing the worker resets the counter.
	sp.clearWorkerMissLocked(w.Name)
	if sp.workerConfirmedGoneLocked(w) || sp.workerConfirmedGoneLocked(w) {
		t.Fatal("counter should reset after clearWorkerMissLocked")
	}
	if !sp.workerConfirmedGoneLocked(w) {
		t.Fatal("third consecutive miss should confirm gone")
	}
}

func TestPluginHealthyProbe(t *testing.T) {
	okSpec := &AgentPluginSpec{ID: "p-ok", Command: "/bin/sh", HealthCommand: []string{"-c", "exit 0"}}
	if !pluginHealthy(okSpec) {
		t.Fatal("expected healthy plugin probe to pass")
	}
	badSpec := &AgentPluginSpec{ID: "p-bad", Command: "/bin/sh", HealthCommand: []string{"-c", "exit 1"}}
	if pluginHealthy(badSpec) {
		t.Fatal("expected failing plugin health probe to fail")
	}
	noProbe := &AgentPluginSpec{ID: "p-np", Command: "/bin/sh"}
	if !pluginHealthy(noProbe) {
		t.Fatal("expected plugin without health_command to pass when binary exists")
	}
}

func TestSameAgentKindDistinguishesPlugins(t *testing.T) {
	if !sameAgentKind("antigravity", "agy") {
		t.Fatal("built-in alias antigravity/agy should match")
	}
	if !sameAgentKind("plugin-a", "plugin-a") {
		t.Fatal("identical plugin kinds should match")
	}
	if sameAgentKind("plugin-a", "plugin-b") {
		t.Fatal("distinct plugins must never share default model via empty kinds[] lookup")
	}
}

func TestPluginRouterStateTracking(t *testing.T) {
	sp := &Super{st: &State{Settings: Settings{RouterKind: "plugin-a", RouterModel: "model-pro"}}}
	sp.setPluginRouterPaneLocked("w10:p1@compute", "plugin-a")
	if pane, ok := sp.pluginWorkerPane(routerName); !ok || pane != "w10:p1@compute" {
		t.Fatalf("expected plugin router pane w10:p1@compute, got %q ok=%v", pane, ok)
	}
	sp.updatePluginRouterState("w10:p1@compute", "idle", true)
	active := sp.activePluginWorkersByPane()
	pw := active["w10:p1@compute"]
	if pw == nil || pw.Name != routerName || pw.Kind != "plugin-a" || pw.Status != "idle" {
		t.Fatalf("unexpected active plugin router view: %+v", pw)
	}
	sp.clearPluginRouterPane()
	if pane, ok := sp.pluginWorkerPane(routerName); ok || pane != "" {
		t.Fatalf("expected cleared plugin router pane, got %q ok=%v", pane, ok)
	}
	sp.setPluginRouterPaneLocked("w11:p1@compute", "codex")
	if pane, ok := sp.pluginWorkerPane(routerName); ok || pane != "" {
		t.Fatalf("built-in codex router must not register as plugin router, got %q ok=%v", pane, ok)
	}
}

func TestStartAgentRejectsEmptyKind(t *testing.T) {
	s := &Server{home: t.TempDir()}
	if _, _, err := s.startAgentWithProfile(context.Background(), "", "", "test", t.TempDir(), "test", nil, ""); err == nil {
		t.Fatal("expected error for empty herdrKind")
	}
	if _, _, err := s.startAgentWithProfile(context.Background(), "", "   ", "test", t.TempDir(), "test", nil, ""); err == nil {
		t.Fatal("expected error for whitespace herdrKind")
	}
}

func TestAgentMissingPluginKinds(t *testing.T) {
	h := &Herdr{local: &Machine{Local: true}, remote: map[string]*Machine{
		"compute": {ID: "compute", Name: "compute", Online: true, Agents: []string{"codex", "plugin-a"}},
		"mac":     {ID: "mac", Name: "mac", Online: true, Agents: []string{"codex"}},
	}}
	s := &Server{home: t.TempDir(), herdr: h}

	if err := s.agentMissing("", ""); err == nil {
		t.Fatal("expected error for empty kind")
	}
	if err := s.agentMissing("", "plugin-a"); err == nil || !strings.Contains(err.Error(), "没装") {
		t.Fatalf("expected missing local plugin error, got %v", err)
	}
	if err := s.agentMissing("compute", "plugin-a"); err != nil {
		t.Fatalf("expected compute with plugin-a to pass, got %v", err)
	}
	if err := s.agentMissing("mac", "plugin-a"); err == nil || !strings.Contains(err.Error(), "不可用") {
		t.Fatalf("expected mac without plugin-a to fail, got %v", err)
	}
}

func TestResolveRoleLaunchTargetPluginGuards(t *testing.T) {
	h := &Herdr{local: &Machine{Local: true}, remote: map[string]*Machine{}}
	s := &Server{home: t.TempDir(), herdr: h}
	sp := &Super{s: s, dir: t.TempDir()}

	// 1) Remote node offline for plugin kind: must not fall back to Hub with empty kind.
	if rk, tm, _, err := sp.resolveRoleLaunchTarget(context.Background(), "plugin-a", "compute", false); err == nil || rk != "" || tm != "" {
		t.Fatalf("expected offline error for remote plugin router, got rk=%q tm=%q err=%v", rk, tm, err)
	}

	// 2) Built-in kind still falls back to Hub when remote node is offline.
	if rk, tm, _, err := sp.resolveRoleLaunchTarget(context.Background(), "codex", "compute", false); err != nil || rk != "codex" || tm != "" {
		t.Fatalf("expected built-in codex fallback to hub, got rk=%q tm=%q err=%v", rk, tm, err)
	}

	// 3) Remote node online without advertising plugin yet: fail-closed with clear error.
	h.remote["compute"] = &Machine{ID: "compute", Name: "compute", Online: true, Agents: []string{"codex"}}
	if rk, _, _, err := sp.resolveRoleLaunchTarget(context.Background(), "plugin-a", "compute", false); err == nil || rk != "" {
		t.Fatalf("expected plugin-not-ready error, got rk=%q err=%v", rk, err)
	}

	// 4) Remote node online and advertising plugin-a: resolves cleanly.
	h.remote["compute"].Agents = []string{"codex", "plugin-a"}
	if rk, tm, _, err := sp.resolveRoleLaunchTarget(context.Background(), "plugin-a", "compute", false); err != nil || rk != "plugin-a" || tm != "compute" {
		t.Fatalf("expected plugin-a on compute, got rk=%q tm=%q err=%v", rk, tm, err)
	}
}
