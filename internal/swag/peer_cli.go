package swag

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"
)

func cliPeer(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: swag peer <ls|invite|pair|approve|reject|mode|send|messages|ping|revoke|unblock>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "ls", "list":
		b, err := cliCall("GET", "/api/super/peers", nil)
		if err != nil {
			return err
		}
		var res struct {
			HubID   string     `json:"hub_id"`
			HubName string     `json:"hub_name"`
			Enabled bool       `json:"enabled"`
			Peers   []PeerView `json:"peers"`
		}
		if err := json.Unmarshal(b, &res); err != nil {
			return err
		}
		fmt.Printf("Hub: %s (%s) enabled=%v\n", res.HubName, res.HubID, res.Enabled)
		if len(res.Peers) == 0 {
			fmt.Println("  (暂无已配对好友)")
			return nil
		}
		for _, p := range res.Peers {
			autoTag := "需确认"
			if p.AutoApproveSend {
				autoTag = "免确认"
			}
			fmt.Printf("  %-18s %-16s status=%-16s mode=%-7s link=%-11s %s\n",
				p.ID, p.Name, p.Status, p.Mode, p.LinkMode, autoTag)
		}
		return nil

	case "invite":
		fs := flag.NewFlagSet("peer invite", flag.ContinueOnError)
		mode := fs.String("mode", "", "default reception mode (notify|advise|propose)")
		reset := fs.Bool("reset", false, "rotate permanent card secret")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		b, err := cliCall("POST", "/api/super/peers/invite", map[string]any{"mode": *mode, "reset": *reset})
		if err != nil {
			return err
		}
		var res PeerInviteResult
		if err := json.Unmarshal(b, &res); err != nil {
			return err
		}
		fmt.Printf("名片链接 (Collie/Swag 通用): %s\n", res.JoinURL)
		fmt.Printf("邀请码 (直接粘贴到对方客户端): %s\n", res.InviteCode)
		return nil

	case "pair":
		fs := flag.NewFlagSet("peer pair", flag.ContinueOnError)
		name := fs.String("name", "", "override peer display name")
		mode := fs.String("mode", "advise", "reception mode (notify|advise|propose)")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: swag peer pair [--name X] [--mode notify|advise|propose] <invite-code-or-url>")
		}
		b, err := cliCall("POST", "/api/super/peers/pair", map[string]any{
			"invite_code": strings.Join(fs.Args(), " "),
			"name":        *name,
			"mode":        *mode,
		})
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil

	case "approve":
		fs := flag.NewFlagSet("peer approve", flag.ContinueOnError)
		mode := fs.String("mode", "", "reception mode")
		name := fs.String("name", "", "override display name")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: swag peer approve [--mode notify|advise|propose] <peer-id>")
		}
		b, err := cliCall("POST", "/api/super/peers/"+url.PathEscape(fs.Arg(0))+"/approve", map[string]any{
			"mode": *mode,
			"name": *name,
		})
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil

	case "reject":
		fs := flag.NewFlagSet("peer reject", flag.ContinueOnError)
		block := fs.Bool("block", false, "also block this Hub ID")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: swag peer reject [--block] <peer-id>")
		}
		b, err := cliCall("POST", "/api/super/peers/"+url.PathEscape(fs.Arg(0))+"/reject", map[string]any{"block": *block})
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil

	case "mode":
		if len(rest) < 2 {
			return fmt.Errorf("usage: swag peer mode <peer-id> <notify|advise|propose>")
		}
		b, err := cliCall("PATCH", "/api/super/peers/"+url.PathEscape(rest[0]), map[string]any{"mode": rest[1]})
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil

	case "ping":
		if len(rest) < 1 {
			return fmt.Errorf("usage: swag peer ping <peer-id>")
		}
		b, err := cliCall("POST", "/api/super/peers/"+url.PathEscape(rest[0])+"/ping", nil)
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil

	case "send":
		fs := flag.NewFlagSet("peer send", flag.ContinueOnError)
		topic := fs.String("topic", "", "topic id")
		kind := fs.String("kind", "", "ask|assist|fyi|reply|ack")
		subject := fs.String("subject", "", "short subject")
		replyTo := fs.String("reply-to", "", "in_reply_to msg_id")
		hop := fs.Int("hop", 0, "hop count (0-2)")
		confirm := fs.Bool("confirm", false, "confirm send (only works when human enabled auto_approve_send)")
		approvalTok := fs.String("approval-token", "", "one-time human approval token from Swag chat")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return fmt.Errorf("usage: swag peer send [--approval-token apv_...] [--kind ask|reply] [--topic slug] <peer-id> <message>")
		}
		peerID := fs.Arg(0)
		msg := strings.Join(fs.Args()[1:], " ")
		if msg == "-" {
			raw, _ := os.ReadFile("/dev/stdin")
			msg = string(raw)
		}
		b, err := cliCall("POST", "/api/super/peers/"+url.PathEscape(peerID)+"/send", map[string]any{
			"topic_id":       *topic,
			"kind":           *kind,
			"subject":        *subject,
			"body":           msg,
			"in_reply_to":    *replyTo,
			"hop":            *hop,
			"confirm":        *confirm,
			"approval_token": *approvalTok,
		})
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil

	case "messages", "msgs":
		if len(rest) < 1 {
			return fmt.Errorf("usage: swag peer messages <peer-id>")
		}
		b, err := cliCall("GET", "/api/super/peers/"+url.PathEscape(rest[0])+"/messages?limit=30", nil)
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil

	case "revoke", "rm":
		fs := flag.NewFlagSet("peer revoke", flag.ContinueOnError)
		block := fs.Bool("block", false, "also block this Hub ID")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: swag peer revoke [--block] <peer-id>")
		}
		q := ""
		if *block {
			q = "?block=1"
		}
		b, err := cliCall("DELETE", "/api/super/peers/"+url.PathEscape(fs.Arg(0))+q, nil)
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil

	case "unblock":
		if len(rest) < 1 {
			return fmt.Errorf("usage: swag peer unblock <hub-id>")
		}
		b, err := cliCall("DELETE", "/api/super/peers/blocklist/"+url.PathEscape(rest[0]), nil)
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil

	default:
		return fmt.Errorf("unknown peer subcommand %q", sub)
	}
}

func cliApproveHuman(args []string) error {
	fs := flag.NewFlagSet("approve-human", flag.ContinueOnError)
	action := fs.String("action", "", "approval action (e.g. plugin:feishu-user-sender:send)")
	target := fs.String("target", "", "approval target (e.g. oc_xxx or oc_xxx:om_yyy)")
	sha := fs.String("sha256", "", "payload SHA-256 hex")
	bodyFile := fs.String("body-file", "", "optional file path whose trimmed UTF-8 body computes payload SHA-256")
	if err := fs.Parse(args); err != nil {
		return err
	}
	hashHex := strings.ToLower(strings.TrimSpace(*sha))
	if hashHex == "" && strings.TrimSpace(*bodyFile) != "" {
		raw, err := os.ReadFile(strings.TrimPrefix(strings.TrimSpace(*bodyFile), "@"))
		if err != nil {
			return fmt.Errorf("read body-file: %w", err)
		}
		hashHex = sha256HexString(strings.TrimSpace(string(raw)))
	}
	if strings.TrimSpace(*action) == "" || strings.TrimSpace(*target) == "" || hashHex == "" {
		return fmt.Errorf("usage: swag approve-human --action <act> --target <tgt> (--sha256 <hex> | --body-file <path>)")
	}
	b, err := cliCall("POST", "/api/super/approvals/mint-human", map[string]any{
		"action":         strings.TrimSpace(*action),
		"target":         strings.TrimSpace(*target),
		"payload_sha256": hashHex,
	})
	if err != nil {
		return err
	}
	var res struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(b, &res); err != nil || res.Token == "" {
		return fmt.Errorf("unexpected response: %s", strings.TrimSpace(string(b)))
	}
	fmt.Println(res.Token)
	return nil
}
