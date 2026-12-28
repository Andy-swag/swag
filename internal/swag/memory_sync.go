package swag

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type memorySyncState struct {
	sync.Mutex
	at        time.Time
	status    memoryStatus
	conflicts map[string]conflictVersion
	target    string
}
type memoryStatus struct {
	State     string   `json:"state"`
	Conflicts []string `json:"conflicts,omitempty"`
}
type revisions map[string]string

func revision(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
func fileRev(files map[string]string, name string) string {
	if s, ok := files[name]; ok {
		return revision(s)
	}
	return ""
}
func versions(files map[string]string) revisions {
	out := revisions{}
	for name, s := range files {
		out[name] = revision(s)
	}
	return out
}
func (sp *Super) ledgerPath(id, kind string) string {
	return filepath.Join(sp.dir, "memory-sync", revision(id)[:24], kind+".json")
}
func (sp *Super) baseline(id, kind string) (revisions, error) {
	b, err := os.ReadFile(sp.ledgerPath(id, kind))
	if os.IsNotExist(err) {
		return revisions{}, nil
	}
	if err != nil {
		return nil, err
	}
	v := revisions{}
	if json.Unmarshal(b, &v) != nil || v == nil {
		return nil, errors.New("同步记录不可读")
	}
	return v, nil
}
func (sp *Super) recordBase(id, kind string, v revisions) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFileAtomic(sp.ledgerPath(id, kind), b, 0600)
}
func currentRev(path string) (string, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return revision(string(b)), nil
}
func updateVersion(path, old, content string, remove bool) error {
	cur, err := currentRev(path)
	if err != nil {
		return err
	}
	if old != cur {
		return errors.New("文件在同步期间发生变化")
	}
	if remove {
		if cur == "" {
			return nil
		}
		return os.Remove(path)
	}
	return writeFileAtomic(path, []byte(content), 0600)
}

type sendFile func(name, old, text string, remove bool) error

// A missing file is a deletion only in a complete snapshot with a known base.
// When both copies changed, keep the Hub file and archive the other revision.
func (sp *Super) mergeFiles(id, kind, root string, remote map[string]string, complete bool, send sendFile) ([]string, error) {
	base, err := sp.baseline(id, kind)
	if err != nil {
		return nil, err
	}
	local, err := readSnapshotDir(root, true)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for k := range local {
		names[k] = true
	}
	for k := range base {
		names[k] = true
	}
	for k := range remote {
		if clean, ok := safeRelPath(k); !ok || clean != k || len(remote[k]) > memZipMaxFileBytes {
			return nil, errors.New("同步清单无效")
		}
		names[k] = true
	}
	var conflicts []string
	var pending error
	for rel := range names {
		if rel == "messages.md" {
			continue
		}
		l, r, b := fileRev(local, rel), fileRev(remote, rel), base[rel]
		if l == r {
			base[rel] = l
			continue
		}
		if r == "" && !complete {
			pending = errors.New("缺少完整清单")
			continue
		}
		switch {
		case l == b:
			if err := updateVersion(filepath.Join(root, rel), l, remote[rel], r == ""); err != nil {
				return conflicts, err
			}
			base[rel] = r
		case r == b:
			if send != nil {
				if err := send(rel, r, local[rel], l == ""); err != nil {
					pending = err
					continue
				}
				base[rel] = l
			}
		default:
			tag := r
			if tag == "" {
				tag = "deleted"
			}
			copyPath := filepath.Join(sp.dir, "memory-conflicts", revision(id)[:12], kind, tag, rel)
			if err := writeFileAtomic(copyPath, []byte(remote[rel]), 0600); err != nil {
				return conflicts, err
			}
			conflicts = append(conflicts, rel)
		}
	}
	slices.Sort(conflicts)
	if err := sp.recordBase(id, kind, base); err != nil {
		return conflicts, err
	}
	return conflicts, pending
}

func (sp *Super) syncStatus() memoryStatus {
	sp.memSync.Lock()
	defer sp.memSync.Unlock()
	return sp.memSync.status
}

func (sp *Super) routerTarget() string {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	id := strings.TrimSpace(sp.st.Settings.RouterMachine)
	if id == "hub" || id == "local" {
		return ""
	}
	return id
}

// Capture pre-edit versions even before the first online sync. Keep the last
// common version across subsequent offline edits, including ZIP replacements.
func (sp *Super) rememberMemoryBase(before revisions) error {
	id := sp.routerTarget()
	if id == "" || len(before) == 0 {
		return nil
	}
	base, err := sp.baseline(id, "router")
	if err != nil {
		return err
	}
	n := len(base)
	for rel, rev := range before {
		if _, known := base[rel]; !known {
			base[rel] = rev
		}
	}
	if len(base) != n {
		return sp.recordBase(id, "router", base)
	}
	return nil
}

func (sp *Super) saveLocalMemory(ctx context.Context, rel, text string, expect *string) (memoryStatus, error) {
	sp.memSync.Lock()
	defer sp.memSync.Unlock()
	if err := ctx.Err(); err != nil {
		return memoryStatus{}, err
	}
	path := filepath.Join(sp.memDir(), rel)
	prev, err := currentRev(path)
	if err != nil {
		return memoryStatus{}, err
	}
	if expect != nil && *expect != prev {
		return memoryStatus{}, errors.New("文件已更新，请先复制草稿，再重新打开文件合并修改")
	}
	if err = sp.rememberMemoryBase(revisions{rel: prev}); err != nil {
		return memoryStatus{}, err
	}
	if err = updateVersion(path, prev, text, false); err != nil {
		return memoryStatus{}, err
	}
	if rel == "instructions.md" {
		sp.disarmInstructionsGuard()
	}
	return sp.refreshMemoryLocked(ctx, true), nil
}

var nodeMemoryMu sync.Mutex

func (sp *Super) PullRemoteRouterMemory(ctx context.Context, force bool) {
	if ctx.Err() != nil {
		return
	}
	sp.memSync.Lock()
	defer sp.memSync.Unlock()
	if ctx.Err() == nil {
		sp.refreshMemoryLocked(ctx, force)
	}
}

func (sp *Super) refreshMemoryLocked(ctx context.Context, force bool) memoryStatus {
	target := sp.routerTarget()
	if target == "" {
		sp.memSync.target = ""
		sp.memSync.conflicts = nil
		sp.memSync.status = memoryStatus{State: "local"}
		return sp.memSync.status
	}
	if !force && sp.memSync.target == target && time.Since(sp.memSync.at) < 4*time.Second {
		return sp.memSync.status
	}
	sp.memSync.target = target
	sp.memSync.conflicts = nil
	// Readers queue behind the network round trip. Start the freshness
	// window on completion, even when the pull took longer than the window.
	sp.memSync.at = time.Time{}
	defer func() {
		if ctx.Err() == nil {
			sp.memSync.at = time.Now()
		}
	}()
	sp.memSync.status = memoryStatus{State: "pending"}
	id := sp.remoteRouterMachineID()
	if id == "" || ctx.Err() != nil {
		return sp.memSync.status
	}
	syncCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	files, err := sp.routerSnapshot(syncCtx, id)
	if err != nil || syncCtx.Err() != nil {
		return sp.memSync.status
	}
	send := func(name, old, text string, remove bool) error {
		return sp.sendMemoryVersion(syncCtx, id, name, old, text, remove)
	}
	conflicts, err := sp.mergeFiles(target, "router", sp.memDir(), files, true, send)
	if len(conflicts) > 0 {
		sp.memSync.conflicts = map[string]conflictVersion{}
		for _, name := range conflicts {
			sp.memSync.conflicts[name] = conflictVersion{Text: files[name], Revision: fileRev(files, name)}
		}
		sp.memSync.status = memoryStatus{State: "conflict", Conflicts: conflicts}
	} else if err == nil {
		sp.memSync.status = memoryStatus{State: "synced"}
	}
	return sp.memSync.status
}
