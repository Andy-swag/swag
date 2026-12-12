package swag

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestApprovalLifecycleAndConsume(t *testing.T) {
	srv := &Server{}
	sp := &Super{s: srv, st: &State{}}
	srv.sup = sp

	sha := strings.Repeat("a", 64)
	sc, err := normalizeApprovalScope(approvalScope{
		Action:        "plugin:outbound-sender:reply",
		Target:        "oc_123:om_456",
		PayloadSHA256: sha,
		ApproveOption: "确认发送",
	}, []string{"确认发送", "取消"})
	if err != nil {
		t.Fatalf("normalizeApprovalScope: %v", err)
	}
	if err := sp.issueApprovalForEntry("e1", sc); err != nil {
		t.Fatalf("issueApprovalForEntry: %v", err)
	}

	// Delegate option must NOT activate and must revoke.
	sp.mu.Lock()
	if note := sp.handleApprovalPickLocked(&Quote{Entry: "e1"}, "你结合上下文自行拍板并执行即可"); note != "" {
		t.Fatalf("delegate should not activate approval, got %q", note)
	}
	sp.mu.Unlock()

	// Issue a fresh one and activate with exact approve_option.
	if err := sp.issueApprovalForEntry("e2", sc); err != nil {
		t.Fatalf("issueApprovalForEntry e2: %v", err)
	}
	sp.mu.Lock()
	note := sp.handleApprovalPickLocked(&Quote{Entry: "e2"}, "确认发送")
	sp.mu.Unlock()
	if !strings.Contains(note, "[approval token=apv_") {
		t.Fatalf("expected approval token note, got %q", note)
	}
	tok := strings.Split(strings.Split(note, "token=")[1], " ")[0]

	callConsume := func(action, target, payloadSHA string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]string{
			"token":          tok,
			"action":         action,
			"target":         target,
			"payload_sha256": payloadSHA,
		})
		req := httptest.NewRequest("POST", "/api/super/approvals/consume", bytes.NewReader(b))
		w := httptest.NewRecorder()
		srv.superApprovalConsume(w, req)
		return w
	}

	// Wrong scope must fail with 403 and NOT consume the token.
	if w := callConsume("plugin:outbound-sender:reply", "oc_123:om_999", sha); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on target mismatch, got %d: %s", w.Code, w.Body.String())
	}

	// Exact scope must succeed with 200 and ok=true.
	w := callConsume("plugin:outbound-sender:reply", "oc_123:om_456", sha)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp["ok"] != true || resp["token"] != tok {
		t.Fatalf("unexpected consume response: %s", w.Body.String())
	}

	// Replay must fail with 409.
	if w2 := callConsume("plugin:outbound-sender:reply", "oc_123:om_456", sha); w2.Code != http.StatusConflict {
		t.Fatalf("expected 409 on replay, got %d: %s", w2.Code, w2.Body.String())
	}
}
