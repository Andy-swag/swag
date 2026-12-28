package swag

import (
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Swag's memory files, readable and editable from the web UI.

type memFile struct {
	Revision string    `json:"revision"`
	Name     string    `json:"name"`
	Text     string    `json:"text"`
	Size     int64     `json:"size"`
	Mod      time.Time `json:"mod"`
	// The old single-file memory, waiting to be moved into memory/.
	Legacy bool `json:"legacy,omitempty"`
}

func readMemFile(path string) *memFile {
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	b, _ := os.ReadFile(path)
	return &memFile{Revision: revision(string(b)), Name: filepath.Base(path), Text: string(b), Size: fi.Size(), Mod: fi.ModTime()}
}

func (s *Server) superMemory(w http.ResponseWriter, r *http.Request) {
	sp := s.sup
	sp.PullRemoteRouterMemory(r.Context(), false)
	dir := sp.routerDir()
	out := map[string]any{
		"dir":        s.tilde(dir),
		"sync":       sp.syncStatus(),
		"files":      sp.memFiles(),
		"loaded":     sp.loadedSize(),
		"budget":     memoryBudget,
		"dreaming":   sp.dreaming(),
		"next_dream": nil,
		"last_dream": nil,
	}
	if t := sp.lastDream(); !t.IsZero() {
		out["last_dream"] = t
	}
	if t := sp.nextDream(time.Now()); !t.IsZero() {
		out["next_dream"] = t
	}
	dreams := []*memFile{}
	if m, _ := filepath.Glob(filepath.Join(dir, "dreams", "*.md")); len(m) > 0 {
		// Newest first: "2026-11-21-1840" after "2026-11-21", so compare without ".md".
		sort.Slice(m, func(i, j int) bool { return strings.TrimSuffix(m[i], ".md") > strings.TrimSuffix(m[j], ".md") })
		if len(m) > 30 {
			m = m[:30]
		}
		for _, p := range m {
			if f := readMemFile(p); f != nil {
				dreams = append(dreams, f)
			}
		}
	}
	out["dreams"] = dreams
	writeJSON(w, 200, out)
}

func (s *Server) superSaveMemory(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path     string  `json:"path"`
		Revision *string `json:"revision"`
		Text     string  `json:"text"`
	}
	if !decode(w, r, &body) {
		return
	}
	rel := filepath.Clean(filepath.FromSlash(body.Path))
	if !strings.HasSuffix(rel, ".md") || filepath.IsAbs(rel) || strings.HasPrefix(rel, "..") || rel == "messages.md" {
		writeJSON(w, 400, map[string]any{"error": "只能改 memory/ 里的 .md 文件"})
		return
	}
	if len(body.Text) > 256<<10 {
		writeJSON(w, 400, map[string]any{"error": "太长了"})
		return
	}
	text := strings.TrimRight(body.Text, "\n") + "\n"
	status, err := s.sup.saveLocalMemory(r.Context(), filepath.ToSlash(rel), text, body.Revision)
	if err != nil {
		writeJSON(w, 409, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "sync": status, "revision": revision(text)})
}

func (s *Server) superMemorySync(w http.ResponseWriter, r *http.Request) {
	res := s.sup.SyncMemoryMirrors(r.Context())
	writeJSON(w, 200, map[string]any{"ok": true, "results": res, "sync": s.sup.syncStatus()})
}

func (s *Server) superDream(w http.ResponseWriter, r *http.Request) {
	if err := s.sup.StartDream(r.Context(), "manual"); err != nil {
		writeJSON(w, 409, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
