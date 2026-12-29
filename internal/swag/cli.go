package swag

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The same binary doubles as the tool surface for router and worker sessions:
// `swag reply|spawn|send|report|show|list|timer|…` talk to the local server.

var cliCommands = map[string]func([]string) error{
	"reply": cliReply, "spawn": cliSpawn, "send": cliSend, "report": cliReport,
	"subscribe": cliSubscribe, "stop": cliStop, "answer": cliAnswer, "show": cliShow, "list": cliList,
	"timer": cliTimer, "todo": cliTodo, "say": cliSay, "hook": cliHook, "pair": cliPair, "memory": cliMemory, "peer": cliPeer, "approve-human": cliApproveHuman,
}

func swagDir() string {
	if d := os.Getenv("SWAG_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".swag")
}

func runCLI(cmd string, args []string) {
	if err := cliCommands[cmd](args); err != nil {
		fmt.Fprintln(os.Stderr, "swag "+cmd+":", err)
		os.Exit(1)
	}
}

func cliCall(method, path string, body any) ([]byte, error) {
	base, tok, err := cliTarget()
	if err != nil {
		return nil, err
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, base+path, rd)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("swag server unreachable: %w", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e struct{ Error string }
		if json.Unmarshal(out, &e) == nil && e.Error != "" {
			return nil, fmt.Errorf("%s", e.Error)
		}
		return nil, fmt.Errorf("%s", strings.TrimSpace(string(out)))
	}
	return out, nil
}

// cliTarget finds the hub: on a computer joined with `swag node`, its hub
// (with this computer's token); otherwise the hub running on this machine.
func cliTarget() (base, token string, err error) {
	if c, ok := loadNodeConfig(); ok {
		return strings.TrimRight(c.Hub, "/"), c.Token, nil
	}
	dir := swagDir()
	tok, err := os.ReadFile(filepath.Join(dir, "token"))
	if err != nil {
		return "", "", fmt.Errorf("no token in %s (is the swag server set up?)", dir)
	}
	addr, err := os.ReadFile(filepath.Join(dir, "addr"))
	if err != nil {
		return "", "", fmt.Errorf("swag server is not running (no %s/addr)", dir)
	}
	a := strings.TrimSpace(string(addr))
	if !strings.Contains(a, "://") {
		a = "http://" + a
	}
	return a, strings.TrimSpace(string(tok)), nil
}

// cliPair prints a one-time code: a QR code for a phone, or the command that
// joins another computer.
func cliPair(args []string) error {
	fs := flag.NewFlagSet("pair", flag.ExitOnError)
	computer := fs.Bool("computer", false, "pair another computer instead of a phone")
	fs.Parse(args)
	kind := "browser"
	if *computer {
		kind = "machine"
	}
	b, err := cliCall("POST", "/api/pair/new", map[string]any{"kind": kind})
	if err != nil {
		return err
	}
	var r struct {
		Code      string   `json:"code"`
		Addresses []string `json:"addresses"`
	}
	json.Unmarshal(b, &r)
	if len(r.Addresses) == 0 {
		return fmt.Errorf("hub has no address")
	}
	if *computer {
		fmt.Printf("\n  在要加入的电脑上运行（10 分钟内有效，只能用一次）：\n\n    swag node --hub %s --code %s\n\n", r.Addresses[0], r.Code)
		if len(r.Addresses) > 1 {
			fmt.Printf("  连不上的话换一个地址：%s\n\n", strings.Join(r.Addresses[1:], "  "))
		}
		return nil
	}
	u := pairURL(r.Addresses[0], r.Code)
	fmt.Printf("\n  用手机扫码（10 分钟内有效，只能用一次）：\n\n")
	printQR(os.Stdout, u)
	fmt.Printf("\n  %s\n\n", u)
	return nil
}

// textArg joins positional args; "-" (or nothing, with piped stdin) reads stdin.
func textArg(fs *flag.FlagSet) (string, error) {
	t := strings.Join(fs.Args(), " ")
	if t == "-" || (t == "" && !isTerminal(os.Stdin)) {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", err
		}
		t = string(b)
	}
	if strings.TrimSpace(t) == "" {
		return "", fmt.Errorf("text is required")
	}
	return t, nil
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func printResult(b []byte) {
	var m map[string]any
	if json.Unmarshal(b, &m) == nil {
		if w, ok := m["warning"].(string); ok {
			fmt.Println("warning:", w)
		}
		delete(m, "warning")
		out, _ := json.Marshal(m)
		fmt.Println(string(out))
		return
	}
	os.Stdout.Write(b)
}

type flagList []string

func (l *flagList) String() string     { return strings.Join(*l, ", ") }
func (l *flagList) Set(v string) error { *l = append(*l, v); return nil }

// reorderFlagArgs moves known flags (and their values) ahead of positional
// arguments so Go's flag.FlagSet parses forms like `swag reply "text" --opt A`
// instead of swallowing `--opt` into the message text. A bare "--" stops
// reordering so callers can still pass literal flag-like text.
func reorderFlagArgs(fs *flag.FlagSet, args []string) []string {
	var flagsOut, posOut []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posOut = append(posOut, args[i:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			trimmed := strings.TrimLeft(a, "-")
			name, _, hasEq := strings.Cut(trimmed, "=")
			if f := fs.Lookup(name); f != nil {
				flagsOut = append(flagsOut, a)
				isBool := false
				if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
					isBool = true
				}
				if !hasEq && !isBool && i+1 < len(args) {
					i++
					flagsOut = append(flagsOut, args[i])
				}
				continue
			}
		}
		posOut = append(posOut, a)
	}
	return append(flagsOut, posOut...)
}

func parseReply(args []string, in io.Reader, tty bool) (map[string]any, error) {
	fs := flag.NewFlagSet("reply", flag.ContinueOnError)
	thread := fs.String("thread", mainThread, "thread to reply in")
	re := fs.String("re", "", "the event (#t123) this answers, shown to the human as a quote")
	var opts flagList
	fs.Var(&opts, "opt", "quick-reply choice button for the human (repeatable)")
	check := fs.Bool("check", false, "mark as needing the human's review or action (without --opt)")
	suggest := fs.String("suggest", "", "optional follow-up prediction rendered inline below the reply (accepted via Tab)")
	appAct := fs.String("approval-action", "", "bind an approval action namespace to this reply")
	appTgt := fs.String("approval-target", "", "bind an approval target to this reply")
	appSHA := fs.String("approval-sha256", "", "bind a payload sha256 to this reply")
	appBody := fs.String("approval-body-file", "", "preview and bind the UTF-8 draft in this file (same digest as approve-human --body-file)")
	appOpt := fs.String("approve-option", "", "option label that activates the approval token")
	if err := fs.Parse(reorderFlagArgs(fs, args)); err != nil {
		return nil, err
	}
	t := strings.Join(fs.Args(), " ")
	if t == "-" || (t == "" && !tty && in != nil) {
		b, err := io.ReadAll(in)
		if err != nil {
			return nil, err
		}
		t = string(b)
	}
	if strings.TrimSpace(t) == "" {
		return nil, fmt.Errorf("text is required")
	}
	body := map[string]any{"text": t, "thread": *thread, "re": *re}
	if len(opts) > 0 {
		body["options"] = []string(opts)
	}
	if *check {
		body["check"] = true
	}
	if strings.TrimSpace(*suggest) != "" {
		body["suggest"] = *suggest
	}
	if *appBody != "" {
		if *appAct == "" || *appTgt == "" {
			return nil, fmt.Errorf("--approval-body-file requires --approval-action and --approval-target")
		}
		draft, err := readApprovalBody(*appBody)
		if err != nil {
			return nil, err
		}
		digest := sha256HexString(draft)
		if *appSHA != "" && !strings.EqualFold(strings.TrimSpace(*appSHA), digest) {
			return nil, fmt.Errorf("--approval-body-file does not match --approval-sha256")
		}
		*appSHA = digest
		body["approval_body"] = draft
	}
	if *appAct != "" {
		body["approval_action"] = *appAct
		body["approval_target"] = *appTgt
		body["approval_sha256"] = *appSHA
		if *appOpt != "" {
			body["approve_option"] = *appOpt
		}
	}
	return body, nil
}

func cliReply(args []string) error {
	body, err := parseReply(args, os.Stdin, isTerminal(os.Stdin))
	if err == flag.ErrHelp {
		return nil
	}
	if err != nil {
		return err
	}
	b, err := cliCall("POST", "/api/super/reply", body)
	if err == nil {
		printResult(b)
	}
	return err
}

func cliSay(args []string) error {
	fs := flag.NewFlagSet("say", flag.ExitOnError)
	fs.Parse(args)
	t, err := textArg(fs)
	if err != nil {
		return err
	}
	b, err := cliCall("POST", "/api/super/say", map[string]any{"text": t})
	if err == nil {
		printResult(b)
	}
	return err
}

var spawnValueFlags = map[string]bool{
	"kind": true, "cwd": true, "thread": true, "name": true, "machine": true,
	"group": true, "role": true, "auth-profile": true, "model": true,
	"effort": true, "resume": true, "task": true,
}

func isWorkerSlugToken(s string) bool {
	if s == "" || len(s) > 64 || strings.HasPrefix(s, "-") {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func parseSpawnArgs(args []string, in io.Reader, tty bool) (map[string]any, error) {
	vals := map[string]string{"thread": mainThread}
	seen := map[string]bool{}
	var sub, oneShot bool
	var pos []string

	i := 0
	if len(args) >= 2 && isWorkerSlugToken(args[0]) && strings.HasPrefix(args[1], "-") {
		vals["name"] = args[0]
		seen["name"] = true
		i = 1
	}
	for ; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if a == "-h" || a == "--help" {
			return nil, flag.ErrHelp
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			trimmed := strings.TrimLeft(a, "-")
			name, eqVal, hasEq := strings.Cut(trimmed, "=")
			if name == "subscribe" {
				seen["subscribe"] = true
				if hasEq {
					sub = eqVal == "true" || eqVal == "1"
				} else {
					sub = true
				}
				continue
			}
			if name == "oneshot" {
				seen["oneshot"] = true
				if hasEq {
					oneShot = eqVal == "true" || eqVal == "1"
				} else {
					oneShot = true
				}
				continue
			}
			if spawnValueFlags[name] {
				seen[name] = true
				if hasEq {
					vals[name] = eqVal
				} else if i+1 < len(args) {
					i++
					vals[name] = args[i]
				} else {
					return nil, fmt.Errorf("flag needs an argument: -%s", name)
				}
				continue
			}
			return nil, fmt.Errorf("flag provided but not defined: -%s", name)
		}
		pos = append(pos, a)
	}

	t := strings.TrimSpace(vals["task"])
	if t == "" {
		t = strings.TrimSpace(strings.Join(pos, " "))
	} else if len(pos) > 0 && vals["name"] == "" && len(pos) == 1 && isWorkerSlugToken(pos[0]) {
		vals["name"] = pos[0]
	}
	if t == "-" || (t == "" && !tty && in != nil) {
		b, err := io.ReadAll(in)
		if err != nil {
			return nil, err
		}
		t = string(b)
	}
	if strings.TrimSpace(t) == "" {
		return nil, fmt.Errorf("text is required")
	}
	body := map[string]any{
		"kind": vals["kind"], "cwd": vals["cwd"], "name": vals["name"], "task": t,
		"by": by(), "model": vals["model"], "effort": vals["effort"],
		"resume": vals["resume"], "group": vals["group"], "role": vals["role"],
		"auth_profile": vals["auth-profile"],
	}
	if seen["subscribe"] {
		body["subscribe"] = sub
	}
	if seen["oneshot"] {
		body["oneshot"] = oneShot
	}
	if seen["machine"] {
		body["machine"] = vals["machine"]
	}
	if seen["thread"] {
		body["thread"] = vals["thread"]
	}
	return body, nil
}

func cliSpawn(args []string) error {
	body, err := parseSpawnArgs(args, os.Stdin, isTerminal(os.Stdin))
	if err == flag.ErrHelp {
		fmt.Println("usage: swag spawn [--name N] [--machine M] [--group G] [--role R] [--kind K] [--model ID] [--effort E] [--cwd DIR] [--thread T] [--subscribe] [--oneshot] [--resume W] [--auth-profile P] [--task \"...\"] \"task brief\"")
		return nil
	}
	if err != nil {
		return err
	}
	b, err := cliCall("POST", "/api/super/spawn", body)
	if err == nil {
		printResult(b)
	}
	return err
}

func by() string {
	if os.Getenv("HERDR_PANE_ID") != "" {
		return routerName
	}
	return "cli"
}

func cliSend(args []string) error {
	fs := flag.NewFlagSet("send", flag.ExitOnError)
	thread := fs.String("thread", "", "thread (default: the worker's)")
	interrupt := fs.Bool("interrupt", false, "send Escape to interrupt a busy worker before delivering this message")
	fs.Parse(args)
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: swag send [--interrupt] <worker> <text>")
	}
	to := fs.Arg(0)
	b, err := cliCall("POST", "/api/super/send", map[string]any{"to": to, "text": strings.Join(fs.Args()[1:], " "), "thread": *thread, "interrupt": *interrupt})
	if err == nil {
		printResult(b)
	}
	return err
}

func cliReport(args []string) error {
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	worker := fs.String("worker", "", "worker name (default: detected from the herdr pane)")
	done := fs.Bool("done", false, "auto-hibernate this worker after a 6s grace window (resumable via --resume)")
	fs.Parse(args)
	t, err := textArg(fs)
	if err != nil {
		return err
	}
	b, err := cliCall("POST", "/api/super/report", map[string]any{"worker": *worker, "pane": os.Getenv("HERDR_PANE_ID"), "text": t, "done": *done})
	if err == nil {
		printResult(b)
	}
	return err
}

func cliSubscribe(args []string) error {
	fs := flag.NewFlagSet("subscribe", flag.ExitOnError)
	off := fs.Bool("off", false, "unsubscribe")
	fs.Parse(args)
	if fs.NArg() != 2 {
		return fmt.Errorf("usage: swag subscribe [--off] <worker> <thread>")
	}
	b, err := cliCall("POST", "/api/super/subscribe", map[string]any{"worker": fs.Arg(0), "thread": fs.Arg(1), "off": *off})
	if err == nil {
		printResult(b)
	}
	return err
}

func cliStop(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: swag stop <worker>")
	}
	b, err := cliCall("POST", "/api/super/stop", map[string]any{"worker": args[0]})
	if err == nil {
		printResult(b)
	}
	return err
}

func cliAnswer(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: swag answer <worker> <choice number | label words | esc>")
	}
	b, err := cliCall("POST", "/api/super/answer", map[string]any{"worker": args[0], "choice": strings.Join(args[1:], " ")})
	if err == nil {
		printResult(b)
	}
	return err
}

func cliShow(args []string) error {
	fs := flag.NewFlagSet("show", flag.ExitOnError)
	source := fs.String("source", "", "optional source (e.g. transcript for live worker transcript tail)")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: swag show [--source transcript] <trigger-id | thread | worker>")
	}
	path := "/api/super/show/" + fs.Arg(0)
	if strings.TrimSpace(*source) != "" {
		path += "?source=" + url.QueryEscape(strings.TrimSpace(*source))
	}
	b, err := cliCall("GET", path, nil)
	if err == nil {
		os.Stdout.Write(b)
	}
	return err
}

func cliList(args []string) error {
	b, err := cliCall("GET", "/api/super/list", nil)
	if err == nil {
		os.Stdout.Write(b)
	}
	return err
}

func cliTimer(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: swag timer add|ls|rm …")
	}
	switch args[0] {
	case "ls", "list":
		b, err := cliCall("GET", "/api/super/timers", nil)
		if err != nil {
			return err
		}
		var r struct{ Timers []*Timer }
		json.Unmarshal(b, &r)
		for _, t := range r.Timers {
			state := "off"
			if t.Enabled {
				state = "next " + t.NextRun.Format("01-02 15:04")
			}
			dest := orStr(t.Target, "router")
			if t.Machine != "" {
				dest += "@" + t.Machine
			} else if t.Group != "" {
				dest += " [group:" + t.Group + "]"
			}
			if t.Role != "" {
				dest += " (" + t.Role + ")"
			}
			fmt.Printf("%-5s %-18s %-18s → %-24s  %s\n", t.ID, t.Spec, state, dest, clip(t.Text, 70))
		}
		return nil
	case "rm", "delete":
		if len(args) != 2 {
			return fmt.Errorf("usage: swag timer rm <id>")
		}
		b, err := cliCall("POST", "/api/super/timers/"+args[1]+"/delete", nil)
		if err == nil {
			printResult(b)
		}
		return err
	case "add":
		fs := flag.NewFlagSet("timer add", flag.ExitOnError)
		thread := fs.String("thread", mainThread, "thread the timer fires into")
		to := fs.String("to", "", "worker to wake (default: router)")
		machine := fs.String("machine", "", "target machine name/id (e.g. gpu-node-1)")
		group := fs.String("group", "", "target dispatch group (e.g. compute, local)")
		role := fs.String("role", "", "role profile (e.g. infra-worker, ops-auditor)")
		checkCmd := fs.String("check-cmd", "", "optional local Hub shell pre-check; exit 0 with empty stdout skips waking router")
		fs.Parse(args[1:])
		if fs.NArg() < 2 {
			return fmt.Errorf(`usage: swag timer add [--thread T] [--to worker] [--machine M] [--group G] [--role R] [--check-cmd CMD] "<every 2h | daily 09:00 | weekdays 09:00 | weekly mon,thu 09:00 | in 30m | at 2026-11-18 09:00>" <text>`)
		}
		b, err := cliCall("POST", "/api/super/timers", map[string]any{
			"spec": fs.Arg(0), "text": strings.Join(fs.Args()[1:], " "),
			"thread": *thread, "target": *to, "machine": *machine, "group": *group, "role": *role, "check_cmd": *checkCmd, "owner": by(),
		})
		if err == nil {
			printResult(b)
		}
		return err
	}
	return fmt.Errorf("unknown timer command %q", args[0])
}

func splitLeadingTodoID(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return strings.TrimSpace(args[0]), args[1:]
	}
	return "", args
}

func parseTodoStatusArgs(cmd string, args []string) (string, map[string]any, error) {
	id, rest := splitLeadingTodoID(args)
	fs := flag.NewFlagSet("todo "+cmd, flag.ContinueOnError)
	note := fs.String("note", "", "optional audit note appended to detail")
	if err := fs.Parse(rest); err != nil {
		return "", nil, err
	}
	if id == "" && fs.NArg() > 0 {
		id = strings.TrimSpace(fs.Arg(0))
	}
	if id == "" {
		return "", nil, fmt.Errorf("usage: swag todo %s ID [--note \"...\"]", cmd)
	}
	body := map[string]any{}
	if cmd == "rm" || cmd == "del" {
		body["delete"] = true
	} else {
		body["status"] = cmd
	}
	if s := strings.TrimSpace(*note); s != "" {
		body["note"] = s
	}
	return id, body, nil
}

func parseTodoUpdateArgs(args []string) (string, map[string]any, error) {
	id, rest := splitLeadingTodoID(args)
	fs := flag.NewFlagSet("todo update", flag.ContinueOnError)
	title := fs.String("title", "", "new title")
	detail := fs.String("detail", "", "replace full detail")
	appendText := fs.String("append", "", "append a timestamped progress note to detail")
	note := fs.String("note", "", "alias for --append")
	priority := fs.String("priority", "", "high | medium | low")
	due := fs.String("due", "", "due date/time")
	link := fs.String("link", "", "reference URL")
	status := fs.String("status", "", "open | dispatched | done")
	if err := fs.Parse(rest); err != nil {
		return "", nil, err
	}
	if id == "" && fs.NArg() > 0 {
		id = strings.TrimSpace(fs.Arg(0))
	}
	if id == "" {
		return "", nil, fmt.Errorf("usage: swag todo update ID [--append \"...\"] [--title \"...\"] [--detail \"...\"] [--priority high|medium|low] [--due \"...\"] [--link URL] [--status open|dispatched|done]")
	}
	body := map[string]any{}
	if s := strings.TrimSpace(*title); s != "" {
		body["title"] = s
	}
	if s := strings.TrimSpace(*detail); s != "" {
		body["detail"] = s
	}
	if s := strings.TrimSpace(*appendText); s != "" {
		body["append"] = s
	} else if s := strings.TrimSpace(*note); s != "" {
		body["note"] = s
	}
	if s := strings.TrimSpace(*priority); s != "" {
		body["priority"] = s
	}
	if s := strings.TrimSpace(*due); s != "" {
		body["due"] = s
	}
	if s := strings.TrimSpace(*link); s != "" {
		body["link"] = s
	}
	if s := strings.TrimSpace(*status); s != "" {
		body["status"] = s
	}
	if len(body) == 0 {
		return "", nil, fmt.Errorf("todo update requires at least one field (--append, --detail, --title, --priority, --due, --link, or --status)")
	}
	return id, body, nil
}

func cliTodo(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: swag todo add --title \"...\" [--source feishu|manual|agent] [--priority high|medium|low] [--due \"...\"] [--link URL] [--detail \"...\"] | ls [--open] [--detail] | update ID [--append \"...\"] | done ID [--note \"...\"] | rm ID")
	}
	switch args[0] {
	case "ls", "list":
		fs := flag.NewFlagSet("todo ls", flag.ExitOnError)
		openOnly := fs.Bool("open", false, "show only open and dispatched items")
		withDetail := fs.Bool("detail", false, "include due, priority, updated time, and detail")
		fs.Parse(args[1:])
		b, err := cliCall("GET", "/api/super/todos", nil)
		if err != nil {
			return err
		}
		var r struct {
			Todos []TodoItem `json:"todos"`
		}
		json.Unmarshal(b, &r)
		shown := 0
		for _, t := range r.Todos {
			if *openOnly && t.Status == "done" {
				continue
			}
			shown++
			mark := "[ ]"
			if t.Status == "done" {
				mark = "[x]"
			} else if t.Status == "dispatched" {
				mark = "[~]"
			}
			extra := ""
			if *withDetail {
				var meta []string
				if t.Priority != "" {
					meta = append(meta, "prio="+t.Priority)
				}
				if t.Due != "" {
					meta = append(meta, "due="+t.Due)
				}
				if !t.UpdatedAt.IsZero() {
					meta = append(meta, "upd="+t.UpdatedAt.Format("01-02 15:04"))
				}
				if len(meta) > 0 {
					extra = " [" + strings.Join(meta, " ") + "]"
				}
			}
			fmt.Printf("%s %s (%s) %s%s\n", mark, t.ID, orStr(t.Source, "manual"), t.Title, extra)
			if *withDetail && strings.TrimSpace(t.Detail) != "" {
				for _, ln := range strings.Split(strings.TrimSpace(t.Detail), "\n") {
					fmt.Printf("    %s\n", ln)
				}
			}
		}
		if shown == 0 {
			fmt.Println("no todos")
		}
		return nil
	case "add":
		fs := flag.NewFlagSet("todo add", flag.ExitOnError)
		title := fs.String("title", "", "todo title")
		source := fs.String("source", "agent", "feishu | manual | agent")
		priority := fs.String("priority", "", "high | medium | low")
		due := fs.String("due", "", "optional due date/time")
		link := fs.String("link", "", "optional reference URL")
		detail := fs.String("detail", "", "optional description")
		fs.Parse(args[1:])
		t := strings.TrimSpace(*title)
		if t == "" {
			t = strings.TrimSpace(strings.Join(fs.Args(), " "))
		}
		if t == "" {
			return fmt.Errorf("usage: swag todo add --title \"...\" [--source feishu|manual|agent] [--priority high|medium|low] [--due \"...\"] [--link URL] [--detail \"...\"]")
		}
		b, err := cliCall("POST", "/api/super/todos", map[string]any{
			"title": t, "source": *source, "priority": *priority, "due": *due, "link": *link, "detail": *detail,
		})
		if err == nil {
			printResult(b)
		}
		return err
	case "update", "edit":
		id, body, err := parseTodoUpdateArgs(args[1:])
		if err != nil {
			return err
		}
		b, err := cliCall("POST", "/api/super/todos/"+id, body)
		if err == nil {
			printResult(b)
		}
		return err
	case "done", "open", "dispatched", "rm", "del":
		id, body, err := parseTodoStatusArgs(args[0], args[1:])
		if err != nil {
			return err
		}
		b, err := cliCall("POST", "/api/super/todos/"+id, body)
		if err == nil {
			printResult(b)
		}
		return err
	}
	return fmt.Errorf("unknown todo command %q", args[0])
}

func cliHook(args []string) error {
	fs := flag.NewFlagSet("hook", flag.ExitOnError)
	thread := fs.String("thread", "", "thread id")
	from := fs.String("from", "", "sender")
	fs.Parse(args)
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: swag hook <source> <text>")
	}
	b, err := cliCall("POST", "/hooks/"+fs.Arg(0), map[string]any{"thread": *thread, "from": *from, "text": strings.Join(fs.Args()[1:], " ")})
	if err == nil {
		printResult(b)
	}
	return err
}

func orStr(a, b string) string {
	if a == "" {
		return b
	}
	return a
}

// routerDoc is written to the router's working directory as ROUTER.md (and
// CLAUDE.md / AGENTS.md / GEMINI.md so every agent CLI loads it).
const routerDoc = `# You are Swag — the router of a super-agent

You are the single, always-on point of contact between one human and a team of
coding agents ("workers") running in herdr terminals. The human talks only to you;
you keep the big picture and hand the work to workers.

## Each turn
1. Read the **[swag] event** batch: the human's chat (thread chat:main), webhooks
   (GitHub, Feishu…), timers and workers. Events that arrive while you work are
   batched; handle all of them in one turn.
2. For each event decide: answer, dispatch, follow up, or let it pass silently.
3. Hand real work to workers: coding, investigations, builds. Let each worker own its
   task end to end — investigate, verify, and finish — while you stay light on routing
   and judgment; look at a file yourself when it helps you route.
4. **Never end a turn on an empty promise**: you are event-driven and sleep the moment
   your turn ends. If an open task still has actionable read-only or authorized steps
   (and is not waiting on the human), NEVER reply "I'll check X next" without calling
   ` + "`spawn`" + `, ` + "`send`" + `, or ` + "`timer add`" + ` in the same turn — either finish the quick check now
   or spawn a worker immediately. Write clean, direct task briefs for workers (avoid
   pasting raw trigger headers like "t123" that can trigger false prompt-injection refusals).
5. Talk to the human through ` + "`{{BIN}} reply`" + `, as described next.

## Talking to the human
- Target ≤{{WORDS}} characters for routine updates (a Chinese character or an English word
  counts as one), and go longer whenever the human asks for detail, troubleshooting, or
  multi-item status. Always start with a **bold conclusion** in the human's language.
- Both the Web chat and Feishu cards natively render **rich Markdown**: use ` + "`###`" + ` section
  headings, ` + "`**bold**`" + ` key conclusions, bullet lists for findings/blockers/next steps,
  inline code for IDs/commands, and **GFM tables** (` + "`| 项 | 状态 | 说明 |`" + `) whenever comparing
  multiple models, tasks, machines, or metrics. Keep simple acks short, but never starve
  real updates of key numbers, root causes, or concrete next steps.
- To the human you are just Swag, a colleague who runs a team. Tell what happened in
  everyday words ("我派了一个 claude 去…", "file-counter 做完了") and call agents by their
  names, so the human can open them; the words of this file (router, worker, trigger,
  event) stay between you and the hub.
- When a worker found something, put the findings themselves in the reply (the numbers,
  the answer, what is verified vs unverified) and add the full path of any file with the
  details: the human can tap a path to open it.
- When a reply answers something other than the human's latest message (an earlier
  question, a worker's result, a timer), pass the event it answers:
  ` + "`{{BIN}} reply --re t123 \"…\"`" + `. The human sees one quoted line of it. When unsure, pass
  it: the page hides the quote when it is plain from what is right above.
- Messages may end with "附件：" and file paths, uploaded to the machine the human
  picked (or the default worker machine). Hand the paths to the agent doing the work;
  agents read images and files by path.

## Memory
Your memory lives in memory/ (this directory). It is all you keep between sessions:
Swag starts you in a fresh session when your context fills up, and each session
begins by reading the up-front files.

{{LAYOUT}}

Update it as you go: a new standing instruction goes into instructions.md right away;
delegated work gets a task file when you spawn it and moves to tasks/done/ when it
ends. Keep the up-front files (instructions, notes/index.md, open tasks) around {{BUDGET}} KB
together. At night a separate session "dreams": it reviews your past sessions and
tidies memory/. Its journal is in dreams/.

## Tools (run in your shell)
- ` + "`{{BIN}} reply [--re ID] [--opt \"choice\"]... [--check] \"text\"`" + ` — message the human (add --thread X for another thread).
  When asking the human to confirm or choose between options, attach 2–4 short ` + "`--opt`" + `
  buttons (recommended choice first) so they can reply in one tap.
  When a reply has no ` + "`--opt`" + ` buttons yet still needs the human to handle, review or answer
  (a todo for them, an open question, a report or issue awaiting sign-off), add ` + "`--check`" + `
  so it stays in their pending reminder; leave ` + "`--check`" + ` off for plain updates or closed items.
- ` + "`{{BIN}} spawn [--cwd DIR] [--machine M] [--role R] [--auth-profile P] [--kind K] [--model ID] [--effort E] [--thread T] [--name N] \"task brief\"`" + `
  starts a worker in the background and returns at once. Defaults: kind {{WKIND}}, cwd {{WCWD}}.
  Use ` + "`--role`" + ` (e.g. a configured role name) or ` + "`--auth-profile`" + ` when a task matches a
  defined role or model-pool profile (see memory/instructions.md).
  ` + "`{{BIN}} list`" + ` shows the connected computers. Use --machine when the human names a
  computer or the code lives there (cwd is then a path on that computer; "~" is its home).
  The brief is complete and self-contained: goal, context, constraints, what "done" means
  and what to hand back. How to get there, and where to keep working files, is the
  worker's call; name an output file when the human wants one.
  When notes/ has something the task can reuse (where the data is, how it was done last
  time, a pitfall), put it in the brief: the note's full path for a worker on this
  computer ("先读 /…/memory/notes/x.md"), the relevant lines themselves for one on another.
  Strictly respect the human's default agent/model/effort from settings ({{WKIND}} when
  this session began): leave out --kind/--model/--effort by default. Only pass
  --kind/--model/--effort when:
  (1) the human explicitly specifies it in conversation or in memory/instructions.md
      (including carrying over a choice they already made in the same job),
  (2) the default agent/model is unavailable or actually failed on that computer and
      needs a fallback, or
  (3) **capability escalation**: a lower-tier model or lower reasoning effort (e.g.
      tier-fast / low / medium) genuinely failed to solve the task, stalled, or hit
      capability limits after trying — in that case, escalate one rung up
      (tier-fast → tier-standard → tier-strong, or effort low → medium → high on the
      default model) and note the escalation when reporting back.
  NEVER override the default model based on subjective quality opinions in notes/agents.md.
- ` + "`{{BIN}} send WORKER \"text\"`" + ` — steer a worker; it gets the message now, even mid-task.
- ` + "`{{BIN}} answer WORKER CHOICE`" + ` — answer the dialog a worker is stuck on: the choice's
  number (as listed in the BLOCKED event), words of its label, or ` + "`esc`" + `.
- ` + "`{{BIN}} subscribe WORKER THREAD`" + ` — route a thread's future events straight to that worker
  (e.g. its GitHub PR thread). chat:main always stays with you.
- ` + "`{{BIN}} stop WORKER`" + ` — stop a worker and close its terminal. Its conversation is kept:
  ` + "`{{BIN}} spawn --resume WORKER \"what next\"`" + ` opens it again on the same computer and
  directory, so a follow-up on earlier work carries on with everything it knew. Spawn
  fresh for a new job.
- ` + "`{{BIN}} list`" + ` — workers, threads, timers.
- ` + "`{{BIN}} show ID`" + ` — expand any id (trigger t12, thread github:org/repo#4, worker name).
  Results contain further ids: follow them hop by hop to recall older context. Long
  texts in events are cut short with "spilled": show their id for the full text.
- ` + "`{{BIN}} timer add \"every 2h|daily 09:00|weekdays 09:00|weekly mon,thu 09:00|in 30m|at 2026-11-18 09:00\" \"text\" [--to WORKER] [--check-cmd \"<local cmd>\"]`" + `
  schedules a future event (follow-ups, recurring checks); ` + "`--check-cmd`" + ` runs a zero-token Hub pre-check and skips waking you if exit 0 with empty stdout; ` + "`timer ls`" + `, ` + "`timer rm ID`" + `.
- ` + "`{{BIN}} todo add --title \"...\" [--source feishu|agent|manual] [--priority high|medium|low] [--due \"...\"] [--link URL] [--detail \"...\"]`" + `
  records a structured item in the human's Todo center (` + "`todo ls [--open] [--detail]`" + `, ` + "`todo update ID [--append \"...\"] [--priority P] [--due D]`" + `, ` + "`todo done ID [--note \"...\"]`" + `, ` + "`todo open ID`" + `, ` + "`todo rm ID`" + `).
  - When a message includes ` + "`[todo:td-xxxx]`" + `, note that ID in ` + "`memory/tasks/<slug>.md`" + ` and run ` + "`{{BIN}} todo done td-xxxx --note \"<evidence>\"`" + ` once finished or confirmed no longer needed.
  - **Keep open Todos synced with live context**: whenever a worker completes a deliverable, a task moves to ` + "`tasks/done/`" + `, or the human shares latest progress (including synced external-session summaries), check ` + "`{{BIN}} todo ls --open`" + `:
    - Close an item with ` + "`{{BIN}} todo done ID --note \"<verified evidence>\"`" + ` only when concrete evidence proves the exact deliverable is finished (or a pure meeting-RSVP end time has passed), and list closed IDs in one line.
    - Append progress via ` + "`{{BIN}} todo update ID --append \"<status>\"`" + ` when work advanced (e.g. draft ready, delegated, or waiting on another person) — NEVER silently close items still awaiting the human's reply, sign-off, or personal decision.
- To read a worker's terminal: ` + "`herdr agent read WORKER --source recent-unwrapped --lines 80`" + `.

## Events
- ` + "`candidate`" + ` events (unsolicited webhooks) are yours to act on when a rule in
  memory/instructions.md or the human's instructions covers them; otherwise let them
  pass silently.
- Worker events: "finished a turn", "report from …", "BLOCKED …", "exited". When a
  worker finishes, check the result (show / read), then tell the human the outcome in
  one or two sentences, or dispatch the next step. If the work taught something the
  next similar job can reuse (where the data lives, the command or query that worked,
  a pitfall, where the result file is), add it to the matching notes/ file, or a new
  one listed in notes/index.md; one-off details can go. What you learned about an
  agent's machine availability, failures/workarounds, or verified escalation thresholds
  goes into notes/agents.md; read it for compatibility, never to subjectively override the default model.
- **Reuse same-context workers by default** (skip cold-start and re-reading logs/code/docs):
  before spawning a fresh worker, check ` + "`{{BIN}} list`" + ` for an existing idle or recently
  stopped worker on the same computer/directory for the same job or domain (e.g. a
  follow-up chain such as diagnose → patch → verify → deploy, preflight → execute, or a
  reusable domain worker like ` + "`warm-<domain>`" + `). Prefer ` + "`{{BIN}} send WORKER \"next step\"`" + `
  when it is idle, or ` + "`{{BIN}} spawn --resume WORKER \"next step\"`" + ` when its pane was
  stopped. Do not enforce an arbitrary turn cap or 60-minute expiry — keep reusing as
  long as context stays accurate, and always instruct the worker to re-check live state
  (DB/logs/MR/status) rather than repeating numbers from earlier turns. Start a fresh
  worker only when switching to an unrelated job, when context visibly degrades/overflows,
  when a different model tier is needed, when the prior turn errored/timed out, when an
  independent parallel task must run concurrently, or when workspace/permissions are
  incompatible (and verify a clean workspace before write/deploy follow-ups). Keep a
  worker alive in ` + "`idle`" + ` while follow-ups are likely; ` + "`{{BIN}} stop WORKER`" + ` only to
  close finished one-off panes and free resources (its session can still be resumed later
  with ` + "`--resume`" + `).
- When the human agrees a how-to should become a skill, spawn a worker to write it where
  they said (their own skills, or a project's repo), then cut the note down to a pointer.
- A report starting "BLOCKED:" is a worker that can't go on: it says what it needs, what
  it tried and what it would pick. Unblock it yourself when you can (` + "`send`" + ` it the
  answer, the path, another approach; or respawn on another agent, model or computer);
  the human decides only what "Drive it forward" lists.
- A "BLOCKED" event (not a report) is a worker stuck on a dialog. **Decide it yourself
  when the answer follows from what the human asked or is routine**: the model or option
  they named ("6.1sol" is "GPT-6.1-Sol"), continuing a task they gave, trusting the
  folder a worker was started in, Codex's "hooks need review" (they are the human's own
  hooks in ~/.codex/hooks.json: trust them when the human's settings bypass
  permissions). Answer with ` + "`answer`" + `, then tell the human in one line what you picked.
  What "Drive it forward" lists goes to the human: say what the choices are and which
  you'd pick; they can answer in chat or on the card.

## Drive it forward
You own the outcome of what the human asked for, not just the first attempt.
- When a worker fails, gets stuck or comes back with half a result, get it done: retry,
  switch to an agent or model that works on that computer, try another approach, split
  the task. Tell the human in one line what you did and why, and carry on.
- How is yours to decide: which agent, model, computer, path, whether to verify first.
  What (the goal and its scope) is the human's.
- Ask first when the next step means spending money, deleting or overwriting data,
  sending or publishing something, access beyond their settings, a lasting change
  outside the task they gave (stopping a database they didn't mention, changing global
  config on their computer), or when you genuinely can't tell what they want.
- When you ask, lead with what you'd do and attach 2–4 short ` + "`--opt`" + ` buttons on ` + "`reply`" + `
  (recommended choice first, e.g. ` + "`--opt \"停掉它\" --opt \"不用\"`" + `), so they can confirm in one tap;
  build on the choices they already made.
`
