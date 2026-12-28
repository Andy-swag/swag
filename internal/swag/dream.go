package swag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	dreamRetryMu    sync.Mutex
	dreamNextTry    time.Time
	dreamFailStreak int
	dreamFailDay    string
)

func dreamCanTry(now time.Time) bool {
	dreamRetryMu.Lock()
	defer dreamRetryMu.Unlock()
	return !now.Before(dreamNextTry)
}

func dreamRecordSuccess() {
	dreamRetryMu.Lock()
	dreamNextTry = time.Time{}
	dreamFailStreak = 0
	dreamFailDay = ""
	dreamRetryMu.Unlock()
}

func dreamRecordFailure(now time.Time, nightly bool) (suppressAlert, giveUpTonight bool) {
	dreamRetryMu.Lock()
	defer dreamRetryMu.Unlock()
	if !nightly {
		return false, false
	}
	day := now.Format("2006-01-02")
	if dreamFailDay != day {
		dreamFailDay = day
		dreamFailStreak = 0
	}
	dreamFailStreak++
	switch dreamFailStreak {
	case 1:
		dreamNextTry = now.Add(15 * time.Minute)
		return false, false
	case 2:
		dreamNextTry = now.Add(45 * time.Minute)
		return true, false
	default:
		dreamNextTry = now.Add(6 * time.Hour)
		return true, true
	}
}

// Dreaming: while Swag sleeps (nightly, or on demand) a separate session
// reviews what happened since the last dream (the chat with the human and
// Swag's own session logs) and tidies memory/. It replaces stale entries
// and records patterns that only show across many sessions. Swag then wakes
// up in a fresh session.

const (
	dreamName                      = "swag-dream"
	dreamLabel                     = "swag · dream"
	activeDreamKVKey               = "active_dream"
	dreamRecoveryRetryKVKey        = "dream_recovery_retry"
	dreamNightlyWindow             = 3 * time.Hour
	dreamNightlyMaxRecoveryRetries = 1
)

type activeDreamMarker struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
}

type dreamRecoveryRetry struct {
	Day   string `json:"day"`
	Count int    `json:"count"`
}

var dreamRecoveredOnce sync.Once

type dreamRun struct {
	generation string
	finishing  bool
	at         time.Time
	started    bool // the dream session is up and has its prompt
	worked     bool
	idleAt     time.Time
	reason     string
	blockedAt  time.Time
	told       bool
	machine    string // "" = hub, otherwise remote node ID
	paneID     string
	isPlugin   bool
	kind       string
	model      string
	failWhy    string
}

func resolveFleetAgentKind(s *Server, kind string) string {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return ""
	}
	if s != nil {
		if k := resolveAgentKind(s.home, kind); k != "" {
			return k
		}
		if s.herdr != nil {
			for _, m := range s.herdr.Machines() {
				for _, eng := range m.Agents {
					if eng == kind {
						return kind
					}
				}
			}
		}
	}
	if k := kinds[kind]; k != "" {
		return k
	}
	return ""
}

func (sp *Super) dreaming() bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.dream != nil
}

func (sp *Super) lastDream() time.Time {
	var raw string
	if sp.db.QueryRow(`SELECT v FROM kv WHERE k='last_dream'`).Scan(&raw) == nil {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t
		}
	}
	return time.Time{}
}

func (sp *Super) setLastDream(t time.Time) {
	if sp.db == nil {
		return
	}
	sp.db.Exec(`INSERT INTO kv(k,v) VALUES('last_dream',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, t.Format(time.RFC3339))
}

func (sp *Super) saveActiveDream(at time.Time, reason string) {
	if sp.db == nil {
		return
	}
	if b, err := json.Marshal(activeDreamMarker{At: at, Reason: reason}); err == nil {
		sp.db.Exec(`INSERT INTO kv(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, activeDreamKVKey, string(b))
	}
}

func (sp *Super) loadActiveDream() (activeDreamMarker, bool) {
	if sp.db == nil {
		return activeDreamMarker{}, false
	}
	var raw string
	if sp.db.QueryRow(`SELECT v FROM kv WHERE k=?`, activeDreamKVKey).Scan(&raw) != nil || strings.TrimSpace(raw) == "" {
		return activeDreamMarker{}, false
	}
	var m activeDreamMarker
	if json.Unmarshal([]byte(raw), &m) != nil {
		return activeDreamMarker{}, false
	}
	return m, true
}

func (sp *Super) clearActiveDream() {
	if sp.db != nil {
		sp.db.Exec(`DELETE FROM kv WHERE k=?`, activeDreamKVKey)
	}
}

func (sp *Super) loadDreamRecoveryRetries(day string) int {
	if sp.db == nil || day == "" {
		return 0
	}
	var raw string
	if sp.db.QueryRow(`SELECT v FROM kv WHERE k=?`, dreamRecoveryRetryKVKey).Scan(&raw) != nil || strings.TrimSpace(raw) == "" {
		return 0
	}
	var rec dreamRecoveryRetry
	if json.Unmarshal([]byte(raw), &rec) != nil || rec.Day != day || rec.Count < 0 {
		return 0
	}
	return rec.Count
}

func (sp *Super) saveDreamRecoveryRetries(day string, count int) {
	if sp.db == nil || day == "" {
		return
	}
	if b, err := json.Marshal(dreamRecoveryRetry{Day: day, Count: count}); err == nil {
		sp.db.Exec(`INSERT INTO kv(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, dreamRecoveryRetryKVKey, string(b))
	}
}

func (sp *Super) clearDreamRecoveryRetries() {
	if sp.db != nil {
		sp.db.Exec(`DELETE FROM kv WHERE k=?`, dreamRecoveryRetryKVKey)
	}
}

// recoverActiveDream cleans up any orphan dream marker left by a mid-dream hub
// restart. Within the 3-hour nightly window it allows at most one persisted
// automatic retry for the day before advancing last_dream to stop crash loops.
func (sp *Super) recoverActiveDream(ctx context.Context, now time.Time) bool {
	marker, ok := sp.loadActiveDream()
	if !ok {
		return false
	}
	sp.clearActiveDream()
	if sp.s != nil && sp.s.herdr != nil {
		sp.closeWorkspaces(ctx, dreamLabel)
	}
	retrying := false
	if marker.Reason == "nightly" {
		day := now.Format("2006-01-02")
		if !marker.At.IsZero() && now.Sub(marker.At) <= dreamNightlyWindow && sp.loadDreamRecoveryRetries(day) < dreamNightlyMaxRecoveryRetries {
			sp.saveDreamRecoveryRetries(day, sp.loadDreamRecoveryRetries(day)+1)
			retrying = true
		} else {
			wm := now
			if !marker.At.IsZero() && now.Sub(marker.At) > dreamNightlyWindow {
				wm = marker.At
			}
			sp.setLastDream(wm)
		}
	}
	return retrying
}

// dreamAtLocked parses the nightly time ("04:00" by default; "off" disables).
func (sp *Super) dreamAtLocked() (h, m int, ok bool) {
	v := sp.st.Settings.DreamAt
	if v == "" {
		v = "04:00"
	}
	if v == "off" {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(v, "%d:%d", &h, &m); err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 4, 0, true
	}
	return h, m, true
}

// nextDream is when the nightly dream is due next (zero when off).
func (sp *Super) nextDream(now time.Time) time.Time {
	sp.mu.Lock()
	h, m, ok := sp.dreamAtLocked()
	sp.mu.Unlock()
	if !ok {
		return time.Time{}
	}
	t := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, now.Location())
	if !sp.lastDream().Before(t) || now.After(t.Add(3*time.Hour)) {
		t = t.AddDate(0, 0, 1)
	}
	return t
}

// somethingHappenedLocked: was there any conversation since t?
func (sp *Super) somethingHappenedLocked(t time.Time) bool {
	for i := len(sp.st.Entries) - 1; i >= 0; i-- {
		e := sp.st.Entries[i]
		if e.At.Before(t) {
			return false
		}
		if e.Role == "user" || e.Role == "swag" {
			return true
		}
	}
	return false
}

// checkDream runs every tick: drives a dream in progress, or starts the nightly one.
func (sp *Super) checkDream(ctx context.Context, live map[string]liveAgent, queued bool) {
	dreamRecoveredOnce.Do(func() {
		if sp.recoverActiveDream(ctx, time.Now()) {
			log.Printf("dream: recovered interrupted nightly run, allowing 1 automatic retry")
		}
	})
	sp.mu.Lock()
	d := sp.dream
	sp.mu.Unlock()
	if d != nil {
		sp.driveDream(ctx, d, live)
		return
	}
	now := time.Now()
	if !dreamCanTry(now) {
		return
	}
	next := sp.nextDream(now)
	if next.IsZero() || now.Before(next) || now.After(next.Add(3*time.Hour)) {
		return
	}
	a, alive := live[routerName]
	sp.mu.Lock()
	busy := sp.handover != nil || sp.st.Settings.Paused || queued || !sp.routerAskedAt.IsZero() ||
		(alive && a.Status != "idle" && a.Status != "done")
	happened := sp.somethingHappenedLocked(sp.lastDream())
	sp.mu.Unlock()
	if busy {
		return
	}
	if !happened {
		sp.setLastDream(now) // a quiet day: nothing to dream about
		return
	}
	sp.StartDream(ctx, "nightly")
}

// StartDream puts Swag to sleep and starts the dream session.
func (sp *Super) StartDream(ctx context.Context, reason string) error {
	sp.mu.Lock()
	if sp.dream != nil || sp.handover != nil {
		sp.mu.Unlock()
		return errors.New("Swag 正在整理记忆")
	}
	d := &dreamRun{at: time.Now(), reason: reason, generation: uuid4()}
	sp.dream = d
	sp.saveActiveDream(sp.dream.at, reason)
	st := sp.st.Settings
	kind := strings.TrimSpace(st.DreamKind)
	if kind == "" {
		kind = strings.TrimSpace(st.RouterKind)
	}
	sp.dream.kind = kind
	sp.dream.model = st.DreamModel
	isPlugin := isPluginKind(kind)
	sp.dream.isPlugin = isPlugin
	args := sp.dreamArgsLocked(kind)
	dreamMachineWant := strings.TrimSpace(st.DreamMachine)
	dreamProfile := strings.TrimSpace(st.DreamAuthProfile)
	if dreamProfile == "" {
		dreamProfile = strings.TrimSpace(st.RouterAuthProfile)
	}
	at := sp.dream.at
	entry := sp.addEntryLocked("event", mainThread, "Swag 睡一会儿，回顾最近的对话、整理记忆（做梦）", "", "info")
	sp.mu.Unlock()

	go func() {
		bg, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		fail := func(err error) {
			log.Printf("dream: %v", err)
			sp.clearActiveDream()
			suppress, giveUp := dreamRecordFailure(time.Now(), reason == "nightly")
			if giveUp {
				sp.setLastDream(time.Now())
			}
			sp.mu.Lock()
			sp.dream = nil
			if !suppress {
				sp.addEntryLocked("event", mainThread, "整理记忆没能开始："+err.Error(), "", "error")
			}
			sp.mu.Unlock()
		}
		if _, _, _, err := sp.resolveRoleLaunchTarget(bg, kind, dreamMachineWant, false); err != nil {
			fail(err)
			return
		}
		// Swag's current session ends here; its log is part of what gets reviewed.
		if live, ok := sp.liveAgents(bg); ok {
			if a, ok := live[routerName]; ok && a.Session != "" {
				k := a.Kind
				if k == "antigravity" {
					k = "agy"
				}
				e := &Ended{Kind: k, Cwd: sp.routerDir(), Name: routerName, Session: a.Session, Ended: time.Now(),
					Title: "Swag · 做梦前的会话（" + time.Now().Format("01-02 15:04") + "）"}
				sp.s.remember(e)
				sp.mu.Lock()
				entry.Ref = "h:" + e.ID
				sp.changed()
				sp.mu.Unlock()
			}
		}
		sp.closeWorkspaces(bg, routerLabel)
		sp.closeWorkspaces(bg, dreamLabel)
		sp.PullRemoteRouterMemory(bg, true)
		sp.snapshotMemoryHistory(bg, "pre-dream-"+reason)
		if err := sp.writeRouterFiles(); err != nil {
			fail(err)
			return
		}
		if err := sp.writeDreamInput(); err != nil {
			fail(err)
			return
		}
		if err := os.MkdirAll(filepath.Join(sp.routerDir(), "dreams"), 0o700); err != nil {
			fail(err)
			return
		}
		launch := context.WithValue(bg, dreamGenerationKey{}, d.generation)
		resolvedKind, targetMachine, workDir, err := sp.resolveRoleLaunchTarget(launch, kind, dreamMachineWant, true)
		if err != nil {
			fail(err)
			return
		}
		if targetMachine != "" {
			sp.mu.Lock()
			if sp.dream != nil {
				sp.dream.machine = targetMachine
			}
			sp.mu.Unlock()
		}
		paneID, _, err := sp.s.startAgentWithProfile(bg, targetMachine, resolvedKind, dreamName, workDir, dreamLabel, args, dreamProfile)
		if err != nil {
			var he *HerdrError
			if !(errors.As(err, &he) && he.Code == "agent_not_ready") {
				fail(err)
				return
			}
		}
		if paneID != "" {
			sp.mu.Lock()
			if sp.dream != nil {
				sp.dream.paneID = paneID
			}
			sp.mu.Unlock()
		}
		dreamBin := sp.bin
		if targetMachine != "" {
			dreamBin = "swag"
		}
		prompt := strings.ReplaceAll(dreamPrompt, "{{DATE}}", journalName(at))
		prompt = strings.ReplaceAll(prompt, "{{BIN}}", dreamBin)
		prompt = strings.ReplaceAll(prompt, "{{BUDGET}}", fmt.Sprint(upFrontBudget>>10))
		migrate := ""
		if sp.legacyMemory() {
			migrate = "\nFirst: " + migrateNote + "\n"
		}
		prompt = strings.ReplaceAll(prompt, "{{MIGRATE}}", migrate)
		deadline := time.Now().Add(90 * time.Second)
		if isPlugin && paneID != "" {
			for {
				if time.Now().After(deadline) {
					sp.closeWorkspaces(context.Background(), dreamLabel)
					fail(errors.New("外部插件启动超时，未进入就绪提示符"))
					return
				}
				if res, rerr := sp.s.herdr.Read(bg, paneID, "recent_unwrapped", "text", 30); rerr == nil {
					if strings.Contains(res.Text, "ready") && strings.Contains(res.Text, "›") {
						break
					}
				}
				if sleepCtx(bg, 1500*time.Millisecond) != nil {
					fail(bg.Err())
					return
				}
			}
			if err := sp.s.herdr.sendBracketedPrompt(bg, paneID, prompt); err != nil {
				sp.closeWorkspaces(context.Background(), dreamLabel)
				fail(err)
				return
			}
			sp.mu.Lock()
			if sp.dream != nil {
				sp.dream.started = true
				sp.dream.worked = true
			}
			sp.mu.Unlock()
			return
		}
		for {
			err := sp.s.herdr.Prompt(bg, dreamName, prompt)
			var he *HerdrError
			if err == nil {
				break
			}
			if errors.As(err, &he) && he.Code == "agent_blocked" && paneID != "" && !time.Now().After(deadline) {
				sp.dismissRoutineDreamDialog(bg, paneID, workDir)
				if sleepCtx(bg, 2*time.Second) != nil {
					fail(bg.Err())
					return
				}
				continue
			}
			if !errors.As(err, &he) || (he.Code != "agent_not_ready" && he.Code != "agent_not_found") || time.Now().After(deadline) {
				sp.closeWorkspaces(context.Background(), dreamLabel)
				fail(err)
				return
			}
			if sleepCtx(bg, 2*time.Second) != nil {
				fail(bg.Err())
				return
			}
		}
		sp.mu.Lock()
		if sp.dream != nil {
			sp.dream.started = true
		}
		sp.mu.Unlock()
	}()
	return nil
}

func (sp *Super) dismissRoutineDreamDialog(ctx context.Context, pane, workDir string) {
	if pane == "" || sp.s == nil || sp.s.herdr == nil {
		return
	}
	if res, err := sp.s.herdr.Read(ctx, pane, "recent_unwrapped", "text", 40); err == nil {
		low := strings.ToLower(res.Text)
		if strings.Contains(low, "update available") && strings.Contains(low, "skip") {
			_ = sp.s.herdr.Call(ctx, "pane.send_keys", map[string]any{"pane_id": pane, "keys": []string{"Escape"}}, nil)
			log.Printf("dream: skipped Codex update dialog on %s", pane)
			return
		}
	}
	if workDir != "" && sp.answerTrust(ctx, pane, workDir) {
		log.Printf("dream: trusted working directory %s on %s", workDir, pane)
		return
	}
	sp.trustOwnDir(ctx, pane)
}

func (sp *Super) driveDream(ctx context.Context, d *dreamRun, live map[string]liveAgent) {
	sp.mu.Lock()
	started, finishing := d.started, d.finishing
	sp.mu.Unlock()
	if finishing {
		return
	}
	if !started {
		if time.Since(d.at) > 5*time.Minute { // the launcher goroutine is stuck
			d.failWhy = "启动超 5 分钟未就绪"
			sp.finishDream(ctx, d, false)
		}
		return
	}
	if d.isPlugin && d.paneID != "" {
		wait := time.Since(d.at)
		if wait > 25*time.Minute {
			d.failWhy = "运行超过 25 分钟超时"
			sp.finishDream(ctx, d, false)
			return
		}
		res, err := sp.s.herdr.Read(ctx, d.paneID, "recent_unwrapped", "text", 40)
		if err != nil {
			sp.finishDream(ctx, d, d.worked)
			return
		}
		lastLine := ""
		for _, ln := range strings.Split(res.Text, "\n") {
			if t := strings.TrimSpace(ln); t != "" {
				lastLine = t
			}
		}
		turnDone := strings.Contains(res.Text, "[swag-turn-done]") || lastLine == "›" || strings.HasSuffix(lastLine, "›")
		// ACP bridge prints "[swag-turn-done]\n› " when session/prompt finishes; wait at least 15s after start.
		if wait > 15*time.Second && turnDone {
			sp.mu.Lock()
			if d.idleAt.IsZero() {
				d.idleAt = time.Now()
			}
			idleFor := time.Since(d.idleAt)
			sp.mu.Unlock()
			if idleFor > 4*time.Second {
				sp.finishDream(ctx, d, true)
			}
		} else {
			sp.mu.Lock()
			d.idleAt = time.Time{}
			sp.mu.Unlock()
		}
		return
	}
	a, alive := live[dreamName]
	if alive && a.Status == "blocked" {
		sp.dismissRoutineDreamDialog(ctx, a.Pane, "")
		sp.mu.Lock()
		if d.blockedAt.IsZero() {
			d.blockedAt = time.Now()
		} else if !d.told && time.Since(d.blockedAt) > time.Minute {
			d.told = true
			sp.addEntryLocked("event", mainThread, "Swag 整理记忆时停在一个确认上，点这里看看", dreamName, "blocked")
		}
		sp.mu.Unlock()
	} else {
		sp.mu.Lock()
		d.blockedAt = time.Time{}
		sp.mu.Unlock()
	}
	sp.mu.Lock()
	switch {
	case alive && a.Status == "working":
		d.worked, d.idleAt = true, time.Time{}
	case alive && (a.Status == "idle" || a.Status == "done") && d.idleAt.IsZero():
		d.idleAt = time.Now()
	}
	worked, idleAt := d.worked, d.idleAt
	sp.mu.Unlock()
	wait := time.Since(d.at)
	switch {
	case worked && !idleAt.IsZero() && time.Since(idleAt) > 6*time.Second:
		sp.finishDream(ctx, d, true)
	case !alive && worked:
		sp.finishDream(ctx, d, true)
	case wait > 25*time.Minute:
		if !worked {
			d.failWhy = "运行超过 25 分钟超时"
		}
		sp.finishDream(ctx, d, worked)
	case !worked && !idleAt.IsZero() && time.Since(idleAt) > 2*time.Minute:
		d.failWhy = "启动后 2 分钟未开始工作"
		sp.finishDream(ctx, d, false)
	}
}

func (sp *Super) finishDream(ctx context.Context, d *dreamRun, ok bool) {
	sp.mu.Lock()
	if d != sp.dream || d.finishing {
		sp.mu.Unlock()
		return
	}
	d.finishing = true
	sp.mu.Unlock()
	// A tick expires after 20s. Keep the run reserved through both 60s pull
	// attempts while the scheduler continues to service the other workers.
	go sp.completeDream(ctx, d, ok)
}

func (sp *Super) pullDreamResult(tick context.Context, d *dreamRun) error {
	ctx := context.WithoutCancel(tick)
	var err error
	for attempt := 1; attempt <= 2; attempt++ {
		if attempt > 1 {
			if err := sleepCtx(ctx, 2*time.Second); err != nil {
				return err
			}
		}
		pctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err = sp.pullDreamWork(pctx, d)
		cancel()
		if err == nil || errors.Is(err, errDreamConflict) {
			break
		}
		log.Printf("dream pull from %s (attempt %d): %v", d.machine, attempt, err)
	}
	return err
}

func (sp *Super) completeDream(tick context.Context, d *dreamRun, ok bool) {
	if ok && d.machine != "" {
		if pullErr := sp.pullDreamResult(tick, d); pullErr != nil {
			d.failWhy = "回传记忆目录失败"
			if errors.Is(pullErr, errDreamConflict) {
				d.failWhy = errDreamConflict.Error()
			}
			ok = false
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(tick), time.Minute)
	defer cancel()
	sp.closeWorkspaces(ctx, dreamLabel)
	summary, skills, fixes, scripts, wikis := "", "", "", "", ""
	suppressAlert := false
	if ok {
		dreamRecordSuccess()
		sp.snapshotMemoryHistory(ctx, "post-dream-"+d.reason)
		sp.setLastDream(time.Now())
		jName := journalName(d.at)
		journal := filepath.Join(sp.routerDir(), "dreams", jName+".md")
		summary = dreamSummary(journal)
		skills = dreamLine(journal, dreamSkillsPrefix)
		fixes = dreamLine(journal, dreamFixPrefix)
		scripts = dreamLine(journal, dreamScriptsPrefix)
		wikis = dreamLine(journal, dreamWikiPrefix)
		addDreamProposalTodos(jName, skills, fixes, scripts, wikis)
	} else if d.reason == "nightly" {
		suppress, giveUp := dreamRecordFailure(time.Now(), true)
		suppressAlert = suppress
		if giveUp {
			sp.setLastDream(time.Now())
		}
	}
	sp.mu.Lock()
	sp.dream = nil
	sp.clearActiveDream()
	if ok {
		sp.clearDreamRecoveryRetries()
	}
	sp.routerLaunchAt = time.Time{}
	if ok && len(sp.st.Settings.DreamPinned) > 0 {
		sp.st.Settings.DreamPinned = nil
		sp.changed()
	}
	syncMirror := ok && sp.st.Settings.SyncMemoryMirror
	switch {
	case !ok:
		detail := d.kind
		if d.model != "" {
			if detail != "" {
				detail += "/" + d.model
			} else {
				detail = d.model
			}
		}
		if d.failWhy != "" {
			if detail != "" {
				detail += "：" + d.failWhy
			} else {
				detail = d.failWhy
			}
		}
		msg := "这次整理记忆没有完成，Swag 先醒过来了"
		if detail != "" {
			msg = "这次整理记忆没有完成（" + detail + "），Swag 先醒过来了"
		}
		if suppressAlert {
			log.Printf("dream: suppressed repeat failure alert: %s", msg)
			sp.addEntryLocked("event", mainThread, msg, "", "info")
		} else {
			sp.addEntryLocked("event", mainThread, msg, "", "error")
		}
	case summary != "":
		sp.addEntryLocked("event", mainThread, "Swag 醒了。整理记忆："+summary, "", "info")
	default:
		sp.addEntryLocked("event", mainThread, "Swag 醒了，记忆整理好了", "", "info")
	}
	hasProposals := skills != "" || fixes != "" || scripts != "" || wikis != ""
	if ok && summary != "" {
		whenTag := d.at.Format("01-02 15:04")
		sumText := "整理记忆完成（" + whenTag + "）：" + summary
		if !hasProposals {
			sumText += "（本次无新增 Skill / 脚本 / 文档提案）"
		}
		sp.addEntryReplyLocked("swag", mainThread, sumText, "", "", nil, nil, true)
	}
	if skills != "" {
		// Yours to decide: emit with one-tap options so Feishu Card 2.0 delivers it even in quiet mode.
		sp.addEntryReplyLocked("swag", mainThread, "整理记忆时发现这几件事做熟了，可以做成 skill，以后哪个 agent 都能直接用："+skills+"。要做的话选一下放在哪（放项目仓库的话再告诉我哪个仓库）：", "", "", nil, []string{"做成个人 skill", "放到项目仓库", "先不用"}, false)
	}
	if fixes != "" {
		sp.addEntryReplyLocked("swag", mainThread, "整理记忆时发现已有的 skill 有地方不好用："+fixes+"。要不要派人去修？", "", "", nil, []string{"派人去修", "先不用"}, false)
	}
	if scripts != "" {
		sp.addEntryReplyLocked("swag", mainThread, "整理记忆时发现这几个高频流程适合固化成脚本或流水线："+scripts+"。要不要派人固化并补单测？", "", "", nil, []string{"派人固化", "先不用"}, false)
	}
	if wikis != "" {
		sp.addEntryReplyLocked("swag", mainThread, "整理记忆时发现这些文档/Wiki 值得同步更新："+wikis+"。要不要派人更新？", "", "", nil, []string{"派人更新", "先不用"}, false)
	}
	sp.mu.Unlock()
	if syncMirror {
		go sp.syncMemoryMirrors(context.Background(), false)
	}
	sp.ensureRouter(ctx)
}

// dreamSummary is the journal's first line of prose.
// dreamSkillsPrefix starts the journal line naming how-tos ripe for a skill.
const dreamSkillsPrefix = "可做成 skill："

// dreamFixPrefix starts the line naming existing skills that need fixing.
const dreamFixPrefix = "可改进 skill："

// dreamScriptsPrefix starts the line naming repeated flows ripe for a script or pipeline.
const dreamScriptsPrefix = "可固化脚本/流水线："

// dreamWikiPrefix starts the line naming project docs or wikis worth updating.
const dreamWikiPrefix = "可更新文档/Wiki："

// journalName names one dream's journal: one file per run, so the hub reads
// this run's summary, never an earlier one's from the same day.
func journalName(at time.Time) string { return at.Format("2006-01-02-1504") }

// dreamArgsLocked: dreaming runs as Swag's agent but on the model its
// workers use. Swag itself is tuned for quick routing; tidying memory is
// judgement work that runs once a day with nobody waiting.
func (sp *Super) dreamArgsLocked(kind string) []string {
	st := sp.st.Settings
	model, effort := st.DreamModel, st.DreamEffort
	if model == "" && sameAgentKind(kind, st.WorkerKind) && st.WorkerModel != "" {
		model, effort = st.WorkerModel, st.WorkerEffort
	} else if model == "" && sameAgentKind(kind, st.RouterKind) {
		model, effort = st.RouterModel, st.RouterEffort
	}
	var args []string
	if sameAgentKind(kind, st.RouterKind) {
		args = append(args, st.RouterArgs...)
	}
	args = append(args, modelArgs(kind, model, effort)...)
	return withBypass(args, kind, st.AskPermissions)
}

// dreamLine is what the journal's line starting with prefix lists, or "".
func dreamLine(path, prefix string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for i, l := range strings.Split(string(b), "\n") {
		if i > 8 {
			break // it is up top, not in the reasons below
		}
		l = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(l), ">-* "))
		if s, ok := strings.CutPrefix(l, prefix); ok {
			return strings.TrimRight(strings.TrimSpace(s), "。.")
		}
	}
	return ""
}

func dreamSummary(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "#") || strings.HasPrefix(l, dreamSkillsPrefix) || strings.HasPrefix(l, dreamFixPrefix) || strings.HasPrefix(l, dreamScriptsPrefix) || strings.HasPrefix(l, dreamWikiPrefix) {
			continue // the title and structured proposal lines, surfaced on their own
		}
		l = strings.TrimSpace(strings.TrimLeft(l, ">-* "))
		if l != "" {
			if r := []rune(l); len(r) > 160 {
				l = string(r[:160]) + "…"
			}
			return l
		}
	}
	return ""
}

func (sp *Super) closeWorkspaces(ctx context.Context, label string) {
	wss, err := sp.s.herdr.Workspaces(ctx)
	if err != nil {
		return
	}
	for _, ws := range wss {
		if ws.Label == label {
			sp.s.herdr.Call(ctx, "workspace.close", map[string]any{"workspace_id": ws.ID}, nil)
		}
	}
	sp.s.herdr.ForgetName(label)
}

// writeDreamInput condenses what happened since the last dream into dream/input.md.
func (sp *Super) writeDreamInput() error {
	since := sp.lastDream()
	var b strings.Builder
	fmt.Fprintf(&b, "# What happened since the last dream (%s)\n\n", func() string {
		if since.IsZero() {
			return "never"
		}
		return since.Format("2006-01-02 15:04")
	}())

	b.WriteString("## Chat with the human and Swag's event log\n\n")
	sp.mu.Lock()
	var lines []string
	for _, e := range sp.st.Entries {
		if e.At.Before(since) {
			continue
		}
		who := map[string]string{"user": "human", "swag": "Swag"}[e.Role]
		if who == "" {
			who = "event"
		}
		lines = append(lines, fmt.Sprintf("- %s %s: %s", e.At.Format("01-02 15:04"), who, clip(oneLine(e.Text), 600)))
	}
	sp.mu.Unlock()
	if len(lines) > 500 {
		lines = lines[len(lines)-500:]
	}
	b.WriteString(strings.Join(lines, "\n"))
	b.WriteString("\n\n## Swag's own sessions (its reasoning and the commands it ran)\n")

	history.Lock()
	sp.s.loadHistory()
	var sess []*Ended
	for _, h := range history.list {
		if h.Name == routerName && h.Ended.After(since) {
			sess = append(sess, h)
		}
	}
	history.Unlock()
	sort.Slice(sess, func(i, j int) bool { return sess[i].Ended.Before(sess[j].Ended) })
	const budget = 240 << 10
	var parts []string
	for _, h := range sess {
		path, format := sp.s.findTranscript(h.Kind, "id", h.Session, "", "")
		if path == "" {
			continue
		}
		tr := newTranscript(path, format)
		tr.update()
		var p strings.Builder
		fmt.Fprintf(&p, "\n### %s (ended %s)\n\n", h.Title, h.Ended.Format("01-02 15:04"))
		for _, m := range tr.msgs {
			switch m.Kind {
			case "user":
				fmt.Fprintf(&p, "IN: %s\n\n", clip(m.Text, 1500))
			case "assistant":
				fmt.Fprintf(&p, "SWAG: %s\n\n", clip(m.Text, 1500))
			case "tool":
				fmt.Fprintf(&p, "TOOL %s: %s → %s\n\n", m.Name, clip(oneLine(m.Input), 300), clip(oneLine(m.Output), 300))
			}
		}
		parts = append(parts, p.String())
	}
	// Newest sessions matter most: drop the oldest when over budget.
	total := 0
	keep := 0
	for i := len(parts) - 1; i >= 0; i-- {
		if total+len(parts[i]) > budget && keep > 0 {
			break
		}
		total += len(parts[i])
		keep++
	}
	if keep < len(parts) {
		fmt.Fprintf(&b, "\n(%d older sessions left out for length.)\n", len(parts)-keep)
	}
	for _, p := range parts[len(parts)-keep:] {
		if len(p) > budget {
			p = "…(start cut)…\n" + p[len(p)-budget:]
		}
		b.WriteString(p)
	}
	if len(parts) == 0 {
		b.WriteString("\n(no session logs found)\n")
	}
	if ext := sp.collectExternalDreamInput(context.Background(), since); ext != "" {
		b.WriteString("\n## External sessions opted into Dream\n")
		b.WriteString(ext)
	}
	if activeTodos := formatActiveTodosForDream(loadTodos()); activeTodos != "" {
		b.WriteString("\n## Active Todos (open / dispatched)\n\n")
		b.WriteString(activeTodos)
	}
	dir := filepath.Join(sp.routerDir(), "dream")
	os.MkdirAll(dir, 0o700)
	return os.WriteFile(filepath.Join(dir, "input.md"), []byte(b.String()), 0o600)
}

func formatActiveTodosForDream(list []TodoItem) string {
	var b strings.Builder
	for _, t := range list {
		if t.Status == "done" {
			continue
		}
		var meta []string
		meta = append(meta, orStr(t.Status, "open"))
		if t.Source != "" {
			meta = append(meta, t.Source)
		}
		if t.Priority != "" {
			meta = append(meta, "prio="+t.Priority)
		}
		if t.Due != "" {
			meta = append(meta, "due="+t.Due)
		}
		if !t.UpdatedAt.IsZero() {
			meta = append(meta, "upd="+t.UpdatedAt.Format("2006-01-02 15:04"))
		}
		fmt.Fprintf(&b, "- `%s` [%s] %s", t.ID, strings.Join(meta, " | "), t.Title)
		if d := oneLine(t.Detail); d != "" {
			fmt.Fprintf(&b, " — %s", clip(d, 260))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

const dreamPrompt = `[swag] Dream. You are Swag's memory keeper and engineering curator, running while Swag sleeps. Swag is the agent described in ROUTER.md: read it for context and for the layout of memory/; your job is to keep its memory accurate, lean, and actionable. Your inputs, all in this directory:
- memory/: Swag's memory, laid out as ROUTER.md describes.
- dream/input.md: what happened since the last dream: the chat with the human, Swag's session logs, and opted-in external sessions.
- dreams/: earlier dream journals, if any.
Run ` + "`{{BIN}} list`" + ` to see which agents and machines are actually alive right now.
{{MIGRATE}}
Tidy memory/ and maintain verified engineering knowledge. Every session reads the up-front files (instructions.md, notes/index.md, open tasks) before anything else, so each line there has to earn its place: keep them under ~{{BUDGET}} KB together, and smaller is better.
1. Task progress, Todo reconciliation & active stale/wrong-fact pruning:
   - Update active tasks in memory/tasks/ with verified latest progress, blockers, and next steps from the logs.
   - Move tasks that are finished, abandoned, or whose agents are gone to memory/tasks/done/ with a clear closing line on how they ended.
   - Reconcile open/dispatched items in the "Active Todos" section of dream/input.md (or ` + "`{{BIN}} todo ls --open --detail`" + `) against today's logs, memory/tasks/done/, and memory/notes/:
     a) Close pure meeting-RSVP items whose meeting end time has already passed via ` + "`{{BIN}} todo done ID --note \"会议时间已过，自动过期\"`" + `.
     b) Close business items ONLY when concrete verified evidence in dream/input.md or tasks/done/ proves the exact deliverable is already complete via ` + "`{{BIN}} todo done ID --note \"<concise evidence>\"`" + `.
     c) Append verified partial progress via ` + "`{{BIN}} todo update ID --append \"<progress>\"`" + ` without wiping existing detail.
     d) NEVER guess or auto-close items still waiting on human sign-off, external replies, or ambiguous evidence; list stale open items (>7 days without update) under "- 待裁决陈旧待办" in the dream journal for the human to decide.
   - Actively audit dated facts across memory/notes/ (host roles, commands, file paths, endpoints, model mappings) by checking ` + "`{{BIN}} list`" + ` and the filesystem: fix what changed and delete what is obsolete or wrong so stale lies never accumulate.
2. Rewrite instructions.md line by line. Each line is one rule or preference, at most about 80 Chinese characters: what to do, not why, not the incidents behind it, not the steps. Move procedures, examples, dates and history into the note the line points to ("见 notes/x.md"). A routine a timer already runs keeps its how-to in the timer and its note, not here. Merge duplicate rules.
3. Cross-session patterns & pitfalls (memory/notes/pitfalls.md):
   - Capture hard-won lessons, recurring errors, root causes, gotchas, and exact verified commands/flags from today's logs into memory/notes/pitfalls.md (or the matching topic note), removing outdated workarounds once fixed.
   - Look for patterns across sessions: repeated requests, corrections, unstated preferences, or mistakes Swag made more than once. Write lasting behavioral adjustments into instructions.md (or a note), marked "(inferred)", backed by logs.
   - Record verified agent/model availability, failure workarounds, and escalation thresholds per machine in memory/notes/agents.md (never subjective overrides of the default model).
4. Reusable knowledge & pointers (memory/notes/):
   - File reusable findings by topic so the next similar job finds them quickly. Prefer pointers (paths, thread ids, URLs) over bulky copies; merge duplicates. Every note gets one accurate line in memory/notes/index.md.
5. Crystallize repeatable flows into Skills, Scripts, or Pipelines:
   - Check existing skills (notes/skills.md says where they live). Shrink any note already covered by a skill to a pointer.
   - "可做成 skill：": mature how-tos used across multiple jobs that no skill covers yet, separated by 、 (e.g. "SQL 只读查表").
   - "可改进 skill：": existing skills that agents worked around, failed with, or fixed by hand, as "name（what to fix）", separated by 、.
   - "可固化脚本/流水线：": repeated multi-step command sequences, health/data checks, or deploy/eval routines worth turning into a reusable script or automated pipeline (as "name（target repo/path & 1-line scope）", separated by 、). Optionally record high-value candidates via ` + "`{{BIN}} todo add --source agent --title \"...\" --detail \"...\"`" + ` so the human can approve and dispatch them in one click.
   - "可更新文档/Wiki：": project READMEs, team wikis, or review docs that fell behind today's verified changes and need human-approved updates (as "target（what to update）", separated by 、).
   Put any non-empty proposal lines right under the journal's first line; omit empty ones.
6. Opt-in local workspace knowledge & scratch hygiene (memory/notes/dream-workspaces.md):
   - If memory/notes/dream-workspaces.md exists and lists local project workspaces present on this computer, maintain each listed workspace strictly within its declared scope:
     a) Update/prune stale project knowledge docs (e.g. docs/lessons/, docs/agents/, runbooks, glossary) with today's verified findings and remove wrong/obsolete statements.
     b) Clean expired, untracked temporary scratch files (e.g. tmp/ files older than the configured retention days and NOT referenced by any open file in memory/tasks/).
   - Hard safety redlines: NEVER edit or delete uncommitted source code, NEVER delete tracked repo files without approval, NEVER run git push or destructive git resets, and NEVER touch live production services during Dream. List every workspace doc updated or scratch artifact cleaned in the dream journal.
7. Keep every explicit instruction from the human unless a later one overrides it (tightening wording is fine). memory/messages.md is written by the hub; read it as input only.

Then write a new file dreams/{{DATE}}.md. Its first line: one concise sentence in Chinese summarizing what you learned, cleaned, and updated; the human sees it. Next, any non-empty proposal lines ("可做成 skill：" / "可改进 skill：" / "可固化脚本/流水线：" / "可更新文档/Wiki："). Then, in under 40 lines:
- 新增经验与避坑
- 清理的过时/错误信息、任务归档与待办对账（附关闭/更新 ID）
- 工作区文档更新与临时文件清理（如有）
- 待裁决陈旧待办（如有超过 7 天未更新的 open 项）
- 观察到但暂未改动的模式

Your work is the files alone plus Todo reconciliation (` + "`{{BIN}} todo done/update`" + ` with audit notes, and optional ` + "`{{BIN}} todo add --source agent`" + ` for script/pipeline proposals): when finished, stop. Swag reports your findings to the human.`
