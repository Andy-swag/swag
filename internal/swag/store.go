package swag

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Durable state for the super-agent: the trigger inbox, threads, workers,
// the human-facing conversation, timers, source policies and settings.
// It lives in one JSON file so the router/worker sessions (compute) can be
// restarted at any time without losing what the system knows (state).

type Trigger struct {
	DeliveryID  string    `json:"delivery_id,omitempty"`
	DeliveredAt time.Time `json:"delivered_at,omitzero"`
	ID          string    `json:"id"`
	Source      string    `json:"source"` // chat | timer | worker | webhook:<name> | system
	Thread      string    `json:"thread"`
	From        string    `json:"from,omitempty"`
	Text        string    `json:"text"`
	At          time.Time `json:"at"`
	Action      string    `json:"action"` // respond | candidate | ignore (fast-path decision)
	Status      string    `json:"status"` // queued | confirming | delivered | ignored
	Targets     []string  `json:"targets,omitempty"`
	Key         string    `json:"key,omitempty"` // idempotency key
	Ref         string    `json:"ref,omitempty"` // related object id (worker, timer…)
}

type Thread struct {
	ID          string    `json:"id"`
	Title       string    `json:"title,omitempty"`
	Subscribers []string  `json:"subscribers"`
	LastAt      time.Time `json:"last_at"`
	Triggers    []string  `json:"triggers"`
}

type Worker struct {
	Name         string    `json:"name"`
	Kind         string    `json:"kind"`
	Machine      string    `json:"machine,omitempty"` // "" = the hub's own machine
	Cwd          string    `json:"cwd"`
	Task         string    `json:"task"`
	Thread       string    `json:"thread"`
	PaneID       string    `json:"pane_id,omitempty"`
	WorkspaceID  string    `json:"workspace_id,omitempty"`
	CreatedBy    string    `json:"created_by"`
	CreatedAt    time.Time `json:"created_at"`
	Model        string    `json:"model,omitempty"`  // asked for when spawned (empty: the default)
	Effort       string    `json:"effort,omitempty"` // likewise
	Role         string    `json:"role,omitempty"`
	AuthProfile  string    `json:"auth_profile,omitempty"`
	FallbackUsed bool      `json:"fallback_used,omitempty"`
	// Run is the model and effort it was launched with, settings' defaults
	// applied; "" is the agent's own default. Nil for workers from before.
	Run            *[2]string `json:"run,omitempty"`
	Status         string     `json:"status"` // starting | working | idle | done | blocked | unknown | gone | failed
	Note           string     `json:"note,omitempty"`
	LastReport     string     `json:"last_report,omitempty"`
	ReportAt       time.Time  `json:"report_at,omitempty"`
	IdleSince      time.Time  `json:"idle_since,omitempty"`
	Ended          bool       `json:"ended,omitempty"`
	EndedAt        time.Time  `json:"ended_at,omitempty"`
	OneShot        bool       `json:"oneshot,omitempty"`
	BriefID        string     `json:"brief_id,omitempty"` // the first assignment, persisted with this instance
	launching      bool
	hibernating    bool
	hibernateTimer *time.Timer
	// Session is its agent's conversation id, kept after it stops so a later
	// `spawn --resume` can carry on where it left off.
	Session string `json:"session,omitempty"`
}

// Entry is one line of the human-facing super-agent conversation.
type Entry struct {
	Approval      bool      `json:"approval,omitempty"`
	NoDelegate    bool      `json:"no_delegate,omitempty"`
	LarkMessageID string    `json:"lark_message_id,omitempty"`
	LarkMachine   string    `json:"lark_machine,omitempty"`
	LarkOwner     string    `json:"lark_owner,omitempty"`
	External      bool      `json:"external,omitempty"`
	RequestID     string    `json:"request_id,omitempty"`
	ID            string    `json:"id"`
	Role          string    `json:"role"` // user | swag | event
	Thread        string    `json:"thread"`
	Text          string    `json:"text"`
	At            time.Time `json:"at"`
	Ref           string    `json:"ref,omitempty"`
	Tone          string    `json:"tone,omitempty"` // event flavour: spawn | done | blocked | info | error
	// What a reply is about, when Swag said (swag reply --re): copied at
	// the time, so it still reads right after the original is trimmed away.
	Re *Quote `json:"re,omitempty"`
	// Quick-reply choices Swag offered with its question; tapped to answer.
	Options []string `json:"options,omitempty"`
	// Marked by Swag (--check) when a reply without options still awaits the human's review or action.
	Check bool `json:"check,omitempty"`
	// Optional inline follow-up prediction (--suggest) accepted via Tab when visible.
	Suggest string `json:"suggest,omitempty"`
}

// SearchHit is one matched user/swag message in a conversation search.
type SearchHit struct {
	ID      string    `json:"id"`
	Role    string    `json:"role"`
	At      time.Time `json:"at"`
	Snippet string    `json:"snippet"`
}

// SearchResult is the response payload of GET /api/super/search.
type SearchResult struct {
	Query      string      `json:"query"`
	Role       string      `json:"role,omitempty"`
	Results    []SearchHit `json:"results"`
	Total      int         `json:"total"`
	HasMore    bool        `json:"has_more"`
	NextBefore string      `json:"next_before,omitempty"`
}

// A Quote is what a reply answers: a message of yours, a worker's work, a timer.
type Quote struct {
	Entry  string `json:"entry,omitempty"`  // your message it answers
	Worker string `json:"worker,omitempty"` // or the worker it is about
	Who    string `json:"who"`              // 你 | the worker's name | 定时
	Text   string `json:"text"`
}

type Timer struct {
	ID       string     `json:"id"`
	Spec     string     `json:"spec"` // "in 30m" | "every 2h" | "daily 09:00" | "weekdays 09:00" | "weekly mon,thu 09:00" | "at 2026-11-18 09:00"
	Thread   string     `json:"thread"`
	Target   string     `json:"target,omitempty"`  // worker name; empty = router
	Machine  string     `json:"machine,omitempty"` // optional target machine name/id
	Group    string     `json:"group,omitempty"`   // optional target dispatch group (e.g. compute, local, hub)
	Role     string     `json:"role,omitempty"`    // optional role profile (e.g. infra-worker, ops-auditor)
	Text     string     `json:"text"`
	CheckCmd string     `json:"check_cmd,omitempty"` // optional local Hub pre-filter: exit 0 + empty stdout skips waking router
	NextRun  time.Time  `json:"next_run"`
	LastRun  *time.Time `json:"last_run,omitempty"`
	Runs     []TimerRun `json:"runs,omitempty"`
	Enabled  bool       `json:"enabled"`
	Owner    string     `json:"owner,omitempty"`
}

// MachinePolicy controls whether a connected machine joins the dispatch pool,
// which group it belongs to, and whether its external sessions feed into Dream.
type MachinePolicy struct {
	DispatchEnabled bool     `json:"dispatch_enabled"`
	Group           string   `json:"group,omitempty"`         // hub | compute | local | observe
	Tags            []string `json:"tags,omitempty"`          // e.g. gpu, build, lark-cli
	DreamInclude    bool     `json:"dream_include,omitempty"` // include external sessions in Dream
	DreamCwds       []string `json:"dream_cwds,omitempty"`    // optional cwd prefixes for Dream
}

// RoleProfile binds an agent role to a preferred machine/group, working
// directory, agent kind, model, reasoning effort, and optional auth profile.
type RoleProfile struct {
	Name           string `json:"name"`
	Description    string `json:"description,omitempty"`
	Group          string `json:"group,omitempty"`
	Machine        string `json:"machine,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	Kind           string `json:"kind,omitempty"`
	Model          string `json:"model,omitempty"`
	Effort         string `json:"effort,omitempty"`
	AuthProfile    string `json:"auth_profile,omitempty"`
	AskPermissions *bool  `json:"ask_permissions,omitempty"`
}

// Policy is the deterministic fast-path filter for one trigger source.
type Policy struct {
	Source string   `json:"source"` // e.g. webhook:github, webhook:feishu, webhook:*
	Action string   `json:"action"` // respond | candidate | ignore
	Allow  []string `json:"allow,omitempty"`
}

type Settings struct {
	RouterKind string   `json:"router_kind"`
	RouterArgs []string `json:"router_args,omitempty"`
	// Model and thinking effort, "" for the agent's own default.
	RouterModel   string `json:"router_model,omitempty"`
	RouterEffort  string `json:"router_effort,omitempty"`
	WorkerModel   string `json:"worker_model,omitempty"`
	WorkerEffort  string `json:"worker_effort,omitempty"`
	WorkerKind    string `json:"worker_kind"`
	WorkerCwd     string `json:"worker_cwd"`
	WorkerMachine string `json:"worker_machine"`
	NotifyWebhook string `json:"notify_webhook,omitempty"`
	// Also send them from the hub's lark-cli (its bot, to whoever is logged in).
	NotifyLark   bool   `json:"notify_lark,omitempty"`
	NotifyLevel  string `json:"notify_level"` // quiet | normal
	StallMinutes int    `json:"stall_minutes"`
	// How long a chat reply should usually be, in characters (an English word counts as one).
	ReplyChars int `json:"reply_chars"`
	// The old limit in words (a Chinese character counted as half a word); read once to migrate.
	ReplyWords int  `json:"reply_words,omitempty"`
	Paused     bool `json:"paused,omitempty"`
	// Swag starts itself in a fresh session (memory.md carries over) once its
	// context is this full: 0 means the default (60), -1 never.
	RotatePct int `json:"rotate_pct,omitempty"`
	// When Swag dreams (reviews recent sessions and tidies its memory):
	// "HH:MM" each night, "" for 04:00, "off" never.
	DreamAt string `json:"dream_at,omitempty"`
	// Swag and its workers run with the agent's permission checks off
	// (--dangerously-skip-permissions and the like) unless this is set.
	AskPermissions bool `json:"ask_permissions,omitempty"`

	// Multi-machine control plane extensions (v0.2):
	// RouterMachine: "" = hub; or node name/id (auto-falls back to hub if offline).
	RouterMachine       string         `json:"router_machine,omitempty"`
	EngineMaxConcurrent map[string]int `json:"engine_max_concurrent,omitempty"`
	RouterAuthProfile   string         `json:"router_auth_profile,omitempty"`
	WorkerAuthProfile   string         `json:"worker_auth_profile,omitempty"`
	// DreamMachine: "" = hub; or node name/id (e.g. gpu-node-1) where Dream runs.
	DreamMachine     string `json:"dream_machine,omitempty"`
	DreamKind        string `json:"dream_kind,omitempty"`
	DreamModel       string `json:"dream_model,omitempty"`
	DreamEffort      string `json:"dream_effort,omitempty"`
	DreamAuthProfile string `json:"dream_auth_profile,omitempty"`
	// LarkMachine: "" = hub; or node name/id that hosts authenticated lark-cli.
	LarkMachine string `json:"lark_machine,omitempty"`
	// SyncMemoryMirror pushes a read-only ~/.swag/memory-mirror/ copy to all online nodes.
	SyncMemoryMirror bool `json:"sync_memory_mirror,omitempty"`
	// MachinePolicies keyed by machine ID ("hub" for local hub, or node ID).
	MachinePolicies map[string]MachinePolicy `json:"machine_policies,omitempty"`
	// Roles defines reusable agent role profiles.
	Roles map[string]RoleProfile `json:"roles,omitempty"`
	// DreamPinned lists external session keys ("<machine>:<kind>:<session>") manually pinned for next dream.
	DreamPinned []string `json:"dream_pinned,omitempty"`
	// ArchivedSessions lists external/history session IDs hidden from the sidebar "最近" list.
	ArchivedSessions []string `json:"archived_sessions,omitempty"`
}

func defaultRoles() map[string]RoleProfile {
	ask := true
	return map[string]RoleProfile{
		"router": {
			Name:        "router",
			Description: "总控大脑：拆解任务、路由派活、汇总与归档",
			Group:       "hub",
			Kind:        "codex",
		},
		"infra-worker": {
			Name:        "infra-worker",
			Description: "推理与平台专员：负责集群任务、GPU 环境与部署排查",
			Group:       "compute",
			Cwd:         "~/workspace",
			Kind:        "codex",
		},
		"dev-worker": {
			Name:        "dev-worker",
			Description: "研发专员：负责代码修改、单测与重构",
			Group:       "local",
			Kind:        "codex",
		},
		"ops-auditor": {
			Name:           "ops-auditor",
			Description:    "只读巡检/复盘专员：巡检汇总、Todo 梳理与方案产出（高风险操作需审批）",
			Group:          "compute",
			Kind:           "codex",
			AskPermissions: &ask,
		},
	}
}

// PolicyFor returns the dispatch & dream policy for a machine.
// Hub defaults to dispatch-enabled ("hub"); newly joined remote nodes default
// to observe-only (dispatch_enabled=false) until explicitly enabled.
func (s *Settings) PolicyFor(machineID string, isLocal bool) MachinePolicy {
	key := machineID
	if isLocal || key == "" {
		key = "hub"
	}
	if s.MachinePolicies != nil {
		if p, ok := s.MachinePolicies[key]; ok {
			if p.Group == "" {
				if p.DispatchEnabled {
					p.Group = "compute"
					if key == "hub" {
						p.Group = "hub"
					}
				} else {
					p.Group = "observe"
				}
			}
			return p
		}
	}
	if key == "hub" {
		return MachinePolicy{DispatchEnabled: true, Group: "hub"}
	}
	return MachinePolicy{DispatchEnabled: false, Group: "observe"}
}

func (s *Settings) ensureDefaults() {
	if s.MachinePolicies == nil {
		s.MachinePolicies = map[string]MachinePolicy{
			"hub": {DispatchEnabled: true, Group: "hub"},
		}
	}
	if len(s.Roles) == 0 {
		s.Roles = defaultRoles()
	}
}

type State struct {
	workerDeliveries map[string]*workerDelivery

	routerHealth routerHealth
	olderPending []*Entry
	Seq          int                `json:"seq"`
	Triggers     []*Trigger         `json:"triggers"`
	Threads      map[string]*Thread `json:"threads"`
	Workers      map[string]*Worker `json:"workers"`
	Entries      []*Entry           `json:"entries"`
	Dismissed    map[string]bool    `json:"dismissed,omitempty"`
	Pinned       []string           `json:"pinned,omitempty"`
	ReadCursor   string             `json:"read_cursor,omitempty"`
	Timers       []*Timer           `json:"timers"`
	Policies     []Policy           `json:"policies"`
	Settings     Settings           `json:"settings"`
}

func defaultState(home string) *State {
	return &State{
		Threads:   map[string]*Thread{},
		Workers:   map[string]*Worker{},
		Dismissed: map[string]bool{},
		Policies: []Policy{
			{Source: "webhook:github", Action: "candidate"},
			{Source: "webhook:feishu", Action: "candidate"},
			{Source: "webhook:*", Action: "candidate"},
		},
		Settings: Settings{
			RouterKind: "codex", WorkerKind: "codex", WorkerCwd: home,
			NotifyLevel: "quiet", StallMinutes: 12, ReplyChars: 600,
			SyncMemoryMirror: true,
			MachinePolicies: map[string]MachinePolicy{
				"hub": {DispatchEnabled: true, Group: "hub"},
			},
			Roles: defaultRoles(),
		},
	}
}

func (st *State) nextID(prefix string) string {
	st.Seq++
	return prefix + strconv.Itoa(st.Seq)
}

const maxPinned = 200

func (st *State) trim() {
	if n := len(st.Triggers) - historyWindow; n > 0 {
		keep := make([]*Trigger, 0, historyWindow)
		for i, t := range st.Triggers {
			if i >= n || t.Status == "queued" || t.Status == "confirming" {
				keep = append(keep, t)
			}
		}
		st.Triggers = keep
	}
	if n := len(st.Entries) - historyWindow; n > 0 {
		st.olderPending = st.openCards(st.Entries[:n], time.Now())
		st.Entries = append([]*Entry(nil), st.Entries[n:]...)
	}
	if n := len(st.Pinned); n > maxPinned {
		st.Pinned = append([]string(nil), st.Pinned[n-maxPinned:]...)
	}
	if len(st.Dismissed) > 1000 {
		keep := make(map[string]bool, len(st.Entries)+len(st.olderPending))
		for _, e := range st.Entries {
			if e != nil && st.Dismissed[e.ID] {
				keep[e.ID] = true
			}
		}
		for _, e := range st.olderPending {
			if e != nil && st.Dismissed[e.ID] {
				keep[e.ID] = true
			}
		}
		st.Dismissed = keep
	}
	for _, th := range st.Threads {
		if n := len(th.Triggers); n > 60 {
			th.Triggers = append([]string(nil), th.Triggers[n-60:]...)
		}
	}

}

func (st *State) trigger(id string) *Trigger {
	for i := len(st.Triggers) - 1; i >= 0; i-- {
		if st.Triggers[i].ID == id {
			return st.Triggers[i]
		}
	}
	return nil
}

func (st *State) policyFor(source string) Policy {
	if strings.HasPrefix(source, "external:") || source == "chat" || source == "worker" || source == "timer" || source == "system" || source == "router" || strings.HasPrefix(source, "peer:") {
		return Policy{Source: source, Action: "respond"}
	}
	var wildcard *Policy
	for i, p := range st.Policies {
		if p.Source == source {
			return p
		}
		if strings.HasSuffix(p.Source, "*") && strings.HasPrefix(source, strings.TrimSuffix(p.Source, "*")) {
			wildcard = &st.Policies[i]
		}
	}
	if wildcard != nil {
		return *wildcard
	}
	return Policy{Source: source, Action: "candidate"}
}

// ---------------------------------------------------------------- timers

// parseSpec returns the first run time for a timer spec.
func parseSpec(spec string, now time.Time) (time.Time, error) {
	f := strings.Fields(strings.TrimSpace(spec))
	if len(f) < 2 {
		return time.Time{}, fmt.Errorf("spec must be 'in 30m', 'every 2h', 'daily 09:00', 'weekdays 09:00', 'weekly mon,thu 09:00' or 'at 2026-11-18 09:00'")
	}
	switch f[0] {
	case "in", "every":
		d, err := time.ParseDuration(f[1])
		if err != nil || d < time.Minute {
			return time.Time{}, fmt.Errorf("duration must be ≥1m, like 30m or 2h")
		}
		return now.Add(d), nil
	case "daily", "weekdays", "weekly":
		days, clock, err := clockSpec(f)
		if err != nil {
			return time.Time{}, err
		}
		next := time.Date(now.Year(), now.Month(), now.Day(), clock.Hour(), clock.Minute(), 0, 0, now.Location())
		for !next.After(now) || !days[next.Weekday()] {
			next = next.AddDate(0, 0, 1)
		}
		return next, nil
	case "at":
		t, err := time.ParseInLocation("2006-01-02 15:04", strings.Join(f[1:], " "), now.Location())
		if err != nil {
			return time.Time{}, fmt.Errorf("at needs 'YYYY-MM-DD HH:MM'")
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("unknown spec %q", f[0])
}

var weekdayNames = map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}

// clockSpec reads the days and time of day of a daily / weekdays / weekly spec.
func clockSpec(f []string) (map[time.Weekday]bool, time.Time, error) {
	days := map[time.Weekday]bool{}
	clockAt := 1
	switch f[0] {
	case "daily":
		for d := time.Sunday; d <= time.Saturday; d++ {
			days[d] = true
		}
	case "weekdays":
		for d := time.Monday; d <= time.Friday; d++ {
			days[d] = true
		}
	case "weekly":
		if len(f) < 3 {
			return nil, time.Time{}, fmt.Errorf("weekly needs days and HH:MM, like 'weekly mon,thu 09:00'")
		}
		for _, n := range strings.Split(strings.ToLower(f[1]), ",") {
			d, ok := weekdayNames[strings.TrimSpace(n)]
			if !ok {
				return nil, time.Time{}, fmt.Errorf("unknown day %q (mon tue wed thu fri sat sun)", n)
			}
			days[d] = true
		}
		clockAt = 2
	}
	t, err := time.Parse("15:04", f[clockAt])
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%s needs HH:MM", f[0])
	}
	return days, t, nil
}

// advance moves a fired timer to its next run; one-shot timers are disabled.
func (t *Timer) advance(now time.Time) {
	f := strings.Fields(t.Spec)
	switch f[0] {
	case "every":
		d, _ := time.ParseDuration(f[1])
		next := t.NextRun
		for !next.After(now) {
			next = next.Add(d)
		}
		t.NextRun = next
	case "daily", "weekdays", "weekly":
		days, _, err := clockSpec(f)
		if err != nil {
			t.Enabled = false
			return
		}
		next := t.NextRun
		for !next.After(now) || !days[next.Weekday()] {
			next = next.AddDate(0, 0, 1)
		}
		t.NextRun = next
	default:
		t.Enabled = false
	}
}

// migrateReply turns the old word limit into characters (it counted two
// Chinese characters as one word, so the length stays the same).
func (s *Settings) migrateReply() {
	if s.ReplyChars <= 0 {
		s.ReplyChars = 600
		if s.ReplyWords > 0 {
			s.ReplyChars = s.ReplyWords * 2
		}
	}
	s.ReplyWords = 0
}
