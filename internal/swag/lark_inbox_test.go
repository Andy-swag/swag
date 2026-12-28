package swag

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestLarkDMInboxIsolationAndPartialFailure(t *testing.T) {
	t.Setenv("SWAG_HOME", t.TempDir())
	fakeLark(t)
	received, resume := make(chan struct{}), make(chan struct{})
	var pending, other atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var dm larkInboundDM
		if json.NewDecoder(r.Body).Decode(&dm) != nil || dm.Owner != hashToken("ou_test") {
			t.Error("unexpected sender")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if dm.MessageID == "pending" {
			if pending.Add(1) == 1 {
				close(received)
				select {
				case <-resume:
				case <-r.Context().Done():
				}
				w.WriteHeader(http.StatusForbidden)
				return
			}
		} else {
			other.Add(1)
		}
		writeJSON(w, 200, map[string]any{"ok": true, "message_id": dm.MessageID})
	}))
	defer endpoint.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	pair := nodeConfig{Hub: endpoint.URL, ID: "m1", Token: "test-pair"}
	setPair := func(cfg nodeConfig) {
		t.Helper()
		data, _ := json.Marshal(cfg)
		if err := os.WriteFile(nodeConfigPath(), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	setPair(pair)
	node := &Server{node: true}
	q, err := node.openLarkDMInbox("", "ou_test", "", pair)
	if err != nil {
		t.Fatal(err)
	}
	defer q.close()
	if second, err := node.openLarkDMInbox("", "ou_test", "", pair); err == nil {
		second.close()
		t.Fatal("concurrent forwarders acquired the same inbox")
	}
	put := func(name, id string) {
		t.Helper()
		raw := `{"message_id":"` + id + `","chat_type":"p2p","sender_id":"ou_test","sender_type":"user","content":"帮我检查"}`
		if err := os.WriteFile(filepath.Join(q.dir, name+".json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put("01", "pending")
	put("02", "pending")
	put("03", "valid")
	result := make(chan error, 1)
	go func() { result <- q.drain(ctx) }()
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal("no first delivery")
	}
	// New arrivals remain independent of an older in-flight request.
	put("04", "later")
	close(resume)
	if err := <-result; err == nil || pending.Load() != 1 || other.Load() != 1 {
		t.Fatalf("expected one failure and one success, got %v, %d/%d", err, pending.Load(), other.Load())
	}
	files, err := os.ReadDir(q.dir)
	if err != nil || len(files) != 3 {
		t.Fatal("one failed delivery or concurrent arrival disappeared")
	}
	changed := pair
	changed.Token = "new-pair"
	setPair(changed)
	if err := q.drain(ctx); err == nil {
		t.Fatal("forwarded under changed pairing")
	}
	for _, tc := range []struct {
		owner, override string
		pair            nodeConfig
	}{
		{"ou_other", "", pair},
		{"ou_test", endpoint.URL + "/different", pair},
		{"ou_test", "", changed},
	} {
		alternate, err := node.openLarkDMInbox("", tc.owner, tc.override, tc.pair)
		if err != nil {
			t.Fatal(err)
		}
		files, err := os.ReadDir(alternate.dir)
		alternate.close()
		if err != nil || len(files) != 0 {
			t.Fatal("pending DMs crossed accounts, destinations or pairings")
		}
	}
	setPair(pair)
	if err := q.drain(ctx); err != nil {
		t.Fatal(err)
	}
	files, err = os.ReadDir(q.dir)
	if err != nil || len(files) != 0 || pending.Load() != 2 || other.Load() != 2 {
		t.Fatal("retry must coalesce duplicates, deliver new arrivals and clear only confirmed files")
	}
}

func TestLarkDMInboxLocalHubFallback(t *testing.T) {
	t.Setenv("SWAG_HOME", t.TempDir())
	fakeLark(t)
	hub, _ := newTestPeerHub(t, "Inbox")
	q, err := hub.openLarkDMInbox("", "ou_test", "", nodeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer q.close()
	cli := filepath.Join(t.TempDir(), "legacy-cli")
	script := `#!/bin/sh
for flag in "$@"; do
  if [ "$flag" = "--output-dir" ]; then echo 'unknown flag: --output-dir' >&2; exit 1; fi
done
echo '{"message_id":"1","sender_id":"stranger","sender_type":"user","chat_type":"p2p","content":"ignore"}'
echo '{"message_id":"2","sender_id":"ou_test","sender_type":"user","chat_type":"group","content":"ignore"}'
echo '{"message_id":"3","sender_id":"ou_test","sender_type":"user","chat_type":"p2p","content":"收件测试"}'
`
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var active atomic.Bool
	if err := runLarkConsumer(t.Context(), cli, larkDMEvent, &active, q, nil); err == nil {
		t.Fatal("expected simulated legacy CLI failure")
	}
	if err := runLarkConsumer(t.Context(), cli, larkDMEvent, &active, q, nil); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(q.dir)
	if err != nil || len(files) != 1 {
		t.Fatal("expected only the authorized p2p DM to be captured synchronously")
	}
	hub.sup.st.Settings.LarkMachine = "other"
	if err := q.drain(t.Context()); err == nil {
		t.Fatal("old receiver accepted a DM")
	}
	hub.sup.st.Settings.LarkMachine = ""
	if err := q.drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadState(hub.sup.db, hub.home)
	if err != nil || len(loaded.Triggers) != 1 || len(loaded.Entries) != 1 || loaded.Entries[0].LarkMessageID != "3" {
		t.Fatal("local DM did not survive until durable acceptance")
	}
}
