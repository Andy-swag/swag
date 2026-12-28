package swag

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type receiptTransport struct{ http.Handler }

func (rt *receiptTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, r)
	return rec.Result(), nil
}

type receiptFixture struct {
	sp        *Super
	w         *Worker
	tr        *Trigger
	node      *Server
	transport *receiptTransport
	count     atomic.Int32
	reject    atomic.Bool
	sent      chan string
}

func workerReceiptFixture(t *testing.T, machine string, dropReply bool) *receiptFixture {
	t.Helper()
	t.Setenv("SWAG_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	sp, _, _ := newPendingTestEnv(t)
	h := newHerdr("", "test", sp.dir)
	w := &Worker{Name: "agent-1", Kind: "claude", Machine: machine, PaneID: join("w1:p1", machine), WorkspaceID: join("w1", machine), CreatedAt: time.Now().UTC(), Status: "idle", Session: "sess1", Thread: mainThread}
	sp.st.Workers[w.Name] = w
	tr := sp.Ingest("router", mainThread, routerName, "task", "", w.Name, "")
	f := &receiptFixture{sp: sp, w: w, tr: tr, node: sp.s, sent: make(chan string, 4)}
	h.local.conn.dial = func(context.Context) (net.Conn, error) {
		c, s := net.Pipe()
		go func() {
			defer s.Close()
			var req struct {
				ID, Method string
				Params     map[string]any
			}
			if json.NewDecoder(s).Decode(&req) != nil {
				return
			}
			result := map[string]any{}
			switch req.Method {
			case "agent.get":
				result["agent"] = map[string]any{"pane_id": "w1:p1", "workspace_id": "w1", "agent": "claude", "agent_status": "done", "name": "agent-1", "agent_session": map[string]any{"kind": "id", "value": "sess1"}}
			case "pane.get":
				result["pane"] = map[string]any{"pane_id": "w1:p1", "workspace_id": "w1"}
			case "pane.read":
				result["read"] = ReadResult{Text: "›"}
			case "pane.send_text":
				f.count.Add(1)
				f.sent <- req.Params["text"].(string)
			case "pane.send_keys":
				if dropReply {
					return
				}
			case "agent.prompt":
				if f.reject.Swap(false) {
					json.NewEncoder(s).Encode(map[string]any{"id": req.ID, "error": HerdrError{Code: "agent_blocked"}})
					return
				}
				f.count.Add(1)
				if req.Params["target"] != "w1:p1" {
					t.Error("prompt delivered to wrong pane")
				}
				f.sent <- req.Params["text"].(string)
				if dropReply {
					return
				}
			default:
				t.Errorf("unexpected herdr call: %s", req.Method)
				return
			}
			json.NewEncoder(s).Encode(map[string]any{"id": req.ID, "result": result})
		}()
		return c, nil
	}
	sp.s.herdr = h
	if machine != "" {
		f.node = &Server{node: true, nodeID: machine, home: t.TempDir(), herdr: h}
		f.transport = &receiptTransport{f.node.NodeRoutes()}
		sp.s.herdr = newHerdr("", "hub", sp.dir)
		sp.s.herdr.local.conn.dial = func(context.Context) (net.Conn, error) { t.Fatal("must not fall back to local herdr"); return nil, nil }
		sp.s.herdr.remote[machine] = &Machine{ID: machine, Online: true, client: &http.Client{Transport: f.transport}}
	}
	return f
}

func (f *receiptFixture) reload(t *testing.T) {
	t.Helper()
	state, err := loadState(f.sp.db, f.sp.dir)
	if err != nil {
		t.Fatal(err)
	}
	f.sp.st = state
	f.w = state.Workers[f.w.Name]
	f.tr = state.trigger(f.tr.ID)
	if f.tr == nil || f.w == nil {
		t.Fatal("lost delivery state after Hub restart")
	}
}

func (f *receiptFixture) stage(t *testing.T) (workerDeliveryKey, string) {
	t.Helper()
	list := []*Trigger{f.tr}
	prompt := formatDeliveryPrompt(f.w.Name, "", list, f.sp.st.Settings.ReplyChars)
	d, err := f.sp.beginWorkerDeliveryLocked(f.w, list, prompt)
	if err != nil {
		t.Fatal(err)
	}
	return d.Key, prompt
}

func (f *receiptFixture) resolve(t *testing.T, id, action string, confirmed bool, code int, want string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"id": id, "action": action, "confirm_not_received": confirmed})
	req := httptest.NewRequest("POST", "/api/super/deliveries/resolve", bytes.NewReader(b))
	req.AddCookie(&http.Cookie{Name: cookieName, Value: f.sp.s.token})
	req.Header.Set(peerUIActionHeader, "resolve-delivery")
	rec := httptest.NewRecorder()
	f.sp.s.resolveWorkerDelivery(rec, req)
	var response struct{ Status string }
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != code || response.Status != want {
		t.Fatalf("%s got %d %q, want %d %q", action, rec.Code, response.Status, code, want)
	}
}

func TestWorkerDeliveryCrashAfterTerminalAcceptance(t *testing.T) {
	for _, machine := range []string{"", "node-a"} {
		t.Run("machine-"+machine, func(t *testing.T) {
			f := workerReceiptFixture(t, machine, false)
			k, prompt := f.stage(t)
			ack, err := f.sp.workerReceipt(t.Context(), k, prompt)
			if err != nil || ack.Status != "received" || f.count.Load() != 1 {
				t.Fatalf("submit %q error %v", ack.Status, err)
			}
			if !strings.HasPrefix(<-f.sent, k.marker()) {
				t.Fatal("terminal missing delivery ID")
			}
			// Crash before the Hub records the result. Restart the node too.
			f.reload(t)
			if f.transport != nil {
				f.transport.Handler = (&Server{node: true, nodeID: machine, home: f.node.home, herdr: f.node.herdr}).NodeRoutes()
			}
			if f.tr.Status != "confirming" || f.tr.DeliveryID != k.ID || len(f.sp.pendingWorkerDeliveriesLocked()) != 1 {
				t.Fatal("pending delivery was not restored")
			}
			f.sp.deliver(t.Context(), f.w.Name, []*Trigger{f.tr})
			if replay, err := f.sp.workerReceipt(t.Context(), k, prompt); err != nil || replay != ack {
				t.Fatal("receipt not replayed")
			}
			f.sp.checkWorkerReceipts(t.Context())
			f.reload(t)
			if f.tr.Status != "delivered" || !f.tr.DeliveredAt.Equal(ack.At) || len(f.sp.st.workerDeliveries) != 0 || f.count.Load() != 1 {
				t.Fatal("Hub failed to reconcile exactly one submission")
			}
		})
	}
}

func TestWorkerDeliveryLostReplyNeedsExactUserTranscript(t *testing.T) {
	f := workerReceiptFixture(t, "node-a", true)
	f.sp.deliver(t.Context(), f.w.Name, []*Trigger{f.tr})
	if f.tr.Status != "confirming" || f.count.Load() != 1 {
		t.Fatal("lost herdr reply triggered a blind resend or marked success")
	}
	marked := <-f.sent
	f.reload(t)
	dir := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "p")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(dir, "sess1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	put := func(role, text string) {
		if err := json.NewEncoder(log).Encode(map[string]any{"type": role, "message": map[string]any{"role": role, "content": []any{map[string]any{"type": "text", "text": text}}}}); err != nil {
			t.Fatal(err)
		}
	}
	put("assistant", marked)
	put("user", marked+" modified")
	f.sp.checkWorkerReceipts(t.Context())
	if pending := f.sp.pendingWorkerDeliveriesLocked(); len(pending) != 1 || !pending[0].CanRetry || f.count.Load() != 1 {
		t.Fatal("wrong evidence accepted or recovery unavailable")
	}
	put("user", marked)
	f.resolve(t, f.tr.DeliveryID, "retry", true, 200, "received")
	if f.tr.Status != "delivered" || f.count.Load() != 1 {
		t.Fatal("retry ignored exact terminal evidence")
	}
}

func TestWorkerDeliveryCrashBeforeSubmitFencesLateRequest(t *testing.T) {
	f := workerReceiptFixture(t, "", false)
	k, prompt := f.stage(t)
	for range historyWindow {
		f.sp.st.Triggers = append(f.sp.st.Triggers, &Trigger{ID: f.sp.st.nextID("t"), Status: "delivered", At: time.Now()})
	}
	f.sp.changed()
	if err := f.sp.flushLocked(); err != nil || f.sp.st.trigger(f.tr.ID) == nil {
		t.Fatal("pending receipt was trimmed out of the working set")
	}
	f.reload(t)
	f.sp.checkWorkerReceipts(t.Context())
	if ack, err := f.sp.workerReceipt(t.Context(), k, prompt); err != nil || ack.Status != "uncertain" || f.count.Load() != 0 {
		t.Fatal("late request escaped receipt fence")
	}
	f.resolve(t, k.ID, "retry", false, 409, "")
	initial := f.w.CreatedAt
	f.w.CreatedAt = initial.Add(time.Second)
	f.resolve(t, k.ID, "retry", true, 409, "")
	f.w.CreatedAt = initial
	f.resolve(t, k.ID, "retry", true, 200, "queued")
	f.resolve(t, k.ID, "retry", true, 409, "")
	f.resolve(t, k.ID, "cancel", false, 409, "")
	f.reload(t)
	f.sp.deliver(t.Context(), f.w.Name, []*Trigger{f.tr})
	if f.tr.Status != "delivered" || f.tr.DeliveryID == k.ID || f.count.Load() != 1 {
		t.Fatal("confirmed recovery did not deliver once with a fresh ID")
	}
}

func TestWorkerDeliveryCannotTrustOldOrWrongNode(t *testing.T) {
	f := workerReceiptFixture(t, "node-a", false)
	actual := f.transport.Handler
	f.transport.Handler = http.NotFoundHandler()
	f.sp.deliver(t.Context(), f.w.Name, []*Trigger{f.tr})
	if pending := f.sp.pendingWorkerDeliveriesLocked(); len(pending) != 1 || pending[0].CanRetry || pending[0].Reason == "" {
		t.Fatal("old node incorrectly treated as capable")
	}
	id := f.tr.DeliveryID
	f.transport.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, workerReceipt{Status: "received", Binding: "wrong"})
	})
	f.resolve(t, id, "check", false, 200, "uncertain")
	f.transport.Handler = actual
	f.node.nodeID = "node-b"
	f.resolve(t, id, "check", false, 200, "uncertain")
	f.resolve(t, id, "retry", true, 409, "")
	if f.tr.Status != "confirming" || f.count.Load() != 0 {
		t.Fatal("unverified node used for delivery")
	}
}

func TestWorkerDeliveryFailedDatabaseCommits(t *testing.T) {
	f := workerReceiptFixture(t, "", false)
	exec := func(sql string) {
		t.Helper()
		if _, err := f.sp.db.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TRIGGER prevent_stage BEFORE INSERT ON triggers WHEN NEW.status='confirming' BEGIN SELECT RAISE(ABORT,'disk full'); END")
	f.sp.deliver(t.Context(), f.w.Name, []*Trigger{f.tr})
	if f.count.Load() != 0 || f.tr.Status != "queued" {
		t.Fatal("uncommitted batch was sent")
	}
	exec("DROP TRIGGER prevent_stage")
	exec("CREATE TRIGGER prevent_ack BEFORE UPDATE ON triggers WHEN NEW.status='delivered' BEGIN SELECT RAISE(ABORT,'disk full'); END")
	f.sp.deliver(t.Context(), f.w.Name, []*Trigger{f.tr})
	if f.count.Load() != 1 || f.tr.Status != "confirming" || len(f.sp.pendingWorkerDeliveriesLocked()) != 1 {
		t.Fatal("receipt not retained when final commit failed")
	}
	exec("DROP TRIGGER prevent_ack")
	f.reload(t)
	f.sp.checkWorkerReceipts(t.Context())
	if f.count.Load() != 1 || f.tr.Status != "delivered" {
		t.Fatal("failed receipt commit led to replay")
	}
}

func TestWorkerDeliveryPluginEnterReplyLost(t *testing.T) {
	f := workerReceiptFixture(t, "node-a", true)
	f.w.Kind = "plugin-test"
	f.sp.deliver(t.Context(), f.w.Name, []*Trigger{f.tr})
	f.reload(t)
	f.sp.checkWorkerReceipts(t.Context())
	if f.tr.Status != "confirming" || f.count.Load() != 1 {
		t.Fatal("ambiguous Enter after successful paste must not retry")
	}
	f.sp.mu.Lock()
	f.sp.scheduleHibernateLocked(f.w)
	timer := f.w.hibernateTimer
	timer.Stop()
	f.sp.hibernateIfCurrentLocked(f.w, timer)
	if f.w.Ended {
		t.Fatal("worker with unresolved delivery was closed")
	}
	f.resolve(t, f.tr.DeliveryID, "received", false, 200, "received")
	if f.tr.Status != "delivered" || f.count.Load() != 1 {
		t.Fatal("manual confirmation resubmitted input")
	}
}

func TestWorkerDeliveryPreInputRefusalIsSafeToRequeue(t *testing.T) {
	f := workerReceiptFixture(t, "", false)
	f.reject.Store(true)
	f.sp.deliver(t.Context(), f.w.Name, []*Trigger{f.tr})
	f.reload(t)
	if f.tr.Status != "queued" || f.count.Load() != 0 || len(f.sp.st.workerDeliveries) != 0 {
		t.Fatal("blocked worker stranded a rejected batch")
	}
	f.sp.deliver(t.Context(), f.w.Name, []*Trigger{f.tr})
	if f.tr.Status != "delivered" || f.count.Load() != 1 {
		t.Fatal("requeued task failed to resume")
	}
}
