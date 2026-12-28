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
)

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
