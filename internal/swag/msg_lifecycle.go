package swag

import "time"

const (
	workerEndedRetention = 12 * time.Hour
	timerMaxRunHistory   = 10
)

type TimerRun struct {
	At        time.Time `json:"at"`
	TriggerID string    `json:"trigger_id,omitempty"`
	OK        bool      `json:"ok"`
	Note      string    `json:"note,omitempty"`
}

func recordTimerRun(t *Timer, at time.Time, trigID string, ok bool, note string) {
	if t == nil {
		return
	}
	t.Runs = append(t.Runs, TimerRun{At: at, TriggerID: trigID, OK: ok, Note: note})
	if len(t.Runs) > timerMaxRunHistory {
		t.Runs = append([]TimerRun(nil), t.Runs[len(t.Runs)-timerMaxRunHistory:]...)
	}
}

func workerVisibleEnded(w *Worker, now time.Time) bool {
	if w == nil {
		return false
	}
	if !w.Ended {
		return true
	}
	ref := w.EndedAt
	if ref.IsZero() {
		ref = w.ReportAt
	}
	if ref.IsZero() {
		ref = w.CreatedAt
	}
	return now.Sub(ref) < workerEndedRetention
}

// computeMsgStatesLocked returns lightweight lifecycle states ("queued", "processing", "missed")
// for recent human messages in chat:main that do not yet have a subsequent swag reply.
func (sp *Super) computeMsgStatesLocked(now time.Time, routerWorking bool) map[string]string {
	out := map[string]string{}
	if sp == nil || len(sp.st.Entries) == 0 {
		return out
	}
	queuedByRef := map[string]bool{}
	deliveredByRef := map[string]time.Time{}
	for i := len(sp.st.Triggers) - 1; i >= 0; i-- {
		t := sp.st.Triggers[i]
		if t == nil || t.Ref == "" {
			continue
		}
		if t.Status == "queued" {
			queuedByRef[t.Ref] = true
		} else if t.Status == "delivered" {
			at := t.DeliveredAt
			if at.IsZero() {
				at = t.At
			}
			if prev, ok := deliveredByRef[t.Ref]; !ok || at.After(prev) {
				deliveredByRef[t.Ref] = at
			}
		}
	}
	answered := map[string]bool{}
	var latestUnquoted time.Time
	for i := len(sp.st.Entries) - 1; i >= 0; i-- {
		e := sp.st.Entries[i]
		if e == nil || e.Thread != mainThread {
			continue
		}
		if e.Role == "swag" {
			if e.Re != nil {
				answered[e.Re.Entry] = true
			} else if e.At.After(latestUnquoted) {
				latestUnquoted = e.At
			}
			continue
		}
		if e.Role != "user" {
			continue
		}
		if answered[e.ID] || e.External {
			continue
		}
		if queuedByRef[e.ID] {
			out[e.ID] = "queued"
			continue
		}
		delAt, hasDel := deliveredByRef[e.ID]
		refAt := e.At
		if hasDel {
			refAt = delAt
		}
		if !latestUnquoted.IsZero() && !latestUnquoted.Before(refAt) {
			continue
		}
		if hasDel {
			if routerWorking || now.Sub(delAt) < 90*time.Second {
				out[e.ID] = "processing"
			} else if now.Sub(e.At) < 2*time.Hour {
				out[e.ID] = "missed"
			}
			continue
		}
		if now.Sub(e.At) < 2*time.Hour {
			if routerWorking || now.Sub(e.At) < 30*time.Second {
				out[e.ID] = "processing"
			} else {
				out[e.ID] = "missed"
			}
		}
	}
	return out
}
