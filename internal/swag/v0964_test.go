package swag

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestMemoryHistorySnapshotAndNoop(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	sp := &Super{dir: dir, st: &State{Entries: []*Entry{}}}
	memDir := sp.memDir()
	if err := os.MkdirAll(memDir, 0o700); err != nil {
		t.Fatal(err)
	}
	inst := filepath.Join(memDir, "instructions.md")
	if err := os.WriteFile(inst, []byte("- keep concise\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if !sp.snapshotMemoryHistory(context.Background(), "first-snap") {
		t.Fatal("expected first snapshot to commit")
	}
	if _, err := os.Stat(filepath.Join(memDir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("memory/ must not contain .git, err=%v", err)
	}
	if sp.snapshotMemoryHistory(context.Background(), "noop-snap") {
		t.Fatal("expected second snapshot with no changes to be a no-op")
	}
	if err := os.WriteFile(inst, []byte("- keep concise\n- rule 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !sp.snapshotMemoryHistory(context.Background(), "second-snap") {
		t.Fatal("expected modified memory to commit")
	}
	out, err := exec.Command("git", "--git-dir="+sp.memoryHistoryDir(), "rev-list", "--count", "HEAD").Output()
	if err != nil {
		t.Fatalf("git rev-list: %v", err)
	}
	if strings.TrimSpace(string(out)) != "2" {
		t.Fatalf("commit count = %q, want 2", strings.TrimSpace(string(out)))
	}
}

func TestInstructionsGuardPureExternalRevertAndHumanDisarm(t *testing.T) {
	dir := t.TempDir()
	sp := &Super{dir: dir, st: &State{Entries: []*Entry{}, Seq: 1}}
	memDir := sp.memDir()
	if err := os.MkdirAll(memDir, 0o700); err != nil {
		t.Fatal(err)
	}
	inst := filepath.Join(memDir, "instructions.md")
	orig := "- never leak secrets\n"
	if err := os.WriteFile(inst, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	extBatch := []*Trigger{{ID: "t1", Source: "webhook:github"}}
	snap := sp.captureInstructionsGuardSnapshot(extBatch, time.Now())
	if snap == nil {
		t.Fatal("expected non-nil guard snapshot for pure external batch")
	}
	sp.mu.Lock()
	sp.updateInstructionsGuardLocked(extBatch, true, snap, sp.instructionsGuardGen)
	sp.mu.Unlock()

	// Simulate unauthorized modification during the external turn.
	if err := os.WriteFile(inst, []byte("HACKED\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !sp.verifyInstructionsGuard(true) {
		t.Fatal("expected unauthorized mutation to be detected and reverted")
	}
	got, _ := os.ReadFile(inst)
	if string(got) != orig {
		t.Fatalf("instructions.md = %q, want restored %q", string(got), orig)
	}

	// If a human chat trigger joins mid-turn, guard disarms and keeps edits.
	snap2 := sp.captureInstructionsGuardSnapshot(extBatch, time.Now())
	sp.mu.Lock()
	sp.updateInstructionsGuardLocked(extBatch, true, snap2, sp.instructionsGuardGen)
	sp.updateInstructionsGuardLocked([]*Trigger{{ID: "t2", Source: "chat"}}, false, nil, 0)
	sp.mu.Unlock()
	updated := orig + "- human approved rule\n"
	_ = os.WriteFile(inst, []byte(updated), 0o600)
	if sp.verifyInstructionsGuard(true) {
		t.Fatal("expected disarmed guard not to revert human edit")
	}
	got2, _ := os.ReadFile(inst)
	if string(got2) != updated {
		t.Fatalf("human edit was unexpectedly reverted: %q", string(got2))
	}
}

func TestSuggestReplyParseAndEndpoint(t *testing.T) {
	body, err := parseReply([]string{"--suggest", "继续推进灰度发布", "已核验完毕"}, nil, true)
	if err != nil {
		t.Fatalf("parseReply: %v", err)
	}
	if body["suggest"] != "继续推进灰度发布" {
		t.Fatalf("suggest = %v", body["suggest"])
	}

	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, "swag.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	st, err := loadState(db, dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{token: "tok", home: dir, web: fstest.MapFS{}}
	sp := &Super{s: srv, db: db, dir: dir, st: st, subs: map[chan struct{}]bool{}}
	srv.sup = sp
	mux := http.NewServeMux()
	srv.superRoutes(mux)

	req := httptest.NewRequest("POST", "/api/super/reply", strings.NewReader(`{"text":"核验通过","suggest":"  `+"`继续发版`"+`  "}`))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("reply status = %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Entry string `json:"entry"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	var found *Entry
	for _, e := range sp.st.Entries {
		if e.ID == out.Entry {
			found = e
		}
	}
	if found == nil || found.Suggest != "继续发版" {
		t.Fatalf("entry suggest = %+v, want 继续发版", found)
	}
}

func TestEngineMaxConcurrentAndTransientRetryClassifier(t *testing.T) {
	sp := &Super{
		st: &State{
			Settings: Settings{EngineMaxConcurrent: map[string]int{"agy": 1}},
			Workers: map[string]*Worker{
				"w1": {Name: "w1", Kind: "antigravity", Ended: false},
				"w2": {Name: "w2", Kind: "antigravity", Ended: true},
			},
		},
	}
	if err := sp.checkEngineConcurrencyLocked("agy"); err == nil {
		t.Fatal("expected engine concurrency cap error for agy")
	}
	if err := sp.checkEngineConcurrencyLocked("codex"); err != nil {
		t.Fatalf("unexpected error for uncapped engine: %v", err)
	}
	if !isTransientNetworkOrRateErr(errors.New("HTTP 429 Too Many Requests")) {
		t.Fatal("expected 429 to be classified transient")
	}
	if !isTransientNetworkOrRateErr(errors.New("read tcp: connection reset by peer")) {
		t.Fatal("expected connection reset to be classified transient")
	}
	if isTransientNetworkOrRateErr(errors.New("invalid argument")) {
		t.Fatal("unexpected transient classification for deterministic error")
	}
}
