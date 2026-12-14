package swag

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"
)

func TestHandleWorkerNonProgressSkipsPluginStartupBannerAndGrace(t *testing.T) {
	sp := &Super{st: &State{Workers: map[string]*Worker{}}}
	w := &Worker{Name: "p-1", Kind: "ext-acp", Thread: "chat:main", CreatedAt: time.Now().Add(-2 * time.Second)}
	if !sp.handleWorkerNonProgressLocked(w, "ext-acp (model-x) ready") {
		t.Fatalf("expected startup grace to swallow 2s non-progress")
	}
	if len(sp.st.Entries) != 0 || len(sp.st.Triggers) != 0 {
		t.Fatalf("expected zero false-alarm entries/triggers at t=2s, got entries=%d trigs=%d", len(sp.st.Entries), len(sp.st.Triggers))
	}
	w2 := &Worker{Name: "p-2", Kind: "ext-acp", Thread: "chat:main", CreatedAt: time.Now().Add(-25 * time.Second)}
	if !sp.handleWorkerNonProgressLocked(w2, "swag _bridge ext-acp ready\n›") {
		t.Fatalf("expected plugin bridge ready banner to be recognized as startup banner")
	}
	if len(sp.st.Entries) != 0 {
		t.Fatalf("expected zero false-alarm entries for plugin ready banner, got %d", len(sp.st.Entries))
	}
}

func TestLocalUIHandlerServesStaticLocallyAndProxiesAPIAndAuth(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html": {Data: []byte("<html>local-index</html>")},
		"app.css":    {Data: []byte("body{color:pink}")},
	}
	proxyCalls := 0
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls++
		w.WriteHeader(200)
		w.Write([]byte("proxied:" + r.URL.RequestURI()))
	})
	h := localUIHandler(fsys, proxy)

	// Static CSS serves locally without hitting proxy.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/app.css", nil))
	if rr.Body.String() != "body{color:pink}" || proxyCalls != 0 {
		t.Fatalf("expected local static serve, got body=%q proxyCalls=%d", rr.Body.String(), proxyCalls)
	}

	// Root with ?t= auth token MUST proxy to hub to set session cookie.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/?t=secret", nil))
	if proxyCalls != 1 {
		t.Fatalf("expected /?t= to proxy to hub, proxyCalls=%d", proxyCalls)
	}

	// API requests MUST proxy to hub.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/api/super", nil))
	if proxyCalls != 2 {
		t.Fatalf("expected /api/super to proxy to hub, proxyCalls=%d", proxyCalls)
	}
}

func TestIsCodexHelperProc(t *testing.T) {
	if !isCodexHelperProc([]string{"codex", "mcp-server"}) {
		t.Fatalf("expected mcp-server to be classified as helper")
	}
	if !isCodexHelperProc([]string{"codex", "app-server", "--listen=grpc+stdio://"}) {
		t.Fatalf("expected grpc+stdio:// app-server to be classified as helper")
	}
	if isCodexHelperProc([]string{"codex", "--model", "gpt-5"}) {
		t.Fatalf("interactive codex session should not be classified as helper")
	}
}

func TestParseFeishuInteractiveCardText(t *testing.T) {
	card := `{"schema":"2.0","header":{"title":{"tag":"plain_text","content":"每日播报"}},"body":{"elements":[{"tag":"markdown","content":"累计交付 54.6B"},{"tag":"a","text":"看板","href":"https://example.com"}]}}`
	got := parseFeishuInteractiveCardText(card)
	if got == "" || got != "每日播报\n累计交付 54.6B\n看板 (https://example.com)" {
		t.Fatalf("unexpected parsed card text: %q", got)
	}
}
