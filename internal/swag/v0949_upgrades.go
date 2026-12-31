package swag

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// acquireHubLock holds an exclusive O_CLOEXEC flock on <dir>/hub.lock so two
// Hub processes can never race on the same SQLite database.
func acquireHubLock(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	p := filepath.Join(dir, "hub.lock")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another swag hub is already running in %s (%w)", dir, err)
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	return f, nil
}

const walEmergencyBytes = 64 << 20 // 64 MiB emergency WAL checkpoint watermark

// checkpointWAL runs a bounded WAL checkpoint (on shutdown or when -wal exceeds
// walEmergencyBytes) so WAL files cannot grow without bound.
func checkpointWAL(db *sql.DB, dbPath string, force bool) {
	if db == nil {
		return
	}
	if !force {
		fi, err := os.Stat(dbPath + "-wal")
		if err != nil || fi.Size() < walEmergencyBytes {
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	mode := "PASSIVE"
	if force {
		mode = "TRUNCATE"
	}
	if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint("+mode+")"); err != nil {
		log.Printf("wal checkpoint (%s): %v", mode, err)
	}
}

// ---------------------------------------------------------------- timer --check-cmd

var timerCheckTimeout = 30 * time.Second

func formatTimerDispatchText(t *Timer) string {
	text := t.Text
	var meta []string
	if t.Machine != "" {
		meta = append(meta, "machine="+t.Machine)
	}
	if t.Group != "" {
		meta = append(meta, "group="+t.Group)
	}
	if t.Role != "" {
		meta = append(meta, "role="+t.Role)
	}
	if len(meta) > 0 {
		text = "[timer dispatch: " + strings.Join(meta, " ") + "] " + text
	}
	return text
}

// fireTimerLocked advances t and either wakes the router immediately or runs
// t.CheckCmd asynchronously (skipping router wakeup on exit 0 + empty stdout).
func (sp *Super) fireTimerLocked(t *Timer, now time.Time) {
	at := now
	t.LastRun = &at
	t.advance(now)
	text := formatTimerDispatchText(t)
	checkCmd := strings.TrimSpace(t.CheckCmd)
	if checkCmd == "" {
		trig := sp.ingestLocked("timer", t.Thread, t.ID, text, "", t.Target, t.ID)
		recordTimerRun(t, at, trig.ID, true, "")
		return
	}
	id, thread, target := t.ID, t.Thread, t.Target
	go sp.runTimerCheckCmd(id, thread, target, text, checkCmd, at)
}

func (sp *Super) runTimerCheckCmd(id, thread, target, text, checkCmd string, at time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), timerCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", checkCmd)
	if dir := sp.routerDir(); dir != "" && isDir(dir) {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	trimmed := strings.TrimSpace(string(out))

	sp.mu.Lock()
	var tm *Timer
	for _, x := range sp.st.Timers {
		if x.ID == id {
			tm = x
			break
		}
	}
	if err == nil && trimmed == "" {
		if tm != nil {
			recordTimerRun(tm, at, "", true, "check-cmd: no output (skipped)")
			sp.changed()
		}
		sp.mu.Unlock()
		return
	}
	var b strings.Builder
	b.WriteString(text)
	if err != nil {
		fmt.Fprintf(&b, "\n\n[check-cmd exited with error: %v]", err)
	}
	if trimmed != "" {
		fmt.Fprintf(&b, "\n\n[check-cmd output]\n%s", clip(trimmed, 2400))
	}
	trig := sp.ingestLocked("timer", thread, id, b.String(), "", target, id)
	if tm != nil {
		recordTimerRun(tm, at, trig.ID, true, "")
		sp.changed()
	}
	sp.mu.Unlock()
}

// ---------------------------------------------------------------- oneshot workers

var oneShotGrace = 6 * time.Second

func (w *Worker) cancelHibernateLocked() {
	if w != nil && w.hibernateTimer != nil {
		w.hibernateTimer.Stop()
		w.hibernateTimer = nil
	}
}

func (sp *Super) cancelOneShotHibernate(name string) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.st.Workers[name].cancelHibernateLocked()
}

func (sp *Super) scheduleOneShotHibernate(name string) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.scheduleHibernateLocked(sp.st.Workers[name])
}

func (sp *Super) scheduleHibernateLocked(w *Worker) {
	if w == nil || w.Ended || w.hibernating {
		return
	}
	w.cancelHibernateLocked()
	var timer *time.Timer
	timer = time.AfterFunc(oneShotGrace, func() {
		sp.mu.Lock()
		sp.hibernateIfCurrentLocked(w, timer)
	})
	w.hibernateTimer = timer
}

func (sp *Super) hibernateIfCurrentLocked(w *Worker, timer *time.Timer) {
	if sp.st.Workers[w.Name] != w || w.Ended || w.hibernateTimer != timer {
		sp.mu.Unlock()
		return
	}
	w.hibernateTimer = nil
	if sp.workerHasQueuedTriggerLocked(w.Name) {
		sp.mu.Unlock()
		return
	}
	w.hibernating = true
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	sp.stopWorkerLocked(ctx, w, true)
}

// stopWorkerLocked releases sp.mu before starting terminal IO.
func (sp *Super) stopWorkerLocked(ctx context.Context, wk *Worker, automatic bool) {
	name := wk.Name
	paneID, wsID, kind, sess, machine, thread := wk.PaneID, wk.WorkspaceID, wk.Kind, wk.Session, wk.Machine, wk.Thread
	sp.mu.Unlock()

	if sp.s != nil && sp.s.herdr != nil {
		if sess == "" && paneID != "" {
			local, m := split(paneID)
			if ps := sp.s.titlesFor(m, ctx)[local]; ps.Session != "" {
				sp.mu.Lock()
				wk.Session = ps.Session
				sess = ps.Session
				sp.mu.Unlock()
			}
		}
		if paneID != "" {
			sp.s.stopPaneGracefully(ctx, kind, paneID)
		}
		if kinds[kind] == "codex" && sess != "" {
			if err := sp.s.stopCodexTurn(ctx, machine, sess); err != nil {
				log.Printf("stop %s: interrupt its codex turn: %v", name, err)
			}
		}
		if wsID != "" {
			closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var closeErr error
			for attempt := 0; attempt < 3; attempt++ {
				if closeErr = sp.s.herdr.Call(closeCtx, "workspace.close", map[string]any{"workspace_id": wsID}, nil); closeErr == nil {
					break
				}
				if attempt < 2 && sleepCtx(closeCtx, time.Duration(attempt+1)*1500*time.Millisecond) != nil {
					break
				}
			}
			if closeErr != nil {
				log.Printf("stop %s: workspace.close %s failed after retries: %v", name, wsID, closeErr)
			}
		}
	}
	sp.mu.Lock()
	wk.hibernating = false
	if sp.st.Workers[name] == wk && (!wk.Ended || !automatic) {
		if sp.s != nil && sp.s.herdr != nil {
			sp.s.herdr.ForgetName(name)
		}
		wk.Ended, wk.EndedAt, wk.Status, wk.PaneID = true, time.Now(), "stopped", ""
		sp.retireWorkerTargetsLocked(wk)
		msg := " 已停止"
		if automatic {
			msg = " 已自动休眠（可 --resume 续跑）"
		}
		sp.addEntryLocked("event", thread, name+msg, name, "info")
	}
	sp.mu.Unlock()
}

// ---------------------------------------------------------------- semantic micro-color Feishu downgrade

var (
	microBadgeRe     = regexp.MustCompile(`\[!(ok|warn|danger|info):([^\[\]\n]{1,64})\]`)
	microHighlightRe = regexp.MustCompile(`==([^=\n]+)==`)
	inlineCodeSpanRe = regexp.MustCompile("`[^`\n]+`")
)

// downgradeSemanticMarkup translates Swag's 5% semantic micro-color markup
// ([!ok|warn|danger|info:label] and ==highlight==) into clean bold Markdown for
// external channels like Feishu cards, preserving fenced and inline code.
func downgradeSemanticMarkup(src string) string {
	if !strings.Contains(src, "[!") && !strings.Contains(src, "==") {
		return src
	}
	lines := strings.Split(src, "\n")
	var inFence bool
	var fenceCh byte
	var fenceLen int
	for i, line := range lines {
		if inFence {
			if fenceEnd(line, fenceCh, fenceLen) {
				inFence = false
			}
			continue
		}
		if ch, n, ok := fenceStart(line); ok {
			inFence, fenceCh, fenceLen = true, ch, n
			continue
		}
		// Protect inline code spans before transforming.
		var spans []string
		masked := inlineCodeSpanRe.ReplaceAllStringFunc(line, func(m string) string {
			idx := len(spans)
			spans = append(spans, m)
			return fmt.Sprintf("\x00C%d\x00", idx)
		})
		masked = microBadgeRe.ReplaceAllString(masked, "**【$2】**")
		masked = microHighlightRe.ReplaceAllString(masked, "**$1**")
		for idx, sp := range spans {
			masked = strings.Replace(masked, fmt.Sprintf("\x00C%d\x00", idx), sp, 1)
		}
		lines[i] = masked
	}
	return strings.Join(lines, "\n")
}
