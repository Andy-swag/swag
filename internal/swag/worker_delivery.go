package swag

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"
)

// The Hub and the receiving machine have independent crash boundaries. The Hub
// commits the batch before sending it. Only the receiver writes to the pane.
type workerDelivery struct {
	Key       workerDeliveryKey
	Reason    string
	busy      bool
	checked   bool
	alerted   bool
	nextCheck time.Time
}

type workerDeliveryView struct {
	ID          string    `json:"id"`
	Worker      string    `json:"worker"`
	PaneID      string    `json:"pane_id"`
	WorkspaceID string    `json:"workspace_id,omitempty"`
	TriggerIDs  []string  `json:"trigger_ids"`
	At          time.Time `json:"at"`
	CanRetry    bool      `json:"can_retry"`
	Reason      string    `json:"reason"`
}

const workerWaitingNote = "首单或消息未投递，正在等待会话与持久化存储就绪"

func (d *workerDelivery) sameInstance(w *Worker) bool {
	return w != nil && w.Name == d.Key.Worker && w.CreatedAt.Equal(d.Key.Instance)
}

func (sp *Super) deliveryPendingLocked(w *Worker) bool {
	for _, d := range sp.st.workerDeliveries {
		if d.sameInstance(w) {
			return true
		}
	}
	return false
}

func (sp *Super) deliveryBusyLocked(w *Worker) bool {
	for _, d := range sp.st.workerDeliveries {
		if d.sameInstance(w) && d.busy {
			return true
		}
	}
	return false
}

func (sp *Super) canRetryDeliveryLocked(d *workerDelivery) bool {
	w := sp.st.Workers[d.Key.Worker]
	return d.sameInstance(w) && !w.Ended && !w.hibernating && sp.machineOnline(w.Machine) &&
		w.PaneID == d.Key.PaneID && w.WorkspaceID == d.Key.WorkspaceID && w.Machine == machineOf(d.Key.PaneID) &&
		sameAgentKind(w.Kind, d.Key.Kind) && (d.Key.Session == "" || w.Session == d.Key.Session)
}

func (sp *Super) pendingWorkerDeliveriesLocked() []workerDeliveryView {
	var out []workerDeliveryView
	for _, d := range sp.st.workerDeliveries {
		if d.busy && d.Reason == "" {
			continue
		}
		k := d.Key
		reason := d.Reason
		if reason == "" {
			reason = "正在核对终端收据，核对前不会再次投递"
		}
		out = append(out, workerDeliveryView{ID: k.ID, Worker: k.Worker, PaneID: k.PaneID, WorkspaceID: k.WorkspaceID, TriggerIDs: k.TriggerIDs, At: k.At, Reason: reason, CanRetry: !d.busy && d.checked && sp.canRetryDeliveryLocked(d)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

func (sp *Super) beginWorkerDeliveryLocked(w *Worker, list []*Trigger, prompt string) (*workerDelivery, error) {
	if sp.db == nil || w == nil || w.Ended || w.launching || w.hibernating || w.PaneID == "" || machineOf(w.PaneID) != w.Machine || sp.deliveryPendingLocked(w) {
		return nil, errors.New("worker is unavailable")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	k := workerDeliveryKey{
		ID: hex.EncodeToString(id[:]), Worker: w.Name, PaneID: w.PaneID, WorkspaceID: w.WorkspaceID,
		Kind: w.Kind, Session: w.Session, Instance: w.CreatedAt.UTC(), At: time.Now().UTC(), Digest: workerDigest(prompt),
	}
	for _, t := range list {
		k.TriggerIDs = append(k.TriggerIDs, t.ID)
		t.Status, t.DeliveryID = "confirming", k.ID
	}
	d := &workerDelivery{Key: k, busy: true}
	if sp.st.workerDeliveries == nil {
		sp.st.workerDeliveries = map[string]*workerDelivery{}
	}
	sp.st.workerDeliveries[k.ID] = d
	sp.changed()
	if err := sp.flushLocked(); err != nil {
		delete(sp.st.workerDeliveries, k.ID)
		for _, t := range list {
			t.Status, t.DeliveryID = "queued", ""
		}
		return nil, err
	}
	return d, nil
}

func (sp *Super) workerReceipt(ctx context.Context, k workerDeliveryKey, prompt string) (workerReceipt, error) {
	p := workerPacket{Key: k, Prompt: prompt}
	var ack workerReceipt
	var err error
	if machine := machineOf(k.PaneID); machine != "" {
		err = sp.s.nodeJSON(ctx, machine, http.MethodPost, workerReceiptPath, p, &ack)
	} else {
		ack, err = sp.s.receiveWorkerPacket(ctx, p)
	}
	terminal := (ack.Status == "received" || ack.Status == "rejected") && !ack.At.IsZero()
	if err != nil || ack.Binding != k.binding() || (!terminal && ack.Status != "uncertain") {
		return workerReceipt{}, errors.New("收据未核实，请检查节点版本和连接，再核对原终端")
	}
	return ack, nil
}

func (sp *Super) deliverWorker(ctx context.Context, target string, list []*Trigger) {
	sp.mu.Lock()
	list = sp.deliveryBatchLocked(target, list)
	w := sp.st.Workers[target]
	if w == nil {
		sp.mu.Unlock()
		sp.rerouteToRouter(target, list)
		return
	}
	if len(list) == 0 || sp.deliveryPendingLocked(w) || ctx.Err() != nil {
		sp.mu.Unlock()
		return
	}
	prompt := formatDeliveryPrompt(target, "", list, sp.st.Settings.ReplyChars)
	d, err := sp.beginWorkerDeliveryLocked(w, list, prompt)
	if err != nil {
		if w.Note != workerWaitingNote {
			w.Note = workerWaitingNote
			sp.addEntryLocked("event", w.Thread, w.Name+" "+w.Note, w.Name, "error")
		}
		sp.mu.Unlock()
		return
	}
	if w.Note == workerWaitingNote {
		w.Note = ""
		sp.changed()
	}
	sp.mu.Unlock()
	ack, err := sp.workerReceipt(ctx, d.Key, prompt)
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.applyWorkerReceiptLocked(d, ack, err, "")
}

func (sp *Super) checkWorkerReceipts(parent context.Context) {
	sp.mu.Lock()
	var due *workerDelivery
	for _, d := range sp.st.workerDeliveries {
		if !d.busy && !time.Now().Before(d.nextCheck) && (due == nil || d.nextCheck.Before(due.nextCheck)) {
			due = d
		}
	}
	if due == nil {
		sp.mu.Unlock()
		return
	}
	due.busy = true
	sp.mu.Unlock()
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	ack, err := sp.workerReceipt(ctx, due.Key, "")
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.applyWorkerReceiptLocked(due, ack, err, "check")
}

func (sp *Super) uncertainWorkerLocked(d *workerDelivery, reason string, immediate bool) {
	firstUncertain := d.Reason == ""
	if firstUncertain && !immediate {
		d.nextCheck = time.Now().Add(10 * time.Second)
	} else {
		d.nextCheck = time.Now().Add(30 * time.Second)
		if !d.alerted {
			d.alerted = true
			sp.addEntryLocked("event", mainThread, fmt.Sprintf("%s 投递待核实（%s），不会自动重发。%s", d.Key.Worker, d.Key.ID, reason), d.Key.Worker, "error")
		}
	}
	if d.Reason != reason {
		d.Reason = reason
		sp.changed()
	}
}

func (sp *Super) applyWorkerReceiptLocked(d *workerDelivery, ack workerReceipt, err error, action string) string {
	d.busy = false
	if checked := err == nil && ack.Retryable; d.checked != checked {
		d.checked = checked
		sp.changed()
	}
	choice := "uncertain"
	switch {
	case ack.Status == "received" || action == "received":
		choice = "received"
	case action == "cancel":
		choice = "cancelled"
	case err != nil:
		sp.uncertainWorkerLocked(d, err.Error(), action != "")
	case (ack.Status == "rejected" || (action == "retry" && d.checked)) && sp.canRetryDeliveryLocked(d):
		choice = "queued"
	default:
		sp.uncertainWorkerLocked(d, "转录中未能确认对应的输入，请先核对原终端", action != "")
	}
	if choice == "uncertain" {
		_ = sp.flushLocked()
		return choice
	}
	var list []*Trigger
	for _, id := range d.Key.TriggerIDs {
		t := sp.st.trigger(id)
		if t == nil || t.DeliveryID != d.Key.ID || t.Status != "confirming" || !contains(t.Targets, d.Key.Worker) {
			sp.uncertainWorkerLocked(d, "保存的投递记录与任务不一致", true)
			return "uncertain"
		}
		list = append(list, t)
	}
	when := ack.At
	if when.IsZero() {
		when = time.Now()
	}
	before := make([]Trigger, len(list))
	for i, t := range list {
		before[i] = *t
		t.Status = "queued"
		if choice == "queued" {
			continue
		}
		t.Targets = remove(t.Targets, d.Key.Worker)
		if len(t.Targets) == 0 {
			if choice == "cancelled" {
				t.Status = "ignored"
			} else {
				t.Status, t.DeliveredAt = "delivered", when
			}
		}
	}
	delete(sp.st.workerDeliveries, d.Key.ID)
	sp.changed()
	if err := sp.flushLocked(); err != nil {
		for i, t := range list {
			*t = before[i]
		}
		sp.st.workerDeliveries[d.Key.ID] = d
		sp.uncertainWorkerLocked(d, "收据尚未保存，请检查磁盘后重新核对", true)
		return "uncertain"
	}
	if d.alerted || action == "received" || action == "cancel" || action == "retry" {
		msg := map[string]string{"received": "已确认收单", "queued": "已重新排队", "cancelled": "已撤销待核实记录"}[choice]
		sp.addEntryLocked("event", mainThread, d.Key.Worker+" "+msg+"（"+d.Key.ID+"）", d.Key.Worker, "info")
	}
	return choice
}

func (s *Server) resolveWorkerDelivery(w http.ResponseWriter, r *http.Request) {
	if !s.isHumanBrowserSession(r, "resolve-delivery") {
		writeJSON(w, 403, map[string]string{"error": "请在本机 Swag 页面核实投递"})
		return
	}
	var body struct {
		ID                 string `json:"id"`
		Action             string `json:"action"`
		ConfirmNotReceived bool   `json:"confirm_not_received"`
	}
	if !decode(w, r, &body) {
		return
	}
	switch body.Action {
	case "received", "cancel", "check", "retry":
	default:
		writeJSON(w, 400, map[string]string{"error": "无效的核对操作"})
		return
	}
	sp := s.sup
	sp.mu.Lock()
	d := sp.st.workerDeliveries[body.ID]
	if d == nil || d.busy || (body.Action == "retry" && (!body.ConfirmNotReceived || !d.checked || !sp.canRetryDeliveryLocked(d))) {
		sp.mu.Unlock()
		writeJSON(w, 409, map[string]string{"error": "投递已处理、尚在核对或会话已变化，请刷新后核对原终端"})
		return
	}
	d.busy = true
	sp.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	ack, err := sp.workerReceipt(ctx, d.Key, "")
	sp.mu.Lock()
	status := sp.applyWorkerReceiptLocked(d, ack, err, body.Action)
	sp.mu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": true, "status": status})
}
