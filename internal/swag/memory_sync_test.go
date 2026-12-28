package swag

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRouterMemorySlowRefreshCoalescesReaders(t *testing.T) {
	sp, d := remoteDreamFixture(t)
	if _, err := sp.pushDreamWork(t.Context(), d.machine); err != nil {
		t.Fatal(err)
	}
	client := sp.s.herdr.remote[d.machine].client
	next := client.Transport
	pulls := 0
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/node/router-memory/diff" {
			pulls++
			// Advance the age of the in-flight request past the refresh window.
			// The fixture runs its transport synchronously under the sync lock.
			sp.memSync.at = time.Now().Add(-5 * time.Second)
		}
		return next.RoundTrip(r)
	})
	sp.PullRemoteRouterMemory(t.Context(), true)
	sp.PullRemoteRouterMemory(t.Context(), false)
	if pulls != 1 || sp.syncStatus().State != "synced" {
		t.Fatalf("second reader repeated a just-completed sync: pulls=%d, status=%v", pulls, sp.syncStatus())
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	sp.PullRemoteRouterMemory(cancelled, true)
	if pulls != 1 || sp.syncStatus().State != "synced" {
		t.Fatal("cancelled reader invalidated a completed sync")
	}
	sp.PullRemoteRouterMemory(t.Context(), true)
	if pulls != 2 {
		t.Fatal("explicit refresh did not bypass cache")
	}
}

func TestMemoryOfflineZipReplaceBeforeFirstSync(t *testing.T) {
	sp, d := remoteDreamFixture(t)
	ctx := context.Background()
	dir, err := sp.pushDreamWork(ctx, d.machine)
	if err != nil {
		t.Fatal(err)
	}
	node := sp.s.herdr.remote[d.machine]
	node.Online = false
	src := t.TempDir()
	var buf bytes.Buffer
	if _, err := exportMemoryZip(src, &buf); err != nil {
		t.Fatal(err)
	}
	if _, err := applyMemoryZip(sp.memDir(), buf.Bytes(), true, false, sp.rememberMemoryBase); err == nil {
		t.Fatal("empty archive could wipe memory")
	}
	buf.Reset()
	writeDreamTestFile(t, src, "notes/base.md", "from zip")
	if _, err := exportMemoryZip(src, &buf); err != nil {
		t.Fatal(err)
	}
	if _, err := applyMemoryZip(sp.memDir(), buf.Bytes(), true, false, sp.rememberMemoryBase); err != nil {
		t.Fatal(err)
	}
	node.Online = true
	sp.PullRemoteRouterMemory(ctx, true)
	for _, root := range []string{sp.memDir(), filepath.Join(dir, "memory")} {
		if _, err := os.Stat(filepath.Join(root, "notes/big.md")); !os.IsNotExist(err) {
			t.Fatal("offline deletion was lost", err)
		}
		if b, err := os.ReadFile(filepath.Join(root, "notes/base.md")); err != nil || string(b) != "from zip" {
			t.Fatal("offline import did not converge", err)
		}
	}
}

func TestMemoryOfflineRecoveryAndConcurrentEdit(t *testing.T) {
	sp, d := remoteDreamFixture(t)
	ctx := context.Background()
	dir, err := sp.pushDreamWork(ctx, d.machine)
	if err != nil {
		t.Fatal(err)
	}
	node := sp.s.herdr.remote[d.machine]
	const name = "notes/base.md"
	remote := filepath.Join(dir, "memory", name)
	local := filepath.Join(sp.memDir(), name)
	node.Online = false
	old := revision("base")
	if status, err := sp.saveLocalMemory(ctx, name, "new", &old); err != nil || status.State != "pending" {
		t.Fatal(status, err)
	}
	if _, err := sp.saveLocalMemory(ctx, name, "stale", &old); err == nil {
		t.Fatal("stale editor overwrote local update")
	}
	node.Online = true
	// Reload only from the persisted Hub and node directories.
	sp.memSync = memorySyncState{}
	sp.PullRemoteRouterMemory(ctx, true)
	for _, p := range []string{remote, local} {
		b, err := os.ReadFile(p)
		if err != nil || string(b) != "new" {
			t.Fatal("offline edit lost", err)
		}
	}
	writeDreamTestFile(t, dir, "memory/"+name, "remote edit")
	if status, err := sp.saveLocalMemory(ctx, name, "hub edit", nil); err != nil || status.State != "conflict" {
		t.Fatal(status, err)
	}
	sp.PullRemoteRouterMemory(ctx, true)
	if b, err := os.ReadFile(local); err != nil || string(b) != "hub edit" {
		t.Fatal("overwrote Hub edit", err)
	}
	if b, err := os.ReadFile(remote); err != nil || string(b) != "remote edit" {
		t.Fatal("overwrote remote edit", err)
	}

	sp.s.sup = sp
	sp.s.token = "test"
	choose := func(remoteRevision string) int {
		data, _ := json.Marshal(map[string]string{"path": name, "choice": "local", "local": revision("hub edit"), "remote": remoteRevision})
		req := httptest.NewRequest("POST", "/api/super/memory/conflict", bytes.NewReader(data))
		req.AddCookie(&http.Cookie{Name: cookieName, Value: sp.s.token})
		req.Header.Set(peerUIActionHeader, "resolve-memory")
		rec := httptest.NewRecorder()
		sp.s.superMemoryConflict(rec, req)
		return rec.Code
	}
	if choose(old) != 409 || choose(revision("remote edit")) != 200 {
		t.Fatal("conflict resolution did not check revisions")
	}
	if b, err := os.ReadFile(remote); err != nil || string(b) != "hub edit" {
		t.Fatal("failed to sync selected copy", err)
	}
}

func TestRouterMemoryDeltaVerifiesOmissions(t *testing.T) {
	sp, d := remoteDreamFixture(t)
	dir, err := sp.pushDreamWork(t.Context(), d.machine)
	if err != nil {
		t.Fatal(err)
	}
	writeDreamTestFile(t, dir, "memory/notes/base.md", "updated")
	writeDreamTestFile(t, dir, "memory/messages.md", "managed by Hub")
	have, err := readSnapshotDir(sp.memDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	have["notes/local.md"] = "only on Hub"
	var delta memoryDelta
	if err := sp.s.nodeJSON(t.Context(), d.machine, "POST", "/api/node/router-memory/diff", versions(have), &delta); err != nil {
		t.Fatal(err)
	}
	if len(delta.Files) != 1 || delta.Files["notes/base.md"] != "updated" || len(delta.Removed) != 1 || delta.Removed[0] != "notes/local.md" {
		t.Fatal("unchanged or Hub-managed file transferred, or deletion not represented")
	}
	if _, err := delta.restore(have); err != nil || len(have["notes/big.md"]) != 600*1024 {
		t.Fatal("valid differential snapshot failed", err)
	}
	delete(have, "notes/big.md")
	if _, err := delta.restore(have); err == nil {
		t.Fatal("incomplete reconstruction accepted as authoritative")
	}
}
