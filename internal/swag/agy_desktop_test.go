package swag

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAgyServerProbeHeartbeatFastPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-codeium-csrf-token") != "tok-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/Heartbeat") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"lastExtensionHeartbeat":"2026-01-01T00:00:00Z"}`))
			return
		}
		// Simulate Antigravity 2.42+ hanging on zero-UUID GetCascadeTrajectorySteps.
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()

	ls := &agyServer{
		addr: strings.TrimPrefix(srv.URL, "http://"),
		csrf: "tok-test",
	}
	start := time.Now()
	if !ls.probe() {
		t.Fatal("expected probe() to succeed via Heartbeat fast path")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("probe() took too long (%v); expected Heartbeat fast path", elapsed)
	}
}

func TestAgyServerProbeFallbackToLegacyRPC(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Heartbeat") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"not_found","message":"cascade not found"}`))
	}))
	defer srv.Close()

	ls := &agyServer{
		addr: strings.TrimPrefix(srv.URL, "http://"),
		csrf: "tok-test",
	}
	if !ls.probe() {
		t.Fatal("expected probe() to fall back to GetCascadeTrajectorySteps when Heartbeat is absent")
	}
}
