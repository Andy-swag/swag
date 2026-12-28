package swag

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	activityReplayLimit = 64
	activityReplayAge   = 15 * time.Minute
)

// Only the first super frame may carry missed activity. The full snapshot
// remains authoritative for every pending decision and worker state.
type activityStream struct {
	after, epoch string
	catchup      []activityChange
	last         []byte
}

type activityChange struct {
	ID   string    `json:"id"`
	At   time.Time `json:"at"`
	Ref  string    `json:"ref"`
	Tone string    `json:"tone"`
}

func newActivityStream(r *http.Request) *activityStream {
	after := r.Header.Get("Last-Event-ID")
	if after == "" {
		after = r.URL.Query().Get("after")
	}
	return &activityStream{after: after}
}

// Read the checkpoint and current entries under the same lock, including
// events just outside the shorter conversation window in the snapshot.
func (stream *activityStream) startLocked(s *Server, entries []*Entry) {
	if s.activityEpoch == "" {
		s.activityEpoch = uuid4()
	}
	stream.epoch = s.activityEpoch
	epoch, id, ok := strings.Cut(stream.after, ":")
	stream.after = ""
	if ok && epoch == stream.epoch && id != "" {
		stream.catchup = missedActivity(entries, id, time.Now())
	}
}

func missedActivity(entries []*Entry, after string, now time.Time) []activityChange {
	cutoff := now.Add(-activityReplayAge)
	for i := len(entries) - 1; i >= max(0, len(entries)-historyWindow); i-- {
		if entries[i].ID != after {
			continue
		}
		var delta []activityChange
		for _, e := range entries[i+1:] {
			if e.Role != "event" {
				continue
			}
			switch e.Tone {
			case "spawn", "done", "blocked", "error":
				if len(delta) >= activityReplayLimit || e.At.Before(cutoff) {
					return nil
				}
				delta = append(delta, activityChange{ID: e.ID, At: e.At, Ref: e.Ref, Tone: e.Tone})
			}
		}
		return delta
	}
	return nil
}

func (stream *activityStream) send(sse *sseWriter, view superView) error {
	data, err := json.Marshal(view)
	if err != nil || bytes.Equal(stream.last, data) {
		return err
	}
	// Compare the snapshot alone so an unchanged tick after replay stays quiet.
	stream.last = data
	var prefix string
	if len(stream.catchup) != 0 {
		delta, err := json.Marshal(stream.catchup)
		if err != nil {
			return err
		}
		// superView always encodes as a nonempty object. Replace its opening
		// brace on the wire without copying or re-encoding the snapshot.
		prefix = `{"catchup":` + string(delta) + ","
		data = data[1:]
		stream.catchup = nil
	}
	var cursor string
	if n := len(view.Entries); n > 0 && !strings.ContainsAny(view.Entries[n-1].ID, "\r\n\x00") {
		cursor = stream.epoch + ":" + view.Entries[n-1].ID
	}
	if _, err := fmt.Fprintf(sse.w, "id: %s\nevent: super\ndata: %s", cursor, prefix); err != nil {
		return err
	}
	if _, err := sse.w.Write(data); err != nil {
		return err
	}
	if _, err := fmt.Fprint(sse.w, "\n\n"); err != nil {
		return err
	}
	sse.f.Flush()
	return nil
}
