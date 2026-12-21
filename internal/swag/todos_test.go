package swag

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInboxNeedSkipsRoutineFeishuReportsAndTracksRealAlerts(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	now := time.Now()
	sp := &Super{
		dir: tmp,
		st: &State{
			Triggers: []*Trigger{
				{ID: "t1", Source: "worker", From: "feishu-todo-1830", Text: "report from feishu-todo-1830: 新增 0 条", Status: "done", At: now.Add(-10 * time.Minute)},
				{ID: "t2", Source: "webhook:github", From: "github", Text: "PR #12 opened", Status: "done", Action: "candidate", At: now.Add(-5 * time.Minute)},
				{ID: "t3", Source: "worker", From: "worker-a", Text: "report from worker-a: waiting", Status: "queued", At: now.Add(-1 * time.Minute)},
			},
			Workers: map[string]*Worker{},
		},
	}

	reasons := sp.inboxNeedReasonsLocked(now)
	if len(reasons) != 1 || reasons["t2"] == "" {
		t.Fatalf("expected only candidate t2 in inbox needs (routine feishu worker reports belong in Todos/Processed), got %v", reasons)
	}
	if _, ok := reasons["t1"]; ok {
		t.Fatalf("routine feishu worker report t1 should not alert Inbox")
	}

	sp.st.Settings.Paused = true
	if pausedReasons := sp.inboxNeedReasonsLocked(now); len(pausedReasons) != 2 || pausedReasons["t3"] == "" {
		t.Fatalf("expected queued trigger t3 to surface when paused, got %v", pausedReasons)
	}
	sp.st.Settings.Paused = false

	if err := saveInboxAck(map[string]bool{"t2": true}); err != nil {
		t.Fatal(err)
	}
	if got := sp.inboxNeedReasonsLocked(now); len(got) != 0 {
		t.Fatalf("expected 0 after ack, got %v", got)
	}
}

func TestTodoOpenCountIncludesTasksAndTodos(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	sp := &Super{dir: tmp, st: &State{}}
	tasksDir := filepath.Join(sp.memDir(), "tasks")
	doneDir := filepath.Join(tasksDir, "done")
	if err := os.MkdirAll(doneDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(tasksDir, "active.md"), []byte("# Active\n"), 0o600)
	_ = os.WriteFile(filepath.Join(doneDir, "old.md"), []byte("# Old\n"), 0o600)
	_ = saveTodos([]TodoItem{
		{ID: "td-1", Title: "Open item", Status: "open"},
		{ID: "td-2", Title: "Done item", Status: "done"},
	})

	if got := sp.todoOpenCountLocked(time.Now()); got != 2 {
		t.Fatalf("expected 2 open todos (1 todo + 1 active task), got %d", got)
	}
}

func TestTodoBatchAndMessageRecall(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	sp := &Super{dir: tmp, st: &State{}, subs: map[chan struct{}]bool{}}
	s := &Server{sup: sp}

	_ = saveTodos([]TodoItem{
		{ID: "td-a", Title: "A", Status: "open"},
		{ID: "td-b", Title: "B", Status: "open"},
		{ID: "td-c", Title: "C", Status: "open"},
	})

	req := httptest.NewRequest("POST", "/api/super/todos/batch", bytes.NewReader([]byte(`{"ids":["td-a","td-b"],"action":"done"}`)))
	rec := httptest.NewRecorder()
	s.superTodoBatch(rec, req)
	if rec.Code != 200 {
		t.Fatalf("batch done failed: %d %s", rec.Code, rec.Body.String())
	}
	got := loadTodos()
	doneCount := 0
	for _, it := range got {
		if it.Status == "done" {
			doneCount++
		}
	}
	if doneCount != 2 {
		t.Fatalf("expected 2 done todos, got %d", doneCount)
	}

	req2 := httptest.NewRequest("POST", "/api/super/todos/batch", bytes.NewReader([]byte(`{"ids":["td-a","td-b"],"action":"delete"}`)))
	rec2 := httptest.NewRecorder()
	s.superTodoBatch(rec2, req2)
	if rec2.Code != 200 || len(loadTodos()) != 1 {
		t.Fatalf("batch delete failed: code=%d remaining=%d", rec2.Code, len(loadTodos()))
	}

	// Recall a queued user message: entry removed + queued trigger cancelled.
	sp.st.Entries = []*Entry{{ID: "e10", Role: "user", Thread: mainThread, Text: "misclicked", At: time.Now()}}
	sp.st.Triggers = []*Trigger{{ID: "t10", Source: "chat", Ref: "e10", Status: "queued", At: time.Now()}}
	req3 := httptest.NewRequest("POST", "/api/super/recall", bytes.NewReader([]byte(`{"id":"e10"}`)))
	rec3 := httptest.NewRecorder()
	s.superRecall(rec3, req3)
	if rec3.Code != 200 {
		t.Fatalf("recall failed: %d %s", rec3.Code, rec3.Body.String())
	}
	var res map[string]any
	_ = json.Unmarshal(rec3.Body.Bytes(), &res)
	if res["cancelled_queued"] != true || len(sp.st.Entries) != 0 || sp.st.Triggers[0].Status != "ignored" {
		t.Fatalf("unexpected recall state: res=%v entries=%d trig=%+v", res, len(sp.st.Entries), sp.st.Triggers[0])
	}
}

func TestDreamJournalParsesScriptsAndSummary(t *testing.T) {
	p := filepath.Join(t.TempDir(), "2026-11-25-0400.md")
	content := "# Dream\n更新了避坑记录并清理了 2 条过时主机信息。\n可做成 skill：日志自动归因\n可固化脚本/流水线：夜间巡检脚本（scripts/night-check.sh）\n- 详情\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := dreamSummary(p); got != "更新了避坑记录并清理了 2 条过时主机信息。" {
		t.Fatalf("unexpected summary: %q", got)
	}
	if got := dreamLine(p, dreamScriptsPrefix); got != "夜间巡检脚本（scripts/night-check.sh）" {
		t.Fatalf("unexpected scripts line: %q", got)
	}
}

func TestDreamFailureBackoffPreventsAlertStorm(t *testing.T) {
	dreamRecordSuccess()
	t.Cleanup(dreamRecordSuccess)

	base := time.Date(2026, 11, 25, 4, 0, 0, 0, time.Local)
	if !dreamCanTry(base) {
		t.Fatalf("expected dreamCanTry true initially")
	}
	sup1, give1 := dreamRecordFailure(base, true)
	if sup1 || give1 {
		t.Fatalf("1st failure should alert once and retry later, got suppress=%v giveUp=%v", sup1, give1)
	}
	if dreamCanTry(base.Add(5 * time.Minute)) {
		t.Fatalf("expected cooldown to block retry 5m after 1st failure")
	}
	if !dreamCanTry(base.Add(16 * time.Minute)) {
		t.Fatalf("expected retry allowed after 15m cooldown")
	}
	sup2, give2 := dreamRecordFailure(base.Add(16*time.Minute), true)
	if !sup2 || give2 {
		t.Fatalf("2nd failure should suppress repeat alert and back off, got suppress=%v giveUp=%v", sup2, give2)
	}
	sup3, give3 := dreamRecordFailure(base.Add(70*time.Minute), true)
	if !sup3 || !give3 {
		t.Fatalf("3rd failure should suppress alert and give up tonight, got suppress=%v giveUp=%v", sup3, give3)
	}
}

func TestDreamProposalsAutoCreateTodos(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	n := addDreamProposalTodos(
		"2026-11-25-1041",
		"SQL 巡检",
		"deploy-flow（启动后立即通知、补状态核验）、harness（真卡预检）",
		"单卡预检（scripts/bench.sh）；镜像状态核对（scripts/check.sh）",
		"项目 Wiki（补最新架构图）",
	)
	if n != 6 {
		t.Fatalf("expected 6 proposal todos, got %d", n)
	}
	// Running again deduplicates by source + title.
	addDreamProposalTodos("2026-11-25-1041", "SQL 巡检", "deploy-flow（启动后立即通知）", "", "")
	got := loadTodos()
	if len(got) != 6 {
		t.Fatalf("expected 6 deduplicated todos, got %d: %+v", len(got), got)
	}
	wantTitles := map[string]bool{
		"沉淀 Skill：SQL 巡检":     true,
		"改进 Skill：deploy-flow": true,
		"改进 Skill：harness":     true,
		"固化脚本/流水线：单卡预检":        true,
		"固化脚本/流水线：镜像状态核对":      true,
		"更新文档/Wiki：项目 Wiki":    true,
	}
	for _, it := range got {
		if it.Source != "agent" || !wantTitles[it.Title] {
			t.Fatalf("unexpected todo item: %+v", it)
		}
	}
}

func TestNodeRouterMemDirPrefersDreamWork(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	if got := nodeRouterMemDir(); got != filepath.Join(tmp, "router", "memory") {
		t.Fatalf("expected fallback to router/memory, got %s", got)
	}
	dw := filepath.Join(tmp, dreamWorkSubdir, "memory")
	if err := os.MkdirAll(dw, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := nodeRouterMemDir(); got != dw {
		t.Fatalf("expected dream-work/memory when present, got %s", got)
	}
}

func TestTodoDispatchedLifecycleAndNoDoubleCount(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	sp := &Super{dir: tmp, st: &State{}, subs: map[chan struct{}]bool{}}
	s := &Server{sup: sp}

	_ = saveTodos([]TodoItem{
		{ID: "td-1", Title: "固化脚本/流水线：预检", Source: "agent", Status: "open"},
		{ID: "td-2", Title: "改进 Skill：deploy-flow", Source: "agent", Status: "open"},
	})
	if got := sp.todoOpenCountLocked(time.Now()); got != 2 {
		t.Fatalf("expected 2 open initially, got %d", got)
	}

	// Dispatch td-1: leaves open count, sets DispatchedAt, and no longer double-counts with live task.
	req := httptest.NewRequest("POST", "/api/super/todos/batch", bytes.NewReader([]byte(`{"ids":["td-1"],"action":"dispatched"}`)))
	rec := httptest.NewRecorder()
	s.superTodoBatch(rec, req)
	if rec.Code != 200 {
		t.Fatalf("batch dispatched failed: %d %s", rec.Code, rec.Body.String())
	}
	if got := sp.todoOpenCountLocked(time.Now()); got != 1 {
		t.Fatalf("expected 1 open after dispatching td-1, got %d", got)
	}
	list := loadTodos()
	if list[0].Status != "dispatched" || list[0].DispatchedAt.IsZero() {
		t.Fatalf("expected td-1 dispatched with timestamp, got %+v", list[0])
	}

	// Upserting same proposal title again must not create a duplicate open todo while dispatched.
	upsertTodoInternal("固化脚本/流水线：预检", "updated note", "agent", "medium", "", "")
	if got := loadTodos(); len(got) != 2 || got[0].Status != "dispatched" {
		t.Fatalf("expected dispatched todo to stay deduplicated, got %+v", got)
	}

	// Swag finishing closes it via POST /api/super/todos/{id} status=done.
	reqDone := httptest.NewRequest("POST", "/api/super/todos/td-1", bytes.NewReader([]byte(`{"status":"done"}`)))
	reqDone.SetPathValue("id", "td-1")
	recDone := httptest.NewRecorder()
	s.superTodoAction(recDone, reqDone)
	if recDone.Code != 200 {
		t.Fatalf("todo done failed: %d %s", recDone.Code, recDone.Body.String())
	}
	if got := loadTodos()[0].Status; got != "done" {
		t.Fatalf("expected td-1 done, got %q", got)
	}
}

func TestTodoPartialUpdateAppendAndCloseNote(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	sp := &Super{dir: tmp, st: &State{}, subs: map[chan struct{}]bool{}}
	s := &Server{sup: sp}

	_ = saveTodos([]TodoItem{
		{ID: "td-u1", Title: "测算 1/8 可交付 Token", Detail: "要做什么：测算并同步", Source: "feishu", Status: "open", Priority: "high"},
	})

	req := httptest.NewRequest("POST", "/api/super/todos/td-u1", bytes.NewReader([]byte(`{"append":"测算草稿已出，待审阅","due":"2026-12-19"}`)))
	req.SetPathValue("id", "td-u1")
	rec := httptest.NewRecorder()
	s.superTodoAction(rec, req)
	if rec.Code != 200 {
		t.Fatalf("partial update failed: %d %s", rec.Code, rec.Body.String())
	}
	got := loadTodos()[0]
	if got.Status != "open" || got.Source != "feishu" || got.Due != "2026-12-19" {
		t.Fatalf("partial update clobbered fields: %+v", got)
	}
	if !strings.Contains(got.Detail, "要做什么：测算并同步") || !strings.Contains(got.Detail, "进展（") || !strings.Contains(got.Detail, "测算草稿已出，待审阅") {
		t.Fatalf("expected appended progress note preserving detail, got %q", got.Detail)
	}

	// Re-appending identical note stays idempotent.
	reqDup := httptest.NewRequest("POST", "/api/super/todos/td-u1", bytes.NewReader([]byte(`{"append":"测算草稿已出，待审阅"}`)))
	reqDup.SetPathValue("id", "td-u1")
	recDup := httptest.NewRecorder()
	s.superTodoAction(recDup, reqDup)
	if strings.Count(loadTodos()[0].Detail, "测算草稿已出，待审阅") != 1 {
		t.Fatalf("expected idempotent append, got %q", loadTodos()[0].Detail)
	}

	// Closing with note records audit trail and transitions status to done.
	reqDone := httptest.NewRequest("POST", "/api/super/todos/td-u1", bytes.NewReader([]byte(`{"status":"done","note":"已发群确认"}`)))
	reqDone.SetPathValue("id", "td-u1")
	recDone := httptest.NewRecorder()
	s.superTodoAction(recDone, reqDone)
	if recDone.Code != 200 {
		t.Fatalf("close with note failed: %d %s", recDone.Code, recDone.Body.String())
	}
	closed := loadTodos()[0]
	if closed.Status != "done" || !strings.Contains(closed.Detail, "完结（") || !strings.Contains(closed.Detail, "已发群确认") {
		t.Fatalf("expected done with closing note, got %+v", closed)
	}

	// Empty action body preserves toggle behavior (done -> open).
	reqToggle := httptest.NewRequest("POST", "/api/super/todos/td-u1", bytes.NewReader([]byte(`{}`)))
	reqToggle.SetPathValue("id", "td-u1")
	recToggle := httptest.NewRecorder()
	s.superTodoAction(recToggle, reqToggle)
	if loadTodos()[0].Status != "open" {
		t.Fatalf("expected empty body toggle done->open, got %q", loadTodos()[0].Status)
	}

	// CLI flag order flexibility: ID before or after flags.
	id1, body1, err := parseTodoStatusArgs("done", []string{"td-u1", "--note", "已上线"})
	if err != nil || id1 != "td-u1" || body1["status"] != "done" || body1["note"] != "已上线" {
		t.Fatalf("unexpected parseTodoStatusArgs(id first): id=%q body=%v err=%v", id1, body1, err)
	}
	id2, body2, err := parseTodoUpdateArgs([]string{"td-u1", "--append", "新进展", "--priority", "medium"})
	if err != nil || id2 != "td-u1" || body2["append"] != "新进展" || body2["priority"] != "medium" {
		t.Fatalf("unexpected parseTodoUpdateArgs: id=%q body=%v err=%v", id2, body2, err)
	}

	// Dream input formatter includes open/dispatched items and skips done items.
	dreamText := formatActiveTodosForDream([]TodoItem{
		{ID: "td-open", Title: "Open item", Source: "feishu", Status: "open", Priority: "high", Due: "2026-12-18", Detail: "line1\nline2"},
		{ID: "td-disp", Title: "Dispatched item", Source: "agent", Status: "dispatched"},
		{ID: "td-done", Title: "Done item", Source: "feishu", Status: "done"},
	})
	if !strings.Contains(dreamText, "td-open") || !strings.Contains(dreamText, "td-disp") || strings.Contains(dreamText, "td-done") {
		t.Fatalf("unexpected formatActiveTodosForDream output:\n%s", dreamText)
	}
}

func TestIdleWorkerReaperSafetyAndManualReap(t *testing.T) {
	now := time.Now()
	sp := &Super{
		subs: map[chan struct{}]bool{},
		st: &State{
			Workers: map[string]*Worker{
				"old-done":   {Name: "old-done", Status: "done", Thread: mainThread, IdleSince: now.Add(-75 * time.Minute)},
				"fresh-done": {Name: "fresh-done", Status: "done", Thread: mainThread, IdleSince: now.Add(-15 * time.Minute)},
				"busy":       {Name: "busy", Status: "working", Thread: mainThread, CreatedAt: now.Add(-2 * time.Hour)},
				"blocked":    {Name: "blocked", Status: "blocked", Thread: mainThread, IdleSince: now.Add(-2 * time.Hour)},
				"subbed":     {Name: "subbed", Status: "done", Thread: "gh:pr#1", IdleSince: now.Add(-2 * time.Hour)},
				"queued":     {Name: "queued", Status: "done", Thread: mainThread, IdleSince: now.Add(-2 * time.Hour)},
				"timed":      {Name: "timed", Status: "done", Thread: mainThread, IdleSince: now.Add(-2 * time.Hour)},
			},
			Threads: map[string]*Thread{
				"gh:pr#1": {ID: "gh:pr#1", Subscribers: []string{"subbed"}},
			},
			Triggers: []*Trigger{
				{ID: "t1", Status: "queued", Targets: []string{"queued"}},
			},
			Timers: []*Timer{
				{ID: "m1", Enabled: true, Target: "timed"},
			},
		},
	}

	autoReaped := sp.reapIdleWorkers(t.Context(), now, idleWorkerReapAfter, "自动归档")
	if len(autoReaped) != 1 || autoReaped[0] != "old-done" {
		t.Fatalf("expected only old-done auto-reaped, got %v", autoReaped)
	}
	if !sp.st.Workers["old-done"].Ended || sp.st.Workers["old-done"].Status != "gone" {
		t.Fatalf("expected old-done marked ended/gone, got %+v", sp.st.Workers["old-done"])
	}
	if sp.st.Workers["fresh-done"].Ended {
		t.Fatalf("fresh-done should not be auto-reaped before 60m")
	}

	// Manual reap endpoint immediately archives fresh-done while protecting busy/blocked/subbed/queued/timed.
	s := &Server{sup: sp}
	req := httptest.NewRequest("POST", "/api/super/workers/reap", bytes.NewReader([]byte(`{}`)))
	rec := httptest.NewRecorder()
	s.superWorkersReap(rec, req)
	if rec.Code != 200 {
		t.Fatalf("manual reap failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK     bool     `json:"ok"`
		Reaped []string `json:"reaped"`
		Count  int      `json:"count"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if !resp.OK || resp.Count != 1 || len(resp.Reaped) != 1 || resp.Reaped[0] != "fresh-done" {
		t.Fatalf("expected manual reap to archive only fresh-done, got %+v", resp)
	}
	for _, keep := range []string{"busy", "blocked", "subbed", "queued", "timed"} {
		if sp.st.Workers[keep].Ended {
			t.Fatalf("protected worker %s must not be reaped", keep)
		}
	}
}

func TestCodexUsagePerTurnModelAndWindowAttribution(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rollout-multi.jsonl")
	day1 := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	lines := []string{
		`{"timestamp":"` + day1.Format(time.RFC3339) + `","type":"turn_context","payload":{"model":"gpt-6.1-sol"}}`,
		`{"timestamp":"` + day1.Add(time.Minute).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":900,"cached_input_tokens":100,"output_tokens":100,"total_tokens":1000}}}}`,
		`{"timestamp":"` + day1.Add(2*time.Minute).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":900,"cached_input_tokens":100,"output_tokens":100,"total_tokens":1000}}}}`,
		`{"timestamp":"` + day2.Format(time.RFC3339) + `","type":"turn_context","payload":{"model":"gpt-6.2-sol"}}`,
		`{"timestamp":"` + day2.Add(time.Minute).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1150,"cached_input_tokens":200,"output_tokens":150,"total_tokens":1300}}}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 1-day window ending on day2 must ONLY include day2's 300 delta under gpt-6.2-sol.
	got1d := scanCodexRolloutBuckets(p, day2.Add(-time.Hour), "2026-11-25")
	if len(got1d) != 1 || got1d[0].model != "gpt-6.2-sol" || got1d[0].tok.Total != 300 || got1d[0].tok.Input != 250 || got1d[0].tok.Output != 50 {
		t.Fatalf("unexpected 1d buckets: %+v", got1d)
	}
	// Full history splits cleanly across both models without double counting duplicate heartbeat.
	gotAll := scanCodexRolloutBuckets(p, time.Time{}, "2026-11-25")
	if len(gotAll) != 2 || gotAll[0].model != "gpt-6.1-sol" || gotAll[0].tok.Total != 1000 || gotAll[1].model != "gpt-6.2-sol" || gotAll[1].tok.Total != 300 {
		t.Fatalf("unexpected full buckets: %+v", gotAll)
	}
}

func TestCodexUsageForkedSessionBaselineAndWindow(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rollout-forked.jsonl")
	day := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	lines := []string{
		`{"timestamp":"` + day.Format(time.RFC3339) + `","type":"turn_context","payload":{"model":"gpt-6.1-sol"}}`,
		`{"timestamp":"` + day.Add(time.Minute).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1500300000,"cached_input_tokens":1480200000,"output_tokens":3800500,"total_tokens":1504100500},"last_token_usage":{"input_tokens":300000,"cached_input_tokens":200000,"output_tokens":500,"total_tokens":300500}}}}`,
		`{"timestamp":"` + day.Add(2*time.Minute).Format(time.RFC3339) + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1500700000,"cached_input_tokens":1480500000,"output_tokens":3801500,"total_tokens":1504501500},"last_token_usage":{"input_tokens":400000,"cached_input_tokens":300000,"output_tokens":1000,"total_tokens":401000}}}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := scanCodexRolloutBuckets(p, time.Time{}, "2026-12-01")
	if len(got) != 1 || got[0].tok.Total != 701500 || got[0].tok.Input != 700000 || got[0].tok.Cached != 500000 || got[0].tok.Output != 1500 {
		t.Fatalf("forked session baseline leaked into usage: %+v", got)
	}

	now := time.Date(2026, 12, 4, 0, 15, 0, 0, time.Local)
	start := usageWindowStart(now, 7)
	if start.Format("2006-01-02") != "2026-11-28" || start.Hour() != 0 || start.Minute() != 0 {
		t.Fatalf("expected 7 calendar days starting 2026-11-28 00:00, got %s", start.Format(time.RFC3339))
	}
}

func TestDreamFailureStreakResetsNextDay(t *testing.T) {
	dreamRecordSuccess()
	t.Cleanup(dreamRecordSuccess)

	night1 := time.Date(2026, 11, 25, 4, 0, 0, 0, time.Local)
	dreamRecordFailure(night1, true)
	dreamRecordFailure(night1.Add(20*time.Minute), true)
	_, give1 := dreamRecordFailure(night1.Add(70*time.Minute), true)
	if !give1 {
		t.Fatalf("expected giveUp on 3rd failure of night1")
	}

	night2 := night1.Add(24 * time.Hour)
	sup2, give2 := dreamRecordFailure(night2, true)
	if sup2 || give2 {
		t.Fatalf("expected fresh streak on night2 1st failure, got suppress=%v giveUp=%v", sup2, give2)
	}
}

func TestPoolLastProviderCooldownEnablesNativeFallback(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":"rate_limited"}`))
	}))
	defer srv.Close()

	cfg := PoolConfig{
		Providers: []PoolProvider{{ID: "sole", BaseURL: srv.URL, Enabled: true, Priority: 10, CooldownSec: 180}},
		Tiers:     []ModelTier{{ID: "tier-fast", Providers: []string{"sole"}}},
	}
	if err := savePoolConfig(cfg); err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader([]byte(`{"model":"tier-fast","input":"hi"}`)))
	rec := httptest.NewRecorder()
	s.proxyPoolRequest(rec, req, "/responses")
	if rec.Code != 429 {
		t.Fatalf("expected 429 from exhausted pool, got %d: %s", rec.Code, rec.Body.String())
	}
	if poolHasReadyProvider(cfg, "tier-fast") {
		t.Fatalf("expected sole 429 provider to enter cooldown so native fallback can trigger")
	}
}

func TestSuperSayDeduplicatesRapidDoubleSubmit(t *testing.T) {
	sp := &Super{subs: map[chan struct{}]bool{}, st: &State{Threads: map[string]*Thread{}}}
	s := &Server{sup: sp}

	body := []byte(`{"text":"每周四晚上复盘本周所有工作"}`)
	req1 := httptest.NewRequest("POST", "/api/super/say", bytes.NewReader(body))
	rec1 := httptest.NewRecorder()
	s.superSay(rec1, req1)
	if rec1.Code != 200 {
		t.Fatalf("first say failed: %d %s", rec1.Code, rec1.Body.String())
	}

	req2 := httptest.NewRequest("POST", "/api/super/say", bytes.NewReader(body))
	rec2 := httptest.NewRecorder()
	s.superSay(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("second say failed: %d %s", rec2.Code, rec2.Body.String())
	}
	if len(sp.st.Entries) != 1 || len(sp.st.Triggers) != 1 {
		t.Fatalf("expected rapid double-submit deduplicated to 1 entry & 1 trigger, got entries=%d triggers=%d", len(sp.st.Entries), len(sp.st.Triggers))
	}
	if !strings.Contains(rec2.Body.String(), `"deduped":true`) {
		t.Fatalf("expected deduped response on 2nd submit, got %s", rec2.Body.String())
	}
}

func TestCollectDeliverablesListsDoneTasksAndIgnoresExternalInputLinks(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	sp := &Super{
		dir: tmp,
		st: &State{
			Entries: []*Entry{
				{ID: "e1", Role: "swag", At: time.Now(), Text: "已完成交付：[模型推理接入复盘](https://example.feishu.cn/docx/DocABC123?from=chat)，参考外部 wiki https://example.feishu.cn/wiki/ExternalRef999"},
				{ID: "e2", Role: "swag", At: time.Now().Add(time.Minute), Text: "复盘文档：https://example.feishu.cn/docx/DocABC123"},
			},
		},
	}
	doneDir := filepath.Join(sp.memDir(), "tasks", "done")
	if err := os.MkdirAll(doneDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Two finished tasks sharing ONE review doc URL -> merged into 1 card with both slugs in RelatedTasks.
	_ = os.WriteFile(filepath.Join(doneDir, "bench.md"), []byte("# GPU 单卡预检（进行中）\n- 已完成全部回归\n- 复盘文档：[GPU 单卡预检复盘](https://example.feishu.cn/docx/DocBench777)\n"), 0o600)
	_ = os.WriteFile(filepath.Join(doneDir, "bench-fix.md"), []byte("# GPU 预检补丁\n- 补齐校验脚本\n- 复盘文档：[GPU 单卡预检复盘](https://example.feishu.cn/docx/DocBench777)\n"), 0o600)
	// Finished task with ONLY an external input reference doc -> must surface as missing review doc (HasDoc=false, URL="").
	_ = os.WriteFile(filepath.Join(doneDir, "config-update.md"), []byte("# 模型配置更新\n- 目标：依照飞书文档 https://example.feishu.cn/docx/ExternalInput111 更新配置\n- 已完成配置回读验收。\n"), 0o600)
	// Weekly rollup index note -> surfaces first as 周总复盘.
	notesDir := filepath.Join(sp.memDir(), "notes")
	if err := os.MkdirAll(notesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(notesDir, "weekly-reviews.md"), []byte("# 周总复盘归档\n- 周总复盘：[本周工作总复盘](https://example.feishu.cn/docx/Weekly001)\n"), 0o600)
	// Routine scheduled scan task -> must be skipped.
	_ = os.WriteFile(filepath.Join(doneDir, "feishu-todo-1126-am.md"), []byte("# 早间盘点\n- 无新增\n"), 0o600)

	got := sp.collectDeliverables()
	if len(got) != 4 {
		t.Fatalf("expected 4 items (1 weekly rollup + 1 merged linked task + 1 missing-doc task + 1 standalone chat review doc), got %d: %+v", len(got), got)
	}
	if got[0].DocType != "周总复盘" || got[0].URL != "https://example.feishu.cn/docx/Weekly001" {
		t.Fatalf("expected weekly rollup ranked first, got %+v", got[0])
	}
	byKey := map[string]DeliverableItem{}
	for _, d := range got {
		k := d.URL
		if k == "" {
			k = d.TaskFile
		}
		byKey[k] = d
	}
	if d := byKey["https://example.feishu.cn/docx/DocBench777"]; !d.HasDoc || len(d.RelatedTasks) != 2 {
		t.Fatalf("expected bench + bench-fix merged into 1 card with 2 related tasks, got %+v", d)
	}
	if d := byKey["tasks/done/config-update.md"]; d.HasDoc || d.URL != "" || d.Scope != "missing" || d.Summary != "已完成配置回读验收。" {
		t.Fatalf("expected config-update to ignore external input doc and surface as missing review doc, got %+v", d)
	}
	if d := byKey["https://example.feishu.cn/docx/DocABC123"]; !d.HasDoc || d.Title != "模型推理接入复盘" {
		t.Fatalf("unexpected standalone chat review doc: %+v", d)
	}
	for _, d := range got {
		if strings.Contains(d.URL, "ExternalRef999") || strings.Contains(d.URL, "ExternalInput111") {
			t.Fatalf("external reference doc leaked into deliverables: %+v", d)
		}
	}

	// Mark config-update as rolled into weekly review via API and verify explicit ISO week is frozen.
	srv := &Server{sup: sp}
	req := httptest.NewRequest("POST", "/api/super/deliverables/scope", bytes.NewReader([]byte(`{"task_file":"tasks/done/config-update.md","scope":"weekly"}`)))
	rec := httptest.NewRecorder()
	srv.superDeliverableScope(rec, req)
	if rec.Code != 200 {
		t.Fatalf("scope update failed: %d %s", rec.Code, rec.Body.String())
	}
	after := sp.collectDeliverables()
	foundWeekly := false
	for _, d := range after {
		if d.TaskFile == "tasks/done/config-update.md" && d.Scope == "weekly" && d.DocType == "已归入周复盘" && d.Week != "" {
			foundWeekly = true
		}
	}
	if !foundWeekly {
		t.Fatalf("expected config-update to transition to weekly scope with week key, got %+v", after)
	}
}

func TestCollectDeliverablesMultiWeekNoPinningCollisionAndPrimarySummary(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	sp := &Super{dir: tmp, st: &State{}}
	doneDir := filepath.Join(sp.memDir(), "tasks", "done")
	notesDir := filepath.Join(sp.memDir(), "notes")
	if err := os.MkdirAll(doneDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(notesDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Single weekly-reviews.md holding BOTH W48 and W49 summaries (same file mtime).
	weeklyMD := strings.Join([]string{
		"# 周工作总复盘归档",
		"- 周总复盘：[本周工作总复盘（2026-11-24 至 11-26）](https://example.feishu.cn/docx/Weekly48)",
		"- 周总复盘：[本周工作总复盘（2026-12-01 至 12-03）](https://example.feishu.cn/docx/Weekly49)",
	}, "\n") + "\n"
	_ = os.WriteFile(filepath.Join(notesDir, "weekly-reviews.md"), []byte(weeklyMD), 0o600)

	// W49 special doc.
	_ = os.WriteFile(filepath.Join(doneDir, "w49-release.md"), []byte("# 新版本发布\n- 2026-12-02 完成上线\n- 复盘文档：[W49 发布复盘](https://example.feishu.cn/docx/Spec49)\n"), 0o600)
	// W48 merged pair: short alphabetically-first sub-task + longer main task sharing one URL.
	_ = os.WriteFile(filepath.Join(doneDir, "a-sub-debug.md"), []byte("# 子排障\n- 2026-11-25 子排障结束\n- 复盘文档：[W48 主项目复盘](https://example.feishu.cn/docx/Spec48)\n"), 0o600)
	_ = os.WriteFile(filepath.Join(doneDir, "z-main-project.md"), []byte("# 核心主项目\n- 2026-11-26 经过完整三阶段验证与压测，全链路 100% 回归通过并完成正式上线。\n- 复盘文档：[W48 主项目复盘](https://example.feishu.cn/docx/Spec48)\n"), 0o600)

	got := sp.collectDeliverables()
	if len(got) != 4 {
		t.Fatalf("expected 4 items across W49 & W48, got %d: %+v", len(got), got)
	}
	wantURLs := []string{
		"https://example.feishu.cn/docx/Weekly49",
		"https://example.feishu.cn/docx/Spec49",
		"https://example.feishu.cn/docx/Weekly48",
		"https://example.feishu.cn/docx/Spec48",
	}
	for i, u := range wantURLs {
		if got[i].URL != u {
			t.Fatalf("order[%d] mismatch: want %s, got %s (week=%s type=%s)", i, u, got[i].URL, got[i].Week, got[i].DocType)
		}
	}
	if got[0].Week != "2026-W49" || got[2].Week != "2026-W48" {
		t.Fatalf("expected distinct ISO weeks parsed from single weekly-reviews.md, got %s and %s", got[0].Week, got[2].Week)
	}
	// Primary task file & summary must come from longer z-main-project.md, not a-sub-debug.md.
	if got[3].TaskFile != "tasks/done/z-main-project.md" || !strings.Contains(got[3].Summary, "全链路 100% 回归通过") || len(got[3].RelatedTasks) != 2 {
		t.Fatalf("expected longer primary task to win merged summary/file, got %+v", got[3])
	}
}

func TestWatchdogCatchesEmptyPromiseRefusalAndOrphanTasks(t *testing.T) {
	resetWatchdogState()
	t.Cleanup(resetWatchdogState)

	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	sp := &Super{
		dir:  tmp,
		subs: map[chan struct{}]bool{},
		st: &State{
			Workers: map[string]*Worker{},
			Threads: map[string]*Thread{},
		},
	}
	tasksDir := filepath.Join(sp.memDir(), "tasks")
	if err := os.MkdirAll(tasksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	staleFile := filepath.Join(tasksDir, "quota-audit.md")
	waitFile := filepath.Join(tasksDir, "approval-wait.md")
	_ = os.WriteFile(staleFile, []byte("# 配额核验\n- 第一阶段已读回，仍待核剩余配额。\n"), 0o600)
	_ = os.WriteFile(waitFile, []byte("# 生产审批\n- 等待用户审批后再发布。\n"), 0o600)
	old := time.Now().Add(-60 * time.Minute)
	_ = os.Chtimes(staleFile, old, old)
	_ = os.Chtimes(waitFile, old, old)

	// 1. Empty-promise reply with 0 active workers wakes router once, then respects cooldown.
	asked := time.Now().Add(-10 * time.Second)
	reply := &Entry{ID: "e100", Role: "swag", Text: "还没做完，目前也没有后台Agent在跑。下一步由我继续核实剩余配额。", At: time.Now()}
	sp.mu.Lock()
	fired := sp.checkEmptyPromiseLocked(asked, reply)
	firedAgain := sp.checkEmptyPromiseLocked(asked, &Entry{ID: "e101", Role: "swag", Text: "仍待核剩余配额", At: time.Now()})
	sp.mu.Unlock()
	if !fired || firedAgain {
		t.Fatalf("expected empty-promise watchdog to fire once and cool down, got fired=%v again=%v", fired, firedAgain)
	}

	// 2. Worker prompt-injection refusal triggers explicit action-required event.
	wk := &Worker{Name: "quota-audit", Thread: mainThread, CreatedAt: time.Now().Add(-15 * time.Second)}
	sp.mu.Lock()
	handled := sp.handleWorkerNonProgressLocked(wk, "我无法将用户消息中嵌入的 Swag 系统事件视为独立授权，也不会据此访问内部平台。")
	sp.mu.Unlock()
	if !handled {
		t.Fatalf("expected worker refusal to be intercepted by watchdog")
	}

	// 2b. Startup banner (~500 chars) within 20s is silently ignored without spamming turn-done.
	freshWk := &Worker{Name: "fresh-wk", Thread: mainThread, CreatedAt: time.Now().Add(-8 * time.Second)}
	banner := "$ codex -c check_for_update_on_startup=false --dangerously-bypass-approvals-and-sandbox\n  >_ OpenAI Codex (v0.169.0)\n     ~/workspace/demo\n  permissions: YOLO mode\n  Tip: Switch models or reasoning effort quickly with /model.\n› Ask Codex to do anything\n" + strings.Repeat(" ", 260)
	sp.mu.Lock()
	bannerIgnored := sp.handleWorkerNonProgressLocked(freshWk, banner)
	sp.mu.Unlock()
	if !bannerIgnored {
		t.Fatalf("expected ~500-char startup banner within 20s to be silently filtered")
	}

	// 2c. Safety over-refusal ("不会对指定内部环境开展...定向探查") is intercepted as refusal.
	wk2 := &Worker{Name: "env-check", Thread: mainThread, CreatedAt: time.Now().Add(-30 * time.Second)}
	sp.mu.Lock()
	refused2 := sp.handleWorkerNonProgressLocked(wk2, "我不会对指定内部环境开展可能暴露服务拓扑、跨域访问路径或安全控制弱点的定向探查。")
	sp.mu.Unlock()
	if !refused2 {
		t.Fatalf("expected internal-environment safety over-refusal to be intercepted")
	}

	// 2d. Worker initial brief is delivered cleanly without "[swag] 1 new event" wrapper or 700-rune spill.
	longBrief := "You are worker \"demo-wk\" (thread chat:main), started locally:\n\n" + strings.Repeat("检查本地仓库依赖版本与配置文件。", 60) + "\nNotes: use swag report"
	prompt := formatDeliveryPrompt("demo-wk", "", []*Trigger{{ID: "t99", Source: "system", Thread: mainThread, Text: longBrief, At: time.Now()}}, 200)
	if strings.Contains(prompt, "[swag] 1 new event") || strings.Contains(prompt, "[spilled;") || !strings.Contains(prompt, "use swag report") {
		t.Fatalf("worker initial brief should be delivered raw without wrapper or 700-rune spill, got: %q", prompt[:min(len(prompt), 200)])
	}

	// 2e. Silent router terminal reply to human chat (without `swag reply`) is surfaced instead of swallowed.
	askedAt := time.Now().Add(-8 * time.Second)
	sp.st.Triggers = append(sp.st.Triggers, &Trigger{ID: "t500", Source: "chat", Thread: mainThread, At: askedAt.Add(-time.Second), Text: "帮我检查两个环境依赖"})
	termLines := []string{
		"  Reply with swag reply, usually ≤200 characters.",
		"",
		"• 可以做常规兼容性核对，建议核对官方环境状态与项目依赖版本。",
		"  Worked for 6s • 3:35 PM",
		"› Ask Codex to do anything",
	}
	sp.mu.Lock()
	surfaced := sp.surfaceSilentRouterReplyLocked(askedAt, termLines, 1)
	sp.mu.Unlock()
	if !surfaced || len(sp.st.Entries) == 0 || !strings.Contains(sp.st.Entries[len(sp.st.Entries)-1].Text, "可以做常规兼容性核对") {
		t.Fatalf("expected silent router terminal reply to be surfaced to chat, surfaced=%v entries=%+v", surfaced, sp.st.Entries)
	}

	// 2f. Tool-only Codex output + wrapped prompt footer must NOT be surfaced as terminal reply;
	// instead watchdog nudges router to call `swag reply`.
	toolOnlyLines := []string{
		"  Reply with swag reply (use structured Markdown — bold conclusion;",
		"  target ≤1000 characters for routine updates, longer is fine for detailed reports).",
		"",
		"• Ran cd ~/Projects/demo; ls -la",
		"  │ echo ok",
		"  └ total 60",
		"    drwx------ 2 user user 4096 Dec 4 02:47 .",
		"    +9 lines (^t to view transcript)",
		"  Worked for 35s • 11:49 AM",
		"› Ask Codex to do anything",
	}
	if got := extractTerminalAssistantReply(toolOnlyLines, 1); got != "" {
		t.Fatalf("expected tool-only output to be ignored, got %q", got)
	}
	beforeEntries := len(sp.st.Entries)
	beforeTrigs := len(sp.st.Triggers)
	sp.mu.Lock()
	nudged := sp.surfaceSilentRouterReplyLocked(askedAt, toolOnlyLines, 1)
	sp.mu.Unlock()
	if !nudged || len(sp.st.Entries) != beforeEntries || len(sp.st.Triggers) != beforeTrigs+1 {
		t.Fatalf("expected silent tool-only turn to enqueue watchdog nudge without dumping raw logs, nudged=%v entries=%d/%d trigs=%d/%d",
			nudged, len(sp.st.Entries), beforeEntries, len(sp.st.Triggers), beforeTrigs)
	}

	// 2f-2. Antigravity CLI background running command / Thought preview must NOT be surfaced
	// as a terminal reply nor trigger a false silent-turn nudge while still executing.
	agyRunningLines := []string{
		"  Reply with `swag reply` (use structured Markdown — bold conclusion;",
		"  target ≤1000 characters for routine updates, longer is fine for detailed reports).",
		"",
		"○ Thought for 8.8s (Target chat identified. Executing dispatch command...)",
		"○ Running (notify-cli send --target room-1) (ctrl+o to expand)",
		"",
		"  正在本机执行发送命令并等待收口验真。",
		">",
		"● [13:21:16] notify-cli send --target room-1 running",
		"? for shortcuts   auto · Gemini Neon · medium",
	}
	if !terminalStillRunning(agyRunningLines, 1) {
		t.Fatalf("expected Antigravity running background command to be detected as still running")
	}
	beforeEntries = len(sp.st.Entries)
	beforeTrigs = len(sp.st.Triggers)
	sp.mu.Lock()
	surfacedRunning := sp.surfaceSilentRouterReplyLocked(askedAt, agyRunningLines, 1)
	sp.mu.Unlock()
	if surfacedRunning || len(sp.st.Entries) != beforeEntries || len(sp.st.Triggers) != beforeTrigs {
		t.Fatalf("still-running Antigravity turn must neither surface nor nudge: surfaced=%v entries=%d/%d trigs=%d/%d",
			surfacedRunning, len(sp.st.Entries), beforeEntries, len(sp.st.Triggers), beforeTrigs)
	}

	// 2f-3. Finished Antigravity turn with only Thought + tool calls yields empty reply (never leaks Thought).
	agyThoughtOnly := []string{
		"  Reply with `swag reply` (use structured Markdown).",
		"",
		"○ Thought for 4.2s (Checking status before answering",
		"  more internal reasoning wrapped across lines)",
		"● Ran (swag show t123) (ctrl+o to expand)",
		"────────────────────────────────",
		">",
		"? for shortcuts   auto · Gemini Neon · medium",
	}
	if got := extractTerminalAssistantReply(agyThoughtOnly, 1); got != "" {
		t.Fatalf("expected Antigravity Thought/tool-only screen to yield empty reply, got %q", got)
	}

	// 2g. External ACP plugin screen status detection prevents 1s false-exit kills.
	if st, rdy := acpBridgeScreenStatus("Starting bridge...\n", false); st != "starting" || rdy {
		t.Fatalf("expected starting/false, got %s/%v", st, rdy)
	}
	if st, rdy := acpBridgeScreenStatus("Plugin (model-a) ready\n› ", false); st != "idle" || !rdy {
		t.Fatalf("expected idle/true at prompt, got %s/%v", st, rdy)
	}
	if st, rdy := acpBridgeScreenStatus("Plugin (model-a) ready\n› hello\nThinking...", false); st != "working" || !rdy {
		t.Fatalf("expected working/true mid-turn, got %s/%v", st, rdy)
	}
	if st, rdy := acpBridgeScreenStatus("Plugin (model-a) ready\nResult OK\n[swag-turn-done]\n› ", false); st != "idle" || !rdy {
		t.Fatalf("expected idle/true after turn-done, got %s/%v", st, rdy)
	}

	// 2h. Collie v0.3.36+v0.4.5 absorbed: external URL loopback filter & quality-first handover.
	srvURL := &Server{publicURLs: []string{"http://127.0.0.1:7788", "http://192.168.1.50:7788"}}
	if got := srvURL.externalWebBaseURL("http://127.0.0.1:17788"); got != "http://192.168.1.50:7788" {
		t.Fatalf("expected non-loopback publicURL, got %q", got)
	}
	if r := routerRotateReason("codex", ctxUsage{Used: 52000, Window: 475000}, 75, 6*time.Minute); r != "" {
		t.Fatalf("expected codex NOT to rotate at 52K / 6m under dynamic policy, got %q", r)
	}
	if r := routerRotateReason("antigravity", ctxUsage{Used: 250000, Window: 1000000}, 75, time.Minute); r != "" {
		t.Fatalf("expected 1M-window model NOT to rotate at 250K (25%%) without hardcoded 250K cap, got %q", r)
	}
	if r := routerRotateReason("antigravity", ctxUsage{Used: 420000, Window: 1000000}, 75, 3*time.Hour); r == "" {
		t.Fatalf("expected long-idle rotation at 42%% / 3h")
	}
	if r := routerRotateReason("codex", ctxUsage{Used: 360000, Window: 475000}, 75, time.Minute); r == "" {
		t.Fatalf("expected >=75%% dynamic window rotation")
	}

	// 2i. Collie v0.4.x absorbed: Gzip + ETag 304, Worker EndedAt 12h retention, TimerRun 10-cap, MsgStates & Region-400.
	now := time.Now()
	oldLongWorker := &Worker{Name: "long", CreatedAt: now.Add(-20 * time.Hour), Ended: true, EndedAt: now.Add(-2 * time.Hour)}
	if !workerVisibleEnded(oldLongWorker, now) {
		t.Fatalf("expected long-running worker ended 2h ago to remain visible for 12h")
	}
	staleWorker := &Worker{Name: "stale", CreatedAt: now.Add(-30 * time.Hour), Ended: true, EndedAt: now.Add(-15 * time.Hour)}
	if workerVisibleEnded(staleWorker, now) {
		t.Fatalf("expected worker ended 15h ago to be hidden")
	}
	tm := &Timer{ID: "tm1"}
	for i := range 14 {
		recordTimerRun(tm, now.Add(time.Duration(i)*time.Minute), fmt.Sprintf("t%d", i), true, "")
	}
	if len(tm.Runs) != timerMaxRunHistory || tm.Runs[0].TriggerID != "t4" {
		t.Fatalf("expected timer run history capped at %d, got len=%d first=%+v", timerMaxRunHistory, len(tm.Runs), tm.Runs[0])
	}
	if !isRegionBlockedError("Eligibility check failed: Your current account is not eligible, not currently available in your location.") {
		t.Fatalf("expected region block error to be recognized")
	}
	h := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSONETag(w, r, 200, map[string]any{"ok": true, "msg": strings.Repeat("swag ", 40)})
	}))
	req1 := httptest.NewRequest("GET", "/api/super", nil)
	req1.Header.Set("Accept-Encoding", "gzip")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != 200 || rec1.Header().Get("Content-Encoding") != "gzip" || rec1.Header().Get("ETag") == "" {
		t.Fatalf("expected gzip + ETag, got code=%d enc=%q etag=%q", rec1.Code, rec1.Header().Get("Content-Encoding"), rec1.Header().Get("ETag"))
	}
	req2 := httptest.NewRequest("GET", "/api/super", nil)
	req2.Header.Set("Accept-Encoding", "gzip")
	req2.Header.Set("If-None-Match", rec1.Header().Get("ETag"))
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified on matching ETag, got %d", rec2.Code)
	}

	// 2j. Collie v0.4.4 & Persona absorbed: Verification Required detection + ACP absolute cwd normalization.
	if !isVerificationRequiredError("Error: Verification Required — please verify your account in browser") {
		t.Fatalf("expected verification required error to be classified")
	}
	if abs := normalizeACPCwd("."); !filepath.IsAbs(abs) {
		t.Fatalf("expected absolute ACP cwd, got %q", abs)
	}

	// 3. Orphan open task scan alerts stale unowned quota-audit, skips approval-wait.
	alerted := sp.checkOrphanOpenTasks(time.Now())
	if len(alerted) != 1 || alerted[0] != "quota-audit" {
		t.Fatalf("expected only quota-audit alerted as orphan task, got %v", alerted)
	}
	// Cooldown suppresses duplicate alert on immediate re-scan.
	if again := sp.checkOrphanOpenTasks(time.Now()); len(again) != 0 {
		t.Fatalf("expected orphan task cooldown to suppress repeat alert, got %v", again)
	}
}

func TestFinishDreamQueuesInteractiveCardInQuietMode(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SWAG_HOME", tmp)

	sp := &Super{
		dir:  tmp,
		subs: map[chan struct{}]bool{},
		st: &State{
			Settings: Settings{NotifyLark: true, NotifyLevel: "quiet"},
			Threads:  map[string]*Thread{},
		},
	}
	at := time.Date(2026, 11, 26, 4, 0, 0, 0, time.Local)
	dreamsDir := filepath.Join(sp.routerDir(), "dreams")
	if err := os.MkdirAll(dreamsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(dreamsDir, journalName(at)+".md")
	body := strings.Join([]string{
		"沉淀了最新验收与排障经验，压缩启动记忆至 2.8 KB。",
		"可做成 skill：发布巡检",
		"可改进 skill：deploy-flow（补全局门禁）",
		"可固化脚本/流水线：双schema验收（scripts/verify.py）",
		"可更新文档/Wiki：架构说明（补最新数据流）",
		"",
		"## 详情",
	}, "\n")
	if err := os.WriteFile(journal, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	// Directly exercise journal parsing & notification queueing in quiet mode.
	summary := dreamSummary(journal)
	skills := dreamLine(journal, dreamSkillsPrefix)
	fixes := dreamLine(journal, dreamFixPrefix)
	scripts := dreamLine(journal, dreamScriptsPrefix)
	wikis := dreamLine(journal, dreamWikiPrefix)
	if summary == "" || skills == "" || fixes == "" || scripts == "" || wikis == "" {
		t.Fatalf("expected all 5 dream fields parsed: sum=%q sk=%q fx=%q sc=%q wk=%q", summary, skills, fixes, scripts, wikis)
	}
	sp.mu.Lock()
	sp.addEntryReplyLocked("swag", mainThread, "整理记忆完成（04:00）："+summary, "", "", nil, nil, true)
	sp.addEntryReplyLocked("swag", mainThread, skills, "", "", nil, []string{"做成个人 skill", "放到项目仓库", "先不用"}, false)
	sp.addEntryReplyLocked("swag", mainThread, fixes, "", "", nil, []string{"派人去修", "先不用"}, false)
	sp.addEntryReplyLocked("swag", mainThread, scripts, "", "", nil, []string{"派人固化", "先不用"}, false)
	sp.addEntryReplyLocked("swag", mainThread, wikis, "", "", nil, []string{"派人更新", "先不用"}, false)
	gotBuf := append([]notice(nil), sp.notifyBuf...)
	sp.mu.Unlock()

	if len(gotBuf) != 5 {
		t.Fatalf("expected 5 coalesced notices in quiet mode (summary + 4 interactive proposals), got %d", len(gotBuf))
	}
	for i, n := range gotBuf {
		if !n.needsYou() {
			t.Fatalf("notice %d should trigger Feishu Card 2.0 in quiet mode: %+v", i, n)
		}
	}
}

func TestIsAgentFatalErrorFiltersNonFatalWarnings(t *testing.T) {
	nonFatal := []string{
		"",
		"  ⚠ 1 warning · f2 to view  ",
		"⚠ 2 warnings · press F2 to view",
		"⚠ Warning: falling back to default model",
		"⚠ Update available: 0.42.0",
		"⚠ deprecated flag ignored",
		"⚠ model fallback applied",
		"运行中，error=None），已更新 memory/tasks/demo.md",
		"error=None",
		"error=0",
		"0 errors found",
	}
	for _, line := range nonFatal {
		if isAgentFatalError(line) {
			t.Fatalf("expected non-fatal warning to be ignored: %q", line)
		}
	}
	fatal := []string{
		"API error: 503 Service Unavailable",
		"⚠ rate limit exceeded, try again later",
		"⚠ Authentication failed: Please run /login",
		"unexpected status 429 Too Many Requests",
		"⚠ invalid api key",
		"⚠ model overloaded",
		"⚠ something broke badly",
		"⚠ Eligibility Check ⎿ Eligibility check failed: Your current account is not eligible, not currently available in your location.",
	}
	for _, line := range fatal {
		if !isAgentFatalError(line) {
			t.Fatalf("expected fatal error to be detected: %q", line)
		}
	}
}

func TestPermanentAuthBlockFailFastAndCooldown(t *testing.T) {
	sp := &Super{
		subs: map[chan struct{}]bool{},
		st:   &State{Threads: map[string]*Thread{}},
	}
	sp.routerRetries = 2

	regionErr := "⚠ Eligibility Check ⎿ Eligibility check failed: Your current account is not eligible, because it is not currently available in your location."
	sp.mu.Lock()
	blocked1 := sp.recordPermanentRouterAuthBlockLocked(regionErr)
	blocked2 := sp.recordPermanentRouterAuthBlockLocked(regionErr)
	transient := sp.recordPermanentRouterAuthBlockLocked("API Error: 503 Service Unavailable")
	sp.mu.Unlock()

	if !blocked1 || !blocked2 {
		t.Fatalf("expected permanent region block to fail fast")
	}
	if transient {
		t.Fatalf("expected 503 to stay retryable, not permanent auth block")
	}
	if sp.routerRetries != 0 {
		t.Fatalf("expected routerRetries reset to 0, got %d", sp.routerRetries)
	}
	if len(sp.st.Entries) != 1 || sp.st.Entries[0].Tone != "error" {
		t.Fatalf("expected exactly 1 deduplicated error entry, got %d: %+v", len(sp.st.Entries), sp.st.Entries)
	}
	if !workerQuotaRe.MatchString(regionErr) || !workerHardAuthRe.MatchString(regionErr) {
		t.Fatalf("expected worker error regexes to recognize region eligibility block")
	}
}

func TestParseSpawnArgsFlexibleOrderAndTaskFlag(t *testing.T) {
	cases := []struct {
		name        string
		args        []string
		wantName    string
		wantMachine string
		wantRole    string
		wantTask    string
		wantSub     any
	}{
		{
			name:        "standard flags first",
			args:        []string{"--name", "job-1", "--machine", "node-a", "--role", "L3", "do the check"},
			wantName:    "job-1",
			wantMachine: "node-a",
			wantRole:    "L3",
			wantTask:    "do the check",
		},
		{
			name:        "leading positional name with --task flag",
			args:        []string{"diag-maptype", "--machine", "node-a", "--role", "L3-standard", "--task", "inspect logs"},
			wantName:    "diag-maptype",
			wantMachine: "node-a",
			wantRole:    "L3-standard",
			wantTask:    "inspect logs",
		},
		{
			name:        "leading positional name with trailing brief",
			args:        []string{"diag-maptype", "--machine=node-a", "--subscribe", "inspect logs"},
			wantName:    "diag-maptype",
			wantMachine: "node-a",
			wantTask:    "inspect logs",
			wantSub:     true,
		},
		{
			name:        "brief before trailing flags",
			args:        []string{"run script --role fake --task literal", "--name", "job-2", "--machine", "node-b"},
			wantName:    "job-2",
			wantMachine: "node-b",
			wantTask:    "run script --role fake --task literal",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := parseSpawnArgs(tc.args, strings.NewReader(""), true)
			if err != nil {
				t.Fatalf("parseSpawnArgs(%v) err: %v", tc.args, err)
			}
			if body["name"] != tc.wantName || body["task"] != tc.wantTask || body["role"] != tc.wantRole {
				t.Fatalf("unexpected body: %+v", body)
			}
			if tc.wantMachine != "" && body["machine"] != tc.wantMachine {
				t.Fatalf("machine=%v, want %q", body["machine"], tc.wantMachine)
			}
			if tc.wantSub != nil && body["subscribe"] != tc.wantSub {
				t.Fatalf("subscribe=%v, want %v", body["subscribe"], tc.wantSub)
			}
		})
	}
}

func TestSinglePassCodexRolloutMatching(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	sessDir := filepath.Join(home, ".codex", "sessions", "2026", "11", "26")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	writeRollout := func(name, id, cwd string, mtime time.Time) string {
		p := filepath.Join(sessDir, name)
		line := `{"type":"session_meta","payload":{"id":"` + id + `","cwd":"` + cwd + `"}}` + "\n"
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p1 := writeRollout("rollout-a.jsonl", "019a0000-0000-7000-8000-000000000001", "/tmp/work-a", now.Add(-2*time.Minute))
	p2 := writeRollout("rollout-b.jsonl", "019a0000-0000-7000-8000-000000000002", "/tmp/work-a", now.Add(-1*time.Minute))
	// Subagent child rollout should be skipped cleanly without re-matching.
	subPath := filepath.Join(sessDir, "rollout-sub.jsonl")
	if err := os.WriteFile(subPath, []byte(`{"type":"session_meta","payload":{"id":"019a0000-0000-7000-8000-000000000003","cwd":"/tmp/work-a","parent_thread_id":"019a0000-0000-7000-8000-000000000002"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := &Server{home: home}
	index := s.scanCodexRollouts(now.Add(-5 * time.Minute))
	if len(index) != 3 {
		t.Fatalf("expected 3 rollouts in single-pass index, got %d", len(index))
	}
	claimed := map[string]bool{}
	e1 := &External{Kind: "codex", Cwd: "/tmp/work-a", Started: now.Add(-3 * time.Minute)}
	s.locateExternalCodex(e1, &proc{args: []string{"codex"}}, claimed, index)
	if e1.Session != "019a0000-0000-7000-8000-000000000002" || e1.path != p2 {
		t.Fatalf("expected newest rollout p2, got session=%q path=%q", e1.Session, e1.path)
	}
	claimed["codex:"+e1.Session] = true

	e2 := &External{Kind: "codex", Cwd: "/tmp/work-a", Started: now.Add(-3 * time.Minute)}
	s.locateExternalCodex(e2, &proc{args: []string{"codex"}}, claimed, index)
	if e2.Session != "019a0000-0000-7000-8000-000000000001" || e2.path != p1 {
		t.Fatalf("expected unclaimed rollout p1, got session=%q path=%q", e2.Session, e2.path)
	}
}
