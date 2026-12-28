package swag

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Each line is a topic ID and the exact text the owner allows in a reply.
// Prose from older settings cannot establish permission to send.
func peerReplyRules(scope string) map[string]string {
	if len([]rune(scope)) > 400 {
		return nil
	}
	rules := map[string]string{}
	for _, line := range strings.Split(scope, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !peerTopicRe.MatchString(key) || value == "" || rules[key] != "" {
			return nil
		}
		rules[key] = value
	}
	return rules
}

func (p *Peer) allowedPeerReply(topic string) string {
	if !p.AutoApproveSend || p.Mode == "notify" || p.Status != "active" {
		return ""
	}
	return peerReplyRules(p.SyncScope)[topic]
}

// peerScopeAllowsDraft returns true when the owner explicitly enabled A2A
// auto-reply in Web UI with a non-empty sync_scope:
//   - If sync_scope parses as exact "topic = fixed_reply" rules, enforce strict
//     topic and verbatim body match.
//   - Otherwise (natural-language scope allowlist set by the owner in Web UI),
//     allow replies to non-ack inbound messages on the same topic (outbound
//     secret-leak scanning and rate limiting still apply).
func (p *Peer) peerScopeAllowsDraft(draft PeerInboxPayload, prev *PeerMessage) bool {
	if !p.AutoApproveSend || p.Mode == "notify" || p.Status != "active" || strings.TrimSpace(p.SyncScope) == "" {
		return false
	}
	if prev == nil || prev.Kind == "ack" || draft.Kind != "reply" || draft.Hop != prev.Hop+1 || draft.TopicID != prev.TopicID {
		return false
	}
	if rules := peerReplyRules(p.SyncScope); len(rules) > 0 {
		return draft.Subject == "" && draft.Body == rules[draft.TopicID]
	}
	return true
}

// The plain ask form retains the published sha256(body) contract. For a reply
// or a custom envelope, also bind every caller-controlled field on the wire.
func peerApprovalSHA(draft PeerInboxPayload) string {
	if draft.Kind == "ask" && draft.InReplyTo == "" && draft.TopicID == "" && draft.Subject == "" && draft.Hop == 0 {
		return sha256HexString(draft.Body)
	}
	b, _ := json.Marshal(draft)
	return sha256HexString(string(b))
}

func (pm *PeerManager) requestPeerApproval(p *Peer, draft PeerInboxPayload) (int, error) {
	if pm.sp == nil {
		return http.StatusInternalServerError, fmt.Errorf("审批服务不可用，未发送")
	}
	// Repeated CLI attempts for the same draft should not duplicate pending cards.
	digest := peerApprovalSHA(draft)
	pm.approvalMu.Lock()
	defer pm.approvalMu.Unlock()
	pm.sp.mu.Lock()
	var card string
	for _, rec := range pm.sp.ensureApprovalsLocked().byEnt {
		if rec.Action == peerApprovalActionSend && rec.Target == p.ID && rec.PayloadSHA256 == digest &&
			(rec.Status == "pending" || rec.Status == "active") && time.Now().Before(rec.ExpiresAt) {
			card = rec.EntryID
			break
		}
	}
	pm.sp.mu.Unlock()
	if card == "" {
		text := fmt.Sprintf("请确认是否向好友「%s」(%s) 发送以下消息（%s）", oneLine(p.Name), p.ID, draft.Kind)
		if draft.TopicID != "" {
			text += "\n话题：" + draft.TopicID
		}
		if draft.InReplyTo != "" {
			text += "\n回复消息：" + draft.InReplyTo
		}
		if draft.Subject != "" {
			text += "\n标题：" + draft.Subject
		}
		sc := approvalScope{Action: peerApprovalActionSend, Target: p.ID, PayloadSHA256: digest, ApproveOption: "确认发送"}
		sc.peer = &approvalPreview{Name: oneLine(p.Name), ReplyTo: draft.InReplyTo, Body: draft.Body}
		e, _ := pm.sp.replyWithApproval(mainThread, text+"\n\n"+draft.Body, "", []string{sc.ApproveOption, "取消"}, false, sc)
		if e == nil {
			return http.StatusInternalServerError, fmt.Errorf("无法保存确认卡，未发送")
		}
		card = e.ID
	}
	return http.StatusForbidden, &peerCodedError{
		code: "approval_required",
		msg:  fmt.Sprintf("未发送。已在主对话创建确认卡 %s，无需重复询问。仅在主人点选「确认发送」后，保持原参数和正文不变，使用 --approval-token 替代 --confirm 发送。", card),
	}
}

func (pm *PeerManager) authorizePeerDraft(p *Peer, draft PeerInboxPayload, prev *PeerMessage, req PeerSendRequest, now time.Time) (int, error) {
	if req.HumanUI {
		return http.StatusOK, nil
	}
	if tok := strings.TrimSpace(req.ApprovalToken); tok != "" {
		return pm.consumePeerApprovalToken(tok, p.ID, peerApprovalSHA(draft))
	}
	if !req.Confirm {
		return http.StatusForbidden, fmt.Errorf("未发送。请使用 --confirm 提交草稿，或用 --approval-token 发送主人已确认的草稿")
	}
	if !p.peerScopeAllowsDraft(draft, prev) && (pm.sp == nil || !pm.sp.hasFreshHumanSendTurn(now)) {
		return pm.requestPeerApproval(p, draft)
	}
	if allowed, wait := pm.allowAutoSend(p.ID, now); !allowed {
		return http.StatusTooManyRequests, &peerCodedError{
			code: peerErrCodeAutoRateLimit,
			msg:  fmt.Sprintf("已触发免确认发信频控（5 分钟内上限 %d 次），请 %d 秒后重试或请主人手动确认", peerAutoSendMaxPerWin, int(wait.Seconds())+1),
		}
	}
	return http.StatusOK, nil
}

func (pm *PeerManager) consumePeerApprovalToken(tok, peerID, payloadSHA string) (int, error) {
	if pm.sp == nil {
		return http.StatusInternalServerError, fmt.Errorf("approval store unavailable")
	}
	pm.sp.mu.Lock()
	defer pm.sp.mu.Unlock()
	st := pm.sp.ensureApprovalsLocked()
	rec := st.byTok[tok]
	if rec == nil || subtle.ConstantTimeCompare([]byte(rec.Token), []byte(tok)) != 1 {
		return http.StatusForbidden, fmt.Errorf("未找到有效的一次性外发审批令牌，请先向主人发起确认卡片")
	}
	if rec.Status == "consumed" {
		return http.StatusConflict, fmt.Errorf("该审批令牌已使用，不能重复外发")
	}
	if rec.Status != "active" || pm.sp.st.Dismissed[rec.EntryID] {
		return http.StatusForbidden, fmt.Errorf("审批令牌尚未获主人点击激活（当前状态：%s）", rec.Status)
	}
	now := pm.now()
	if now.After(rec.ExpiresAt) {
		rec.Status = "revoked"
		pm.sp.persistApprovalLocked(rec)
		return http.StatusForbidden, fmt.Errorf("审批令牌已过期，请重新请主人确认")
	}
	if rec.Action != peerApprovalActionSend || rec.Target != peerID ||
		subtle.ConstantTimeCompare([]byte(rec.PayloadSHA256), []byte(payloadSHA)) != 1 {
		return http.StatusForbidden, fmt.Errorf("审批令牌与目标好友或消息内容不匹配，已拦截外发")
	}
	if err := pm.sp.consumeApprovalLocked(rec, now); err != nil {
		return http.StatusInternalServerError, fmt.Errorf("保存审批状态失败，未发送")
	}
	return http.StatusOK, nil
}
