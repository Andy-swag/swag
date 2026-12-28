package swag

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
)

// Only the changed contents travel over the tunnel. The digest covers every
// name and version, including files omitted because the Hub already has them.
type memoryDelta struct {
	Files    map[string]string `json:"files"`
	Removed  []string          `json:"removed,omitempty"`
	Digest   string            `json:"digest,omitempty"`
	Complete bool              `json:"complete"`
}

func memoryDigest(v revisions) string {
	b, _ := json.Marshal(v)
	return revision(string(b))
}

func (s *Server) nodeRouterMemoryDiff(w http.ResponseWriter, r *http.Request) {
	var have revisions
	if !decodeLimit(w, r, maxSyncBodyBytes, &have) {
		return
	}
	nodeMemoryMu.Lock()
	root := nodeRouterMemDir()
	files, err := readSnapshotDir(root, true)
	info, statErr := os.Stat(root)
	nodeMemoryMu.Unlock()
	if err != nil || statErr != nil || !info.IsDir() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "远端记忆目录不可用"})
		return
	}
	delete(files, "messages.md")
	current := versions(files)
	d := memoryDelta{Files: files, Complete: true, Digest: memoryDigest(current)}
	for name, rev := range have {
		if _, ok := current[name]; !ok {
			d.Removed = append(d.Removed, name)
		} else if current[name] == rev {
			delete(d.Files, name)
		}
	}
	writeJSON(w, http.StatusOK, d)
}

func (d memoryDelta) restore(snapshot map[string]string) (map[string]string, error) {
	if !d.Complete || d.Files == nil || d.Digest == "" {
		return nil, errors.New("缺少完整记忆清单")
	}
	for _, name := range d.Removed {
		delete(snapshot, name)
	}
	for name, text := range d.Files {
		snapshot[name] = text
	}
	if memoryDigest(versions(snapshot)) != d.Digest {
		return nil, errors.New("增量记忆版本未匹配")
	}
	return snapshot, nil
}

func (sp *Super) routerSnapshot(ctx context.Context, id string) (map[string]string, error) {
	snapshot, err := readSnapshotDir(sp.memDir(), true)
	if err != nil {
		return nil, err
	}
	delete(snapshot, "messages.md")
	var delta memoryDelta
	err = sp.s.nodeJSON(ctx, id, "POST", "/api/node/router-memory/diff", versions(snapshot), &delta)
	if errors.Is(err, errNodeRouteMissing) {
		// A rolling upgrade can leave the Router on the full snapshot protocol.
		var full memoryDelta
		if err := sp.s.nodeJSON(ctx, id, "GET", "/api/node/router-memory", nil, &full); err != nil {
			return nil, err
		}
		if !full.Complete || full.Files == nil {
			return nil, errors.New("远端清单不完整，请检查节点版本")
		}
		return full.Files, nil
	}
	if err != nil {
		return nil, err
	}
	return delta.restore(snapshot)
}
