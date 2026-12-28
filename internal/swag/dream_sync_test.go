package swag

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func remoteDreamFixture(t *testing.T) (*Super, *dreamRun) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SWAG_HOME", filepath.Join(home, "node"))
	node := &Server{home: home}
	mux := http.NewServeMux()
	node.nodeRoutesExtra(mux)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/node/dream-pull" {
			if deadline, ok := r.Context().Deadline(); ok && time.Until(deadline) < 55*time.Second {
				t.Errorf("pull inherited a short scheduler deadline: %v", time.Until(deadline))
			}
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}
	d := &dreamRun{machine: "compute", at: time.Now(), generation: uuid4()}
	h := &Herdr{local: &Machine{Local: true, Home: home}, remote: map[string]*Machine{
		d.machine: {ID: d.machine, Name: "workstation", Online: true, client: client},
	}}
	sp := &Super{dir: t.TempDir(), st: defaultState(home), s: &Server{home: home, herdr: h}, dream: d}
	sp.st.Settings.RouterMachine = "workstation"
	for path, body := range map[string]string{
		"ROUTER.md": "# Swag", "dream/input.md": "input", "dreams/prior.md": "prior",
		"memory/notes/base.md": "base", "memory/notes/big.md": strings.Repeat("x", 600*1024),
	} {
		writeDreamTestFile(t, sp.routerDir(), path, body)
	}
	return sp, d
}

func writeDreamTestFile(t *testing.T, root, name, text string) {
	t.Helper()
	if err := writeFileAtomic(filepath.Join(root, name), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteDreamPullRequiresCurrentCompleteRun(t *testing.T) {
	sp, d := remoteDreamFixture(t)
	ctx := context.Background()
	dir, err := sp.pushDreamWork(context.WithValue(ctx, dreamGenerationKey{}, d.generation), d.machine)
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join("dreams", journalName(d.at)+".md")
	writeDreamTestFile(t, dir, "memory/notes/base.md", "remote")
	if err := sp.pullDreamWork(ctx, d); err == nil {
		t.Fatal("accepted a run with only old journals")
	}
	writeDreamTestFile(t, dir, journal, "current")
	stale := *d
	stale.generation = uuid4()
	if err := sp.pullDreamWork(ctx, &stale); err == nil {
		t.Fatal("accepted another generation")
	}
	writeDreamTestFile(t, dir, "memory/oversized.md", strings.Repeat("x", memZipMaxFileBytes+1))
	if err := sp.pullDreamWork(ctx, d); err == nil {
		t.Fatal("accepted an incomplete snapshot")
	}
	if content, err := os.ReadFile(filepath.Join(sp.memDir(), "notes/base.md")); err != nil || string(content) != "base" {
		t.Fatalf("rejected pull changed the Hub file: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "memory/oversized.md")); err != nil {
		t.Fatal(err)
	}
	tick, cancel := context.WithTimeout(ctx, 20*time.Second)
	cancel()
	if err := sp.pullDreamResult(tick, d); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{journal: "current", "memory/notes/base.md": "remote", "memory/notes/big.md": strings.Repeat("x", 600*1024)} {
		if content, err := os.ReadFile(filepath.Join(sp.routerDir(), name)); err != nil || string(content) != want {
			t.Errorf("bad merged file %s: %v", name, err)
		}
	}
}

func TestRemoteDreamKeepsConcurrentEditsAndRouterSeparate(t *testing.T) {
	sp, d := remoteDreamFixture(t)
	ctx := context.Background()
	router, err := sp.pushDreamWork(ctx, d.machine)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := sp.pushDreamWork(context.WithValue(ctx, dreamGenerationKey{}, d.generation), d.machine)
	if err != nil {
		t.Fatal(err)
	}
	const rel = "memory/notes/base.md"
	writeDreamTestFile(t, dir, filepath.Join("dreams", journalName(d.at)+".md"), "new")
	writeDreamTestFile(t, dir, rel, "remote")
	writeDreamTestFile(t, sp.routerDir(), rel, "local")
	if err := sp.pullDreamWork(ctx, d); !errors.Is(err, errDreamConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}
	backup := filepath.Join(sp.dir, "memory-conflicts", revision(d.machine)[:12], "dream-memory", revision("remote"), "notes/base.md")
	for path, want := range map[string]string{backup: "remote", filepath.Join(sp.routerDir(), rel): "local", filepath.Join(router, rel): "base"} {
		if content, err := os.ReadFile(path); err != nil || string(content) != want {
			t.Errorf("failed to preserve %s: %v", path, err)
		}
	}
	writeDreamTestFile(t, router, rel, "router change")
	if _, err := sp.pushDreamWork(ctx, d.machine); err == nil {
		t.Fatal("launched over conflicting Router memory")
	}
	if got, err := os.ReadFile(filepath.Join(router, rel)); err != nil || string(got) != "router change" {
		t.Fatalf("lost remote Router memory: %v", err)
	}
}
