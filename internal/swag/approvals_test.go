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

func TestApprovalLookupRequiresActiveCardAndRecallRevokesIt(t *testing.T) {
	sp := &Super{st: defaultState(t.TempDir())}
	srv := &Server{sup: sp}
	sc := approvalScope{
		Action: "plugin:feishu-user-sender:send", Target: "group-a",
		PayloadSHA256: sha256HexString("draft"), ApproveOption: "确认发送",
	}
	cancel := sc
	cancel.ApproveOption = "取消"
	if _, err := normalizeApprovalScope(cancel, []string{cancel.ApproveOption, sc.ApproveOption}); err == nil {
		t.Fatal("a cancellation cannot be configured as the approving choice")
	}
	lookup := func(target string, want int) string {
		t.Helper()
		b, _ := json.Marshal(map[string]string{"action": sc.Action, "target": target, "payload_sha256": sc.PayloadSHA256})
		w := httptest.NewRecorder()
		srv.superApprovalMintHuman(w, httptest.NewRequest("POST", "/api/super/approvals/mint-human", bytes.NewReader(b)))
		if w.Code != want {
			t.Fatalf("lookup status = %d, want %d", w.Code, want)
		}
		var found struct{ Token string }
		_ = json.Unmarshal(w.Body.Bytes(), &found)
		return found.Token
	}
	sp.Ingest("chat", mainThread, "you", "查看进展", "", "", "")
	lookup(sc.Target, http.StatusForbidden)
	for _, option := range []string{"取消", "确认发送"} {
		card, _ := sp.replyWithApproval(mainThread, "draft", "", []string{sc.ApproveOption, "取消"}, false, sc)
		lookup(sc.Target, http.StatusForbidden)
		srv.applyQuickReply(card.ID, option)
		if option == "取消" {
			lookup(sc.Target, http.StatusForbidden)
			continue
		}
		lookup("group-b", http.StatusForbidden)
		tok := lookup(sc.Target, http.StatusOK)
		if tok == "" || tok != lookup(sc.Target, http.StatusOK) || tok != sp.approvals.byEnt[card.ID].Token {
			t.Fatal("lookup must return the same card grant without issuing another")
		}
		answer := sp.st.Entries[len(sp.st.Entries)-1]
		b, _ := json.Marshal(map[string]string{"id": answer.ID})
		w := httptest.NewRecorder()
		srv.superRecall(w, httptest.NewRequest("POST", "/api/super/recall", bytes.NewReader(b)))
		if w.Code != http.StatusOK || sp.approvals.byTok[tok].Status != "revoked" {
			t.Fatalf("recall failed to revoke the pending send, code=%d", w.Code)
		}
		lookup(sc.Target, http.StatusForbidden)
	}
}

func TestHumanTextAuthorizesSendQuotedReplyFormat(t *testing.T) {
	// v0.9.76+ quoted reply format embeds [Original options: [..., "先不发"/"取消"]];
	// those other unselected options must NEVER veto an explicit confirmation click.
	quotedConfirm := "[Reply to e22760 · Swag]\n确认发到项目群\n[Original options: [\"确认发到项目群\",\"改私聊发给张三\",\"先不发\"]]\n[Quoted message, context only]\n已为你起草好消息"
	if !humanTextAuthorizesSend(quotedConfirm) {
		t.Fatal("expected quoted confirmation click to authorize send despite 先不发 in original options")
	}
	quotedCancel := "[Reply to e22760 · Swag]\n先不发\n[Original options: [\"确认发到项目群\",\"先不发\"]]\n[Quoted message, context only]\n已为你起草好消息"
	if humanTextAuthorizesSend(quotedCancel) {
		t.Fatal("expected quoted cancel click to NOT authorize send")
	}
	quotedInquiry := "[Reply to e22760 · Swag]\n查看进展\n[Original options: [\"确认发送\",\"取消\"]]\n[Quoted message, context only]\n请确认发送以下内容"
	if humanTextAuthorizesSend(quotedInquiry) {
		t.Fatal("expected non-send inquiry quoting a send prompt to NOT authorize send")
	}
	legacyConfirm := "[in reply to Swag: 是否发送？先不发？]\n\n确认发送"
	if !humanTextAuthorizesSend(legacyConfirm) {
		t.Fatal("expected legacy quoted confirmation to authorize send")
	}

	// End-to-end: mint-human succeeds immediately after clicking an unbound confirmation button.
	sp := &Super{st: defaultState(t.TempDir())}
	srv := &Server{sup: sp}
	sp.Ingest("chat", mainThread, "you", quotedConfirm, "", "", "")
	b, _ := json.Marshal(map[string]string{
		"action":         "plugin:feishu-user-sender:send",
		"target":         "oc_demo_group",
		"payload_sha256": sha256HexString("test-body"),
	})
	w := httptest.NewRecorder()
	srv.superApprovalMintHuman(w, httptest.NewRequest("POST", "/api/super/approvals/mint-human", bytes.NewReader(b)))
	if w.Code != http.StatusOK {
		t.Fatalf("expected mint-human 200 on quoted confirmation turn, got %d: %s", w.Code, w.Body.String())
	}
}
