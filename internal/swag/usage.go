package swag

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type TokenBucket struct {
	Input     int64 `json:"input"`
	Cached    int64 `json:"cached"`
	Output    int64 `json:"output"`
	Reasoning int64 `json:"reasoning,omitempty"`
	Total     int64 `json:"total"`
	Sessions  int   `json:"sessions"`
}

func (b *TokenBucket) add(o TokenBucket) {
	b.Input += o.Input
	b.Cached += o.Cached
	b.Output += o.Output
	b.Reasoning += o.Reasoning
	b.Total += o.Total
	b.Sessions += o.Sessions
}

type NodeUsage struct {
	Machine string                 `json:"machine"`
	Days    int                    `json:"days"`
	Total   TokenBucket            `json:"total"`
	ByDay   map[string]TokenBucket `json:"by_day"`
	ByModel map[string]TokenBucket `json:"by_model"`
	ByKind  map[string]TokenBucket `json:"by_kind"`
}

type usageCacheEntry struct {
	at   time.Time
	data NodeUsage
}

var localUsageCache = struct {
	sync.Mutex
	byDays map[int]usageCacheEntry
}{byDays: map[int]usageCacheEntry{}}

type parsedUsageFile struct {
	modUnix     int64
	size        int64
	codex       []codexUsageSlice
	claudeModel string
	claudeTok   TokenBucket
	claudeDay   string
}

var usageFileCache = struct {
	sync.RWMutex
	m map[string]parsedUsageFile
}{m: map[string]parsedUsageFile{}}

type superUsageCacheEntry struct {
	at   time.Time
	resp map[string]any
}

var superUsageCache = struct {
	sync.Mutex
	byDays     map[int]superUsageCacheEntry
	refreshing map[int]bool
}{
	byDays:     map[int]superUsageCacheEntry{},
	refreshing: map[int]bool{},
}

var (
	needleTurnContext = []byte(`"turn_context"`)
	needleTokenCount  = []byte(`"token_count"`)
	needleInputTokens = []byte(`"input_tokens"`)
)

type codexUsageSlice struct {
	day   string
	model string
	tok   TokenBucket
}

type codexRawUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

func usageWindowStart(now time.Time, days int) time.Time {
	if days <= 0 || days > 90 {
		days = 7
	}
	y, m, d := now.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, now.Location()).AddDate(0, 0, -(days - 1))
}

func scanCodexRolloutBuckets(path string, cutoff time.Time, fallbackDay string) []codexUsageSlice {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 256<<10)
	model := ""
	var prev TokenBucket
	seenFirst := false
	byKey := map[string]*codexUsageSlice{}
	var order []string
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if bytes.Contains(line, needleTurnContext) {
				var tc struct {
					Payload struct {
						Model string `json:"model"`
					} `json:"payload"`
				}
				if json.Unmarshal(line, &tc) == nil && tc.Payload.Model != "" {
					model = tc.Payload.Model
				}
			}
			if bytes.Contains(line, needleTokenCount) {
				var ev struct {
					Timestamp string `json:"timestamp"`
					Payload   struct {
						Info *struct {
							TotalTokenUsage codexRawUsage  `json:"total_token_usage"`
							LastTokenUsage  *codexRawUsage `json:"last_token_usage"`
						} `json:"info"`
					} `json:"payload"`
				}
				if json.Unmarshal(line, &ev) == nil && ev.Payload.Info != nil {
					u := ev.Payload.Info.TotalTokenUsage
					if u.TotalTokens > 0 && !seenFirst {
						seenFirst = true
						// Forked/resumed Codex rollouts inherit parent total_token_usage;
						// subtract inherited baseline so only this file's turns are counted.
						if lt := ev.Payload.Info.LastTokenUsage; lt != nil && lt.TotalTokens > 0 && u.TotalTokens > lt.TotalTokens {
							prev = TokenBucket{
								Input:     max(u.InputTokens-lt.InputTokens, 0),
								Cached:    max(u.CachedInputTokens-lt.CachedInputTokens, 0),
								Output:    max(u.OutputTokens-lt.OutputTokens, 0),
								Reasoning: max(u.ReasoningOutputTokens-lt.ReasoningOutputTokens, 0),
								Total:     max(u.TotalTokens-lt.TotalTokens, 0),
							}
						}
					}
					if u.TotalTokens > prev.Total {
						delta := TokenBucket{
							Input:     max(u.InputTokens-prev.Input, 0),
							Cached:    max(u.CachedInputTokens-prev.Cached, 0),
							Output:    max(u.OutputTokens-prev.Output, 0),
							Reasoning: max(u.ReasoningOutputTokens-prev.Reasoning, 0),
							Total:     u.TotalTokens - prev.Total,
						}
						prev = TokenBucket{
							Input:     u.InputTokens,
							Cached:    u.CachedInputTokens,
							Output:    u.OutputTokens,
							Reasoning: u.ReasoningOutputTokens,
							Total:     u.TotalTokens,
						}
						day := fallbackDay
						inWindow := true
						if ev.Timestamp != "" {
							if ts, perr := time.Parse(time.RFC3339Nano, ev.Timestamp); perr == nil {
								if !cutoff.IsZero() && ts.Before(cutoff) {
									inWindow = false
								} else {
									day = ts.Local().Format("2006-01-02")
								}
							}
						}
						if inWindow {
							m := model
							if m == "" {
								m = "codex-unknown"
							}
							key := day + "\x00" + m
							sl, ok := byKey[key]
							if !ok {
								sl = &codexUsageSlice{day: day, model: m}
								byKey[key] = sl
								order = append(order, key)
							}
							sl.tok.add(delta)
						}
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	out := make([]codexUsageSlice, 0, len(order))
	for i, k := range order {
		sl := byKey[k]
		if i == len(order)-1 {
			sl.tok.Sessions = 1
		}
		out = append(out, *sl)
	}
	return out
}

func scanCodexRolloutUsage(path string) (model string, tok TokenBucket) {
	slices := scanCodexRolloutBuckets(path, time.Time{}, "")
	for _, sl := range slices {
		model = sl.model
		tok.add(sl.tok)
	}
	if model == "" {
		model = "codex-unknown"
	}
	return model, tok
}

func scanClaudeSessionUsage(path string) (model string, tok TokenBucket) {
	f, err := os.Open(path)
	if err != nil {
		return "", tok
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 256<<10)
	byMsg := map[string]TokenBucket{}
	var order []string
	anon := 0
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && bytes.Contains(line, needleInputTokens) {
			var ev struct {
				Message struct {
					ID    string `json:"id"`
					Model string `json:"model"`
					Usage *struct {
						InputTokens              int64 `json:"input_tokens"`
						CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
						CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
						OutputTokens             int64 `json:"output_tokens"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &ev) == nil && ev.Message.Usage != nil {
				if ev.Message.Model != "" && !strings.HasPrefix(ev.Message.Model, "<") {
					model = ev.Message.Model
				}
				u := ev.Message.Usage
				in := u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
				cur := TokenBucket{
					Input:  in,
					Cached: u.CacheReadInputTokens,
					Output: u.OutputTokens,
					Total:  in + u.OutputTokens,
				}
				key := ev.Message.ID
				if key == "" {
					anon++
					key = fmt.Sprintf("anon-%d", anon)
				}
				if prev, ok := byMsg[key]; !ok {
					byMsg[key] = cur
					order = append(order, key)
				} else if cur.Total >= prev.Total {
					byMsg[key] = cur
				}
			}
		}
		if err != nil {
			break
		}
	}
	for _, k := range order {
		tok.add(byMsg[k])
	}
	if tok.Total > 0 {
		tok.Sessions = 1
	}
	if model == "" {
		model = "claude-unknown"
	}
	return model, tok
}

type usageFileTask struct {
	path    string
	kind    string
	modUnix int64
	size    int64
	day     string
}

func getOrParseUsageFiles(tasks []usageFileTask) map[string]parsedUsageFile {
	results := make(map[string]parsedUsageFile, len(tasks))
	var misses []usageFileTask

	usageFileCache.RLock()
	for _, t := range tasks {
		if ent, ok := usageFileCache.m[t.path]; ok && ent.modUnix == t.modUnix && ent.size == t.size {
			results[t.path] = ent
		} else {
			misses = append(misses, t)
		}
	}
	usageFileCache.RUnlock()

	if len(misses) == 0 {
		return results
	}

	workers := min(max(runtime.NumCPU(), 2), 4)
	if len(misses) < workers {
		workers = len(misses)
	}
	parsed := make([]parsedUsageFile, len(misses))
	jobs := make(chan int, len(misses))
	for i := range misses {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				t := misses[idx]
				ent := parsedUsageFile{modUnix: t.modUnix, size: t.size}
				if t.kind == "codex" {
					ent.codex = scanCodexRolloutBuckets(t.path, time.Time{}, t.day)
				} else {
					ent.claudeModel, ent.claudeTok = scanClaudeSessionUsage(t.path)
					ent.claudeDay = t.day
				}
				parsed[idx] = ent
			}
		}()
	}
	wg.Wait()

	usageFileCache.Lock()
	for i, t := range misses {
		usageFileCache.m[t.path] = parsed[i]
		results[t.path] = parsed[i]
	}
	if len(usageFileCache.m) > 4000 {
		for k := range usageFileCache.m {
			if _, err := os.Stat(k); err != nil {
				delete(usageFileCache.m, k)
			}
		}
	}
	usageFileCache.Unlock()
	return results
}

func scanLocalUsage(home string, days int) NodeUsage {
	if days <= 0 || days > 90 {
		days = 7
	}
	cutoff := usageWindowStart(time.Now(), days)
	cutoffDay := cutoff.Format("2006-01-02")
	out := NodeUsage{
		Days:    days,
		ByDay:   map[string]TokenBucket{},
		ByModel: map[string]TokenBucket{},
		ByKind:  map[string]TokenBucket{},
	}
	addRec := func(day, model, kind string, t TokenBucket) {
		if t.Total == 0 {
			return
		}
		out.Total.add(t)
		db := out.ByDay[day]
		db.add(t)
		out.ByDay[day] = db
		mb := out.ByModel[model]
		mb.add(t)
		out.ByModel[model] = mb
		kb := out.ByKind[kind]
		kb.add(t)
		out.ByKind[kind] = kb
	}

	var tasks []usageFileTask
	codexRoot := envOr("CODEX_HOME", filepath.Join(home, ".codex"))
	if files, err := filepath.Glob(filepath.Join(codexRoot, "sessions", "*", "*", "*", "rollout-*.jsonl")); err == nil {
		for _, f := range files {
			fi, err := os.Stat(f)
			if err != nil || fi.ModTime().Before(cutoff) {
				continue
			}
			tasks = append(tasks, usageFileTask{
				path: f, kind: "codex",
				modUnix: fi.ModTime().UnixNano(), size: fi.Size(),
				day: fi.ModTime().Format("2006-01-02"),
			})
		}
	}

	claudeRoot := envOr("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	if files, err := filepath.Glob(filepath.Join(claudeRoot, "projects", "*", "*.jsonl")); err == nil {
		for _, f := range files {
			fi, err := os.Stat(f)
			if err != nil || fi.ModTime().Before(cutoff) {
				continue
			}
			tasks = append(tasks, usageFileTask{
				path: f, kind: "claude",
				modUnix: fi.ModTime().UnixNano(), size: fi.Size(),
				day: fi.ModTime().Format("2006-01-02"),
			})
		}
	}

	parsed := getOrParseUsageFiles(tasks)
	for _, t := range tasks {
		ent := parsed[t.path]
		if t.kind == "codex" {
			var inWin []codexUsageSlice
			for _, sl := range ent.codex {
				if sl.day >= cutoffDay {
					sl.tok.Sessions = 0
					inWin = append(inWin, sl)
				}
			}
			if len(inWin) > 0 {
				inWin[len(inWin)-1].tok.Sessions = 1
				for _, sl := range inWin {
					addRec(sl.day, sl.model, "codex", sl.tok)
				}
			}
		} else if ent.claudeTok.Total > 0 && ent.claudeDay >= cutoffDay {
			addRec(ent.claudeDay, ent.claudeModel, "claude", ent.claudeTok)
		}
	}

	// Count Antigravity desktop/CLI sessions active in window (stat-only, <2ms).
	agyBrain := filepath.Join(home, ".gemini", "antigravity", "brain")
	if entries, err := os.ReadDir(agyBrain); err == nil {
		agySessions := 0
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if fi, err := e.Info(); err == nil && !fi.ModTime().Before(cutoff) {
				agySessions++
			}
		}
		if agySessions > 0 {
			kb := out.ByKind["antigravity"]
			kb.Sessions += agySessions
			out.ByKind["antigravity"] = kb
		}
	}
	return out
}

func (s *Server) localUsageCached(days int, fresh bool) NodeUsage {
	if days <= 0 || days > 90 {
		days = 7
	}
	localUsageCache.Lock()
	if !fresh {
		if ent, ok := localUsageCache.byDays[days]; ok && time.Since(ent.at) < 45*time.Second {
			localUsageCache.Unlock()
			return ent.data
		}
	}
	localUsageCache.Unlock()
	d := scanLocalUsage(s.home, days)
	localUsageCache.Lock()
	localUsageCache.byDays[days] = usageCacheEntry{at: time.Now(), data: d}
	localUsageCache.Unlock()
	return d
}

func (s *Server) nodeUsage(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 {
		days = 7
	}
	u := s.localUsageCached(days, r.URL.Query().Has("fresh"))
	writeJSON(w, 200, u)
}

func (s *Server) computeSuperUsage(ctx context.Context, days int, fresh bool) map[string]any {
	t0 := time.Now()
	cutoff := usageWindowStart(t0, days)
	cutoffDay := cutoff.Format("2006-01-02")
	todayDay := t0.Format("2006-01-02")

	machines := s.herdr.Machines()
	type machResult struct {
		name string
		u    NodeUsage
		err  string
	}
	ch := make(chan machResult, len(machines))
	for _, m := range machines {
		go func(m Machine) {
			if m.Local {
				u := s.localUsageCached(days, fresh)
				u.Machine = m.Name
				ch <- machResult{name: m.Name, u: u}
				return
			}
			if !m.Online {
				ch <- machResult{name: m.Name, err: "offline"}
				return
			}
			q := fmt.Sprintf("/api/node/usage?days=%d", days)
			if fresh {
				q += "&fresh=1"
			}
			var u NodeUsage
			cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
			err := s.nodeJSON(cctx, m.ID, "GET", q, nil, &u)
			cancel()
			if err != nil {
				ch <- machResult{name: m.Name, err: err.Error()}
				return
			}
			u.Machine = m.Name
			ch <- machResult{name: m.Name, u: u}
		}(m)
	}

	onlineByMachDay := map[string]map[string]TokenBucket{}
	byModel := map[string]TokenBucket{}
	byKind := map[string]TokenBucket{}
	errorsMap := map[string]string{}
	offlineCached := map[string]bool{}

	for range machines {
		res := <-ch
		if res.err != "" {
			errorsMap[res.name] = res.err
			continue
		}
		md := map[string]TokenBucket{}
		for day, v := range res.u.ByDay {
			if day >= cutoffDay && day <= todayDay {
				md[day] = v
			}
		}
		onlineByMachDay[res.name] = md
		for k, v := range res.u.ByModel {
			b := byModel[k]
			b.add(v)
			byModel[k] = b
		}
		for k, v := range res.u.ByKind {
			b := byKind[k]
			b.add(v)
			byKind[k] = b
		}
	}

	// Persist per-machine daily snapshots in kv('usage_daily_v2') so offline machines
	// keep consistent history and old pre-fix snapshots are cleanly replaced.
	mergedByMachDay := map[string]map[string]TokenBucket{}
	for m, daysMap := range onlineByMachDay {
		mergedByMachDay[m] = daysMap
	}
	if s.sup != nil && s.sup.db != nil {
		hist := map[string]map[string]TokenBucket{}
		var raw string
		if s.sup.db.QueryRow(`SELECT v FROM kv WHERE k='usage_daily_v2'`).Scan(&raw) == nil {
			_ = json.Unmarshal([]byte(raw), &hist)
		}
		for m, daysMap := range onlineByMachDay {
			if hist[m] == nil {
				hist[m] = map[string]TokenBucket{}
			}
			for day := range hist[m] {
				if day >= cutoffDay && day <= todayDay {
					delete(hist[m], day)
				}
			}
			for day, v := range daysMap {
				hist[m][day] = v
			}
		}
		pruneDay := t0.AddDate(0, 0, -95).Format("2006-01-02")
		for m, daysMap := range hist {
			for day := range daysMap {
				if day < pruneDay {
					delete(daysMap, day)
				}
			}
			if len(daysMap) == 0 {
				delete(hist, m)
			}
		}
		if b, err := json.Marshal(hist); err == nil {
			_, _ = s.sup.db.Exec(`INSERT INTO kv(k,v) VALUES('usage_daily_v2',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, string(b))
		}
		for m := range errorsMap {
			if hdays, ok := hist[m]; ok {
				md := map[string]TokenBucket{}
				for day, v := range hdays {
					if day >= cutoffDay && day <= todayDay {
						md[day] = v
					}
				}
				if len(md) > 0 {
					mergedByMachDay[m] = md
					offlineCached[m] = true
				}
			}
		}
	}

	// Recompute total, byDay, byMachine from the exact same merged source so totals always match.
	total := TokenBucket{}
	byDay := map[string]TokenBucket{}
	byMachine := map[string]TokenBucket{}
	for m, daysMap := range mergedByMachDay {
		var mb TokenBucket
		for day, v := range daysMap {
			db := byDay[day]
			db.add(v)
			byDay[day] = db
			mb.add(v)
			total.add(v)
		}
		if mb.Total > 0 || mb.Sessions > 0 {
			byMachine[m] = mb
		}
	}

	// Include non-token-log Swag workers (external ACP plugins, agy, etc.) in channel session counts.
	if s.sup != nil {
		s.sup.mu.Lock()
		for _, w := range s.sup.st.Workers {
			k := strings.ToLower(strings.TrimSpace(w.Kind))
			if k == "" || k == "codex" || k == "claude" {
				continue
			}
			ts := w.ReportAt
			if ts.IsZero() {
				ts = w.CreatedAt
			}
			if ts.IsZero() || ts.Before(cutoff) {
				continue
			}
			if k == "agy" {
				k = "antigravity"
			}
			kb := byKind[k]
			kb.Sessions++
			byKind[k] = kb
		}
		s.sup.mu.Unlock()
	}

	dayKeys := make([]string, 0, len(byDay))
	for k := range byDay {
		dayKeys = append(dayKeys, k)
	}
	sort.Strings(dayKeys)
	daily := make([]map[string]any, 0, len(dayKeys))
	for _, k := range dayKeys {
		v := byDay[k]
		daily = append(daily, map[string]any{
			"date": k, "input": v.Input, "cached": v.Cached, "output": v.Output,
			"reasoning": v.Reasoning, "total": v.Total, "sessions": v.Sessions,
		})
	}

	return map[string]any{
		"days":           days,
		"today":          byDay[todayDay],
		"total":          total,
		"daily":          daily,
		"by_machine":     byMachine,
		"by_model":       byModel,
		"by_kind":        byKind,
		"pool_stats":     poolStatsSnapshot(),
		"errors":         errorsMap,
		"offline_cached": offlineCached,
		"scan_ms":        time.Since(t0).Milliseconds(),
		"cached_at":      time.Now().Unix(),
	}
}

func (s *Server) superUsage(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 || days > 90 {
		days = 7
	}
	fresh := r.URL.Query().Has("fresh")

	if !fresh {
		superUsageCache.Lock()
		ent, ok := superUsageCache.byDays[days]
		age := time.Since(ent.at)
		if ok && age < 5*time.Minute {
			resp := ent.resp
			needBG := age >= 30*time.Second && !superUsageCache.refreshing[days]
			if needBG {
				superUsageCache.refreshing[days] = true
			}
			superUsageCache.Unlock()
			if needBG {
				go func(d int) {
					defer func() {
						superUsageCache.Lock()
						delete(superUsageCache.refreshing, d)
						superUsageCache.Unlock()
					}()
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					res := s.computeSuperUsage(ctx, d, false)
					superUsageCache.Lock()
					superUsageCache.byDays[d] = superUsageCacheEntry{at: time.Now(), resp: res}
					superUsageCache.Unlock()
				}(days)
			}
			writeJSON(w, 200, resp)
			return
		}
		superUsageCache.Unlock()
	}

	resp := s.computeSuperUsage(r.Context(), days, fresh)
	superUsageCache.Lock()
	superUsageCache.byDays[days] = superUsageCacheEntry{at: time.Now(), resp: resp}
	superUsageCache.Unlock()
	writeJSON(w, 200, resp)
}

func (s *Server) superArchive(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID       string `json:"id"`
		Archived bool   `json:"archived"`
	}
	if !decode(w, r, &body) {
		return
	}
	id := strings.TrimSpace(body.ID)
	if id == "" {
		writeJSON(w, 400, map[string]any{"error": "id is required"})
		return
	}
	sp := s.sup
	sp.mu.Lock()
	out := make([]string, 0, len(sp.st.Settings.ArchivedSessions)+1)
	for _, x := range sp.st.Settings.ArchivedSessions {
		if x != id {
			out = append(out, x)
		}
	}
	if body.Archived {
		out = append(out, id)
	}
	sp.st.Settings.ArchivedSessions = out
	sp.changed()
	sp.mu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": true, "archived_sessions": out})
}
