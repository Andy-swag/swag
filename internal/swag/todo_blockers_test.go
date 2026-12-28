package swag

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestTodosSharedBlockersAcrossTasks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SWAG_HOME", dir)
	sp := &Super{dir: dir, st: &State{Workers: map[string]*Worker{
		"build":     {Name: "build", PaneID: "p1", Status: "blocked"},
		"build-api": {Name: "build-api", PaneID: "p2", Status: "working"},
	}}}
	s := &Server{sup: sp}
	const pr = "https://github.com/team/repo/pull/42"
	tasks := filepath.Join(sp.memDir(), "tasks")
	if err := os.MkdirAll(tasks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tasks, "mobile.md"), []byte("# Mobile\nWorker build-api\n- 等待："+pr+"/files?diff=split#review"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveTodos([]TodoItem{
		{ID: "td-a", Title: "Ship", Detail: "Blocked by: https://github.com/Team/Repo/pull/42"},
		{ID: "td-b", Title: "Review", Link: pr, Detail: "引用 " + pr},
		{ID: "td-c", Title: "Done", Status: "done", Detail: "等待：" + pr},
		{ID: "td-d", Title: "Assigned", Status: "dispatched", Detail: "等待：" + pr},
	}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.superTodos(w, httptest.NewRequest("GET", "/api/super/todos", nil))
	var r struct {
		Groups []todoBlocker                `json:"shared_blockers"`
		Tasks  []struct{ Workers []Worker } `json:"live_tasks"`
		Open   int                          `json:"open_count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Groups) != 1 || r.Groups[0].URL != pr || !slices.Equal(r.Groups[0].Keys, []string{"task:tasks/mobile.md", "todo:td-a"}) || r.Open != 3 {
		t.Fatalf("shared PR did not preserve distinct open rows: %+v", r)
	}
	if len(r.Tasks) != 1 || len(r.Tasks[0].Workers) != 1 || r.Tasks[0].Workers[0].Name != "build-api" {
		t.Fatalf("matched the wrong worker: %+v", r.Tasks)
	}
}

func TestTodoBlockersRequireAnOpenDependency(t *testing.T) {
	items := []TodoItem{
		{ID: "td-root", Title: "准备环境"},
		{ID: "td-a", Detail: "依赖：[todo:td-root]"},
		{ID: "td-b", Title: "等待 [todo:td-root]"},
		{ID: "td-c", Detail: "[todo:td-root]\n- [x] 等待 [todo:td-root]\n~~~\n依赖：[todo:td-root]\n~~~"},
		{ID: "td-d", Detail: "依赖：[todo:td-root]\n阻塞：无"},
	}
	groups := newTodoBlockers(items).shared()
	if len(groups) != 1 || groups[0].TodoID != "td-root" || !slices.Equal(groups[0].Keys, []string{"todo:td-a", "todo:td-b"}) {
		t.Fatalf("unexpected prerequisite: %+v", groups)
	}
	items[0].Status = "done"
	if got := newTodoBlockers(items).shared(); len(got) != 0 {
		t.Fatalf("resolved blocker still present: %+v", got)
	}
}
