package swag

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestActivityResume(t *testing.T) {
	sp, _, _ := newPendingTestEnv(t)
	t.Setenv("SWAG_HOME", sp.dir)
	emit := func(after, header string) (string, string) {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/events?after="+after, nil)
		r.Header.Set("Last-Event-ID", header)
		stream := newActivityStream(r)
		rec := httptest.NewRecorder()
		sse, _ := newSSE(rec)
		for range 2 {
			if err := stream.send(sse, sp.s.superStateForStream(t.Context(), stream)); err != nil {
				t.Fatal(err)
			}
		}
		frame := rec.Body.String()
		id, data, ok := strings.Cut(frame, "\nevent: super\ndata: ")
		if !ok || !strings.HasPrefix(id, "id: ") || !strings.HasSuffix(data, "\n\n") || !json.Valid([]byte(data)) {
			t.Fatal("expected one snapshot with a cursor and no redundant update after replay")
		}
		return strings.TrimPrefix(id, "id: "), data
	}
	sp.addEntryLocked("event", mainThread, "already visible", "build", "spawn")
	first, data := emit("", "")
	if first == "" || strings.Contains(data, `"catchup"`) {
		t.Fatal("fresh connection replayed earlier activity")
	}
	wait := sp.addEntryLocked("event", mainThread, "private details", "build \"A\"\nevent: state", "blocked")
	for range 210 {
		sp.addEntryLocked("event", mainThread, "progress", "", "info")
	}
	sp.addEntryLocked("swag", mainThread, "answer", "", "done")
	done := sp.addEntryLocked("event", mainThread, "finished", "build", "done")
	current, data := emit(first, "")
	var got struct {
		Entries []*Entry         `json:"entries"`
		Catchup []activityChange `json:"catchup"`
	}
	if err := json.Unmarshal([]byte(data), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 200 || len(got.Catchup) != 2 || got.Catchup[0].ID != wait.ID ||
		got.Catchup[0].Ref != wait.Ref || got.Catchup[1].ID != done.ID ||
		strings.Contains(data, "private details") || strings.Contains(data, "\nevent: state") {
		t.Fatal("missing or leaked activity from outside the snapshot")
	}
	for _, cursor := range []string{current, "another-hub:e1", sp.s.activityEpoch + ":e999", "bad"} {
		if id, data := emit(first, cursor); id != current || strings.Contains(data, `"catchup"`) {
			t.Fatal("Last-Event-ID did not supersede the old query cursor")
		}
	}
	if _, data := emit(current, first); !strings.Contains(data, `"catchup"`) {
		t.Fatal("missing browser reconnect replay")
	}
}

func TestActivityResumeFallsBackToSnapshot(t *testing.T) {
	now := time.Now()
	first := &Entry{ID: "e1", At: now.Add(-time.Minute)}
	change := &Entry{ID: "e2", Role: "event", Tone: "error", At: now}
	es := []*Entry{first}
	for range activityReplayLimit {
		es = append(es, change)
	}
	if len(missedActivity(es, first.ID, now)) != activityReplayLimit {
		t.Fatal("complete batch discarded")
	}
	if len(missedActivity(append(es, change), first.ID, now)) != 0 ||
		len(missedActivity(es, first.ID, now.Add(activityReplayAge+time.Second))) != 0 {
		t.Fatal("overlong or expired batch replayed")
	}
	for len(es) <= historyWindow {
		es = append(es, &Entry{Role: "user"})
	}
	if len(missedActivity(es, first.ID, now)) != 0 {
		t.Fatal("cursor outside retained history did not reset")
	}
}
