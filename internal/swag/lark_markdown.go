package swag

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	detailsLineStartRe = regexp.MustCompile(`(?i)^<details(?:\s+([^>]*))?>(.*)$`)
	detailsCloseTagRe  = regexp.MustCompile(`(?i)</details>`)
	detailsOpenAttrRe  = regexp.MustCompile(`(?i)(?:^|\s)open(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+)))?(?:\s|$)`)
	summaryInlineRe    = regexp.MustCompile(`(?is)<summary[^>]*>(.*?)</summary>`)
	detailsStripTagRe  = regexp.MustCompile(`(?i)</?details(?:\s+[^>]*)?>`)
	summaryStripTagRe  = regexp.MustCompile(`(?i)</?summary(?:\s+[^>]*)?>`)
	orderedListLineRe  = regexp.MustCompile(`^\d+[.)]\s`)
)

func fenceStart(line string) (byte, int, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(line)-len(trimmed) > 3 || len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func fenceEnd(line string, ch byte, minLen int) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < minLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func isQuoteLine(line string) bool {
	return strings.HasPrefix(strings.TrimLeft(line, " \t"), ">")
}

// normalizeLarkQuoteLine lifts indented blockquotes to column 0, flattens nested
// blockquote markers, and ensures a space after '>' so Feishu Card JSON 2.0
// never drops blockquotes nested under list items or nested quotes.
func normalizeLarkQuoteLine(line string) string {
	rest := strings.TrimLeft(line, " \t")
	for strings.HasPrefix(rest, ">") {
		rest = rest[1:]
		if strings.HasPrefix(rest, " ") || strings.HasPrefix(rest, "\t") {
			rest = rest[1:]
		}
		if next := strings.TrimLeft(rest, " \t"); strings.HasPrefix(next, ">") {
			rest = next
			continue
		}
		break
	}
	if strings.TrimSpace(rest) == "" {
		return "> "
	}
	return "> " + rest
}

func isGFMTableSep(line string) bool {
	t := strings.TrimSpace(line)
	return strings.Contains(t, "|") && strings.Contains(t, "-") &&
		strings.Trim(t, "|-: \t") == ""
}

func isHorizontalRuleLine(line string) bool {
	t := strings.TrimSpace(line)
	if len(t) < 3 || strings.Contains(t, "|") {
		return false
	}
	var marker byte
	count := 0
	for i := 0; i < len(t); i++ {
		c := t[i]
		if c == ' ' || c == '\t' {
			continue
		}
		if c != '-' && c != '*' && c != '_' {
			return false
		}
		if marker == 0 {
			marker = c
		} else if c != marker {
			return false
		}
		count++
	}
	return count >= 3
}

func larkStartsWithBlock(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimLeft(line, " \t")
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, ">") || strings.HasPrefix(t, "#") ||
			strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") ||
			strings.HasPrefix(t, "+ ") || strings.HasPrefix(t, "|") ||
			strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") ||
			orderedListLineRe.MatchString(t) || isHorizontalRuleLine(t) {
			return true
		}
		return false
	}
	return false
}

// normalizeLarkMarkdown normalizes Markdown for Feishu Card JSON 2.0:
//   - preserves fenced code blocks verbatim;
//   - lifts indented blockquotes out of lists to column 0, flattens nested '>',
//     enforces '> ' spacing, and surrounds blockquote blocks with blank lines;
//   - surrounds GFM tables and horizontal rules with blank lines.
func normalizeLarkMarkdown(s string) string {
	s = downgradeSemanticMarkup(strings.ReplaceAll(strings.TrimSpace(s), "\r\n", "\n"))
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines)+8)
	var inFence bool
	var fenceCh byte
	var fenceLen int

	ensureBlankBefore := func() {
		if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
			out = append(out, "")
		}
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if inFence {
			out = append(out, line)
			if fenceEnd(line, fenceCh, fenceLen) {
				inFence = false
			}
			continue
		}
		if ch, n, ok := fenceStart(line); ok {
			inFence, fenceCh, fenceLen = true, ch, n
			out = append(out, line)
			continue
		}
		if isQuoteLine(line) {
			ensureBlankBefore()
			for i < len(lines) && isQuoteLine(lines[i]) {
				out = append(out, normalizeLarkQuoteLine(lines[i]))
				i++
			}
			if i < len(lines) && strings.TrimSpace(lines[i]) != "" {
				out = append(out, "")
			}
			i--
			continue
		}
		if strings.Contains(line, "|") && i+1 < len(lines) && isGFMTableSep(lines[i+1]) {
			ensureBlankBefore()
			for i < len(lines) && strings.Contains(lines[i], "|") && strings.TrimSpace(lines[i]) != "" {
				if _, _, ok := fenceStart(lines[i]); ok {
					break
				}
				out = append(out, lines[i])
				i++
			}
			if i < len(lines) && strings.TrimSpace(lines[i]) != "" {
				out = append(out, "")
			}
			i--
			continue
		}
		if isHorizontalRuleLine(line) {
			ensureBlankBefore()
			out = append(out, strings.TrimSpace(line))
			if i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
				out = append(out, "")
			}
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func detailsAttrExpanded(attrs string) bool {
	m := detailsOpenAttrRe.FindStringSubmatch(attrs)
	if m == nil {
		return false
	}
	for _, v := range m[1:] {
		low := strings.ToLower(strings.TrimSpace(v))
		if low == "false" || low == "0" || low == "no" {
			return false
		}
	}
	return true
}

func formatCollapsibleTitle(title string) string {
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		title = "展开详情"
	}
	if strings.Contains(title, "**") {
		return title
	}
	return "**" + title + "**"
}

func parseDetailsInner(lines []string) (title, body string) {
	raw := strings.TrimSpace(strings.Join(lines, "\n"))
	if loc := summaryInlineRe.FindStringSubmatchIndex(raw); loc != nil {
		title = strings.TrimSpace(raw[loc[2]:loc[3]])
		raw = strings.TrimSpace(raw[:loc[0]] + "\n" + raw[loc[1]:])
	}
	raw = detailsStripTagRe.ReplaceAllString(raw, "")
	raw = summaryStripTagRe.ReplaceAllString(raw, "")
	return strings.TrimSpace(title), strings.TrimSpace(raw)
}

func buildCollapsiblePanel(title, body string, expanded bool, panelSeq *int) any {
	innerEls := larkSplitMarkdownBlocks(normalizeLarkMarkdown(body))
	if len(innerEls) == 0 {
		return map[string]any{
			"tag":     "markdown",
			"content": formatCollapsibleTitle(title),
		}
	}
	seq := 0
	if panelSeq != nil {
		seq = *panelSeq
		*panelSeq = seq + 1
	}
	return map[string]any{
		"tag":              "collapsible_panel",
		"element_id":       fmt.Sprintf("panel_%d", seq),
		"expanded":         expanded,
		"padding":          "8px 12px 8px 12px",
		"vertical_spacing": "8px",
		"border":           map[string]any{"color": "grey", "corner_radius": "6px"},
		"header": map[string]any{
			"title":          map[string]any{"tag": "markdown", "content": formatCollapsibleTitle(title)},
			"vertical_align": "center",
		},
		"elements": innerEls,
	}
}

// larkSplitMarkdownBlocks splits normalized Markdown into Card JSON 2.0 markdown
// elements, isolating top-level '>' blockquote blocks into standalone elements so
// Feishu's Markdown parser never entangles or drops a blockquote adjacent to a list.
func larkSplitMarkdownBlocks(norm string) []any {
	norm = strings.TrimSpace(norm)
	if norm == "" {
		return nil
	}
	lines := strings.Split(norm, "\n")
	var els []any
	var prose []string
	var inFence bool
	var fenceCh byte
	var fenceLen int

	flushProse := func() {
		chunk := strings.TrimSpace(strings.Join(prose, "\n"))
		prose = nil
		if chunk != "" {
			els = append(els, map[string]any{"tag": "markdown", "content": chunk})
		}
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if inFence {
			prose = append(prose, line)
			if fenceEnd(line, fenceCh, fenceLen) {
				inFence = false
			}
			continue
		}
		if ch, n, ok := fenceStart(line); ok {
			inFence, fenceCh, fenceLen = true, ch, n
			prose = append(prose, line)
			continue
		}
		if isQuoteLine(line) {
			flushProse()
			var quote []string
			for i < len(lines) && isQuoteLine(lines[i]) {
				quote = append(quote, normalizeLarkQuoteLine(lines[i]))
				i++
			}
			if q := strings.TrimSpace(strings.Join(quote, "\n")); q != "" {
				els = append(els, map[string]any{"tag": "markdown", "content": q})
			}
			i--
			continue
		}
		prose = append(prose, line)
	}
	flushProse()
	return els
}

// larkMarkdownElements converts raw Markdown into Feishu Card JSON 2.0 elements:
// explicit <details> blocks become spec-compliant collapsible_panel components,
// and remaining Markdown is normalized and split so blockquotes never vanish.
func larkMarkdownElements(raw string, panelSeq *int) []any {
	raw = strings.ReplaceAll(strings.TrimSpace(raw), "\r\n", "\n")
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	var els []any
	var buf []string
	var inFence bool
	var fenceCh byte
	var fenceLen int

	flushBuf := func() {
		chunk := strings.TrimSpace(strings.Join(buf, "\n"))
		buf = nil
		if chunk != "" {
			els = append(els, larkSplitMarkdownBlocks(normalizeLarkMarkdown(chunk))...)
		}
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if inFence {
			buf = append(buf, line)
			if fenceEnd(line, fenceCh, fenceLen) {
				inFence = false
			}
			continue
		}
		if ch, n, ok := fenceStart(line); ok {
			inFence, fenceCh, fenceLen = true, ch, n
			buf = append(buf, line)
			continue
		}
		if m := detailsLineStartRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			flushBuf()
			expanded := detailsAttrExpanded(m[1])
			after := strings.TrimSpace(m[2])
			if loc := detailsCloseTagRe.FindStringIndex(after); loc != nil {
				title, body := parseDetailsInner([]string{after[:loc[0]]})
				els = append(els, buildCollapsiblePanel(title, body, expanded, panelSeq))
				if tail := strings.TrimSpace(after[loc[1]:]); tail != "" {
					buf = append(buf, tail)
				}
				continue
			}
			depth := 1
			var inner []string
			if after != "" {
				inner = append(inner, after)
			}
			var innerFence bool
			var innerCh byte
			var innerLen int
			for i++; i < len(lines); i++ {
				il := lines[i]
				if innerFence {
					inner = append(inner, il)
					if fenceEnd(il, innerCh, innerLen) {
						innerFence = false
					}
					continue
				}
				if ch, n, ok := fenceStart(il); ok {
					innerFence, innerCh, innerLen = true, ch, n
					inner = append(inner, il)
					continue
				}
				trimIL := strings.TrimSpace(il)
				if detailsLineStartRe.MatchString(trimIL) && !detailsCloseTagRe.MatchString(trimIL) {
					depth++
					continue
				}
				if loc := detailsCloseTagRe.FindStringIndex(il); loc != nil {
					depth--
					if before := strings.TrimSpace(il[:loc[0]]); before != "" {
						inner = append(inner, before)
					}
					if depth == 0 {
						if tail := strings.TrimSpace(il[loc[1]:]); tail != "" {
							buf = append(buf, tail)
						}
						break
					}
					continue
				}
				inner = append(inner, il)
			}
			title, body := parseDetailsInner(inner)
			els = append(els, buildCollapsiblePanel(title, body, expanded, panelSeq))
			continue
		}
		buf = append(buf, line)
	}
	flushBuf()
	return els
}
