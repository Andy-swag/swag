package swag

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Declarative external agent plugin registry loaded from ~/.swag/agents/*.json.
// Supports protocol "acp" (ACP v1 stdio server driven by `swag _bridge <id>`)
// and protocol "tui" (custom terminal agent launched inside a herdr pane).

var (
	pluginIDRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	pluginEnvKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
)

type AgentPluginSpec struct {
	ID            string            `json:"id"`
	Kind          string            `json:"kind,omitempty"`
	Label         string            `json:"label,omitempty"`
	Name          string            `json:"name,omitempty"`
	Protocol      string            `json:"protocol,omitempty"` // "acp" | "tui"
	Command       string            `json:"command"`
	Args          []string          `json:"args,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	ModelsCommand []string          `json:"models_command,omitempty"`
	HealthCommand []string          `json:"health_command,omitempty"`
	QuotaURL      string            `json:"quota_url,omitempty"`
	DefaultModel  string            `json:"default_model,omitempty"`
	ModelEnv      string            `json:"model_env,omitempty"`
	ModelFlag     string            `json:"model_flag,omitempty"`
	EffortFlag    string            `json:"effort_flag,omitempty"`
	BypassArgs    []string          `json:"bypass_args,omitempty"`
	Models        []json.RawMessage `json:"models,omitempty"`
	Efforts       []string          `json:"efforts,omitempty"`
}

func (p *AgentPluginSpec) normalize(home string) bool {
	if p == nil {
		return false
	}
	if p.ID == "" {
		p.ID = p.Kind
	}
	p.ID = strings.ToLower(strings.TrimSpace(p.ID))
	if !pluginIDRe.MatchString(p.ID) || kinds[p.ID] != "" {
		return false
	}
	if p.Label == "" {
		p.Label = p.Name
	}
	if p.Label == "" {
		p.Label = p.ID
	}
	p.Protocol = strings.ToLower(strings.TrimSpace(p.Protocol))
	if p.Protocol == "" {
		p.Protocol = "tui"
	}
	if p.Protocol != "acp" && p.Protocol != "tui" {
		return false
	}
	p.Command = expandHomePath(home, strings.TrimSpace(p.Command))
	return p.Command != ""
}

func expandHomePath(home, p string) string {
	if home == "" || p == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

func agentPluginsDir(home string) string {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if d := os.Getenv("SWAG_HOME"); d != "" {
		return filepath.Join(d, "agents")
	}
	return filepath.Join(home, ".swag", "agents")
}

func listAgentPlugins(home string) []*AgentPluginSpec {
	dir := agentPluginsDir(home)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []*AgentPluginSpec
	seen := map[string]bool{}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil || len(b) > 64*1024 {
			continue
		}
		var spec AgentPluginSpec
		if json.Unmarshal(b, &spec) != nil || !spec.normalize(home) || seen[spec.ID] {
			continue
		}
		seen[spec.ID] = true
		out = append(out, &spec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func findAgentPlugin(home, id string) *AgentPluginSpec {
	want := strings.ToLower(strings.TrimSpace(id))
	if want == "" {
		return nil
	}
	for _, p := range listAgentPlugins(home) {
		if p.ID == want {
			return p
		}
	}
	return nil
}

// resolveAgentKind returns the canonical herdr/plugin kind if built-in or registered.
func resolveAgentKind(home, kind string) string {
	if k := kinds[kind]; k != "" {
		return k
	}
	if p := findAgentPlugin(home, kind); p != nil {
		return p.ID
	}
	return ""
}

func pluginBinaryAvailable(p *AgentPluginSpec) bool {
	if p == nil || p.Command == "" {
		return false
	}
	if filepath.IsAbs(p.Command) {
		return isFile(p.Command)
	}
	_, err := exec.LookPath(p.Command)
	return err == nil
}

// pluginHealthy verifies binary availability and, when health_command is
// configured in the plugin spec, runs a bounded probe so nodes with an
// unconfigured/offline daemon do not advertise the plugin as dispatchable.
func pluginHealthy(p *AgentPluginSpec) bool {
	if !pluginBinaryAvailable(p) {
		return false
	}
	if len(p.HealthCommand) == 0 {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.Command, p.HealthCommand...)
	if len(p.Env) > 0 {
		env := os.Environ()
		for k, v := range p.Env {
			if pluginEnvKeyRe.MatchString(k) {
				env = append(env, k+"="+v)
			}
		}
		cmd.Env = env
	}
	return cmd.Run() == nil
}

func parsePluginModelsJSON(raw []byte) []ModelOpt {
	trimmed := bytes.TrimSpace(raw)
	// Skip any non-JSON preamble lines (e.g. stderr/info banners).
	if idx := bytes.IndexAny(trimmed, "[{"); idx > 0 {
		trimmed = trimmed[idx:]
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(trimmed, &arr); err != nil {
		var wrap struct {
			Models []json.RawMessage `json:"models"`
			Items  []json.RawMessage `json:"items"`
		}
		if json.Unmarshal(trimmed, &wrap) != nil {
			return nil
		}
		if len(wrap.Models) > 0 {
			arr = wrap.Models
		} else {
			arr = wrap.Items
		}
	}
	seen := map[string]bool{}
	var out []ModelOpt
	for _, item := range arr {
		b := bytes.TrimSpace(item)
		if len(b) == 0 {
			continue
		}
		if b[0] == '"' {
			var id string
			if json.Unmarshal(b, &id) == nil {
				id = strings.TrimSpace(id)
				if id != "" && !seen[id] {
					seen[id] = true
					out = append(out, ModelOpt{ID: id, Label: id})
				}
			}
			continue
		}
		var obj struct {
			ID          string   `json:"id"`
			Key         string   `json:"key"`
			Label       string   `json:"label"`
			DisplayName string   `json:"display_name"`
			Name        string   `json:"name"`
			Note        string   `json:"note"`
			Efforts     []string `json:"efforts"`
			Compatible  *bool    `json:"compatible"`
		}
		if json.Unmarshal(b, &obj) != nil {
			continue
		}
		if obj.Compatible != nil && !*obj.Compatible {
			continue
		}
		id := strings.TrimSpace(obj.ID)
		if id == "" {
			id = strings.TrimSpace(obj.Key)
		}
		if id == "" || seen[id] {
			continue
		}
		label := strings.TrimSpace(obj.Label)
		if label == "" {
			label = strings.TrimSpace(obj.DisplayName)
		}
		if label == "" {
			label = strings.TrimSpace(obj.Name)
		}
		if label == "" {
			label = id
		}
		seen[id] = true
		out = append(out, ModelOpt{ID: id, Label: label, Note: strings.TrimSpace(obj.Note), Efforts: obj.Efforts})
	}
	return out
}

func (s *Server) pluginModels(ctx context.Context, info *ModelInfo, p *AgentPluginSpec) {
	info.Default = p.DefaultModel
	if len(p.Efforts) > 0 {
		info.Efforts = append([]string{}, p.Efforts...)
	}
	if len(p.ModelsCommand) > 0 && pluginBinaryAvailable(p) {
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(pctx, p.Command, p.ModelsCommand...)
		cmd.Env = os.Environ()
		for k, v := range p.Env {
			if pluginEnvKeyRe.MatchString(k) {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		if out, err := cmd.Output(); err == nil {
			info.Models = append(info.Models, parsePluginModelsJSON(out)...)
		}
	}
	if len(info.Models) == 0 && len(p.Models) > 0 {
		raw, _ := json.Marshal(p.Models)
		info.Models = append(info.Models, parsePluginModelsJSON(raw)...)
	}
	if len(info.Models) == 0 && p.DefaultModel != "" {
		info.Models = append(info.Models, ModelOpt{ID: p.DefaultModel, Label: p.DefaultModel})
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (s *Server) startPluginAgent(ctx context.Context, machine string, p *AgentPluginSpec, name, cwd, label string, args []string, authProfile string) (paneID, wsID string, err error) {
	wsID, paneID, err = s.herdr.CreateWorkspace(ctx, machine, cwd, label)
	if err != nil {
		return "", "", err
	}
	s.herdr.Remember(paneID, name)
	if err := sleepCtx(ctx, 350*time.Millisecond); err != nil {
		return paneID, wsID, err
	}
	envMap := map[string]string{}
	for k, v := range getAuthProfileEnv(authProfile) {
		envMap[k] = v
	}
	for k, v := range p.Env {
		if pluginEnvKeyRe.MatchString(k) {
			envMap[k] = v
		}
	}
	var parts []string
	if cmd := buildEnvExportCmd(envMap); cmd != "" {
		parts = append(parts, strings.TrimSpace(cmd))
	}
	if p.Protocol == "acp" {
		launch := []string{"swag", "_bridge", p.ID, "--auto-approve"}
		launch = append(launch, args...)
		var q []string
		for _, a := range launch {
			q = append(q, shellQuote(a))
		}
		parts = append(parts, strings.Join(q, " "))
	} else {
		launch := append([]string{p.Command}, p.Args...)
		launch = append(launch, args...)
		var q []string
		for _, a := range launch {
			q = append(q, shellQuote(a))
		}
		parts = append(parts, strings.Join(q, " "))
	}
	fullCmd := strings.Join(parts, " && ")
	if err := s.herdr.Call(ctx, "pane.send_text", map[string]any{"pane_id": paneID, "text": fullCmd}, nil); err != nil {
		return paneID, wsID, err
	}
	if err := sleepCtx(ctx, 150*time.Millisecond); err != nil {
		return paneID, wsID, err
	}
	if err := s.herdr.Call(ctx, "pane.send_keys", map[string]any{"pane_id": paneID, "keys": []string{"enter"}}, nil); err != nil {
		return paneID, wsID, err
	}
	return paneID, wsID, nil
}
