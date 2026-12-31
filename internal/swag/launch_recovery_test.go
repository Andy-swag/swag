package swag

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func attachRouterPromptStub(sp *Super, pane string) {
	h := newHerdr("", "test", sp.dir)
	h.names[routerName] = pane
	h.local.conn.dial = func(context.Context) (net.Conn, error) {
		c, s := net.Pipe()
		go func() {
			defer s.Close()
			var req struct {
				ID     string
				Method string
			}
			if json.NewDecoder(s).Decode(&req) == nil && req.Method == "agent.prompt" {
				_ = json.NewEncoder(s).Encode(map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}()
		return c, nil
	}
	sp.s.herdr = h
}

func TestRouterRecoveryWaitsForActualDelivery(t *testing.T) {
	clearRouterLaunchError()
	t.Cleanup(clearRouterLaunchError)
	sp, db, _ := newPendingTestEnv(t)
	a := liveAgent{Pane: "w1:p1", Kind: "codex", Status: "unknown"}
	attachRouterPromptStub(sp, a.Pane)
	first := sp.Ingest("chat", mainThread, "you", "first", "", routerName, "e1")
	second := sp.Ingest("chat", mainThread, "you", "second", "", routerName, "e2")
	sp.routerFailedLocked(errors.New("first attempt"))
	sp.routerFailedLocked(errors.New("second attempt"))
	if len(sp.st.Entries) != 1 || !strings.Contains(sp.st.Entries[0].Text, "second attempt") || !sp.oldestRouterQueueLocked().Equal(first.At) {
		t.Fatal("consecutive launch failures should update one incident")
	}
	sp.routerLaunchAt = time.Now()
	sp.routerStartedLocked(a.Pane, a.Kind, &HerdrError{Code: "agent_not_ready"})
	sp.observeRouterLocked(a)
	if sp.routerPhaseLocked(a, first.At) != "started" || strings.Contains(sp.st.Entries[0].Text, "已就绪") {
		t.Fatalf("unready process reported ready: %+v", sp.st.Entries[0])
	}
	if err := sp.RestartRouter(t.Context()); err == nil {
		t.Fatal("a second restart was accepted while waiting for readiness")
	}
	a.Status, a.Ready = "idle", true
	sp.observeRouterLocked(a)
	if sp.routerPhaseLocked(a, first.At) != "ready" || sp.st.routerHealth.IssueID == "" || !sp.st.routerHealth.LastDeliveredAt.IsZero() {
		t.Fatal("readiness incorrectly closed the pending delivery incident")
	}
	sp.routerFresh = false
	sp.deliver(t.Context(), routerName, []*Trigger{first})
	if first.DeliveredAt.IsZero() || !sp.oldestRouterQueueLocked().Equal(second.At) || sp.st.routerHealth.IssueID == "" {
		t.Fatal("delivery of one batch must not clear the remaining queue")
	}
	sp.deliver(t.Context(), routerName, []*Trigger{second})
	st, err := loadState(db, sp.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Entries) != 1 || st.routerHealth.IssueID != "" || st.Entries[0].Tone != "info" || !st.routerHealth.LastDeliveredAt.Equal(second.DeliveredAt) || sp.routerPhaseLocked(a, sp.oldestRouterQueueLocked()) != "delivered" {
		t.Fatalf("recovery not persisted on successful delivery: %+v", st.routerHealth)
	}
}

func TestWorkerLaunchReconciliation(t *testing.T) {
	sp, db, _ := newPendingTestEnv(t)
	now := time.Now()
	create := func(name string) *Worker {
		w := &Worker{Name: name, Kind: "agy", Status: "starting", Task: "test assignment", Thread: mainThread, CreatedAt: now.Add(-time.Hour), launching: true}
		sp.st.Workers[name] = w
		return w
	}
	gone, live, legacy := create("gone"), create("live"), create("legacy")
	sp.ensureWorkerBriefLocked(gone, "swag")
	sp.ensureWorkerBriefLocked(live, "swag")
	sp.flush()
	st, err := loadState(db, sp.dir)
	if err != nil {
		t.Fatal(err)
	}
	sp.st = st
	gone, live, legacy = st.Workers[gone.Name], st.Workers[live.Name], st.Workers[legacy.Name]
	for i := 0; i < workerGoneMissThreshold; i++ {
		sp.reconcileWorkerStartLocked(gone, liveAgent{}, false, now)
	}
	if !gone.Ended || gone.Status != "failed" || st.trigger(gone.BriefID).Status != "ignored" {
		t.Fatalf("missing worker still occupying a slot or brief queued: %+v", gone)
	}
	st.Settings.EngineMaxConcurrent = map[string]int{"agy": 3}
	if err := sp.checkEngineConcurrencyLocked("agy"); err != nil {
		t.Fatal(err)
	}
	for _, w := range []*Worker{live, legacy} {
		a := liveAgent{Pane: w.Name + ":p1", Workspace: w.Name, Kind: "agy", Status: "idle", Ready: true}
		if !sp.reconcileWorkerStartLocked(w, a, true, now) || !sp.reconcileWorkerStartLocked(w, a, true, now) {
			t.Fatal("a live worker should take its assignment")
		}
		count := 0
		for _, tr := range st.Triggers {
			if tr.Status == "queued" && contains(tr.Targets, w.Name) {
				count++
			}
		}
		if count != 1 || w.WorkspaceID != a.Workspace || st.trigger(w.BriefID) == nil {
			t.Fatalf("expected one assignment to recovered worker, got %d", count)
		}
	}
}

func TestReusedWorkerNameIsolatesTranscriptAndHibernate(t *testing.T) {
	sp, _, _ := newPendingTestEnv(t)
	kind := "agy"
	cache := map[string]*transcript{}
	for _, pane := range []string{"old", "new"} {
		p := filepath.Join(sp.dir, pane, ".system_generated", "logs", "transcript.jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		claimed.Lock()
		claimed.m[p] = pane
		claimed.Unlock()
		t.Cleanup(func() { claimed.Lock(); delete(claimed.m, p); claimed.Unlock() })
		tr := sp.s.transcriptFor("agy-1", pane, agentDetail{Agent: &kind}, cache)
		if tr == nil || tr.path != p {
			t.Fatalf("stale transcript for %s: %+v", pane, tr)
		}
	}
	old := &Worker{Name: "agy-1", PaneID: "old", OneShot: true}
	replacement := &Worker{Name: "agy-1", PaneID: "new", Status: "working"}
	sp.st.Workers[old.Name] = old
	sp.mu.Lock()
	sp.scheduleHibernateLocked(old)
	timer := old.hibernateTimer
	timer.Stop()
	sp.st.Workers[old.Name] = replacement
	sp.hibernateIfCurrentLocked(old, timer)
	if replacement.Ended || replacement.Status != "working" || old.Ended {
		t.Fatal("stale callback affected a reused name")
	}
}

func TestExternalReferencesIsolateRouterTurn(t *testing.T) {
	sp, _, _ := newPendingTestEnv(t)
	attachRouterPromptStub(sp, "w1:p1")
	human := sp.Ingest("chat", mainThread, "you", "use the second option", "", routerName, "e1")
	flag := sp.Ingest("external:flag", mainThread, "external", "flag", "", routerName, "e2")
	ref := sp.Ingest("external:context", mainThread, "external", "context", "", routerName, "e3")
	sp.deliver(t.Context(), routerName, []*Trigger{flag, human, ref})
	sp.deliver(t.Context(), routerName, []*Trigger{flag, ref})
	if human.Status != "delivered" || flag.Status != "queued" || ref.Status != "queued" {
		t.Fatal("external context entered the human's turn")
	}
	sp.routerAskedAt = time.Time{}
	sp.deliver(t.Context(), routerName, []*Trigger{flag, ref})
	if flag.Status != "delivered" || ref.Status != "delivered" || sp.routerInstructionsGuard == nil {
		t.Fatal("external-only turn missing its guard")
	}
	next := sp.Ingest("chat", mainThread, "you", "next question", "", routerName, "e4")
	sp.deliver(t.Context(), routerName, []*Trigger{next})
	if next.Status != "queued" || sp.routerInstructionsGuard == nil {
		t.Fatal("a human follow-up disarmed a live external turn")
	}
	ref.Status = "queued"
	ref.Targets = []string{"subscriber"}
	if got := sp.deliveryBatchLocked("subscriber", []*Trigger{ref}); len(got) != 0 {
		t.Fatal("subscriber received an external context")
	}
	text := "[Reply to e24 · Swag]\nsecond option\n" + strings.Repeat("原文", 500) + "end"
	prompt := formatDeliveryPrompt(routerName, "", []*Trigger{{ID: "t3", Source: "chat", Text: text}}, 600)
	if !strings.Contains(prompt, "swag reply --re t3") || !strings.Contains(prompt, "原文end") {
		t.Fatal("reply lost its original context or tracking instructions")
	}
}

func TestStaleReclaimableStatus(t *testing.T) {
	for _, s := range []string{"done", "Done", "idle", "unknown", "exited", "stopped"} {
		if !isStaleReclaimableStatus(s) {
			t.Fatalf("expected %q to be reclaimable", s)
		}
	}
	for _, s := range []string{"working", "starting", "blocked", "running", ""} {
		if isStaleReclaimableStatus(s) {
			t.Fatalf("active status %q must never be reclaimed", s)
		}
	}
}
