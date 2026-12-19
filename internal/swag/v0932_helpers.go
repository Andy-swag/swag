package swag

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// isCodexHelperProc returns true for persistent Codex helper/MCP subprocesses
// (e.g. grpc+stdio://, mcp-server, app-server) that should not be treated as
// independent interactive user sessions.
func isCodexHelperProc(args []string) bool {
	for _, a := range args {
		low := strings.ToLower(strings.TrimSpace(a))
		if low == "mcp-server" || low == "app-server" ||
			strings.Contains(low, "grpc+stdio://") ||
			strings.HasPrefix(low, "--listen=grpc+stdio://") {
			return true
		}
	}
	return false
}

var mirrorErrLog struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func shouldLogMirrorErr(node string) bool {
	mirrorErrLog.mu.Lock()
	defer mirrorErrLog.mu.Unlock()
	if mirrorErrLog.last == nil {
		mirrorErrLog.last = make(map[string]time.Time)
	}
	if prev, ok := mirrorErrLog.last[node]; ok && time.Since(prev) < 10*time.Minute {
		return false
	}
	mirrorErrLog.last[node] = time.Now()
	return true
}

func clearMirrorErr(node string) {
	mirrorErrLog.mu.Lock()
	delete(mirrorErrLog.last, node)
	mirrorErrLog.mu.Unlock()
}

// parseFeishuInteractiveCardText extracts readable title + body text from a
// Feishu Card 1.0 or Card 2.0 JSON payload so inbound interactive cards do not
// degrade to a bare "[interactive]" placeholder.
func parseFeishuInteractiveCardText(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "{") {
		return ""
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return ""
	}
	var parts []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" {
			parts = append(parts, s)
		}
	}
	if hdr, ok := root["header"].(map[string]any); ok {
		if t, ok := hdr["title"].(map[string]any); ok {
			if c, _ := t["content"].(string); c != "" {
				add(c)
			}
		} else if s, _ := hdr["title"].(string); s != "" {
			add(s)
		}
	} else if t, _ := root["title"].(string); t != "" {
		add(t)
	}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case []any:
			for _, it := range x {
				walk(it)
			}
		case map[string]any:
			tag, _ := x["tag"].(string)
			switch tag {
			case "markdown", "lark_md", "plain_text", "text":
				if c, _ := x["content"].(string); c != "" {
					add(c)
				} else if t, _ := x["text"].(string); t != "" {
					add(t)
				}
			case "a":
				txt, _ := x["text"].(string)
				href, _ := x["href"].(string)
				if txt != "" && href != "" {
					add(txt + " (" + href + ")")
				} else if txt != "" {
					add(txt)
				} else if href != "" {
					add(href)
				}
			}
			for _, k := range []string{"header", "title", "text", "content", "elements", "body", "columns", "fields"} {
				if sub, ok := x[k]; ok {
					switch sub.(type) {
					case map[string]any, []any:
						walk(sub)
					}
				}
			}
		}
	}
	for _, k := range []string{"elements", "body", "i18n_elements"} {
		if sub, ok := root[k]; ok {
			walk(sub)
		}
	}
	return strings.Join(parts, "\n")
}
