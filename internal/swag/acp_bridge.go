package swag

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

func normalizeACPCwd(raw string) string {
	d := strings.TrimSpace(raw)
	if d == "" {
		d, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(d); err == nil {
		return abs
	}
	return d
}

// runACPBridge drives a declarative ACP v1.4 stdio agent inside a herdr terminal
// pane, accepting bracketed-paste or line prompts on stdin and printing live
// assistant output + idle prompt (`› `) on stdout.
func runACPBridge(args []string) {
	fs := flag.NewFlagSet("_bridge", flag.ExitOnError)
	model := fs.String("model", "", "override model id")
	effort := fs.String("effort", "", "optional reasoning effort")
	resume := fs.String("resume", "", "optional session id to resume")
	cwd := fs.String("cwd", "", "working directory")
	autoApprove := fs.Bool("auto-approve", true, "auto-approve tool permission requests")
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: swag _bridge <plugin-id> [--model M] [--effort E] [--resume ID] [--cwd DIR] [--auto-approve]")
		os.Exit(2)
	}
	pluginID := args[0]
	_ = fs.Parse(args[1:])

	home, _ := os.UserHomeDir()
	spec := findAgentPlugin(home, pluginID)
	if spec == nil {
		fmt.Fprintf(os.Stderr, "swag _bridge: unknown agent plugin %q (expected ~/.swag/agents/%s.json)\n", pluginID, pluginID)
		os.Exit(1)
	}
	workDir := normalizeACPCwd(*cwd)

	cmdArgs := append([]string{}, spec.Args...)
	if *autoApprove {
		cmdArgs = append(cmdArgs, "--auto-approve")
	}
	cmd := exec.Command(spec.Command, cmdArgs...)
	cmd.Dir = workDir
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	for k, v := range spec.Env {
		if pluginEnvKeyRe.MatchString(k) {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	chosenModel := strings.TrimSpace(*model)
	if chosenModel == "" {
		chosenModel = spec.DefaultModel
	}
	if chosenModel != "" && spec.ModelEnv != "" && pluginEnvKeyRe.MatchString(spec.ModelEnv) {
		cmd.Env = append(cmd.Env, spec.ModelEnv+"="+chosenModel)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		fmt.Fprintf(os.Stderr, "swag _bridge: stdin pipe: %v\n", err)
		os.Exit(1)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintf(os.Stderr, "swag _bridge: stdout pipe: %v\n", err)
		os.Exit(1)
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "swag _bridge: start %s: %v\n", spec.Command, err)
		os.Exit(1)
	}

	client := newACPClient(stdin, stdout, *autoApprove)
	if _, err := client.call("initialize", map[string]any{
		"protocolVersion": 1,
		"clientInfo":      map[string]any{"name": "swag", "version": version},
	}); err != nil {
		fmt.Fprintf(os.Stderr, "swag _bridge: initialize: %v\n", err)
		_ = cmd.Process.Kill()
		os.Exit(1)
	}
	var sessRes json.RawMessage
	if rid := strings.TrimSpace(*resume); rid != "" {
		if r, rerr := client.call("session/resume", map[string]any{"sessionId": rid, "cwd": workDir}); rerr == nil {
			sessRes = r
		} else if r, lerr := client.call("session/load", map[string]any{"sessionId": rid, "cwd": workDir}); lerr == nil {
			sessRes = r
		}
	}
	if len(sessRes) == 0 {
		sessRes, err = client.call("session/new", map[string]any{"cwd": workDir, "mcpServers": []any{}})
		if err != nil {
			fmt.Fprintf(os.Stderr, "swag _bridge: session/new: %v\n", err)
			_ = cmd.Process.Kill()
			os.Exit(1)
		}
	}
	var sess struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(sessRes, &sess)
	if sess.SessionID == "" {
		sess.SessionID = strings.TrimSpace(*resume)
	}
	if sess.SessionID == "" {
		fmt.Fprintln(os.Stderr, "swag _bridge: empty sessionId from ACP agent")
		_ = cmd.Process.Kill()
		os.Exit(1)
	}
	if ef := strings.TrimSpace(*effort); ef != "" {
		if _, cerr := client.call("session/set_config_option", map[string]any{"sessionId": sess.SessionID, "configId": "effort", "value": ef}); cerr != nil {
			_, _ = client.call("session/config/set", map[string]any{"sessionId": sess.SessionID, "key": "effort", "value": ef})
		}
	}

	var closeOnce sync.Once
	gracefulClose := func() {
		closeOnce.Do(func() {
			_, _ = client.call("session/close", map[string]any{"sessionId": sess.SessionID})
			_ = stdin.Close()
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		})
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		gracefulClose()
		os.Exit(0)
	}()

	fmt.Printf("%s (%s) ready [swag-session:%s]\n", spec.Label, chosenModel, sess.SessionID)
	fmt.Print("› ")

	reader := bufio.NewReader(os.Stdin)
	for {
		prompt, ok := readTerminalPrompt(reader)
		if !ok {
			break
		}
		if prompt == "" {
			fmt.Print("› ")
			continue
		}
		if prompt == "/exit" || prompt == "/quit" {
			break
		}
		_, err := client.call("session/prompt", map[string]any{
			"sessionId": sess.SessionID,
			"prompt":    []map[string]any{{"type": "text", "text": prompt}},
		})
		if err != nil {
			fmt.Fprintf(os.Stdout, "\nerror: %v\n", err)
		}
		fmt.Printf("\n[swag-session:%s]\n[swag-turn-done]\n› ", sess.SessionID)
	}
	gracefulClose()
}

// readTerminalPrompt reads either a bracketed-paste block (\x1b[200~...\x1b[201~)
// or a single line from stdin.
func readTerminalPrompt(r *bufio.Reader) (string, bool) {
	line, err := r.ReadString('\n')
	if err != nil && line == "" {
		return "", false
	}
	if strings.Contains(line, "\x1b[200~") {
		var b strings.Builder
		b.WriteString(strings.ReplaceAll(line, "\x1b[200~", ""))
		for !strings.Contains(b.String(), "\x1b[201~") {
			next, nerr := r.ReadString('\n')
			if next != "" {
				b.WriteString(next)
			}
			if nerr != nil {
				break
			}
		}
		s := strings.ReplaceAll(b.String(), "\x1b[201~", "")
		return strings.TrimSpace(s), true
	}
	return strings.TrimSpace(line), true
}

type acpRPCMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type acpClient struct {
	w           io.Writer
	wmu         sync.Mutex
	autoApprove bool
	nextID      atomic.Int64
	mu          sync.Mutex
	pending     map[string]chan acpRPCMsg
}

func newACPClient(w io.Writer, r io.Reader, autoApprove bool) *acpClient {
	c := &acpClient{
		w:           w,
		autoApprove: autoApprove,
		pending:     map[string]chan acpRPCMsg{},
	}
	go c.readLoop(r)
	return c
}

func (c *acpClient) sendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	_, err = c.w.Write(b)
	c.wmu.Unlock()
	return err
}

func (c *acpClient) call(method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	key := fmt.Sprintf("%d", id)
	ch := make(chan acpRPCMsg, 1)
	c.mu.Lock()
	c.pending[key] = ch
	c.mu.Unlock()
	if err := c.sendJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, err
	}
	resp, ok := <-ch
	if !ok {
		return nil, io.EOF
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("acp %s (%d): %s", method, resp.Error.Code, resp.Error.Message)
	}
	return resp.Result, nil
}

func (c *acpClient) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg acpRPCMsg
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		if msg.Method != "" {
			c.handleInbound(msg)
			continue
		}
		key := strings.TrimSpace(string(msg.ID))
		c.mu.Lock()
		ch := c.pending[key]
		delete(c.pending, key)
		c.mu.Unlock()
		if ch != nil {
			ch <- msg
			close(ch)
		}
	}
	c.mu.Lock()
	for k, ch := range c.pending {
		close(ch)
		delete(c.pending, k)
	}
	c.mu.Unlock()
}

func (c *acpClient) handleInbound(msg acpRPCMsg) {
	switch msg.Method {
	case "session/update":
		var p struct {
			Update struct {
				SessionUpdate string `json:"sessionUpdate"`
				Content       struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				Title string `json:"title"`
			} `json:"update"`
		}
		if json.Unmarshal(msg.Params, &p) == nil {
			switch p.Update.SessionUpdate {
			case "agent_message_chunk":
				if p.Update.Content.Text != "" {
					fmt.Print(p.Update.Content.Text)
				}
			case "tool_call":
				if p.Update.Title != "" {
					fmt.Printf("\n• %s…\n", p.Update.Title)
				}
			}
		}
	case "session/request_permission":
		if len(msg.ID) == 0 {
			return
		}
		var p struct {
			Options []struct {
				OptionID string `json:"optionId"`
				Kind     string `json:"kind"`
			} `json:"options"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		chosen := ""
		for _, o := range p.Options {
			if c.autoApprove && (strings.Contains(o.Kind, "allow") || chosen == "") {
				chosen = o.OptionID
				if strings.Contains(o.Kind, "allow_once") {
					break
				}
			}
		}
		if chosen == "" && len(p.Options) > 0 {
			chosen = p.Options[0].OptionID
		}
		_ = c.sendJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      json.RawMessage(msg.ID),
			"result":  map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": chosen}},
		})
	}
}
