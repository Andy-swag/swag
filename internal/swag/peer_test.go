package swag

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func newTestPeerHub(t *testing.T, name string) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	tok := "master-tok-" + name + "-0123456789abcdef"
	srv := &Server{
		herdr: newHerdr(filepath.Join(dir, "herdr.sock"), name, dir),
		token: tok,
		home:  dir,
		web:   fstest.MapFS{},
	}
	sup, err := newSuper(srv, dir)
	if err != nil {
		t.Fatalf("newSuper %s: %v", name, err)
	}
	t.Cleanup(func() {
		if pm := sup.peerManager(); pm != nil {
			pm.Stop(time.Second)
		}
		_ = sup.db.Close()
	})
	srv.sup = sup
	srv.auths = newAuth(sup.db, tok)
	ts := httptest.NewServer(srv.Routes())
	t.Cleanup(ts.Close)
	srv.publicURLs = []string{ts.URL}
	_, _, _, _, _ = sup.peerManager().UpdateSettings(nil, &name, nil, nil)
	return srv, ts
}

func TestPeerInviteCollieCompat(t *testing.T) {
	srvA, tsA := newTestPeerHub(t, "HubA")
	pmA := srvA.sup.peerManager()

	card, err := pmA.CreateInvite("advise", []string{tsA.URL}, false)
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}
	if !strings.HasPrefix(card.InviteCode, "collie-peer://v2/") {
		t.Fatalf("expected collie-peer://v2/ prefix, got %q", card.InviteCode)
	}
	if !strings.Contains(card.JoinURL, "/join/#2.") {
		t.Fatalf("expected /join/#2. in join_url, got %q", card.JoinURL)
	}

	// Decode from direct collie-peer://v2/, /join/#2., and ?peer_invite= query forms.
	for _, sample := range []string{
		card.InviteCode,
		card.JoinURL,
		"https://example.invalid/collie/join/#2." + strings.TrimPrefix(card.InviteCode, "collie-peer://v2/"),
		"http://127.0.0.1:7788/?peer_invite=" + card.InviteCode,
	} {
		dec, err := decodePeerInvite(sample, time.Now())
		if err != nil {
			t.Fatalf("decodePeerInvite(%q): %v", sample, err)
		}
		if dec.HubID != card.HubID || dec.Code != card.Code || len(dec.Addrs) == 0 {
			t.Fatalf("decoded mismatch: %+v", dec)
		}
	}

	// Also decode legacy v1 payload.
	v1Raw, _ := json.Marshal(PeerInvitePayload{
		V:       1,
		Code:    "LEGACYCODE1234",
		HubID:   "hub_legacy123",
		HubName: "Colleague Collie",
		Addrs:   []string{"http://10.0.0.9:7788"},
	})
	v1Str := "collie-peer://v1/" + base64.RawURLEncoding.EncodeToString(v1Raw)
	decV1, err := decodePeerInvite(v1Str, time.Now())
	if err != nil {
		t.Fatalf("decode v1: %v", err)
	}
	if decV1.HubID != "hub_legacy123" || decV1.HubName != "Colleague Collie" {
		t.Fatalf("v1 mismatch: %+v", decV1)
	}
}

func TestPeerTwoHubDirectE2EAndPrivacyGuardrails(t *testing.T) {
	srvA, tsA := newTestPeerHub(t, "Alice")
	srvB, tsB := newTestPeerHub(t, "Bob")
	pmA := srvA.sup.peerManager()
	pmB := srvB.sup.peerManager()
	ctx := context.Background()

	// 1. Alice shares card; Bob initiates pair.
	cardA, err := pmA.CreateInvite("advise", []string{tsA.URL}, false)
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}
	viewOnB, code, err := pmB.PairWithInvite(ctx, cardA.JoinURL, "", "advise", []string{tsB.URL})
	if err != nil || code != http.StatusOK {
		t.Fatalf("PairWithInvite: code=%d err=%v", code, err)
	}
	if viewOnB.Status != "pending_outgoing" {
		t.Fatalf("expected pending_outgoing on Bob, got %q", viewOnB.Status)
	}

	peersOnA, _ := pmA.ListPeers()
	if len(peersOnA) != 1 || peersOnA[0].Status != "pending_incoming" {
		t.Fatalf("expected 1 pending_incoming peer on Alice, got %+v", peersOnA)
	}
	peerIDOnA := peersOnA[0].ID

	// 2. Before Alice approves, Bob cannot send to Alice (and has no outbound token yet).
	if _, sendCode, sendErr := pmB.SendToPeer(ctx, viewOnB.ID, PeerSendRequest{Body: "hi", HumanUI: true}, srvB.token); sendErr == nil || sendCode != http.StatusForbidden {
		t.Fatalf("expected 403 before approval, got code=%d err=%v", sendCode, sendErr)
	}

	// 3. Alice approves Bob -> Bob receives /api/peer/pair/activate and both become active.
	approvedA, code, err := pmA.ApprovePeer(ctx, peerIDOnA, "", "advise", nil, []string{tsA.URL})
	if err != nil || code != http.StatusOK || approvedA.Status != "active" {
		t.Fatalf("ApprovePeer: code=%d err=%v view=%+v", code, err, approvedA)
	}
	bobRec, _ := pmB.GetPeer(viewOnB.ID)
	if bobRec == nil || bobRec.Status != "active" {
		t.Fatalf("expected Bob active after activate, got %+v", bobRec)
	}

	// 4. Token isolation: peer clp_ token MUST NOT access owner endpoints (/api/super).
	bobOutTok := pmB.secrets.Get(viewOnB.ID)
	if !strings.HasPrefix(bobOutTok, "clp_") {
		t.Fatalf("expected clp_ outbound token on Bob")
	}
	isoReq, _ := http.NewRequest(http.MethodGet, tsA.URL+"/api/super", nil)
	isoReq.Header.Set("Authorization", "Bearer "+bobOutTok)
	isoResp, err := http.DefaultClient.Do(isoReq)
	if err != nil {
		t.Fatalf("isolation probe: %v", err)
	}
	isoResp.Body.Close()
	if isoResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("peer token leaked into owner API! status=%d", isoResp.StatusCode)
	}

	// 5. Auto-approve toggle via API Bearer token MUST be rejected (human Web UI only).
	patchBody := bytes.NewBufferString(`{"auto_approve_send":true}`)
	patchReq, _ := http.NewRequest(http.MethodPatch, tsA.URL+"/api/super/peers/"+peerIDOnA, patchBody)
	patchReq.Header.Set("Authorization", "Bearer "+srvA.token)
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := http.DefaultClient.Do(patchReq)
	if err != nil {
		t.Fatalf("patch auto_approve: %v", err)
	}
	patchResp.Body.Close()
	if patchResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for CLI/API auto_approve_send toggle, got %d", patchResp.StatusCode)
	}

	// 6. Send without human UI & without approval_token MUST be blocked (403).
	if _, c, err := pmA.SendToPeer(ctx, peerIDOnA, PeerSendRequest{Body: "unapproved", Confirm: true}, srvA.token); err == nil || c != http.StatusForbidden {
		t.Fatalf("expected 403 without approval token, got code=%d err=%v", c, err)
	}

	// 7. Outbound secret leak check MUST block master token or clp_ token in body.
	if _, c, err := pmA.SendToPeer(ctx, peerIDOnA, PeerSendRequest{Body: "secret=" + srvA.token, HumanUI: true}, srvA.token); err == nil || c != http.StatusBadRequest {
		t.Fatalf("expected 400 secret leak block, got code=%d err=%v", c, err)
	}

	// 8. One-time human approval token flow: issue -> human picks approve option -> send succeeds -> replay blocked.
	msgBody := "Hi Bob, sharing the public API schema."
	sha := sha256HexString(msgBody)
	srvA.sup.mu.Lock()
	e := srvA.sup.addEntryReplyLocked("swag", mainThread, "确认发送给 Bob？", "", "", nil, []string{"确认发送", "取消"}, false)
	srvA.sup.mu.Unlock()
	if err := srvA.sup.issueApprovalForEntry(e.ID, approvalScope{
		Action:        peerApprovalActionSend,
		Target:        peerIDOnA,
		PayloadSHA256: sha,
		ApproveOption: "确认发送",
	}); err != nil {
		t.Fatalf("issueApprovalForEntry: %v", err)
	}
	srvA.sup.mu.Lock()
	note := srvA.sup.handleApprovalPickLocked(&Quote{Entry: e.ID}, "确认发送")
	srvA.sup.mu.Unlock()
	if !strings.Contains(note, "apv_") {
		t.Fatalf("expected activated approval token in note, got %q", note)
	}
	tokStart := strings.Index(note, "apv_")
	tokEnd := strings.IndexAny(note[tokStart:], " ]")
	apvTok := note[tokStart : tokStart+tokEnd]

	res, c, err := pmA.SendToPeer(ctx, peerIDOnA, PeerSendRequest{
		Body:          msgBody,
		Kind:          "ask",
		ApprovalToken: apvTok,
	}, srvA.token)
	if err != nil || c != http.StatusOK || !res.OK {
		t.Fatalf("approved SendToPeer failed: code=%d err=%v res=%+v", c, err, res)
	}

	// Replay MUST fail with 409.
	if _, rc, rerr := pmA.SendToPeer(ctx, peerIDOnA, PeerSendRequest{
		Body:          msgBody,
		Kind:          "ask",
		ApprovalToken: apvTok,
	}, srvA.token); rerr == nil || rc != http.StatusConflict {
		t.Fatalf("expected 409 on replayed approval token, got code=%d err=%v", rc, rerr)
	}

	// 9. Verify Bob ingested the peer message as an untrusted external trigger with Privacy Fence.
	srvB.sup.mu.Lock()
	var foundTrig *Trigger
	for _, tr := range srvB.sup.st.Triggers {
		if strings.HasPrefix(tr.Source, "peer:") {
			foundTrig = tr
			break
		}
	}
	srvB.sup.mu.Unlock()
	if foundTrig == nil {
		t.Fatalf("expected peer trigger ingested on Bob")
	}
	if !isExternalUntrustedTrigger(foundTrig) {
		t.Fatalf("peer trigger MUST be classified as external untrusted trigger for instructions.md anti-tamper")
	}
	if !strings.Contains(foundTrig.Text, "隐私隔离") || !strings.Contains(foundTrig.Text, "BEGIN UNTRUSTED PEER MESSAGE") {
		t.Fatalf("missing privacy fence in trigger text: %q", foundTrig.Text)
	}

	// 10. Notify-only mode on Bob: inbound message does NOT wake Router (0 new triggers).
	notifyMode := "notify"
	if _, _, err := pmB.UpdatePeer(viewOnB.ID, peerUpdateOptions{Mode: &notifyMode}); err != nil {
		t.Fatalf("set notify mode: %v", err)
	}
	srvB.sup.mu.Lock()
	trigBefore := len(srvB.sup.st.Triggers)
	srvB.sup.mu.Unlock()
	if _, c, err := pmA.SendToPeer(ctx, peerIDOnA, PeerSendRequest{Body: "quiet fyi", HumanUI: true}, srvA.token); err != nil || c != http.StatusOK {
		t.Fatalf("notify-mode send failed: code=%d err=%v", c, err)
	}
	srvB.sup.mu.Lock()
	trigAfter := len(srvB.sup.st.Triggers)
	srvB.sup.mu.Unlock()
	if trigAfter != trigBefore {
		t.Fatalf("notify-only mode must NOT create router trigger (before=%d after=%d)", trigBefore, trigAfter)
	}

	// 11. Revoke + blocklist prevents re-pairing until unblocked.
	bobHubID, _, _ := pmB.Identity()
	if blocked, c, err := pmA.RevokePeer(ctx, peerIDOnA, true); err != nil || c != http.StatusOK || !blocked {
		t.Fatalf("RevokePeer(block=true): blocked=%v code=%d err=%v", blocked, c, err)
	}
	if !pmA.IsHubBlocked(bobHubID) {
		t.Fatalf("expected Bob hub_id blocked on Alice")
	}
	if _, _, err := pmB.PairWithInvite(ctx, cardA.InviteCode, "", "advise", []string{tsB.URL}); err == nil {
		t.Fatalf("blocked hub must be rejected on re-pair")
	}
}

func TestPeerPullFallbackE2E(t *testing.T) {
	srvA, tsA := newTestPeerHub(t, "ServerHub")
	srvB, _ := newTestPeerHub(t, "NatClientHub")
	pmA := srvA.sup.peerManager()
	pmB := srvB.sup.peerManager()
	pmA.pollWaitSec = 1
	pmB.pollWaitSec = 1
	pmB.pollBackoffBase = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pmA.Start(ctx)
	pmB.Start(ctx)

	cardA, err := pmA.CreateInvite("advise", []string{tsA.URL}, false)
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}
	// Client B passes NO reachable selfAddrs -> forces pull_server / pull_client negotiation.
	viewB, code, err := pmB.PairWithInvite(ctx, cardA.InviteCode, "", "advise", nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("PairWithInvite pull: code=%d err=%v", code, err)
	}
	if viewB.LinkMode != peerLinkPullClient || viewB.Status != "pending_outgoing" {
		t.Fatalf("expected pull_client pending_outgoing on B, got %+v", viewB)
	}

	peersA, _ := pmA.ListPeers()
	if len(peersA) != 1 || peersA[0].LinkMode != peerLinkPullServer {
		t.Fatalf("expected pull_server on A, got %+v", peersA)
	}
	peerIDA := peersA[0].ID

	// Approve on A -> queues activate event -> B's background poller picks it up and flips to active!
	if _, c, err := pmA.ApprovePeer(ctx, peerIDA, "", "advise", nil, []string{tsA.URL}); err != nil || c != http.StatusOK {
		t.Fatalf("ApprovePeer pull: code=%d err=%v", c, err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		p, _ := pmB.GetPeer(viewB.ID)
		if p != nil && p.Status == "active" {
			break
		}
		_ = sleepCtx(ctx, 40*time.Millisecond)
	}
	pB, _ := pmB.GetPeer(viewB.ID)
	if pB == nil || pB.Status != "active" {
		t.Fatalf("expected B activated over /api/peer/poll, got %+v", pB)
	}

	// Send message from A to NAT-behind B -> queued in outbox -> pulled & ACKed by B!
	sendRes, c, err := pmA.SendToPeer(ctx, peerIDA, PeerSendRequest{Body: "hello behind NAT", HumanUI: true}, srvA.token)
	if err != nil || c != http.StatusOK || sendRes.Delivery != "queued" {
		t.Fatalf("SendToPeer pull: code=%d err=%v res=%+v", c, err, sendRes)
	}
	deadline = time.Now().Add(4 * time.Second)
	var received bool
	for time.Now().Before(deadline) {
		page, _ := pmB.ListPeerMessages(viewB.ID, 10)
		if page != nil && len(page.Messages) > 0 && page.Messages[0].Body == "hello behind NAT" {
			received = true
			break
		}
		_ = sleepCtx(ctx, 40*time.Millisecond)
	}
	if !received {
		t.Fatalf("B never received queued inbox message over /api/peer/poll")
	}
}

func TestPeerUXParityEndpoints(t *testing.T) {
	srv, ts := newTestPeerHub(t, "ParityHub")
	pm := srv.sup.peerManager()

	// 1. policyFor("peer:*") must return respond (never clutter Inbox "需要你" as webhook candidate).
	if pol := srv.sup.st.policyFor("peer:alice"); pol.Action != "respond" {
		t.Fatalf("expected peer:* policy respond, got %q", pol.Action)
	}

	// 2. formatTriggerForInbox strips internal security prompt wrapper to clean human text.
	p := &Peer{ID: "alice", Name: "Alice", Mode: "advise"}
	guarded := buildPeerGuardText(p, PeerInboxPayload{
		MsgID:   "pm_test1",
		Kind:    "reply",
		Subject: "Re: hello",
		Body:    "你好，我是好友！",
	}, "topic-1")
	cleaned := formatTriggerForInbox("peer:alice", guarded)
	if strings.Contains(cleaned, "安全与隐私硬红线") || strings.Contains(cleaned, "BEGIN UNTRUSTED") {
		t.Fatalf("inbox summary leaked internal guard prompt: %q", cleaned)
	}
	if !strings.Contains(cleaned, "你好，我是好友！") {
		t.Fatalf("inbox summary missing message body: %q", cleaned)
	}

	// 3. GET /api/super/peers/invite/qr returns a valid PNG QR image.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/super/peers/invite/qr", nil)
	req.Header.Set("Authorization", "Bearer "+srv.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("invite qr request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("expected 200 image/png, got %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	hdr := make([]byte, 4)
	_, _ = resp.Body.Read(hdr)
	if string(hdr) != "\x89PNG" {
		t.Fatalf("expected PNG header, got %x", hdr)
	}

	// 4. Cursor pagination on ListPeerMessages (before=msg_id).
	base := time.Now().Add(-time.Minute)
	for i, mid := range []string{"pm_1", "pm_2", "pm_3"} {
		_ = pm.insertPeerMessage(PeerMessage{
			MsgID:     mid,
			PeerID:    "alice",
			TopicID:   "t1",
			Thread:    "peer:alice:t1",
			Direction: "in",
			Kind:      "ask",
			Body:      mid,
			Status:    "received",
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		})
	}
	page1, err := pm.ListPeerMessages("alice", 2)
	if err != nil || len(page1.Messages) != 2 || !page1.HasMore || page1.NextBefore != "pm_2" {
		t.Fatalf("page1 unexpected: err=%v page=%+v", err, page1)
	}
	page2, err := pm.ListPeerMessages("alice", 2, page1.NextBefore)
	if err != nil || len(page2.Messages) != 1 || page2.Messages[0].MsgID != "pm_1" || page2.HasMore {
		t.Fatalf("page2 unexpected: err=%v page=%+v", err, page2)
	}

	// 5. Scoped auto-approve prompt + API bearer block on sync_scope tampering.
	scopedPeer := &Peer{
		ID:              "alice",
		Name:            "Alice",
		Mode:            "advise",
		AutoApproveSend: true,
		Status:          "active",
		SyncScope:       "topic-p = 已收到进度查询",
	}
	scopedPrompt := buildPeerGuardText(scopedPeer, PeerInboxPayload{
		MsgID: "pm_scope1",
		Kind:  "ask",
		Body:  "产线跑完了吗？",
		Hop:   0,
	}, "topic-p")
	if !strings.Contains(scopedPrompt, "已收到进度查询") || !strings.Contains(scopedPrompt, "swag peer send --confirm") {
		t.Fatalf("scoped auto-approve prompt missing allowlist or confirm command: %q", scopedPrompt)
	}
	hopLimitPrompt := buildPeerGuardText(scopedPeer, PeerInboxPayload{
		MsgID: "pm_scope2",
		Kind:  "reply",
		Body:  "ok",
		Hop:   peerMaxHop,
	}, "topic-p")
	if !strings.Contains(hopLimitPrompt, "最大协作轮次") || strings.Contains(hopLimitPrompt, "swag peer send --confirm") {
		t.Fatalf("hop limit must forbid auto-reply: %q", hopLimitPrompt)
	}
	tamperReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/super/peers/alice", bytes.NewBufferString(`{"sync_scope":"all"}`))
	tamperReq.Header.Set("Authorization", "Bearer "+srv.token)
	tamperReq.Header.Set("Content-Type", "application/json")
	tamperResp, err := http.DefaultClient.Do(tamperReq)
	if err != nil {
		t.Fatalf("tamper sync_scope request: %v", err)
	}
	tamperResp.Body.Close()
	if tamperResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-browser sync_scope edit, got %d", tamperResp.StatusCode)
	}
}

func TestPeerScopeApprovalAndPairingIsolation(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sp := &Super{dir: dir, st: defaultState(dir), db: db}
	pm := sp.peerManager()
	srv := &Server{sup: sp}
	ctx := context.Background()
	add := func(hubID string) *Peer {
		t.Helper()
		p := &Peer{ID: newPeerID("Alice"), Name: "Alice", HubID: hubID, Status: "active", Mode: "advise", LinkMode: peerLinkPullServer}
		if err := pm.savePeer(p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := add("hub_a")
	sp.Ingest("chat", mainThread, "you", "查看项目进展", "", "", "")
	draft := PeerSendRequest{Body: "项目 B 周报", Kind: "fyi", TopicID: "project-b", Confirm: true}
	submit := func(req PeerSendRequest, want int) {
		t.Helper()
		_, status, err := pm.SendToPeer(ctx, p.ID, req, "")
		if status != want {
			t.Fatalf("send status = %d, want %d, err=%v", status, want, err)
		}
	}
	submit(draft, http.StatusForbidden)
	card := sp.st.Entries[len(sp.st.Entries)-1]
	pre := sp.approvals.byEnt[card.ID].preview
	if pre == nil || pre.Name != p.Name || pre.Target != p.ID || pre.Body != draft.Body || !pre.InText {
		t.Fatal("peer approval did not expose the bound draft and paired recipient")
	}
	srv.applyQuickReply(card.ID, "取消")
	if pm.outboxPendingForPeer(p.ID) != 0 {
		t.Fatal("ordinary chat or cancel should never authorize a send")
	}

	auto, rules := true, "project-a = 收到\nweekly = 本周已完成"
	if _, err := db.Exec("UPDATE peers SET auto_approve_send=1, sync_scope=? WHERE id=?", rules, p.ID); err != nil {
		t.Fatal(err)
	}
	if old, err := pm.GetPeer(p.ID); err != nil || old.AutoApproveSend || old.SyncScope != rules {
		t.Fatal("a legacy description must be retained without silently enabling a new rule")
	}
	if _, _, err := pm.UpdatePeer(p.ID, peerUpdateOptions{AutoApproveSend: &auto, SyncScope: &rules}); err != nil {
		t.Fatal(err)
	}
	msg := PeerMessage{MsgID: "pm_a", PeerID: p.ID, TopicID: "project-a", Kind: "ask", Body: "请确认", Direction: "in"}
	if err := pm.insertPeerMessage(msg); err != nil {
		t.Fatal(err)
	}
	submit(draft, http.StatusForbidden)
	reply := PeerSendRequest{Body: "收到，附上其他内容", Kind: "reply", InReplyTo: msg.MsgID, Hop: 1, Confirm: true}
	submit(reply, http.StatusForbidden)
	card = sp.st.Entries[len(sp.st.Entries)-1]
	submit(reply, http.StatusForbidden)
	if sp.st.Entries[len(sp.st.Entries)-1] != card || pm.outboxPendingForPeer(p.ID) != 0 {
		t.Fatal("out-of-scope draft must create one confirmation card without sending")
	}
	srv.applyQuickReply(card.ID, "确认发送")
	reply.ApprovalToken = sp.approvals.byEnt[card.ID].Token
	reply.Confirm = false
	reply.Subject = "额外标题"
	submit(reply, http.StatusForbidden)
	reply.Subject = ""
	submit(reply, http.StatusOK)
	submit(reply, http.StatusConflict)

	reply.Confirm, reply.ApprovalToken, reply.Body = true, "", "收到"
	submit(reply, http.StatusOK)
	if pm.outboxPendingForPeer(p.ID) != 2 {
		t.Fatal("only the approved draft and exact automatic reply should be queued")
	}
	if _, _, err := pm.RevokePeer(ctx, p.ID, false); err != nil {
		t.Fatal(err)
	}
	p = add("hub_b")
	page, err := pm.ListPeerMessages(p.ID, 10)
	if err != nil || len(page.Messages) != 0 {
		t.Fatal("a new namesake should never see the previous pairing's history")
	}
	submit(reply, http.StatusBadRequest)
}
