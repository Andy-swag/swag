package swag

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"time"
)

type conflictVersion struct {
	Text     string `json:"text"`
	Revision string `json:"revision"`
}

func (s *Server) superMemoryConflict(w http.ResponseWriter, r *http.Request) {
	var body struct{ Path, Choice, Local, Remote string }
	if !decode(w, r, &body) {
		return
	}
	if !isAllowedMemoryRel(body.Path) || filepath.ToSlash(filepath.Clean(body.Path)) != body.Path {
		writeJSON(w, 400, map[string]any{"error": "无效的记忆文件"})
		return
	}
	sp := s.sup
	sp.memSync.Lock()
	defer sp.memSync.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	status := sp.refreshMemoryLocked(ctx, true)
	if !slices.Contains(status.Conflicts, body.Path) {
		writeJSON(w, 409, map[string]any{"error": "同步状态已变化，请刷新后重试"})
		return
	}
	remote, ok := sp.memSync.conflicts[body.Path]
	localFiles, err := readSnapshotDir(sp.memDir(), true)
	if err != nil || !ok {
		writeJSON(w, 409, map[string]any{"error": "无法读取完整版本，请稍后重试"})
		return
	}
	local := conflictVersion{Text: localFiles[body.Path], Revision: fileRev(localFiles, body.Path)}
	if body.Choice == "" {
		writeJSON(w, 200, map[string]any{"local": local, "remote": remote})
		return
	}
	if !s.isHumanBrowserSession(r, "resolve-memory") || body.Remote != remote.Revision || body.Local != local.Revision {
		writeJSON(w, 409, map[string]any{"error": "版本或登录状态有变化，请重新比较"})
		return
	}
	switch body.Choice {
	case "remote":
		if local.Revision != "" {
			backup := filepath.Join(sp.dir, "memory-conflicts", revision(sp.routerTarget())[:12], "hub", local.Revision, body.Path)
			if err = writeFileAtomic(backup, []byte(local.Text), 0600); err != nil {
				fail(w, err)
				return
			}
		}
		err = updateVersion(filepath.Join(sp.memDir(), body.Path), local.Revision, remote.Text, remote.Revision == "")
	case "local":
		err = sp.sendMemoryVersion(ctx, sp.remoteRouterMachineID(), body.Path, remote.Revision, local.Text, local.Revision == "")
	default:
		writeJSON(w, 400, map[string]any{"error": "请选择要保留的版本"})
		return
	}
	if err != nil {
		writeJSON(w, 409, map[string]any{"error": "保存失败，请核对最新版本"})
		return
	}
	if body.Path == "instructions.md" {
		sp.disarmInstructionsGuard()
	}
	writeJSON(w, 200, map[string]any{"ok": true, "sync": sp.refreshMemoryLocked(ctx, true)})
}

func (sp *Super) sendMemoryVersion(ctx context.Context, id, name, old, text string, remove bool) error {
	if id == "" {
		return errors.New("远端不可用")
	}
	var ack struct {
		OK bool `json:"ok"`
	}
	err := sp.s.nodeJSON(ctx, id, "POST", "/api/node/router-memory", map[string]any{"path": name, "text": text, "base": old, "remove": remove}, &ack)
	if err != nil {
		return err
	}
	if !ack.OK {
		return errors.New("远端未确认")
	}
	return nil
}
