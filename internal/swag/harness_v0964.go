package swag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"strings"
	"time"
)

const maxReplySuggestRunes = 80

// cleanSuggest sanitizes an optional inline follow-up prediction shown below an
// assistant message (single line, bounded runes, no stray markdown fences).
func cleanSuggest(raw string) string {
	s := strings.TrimSpace(oneLine(raw))
	s = strings.Trim(s, "`\"'“”")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if r := []rune(s); len(r) > maxReplySuggestRunes {
		s = strings.TrimSpace(string(r[:maxReplySuggestRunes]))
	}
	return s
}

func (sp *Super) setEntrySuggest(entryID, raw string) {
	sg := cleanSuggest(raw)
	if sp == nil || entryID == "" || sg == "" {
		return
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	for i := len(sp.st.Entries) - 1; i >= 0; i-- {
		if sp.st.Entries[i].ID == entryID {
			cp := *sp.st.Entries[i]
			cp.Suggest = sg
			sp.st.Entries[i] = &cp
			sp.changed()
			return
		}
	}
}

// canonicalEngineKey normalizes agent kind strings for engine_max_concurrent.
func canonicalEngineKey(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "antigravity" {
		return "agy"
	}
	return k
}

// checkEngineConcurrencyLocked enforces optional Settings.EngineMaxConcurrent
// caps across active non-ended workers sharing the same engine kind.
func (sp *Super) checkEngineConcurrencyLocked(kind string) error {
	if sp == nil || sp.st == nil || len(sp.st.Settings.EngineMaxConcurrent) == 0 {
		return nil
	}
	canon := canonicalEngineKey(kind)
	if canon == "" {
		return nil
	}
	limit := sp.st.Settings.EngineMaxConcurrent[canon]
	if limit <= 0 {
		limit = sp.st.Settings.EngineMaxConcurrent[strings.ToLower(strings.TrimSpace(kind))]
	}
	if limit <= 0 {
		return nil
	}
	running := 0
	for _, w := range sp.st.Workers {
		if w == nil || w.Ended {
			continue
		}
		if canonicalEngineKey(w.Kind) == canon {
			running++
		}
	}
	if running >= limit {
		return fmt.Errorf("引擎 %s 当前并发已达上限（%d/%d），请等待空闲或调整 engine_max_concurrent", canon, running, limit)
	}
	return nil
}

// isTransientNetworkOrRateErr identifies transient network/VPN switch errors
// or HTTP 429 rate limits where jittered backoff retry is safe.
func isTransientNetworkOrRateErr(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"eof",
		"connection reset",
		"broken pipe",
		"i/o timeout",
		"connection refused",
		"429",
		"too many requests",
		"rate limit",
		"temporarily unavailable",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// promptWithResilientRetry wraps promptWithStaleFallback with bounded jittered
// backoff on transient network/VPN switch drops or 429 rate-limit responses.
func (sp *Super) promptWithResilientRetry(ctx context.Context, target, text string) error {
	const maxAttempts = 3
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err = sp.promptWithStaleFallback(ctx, target, text)
		if err == nil {
			return nil
		}
		var he *HerdrError
		if errors.As(err, &he) && (he.Code == "agent_blocked" || he.Code == "agent_not_ready") {
			return err
		}
		if !isTransientNetworkOrRateErr(err) || attempt == maxAttempts-1 {
			return err
		}
		base := time.Duration(400*(1<<attempt)) * time.Millisecond
		jitter := time.Duration(rand.IntN(250)) * time.Millisecond
		log.Printf("deliver retry %d/%d to %s after transient error: %v", attempt+1, maxAttempts-1, target, err)
		if serr := sleepCtx(ctx, base+jitter); serr != nil {
			return serr
		}
	}
	return err
}

// interruptWorkerForSend sends an Escape interrupt signal to a live worker pane
// before queuing a follow-up steering message via `swag send --interrupt`.
func (sp *Super) interruptWorkerForSend(ctx context.Context, wk *Worker) bool {
	if sp == nil || sp.s == nil || sp.s.herdr == nil || wk == nil || wk.PaneID == "" || wk.Ended {
		return false
	}
	if err := sp.s.herdr.Call(ctx, "pane.send_keys", map[string]any{"pane_id": wk.PaneID, "keys": []string{"escape"}}, nil); err != nil {
		log.Printf("send --interrupt key escape to %s (%s): %v", wk.Name, wk.PaneID, err)
		return false
	}
	_ = sleepCtx(ctx, 450*time.Millisecond)
	return true
}

// showWorkerTranscript reads the tail of a worker's live local transcript when
// requested via `swag show --source transcript <worker>`.
func (sp *Super) showWorkerTranscript(ctx context.Context, name string) (string, bool) {
	if sp == nil || sp.s == nil {
		return "", false
	}
	sp.mu.Lock()
	wk := sp.st.Workers[name]
	if wk == nil {
		sp.mu.Unlock()
		return "", false
	}
	kind, sess, pane, cwd := wk.Kind, wk.Session, wk.PaneID, wk.Cwd
	sp.mu.Unlock()

	if kind == "antigravity" {
		kind = "agy"
	}
	rawPane, machine, remote := strings.Cut(pane, "@")
	if remote && machine != "" {
		// Fallback to live terminal tail on remote nodes where local transcript isn't mounted.
		if res, err := sp.s.herdr.Read(ctx, pane, "recent_unwrapped", "text", 80); err == nil {
			return fmt.Sprintf("worker %s (remote %s live tail)\n%s\n", name, machine, res.Text), true
		}
		return fmt.Sprintf("worker %s is on remote machine %s (local transcript unavailable)\n", name, machine), true
	}
	path, format := sp.s.findTranscript(kind, "id", sess, rawPane, cwd)
	if path == "" {
		if res, err := sp.s.herdr.Read(ctx, pane, "recent_unwrapped", "text", 60); err == nil {
			return fmt.Sprintf("worker %s (screen fallback)\n%s\n", name, res.Text), true
		}
		return fmt.Sprintf("worker %s: no transcript found\n", name), true
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("worker %s: read transcript: %v\n", name, err), true
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) > 25 {
		lines = lines[len(lines)-25:]
	}
	var out strings.Builder
	fmt.Fprintf(&out, "worker %s transcript (%s, last %d records):\n", name, format, len(lines))
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(ln), &obj) == nil {
			role, _ := obj["type"].(string)
			if role == "" {
				role, _ = obj["role"].(string)
			}
			txt := extractCompactRecordText(obj)
			if txt != "" {
				fmt.Fprintf(&out, "  [%s] %s\n", role, clip(oneLine(txt), 220))
				continue
			}
		}
		fmt.Fprintf(&out, "  %s\n", clip(oneLine(ln), 220))
	}
	return out.String(), true
}

func extractCompactRecordText(m map[string]any) string {
	for _, k := range []string{"text", "content", "summary", "output"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	if msg, ok := m["message"].(map[string]any); ok {
		if s, ok := msg["content"].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
