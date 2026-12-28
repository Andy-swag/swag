package swag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Cross-machine control-plane sync over the existing yamux HTTP tunnel:
//   1. Read-only memory mirror (Hub → all online nodes at ~/.swag/memory-mirror/)
//   2. Remote Dream workspace push/pull (Hub ↔ DreamMachine at ~/.swag/dream-work/)
//   3. Opt-in external desktop/CLI session digest pull for Dream
//   4. Remote Lark CLI proxy (Hub → LarkMachine e.g. dev-node-1)

const (
	mirrorSubdir     = "memory-mirror"
	dreamWorkSubdir  = "dream-work"
	maxSyncBodyBytes = 16 << 20
)

func safeRelPath(rel string) (string, bool) {
	rel = filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "../") || strings.Contains(rel, "/../") {
		return "", false
	}
	return rel, true
}

func collectDirFiles(root string, skipDotApple bool) map[string]string {
	files, _ := readSnapshotDir(root, skipDotApple)
	return files
}

func readSnapshotDir(root string, skipApple bool) (map[string]string, error) {
	out := map[string]string{}
	var total int
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root && os.IsNotExist(err) {
				return nil
			}
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if strings.HasSuffix(name, ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		if skipApple && (strings.HasPrefix(name, "._") || name == ".DS_Store") || strings.HasPrefix(name, ".swag-tmp-") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > memZipMaxFileBytes {
			return fmt.Errorf("无法同步 %s，要求普通文件且不超过 2 MiB", rel)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		total += len(b)
		if !utf8.Valid(b) || len(b) > memZipMaxFileBytes || total > maxSyncBodyBytes {
			return fmt.Errorf("无法完整采集 %s，已停止同步", rel)
		}
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func applyDirMirror(root string, files map[string]string, prune bool) error {
	if files == nil {
		return errors.New("缺少同步清单")
	}
	for name, text := range files {
		if len(text) > memZipMaxFileBytes {
			return errors.New("文件超过同步上限")
		}
		if c, ok := safeRelPath(name); !ok || c != name {
			// Import valid entries, but a filtered mirror is never authoritative for deletions.
			prune = false
		}
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	before, err := readSnapshotDir(root, true)
	if err != nil {
		return err
	}
	for name, text := range files {
		if c, ok := safeRelPath(name); !ok || c != name {
			continue
		}
		if v, ok := before[name]; ok && v == text {
			continue
		}
		if err := updateVersion(filepath.Join(root, name), fileRev(before, name), text, false); err != nil {
			return err
		}
	}
	if prune {
		for name := range before {
			if _, ok := files[name]; !ok && name != "README-MIRROR.md" {
				if err := updateVersion(filepath.Join(root, name), fileRev(before, name), "", true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------- node endpoints

func (s *Server) nodeRoutesExtra(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/node/memory-mirror", s.nodeReceiveMemoryMirror)
	mux.HandleFunc("POST /api/node/dream-push", s.nodeDreamPush)
	mux.HandleFunc("POST /api/node/router-doc", s.nodeRouterDoc)
	mux.HandleFunc("GET /api/node/dream-pull", s.nodeDreamPull)
	mux.HandleFunc("GET /api/node/dream-external", s.nodeDreamExternal)
	mux.HandleFunc("GET /api/node/lark-status", s.nodeLarkStatus)
	mux.HandleFunc("POST /api/node/lark-send", s.nodeLarkSend)
	mux.HandleFunc("POST /api/node/lark-resolve", s.nodeLarkResolve)
	mux.HandleFunc("GET /api/node/usage", s.nodeUsage)
	mux.HandleFunc("GET /api/node/quota", s.nodeQuota)
	mux.HandleFunc("GET /api/node/context-usage", s.nodeContextUsage)
	mux.HandleFunc("GET /api/node/router-memory", s.nodeRouterMemoryGet)
	mux.Handle("POST /api/node/router-memory/diff", gzipMiddleware(http.HandlerFunc(s.nodeRouterMemoryDiff)))
	mux.HandleFunc("POST /api/node/router-memory", s.nodeRouterMemorySave)
}

func (s *Server) nodeReceiveMemoryMirror(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Files map[string]string `json:"files"`
	}
	if !decodeLimit(w, r, maxSyncBodyBytes, &body) {
		return
	}
	dir := filepath.Join(swagDir(), mirrorSubdir)
	if err := applyDirMirror(dir, body.Files, true); err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	readme := "# Swag Memory Mirror (Read-Only)\n\nSynced automatically from the Swag Hub at " + time.Now().Format("2006-01-02 15:04:05") + ".\nDo not edit files here; changes are overwritten on the next sync.\n"
	_ = os.WriteFile(filepath.Join(dir, "README-MIRROR.md"), []byte(readme), 0o600)
	writeJSON(w, 200, map[string]any{"ok": true, "dir": dir, "files": len(body.Files)})
}

func writeRouterDocFiles(dir, doc string) {
	for _, name := range []string{"ROUTER.md", "CLAUDE.md", "AGENTS.md", "GEMINI.md"} {
		_ = os.WriteFile(filepath.Join(dir, name), []byte(doc), 0o600)
	}
}

func (s *Server) nodeRouterDoc(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RouterMD string `json:"router_md"`
	}
	if !decode(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.RouterMD) == "" {
		writeJSON(w, 400, map[string]any{"error": "missing router_md"})
		return
	}
	work := filepath.Join(swagDir(), dreamWorkSubdir)
	if err := os.MkdirAll(work, 0o700); err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	writeRouterDocFiles(work, body.RouterMD)
	writeJSON(w, 200, map[string]any{"ok": true, "dir": work})
}

func nodeRouterMemDir() string {
	dw := filepath.Join(swagDir(), dreamWorkSubdir, "memory")
	if fi, err := os.Stat(dw); err == nil && fi.IsDir() {
		return dw
	}
	return filepath.Join(swagDir(), "router", "memory")
}

func (s *Server) nodeRouterMemoryGet(w http.ResponseWriter, r *http.Request) {
	nodeMemoryMu.Lock()
	defer nodeMemoryMu.Unlock()
	files, err := readSnapshotDir(nodeRouterMemDir(), true)
	if err != nil {
		fail(w, err)
		return
	}
	_, statErr := os.Stat(nodeRouterMemDir())
	writeJSON(w, 200, map[string]any{"files": files, "complete": statErr == nil})
}
func (s *Server) nodeRouterMemorySave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path, Text string
		Base       *string
		Remove     bool
	}
	if !decodeLimit(w, r, maxSyncBodyBytes, &body) {
		return
	}
	rel, ok := safeRelPath(body.Path)
	if !ok || rel != body.Path || rel == "messages.md" || !isAllowedMemoryRel(rel) || body.Base == nil || len(body.Text) > memZipMaxFileBytes {
		writeJSON(w, 400, map[string]any{"error": "invalid memory version or path"})
		return
	}
	nodeMemoryMu.Lock()
	defer nodeMemoryMu.Unlock()
	if err := updateVersion(filepath.Join(nodeRouterMemDir(), rel), *body.Base, body.Text, body.Remove); err != nil {
		writeJSON(w, 409, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) nodeDreamExternal(w http.ResponseWriter, r *http.Request) {
	sinceRaw := strings.TrimSpace(r.URL.Query().Get("since"))
	var since time.Time
	if sinceRaw != "" {
		since, _ = time.Parse(time.RFC3339, sinceRaw)
	}
	var cwds []string
	if raw := strings.TrimSpace(r.URL.Query().Get("cwds")); raw != "" {
		for _, c := range strings.Split(raw, ",") {
			if c = strings.TrimSpace(c); c != "" {
				cwds = append(cwds, expandIn(s.home, c))
			}
		}
	}
	pinned := map[string]bool{}
	if raw := strings.TrimSpace(r.URL.Query().Get("pinned")); raw != "" {
		for _, p := range strings.Split(raw, ",") {
			if p = strings.TrimSpace(p); p != "" {
				pinned[p] = true
			}
		}
	}
	digest := s.buildLocalExternalDreamDigest(since, cwds, pinned)
	writeJSON(w, 200, map[string]any{"digest": digest})
}

func (s *Server) buildLocalExternalDreamDigest(since time.Time, cwds []string, pinned map[string]bool) string {
	rawRows, _ := s.desktopRows()
	if len(rawRows) == 0 {
		return ""
	}
	rows := append([]desktopRow(nil), rawRows...)
	const maxBytes = 40 << 10
	var b strings.Builder
	matchCwd := func(dir string) bool {
		if len(cwds) == 0 {
			return true
		}
		dir = filepath.Clean(dir)
		for _, prefix := range cwds {
			prefix = filepath.Clean(prefix)
			if dir == prefix || strings.HasPrefix(dir, prefix+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].updated.After(rows[j].updated) })
	count := 0
	for _, row := range rows {
		isPinned := pinned[row.session] || pinned[row.id] || pinned[row.kind+":"+row.session]
		if !isPinned {
			if !since.IsZero() && row.updated.Before(since) {
				continue
			}
			if !matchCwd(row.cwd) {
				continue
			}
		}
		if row.path == "" {
			continue
		}
		tr := newTranscript(row.path, row.format)
		tr.update()
		if len(tr.msgs) == 0 {
			continue
		}
		var sec strings.Builder
		fmt.Fprintf(&sec, "\n### %s · %s (%s, updated %s)\n", row.app, clip(oneLine(row.title), 80), s.tilde(row.cwd), row.updated.Format("01-02 15:04"))
		start := 0
		if len(tr.msgs) > 12 {
			start = len(tr.msgs) - 12
		}
		for _, m := range tr.msgs[start:] {
			switch m.Kind {
			case "user":
				fmt.Fprintf(&sec, "USER: %s\n", clip(oneLine(m.Text), 400))
			case "assistant":
				fmt.Fprintf(&sec, "ASSISTANT: %s\n", clip(oneLine(m.Text), 500))
			}
		}
		if b.Len()+sec.Len() > maxBytes {
			break
		}
		b.WriteString(sec.String())
		count++
		if count >= 12 {
			break
		}
	}
	return b.String()
}

type larkNoticeWire struct {
	Tone       string   `json:"tone"`
	Text       string   `json:"text"`
	EntryID    string   `json:"entry_id,omitempty"`
	Ref        string   `json:"ref,omitempty"`
	Re         *Quote   `json:"re,omitempty"`
	Options    []string `json:"options,omitempty"`
	OptionURLs []string `json:"option_urls,omitempty"`
	Check      bool     `json:"check,omitempty"`
	Approval   bool     `json:"approval,omitempty"`
	LarkOwner  string   `json:"lark_owner,omitempty"`
}

func (s *Server) nodeLarkStatus(w http.ResponseWriter, r *http.Request) {
	_, _, who, problem := lark.get(r.URL.Query().Has("fresh"))
	writeJSON(w, 200, map[string]any{"ready": problem == "", "who": who, "problem": problem})
}

func (s *Server) nodeLarkSend(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Notices []larkNoticeWire `json:"notices"`
		Link    string           `json:"link"`
	}
	if !decode(w, r, &body) {
		return
	}
	if err := larkSend(wireToNotices(body.Notices), body.Link); err != nil {
		writeJSON(w, 502, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) nodeLarkResolve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Keys  []string `json:"keys"`
		Label string   `json:"label"`
	}
	if !decode(w, r, &body) {
		return
	}
	n := larkResolveCards(r.Context(), body.Keys, body.Label)
	writeJSON(w, 200, map[string]any{"ok": true, "updated": n})
}

func (s *Server) nodeContextUsage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind := strings.TrimSpace(q.Get("kind"))
	session := strings.TrimSpace(q.Get("session"))
	pane := strings.TrimSpace(q.Get("pane"))
	cwd := strings.TrimSpace(q.Get("cwd"))
	if ms, err := strconv.ParseInt(strings.TrimSpace(q.Get("started")), 10, 64); err == nil && ms > 0 && pane != "" {
		s.markStartedAt(pane, time.UnixMilli(ms))
	}
	if cwd == "" && pane != "" && s.herdr != nil {
		if agents, err := s.herdr.Agents(r.Context()); err == nil {
			for _, ag := range agents {
				if ag.PaneID == pane && deref(ag.Cwd) != "" {
					cwd = deref(ag.Cwd)
					break
				}
			}
		}
	}
	if cwd == "" {
		cwd = filepath.Dir(nodeRouterMemDir())
	}
	win, _ := strconv.Atoi(strings.TrimSpace(q.Get("window")))
	var u ctxUsage
	if kind != "" && (session != "" || kind == "agy") {
		if path, format := s.findTranscript(kind, "id", session, pane, cwd); path != "" {
			u = contextUsage(path, format, win)
		}
	}
	writeJSON(w, 200, map[string]any{"used": u.Used, "window": u.Window})
}

func (s *Server) remoteContextUsage(ctx context.Context, machineID, kind, session, rawPane, cwd string, window int) ctxUsage {
	if s == nil || machineID == "" || kind == "" {
		return ctxUsage{}
	}
	q := url.Values{}
	q.Set("kind", kind)
	if session != "" {
		q.Set("session", session)
	}
	if rawPane != "" {
		q.Set("pane", rawPane)
		if since, ok := s.startedAt(rawPane + "@" + machineID); ok {
			q.Set("started", strconv.FormatInt(since.UnixMilli(), 10))
		} else if since, ok := s.startedAt(rawPane); ok {
			q.Set("started", strconv.FormatInt(since.UnixMilli(), 10))
		}
	}
	if cwd != "" {
		q.Set("cwd", cwd)
	}
	if window > 0 {
		q.Set("window", strconv.Itoa(window))
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var res struct {
		Used   int `json:"used"`
		Window int `json:"window"`
	}
	if err := s.nodeJSON(cctx, machineID, "GET", "/api/node/context-usage?"+q.Encode(), nil, &res); err != nil {
		return ctxUsage{}
	}
	return ctxUsage{Used: res.Used, Window: res.Window}
}

// ---------------------------------------------------------------- hub helpers

var errNodeRouteMissing = errors.New("node endpoint unavailable")

func (s *Server) nodeJSON(ctx context.Context, machineID, method, path string, reqBody any, respOut any) error {
	client, err := s.herdr.Client(machineID)
	if err != nil {
		return err
	}
	var body io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://node"+path, body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSyncBodyBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxSyncBodyBytes {
		return errors.New("远端响应超过 16 MiB")
	}
	if resp.StatusCode == http.StatusNotFound && strings.TrimSpace(string(raw)) == "404 page not found" {
		return fmt.Errorf("%w: %s %s HTTP 404", errNodeRouteMissing, method, path)
	}
	if resp.StatusCode >= 300 {
		var er struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &er) == nil && er.Error != "" {
			return errors.New(er.Error)
		}
		return fmt.Errorf("node %s %s: HTTP %d", machineID, path, resp.StatusCode)
	}
	if respOut != nil {
		return json.Unmarshal(raw, respOut)
	}
	return nil
}

func (sp *Super) remoteRouterMachineID() string {
	if sp.s == nil || sp.s.herdr == nil {
		return ""
	}
	sp.mu.Lock()
	want := strings.TrimSpace(sp.st.Settings.RouterMachine)
	sp.mu.Unlock()
	if want == "" || want == "hub" || want == "local" {
		return ""
	}
	for _, m := range sp.s.herdr.Machines() {
		if !m.Local && m.Online && (m.ID == want || m.Name == want) {
			return m.ID
		}
	}
	return ""
}

// SyncMemoryMirrors pushes the Hub's authoritative memory/ directory as a
// read-only mirror (~/.swag/memory-mirror/) to every online remote node.
func (sp *Super) SyncMemoryMirrors(ctx context.Context) map[string]string {
	return sp.syncMemoryMirrors(ctx, true)
}

func (sp *Super) syncMemoryMirrors(ctx context.Context, pullFirst bool) map[string]string {
	results := map[string]string{}
	if sp.s == nil || sp.s.herdr == nil {
		return results
	}
	if pullFirst {
		sp.PullRemoteRouterMemory(ctx, true)
	}
	files, err := readSnapshotDir(sp.memDir(), true)
	if err != nil {
		results["hub"] = "error: " + err.Error()
		return results
	}
	machines := sp.s.herdr.Machines()
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, m := range machines {
		if m.Local || !m.Online {
			continue
		}
		wg.Add(1)
		go func(m Machine) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
			defer cancel()
			err := sp.s.nodeJSON(cctx, m.ID, "POST", "/api/node/memory-mirror", map[string]any{"files": files}, nil)
			mu.Lock()
			if err != nil {
				results[m.Name] = "error: " + err.Error()
				if shouldLogMirrorErr(m.Name) {
					log.Printf("memory-mirror sync to %s: %v", m.Name, err)
				}
			} else {
				clearMirrorErr(m.Name)
				results[m.Name] = fmt.Sprintf("ok (%d files)", len(files))
			}
			mu.Unlock()
		}(m)
	}
	wg.Wait()
	return results
}

func (sp *Super) notifyRouterDocChanged(doc []byte) {
	sp.mu.Lock()
	want := strings.TrimSpace(sp.st.Settings.RouterMachine)
	sp.mu.Unlock()
	queue := func() {
		sp.mu.Lock()
		defer sp.mu.Unlock()
		if t := sp.rereadTrig; t != nil && t.Status == "queued" {
			return
		}
		sp.rereadTrig = sp.ingestLocked("system", mainThread, "swag", "ROUTER.md changed (a new Swag build or new settings). Re-read ROUTER.md and memory/instructions.md now and work by them from here on. Nothing to tell the human.", "", "", "")
	}
	if want == "" || want == "hub" || sp.s == nil {
		queue()
		return
	}
	docCopy := string(doc)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for i := 0; i < 8; i++ {
			if m := onlineMachineByName(sp.s, want); m != nil && m.ID != "" {
				reqCtx, reqCancel := context.WithTimeout(ctx, 8*time.Second)
				err := sp.s.nodeJSON(reqCtx, m.ID, "POST", "/api/node/router-doc", map[string]any{"router_md": docCopy}, nil)
				reqCancel()
				if err == nil {
					break
				}
			}
			if sleepCtx(ctx, 2*time.Second) != nil {
				break
			}
		}
		queue()
	}()
}

// collectExternalDreamInput pulls opted-in external session digests from Hub
// and all online nodes configured with DreamInclude or manually pinned sessions.
func (sp *Super) collectExternalDreamInput(ctx context.Context, since time.Time) string {
	if sp.s == nil || sp.s.herdr == nil {
		return ""
	}
	st := sp.settings()
	pinnedByMachine := map[string][]string{}
	for _, ref := range st.DreamPinned {
		parts := strings.SplitN(ref, ":", 2)
		if len(parts) == 2 {
			pinnedByMachine[parts[0]] = append(pinnedByMachine[parts[0]], parts[1])
		} else if ref != "" {
			pinnedByMachine["hub"] = append(pinnedByMachine["hub"], ref)
		}
	}
	var out strings.Builder
	for _, m := range sp.s.herdr.Machines() {
		key := m.ID
		if m.Local {
			key = "hub"
		}
		pol := st.PolicyFor(m.ID, m.Local)
		pins := append([]string(nil), pinnedByMachine[key]...)
		if m.Name != "" && m.Name != key {
			pins = append(pins, pinnedByMachine[m.Name]...)
		}
		if !pol.DreamInclude && len(pins) == 0 {
			continue
		}
		var digest string
		if m.Local {
			pinSet := map[string]bool{}
			for _, p := range pins {
				pinSet[p] = true
			}
			digest = sp.s.buildLocalExternalDreamDigest(since, pol.DreamCwds, pinSet)
		} else if m.Online {
			q := url.Values{}
			if !since.IsZero() {
				q.Set("since", since.Format(time.RFC3339))
			}
			if len(pol.DreamCwds) > 0 {
				q.Set("cwds", strings.Join(pol.DreamCwds, ","))
			}
			if len(pins) > 0 {
				q.Set("pinned", strings.Join(pins, ","))
			}
			var res struct {
				Digest string `json:"digest"`
			}
			cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := sp.s.nodeJSON(cctx, m.ID, "GET", "/api/node/dream-external?"+q.Encode(), nil, &res)
			cancel()
			if err == nil {
				digest = res.Digest
			}
		}
		if strings.TrimSpace(digest) != "" {
			fmt.Fprintf(&out, "\n### Machine: %s\n%s\n", m.Name, digest)
		}
	}
	return out.String()
}

// resolveLarkMachine returns the target machine ID for lark-cli ("" = local Hub).
func (s *Server) resolveLarkMachine() (string, string) {
	if s == nil || s.sup == nil {
		return "", ""
	}
	want := strings.TrimSpace(s.sup.settings().LarkMachine)
	if want == "" || want == "hub" || want == "local" {
		return "", ""
	}
	id := s.machineByName(want)
	if id == "" {
		return "", want
	}
	return id, want
}

func (s *Server) larkStatus(ctx context.Context, fresh bool) (ready bool, who, via, problem string) {
	id, want := s.resolveLarkMachine()
	if want != "" && id == "" {
		return false, "", want, "指定的飞书机器「" + want + "」未在线"
	}
	if id != "" {
		q := ""
		if fresh {
			q = "?fresh=1"
		}
		var res struct {
			Ready   bool   `json:"ready"`
			Who     string `json:"who"`
			Problem string `json:"problem"`
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := s.nodeJSON(cctx, id, "GET", "/api/node/lark-status"+q, nil, &res); err != nil {
			return false, "", want, "无法访问 " + want + " 的 lark-cli：" + err.Error()
		}
		return res.Ready, res.Who, want, res.Problem
	}
	_, _, who, problem = lark.get(fresh)
	return problem == "", who, "hub", problem
}

func (s *Server) larkNotify(ctx context.Context, ns []notice, link string) error {
	id, want := s.resolveLarkMachine()
	if want != "" && id == "" {
		return fmt.Errorf("指定的飞书机器 %q 未在线", want)
	}
	ns = matchingLarkNotices(ns, func(n notice) bool {
		return n.larkMachine == "" || n.larkMachine == id || (id == "" && n.larkMachine == "hub")
	})
	if len(ns) == 0 {
		return nil
	}
	if id != "" {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return s.nodeJSON(cctx, id, "POST", "/api/node/lark-send", map[string]any{"notices": noticesToWire(ns), "link": link}, nil)
	}
	return larkSend(ns, link)
}

func (s *Server) larkResolve(ctx context.Context, keys []string, label string) {
	if s == nil || len(keys) == 0 {
		return
	}
	if s.sup != nil && !s.sup.settings().NotifyLark {
		return
	}
	id, want := s.resolveLarkMachine()
	if want != "" && id == "" {
		return
	}
	if id != "" {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		_ = s.nodeJSON(cctx, id, "POST", "/api/node/lark-resolve", map[string]any{"keys": keys, "label": label}, nil)
		return
	}
	larkResolveCards(ctx, keys, label)
}
