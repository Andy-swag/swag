package swag

import (
	"context"
	"strings"
	"time"
)

func isPluginKind(kind string) bool {
	k := strings.TrimSpace(kind)
	return k != "" && kinds[k] == ""
}

func acpBridgeScreenStatus(screen string) (status string, ready bool) {
	clean := stripANSI(screen)
	if !strings.Contains(clean, "ready") {
		return "starting", false
	}
	lastLine := ""
	for _, ln := range strings.Split(clean, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			lastLine = t
		}
	}
	if lastLine == "›" || strings.HasSuffix(lastLine, "›") {
		return "idle", true
	}
	return "working", true
}

func (sp *Super) enrichPluginWorkers(ctx context.Context, live map[string]liveAgent) map[string]liveAgent {
	if sp == nil || sp.s == nil || sp.s.herdr == nil {
		return live
	}
	type target struct {
		name   string
		kind   string
		paneID string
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
		list = append(list, target{name: w.Name, kind: w.Kind, paneID: w.PaneID})
	}
	sp.mu.Unlock()
	for _, t := range list {
		rctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		res, err := sp.s.herdr.Read(rctx, t.paneID, "recent_unwrapped", "text", 25)
		cancel()
		if err != nil {
			continue
		}
		st, ready := acpBridgeScreenStatus(res.Text)
		live[t.name] = liveAgent{Pane: t.paneID, Status: st, Ready: ready, Kind: t.kind}
	}
	return live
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

func (s *Server) promptPluginPane(ctx context.Context, paneID, text string) error {
	if paneID == "" {
		return &HerdrError{Code: "agent_not_ready", Message: "plugin pane not ready yet"}
	}
	res, err := s.herdr.Read(ctx, paneID, "recent_unwrapped", "text", 25)
	if err != nil {
		return err
	}
	st, ready := acpBridgeScreenStatus(res.Text)
	if !ready {
		return &HerdrError{Code: "agent_not_ready", Message: "plugin bridge initializing"}
	}
	if st == "working" {
		return &HerdrError{Code: "agent_blocked", Message: "plugin agent is working"}
	}
	return s.herdr.sendBracketedPrompt(ctx, paneID, text)
}
