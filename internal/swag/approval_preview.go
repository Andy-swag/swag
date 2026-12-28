package swag

import (
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Only the pending card gets this projection. It never becomes an Entry,
// router input, webhook, or Lark notification.
type approvalPreview struct {
	Action     string   `json:"action"`
	Target     string   `json:"target,omitempty"`
	Name       string   `json:"name,omitempty"`
	ReplyTo    string   `json:"reply_to,omitempty"`
	Body       string   `json:"body,omitempty"`
	InText     bool     `json:"in_text,omitempty"`
	Mentions   []string `json:"mentions,omitempty"`
	MentionAll bool     `json:"mention_all,omitempty"`
	Truncated  bool     `json:"truncated,omitempty"`
}

const maxApprovalBody = 64 << 10

func validPreviewBody(body string) bool {
	return len(body) <= maxApprovalBody && strings.TrimSpace(body) != "" && utf8.ValidString(body) && !strings.ContainsRune(body, 0)
}

func readApprovalBody(path string) (string, error) {
	f, err := os.Open(strings.TrimPrefix(path, "@"))
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxApprovalBody+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxApprovalBody || !validPreviewBody(string(b)) {
		return "", errors.New("审批正文须为非空 UTF-8 文本，最多 64 KiB")
	}
	// Match approve-human --body-file.
	return strings.TrimSpace(string(b)), nil
}

// Existing senders put the draft in the card itself or in a Markdown
// blockquote. Only accept a complete byte-for-byte digest match.
func matchApprovalBody(text, digest string) string {
	if !validPreviewBody(text) {
		return ""
	}
	if sha256HexString(text) == digest {
		return text
	}
	var quoted []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimLeft(line, " \t")
		if !strings.HasPrefix(line, ">") {
			continue
		}
		quoted = append(quoted, strings.TrimPrefix(line[1:], " "))
	}
	if len(quoted) != 0 {
		body := strings.TrimSpace(strings.Join(quoted, "\n"))
		if body != "" && sha256HexString(body) == digest {
			return body
		}
	}
	return ""
}

var (
	approvalTargetID  = regexp.MustCompile(`^[A-Za-z0-9_.:@-]{1,256}$`)
	previewCredential = regexp.MustCompile(`(?i)\b(?:apv_[a-f0-9]{32}|(?:access[_-]?token|secret|password|cookie|authorization|api[_-]?key)\s*[:=]|bearer\s+\S+)`)
	previewMention    = regexp.MustCompile(`(?i)<at\b([^>]*)>([^<>\n]{0,48})</at>|(?:^|[^\p{L}\p{N}_@.])@([\p{L}\p{N}_-]{1,48})`)
	previewAllTag     = regexp.MustCompile(`(?i)(?:^|\s)(?:user_id|id)\s*=\s*["']?all(?:["'\s]|$)`)
)

func (sp *Super) approvalPreviewLocked(sc approvalScope) *approvalPreview {
	var p approvalPreview
	body := sc.Body
	p.InText = sc.inText
	if sc.peer != nil {
		p.Name, p.ReplyTo, body = sc.peer.Name, sc.peer.ReplyTo, sc.peer.Body
	} else if body != "" && sha256HexString(body) != sc.PayloadSHA256 {
		body = ""
	}
	p.Action = sc.Action
	if approvalTargetID.MatchString(sc.Target) {
		p.Target = sc.Target
		if strings.HasPrefix(sc.Action, "plugin:feishu-user-sender:") {
			if chat, reply, ok := strings.Cut(sc.Target, ":"); ok && strings.HasPrefix(reply, "om_") {
				p.Target, p.ReplyTo = chat, reply
			}
		}
	}
	var master string
	var secrets *peerSecretStore
	if sp.s != nil {
		master = sp.s.token
	}
	if sp.peers != nil {
		secrets = sp.peers.secrets
	}
	values := strings.Join([]string{p.Action, p.Target, p.ReplyTo, p.Name, body}, "\n")
	if _, leak := detectOutboundSecretLeak(values, secrets, master); leak || previewCredential.MatchString(values) {
		return nil
	}
	if body == "" {
		return &p
	}
	// Show literal @ references, without implying notification delivery.
	seen := make(map[string]bool)
	for _, m := range previewMention.FindAllStringSubmatch(body, -1) {
		name := strings.TrimSpace(m[2] + m[3])
		if previewAllTag.MatchString(m[1]) {
			name = "所有人"
		}
		switch strings.ToLower(name) {
		case "all", "everyone", "所有人", "全体成员", "全员":
			p.MentionAll = true
		}
		if name == "" || seen[name] {
			continue
		}
		if len(p.Mentions) == 8 {
			p.Truncated = true
			continue
		}
		seen[name] = true
		p.Mentions = append(p.Mentions, strings.Clone(name))
	}
	const maxRunes = 420
	if utf8.RuneCountInString(body) > maxRunes {
		body = string([]rune(body)[:maxRunes])
		p.Truncated = true
	}
	p.Body = body
	return &p
}
