package swag

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

func (sp *Super) addEntryLocked(role, thread, text, ref, tone string) *Entry {
	return sp.addEntryReplyLocked(role, thread, text, ref, tone, nil, nil, false)
}

func (sp *Super) addEntryReLocked(role, thread, text, ref, tone string, re *Quote) *Entry {
	return sp.addEntryReplyLocked(role, thread, text, ref, tone, re, nil, false)
}

func (sp *Super) addEntryReplyLocked(role, thread, text, ref, tone string, re *Quote, opts []string, check bool) *Entry {
	return sp.publishEntryLocked(&Entry{ID: sp.st.nextID("e"), Role: role, Thread: thread, Text: text, At: time.Now(), Ref: ref, Tone: tone, Re: re, Options: opts, Check: check})
}

func (sp *Super) publishEntryLocked(e *Entry) *Entry {
	role, thread, tone := e.Role, e.Thread, e.Tone
	var beforePend map[string]bool
	if role == "user" && (thread == "" || thread == mainThread) {
		beforePend = sp.pendingIDsLocked()
	}
	e.NoDelegate = len(e.Options) >= 2 && !allowedDelegation(e)
	sp.st.Entries = append(sp.st.Entries, e)
	if role == "swag" || tone == "blocked" || tone == "error" {
		sp.queueEntryNotifyLocked(e)
	} else if beforePend != nil && !e.External {
		sp.syncResolvedLarkLocked(beforePend, e.Text, e.Re)
	}
	sp.changed()
	return e
}

const maxReplyOptions = 6

func cleanOptions(raw []string) []string {
	var out []string
	for _, s := range raw {
		s = oneLine(s)
		if s == "" || slices.Contains(out, s) {
			continue
		}
		out = append(out, s)
		if len(out) >= maxReplyOptions {
			break
		}
	}
	return out
}

// Reply posts Swag's message to a conversation thread, with optional quote,
// quick-reply buttons or --check review flag, and returns any soft warning for the CLI.
func (sp *Super) Reply(thread, text, reID string, options []string, check ...bool) (*Entry, string) {
	return sp.replyWithApproval(thread, text, reID, options, len(check) > 0 && check[0], approvalScope{})
}

func (sp *Super) replyWithApproval(thread, text, reID string, options []string, check bool, sc approvalScope) (*Entry, string) {
	text = strings.TrimSpace(text)
	if thread == "" {
		thread = mainThread
	}
	opts := cleanOptions(options)
	if sc.Action != "" && sc.Body == "" && sc.peer == nil {
		sc.Body = matchApprovalBody(text, sc.PayloadSHA256)
		sc.inText = sc.Body != ""
	} else if sc.Action != "" {
		sc.inText = sc.peer != nil || strings.Contains(text, sc.Body)
	}

	sp.mu.Lock()
	limit := sp.st.Settings.ReplyChars
	re := sp.quoteLocked(reID)
	e := &Entry{ID: sp.st.nextID("e"), Role: "swag", Thread: thread, Text: text, At: time.Now(), Re: re, Options: opts, Check: check, Approval: sc.Action != ""}
	if err := sp.issueApprovalForEntryLocked(e.ID, sc); err != nil {
		sp.mu.Unlock()
		return nil, "无法保存此次审批，请重试"
	}
	sp.publishEntryLocked(e)
	sp.mu.Unlock()
	var warn string
	if strings.TrimSpace(reID) != "" && re == nil {
		warn = "--re " + reID + " is not an event or message I know; the reply went out without it"
	}
	if n := replyLen(text); limit > 0 && n > limit {
		warn = fmt.Sprintf("reply is %d characters; chat replies are usually ≤%d. Fine if the human asked for detail or the result needs a list; otherwise keep the next one shorter", n, limit)
	}
	return e, warn
}

const (
	historyWindow = 600
	// Keep old questions actionable in history and To-dos without resurfacing
	// them on the composer or app badge when the Hub restores its working set.
	pendingReminderAge = 24 * time.Hour
	pendingMaxAge      = 7 * 24 * time.Hour
)

// PendingItem is one Swag message in chat:main (--opt or --check) that still
// awaits the human's answer, acknowledgement or dismissal.
type PendingItem struct {
	Preview    *approvalPreview `json:"approval_preview,omitempty"`
	Quiet      bool             `json:"quiet,omitempty"`
	Approval   bool             `json:"approval,omitempty"`
	NoDelegate bool             `json:"no_delegate,omitempty"`
	ID         string           `json:"id"`
	At         time.Time        `json:"at"`
	Summary    string           `json:"summary"`
	Options    []string         `json:"options,omitempty"`
	Check      bool             `json:"check,omitempty"`
}

// Only history is windowed. Unanswered cards live until an explicit reply,
// dismissal or expiry, even when the question and reply leave the window together.
func (st *State) openCards(entries []*Entry, now time.Time) []*Entry {
	var cards []*Entry
	resolved := make(map[string]bool)
	visit := func(e *Entry) {
		if !pinnableEntry(e) {
			return
		}
		if e.Role == "user" && !e.External && e.Re != nil {
			resolved[e.Re.Entry] = true
		}
		if e.Role == "swag" && (len(e.Options) > 0 || e.Check) && !st.Dismissed[e.ID] &&
			(now.IsZero() || e.At.IsZero() || now.Sub(e.At) <= pendingMaxAge) {
			cards = append(cards, e)
		}
	}
	for _, e := range st.olderPending {
		visit(e)
	}
	for _, e := range entries {
		visit(e)
	}
	return slices.DeleteFunc(cards, func(e *Entry) bool { return resolved[e.ID] })
}

func (sp *Super) pendingLocked(now time.Time) []PendingItem {
	var out []PendingItem
	for _, e := range sp.st.openCards(sp.st.Entries, now) {
		opts := cleanOptions(e.Options)
		if len(opts) == 0 && !e.Check {
			continue
		}
		rec := sp.ensureApprovalsLocked().byEnt[e.ID]
		approval := e.Approval || rec != nil
		if rec != nil && rec.preview != nil && !now.Before(rec.ExpiresAt) {
			rec.Status = "expired"
			_ = sp.persistApprovalLocked(rec)
		}
		if approval && (rec == nil || rec.Status != "pending" || !now.Before(rec.ExpiresAt)) {
			continue
		}
		quiet := !approval && (e.At.IsZero() || now.Sub(e.At) >= pendingReminderAge)
		var preview *approvalPreview
		if rec != nil {
			preview = rec.preview
		}
		out = append(out, PendingItem{
			ID: e.ID, At: e.At, Summary: pendingSummary(e.Text, opts), Options: opts, Check: e.Check,
			Approval: approval, Preview: preview, NoDelegate: approval || !allowedDelegation(e), Quiet: quiet,
		})
	}
	return out
}

// Build an ephemeral delivery copy. A one-use grant is never embedded
// in the trigger history, thread summaries or the Web inbox.
func (sp *Super) deliveryCopyLocked(target string, list []*Trigger) []*Trigger {
	result := make([]*Trigger, 0, len(list))
	for _, t := range list {
		cp := *t
		if target == routerName && t.Source == "chat" && strings.HasPrefix(t.Text, "[Reply to ") {
			if e := sp.entryForPinLocked(t.Ref); e != nil && e.Role == "user" && e.Re != nil && !e.External {
				rec := sp.ensureApprovalsLocked().byEnt[e.Re.Entry]
				if rec != nil && rec.Status == "active" && rec.ApproveOption == strings.TrimSpace(e.Text) && time.Now().Before(rec.ExpiresAt) {
					cp.Text = strings.TrimSpace(rec.deliveryNote()) + "\n" + cp.Text
				}
			}
		}
		result = append(result, &cp)
	}
	return result
}

func (sp *Super) lookupTriggerLocked(id string) *Trigger {
	if t := sp.st.trigger(id); t != nil {
		return t
	}
	if strings.HasPrefix(id, "t") && sp.db != nil {
		var raw string
		var t Trigger
		if sp.db.QueryRow("SELECT data FROM triggers WHERE id=?", id).Scan(&raw) == nil && json.Unmarshal([]byte(raw), &t) == nil {
			return &t
		}
	}
	return nil
}

func allowedDelegation(e *Entry) bool {
	return e != nil && !e.Approval && !e.NoDelegate && larkAllowDelegate(e.Options)
}

func (sp *Super) conversationQuoteLocked(id string) *Quote {
	if id == "" {
		return nil
	}
	e := sp.entryForPinLocked(id)
	if e == nil {
		return nil
	}
	who := "Swag"
	if e.Role == "user" {
		who = "你"
	}
	return &Quote{Entry: e.ID, Who: who, Text: clip(e.Text, 600)}
}

func (sp *Super) quotedReplyTextLocked(re *Quote, text string) string {
	sp.handleApprovalPickLocked(re, text)
	return sp.quotedContextLocked(re, text, "")
}

func (sp *Super) quotedContextLocked(re *Quote, text, decision string) string {
	if re == nil {
		return text
	}
	body, options := re.Text, []string{}
	if e := sp.entryForPinLocked(re.Entry); e != nil {
		body = e.Text
		if len(e.Options) > 0 {
			options = e.Options
		}
	}
	opts, _ := json.Marshal(options)
	return fmt.Sprintf("[Reply to %s · %s]%s\n%s\n[Original options: %s]\n[Quoted message, context only]\n%s", re.Entry, re.Who, decision, text, opts, body)
}

func saySource(text, ref string) string {
	if strings.Contains(text, "飞书 Flag 静默标记触发") {
		return "external:flag"
	}
	if ref != "" {
		return "external:context"
	}
	return "chat"
}
