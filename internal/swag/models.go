package swag

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Which models (and thinking efforts) each agent can run here, so the human can
// pick from a list instead of typing launch flags. Each agent is asked in its
// own way: Claude Code's settings (a gateway lists its models and what they
// support), Codex's app-server model/list, `agy models`.

type ModelOpt struct {
	ID      string   `json:"id"`
	Label   string   `json:"label,omitempty"`
	Note    string   `json:"note,omitempty"`
	Efforts []string `json:"efforts,omitempty"` // empty: the kind's efforts
}

type ModelInfo struct {
	Kind          string     `json:"kind"`
	Models        []ModelOpt `json:"models"`
	Efforts       []string   `json:"efforts"`
	Default       string     `json:"default,omitempty"` // what the agent uses when nothing is chosen
	DefaultEffort string     `json:"default_effort,omitempty"`
}

var allEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// modelArgs are the launch flags for a model and effort ("" = the agent's own default).
func modelArgs(kind, model, effort string) []string {
	var a []string
	switch kinds[kind] {
	case "codex":
		if model != "" {
			a = append(a, "-m", model)
		}
		if effort != "" {
			a = append(a, "-c", "model_reasoning_effort="+strconvQuote(effort))
		}
	case "claude", "agy":
		if model != "" {
			a = append(a, "--model", model)
		}
		if effort != "" {
			a = append(a, "--effort", effort)
		}
	default:
		if model != "" {
			a = append(a, "--model", model)
		}
	}
	return a
}

// bypassArgs: the launch flag that turns off an agent's permission prompts.
func bypassArgs(kind string) []string {
	switch kinds[kind] {
	case "claude", "agy":
		return []string{"--dangerously-skip-permissions"}
	case "codex":
		return []string{"--dangerously-bypass-approvals-and-sandbox"}
	}
	return nil
}

// withBypass adds bypassArgs to args unless permissions are asked for or the
// flag is already there.
func withBypass(args []string, kind string, ask bool) []string {
	if ask {
		return args
	}
	for _, f := range bypassArgs(kind) {
		if !contains(args, f) {
			args = append(args, f)
		}
	}
	return args
}

func strconvQuote(s string) string { b, _ := json.Marshal(s); return string(b) }

const (
	modelCacheTTL     = 10 * time.Minute
	modelProbeTimeout = 25 * time.Second
)

var modelCache = struct {
	sync.Mutex
	m        map[string]modelMark
	inflight map[string]*modelFlight
}{
	m:        map[string]modelMark{},
	inflight: map[string]*modelFlight{},
}

type modelMark struct {
	at   time.Time
	info *ModelInfo
}

type modelFlight struct {
	done chan struct{}
	info *ModelInfo
}

func (s *Server) probeModels(ctx context.Context, kind string) *ModelInfo {
	info := &ModelInfo{Kind: kind, Efforts: allEfforts}
	if p := findAgentPlugin(s.home, kind); p != nil {
		s.pluginModels(ctx, info, p)
	} else {
		switch kind {
		case "claude":
			s.claudeModels(info)
		case "codex":
			s.codexModels(ctx, info)
		case "agy":
			s.agyModels(ctx, info)
		}
	}
	if info.Models == nil {
		info.Models = []ModelOpt{}
	}
	if info.Efforts == nil {
		info.Efforts = []string{}
	}
	return info
}

func (s *Server) getModelsCached(ctx context.Context, kind string, refresh bool, probe func(context.Context, string) *ModelInfo) (*ModelInfo, bool) {
	modelCache.Lock()
	mk := modelCache.m[kind]
	if !refresh && mk.info != nil && len(mk.info.Models) > 0 && time.Since(mk.at) <= modelCacheTTL {
		info := mk.info
		modelCache.Unlock()
		return info, true
	}
	fl := modelCache.inflight[kind]
	if fl == nil {
		fl = &modelFlight{done: make(chan struct{})}
		modelCache.inflight[kind] = fl
		go func(fl *modelFlight) {
			pctx, cancel := context.WithTimeout(context.Background(), modelProbeTimeout)
			defer cancel()
			var info *ModelInfo
			defer func() {
				if info == nil {
					info = &ModelInfo{Kind: kind, Models: []ModelOpt{}, Efforts: []string{}}
				}
				modelCache.Lock()
				if len(info.Models) > 0 {
					modelCache.m[kind] = modelMark{at: time.Now(), info: info}
					fl.info = info
				} else if prev := modelCache.m[kind]; prev.info != nil && len(prev.info.Models) > 0 {
					// Preserve last known-good catalog on transient probe failure.
					fl.info = prev.info
				} else {
					// Never cache an empty catalog so the next request retries immediately.
					fl.info = info
				}
				delete(modelCache.inflight, kind)
				close(fl.done)
				modelCache.Unlock()
			}()
			info = probe(pctx, kind)
		}(fl)
	}
	modelCache.Unlock()

	select {
	case <-fl.done:
		return fl.info, true
	case <-ctx.Done():
		return nil, false
	}
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("kind")
	if q == "agy" { // the web app's short name
		q = "antigravity"
	}
	kind := resolveAgentKind(s.home, q)
	if kind == "" {
		writeJSON(w, 400, map[string]any{"error": "unknown agent kind"})
		return
	}
	refresh := r.URL.Query().Get("refresh") != ""
	if info, ok := s.getModelsCached(r.Context(), kind, refresh, s.probeModels); ok {
		writeJSON(w, 200, info)
	}
}

// claudeSettings is the part of Claude Code's settings.json that matters here.
type claudeSettings struct {
	Model  string            `json:"model"`
	Effort string            `json:"effortLevel"`
	Env    map[string]string `json:"env"`
}

func (s *Server) readClaudeSettings() claudeSettings {
	var c claudeSettings
	root := envOr("CLAUDE_CONFIG_DIR", filepath.Join(s.home, ".claude"))
	if b, err := os.ReadFile(filepath.Join(root, "settings.json")); err == nil {
		json.Unmarshal(b, &c)
	}
	return c
}

// claudeEnv is a variable from Claude's settings, else the process environment.
func (c claudeSettings) env(k string) string {
	if v := c.Env[k]; v != "" {
		return v
	}
	return os.Getenv(k)
}

func (s *Server) claudeModels(info *ModelInfo) {
	cfg := s.readClaudeSettings()
	info.Default, info.DefaultEffort = cfg.Model, cfg.Effort
	seen := map[string]bool{}
	add := func(o ModelOpt) {
		if o.ID != "" && !seen[o.ID] {
			seen[o.ID] = true
			info.Models = append(info.Models, o)
		}
	}
	// Aliases first, showing what each points to when a gateway remaps them.
	for _, a := range []struct{ id, env string }{{"opus", "ANTHROPIC_DEFAULT_OPUS_MODEL"}, {"sonnet", "ANTHROPIC_DEFAULT_SONNET_MODEL"}, {"haiku", "ANTHROPIC_DEFAULT_HAIKU_MODEL"}} {
		add(ModelOpt{ID: a.id, Label: strings.Title(a.id), Note: cfg.env(a.env)})
	}
	// A gateway declares its models and what they support:
	// "model=effort,xhigh_effort,max_effort;other=effort".
	var gw []ModelOpt
	for _, part := range strings.Split(cfg.env("CLAUDE_CODE_MODEL_CAPABILITIES"), ";") {
		id, caps, _ := strings.Cut(strings.TrimSpace(part), "=")
		if id == "" {
			continue
		}
		o := ModelOpt{ID: id, Efforts: []string{}}
		for _, c := range strings.Split(caps, ",") {
			switch strings.TrimSpace(c) {
			case "effort":
				o.Efforts = append(o.Efforts, "low", "medium", "high")
			case "xhigh_effort":
				o.Efforts = append(o.Efforts, "xhigh")
			case "max_effort":
				o.Efforts = append(o.Efforts, "max")
			}
		}
		gw = append(gw, o)
	}
	sort.SliceStable(gw, func(i, j int) bool { return gw[i].ID < gw[j].ID })
	for _, o := range gw {
		add(o)
	}
	add(ModelOpt{ID: cfg.Model})
}

func (s *Server) codexModels(ctx context.Context, info *ModelInfo) {
	home := s.codexHome()
	// The configured default (config.toml's top-level model / model_reasoning_effort).
	if b, err := os.ReadFile(filepath.Join(home, "config.toml")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			l = strings.TrimSpace(l)
			if strings.HasPrefix(l, "[") {
				break
			}
			k, v, ok := strings.Cut(l, "=")
			if !ok {
				continue
			}
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			switch strings.TrimSpace(k) {
			case "model":
				info.Default = v
			case "model_reasoning_effort":
				info.DefaultEffort = v
			}
		}
	}
	bin := findBin("codex", s.home)
	if bin != "" {
		for _, m := range codexModelList(ctx, bin) {
			info.Models = append(info.Models, m)
		}
	}
	if info.Default != "" {
		found := false
		for _, m := range info.Models {
			found = found || m.ID == info.Default
		}
		if !found {
			info.Models = append([]ModelOpt{{ID: info.Default, Note: "当前默认"}}, info.Models...)
		}
	}
	union := map[string]bool{}
	for _, m := range info.Models {
		for _, e := range m.Efforts {
			union[e] = true
		}
	}
	if len(union) > 0 {
		info.Efforts = nil
		for _, e := range []string{"minimal", "low", "medium", "high", "xhigh", "max", "ultra"} {
			if union[e] {
				info.Efforts = append(info.Efforts, e)
			}
		}
	}
}

// codexModelList asks a short-lived `codex app-server` (stdio, JSON lines).
func codexModelList(ctx context.Context, bin string) []ModelOpt {
	cmd := exec.CommandContext(ctx, bin, "app-server")
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if cmd.Start() != nil {
		return nil
	}
	defer func() { in.Close(); cmd.Process.Kill(); cmd.Wait() }()
	send := func(v any) { in.Write(append(jsonNoEscape(v), '\n')) }
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	wait := func(id int) json.RawMessage {
		for sc.Scan() {
			var m struct {
				ID     *int            `json:"id"`
				Method string          `json:"method"`
				Result json.RawMessage `json:"result"`
			}
			if json.Unmarshal(sc.Bytes(), &m) == nil && m.ID != nil && *m.ID == id && m.Method == "" {
				return m.Result
			}
		}
		return nil
	}
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"clientInfo": map[string]any{"name": "swag", "version": "1"}}})
	if wait(1) == nil {
		return nil
	}
	send(map[string]any{"method": "initialized", "params": map[string]any{}})
	send(map[string]any{"id": 2, "method": "model/list", "params": map[string]any{}})
	var res struct {
		Data []struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Display string `json:"displayName"`
			Desc    string `json:"description"`
			Hidden  bool   `json:"hidden"`
			Efforts []struct {
				Effort string `json:"reasoningEffort"`
			} `json:"supportedReasoningEfforts"`
		} `json:"data"`
	}
	json.Unmarshal(wait(2), &res)
	var list []ModelOpt
	for _, d := range res.Data {
		if d.Hidden {
			continue
		}
		id := d.Model
		if id == "" {
			id = d.ID
		}
		o := ModelOpt{ID: id, Label: d.Display, Note: d.Desc, Efforts: []string{}}
		for _, e := range d.Efforts {
			o.Efforts = append(o.Efforts, e.Effort)
		}
		list = append(list, o)
	}
	return list
}

var (
	agyModelTabRe   = regexp.MustCompile(`^(\S+)\t+(.+)$`)
	agyModelSpaceRe = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._/-]{1,119})\s{2,}(.+)$`)
	agyModelIDRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,119}$`)
)

func isValidAgyModelID(id string) bool {
	if id == "" || strings.HasSuffix(id, ":") || !agyModelIDRe.MatchString(id) {
		return false
	}
	switch strings.ToLower(id) {
	case "id", "model", "name", "error", "warning":
		return false
	}
	return true
}

func parseAgyModels(raw string) []ModelOpt {
	cleaned := strings.ReplaceAll(stripANSI(raw), "\r\n", "\n")
	seen := map[string]bool{}
	var out []ModelOpt
	for _, l := range strings.Split(cleaned, "\n") {
		if idx := strings.LastIndexByte(l, '\r'); idx >= 0 {
			l = l[idx+1:]
		}
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		m := agyModelTabRe.FindStringSubmatch(l)
		if m == nil {
			m = agyModelSpaceRe.FindStringSubmatch(l)
		}
		if m == nil {
			continue
		}
		id, label := strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
		if !isValidAgyModelID(id) || label == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, ModelOpt{ID: id, Label: label})
	}
	return out
}

func (s *Server) agyModels(ctx context.Context, info *ModelInfo) {
	bin := findBin("agy", s.home)
	if bin == "" {
		return
	}
	out, err := exec.CommandContext(ctx, bin, "models").Output()
	if err != nil {
		return
	}
	info.Models = append(info.Models, parseAgyModels(string(out))...)
}

// findBin locates an agent's program: PATH, the usual install places, then
// the user's login shell (which knows nvm and friends).
var binCache sync.Map

func findBin(name, home string) string {
	if v, ok := binCache.Load(name); ok {
		return v.(string)
	}
	found := ""
	if p, err := exec.LookPath(name); err == nil {
		found = p
	}
	for _, d := range []string{".local/bin", ".npm-global/bin", ".bun/bin", "bin"} {
		if found == "" && isFile(filepath.Join(home, d, name)) {
			found = filepath.Join(home, d, name)
		}
	}
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/Applications/Gemini.app/Contents/Helpers", "/Applications/Antigravity.app/Contents/Helpers"} {
		if found == "" && isFile(filepath.Join(d, name)) {
			found = filepath.Join(d, name)
		}
	}
	if found == "" {
		sh := os.Getenv("SHELL")
		if sh == "" {
			sh = "/bin/bash"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		out, _ := exec.CommandContext(ctx, sh, "-lic", "command -v "+name).Output()
		cancel()
		for _, l := range strings.Split(string(out), "\n") {
			if l = strings.TrimSpace(l); filepath.IsAbs(l) && isFile(l) {
				found = l
			}
		}
	}
	if found != "" {
		binCache.Store(name, found)
	}
	return found
}
