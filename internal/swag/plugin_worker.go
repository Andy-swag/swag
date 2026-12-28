package swag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"
)

type pluginRouterState struct {
	PaneID    string `json:"pane_id"`
	Kind      string `json:"kind"`
	Status    string `json:"-"`
	EverReady bool   `json:"-"`
	Loaded    bool   `json:"-"`
}

func (sp *Super) pluginRouterLocked() *pluginRouterState {
	if sp == nil {
		return nil
	}
	if sp.routerPlugin == nil && sp.db != nil {
		var raw string
		st := &pluginRouterState{Loaded: true}
		if sp.db.QueryRow(`SELECT v FROM kv WHERE k='router_plugin'`).Scan(&raw) == nil && raw != "" {
			if json.Unmarshal([]byte(raw), st) == nil && st.PaneID != "" && isPluginKind(st.Kind) {
				st.Status = "idle"
				st.EverReady = true
			} else {
				st.PaneID, st.Kind = "", ""
			}
		}
		sp.routerPlugin = st
	}
	if sp.routerPlugin == nil || sp.routerPlugin.PaneID == "" || !isPluginKind(sp.routerPlugin.Kind) {
		return nil
	}
	return sp.routerPlugin
}

func (sp *Super) setPluginRouterPaneLocked(paneID, kind string) {
	if sp == nil {
		return
	}
	if paneID == "" || !isPluginKind(kind) {
		sp.clearPluginRouterPaneLocked()
		return
	}
	st := &pluginRouterState{PaneID: paneID, Kind: kind, Status: "starting", Loaded: true}
	sp.routerPlugin = st
	if sp.db != nil {
		if b, err := json.Marshal(st); err == nil {
			sp.db.Exec(`INSERT INTO kv(k,v) VALUES('router_plugin',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, string(b))
		}
	}
}

func (sp *Super) clearPluginRouterPaneLocked() {
	if sp == nil {
		return
	}
	sp.routerPlugin = &pluginRouterState{Loaded: true}
	if sp.db != nil {
		sp.db.Exec(`DELETE FROM kv WHERE k='router_plugin'`)
	}
}

func (sp *Super) clearPluginRouterPane() {
	if sp == nil {
		return
	}
	sp.mu.Lock()
	sp.clearPluginRouterPaneLocked()
	sp.mu.Unlock()
}

func (sp *Super) updatePluginRouterState(paneID, status string, ready bool) {
	if sp == nil {
		return
	}
	sp.mu.Lock()
	if sp.routerPlugin != nil && sp.routerPlugin.PaneID == paneID {
		sp.routerPlugin.Status = status
		if ready {
			sp.routerPlugin.EverReady = true
		}
	}
	sp.mu.Unlock()
}

func isPluginKind(kind string) bool {
	k := strings.TrimSpace(kind)
	return k != "" && kinds[k] == ""
}

func onlineMachineByName(s *Server, want string) *Machine {
	if s == nil || s.herdr == nil {
		return nil
	}
	want = strings.TrimSpace(want)
	if want == "" || want == "hub" || want == "local" {
		return nil
	}
	for _, m := range s.herdr.Machines() {
		if !m.Local && m.Online && (m.ID == want || strings.EqualFold(m.Name, want)) {
			cp := m
			return &cp
		}
	}
	return nil
}

// resolveRoleLaunchTarget resolves kind, target machine, and workDir for Router
// or Dream. Plugin kinds without a local plugin, or any role when Hub dispatch
// is disabled in machine_policies, refuse to fall back silently to Hub when the
// configured remote node is offline or fails workspace sync.
func (sp *Super) resolveRoleLaunchTarget(ctx context.Context, kind, wantMachine string, pushWork bool) (resolvedKind, targetMachine, workDir string, err error) {
	kind = strings.TrimSpace(kind)
	wantMachine = strings.TrimSpace(wantMachine)
	workDir = sp.routerDir()
	plugin := isPluginKind(kind)
	localHasPlugin := false
	if plugin && sp.s != nil {
		if p := findAgentPlugin(sp.s.home, kind); p != nil && pluginHealthy(p) {
			localHasPlugin = true
		}
	}
	hubDispatchAllowed := true
	if sp.st != nil {
		sp.mu.Lock()
		hubDispatchAllowed = sp.st.Settings.PolicyFor("hub", true).DispatchEnabled
		sp.mu.Unlock()
	}

	if wantMachine != "" && wantMachine != "hub" && wantMachine != "local" {
		m := onlineMachineByName(sp.s, wantMachine)
		if m == nil {
			if plugin && !localHasPlugin {
				return "", "", "", fmt.Errorf("目标节点 %s 暂离线，等待重连后再启动 %s", wantMachine, kind)
			}
			if !hubDispatchAllowed {
				return "", "", "", fmt.Errorf("目标节点 %s 暂离线，且 Hub 已关闭派单，等待重连后再启动 %s", wantMachine, kind)
			}
			log.Printf("role machine %s offline (falling back to hub)", wantMachine)
		} else if plugin && m.Agents != nil && !slices.Contains(m.Agents, kind) {
			return "", "", "", fmt.Errorf("节点 %s 尚未上报插件 %s（或插件未就绪）", wantMachine, kind)
		} else if pushWork {
			if dir, perr := sp.pushDreamWork(ctx, m.ID); perr == nil && dir != "" {
				targetMachine = m.ID
				workDir = dir
			} else {
				if plugin && !localHasPlugin {
					return "", "", "", fmt.Errorf("同步工作目录到 %s 失败（%v），暂不回落到无 %s 插件的 Hub", wantMachine, perr, kind)
				}
				if !hubDispatchAllowed {
					return "", "", "", fmt.Errorf("同步工作目录到 %s 失败（%v），且 Hub 已关闭派单，暂不回落到 Hub", wantMachine, perr)
				}
				log.Printf("role machine %s sync failed (falling back to hub): %v", wantMachine, perr)
			}
		} else {
			targetMachine = m.ID
		}
	}

	resolvedKind = resolveFleetAgentKind(sp.s, kind)
	if resolvedKind == "" {
		resolvedKind = kinds[kind]
	}
	if resolvedKind == "" {
		if targetMachine != "" && plugin {
			return "", "", "", fmt.Errorf("节点 %s 尚未上报插件 %s（或插件未就绪）", wantMachine, kind)
		}
		if kind == "" {
			return "", "", "", errors.New("未配置有效的 agent 类型")
		}
		return "", "", "", fmt.Errorf("未识别或暂不可用的 agent 插件 %s", kind)
	}
	return resolvedKind, targetMachine, workDir, nil
}

var routerLaunchErrState = struct {
	sync.Mutex
	lastMsg    string
	firstAt    time.Time
	lastAlert  time.Time
}{}

// shouldEmitRouterLaunchError throttles repeated identical Router launch errors
// (such as a remote MacBook briefly sleeping overnight) so Feishu isn't spammed
// every 45s while Swag waits to reconnect.
func shouldEmitRouterLaunchError(msg string, now time.Time) bool {
	routerLaunchErrState.Lock()
	defer routerLaunchErrState.Unlock()
	if routerLaunchErrState.lastMsg != msg {
		routerLaunchErrState.lastMsg = msg
		routerLaunchErrState.firstAt = now
		routerLaunchErrState.lastAlert = time.Time{}
	}
	if strings.Contains(msg, "暂离线") && now.Sub(routerLaunchErrState.firstAt) < 3*time.Minute {
		return false
	}
	if !routerLaunchErrState.lastAlert.IsZero() && now.Sub(routerLaunchErrState.lastAlert) < 30*time.Minute {
		return false
	}
	routerLaunchErrState.lastAlert = now
	return true
}

func clearRouterLaunchError() {
	routerLaunchErrState.Lock()
	routerLaunchErrState.lastMsg = ""
	routerLaunchErrState.firstAt = time.Time{}
	routerLaunchErrState.lastAlert = time.Time{}
	routerLaunchErrState.Unlock()
}

// sameAgentKind reports whether two agent kind names resolve to the same
// built-in or plugin kind. Built-in aliases (e.g. antigravity/agy) match,
// while distinct external plugins (both absent from kinds[]) never collide.
func sameAgentKind(a, b string) bool {
	ka := kinds[strings.ToLower(strings.TrimSpace(a))]
	if ka == "" {
		ka = strings.ToLower(strings.TrimSpace(a))
	}
	kb := kinds[strings.ToLower(strings.TrimSpace(b))]
	if kb == "" {
		kb = strings.ToLower(strings.TrimSpace(b))
	}
	return ka != "" && ka == kb
}

// isPaneGoneErr reports whether a herdr.Read error definitively means the pane
// no longer exists, as opposed to a transient timeout or transport hiccup.
func isPaneGoneErr(err error) bool {
	if err == nil {
		return false
	}
	var he *HerdrError
	if errors.As(err, &he) {
		switch he.Code {
		case "pane_not_found", "agent_not_found", "workspace_not_found":
			return true
		case "machine_offline":
			return false
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "pane not found") || strings.Contains(msg, "no such pane")
}

// extractACPSessionID extracts the latest [swag-session:<id>] marker emitted by
// `swag _bridge` so external ACP workers persist w.Session for `spawn --resume`.
func extractACPSessionID(screen string) string {
	clean := stripANSI(screen)
	const prefix = "[swag-session:"
	idx := strings.LastIndex(clean, prefix)
	if idx < 0 {
		return ""
	}
	rest := clean[idx+len(prefix):]
	end := strings.IndexByte(rest, ']')
	if end <= 0 || end > 128 {
		return ""
	}
	sid := strings.TrimSpace(rest[:end])
	if sid == "" || strings.ContainsAny(sid, " \t\r\n") {
		return ""
	}
	return sid
}

// acpBridgeScreenStatus classifies a plugin bridge pane screen.
// everReady must be true once the worker has passed startup so that normal
// output scrolling past the 25-line window never regresses status to "starting".
func acpBridgeScreenStatus(screen string, everReady bool) (status string, ready bool) {
	clean := stripANSI(screen)
	lastLine := ""
	for _, ln := range strings.Split(clean, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			lastLine = t
		}
	}
	if lastLine == "›" || strings.HasSuffix(lastLine, "›") || lastLine == "[swag-turn-done]" {
		return "idle", true
	}
	if idx := strings.LastIndex(clean, "[swag-turn-done]"); idx >= 0 {
		after := clean[idx+len("[swag-turn-done]"):]
		onlyIdleTail := true
		for _, ln := range strings.Split(after, "\n") {
			t := strings.TrimSpace(ln)
			if t == "" || t == "›" || strings.HasSuffix(t, "›") {
				continue
			}
			// Bridge stderr telemetry (e.g. "› plugin-acp: prompt done ...")
			// may print immediately after the prompt once a turn completes.
			trimmed := strings.TrimSpace(strings.TrimPrefix(t, "›"))
			if strings.Contains(trimmed, "-acp: prompt done") || strings.HasPrefix(trimmed, "acp: prompt done") {
				continue
			}
			onlyIdleTail = false
			break
		}
		if onlyIdleTail {
			return "idle", true
		}
		return "working", true
	}
	if everReady || strings.Contains(clean, "ready") || strings.Contains(clean, "›") {
		return "working", true
	}
	return "starting", false
}

// stopPaneGracefully interrupts an active turn before closing the pane.
// Plugin bridges (acp_bridge) listen for Ctrl-C to trigger session/cancel +
// session/close, whereas interactive TUIs (codex/claude) expect Esc.
func (s *Server) stopPaneGracefully(ctx context.Context, kind, paneID string) {
	if paneID == "" {
		return
	}
	key := "esc"
	if isPluginKind(kind) {
		key = "ctrl+c"
	}
	s.herdr.Call(ctx, "pane.send_keys", map[string]any{"pane_id": paneID, "keys": []string{key}}, nil)
	sleepCtx(ctx, 700*time.Millisecond)
}

const workerGoneMissThreshold = 3

// workerConfirmedGoneLocked applies transient-failure protection and consecutive-tick
// hysteresis before declaring a worker's herdr pane gone.
func (sp *Super) workerConfirmedGoneLocked(w *Worker) bool {
	if w == nil {
		return false
	}
	if sp.s != nil && sp.s.herdr != nil && sp.s.herdr.MachineListFailed(w.Machine, 15*time.Second) {
		return false
	}
	if sp.missCount == nil {
		sp.missCount = map[string]int{}
	}
	sp.missCount[w.Name]++
	if sp.missCount[w.Name] < workerGoneMissThreshold {
		return false
	}
	delete(sp.missCount, w.Name)
	return true
}

func (sp *Super) clearWorkerMissLocked(name string) {
	if sp.missCount != nil {
		delete(sp.missCount, name)
	}
}

func (sp *Super) enrichPluginWorkers(ctx context.Context, live map[string]liveAgent) map[string]liveAgent {
	if sp == nil || sp.s == nil || sp.s.herdr == nil {
		return live
	}
	type target struct {
		name        string
		kind        string
		paneID      string
		prevStatus  string
		prevSession string
		everReady   bool
		endedGone   bool
		isRouter    bool
	}
	var list []target
	now := time.Now()
	sp.mu.Lock()
	if rp := sp.pluginRouterLocked(); rp != nil {
		if _, exists := live[routerName]; !exists {
			list = append(list, target{
				name:       routerName,
				kind:       rp.Kind,
				paneID:     rp.PaneID,
				prevStatus: rp.Status,
				everReady:  rp.EverReady,
				isRouter:   true,
			})
		}
	}
	for _, w := range sp.st.Workers {
		if w == nil || w.PaneID == "" || !isPluginKind(w.Kind) {
			continue
		}
		if _, exists := live[w.Name]; exists {
			continue
		}
		endedGone := w.Ended
		if w.Ended {
			// Allow recently-gone plugin workers to self-heal if their pane is still alive.
			if w.Status != "gone" || (!w.EndedAt.IsZero() && now.Sub(w.EndedAt) > 2*time.Hour) {
				continue
			}
		}
		everReady := (w.Status != "" && w.Status != "starting") || !w.ReportAt.IsZero()
		list = append(list, target{
			name:        w.Name,
			kind:        w.Kind,
			paneID:      w.PaneID,
			prevStatus:  w.Status,
			prevSession: w.Session,
			everReady:   everReady,
			endedGone:   endedGone,
		})
	}
	sp.mu.Unlock()
	if len(list) == 0 {
		return live
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, t := range list {
		wg.Add(1)
		go func(t target) {
			defer wg.Done()
			rctx, cancel := context.WithTimeout(ctx, 6*time.Second)
			res, err := sp.s.herdr.Read(rctx, t.paneID, "recent_unwrapped", "text", 25)
			cancel()
			if err != nil {
				if t.endedGone || isPaneGoneErr(err) {
					if t.isRouter && isPaneGoneErr(err) {
						sp.clearPluginRouterPane()
					}
					return
				}
				// Transient read timeout / transport hiccup: preserve last-known live
				// status instead of falsely declaring a running plugin worker gone.
				st := t.prevStatus
				if st == "" || st == "gone" {
					st = "working"
				}
				mu.Lock()
				live[t.name] = liveAgent{Pane: t.paneID, Status: st, Ready: t.everReady, Kind: t.kind, Session: t.prevSession}
				mu.Unlock()
				return
			}
			st, ready := acpBridgeScreenStatus(res.Text, t.everReady)
			sid := extractACPSessionID(res.Text)
			if sid == "" {
				sid = t.prevSession
			}
			if t.isRouter {
				sp.updatePluginRouterState(t.paneID, st, ready)
			}
			mu.Lock()
			live[t.name] = liveAgent{Pane: t.paneID, Status: st, Ready: ready, Kind: t.kind, Session: sid}
			mu.Unlock()
		}(t)
	}
	wg.Wait()
	return live
}

func (sp *Super) Report(name, text string) error {
	return sp.reportWorker(name, "", text, false)
}

func (sp *Super) reportWorker(name, pane, text string, done bool) error {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	w := sp.st.Workers[name]
	if w == nil || (pane != "" && pane != w.PaneID) {
		return fmt.Errorf("unknown worker %s", name)
	}
	w.LastReport, w.ReportAt = text, time.Now()
	if w.Ended {
		if w.Status != "gone" {
			return nil
		}
		// A worker that was transiently marked gone just reported back: revive it
		// so its report is never silently dropped.
		w.Ended, w.EndedAt, w.Status = false, time.Time{}, "idle"
	}
	sp.ingestLocked("worker", w.Thread, name, fmt.Sprintf("report from %s:\n%s", name, text), "", "", name)
	sp.addEntryLocked("event", w.Thread, name+" 回报："+clip(text, 160), name, "done")
	if done || w.OneShot {
		sp.scheduleHibernateLocked(w)
	}
	return nil
}

func (sp *Super) pluginWorkerPane(target string) (string, bool) {
	if sp == nil || target == "" {
		return "", false
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if target == routerName {
		if rp := sp.pluginRouterLocked(); rp != nil {
			return rp.PaneID, true
		}
		return "", false
	}
	w := sp.st.Workers[target]
	if w == nil || w.Ended || !isPluginKind(w.Kind) {
		return "", false
	}
	return w.PaneID, true
}

// activePluginWorkersByPane returns active external-plugin workers indexed by
// their herdr pane ID so Server.state can surface them as clickable AgentViews.
func (sp *Super) activePluginWorkersByPane() map[string]*Worker {
	if sp == nil {
		return nil
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	var out map[string]*Worker
	if rp := sp.pluginRouterLocked(); rp != nil {
		out = map[string]*Worker{
			rp.PaneID: {
				Name:   routerName,
				Kind:   rp.Kind,
				PaneID: rp.PaneID,
				Status: rp.Status,
				Task:   "Swag 总控",
				Run:    &[2]string{sp.st.Settings.RouterModel, sp.st.Settings.RouterEffort},
			},
		}
	}
	for _, w := range sp.st.Workers {
		if w == nil || w.Ended || w.PaneID == "" || !isPluginKind(w.Kind) {
			continue
		}
		if out == nil {
			out = make(map[string]*Worker)
		}
		cp := *w
		out[w.PaneID] = &cp
	}
	return out
}

func (s *Server) promptPluginPane(ctx context.Context, paneID, text string) error {
	if err := s.checkPluginPromptReady(ctx, paneID); err != nil {
		return err
	}
	return s.herdr.sendBracketedPrompt(ctx, paneID, text)
}

func (s *Server) checkPluginPromptReady(ctx context.Context, paneID string) error {
	if paneID == "" {
		return &HerdrError{Code: "agent_not_ready", Message: "plugin pane not ready yet"}
	}
	res, err := s.herdr.Read(ctx, paneID, "recent_unwrapped", "text", 25)
	if err != nil {
		return err
	}
	st, ready := acpBridgeScreenStatus(res.Text, false)
	if !ready {
		return &HerdrError{Code: "agent_not_ready", Message: "plugin bridge initializing"}
	}
	if st == "working" {
		return &HerdrError{Code: "agent_blocked", Message: "plugin agent is working"}
	}
	return nil
}
