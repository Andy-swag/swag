package swag

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Match a worker or task slug as an identifier, so "build" never inherits
// the state of "rebuild" or "build-api".
func taskMentions(text, name string) bool {
	if name == "" {
		return false
	}
	word := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
	}
	for pos := 0; pos < len(text); {
		i := strings.Index(text[pos:], name)
		if i < 0 {
			break
		}
		start := pos + i
		pos = start + len(name)
		if (start == 0 || !word(text[start-1])) && (pos == len(text) || !word(text[pos])) {
			return true
		}
	}
	return false
}

type todoBlocker struct {
	Label  string   `json:"label"`
	URL    string   `json:"url,omitempty"`
	TodoID string   `json:"todo_id,omitempty"`
	Keys   []string `json:"keys"`
}

type todoBlockers struct {
	todos   []TodoItem
	open    int
	targets map[string]string
	groups  map[string]*todoBlocker
}

func newTodoBlockers(todos []TodoItem) *todoBlockers {
	b := &todoBlockers{todos: todos}
	for i := range todos {
		t := &todos[i]
		if !todoIsOpen(t.Status) {
			continue
		}
		b.open++
		// Avoid joining and parsing ordinary notes with no possible target.
		if t.ID != "" && (canReferenceBlocker(t.Title) || canReferenceBlocker(t.Detail) || strings.Contains(t.Link, "://")) {
			b.add("todo:"+t.ID, waitingFor(t.Title, t.Detail), t.Link)
		}
	}
	return b
}

func canReferenceBlocker(text string) bool {
	return strings.Contains(text, "://") || strings.Contains(text, "[todo:td-")
}

func (b *todoBlockers) indexTargets() {
	if b.targets != nil {
		return
	}
	b.targets = make(map[string]string, len(b.todos))
	for i := range b.todos {
		t := &b.todos[i]
		if t.ID != "" && t.Status != "done" {
			b.targets[t.ID] = t.Title
		}
	}
}

var (
	waitLine  = regexp.MustCompile(`(?i)^(?:等待|依赖|前置任务|阻塞于|阻塞|blocked by\b|depends on\b|waiting for\b)\s*[:：]?\s*`)
	waitTodo  = regexp.MustCompile(`^\[todo:(td-[a-zA-Z0-9_-]+)\]$`)
	waitPull  = regexp.MustCompile(`^/([\w.-]+/[\w.-]+)/(pull|issues)/([1-9][0-9]*)(?:/(?:files|checks|commits)?)?$`)
	waitMerge = regexp.MustCompile(`^/([\w.-]+(?:/[\w.-]+)+)/-/(merge_requests|issues)/([1-9][0-9]*)/?$`)
)

// Only an explicit wait line counts. A link in a report, an original
// dispatch marker, or an example in a code block is not a wait.
func waitingFor(parts ...string) string {
	var target, fence string
	for _, text := range parts {
		for text != "" {
			var line string
			line, text, _ = strings.Cut(text, "\n")
			line = strings.TrimSpace(line)
			if fence != "" {
				if strings.HasPrefix(line, fence) {
					fence = ""
				}
				continue
			}
			if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
				fence = line[:3]
				continue
			}
			line = strings.TrimLeft(line, " -*#\t")
			line = strings.TrimPrefix(line, "[ ] ")
			if prefix := waitLine.FindString(line); prefix != "" {
				target = strings.Trim(line[len(prefix):], " *`<>。")
			}
		}
	}
	return target
}

func (b *todoBlockers) add(key, target, link string) {
	if target == "" {
		return
	}
	var id string
	var item todoBlocker
	if m := waitTodo.FindStringSubmatch(target); m != nil {
		item.TodoID = m[1]
		id = "todo:" + item.TodoID
		b.indexTargets()
		title, exists := b.targets[item.TodoID]
		if !exists || id == key {
			return
		}
		item.Label = clip(title, 72)
	} else {
		if link != "" {
			switch strings.ToLower(target) {
			case "pr", "pr 合并", "issue", "mr", "mr 合并":
				target = link
			}
		}
		// A canonical URL already in this snapshot has passed validation.
		if group := b.groups[target]; group != nil && group.URL != "" {
			group.Keys = append(group.Keys, key)
			return
		}
		u, err := url.Parse(target)
		if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.RawPath != "" {
			return
		}
		host := strings.ToLower(u.Host)
		var m []string
		switch host {
		case "github.com":
			m = waitPull.FindStringSubmatch(strings.ToLower(u.Path))
		case "gitlab.com":
			m = waitMerge.FindStringSubmatch(u.Path)
		}
		if m == nil || strings.Contains("/"+m[1]+"/", "/../") || strings.Contains("/"+m[1]+"/", "/./") {
			return
		}
		kind, path := "Issue", "/"
		if host == "gitlab.com" {
			path = "/-/"
		}
		if m[2] == "pull" {
			kind = "PR"
		} else if m[2] == "merge_requests" {
			kind = "MR"
		}
		item.Label = m[1] + " · " + kind + " #" + m[3]
		item.URL = "https://" + host + "/" + m[1] + path + m[2] + "/" + m[3]
		id = item.URL
	}
	if b.groups == nil {
		b.groups = make(map[string]*todoBlocker)
	}
	group := b.groups[id]
	if group == nil {
		group = &todoBlocker{Label: item.Label, URL: item.URL, TodoID: item.TodoID}
		b.groups[id] = group
	}
	group.Keys = append(group.Keys, key)
}

func (b *todoBlockers) shared() []todoBlocker {
	out := []todoBlocker{}
	for _, g := range b.groups {
		if len(g.Keys) < 2 {
			continue
		}
		slices.Sort(g.Keys)
		g.Keys = slices.Compact(g.Keys)
		if len(g.Keys) > 1 {
			out = append(out, *g)
		}
	}
	slices.SortFunc(out, func(a, b todoBlocker) int {
		if n := len(b.Keys) - len(a.Keys); n != 0 {
			return n
		}
		return strings.Compare(a.Keys[0], b.Keys[0])
	})
	return out
}
