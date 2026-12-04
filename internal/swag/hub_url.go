package swag

import (
	"net/url"
	"strings"
)

func isReachableExternalURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || isLoopbackOrigin(s) {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h != "" && h != "0.0.0.0" && h != "::" && !strings.HasPrefix(h, "169.254.") && !strings.HasPrefix(h, "fe80:")
}

// externalWebBaseURL resolves a reachable non-loopback Hub URL for Feishu/Lark
// card buttons so loopback browser views (127.0.0.1) never emit dead links.
func (s *Server) externalWebBaseURL(seenURL string) string {
	if s != nil {
		for _, u := range s.publicURLs {
			if isReachableExternalURL(u) {
				return strings.TrimRight(strings.TrimSpace(u), "/")
			}
		}
	}
	if isReachableExternalURL(seenURL) {
		return strings.TrimRight(strings.TrimSpace(seenURL), "/")
	}
	if s != nil && s.port > 0 {
		for _, u := range s.addresses(nil) {
			if isReachableExternalURL(u) {
				return strings.TrimRight(strings.TrimSpace(u), "/")
			}
		}
	}
	return ""
}

func appendSaySourceContext(text, label, srcURL, srcCtx string) string {
	label = strings.TrimSpace(label)
	srcURL = strings.TrimSpace(srcURL)
	srcCtx = strings.TrimSpace(srcCtx)
	if label == "" && srcURL == "" && srcCtx == "" {
		return text
	}
	var b strings.Builder
	b.WriteString(text)
	b.WriteString("\n\n[Source")
	if label != "" {
		b.WriteString(": ")
		b.WriteString(clip(label, 80))
	}
	if srcURL != "" {
		b.WriteString(" · ")
		b.WriteString(clip(srcURL, 300))
	}
	b.WriteString("]")
	if srcCtx != "" {
		b.WriteString("\n")
		b.WriteString(clip(srcCtx, 3000))
	}
	return b.String()
}
