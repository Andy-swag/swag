package swag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type dreamGenerationKey struct{}

var errDreamConflict = errors.New("整理时两端都修改了文件，已保留 Hub 版本和 memory-conflicts 中的远端副本")

type dreamSnapshot struct {
	Generation string            `json:"generation"`
	Complete   bool              `json:"complete"`
	Memory     map[string]string `json:"memory"`
	Dreams     map[string]string `json:"dreams"`
	Digest     string            `json:"digest"`
}

type dreamInput struct {
	dreamSnapshot
	RouterMD  string `json:"router_md"`
	InputMD   string `json:"input_md,omitempty"`
	Receipt   string `json:"receipt,omitempty"`
	Bootstrap bool   `json:"bootstrap,omitempty"`
}

func (s dreamSnapshot) digest() string {
	b, _ := json.Marshal([]any{s.Generation, versions(s.Memory), versions(s.Dreams)})
	return revision(string(b))
}

func (s dreamSnapshot) valid() bool {
	for _, files := range []map[string]string{s.Memory, s.Dreams} {
		for name, text := range files {
			if c, ok := safeRelPath(name); !ok || c != name || len(text) > memZipMaxFileBytes {
				return false
			}
		}
	}
	return s.Complete && s.Memory != nil && s.Dreams != nil && s.Digest == s.digest()
}

func readDreamSnapshot(work string, run bool) (dreamSnapshot, error) {
	var snap dreamSnapshot
	if run {
		b, err := os.ReadFile(filepath.Join(work, ".generation"))
		if err != nil {
			return snap, err
		}
		snap.Generation = string(b)
	}
	for sub, files := range map[string]*map[string]string{"memory": &snap.Memory, "dreams": &snap.Dreams} {
		root := filepath.Join(work, sub)
		if info, err := os.Lstat(root); err != nil || !info.IsDir() {
			return snap, fmt.Errorf("缺少目录 %s", sub)
		}
		var err error
		if *files, err = readSnapshotDir(root, true); err != nil {
			return snap, err
		}
	}
	snap.Complete = true
	snap.Digest = snap.digest()
	return snap, nil
}

func (s *Server) nodeDreamPush(w http.ResponseWriter, r *http.Request) {
	// Nest versioned requests so a node without generation support cannot
	// accidentally write a Dream snapshot into an active Router directory.
	var body struct {
		dreamInput
		Workspace *dreamInput `json:"workspace"`
	}
	if !decodeLimit(w, r, maxSyncBodyBytes, &body) {
		return
	}
	input := body.dreamInput
	if body.Workspace != nil {
		input = *body.Workspace
		if !input.valid() {
			writeJSON(w, 400, map[string]string{"error": "工作区快照不完整"})
			return
		}
	}
	nodeMemoryMu.Lock()
	defer nodeMemoryMu.Unlock()
	work := filepath.Join(swagDir(), dreamWorkSubdir)
	if input.Generation != "" {
		work = filepath.Join(work, "run")
		if _, err := os.Lstat(work); err == nil {
			// Preserve unreturned or subsequently edited work, including failed runs.
			prev, err := readDreamSnapshot(work, true)
			if err != nil || prev.Digest != input.Receipt {
				if err := os.Rename(work, work+"-unmerged-"+uuid4()); err != nil {
					fail(w, err)
					return
				}
			} else if err := os.Remove(filepath.Join(work, ".generation")); err != nil {
				fail(w, err)
				return
			}
		} else if !os.IsNotExist(err) {
			fail(w, err)
			return
		}
	} else if body.Workspace != nil {
		// refreshMemoryLocked already reconciled the Router. A later edit
		// must never be silently overwritten by its launch snapshot.
		current, err := readSnapshotDir(nodeRouterMemDir(), true)
		if err != nil {
			fail(w, err)
			return
		}
		want := maps.Clone(input.Memory)
		delete(want, "messages.md")
		delete(current, "messages.md")
		_, statErr := os.Lstat(nodeRouterMemDir())
		fresh := input.Bootstrap && os.IsNotExist(statErr)
		if !fresh && !maps.Equal(current, want) {
			writeJSON(w, 409, map[string]string{"error": "远端记忆已更新，需重新同步"})
			return
		}
		// Old Dream runs used the Router directory. Do not overwrite a
		// journal left there when a node upgraded before its Hub.
		existing, err := readSnapshotDir(filepath.Join(work, "dreams"), true)
		if err != nil {
			fail(w, err)
			return
		}
		for name := range existing {
			delete(input.Dreams, name)
		}
	}
	if err := applyDirMirror(filepath.Join(work, "memory"), input.Memory, true); err != nil {
		fail(w, err)
		return
	}
	if err := applyDirMirror(filepath.Join(work, "dreams"), input.Dreams, input.Generation != ""); err != nil {
		fail(w, err)
		return
	}
	if input.RouterMD != "" {
		for _, name := range []string{"ROUTER.md", "CLAUDE.md", "AGENTS.md", "GEMINI.md"} {
			if err := writeFileAtomic(filepath.Join(work, name), []byte(input.RouterMD), 0600); err != nil {
				fail(w, err)
				return
			}
		}
	}
	if input.InputMD != "" {
		if err := writeFileAtomic(filepath.Join(work, "dream", "input.md"), []byte(input.InputMD), 0600); err != nil {
			fail(w, err)
			return
		}
	}
	if input.Generation != "" {
		if err := writeFileAtomic(filepath.Join(work, ".generation"), []byte(input.Generation), 0600); err != nil {
			fail(w, err)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "dir": work, "generation": input.Generation, "digest": input.Digest})
}

func (s *Server) nodeDreamPull(w http.ResponseWriter, r *http.Request) {
	nodeMemoryMu.Lock()
	defer nodeMemoryMu.Unlock()
	work := filepath.Join(swagDir(), dreamWorkSubdir)
	gen := r.URL.Query().Get("generation")
	if gen != "" {
		work = filepath.Join(work, "run")
	}
	snap, err := readDreamSnapshot(work, gen != "")
	if err != nil {
		fail(w, err)
		return
	}
	if gen != snap.Generation {
		writeJSON(w, 409, map[string]string{"error": "远端工作区已切换到其他轮次"})
		return
	}
	writeJSON(w, 200, snap)
}

func (sp *Super) pushDreamWork(ctx context.Context, machineID string) (string, error) {
	sp.memSync.Lock()
	defer sp.memSync.Unlock()
	gen, _ := ctx.Value(dreamGenerationKey{}).(string)
	input := dreamInput{}
	var router string
	if gen == "" {
		router = sp.routerTarget()
		if router == "" || machineID != sp.remoteRouterMachineID() {
			return "", errors.New("远端 Router 目标已变更")
		}
		if st := sp.refreshMemoryLocked(ctx, true); st.State != "synced" {
			// A new node has no directory and cannot declare a complete
			// snapshot. The node independently verifies this before writing.
			if st.State != "pending" {
				return "", fmt.Errorf("启动前远端记忆未同步（%s）", st.State)
			}
			input.Bootstrap = true
		}
	} else {
		b, err := os.ReadFile(filepath.Join(sp.routerDir(), "dream", "input.md"))
		if err != nil {
			return "", err
		}
		input.InputMD = string(b)
		prev, err := sp.baseline(machineID, "dream-receipt")
		if err != nil {
			return "", err
		}
		input.Receipt = prev["digest"]
	}
	b, err := os.ReadFile(filepath.Join(sp.routerDir(), "ROUTER.md"))
	if err != nil {
		return "", err
	}
	input.RouterMD = string(b)
	input.Generation = gen
	if input.Memory, err = readSnapshotDir(sp.memDir(), true); err != nil {
		return "", err
	}
	if input.Dreams, err = readSnapshotDir(filepath.Join(sp.routerDir(), "dreams"), true); err != nil {
		return "", err
	}
	input.Complete = true
	input.Digest = input.digest()
	var ack struct {
		OK                      bool
		Dir, Generation, Digest string
	}
	if err := sp.s.nodeJSON(ctx, machineID, "POST", "/api/node/dream-push", map[string]any{"workspace": input}, &ack); err != nil {
		return "", err
	}
	if !ack.OK || ack.Dir == "" || ack.Generation != gen || ack.Digest != input.Digest {
		return "", errors.New("远端未确认工作区快照，请检查节点版本")
	}
	if gen == "" {
		return ack.Dir, sp.recordBase(router, "router", versions(input.Memory))
	}
	if err := sp.recordBase(machineID, "dream-memory", versions(input.Memory)); err != nil {
		return "", err
	}
	if err := sp.recordBase(machineID, "dream-journals", versions(input.Dreams)); err != nil {
		return "", err
	}
	return ack.Dir, nil
}

func (sp *Super) pullDreamWork(ctx context.Context, d *dreamRun) error {
	var snap dreamSnapshot
	path := "/api/node/dream-pull?generation=" + url.QueryEscape(d.generation)
	if err := sp.s.nodeJSON(ctx, d.machine, "GET", path, nil, &snap); err != nil {
		return err
	}
	if d.generation == "" || snap.Generation != d.generation || !snap.valid() {
		return errors.New("远端 Dream 快照不完整或轮次不匹配")
	}
	sp.memSync.Lock()
	defer sp.memSync.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	journal := journalName(d.at) + ".md"
	base, err := sp.baseline(d.machine, "dream-journals")
	if err != nil {
		return err
	}
	if strings.TrimSpace(snap.Dreams[journal]) == "" || fileRev(snap.Dreams, journal) == base[journal] {
		return errors.New("未找到本轮 Dream 的新日志")
	}
	mc, err := sp.mergeFiles(d.machine, "dream-memory", sp.memDir(), snap.Memory, true, nil)
	if err != nil {
		return err
	}
	jc, err := sp.mergeFiles(d.machine, "dream-journals", filepath.Join(sp.routerDir(), "dreams"), snap.Dreams, true, nil)
	if err != nil {
		return err
	}
	if len(mc)+len(jc) > 0 {
		return errDreamConflict
	}
	return sp.recordBase(d.machine, "dream-receipt", revisions{"digest": snap.Digest})
}
