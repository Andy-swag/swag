package swag

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var codexRolloutCache struct {
	mu   sync.RWMutex
	byID map[string]string // "root\x00id" -> rollout path
}

// walkCodexRolloutsRecent walks <root>/sessions/YYYY/MM/DD/rollout-*.jsonl in
// reverse chronological order (newest date directory first). When modFloor is
// non-zero, date directories whose latest possible timestamp is older than
// modFloor-24h are pruned without reading them. Returning false from fn stops
// the walk immediately.
func walkCodexRolloutsRecent(root string, modFloor time.Time, fn func(path string, mod time.Time) bool) {
	sessRoot := filepath.Join(root, "sessions")
	years, err := os.ReadDir(sessRoot)
	if err != nil {
		return
	}
	var floorCut time.Time
	if !modFloor.IsZero() {
		floorCut = modFloor.Add(-24 * time.Hour)
	}
	sort.Slice(years, func(i, j int) bool { return years[i].Name() > years[j].Name() })
	for _, yd := range years {
		if !yd.IsDir() {
			continue
		}
		y, err := strconv.Atoi(yd.Name())
		if err != nil || y < 2000 || y > 2999 {
			continue
		}
		if !floorCut.IsZero() && time.Date(y+1, 1, 1, 0, 0, 0, 0, time.UTC).Before(floorCut) {
			if fi, err := yd.Info(); err == nil && fi.ModTime().Before(floorCut) {
				continue
			}
		}
		yPath := filepath.Join(sessRoot, yd.Name())
		months, err := os.ReadDir(yPath)
		if err != nil {
			continue
		}
		sort.Slice(months, func(i, j int) bool { return months[i].Name() > months[j].Name() })
		for _, md := range months {
			if !md.IsDir() {
				continue
			}
			m, err := strconv.Atoi(md.Name())
			if err != nil || m < 1 || m > 12 {
				continue
			}
			if !floorCut.IsZero() && time.Date(y, time.Month(m)+1, 1, 0, 0, 0, 0, time.UTC).Before(floorCut) {
				if fi, err := md.Info(); err == nil && fi.ModTime().Before(floorCut) {
					continue
				}
			}
			mPath := filepath.Join(yPath, md.Name())
			days, err := os.ReadDir(mPath)
			if err != nil {
				continue
			}
			sort.Slice(days, func(i, j int) bool { return days[i].Name() > days[j].Name() })
			for _, dd := range days {
				if !dd.IsDir() {
					continue
				}
				d, err := strconv.Atoi(dd.Name())
				if err != nil || d < 1 || d > 31 {
					continue
				}
				if !floorCut.IsZero() && time.Date(y, time.Month(m), d+1, 0, 0, 0, 0, time.UTC).Before(floorCut) {
					if fi, err := dd.Info(); err == nil && fi.ModTime().Before(floorCut) {
						continue
					}
				}
				dPath := filepath.Join(mPath, dd.Name())
				files, err := os.ReadDir(dPath)
				if err != nil {
					continue
				}
				sort.Slice(files, func(i, j int) bool { return files[i].Name() > files[j].Name() })
				for _, f := range files {
					if f.IsDir() {
						continue
					}
					name := f.Name()
					if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
						continue
					}
					full := filepath.Join(dPath, name)
					fi, err := f.Info()
					if err != nil {
						continue
					}
					if !modFloor.IsZero() && fi.ModTime().Before(modFloor) {
						continue
					}
					if !fn(full, fi.ModTime()) {
						return
					}
				}
			}
		}
	}
}

// findCodexRolloutByID resolves a Codex session ID to its rollout file using
// an O(1) stat-verified cache before falling back to a reverse-date scan.
func findCodexRolloutByID(root, id string) string {
	if root == "" || id == "" {
		return ""
	}
	key := root + "\x00" + id
	codexRolloutCache.mu.RLock()
	cached := codexRolloutCache.byID[key]
	codexRolloutCache.mu.RUnlock()
	if cached != "" {
		if fi, err := os.Stat(cached); err == nil && !fi.IsDir() {
			return cached
		}
	}
	suffix := id + ".jsonl"
	var found string
	walkCodexRolloutsRecent(root, time.Time{}, func(path string, _ time.Time) bool {
		if strings.HasSuffix(filepath.Base(path), suffix) {
			found = path
			return false
		}
		return true
	})
	if found != "" {
		codexRolloutCache.mu.Lock()
		if codexRolloutCache.byID == nil {
			codexRolloutCache.byID = make(map[string]string)
		}
		if len(codexRolloutCache.byID) > 2048 {
			codexRolloutCache.byID = make(map[string]string)
		}
		codexRolloutCache.byID[key] = found
		codexRolloutCache.mu.Unlock()
	}
	return found
}
