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

func TestNodeDreamPushAndMemoryMirrorAcceptLargePayload(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	s := &Server{home: home}

	// Build a >1.5 MiB payload (exceeds the default 1 MiB decode() cap).
	bigMem := map[string]string{
		"instructions.md": strings.Repeat("a", 400*1024),
		"notes/big1.md":   strings.Repeat("b", 400*1024),
		"notes/big2.md":   strings.Repeat("c", 400*1024),
	}
	dreams := map[string]string{
		"2026-12-27-0425.md": strings.Repeat("d", 350*1024),
	}
	pushBody, err := json.Marshal(map[string]any{
		"router_md": "# ROUTER",
		"input_md":  strings.Repeat("e", 150*1024),
		"memory":    bigMem,
		"dreams":    dreams,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pushBody) <= 1<<20 {
		t.Fatalf("expected payload > 1 MiB, got %d", len(pushBody))
	}

	req := httptest.NewRequest(http.MethodPost, "/api/node/dream-push", bytes.NewReader(pushBody))
	rec := httptest.NewRecorder()
	s.nodeDreamPush(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("nodeDreamPush status=%d body=%s", rec.Code, rec.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(home, ".swag", dreamWorkSubdir, "memory", "instructions.md"))
	if err != nil || len(got) != 400*1024 {
		t.Fatalf("expected persisted instructions.md (400 KiB), err=%v len=%d", err, len(got))
	}

	// Memory mirror endpoint must also accept >1.2 MiB payloads.
	mirrorBody, err := json.Marshal(map[string]any{"files": bigMem})
	if err != nil {
		t.Fatal(err)
	}
	mreq := httptest.NewRequest(http.MethodPost, "/api/node/memory-mirror", bytes.NewReader(mirrorBody))
	mrec := httptest.NewRecorder()
	s.nodeReceiveMemoryMirror(mrec, mreq)
	if mrec.Code != http.StatusOK {
		t.Fatalf("nodeReceiveMemoryMirror status=%d body=%s", mrec.Code, mrec.Body.String())
	}
}

func TestDecodeLimitReportsRequestTooLarge(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/test", bytes.NewReader([]byte(`{"x":"`+strings.Repeat("z", 2048)+`"}`)))
	rec := httptest.NewRecorder()
	var out map[string]any
	if decodeLimit(rec, req, 512, &out) {
		t.Fatal("expected decodeLimit to reject oversized body")
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "request body too large") {
		t.Fatalf("expected explicit size limit error, got %s", rec.Body.String())
	}
}

func TestCollectDirFilesSkipsGitDirs(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git", "objects"), 0o700)
	_ = os.MkdirAll(filepath.Join(dir, ".memory-history.git", "objects"), 0o700)
	_ = os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, ".memory-history.git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "ok.md"), []byte("hello"), 0o600)

	files := collectDirFiles(dir, true)
	if len(files) != 1 || files["ok.md"] != "hello" {
		t.Fatalf("expected only ok.md, got %+v", files)
	}
}

func TestResolveRoleLaunchTargetRespectsHubDispatchDisabled(t *testing.T) {
	h := &Herdr{local: &Machine{Local: true}, remote: map[string]*Machine{}}
	s := &Server{home: t.TempDir(), herdr: h}
	sp := &Super{
		s:   s,
		dir: t.TempDir(),
		st: &State{
			Settings: Settings{
				MachinePolicies: map[string]MachinePolicy{
					"hub": {DispatchEnabled: false, Group: "hub"},
				},
			},
		},
	}

	// Remote node offline + Hub dispatch disabled -> refuse silent fallback to Hub.
	if rk, tm, _, err := sp.resolveRoleLaunchTarget(context.Background(), "antigravity", "workstation-1", false); err == nil || rk != "" || tm != "" {
		t.Fatalf("expected error when remote offline and hub dispatch disabled, got rk=%q tm=%q err=%v", rk, tm, err)
	}

	// Enabling Hub dispatch restores fallback for built-in agents.
	sp.st.Settings.MachinePolicies["hub"] = MachinePolicy{DispatchEnabled: true, Group: "hub"}
	if rk, tm, _, err := sp.resolveRoleLaunchTarget(context.Background(), "codex", "workstation-1", false); err != nil || rk != "codex" || tm != "" {
		t.Fatalf("expected hub fallback when dispatch enabled, got rk=%q tm=%q err=%v", rk, tm, err)
	}
}

func TestRouterLaunchErrorThrottling(t *testing.T) {
	clearRouterLaunchError()
	defer clearRouterLaunchError()
	t0 := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	offlineMsg := "Swag 启动失败：目标节点 workstation-1 暂离线，且 Hub 已关闭派单"

	// Transient offline suppressed for first 3 minutes.
	if shouldEmitRouterLaunchError(offlineMsg, t0) {
		t.Fatal("expected initial transient offline alert to be suppressed")
	}
	if shouldEmitRouterLaunchError(offlineMsg, t0.Add(2*time.Minute)) {
		t.Fatal("expected <3m offline alert to remain suppressed")
	}
	if !shouldEmitRouterLaunchError(offlineMsg, t0.Add(4*time.Minute)) {
		t.Fatal("expected persistent offline alert after 3m to emit")
	}
	if shouldEmitRouterLaunchError(offlineMsg, t0.Add(10*time.Minute)) {
		t.Fatal("expected duplicate alert within 30m to be throttled")
	}
	if !shouldEmitRouterLaunchError(offlineMsg, t0.Add(35*time.Minute)) {
		t.Fatal("expected alert to re-emit after 30m cooldown")
	}

	// Non-offline error emits immediately once, then throttles.
	syncMsg := "Swag 启动失败：同步工作目录失败"
	if !shouldEmitRouterLaunchError(syncMsg, t0.Add(36*time.Minute)) {
		t.Fatal("expected sync error to emit immediately")
	}
	if shouldEmitRouterLaunchError(syncMsg, t0.Add(37*time.Minute)) {
		t.Fatal("expected duplicate sync error to throttle")
	}
	clearRouterLaunchError()
	if !shouldEmitRouterLaunchError(syncMsg, t0.Add(38*time.Minute)) {
		t.Fatal("expected alert to emit again after clearRouterLaunchError")
	}
}
