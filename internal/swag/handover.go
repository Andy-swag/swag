package swag

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// Fallback token cap only when the model's context window size is unknown.
	routerUnknownWindowCap = 750000
	idleColdCachePct       = 40
	idleColdCacheFallback  = 250000
)

var routerIdleTrack struct {
	mu    sync.Mutex
	since time.Time
}

func idleColdCacheThreshold(kind string) (idleAfter time.Duration, minPct int) {
	// Dynamic long-context policy: only rotate on long absence (>=3h) once context
	// fills a substantial fraction (>=40%) of the active model's window.
	return 3 * time.Hour, idleColdCachePct
}

func routerRotateReason(kind string, u ctxUsage, pctLimit int, idleFor time.Duration) string {
	if pctLimit > 0 && u.Pct() >= pctLimit {
		return fmt.Sprintf("用了 %d%%", u.Pct())
	}
	if u.Window <= 0 && u.Used >= routerUnknownWindowCap {
		return fmt.Sprintf("达到 %dK tokens 上限", u.Used/1000)
	}
	idleAfter, minPct := idleColdCacheThreshold(kind)
	if idleFor >= idleAfter {
		if u.Window > 0 && u.Pct() >= minPct {
			return fmt.Sprintf("空闲缓存已冷（%d%% / %dK tokens）", u.Pct(), u.Used/1000)
		}
		if u.Window <= 0 && u.Used >= idleColdCacheFallback {
			return fmt.Sprintf("空闲缓存已冷（%dK tokens）", u.Used/1000)
		}
	}
	return ""
}

// Swag's own session grows with every event it handles. Before it fills up,
// Swag hands over: it writes what matters into memory/, then the hub
// starts it again in a fresh session that begins by reading it. The
// old session stays readable from the handover line in chat.

// What a session reads up front from memory/. upFrontBudget covers the files
// Swag writes (instructions, notes/index.md, open tasks) and is the number
// every prompt names; memoryBudget adds messages.md, which the hub writes, for
// the memory page.
const (
	upFrontBudget = 24 << 10
	memoryBudget  = upFrontBudget + 8<<10
)

type handover struct {
	at      time.Time
	kind    string
	session string
	pct     int
	worked  bool // the router picked up the flush prompt
}

func (sp *Super) handingOver() bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.handover != nil
}

// rotateAtLocked is the usage (percent) that triggers a handover; 0 = never.
func (sp *Super) rotateAtLocked() int {
	switch p := sp.st.Settings.RotatePct; {
	case p < 0:
		return 0
	case p == 0:
		return 75
	default:
		return p
	}
}

// claudeWindow is the context window Claude Code compacts against. Its logs
// don't record it: a setup can say so (CLAUDE_CODE_AUTO_COMPACT_WINDOW, or
// CLAUDE_CODE_MAX_CONTEXT_TOKENS, in settings.json's env); otherwise 1M for a
// "[1m]" model, 200k for the rest.
func (s *Server) claudeWindow(args []string) int {
	cfg := s.readClaudeSettings()
	for _, k := range []string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW", "CLAUDE_CODE_MAX_CONTEXT_TOKENS"} {
		if n, err := strconv.Atoi(strings.TrimSpace(cfg.env(k))); err == nil && n >= 8000 {
			return n
		}
	}
	model := cfg.Model
	for i, a := range args {
		if a == "--model" && i+1 < len(args) {
			model = args[i+1]
		} else if strings.HasPrefix(a, "--model=") {
			model = strings.TrimPrefix(a, "--model=")
		}
	}
	if model == "" {
		model = os.Getenv("ANTHROPIC_MODEL")
	}
	if strings.Contains(strings.ToLower(model), "[1m]") {
		return 1000000
	}
	return 200000
}

func (sp *Super) checkHandover(ctx context.Context, live map[string]liveAgent, queued bool) {
	a, alive := live[routerName]
	sp.mu.Lock()
	h := sp.handover
	if !alive {
		sp.routerUsage = ctxUsage{}
		sp.mu.Unlock()
		if h != nil {
			sp.finishHandover(ctx, h)
		}
		return
	}
	if sp.dream != nil {
		sp.routerUsage = ctxUsage{}
		sp.mu.Unlock()
		return
	}
	window := sp.s.claudeWindow(sp.routerArgsLocked())
	at := sp.rotateAtLocked()
	paused := sp.st.Settings.Paused
	launched, asked := sp.routerLaunchAt, sp.routerAskedAt
	sp.mu.Unlock()

	kind := a.Kind
	if kind == "antigravity" {
		kind = "agy"
	}
	var u ctxUsage
	if a.Session != "" || kind == "agy" {
		if _, ok := sp.s.startedAt(a.Pane); !ok && !launched.IsZero() {
			sp.s.markStartedAt(a.Pane, launched)
		}
		if rawPane, machine, remote := strings.Cut(a.Pane, "@"); remote && machine != "" {
			u = sp.s.remoteContextUsage(ctx, machine, kind, a.Session, rawPane, "", window)
		} else if path, format := sp.s.findTranscript(kind, "id", a.Session, a.Pane, sp.routerDir()); path != "" {
			u = contextUsage(path, format, window)
		}
	}
	sp.mu.Lock()
	sp.routerUsage = u
	sp.mu.Unlock()

	idle := a.Status == "idle" || a.Status == "done"
	var idleFor time.Duration
	routerIdleTrack.mu.Lock()
	if idle {
		if routerIdleTrack.since.IsZero() {
			routerIdleTrack.since = time.Now()
		}
		idleFor = time.Since(routerIdleTrack.since)
	} else {
		routerIdleTrack.since = time.Time{}
	}
	routerIdleTrack.mu.Unlock()

	if h != nil {
		sp.mu.Lock()
		if a.Status == "working" {
			h.worked = true
		}
		worked := h.worked
		sp.mu.Unlock()
		wait := time.Since(h.at)
		if (worked && idle && wait > 5*time.Second) || (!worked && idle && wait > 90*time.Second) || wait > 5*time.Minute {
			sp.finishHandover(ctx, h)
		}
		return
	}
	// Only between conversations: nothing queued, the last batch answered, and
	// not right after a (re)start. Antigravity does not expose a.Session via
	// herdr, so allow handover for agy as long as context usage was read.
	reason := routerRotateReason(kind, u, at, idleFor)
	if at <= 0 || paused || !idle || queued || !asked.IsZero() || reason == "" || time.Since(launched) < 5*time.Minute || (a.Session == "" && kind != "agy") {
		return
	}
	prompt := fmt.Sprintf(`[swag] Handover. Your context window is %d%% full (%dK tokens), so Swag will restart you in a fresh session as soon as you finish this. Nothing from this conversation carries over except memory/ (layout in ROUTER.md), so bring it up to date now:
- instructions.md: every standing instruction or preference the human gave; merge duplicates.
- tasks/: one file per piece of open work, saying where it stands and the next step. Move finished ones to tasks/done/ — NEVER archive a task that still has an active worker, pending decision, or active timer.
- notes/: keep notes/<topic>.md concise quick-reference cards; move long historical logs into notes/archive/<topic>-history.md and keep notes/index.md top-level only.
Keep the up-front files (instructions, notes/index.md, open tasks) under ~%d KB together.%s
This turn is for the files alone: edit them, then stop. Your next session handles the human and the workers.`, u.Pct(), u.Used/1000, upFrontBudget/1024, func() string {
		if sp.legacyMemory() {
			return "\n" + migrateNote
		}
		return ""
	}())
	sp.snapshotMemoryHistory(ctx, "pre-handover")
	if err := sp.writeRouterFiles(); err != nil {
		log.Printf("router files: %v", err)
	}
	if err := sp.s.herdr.Prompt(ctx, routerName, prompt); err != nil {
		log.Printf("handover prompt: %v", err)
		return
	}
	routerIdleTrack.mu.Lock()
	routerIdleTrack.since = time.Time{}
	routerIdleTrack.mu.Unlock()
	sp.mu.Lock()
	sp.handover = &handover{at: time.Now(), kind: kind, session: a.Session, pct: u.Pct()}
	sp.addEntryLocked("event", mainThread, fmt.Sprintf("Swag 的上下文%s，正在把要记住的事写进记忆，马上换一个新会话", reason), "", "info")
	sp.mu.Unlock()
}

// StartHandover manually triggers a graceful memory handover and fresh router session.
func (sp *Super) StartHandover(ctx context.Context) error {
	sp.mu.Lock()
	if sp.dream != nil {
		sp.mu.Unlock()
		return fmt.Errorf("Swag 正在做梦，稍后再交接")
	}
	if sp.handover != nil {
		sp.mu.Unlock()
		return fmt.Errorf("Swag 已经在交接记忆中了")
	}
	pct := sp.routerUsage.Pct()
	sp.mu.Unlock()

	live, ok := sp.liveAgents(ctx)
	if !ok {
		return fmt.Errorf("herdr 暂不可用")
	}
	a, alive := live[routerName]
	if !alive {
		return fmt.Errorf("Swag 当前未运行，无需交接")
	}
	if a.Status == "working" {
		return fmt.Errorf("Swag 正在处理当前轮次，请等它回复完再交接")
	}
	kind := a.Kind
	if kind == "antigravity" {
		kind = "agy"
	}
	prompt := fmt.Sprintf(`[swag] Manual handover requested by the human. Swag will restart you in a fresh session as soon as you finish this. Update memory/ (instructions.md, open tasks/, notes/ + notes/index.md; keep up-front files under ~%d KB) with anything worth keeping, then stop.`, upFrontBudget/1024)
	sp.snapshotMemoryHistory(ctx, "pre-manual-handover")
	if err := sp.writeRouterFiles(); err != nil {
		log.Printf("router files: %v", err)
	}
	if err := sp.s.herdr.Prompt(ctx, routerName, prompt); err != nil {
		return fmt.Errorf("发送交接指令失败：%w", err)
	}
	sp.mu.Lock()
	sp.handover = &handover{at: time.Now(), kind: kind, session: a.Session, pct: pct}
	sp.addEntryLocked("event", mainThread, "已触发手动记忆交接，Swag 写完记忆后会自动换一个新会话", "", "info")
	sp.mu.Unlock()
	return nil
}

func (sp *Super) finishHandover(ctx context.Context, h *handover) {
	e := &Ended{
		Kind: h.kind, Cwd: sp.routerDir(), Name: routerName, Session: h.session, Ended: time.Now(),
		Title: "Swag · 交接前的会话（" + h.at.Format("01-02 15:04") + "）",
	}
	sp.s.remember(e)
	sp.PullRemoteRouterMemory(ctx, true)
	sp.snapshotMemoryHistory(ctx, "post-handover")
	msg := "Swag 已请求启动新会话，点此翻看交接前的对话"
	if err := sp.RestartRouter(ctx); err != nil {
		log.Printf("handover restart: %v", err)
		msg = "Swag 未能重启，点此翻看交接前的对话"
	}
	sp.mu.Lock()
	sp.handover = nil
	sp.routerUsage = ctxUsage{}
	sp.addEntryLocked("event", mainThread, msg, "h:"+e.ID, "info")
	sp.mu.Unlock()
}
