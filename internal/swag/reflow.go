package swag

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	reflowFrameOnlyRe = regexp.MustCompile(`^[\s╭╮╰╯┌┐└┘├┤┬┴┼│┃─━═]+$`)
	reflowRuleRe      = regexp.MustCompile(`^[\s─━═\-]{8,}$`)
	reflowListItemRe  = regexp.MustCompile(`^(\d+[.)]|[-*+•●⏺❯›☐☒✔])\s`)
)

// reflowTerminalForCard cleans hard-wrapped terminal output for mobile Feishu
// cards: drops box-drawing chrome, rejoins lines wrapped at pane width when the
// continuation is unambiguous (lowercase/CJK/closing punctuation), keeps menus
// and commands intact, escapes diff prefixes, and budgets the tail by bytes so
// action buttons at the bottom of the card are never truncated.
func reflowTerminalForCard(raw string, maxBytes int) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	rawLines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	width := 0
	for _, l := range rawLines {
		if w := cells(strings.TrimRight(l, " ")); w > width {
			width = w
		}
	}

	type lineInfo struct {
		text   string
		filled bool
		rule   bool
		blank  bool
	}
	var cleaned []lineInfo
	for _, l := range rawLines {
		trimmedRight := strings.TrimRight(l, " ")
		if strings.TrimSpace(trimmedRight) == "" {
			if len(cleaned) > 0 && !cleaned[len(cleaned)-1].blank {
				cleaned = append(cleaned, lineInfo{blank: true})
			}
			continue
		}
		if reflowRuleRe.MatchString(trimmedRight) {
			cleaned = append(cleaned, lineInfo{text: "---", rule: true})
			continue
		}
		if reflowFrameOnlyRe.MatchString(trimmedRight) {
			continue
		}
		origW := cells(trimmedRight)
		inner := strings.TrimSpace(strings.Trim(trimmedRight, "│┃"))
		if inner == "" {
			continue
		}
		filled := width >= 40 && origW >= width-2
		cleaned = append(cleaned, lineInfo{text: inner, filled: filled})
	}

	var out []string
	for i, cur := range cleaned {
		if cur.blank {
			if len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			continue
		}
		if cur.rule {
			if len(out) > 0 && out[len(out)-1] != "---" {
				out = append(out, "---")
			}
			continue
		}
		if i > 0 && len(out) > 0 && out[len(out)-1] != "" && out[len(out)-1] != "---" &&
			cleaned[i-1].filled && !reflowListItemRe.MatchString(cur.text) && shouldJoinWrappedLine(out[len(out)-1], cur.text) {
			prev := out[len(out)-1]
			if endsWordMidway(prev, cur.text) {
				out[len(out)-1] = prev + cur.text
			} else {
				out[len(out)-1] = prev + " " + cur.text
			}
			continue
		}
		out = append(out, escapeCardDiffPrefix(cur.text))
	}

	joined := strings.TrimSpace(strings.Join(out, "\n"))
	if maxBytes > 0 && len(joined) > maxBytes {
		joined = clipTailUTF8(joined, maxBytes)
	}
	return joined
}

func shouldJoinWrappedLine(prev, next string) bool {
	if prev == "" || next == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(next)
	if unicode.IsLower(r) {
		return true
	}
	if unicode.Is(unicode.Han, r) {
		return true
	}
	return strings.ContainsRune(".,;:!?)]}，。；：！？）》】", r)
}

func endsWordMidway(prev, next string) bool {
	pr, _ := utf8.DecodeLastRuneInString(prev)
	nr, _ := utf8.DecodeRuneInString(next)
	if unicode.Is(unicode.Han, pr) && unicode.Is(unicode.Han, nr) {
		return true
	}
	return pr == '/' || pr == '_' || pr == '-' || nr == '.' || nr == '/'
}

func escapeCardDiffPrefix(s string) string {
	if strings.HasPrefix(s, "+ ") || strings.HasPrefix(s, "- ") {
		return "\\" + s
	}
	return s
}

func clipTailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const prefix = "…\n"
	keep := maxBytes - len(prefix)
	if keep <= 0 {
		return prefix
	}
	start := len(s) - keep
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	if nl := strings.IndexByte(s[start:], '\n'); nl >= 0 && nl < 80 {
		start += nl + 1
	}
	return prefix + strings.TrimLeft(s[start:], "\n")
}
