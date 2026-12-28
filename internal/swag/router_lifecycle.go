package swag

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// Keep only verified delivery and the open incident across Hub restarts.
// Launch and readiness must be observed again in the current process.
type routerHealth struct {
	LastDeliveredAt time.Time
	IssueID         string
	Failures        int
}

type routerProgress struct {
	phase     string
	pane      string
	startedAt time.Time
}

func routerOnlyReference(t *Trigger) bool {
	return t.Source == "external:flag" || t.Source == "external:context"
}

// External inputs need their own turn with an instructions snapshot. In either
// direction, wait for settlement before changing trust level.
func (sp *Super) deliveryBatchLocked(target string, list []*Trigger) []*Trigger {
	router := target == routerName
	if router && (sp.routerLaunching || sp.routerDelivering || sp.routerInstructionsGuard != nil) {
		return nil
	}
	var batch []*Trigger
	var external bool
	for _, t := range list {
		if t.Status != "queued" || !contains(t.Targets, target) || (!router && routerOnlyReference(t)) {
			continue
		}
		if router {
			untrusted := isExternalUntrustedTrigger(t)
			if (untrusted && !sp.routerAskedAt.IsZero()) || (len(batch) > 0 && external != untrusted) {
				continue
			}
			external = untrusted
		}
		batch = append(batch, t)
		if len(batch) >= 20 {
			break
		}
	}
	return batch
}

func (sp *Super) oldestRouterQueueLocked() time.Time {
	var oldest time.Time
	for _, t := range sp.st.Triggers {
		if t.Status == "queued" && (len(t.Targets) == 0 || contains(t.Targets, routerName)) && (oldest.IsZero() || t.At.Before(oldest)) {
			oldest = t.At
		}
	}
	return oldest
}

func (sp *Super) routerPhaseLocked(a liveAgent, queued time.Time) string {
	p := sp.routerProgress
	if sp.routerLaunching {
		return p.phase
	}
	if a.Pane == "" {
		if p.phase == "failed" || p.phase == "started" {
			return p.phase
		}
		return "asleep"
	}
	if a.Status == "blocked" {
		return "blocked"
	}
	if a.Status == "starting" || (!a.Ready && (a.Status == "unknown" || p.phase != "delivered" || p.pane != a.Pane)) {
		return "started"
	}
	if p.phase == "delivered" && p.pane == a.Pane && queued.IsZero() {
		return "delivered"
	}
	return "ready"
}

func routerStamp(t time.Time) string {
	if t.IsZero() {
		return "无"
	}
	return t.Local().Format("01-02 15:04:05")
}

// One event stays open through retries, including failures with a different
// transport error. Replace the entry without mutating earlier SSE snapshots.
func (sp *Super) routerIssueLocked(msg string, resolved bool) {
	h := &sp.st.routerHealth
	tone := "error"
	if resolved {
		tone = "info"
	}
	if h.Failures > 1 {
		msg += fmt.Sprintf("（累计 %d 次失败）", h.Failures)
	}
	msg += " · 最早排队 " + routerStamp(sp.oldestRouterQueueLocked()) + " · 上次投递成功 " + routerStamp(h.LastDeliveredAt)
	for i := len(sp.st.Entries) - 1; i >= 0 && h.IssueID != ""; i-- {
		e := sp.st.Entries[i]
		if e.ID != h.IssueID {
			continue
		}
		cp := *e
		cp.Text, cp.Tone = msg, tone
		sp.st.Entries[i] = &cp
		for j := range sp.notifyBuf {
			n := &sp.notifyBuf[j]
			if n.entryID == e.ID {
				n.text, n.tone = msg, tone
			}
		}
		sp.changed()
		return
	}
	h.IssueID = sp.addEntryLocked("event", mainThread, msg, routerName, tone).ID
}

func (sp *Super) routerReadyLocked(msg string, drained bool) {
	h := &sp.st.routerHealth
	if h.IssueID != "" {
		sp.routerIssueLocked(msg, drained)
	} else if sp.routerProgress.phase == "started" {
		sp.addEntryLocked("event", mainThread, msg, routerName, "info")
	}
	if drained {
		h.IssueID, h.Failures = "", 0
		clearRouterLaunchError()
	}
}

func (sp *Super) observeRouterLocked(a liveAgent) {
	p := &sp.routerProgress
	if sp.routerLaunching || a.Pane == "" || a.Status == "blocked" || a.Status == "starting" || !a.Ready {
		return
	}
	if p.pane == a.Pane && (p.phase == "ready" || p.phase == "delivered") {
		return
	}
	sp.routerReadyLocked("Swag 已就绪，可以接收任务", sp.oldestRouterQueueLocked().IsZero())
	p.phase, p.pane = "ready", a.Pane
}

func (sp *Super) routerDeliveredLocked(at time.Time) {
	sp.st.routerHealth.LastDeliveredAt = at
	drained := sp.oldestRouterQueueLocked().IsZero()
	msg := "Swag 已投递本批任务，仍有消息排队"
	if drained {
		msg = "Swag 已就绪，排队消息已全部投递"
	}
	sp.routerReadyLocked(msg, drained)
	sp.routerProgress.phase = "delivered"
}

func (sp *Super) routerFailedLocked(err error) {
	sp.routerLaunching = false
	sp.routerProgress.phase = "failed"
	msg := "Swag 启动失败：" + err.Error()
	if strings.Contains(err.Error(), "没装") {
		msg += "。装上它，或在 自动化 → 设置 → Swag 自己 里换一个 agent"
	}
	h := &sp.st.routerHealth
	h.Failures++
	if h.IssueID != "" || shouldEmitRouterLaunchError(msg, time.Now()) {
		sp.routerIssueLocked(msg, false)
	}
	sp.changed()
}

func (sp *Super) routerStartedLocked(pane, kind string, err error) {
	var he *HerdrError
	if pane == "" && err == nil {
		err = errors.New("启动未返回会话窗格")
	}
	if err != nil && !(pane != "" && errors.As(err, &he) && he.Code == "agent_not_ready") {
		sp.routerFailedLocked(err)
		return
	}
	sp.setPluginRouterPaneLocked(pane, kind)
	sp.routerLaunching, sp.routerFresh = false, true
	sp.routerProgress = routerProgress{phase: "started", pane: pane, startedAt: time.Now()}
	if sp.st.routerHealth.IssueID != "" {
		sp.routerIssueLocked("Swag 进程已启动，正在等待就绪", false)
	}
	sp.changed()
}

func (sp *Super) ensureRouter(ctx context.Context) {
	if sp.s == nil || sp.s.herdr == nil || ctx.Err() != nil {
		return
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.routerLaunching || time.Since(sp.routerLaunchAt) < 45*time.Second || sp.waitingForRouterLocked() {
		return
	}
	if pane := sp.routerProgress.pane; pane != "" && sp.s.herdr.MachineListFailed(machineOf(pane), 15*time.Second) {
		return
	}
	sp.launchRouterLocked()
}

func (sp *Super) waitingForRouterLocked() bool {
	return sp.routerProgress.phase == "started" && time.Since(sp.routerProgress.startedAt) < 45*time.Second
}

func (sp *Super) launchRouterLocked() {
	sp.routerLaunching, sp.routerLaunchAt = true, time.Now()
	sp.routerProgress = routerProgress{phase: "starting"}
	kind := sp.st.Settings.RouterKind
	args := sp.routerArgsLocked()
	want := strings.TrimSpace(sp.st.Settings.RouterMachine)
	profile := strings.TrimSpace(sp.st.Settings.RouterAuthProfile)
	sp.setRouterRun([2]string{sp.st.Settings.RouterModel, sp.st.Settings.RouterEffort})
	sp.changed()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		sp.closeStaleRouterWorkspaces(ctx)
		if err := sp.writeRouterFiles(); err != nil {
			log.Printf("router files: %v", err)
		}
		sp.routerReadsFresh()
		resolved, machine, dir, err := sp.resolveRoleLaunchTarget(ctx, kind, want, true)
		var pane string
		if err == nil {
			pane, _, err = sp.s.startAgentWithProfile(ctx, machine, resolved, routerName, dir, routerLabel, args, profile)
		}
		sp.mu.Lock()
		defer sp.mu.Unlock()
		sp.routerStartedLocked(pane, resolved, err)
	}()
}

func (sp *Super) RestartRouter(ctx context.Context) error {
	return sp.restartRouter(ctx, "")
}

// Reserve the launch before interrupting anything. A stale watchdog sample
// must never shut down a pane that has since become ready or been replaced.
func (sp *Super) restartRouter(ctx context.Context, expectedPane string) error {
	if sp.s == nil || sp.s.herdr == nil {
		return errors.New("无法连接 herdr，未重启 Swag")
	}
	sp.mu.Lock()
	if sp.routerDelivering {
		sp.mu.Unlock()
		return fmt.Errorf("Swag 正在投递消息，请稍后再重启")
	}
	if sp.routerLaunching || sp.waitingForRouterLocked() {
		sp.mu.Unlock()
		return fmt.Errorf("Swag 正在启动，请等待就绪")
	}
	before := sp.routerProgress
	sp.routerLaunching, sp.routerProgress.phase = true, "restarting"
	sp.changed()
	sp.mu.Unlock()

	live, ok := sp.liveAgents(ctx)
	a := live[routerName]
	if expectedPane != "" && ok && (a.Pane != expectedPane || !routerWedged(a)) {
		sp.mu.Lock()
		sp.routerLaunching, sp.routerProgress = false, before
		sp.changed()
		sp.mu.Unlock()
		return nil
	}
	if expectedPane != "" {
		sp.mu.Lock()
		sp.st.routerHealth.Failures++
		sp.routerIssueLocked("Swag 启动超时，已请求自动重启", false)
		sp.mu.Unlock()
	}
	fail := func(err error) error {
		sp.mu.Lock()
		defer sp.mu.Unlock()
		sp.routerFailedLocked(err)
		return err
	}
	if !ok || (a.Pane == "" && before.pane != "" && sp.s.herdr.MachineListFailed(machineOf(before.pane), 15*time.Second)) {
		return fail(fmt.Errorf("无法核对当前会话，未重复启动 Swag"))
	}
	if a.Pane != "" {
		ws := a.Workspace
		if ws == "" {
			var res struct {
				Pane Pane `json:"pane"`
			}
			if err := sp.s.herdr.Call(ctx, "pane.get", map[string]any{"pane_id": a.Pane}, &res); err != nil {
				return fail(err)
			}
			ws = res.Pane.WorkspaceID
		}
		if ws == "" {
			return fail(fmt.Errorf("找不到原会话的工作区，未重复启动 Swag"))
		}
		sp.s.stopPaneGracefully(ctx, a.Kind, a.Pane)
		if err := sp.s.herdr.Call(ctx, "workspace.close", map[string]any{"workspace_id": ws}, nil); err != nil {
			return fail(err)
		}
	}
	sp.clearPluginRouterPane()
	sp.s.herdr.ForgetName(routerName)
	resetRouterWorkingState()
	sp.verifyInstructionsGuard(true)
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.routerAskedAt = time.Time{}
	sp.routerNudged, sp.routerRetries = false, 0
	sp.launchRouterLocked()
	return nil
}
