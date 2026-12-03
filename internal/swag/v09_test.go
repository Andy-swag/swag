package swag

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentPluginRegistryAndModelParsing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SWAG_HOME", dir)
	agentsDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := `{
		"id": "demo-acp",
		"label": "Demo ACP",
		"protocol": "acp",
		"command": "/bin/echo",
		"default_model": "demo-v1",
		"model_env": "DEMO_MODEL",
		"models": ["demo-v1", {"key": "demo-v2", "display_name": "Demo V2"}]
	}`
	if err := os.WriteFile(filepath.Join(agentsDir, "demo-acp.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	p := findAgentPlugin(dir, "demo-acp")
	if p == nil || p.Protocol != "acp" || p.DefaultModel != "demo-v1" {
		t.Fatalf("unexpected plugin: %#v", p)
	}
	if resolveAgentKind(dir, "demo-acp") != "demo-acp" {
		t.Fatalf("expected resolveAgentKind to recognize demo-acp")
	}
	if got := parseAgentsHeader("codex,agy,demo-acp"); len(got) != 3 || got[2] != "demo-acp" {
		t.Fatalf("expected parseAgentsHeader to preserve plugin id, got %v", got)
	}

	raw := []byte("info preamble line\n[{\"key\":\"m1\",\"display_name\":\"Model One\",\"compatible\":true},{\"key\":\"m2\",\"display_name\":\"Skip\",\"compatible\":false},\"m3\"]")
	opts := parsePluginModelsJSON(raw)
	if len(opts) != 2 || opts[0].ID != "m1" || opts[0].Label != "Model One" || opts[1].ID != "m3" {
		t.Fatalf("unexpected parsed plugin models: %#v", opts)
	}
}

func TestReadTerminalPromptBracketedPaste(t *testing.T) {
	in := "\x1b[200~line one\nline two\x1b[201~\n"
	got, ok := readTerminalPrompt(bufio.NewReader(strings.NewReader(in)))
	if !ok || got != "line one\nline two" {
		t.Fatalf("unexpected bracketed paste read: ok=%v got=%q", ok, got)
	}
}

func TestIsTransientDeliverErr(t *testing.T) {
	if !isTransientDeliverErr(&HerdrError{Code: "machine_offline", Message: "offline"}) {
		t.Fatal("machine_offline should be transient")
	}
	if !isTransientDeliverErr(os.ErrDeadlineExceeded) {
		t.Fatal("i/o timeout should be transient")
	}
	if isTransientDeliverErr(&HerdrError{Code: "agent_blocked", Message: "showing a question"}) {
		t.Fatal("agent_blocked should not be treated as transient transport error")
	}
}

func TestParseAgyUsageJSON(t *testing.T) {
	raw := []byte(`{"status":"OK","command":{"data":{"groups":[{"name":"Gemini 4","buckets":[{"name":"5h","remaining_fraction":0.82,"reset_time":"2026-12-03T18:00:00Z"},{"name":"Weekly","remaining_fraction":0.64}]}]}}}`)
	wins, note := parseAgyUsageJSON(raw)
	if note != "" || len(wins) != 2 {
		t.Fatalf("unexpected parseAgyUsageJSON: wins=%#v note=%q", wins, note)
	}
	if wins[0].Label != "Gemini 4 · 5h" || int(wins[0].RemainPct) != 82 || wins[0].ResetsAt == 0 {
		t.Fatalf("unexpected first window: %#v", wins[0])
	}
	if wins[1].Label != "Gemini 4 · Weekly" || int(wins[1].RemainPct) != 64 {
		t.Fatalf("unexpected second window: %#v", wins[1])
	}
}

func TestCrossChannelEscalationLadder(t *testing.T) {
	if got := nextEscalationHint(&Worker{Kind: "ext-fast"}); got != "--role L2-simple" {
		t.Fatalf("expected L1->L2 escalation, got %q", got)
	}
	if got := nextEscalationHint(&Worker{Kind: "ext-acp", Model: "m-medium"}); got != "--role L3-standard" {
		t.Fatalf("expected L2->L3 escalation, got %q", got)
	}
	if got := nextEscalationHint(&Worker{Kind: "ext-acp", Model: "m-high"}); got != "--role L4-deep" {
		t.Fatalf("expected L3->L4 escalation, got %q", got)
	}
}
