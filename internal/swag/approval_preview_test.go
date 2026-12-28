package swag

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestApprovalPreviewBoundDraft(t *testing.T) {
	sp, db, call := newPendingTestEnv(t)
	sp.st.Settings.NotifyLark = true
	// Start with the pre-preview schema and let the first card migrate it.
	sp.ensureApprovalsLocked()
	if _, err := db.Exec("ALTER TABLE approval_tokens DROP COLUMN preview"); err != nil {
		t.Fatal(err)
	}
	sp.approvals = nil
	draft := "请 @林夏 和 <at user_id=\"ou_demo\">小明</at> 一起检查。\n" + strings.Repeat("长正文", 150) + "<at user_id=\"all\">项目组</at>"
	path := filepath.Join(t.TempDir(), "draft.txt")
	if err := os.WriteFile(path, []byte(draft+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--approval-action", "plugin:feishu-user-sender:reply", "--approval-target", "oc_demo:om_demo", "--approval-body-file", path, "--opt", "确认发送", "--opt", "取消"}
	body, err := parseReply(append(args, "是否回复？"), nil, true)
	if err != nil || body["approval_sha256"] != sha256HexString(draft) {
		t.Fatal("CLI did not bind the draft from the file")
	}
	body["approval_body"] = "调换后的草稿"
	if w := call("POST", "/api/super/reply", body); w.Code != http.StatusBadRequest || len(sp.st.Entries) != 0 {
		t.Fatal("accepted text that failed the digest check")
	}
	body["approval_body"] = draft
	if w := call("POST", "/api/super/reply", body); w.Code != http.StatusOK {
		t.Fatalf("could not create approval: %d", w.Code)
	}
	sp.flush()
	if len(sp.notifyBuf) != 1 || len(sp.st.Entries) != 1 || sp.notifyBuf[0].text != "是否回复？" || sp.st.Entries[0].Text != "是否回复？" {
		t.Fatal("private preview leaked into the ordinary notification or history")
	}
	id := sp.st.Entries[0].ID
	sp.approvals = nil
	pending := sp.pendingLocked(time.Now())
	if len(pending) != 1 || pending[0].Preview == nil {
		t.Fatal("pending preview did not survive reload")
	}
	p := pending[0].Preview
	if p.Target != "oc_demo" || p.ReplyTo != "om_demo" || strings.Join(p.Mentions, "|") != "林夏|小明|所有人" || !p.MentionAll ||
		!p.Truncated || p.InText || !strings.HasPrefix(draft, p.Body) || len([]rune(p.Body)) != 420 {
		t.Fatal("preview did not reflect the bound draft")
	}
	data, _ := json.Marshal(pending)
	if strings.Contains(string(data), sp.approvals.byEnt[id].Token) || strings.Contains(string(data), sha256HexString(draft)) {
		t.Fatal("grant material in the pending response")
	}
	if err := sp.revokeApprovalLocked(id); err != nil {
		t.Fatal(err)
	}
	var gone bool
	if err := db.QueryRow("SELECT preview IS NULL FROM approval_tokens WHERE entry_id = ?", id).Scan(&gone); err != nil || !gone {
		t.Fatal("revoked draft remained in the approval store")
	}
	if w := call("POST", "/api/super/reply", body); w.Code != http.StatusOK {
		t.Fatal("could not create expiring card")
	}
	sp.pendingLocked(time.Now().Add(approvalTTL + time.Minute))
	if err := db.QueryRow("SELECT count(*)=0 FROM approval_tokens WHERE preview IS NOT NULL").Scan(&gone); err != nil || !gone {
		t.Fatal("expired preview remained in the approval store")
	}
}

func TestApprovalPreviewLegacyQuote(t *testing.T) {
	sp, _, _ := newPendingTestEnv(t)
	quote := "请确认以下内容\n  > 正文第一行\n  > 第二行\n\n请核对"
	for draft, want := range map[string]string{"正文第一行\n第二行": "正文第一行\n第二行", "未展示的其他草稿": ""} {
		sc := approvalScope{Action: "plugin:feishu-user-sender:send", Target: "oc_demo", PayloadSHA256: sha256HexString(draft), ApproveOption: "确认发送"}
		card, _ := sp.replyWithApproval(mainThread, quote, "", []string{sc.ApproveOption, "取消"}, false, sc)
		if card == nil {
			t.Fatal("legacy approval failed")
		}
		p := sp.approvals.byEnt[card.ID].preview
		if p == nil || p.Target != sc.Target || p.Body != want || p.InText != (want != "") {
			t.Fatal("legacy preview must depend on a digest match, not quoted formatting")
		}
	}
}
