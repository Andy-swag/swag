package swag

import (
	"fmt"
	"strings"
	"time"
)

const workerLaunchTimeout = 2 * time.Minute

func (sp *Super) workerBin(machine string) string {
	if machine == "" {
		return sp.bin
	}
	if sp.s == nil || sp.s.herdr == nil {
		return "swag"
	}
	if m, err := sp.s.herdr.machine(machine); err == nil && m.Bin != "" {
		return m.Bin
	}
	return "swag"
}

// Persisting the assignment and worker together leaves no launch-only state
// to reconstruct after a Hub restart. Older databases may lack the assignment.
func (sp *Super) ensureWorkerBriefLocked(w *Worker, bin string) {
	if w.BriefID != "" || w.Task == "" {
		return
	}
	for i := len(sp.st.Triggers) - 1; i >= 0; i-- {
		t := sp.st.Triggers[i]
		if t.Source == "system" && t.Ref == w.Name && t.From == routerName && !t.At.Before(w.CreatedAt) && strings.HasPrefix(t.Text, "You are worker ") {
			w.BriefID = t.ID
			sp.changed()
			return
		}
	}
	t := sp.ingestLocked("system", w.Thread, routerName, workerBrief(bin, w), "", w.Name, w.Name)
	w.BriefID = t.ID
}

func (sp *Super) retireWorkerTargetsLocked(w *Worker) {
	w.cancelHibernateLocked()
	for _, th := range sp.st.Threads {
		th.Subscribers = remove(th.Subscribers, w.Name)
	}
	for id, d := range sp.st.workerDeliveries {
		if d.sameInstance(w) {
			delete(sp.st.workerDeliveries, id)
		}
	}
	for _, t := range sp.st.Triggers {
		if (t.Status != "queued" && t.Status != "confirming") || !contains(t.Targets, w.Name) {
			continue
		}
		if t.Status == "confirming" {
			t.DeliveryID = ""
		}
		if t.ID == w.BriefID {
			t.Status = "ignored"
		} else {
			t.Targets = replace(t.Targets, w.Name, routerName)
			if t.Status == "confirming" {
				t.Status = "queued"
			}
		}
	}
	sp.clearWorkerMissLocked(w.Name)
	delete(sp.noAgent, w.Name)
}

func (sp *Super) failWorkerLaunchLocked(w *Worker, err error) {
	w.Status, w.Ended, w.EndedAt, w.Note = "failed", true, time.Now(), err.Error()
	sp.retireWorkerTargetsLocked(w)
	sp.addEntryLocked("event", w.Thread, w.Name+" 启动失败："+w.Note, w.Name, "error")
}

// A starting worker loaded from SQLite has no launch goroutine. Only a live
// matching pane may take the saved assignment. Offline machines keep their queue.
func (sp *Super) reconcileWorkerStartLocked(w *Worker, a liveAgent, alive bool, now time.Time) bool {
	if w.launching || w.hibernating {
		return false
	}
	if w.Status != "starting" {
		return true
	}
	if !alive || a.Pane == "" || machineOf(a.Pane) != w.Machine || (w.PaneID != "" && w.PaneID != a.Pane) ||
		(a.Kind != "" && !sameAgentKind(a.Kind, w.Kind)) {
		if now.Sub(w.CreatedAt) >= workerLaunchTimeout && sp.machineOnline(w.Machine) && sp.workerConfirmedGoneLocked(w) {
			err := fmt.Errorf("启动超时，未找到对应会话，首条任务未投递")
			sp.failWorkerLaunchLocked(w, err)
			sp.ingestLocked("worker", w.Thread, w.Name, fmt.Sprintf("worker %s failed to start: %v. Inspect its task and retry if needed.", w.Name, err), "", "", w.Name)
		}
		return false
	}
	if w.PaneID == "" {
		w.PaneID = a.Pane
		w.WorkspaceID = a.Workspace
		sp.changed()
	}
	if w.BriefID == "" {
		sp.ensureWorkerBriefLocked(w, sp.workerBin(w.Machine))
	}
	return true
}

func (sp *Super) workerAwaitingLaunch(target string, a liveAgent) bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	w := sp.st.Workers[target]
	return w != nil && (w.launching || w.hibernating || sp.deliveryPendingLocked(w) || (!w.Ended && w.Status == "starting") ||
		(a.Pane != "" && (w.Ended || (w.PaneID != "" && w.PaneID != a.Pane))))
}
