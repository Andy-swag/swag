package swag

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestConversationDurableWorkOutsideWindow(t *testing.T) {
	sp, db, call := newPendingTestEnv(t)
	first, _ := sp.Reply(mainThread, "测试问题", "", []string{"同意", "取消"})
	a := sp.Ingest("chat", mainThread, "you", "A", "", "", "")
	b := sp.Ingest("chat", mainThread, "you", "B", "", "", "")
	for i := 0; i < historyWindow+4; i++ {
		sp.addEntryLocked("event", mainThread, "记录", "", "")
		sp.Ingest("timer", mainThread, "", "已处理", "", "", "").Status = "delivered"
	}
	sp.flush()
	check := func() {
		t.Helper()
		if len(sp.st.Entries) != historyWindow || len(sp.st.Triggers) != historyWindow+2 || sp.st.Triggers[0].ID != a.ID || sp.st.Triggers[1].ID != b.ID {
			t.Fatal("history window lost or reordered queued work")
		}
		if got := sp.pendingLocked(time.Now()); len(got) != 1 || got[0].ID != first.ID || got[0].Quiet {
			t.Fatal("pending card fell outside the history window")
		}
	}
	check()
	reload := func() {
		st, err := loadState(db, sp.dir)
		if err != nil {
			t.Fatal(err)
		}
		sp.st = st
	}
	reload()
	check()
	if got := sp.pendingLocked(first.At.Add(6 * 24 * time.Hour)); len(got) != 1 || !got[0].Quiet || got[0].ID != first.ID {
		t.Fatal("a restored week-old question should remain in To-dos without a new alert")
	}
	if w := call("POST", "/api/super/say", map[string]string{"text": "取消", "re": first.ID}); w.Code != 200 {
		t.Fatal(w.Code)
	}
	sp.flush()
	reload()
	if len(sp.pendingLocked(time.Now())) != 0 {
		t.Fatal("answered card came back")
	}
}

func TestConversationDecisionAndMessageState(t *testing.T) {
	sp, _, call := newPendingTestEnv(t)
	say := func(text, re string) *Entry {
		w := call("POST", "/api/super/say", map[string]string{"text": text, "re": re})
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		return sp.st.Entries[len(sp.st.Entries)-1]
	}
	a := say("A", "")
	b := say("B", a.ID)
	if b.Re == nil || b.Re.Entry != a.ID || b.Re.Who != "你" {
		t.Fatal("lost user quote")
	}
	sp.Reply(mainThread, "只回复 A", a.ID, nil)
	if states := sp.computeMsgStatesLocked(time.Now(), false); states[a.ID] != "" || states[b.ID] != "queued" {
		t.Fatal("unrelated reply masked queue", states)
	}
	for _, tail := range []string{"第一张", "第二张"} {
		option := strings.Repeat("选项", 30) + tail
		card, _ := sp.Reply(mainThread, strings.Repeat("引言", 400)+tail, "", []string{option, "其他"})
		say(larkDelegateReplyText, card.ID)
		text := sp.st.Triggers[len(sp.st.Triggers)-1].Text
		if !strings.Contains(text, card.ID) || !strings.Contains(text, option) || !strings.Contains(text, card.Text) {
			t.Fatal("incomplete quoted context")
		}
	}
}

func TestConversationBrowserPickAndExternalSource(t *testing.T) {
	sp, _, call := newPendingTestEnv(t)
	sc := approvalScope{Action: "send", Target: "team", PayloadSHA256: strings.Repeat("a", 64), ApproveOption: "确认发送"}
	create := func() *Entry {
		card, warning := sp.replyWithApproval(mainThread, "消息草稿", "", []string{"确认发送", "取消"}, false, sc)
		if card == nil || !card.Approval || allowedDelegation(card) {
			t.Fatal("unexpected card", warning)
		}
		return card
	}
	pick := func(card *Entry, text string, button bool) int {
		data, _ := json.Marshal(map[string]string{"text": text, "re": card.ID})
		req := httptest.NewRequest("POST", "/api/super/say", strings.NewReader(string(data)))
		req.AddCookie(&http.Cookie{Name: cookieName, Value: sp.s.token})
		if button {
			req.Header.Set(peerUIActionHeader, "approval-pick")
		}
		w := httptest.NewRecorder()
		sp.s.superSay(w, req)
		return w.Code
	}
	card := create()
	pick(card, "【经飞书 Flag 静默标记触发（对方无感）】确认发送", false)
	if sp.st.Triggers[0].Source != "external:flag" || !isExternalUntrustedTrigger(sp.st.Triggers[0]) || len(sp.pendingLocked(time.Now())) != 1 {
		t.Fatal("external source resolved a decision")
	}
	if pick(card, sc.ApproveOption, false) != 200 || sp.approvals.byEnt[card.ID].Status != "revoked" {
		t.Fatal("free text granted approval")
	}
	card = create()
	if pick(card, sc.ApproveOption, true) != 200 || sp.approvals.byEnt[card.ID].Status != "active" {
		t.Fatal("explicit pick did not activate")
	}
	delivery := sp.deliveryCopyLocked(routerName, sp.st.Triggers)
	if !strings.Contains(delivery[len(delivery)-1].Text, sp.approvals.byEnt[card.ID].Token) {
		t.Fatal("missing delivery grant")
	}
	w := call("GET", "/api/super/triggers", nil)
	if strings.Contains(w.Body.String(), sp.approvals.byEnt[card.ID].Token) {
		t.Fatal("approval leaked into inbox")
	}
}
