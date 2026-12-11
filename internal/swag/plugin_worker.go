package swag

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func isPluginKind(kind string) bool {
	k := strings.TrimSpace(kind)
	return k != "" && kinds[k] == ""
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
	if lastLine == "›" || strings.HasSuffix(lastLine, "›") || strings.Contains(clean, "[swag-turn-done]") {
		return "idle", true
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

func (sp *Super) enrichPluginWorkers(ctx context.Context, live map[string]liveAgent) map[string]liveAgent {
	if sp == nil || sp.s == nil || sp.s.herdr == nil {
		return live
	}
	type target struct {
		name      string
		kind      string
		paneID    string
		everReady bool
	}
	var list []target
	sp.mu.Lock()
	for _, w := range sp.st.Workers {
		if w == nil || w.Ended || w.PaneID == "" || !isPluginKind(w.Kind) {
			continue
		}
		if _, exists := live[w.Name]; exists {
			continue
		}
		everReady := (w.Status != "" && w.Status != "starting") || !w.ReportAt.IsZero()
		list = append(list, target{name: w.Name, kind: w.Kind, paneID: w.PaneID, everReady: everReady})
	}
	sp.mu.Unlock()
	for _, t := range list {
		rctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		res, err := sp.s.herdr.Read(rctx, t.paneID, "recent_unwrapped", "text", 25)
		cancel()
		if err != nil {
			continue
		}
		st, ready := acpBridgeScreenStatus(res.Text, t.everReady)
		live[t.name] = liveAgent{Pane: t.paneID, Status: st, Ready: ready, Kind: t.kind}
	}
	return live
}

func (sp *Super) Report(name, text string) error {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	w := sp.st.Workers[name]
	if w == nil {
		return fmt.Errorf("unknown worker %s", name)
	}
	w.LastReport, w.ReportAt = text, time.Now()
	if w.Ended {
		return nil
	}
	sp.ingestLocked("worker", w.Thread, name, fmt.Sprintf("report from %s:\n%s", name, text), "", "", name)
	sp.addEntryLocked("event", w.Thread, name+" 回报："+clip(text, 160), name, "done")
	return nil
}

func (sp *Super) pluginWorkerPane(target string) (string, bool) {
	if sp == nil || target == "" || target == routerName {
		return "", false
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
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
	return s.herdr.sendBracketedPrompt(ctx, paneID, text)
}
