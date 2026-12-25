package swag

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Antigravity does not tell herdr which conversation a pane is running, so we
// pair them ourselves. Showing the wrong conversation would leak an unrelated
// session into this pane, so a candidate must be provably this pane's:
//
//   - agy's own index (conversation_summaries.db) lists the pane's cwd as the
//     conversation's workspace, exactly; and
//   - the conversation was born after the agent started (when Swag knows the
//     start time), or within the last few hours otherwise.
//
// Each transcript is claimed by at most one pane.

var agyIndex struct {
	sync.Mutex
	at time.Time
	ws map[string][]string // conversation id → workspace paths
}

func agyWorkspaces(root string) map[string][]string {
	agyIndex.Lock()
	defer agyIndex.Unlock()
	if time.Since(agyIndex.at) < 3*time.Second && agyIndex.ws != nil {
		return agyIndex.ws
	}
	agyIndex.at = time.Now()
	m := map[string][]string{}
	path := filepath.Join(root, "conversation_summaries.db")
	if !isFile(path) {
		agyIndex.ws = m
		return m
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		agyIndex.ws = m
		return m
	}
	defer db.Close()
	rows, err := db.Query(`SELECT conversation_id, workspace_uris FROM conversation_summaries WHERE last_modified_time > ?`,
		time.Now().Add(-48*time.Hour).UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		agyIndex.ws = m
		return m
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		if rows.Scan(&id, &raw) != nil {
			continue
		}
		var uris []string
		json.Unmarshal([]byte(raw), &uris)
		for _, u := range uris {
			m[id] = append(m[id], strings.TrimSuffix(strings.TrimPrefix(u, "file://"), "/"))
		}
	}
	agyIndex.ws = m
	return m
}

func agyConvTimes(transcriptPath string) (born, mod time.Time, ok bool) {
	dir := filepath.Dir(filepath.Dir(filepath.Dir(transcriptPath)))
	di, err := os.Stat(dir)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	born = di.ModTime()
	if bt := birthTime(di); !bt.IsZero() {
		born = bt
	}
	mod = di.ModTime()
	if fi, err := os.Stat(transcriptPath); err == nil {
		mod = fi.ModTime()
	}
	return born, mod, true
}

func agyBornBeforeStart(born, since time.Time) bool {
	if born.Nanosecond() == 0 {
		return born.Before(since.Truncate(time.Second))
	}
	return born.Before(since)
}

func (s *Server) guessAgy(brain, pane, cwd string) string {
	claimed.Lock()
	defer claimed.Unlock()
	since, known := s.startedAt(pane)
	var curPath string
	var curBorn time.Time
	for p, owner := range claimed.m {
		if owner != pane {
			continue
		}
		if !isFile(p) {
			delete(claimed.m, p)
			continue
		}
		born, _, ok := agyConvTimes(p)
		if known {
			// Heal any pre-start stale transcript claimed before startedAt became known.
			if !ok || agyBornBeforeStart(born, since) {
				delete(claimed.m, p)
				continue
			}
			return p
		}
		curPath, curBorn = p, born
		break
	}
	if cwd == "" {
		return curPath
	}
	cwd = strings.TrimSuffix(filepath.Clean(cwd), "/")
	if !known {
		since = time.Now().Add(-6 * time.Hour)
	}
	index := agyWorkspaces(filepath.Dir(brain))

	files, _ := filepath.Glob(filepath.Join(brain, "*", ".system_generated", "logs", "transcript.jsonl"))
	type cand struct {
		path string
		born time.Time
		mod  time.Time
	}
	var cs, recent []cand
	for _, f := range files {
		if owner, taken := claimed.m[f]; taken && owner != pane {
			continue
		}
		dir := filepath.Dir(filepath.Dir(filepath.Dir(f)))
		match := false
		for _, w := range index[filepath.Base(dir)] {
			if w == cwd {
				match = true
				break
			}
		}
		if !match {
			continue
		}
		born, mod, ok := agyConvTimes(f)
		if !ok {
			continue
		}
		if !agyBornBeforeStart(born, since) {
			cs = append(cs, cand{f, born, mod})
		} else if !known && time.Since(mod) <= 48*time.Hour {
			recent = append(recent, cand{f, born, mod})
		}
	}
	if curPath != "" {
		// When start time wasn't known (e.g. after both hub and node restarted),
		// upgrade to a genuinely newer unclaimed transcript born in this workspace.
		var newer []cand
		for _, c := range cs {
			if c.path != curPath && c.born.After(curBorn.Add(time.Second)) {
				newer = append(newer, c)
			}
		}
		if len(newer) == 0 {
			return curPath
		}
		sort.Slice(newer, func(i, j int) bool { return newer[i].mod.After(newer[j].mod) })
		delete(claimed.m, curPath)
		claimed.m[newer[0].path] = pane
		return newer[0].path
	}
	if len(cs) == 0 {
		if len(recent) == 0 {
			return ""
		}
		sort.Slice(recent, func(i, j int) bool { return recent[i].mod.After(recent[j].mod) })
		claimed.m[recent[0].path] = pane
		return recent[0].path
	}
	if !known {
		// Launch time is unknown (e.g. pane started before hub/node restart);
		// pick the most recently active conversation in this workspace rather
		// than the earliest stale one from the 6h fallback window.
		sort.Slice(cs, func(i, j int) bool { return cs[i].mod.After(cs[j].mod) })
		claimed.m[cs[0].path] = pane
		return cs[0].path
	}
	// The earliest conversation after the start is the one the agent opened.
	sort.Slice(cs, func(i, j int) bool { return cs[i].born.Before(cs[j].born) })
	claimed.m[cs[0].path] = pane
	return cs[0].path
}

// agyCLIHome is where the agy CLI keeps its conversations. The desktop app
// keeps its own in ~/.gemini/antigravity (desktop.go); the CLI, in a
// terminal or a herdr pane, uses antigravity-cli (older ones used the app's).
func (s *Server) agyCLIHome() string {
	if d := filepath.Join(s.home, ".gemini", "antigravity-cli"); isDir(d) {
		return d
	}
	return filepath.Join(s.home, ".gemini", "antigravity")
}
