<div align="center">

<a href="https://andy-swag.github.io/swag/">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/hero-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="assets/hero-light.svg">
    <img alt="Swag — Personal Multi-Machine Super Agent Control Deck" src="assets/hero-dark.svg" width="100%">
  </picture>
</a>

<a href="https://andy-swag.github.io/swag/">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/meta-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="assets/meta-light.svg">
    <img alt="Live Showcase · v0.9.65 · Go 1.24+ · Zero-Build Web UI · MIT" src="assets/meta-dark.svg" width="100%">
  </picture>
</a>

<p>
  <a href="https://andy-swag.github.io/swag/"><strong>Showcase ↗</strong></a>
  &nbsp;&middot;&nbsp;
  <a href="#preview">Preview</a>
  &nbsp;&middot;&nbsp;
  <a href="#capabilities">Capabilities</a>
  &nbsp;&middot;&nbsp;
  <a href="#architecture">Architecture</a>
  &nbsp;&middot;&nbsp;
  <a href="#privacy--p2p-pals">P2P Privacy</a>
  &nbsp;&middot;&nbsp;
  <a href="#quick-start">Quick Start</a>
  &nbsp;&middot;&nbsp;
  <a href="#cli-reference">CLI</a>
</p>

<p align="center">
  <strong>Self-hosted, single-binary Super Agent control deck.</strong><br/>
  Unite always-on Linux hubs, GPU compute boxes, and laptops over outbound <code>yamux</code> tunnels—<br/>
  controlled from Desktop Web, iOS/Android PWA, and in-place Feishu/Lark interactive cards.
</p>

</div>

---

## Preview

<div align="center">
  <a href="https://andy-swag.github.io/swag/">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="assets/showcase-dark.svg">
      <source media="(prefers-color-scheme: light)" srcset="assets/showcase-light.svg">
      <img alt="Swag Desktop Control Deck & iPhone Mobile PWA Showcase" src="assets/showcase-dark.svg" width="100%">
    </picture>
  </a>
  <p><sub>Sanitized Desktop Control Deck (MacBook) + Mobile PWA &amp; Feishu Card 2.0 (iPhone) — auto-adapts to GitHub Light &amp; Dark mode.</sub></p>
</div>

---

## Capabilities

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>Multi-Machine Agent Fleet</h3>
      <p>Spawn, steer, <code>--interrupt</code>, and seamlessly resume <strong>Claude Code</strong>, <strong>Codex</strong>, <strong>Antigravity</strong>, and ACP plugins across any connected machine. Includes per-engine concurrency caps, machine groups, role profiles, and <code>0600</code> isolated auth profiles.</p>
    </td>
    <td width="50%" valign="top">
      <h3>Zero-Relay P2P Pals (Collie-Compatible)</h3>
      <p>Pair directly with colleagues' Collie or Swag Hubs over <code>/api/peer/*</code> (direct or NAT long-poll fallback). Enforces <strong>5-layer privacy guardrails</strong>: isolated <code>clp_</code> tokens, default human-approved outbound sends, untrusted privacy fencing, and outbound secret blocking.</p>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>Unified Inbox, Todos &amp; One-Time Approvals</h3>
      <p>Server-projected Inbox triage (<code>需要你</code> / <code>已处理</code> / <code>全部</code>) and structured <code>swag todo</code> center with live SSE badge sync. Sensitive actions bind to one-time SHA-256 <code>approval_token</code> cards so plain chat replies never accidentally confirm an option.</p>
    </td>
    <td width="50%" valign="top">
      <h3>Model Pool &amp; 7-Day Per-Model Quota</h3>
      <p>OpenAI-compatible <code>/v1/responses</code> and <code>/v1/chat/completions</code> failover proxy with tiered routing (<code>tier-fast</code>, <code>tier-standard</code>, <code>tier-strong</code>), automatic rate-limit cooldowns, native CLI subscription fallback, and collapsible 7-day per-model token telemetry.</p>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>Dream Memory &amp; Anti-Tamper Snapshots</h3>
      <p>Nightly <strong>Dream</strong> compacts long-term memory and mirrors it read-only to all nodes (<code>~/.swag/memory-mirror/</code>). Every Handover &amp; Dream auto-commits to a hidden <code>.memory-history.git</code> audit trail, while external triggers arm <code>instructions.md</code> anti-tamper protection.</p>
    </td>
    <td width="50%" valign="top">
      <h3>Mobile PWA &amp; Feishu Card 2.0</h3>
      <p>Scan a one-time QR code (<code>swag pair</code>) for a native-feeling iOS/Android PWA with 5s background SSE suspend/resume, inline <code>--suggest</code> Tab follow-ups, live remote <code>herdr</code> terminal streaming, and in-place Feishu WebSocket card approvals.</p>
    </td>
  </tr>
</table>

---

## Architecture

<div align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/architecture-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="assets/architecture-light.svg">
    <img alt="Swag Multi-Machine & P2P Architecture" src="assets/architecture-dark.svg" width="100%">
  </picture>
</div>

<br/>

- **Hub (always-on server)**: Runs `swag` as a single static Go binary (`systemd` / `runit`), owning the authoritative SQLite WAL database (`~/.swag/swag.db`), persistent memory (`~/.swag/router/memory/`), `/v1` model failover pool, and event/todo control plane.
- **Nodes (laptops & GPU servers)**: Dial outbound to the Hub over `yamux` (`swag node`)—**zero inbound ports required**—and optionally serve a local Web UI proxy (`http://127.0.0.1:17788`).
- **Zero Build Step**: The entire responsive web UI (`web/`) is vanilla HTML/CSS/JS embedded directly into the Go binary via `go:embed`.

---

## Privacy & P2P Pals

Swag's `/api/peer/*` engine speaks the same wire protocol as Collie v0.5+ (supporting both direct P2P and NAT-traversal long-poll `/api/peer/poll`), while enforcing strict local-first privacy boundaries by default:

| Guardrail Layer | Protection |
| :--- | :--- |
| **1. Strict Token Isolation** | Peer `clp_` tokens (256-bit, stored only as SHA-256 hashes in `peers`) are locked to `/api/peer/*`. They can never access terminals, files, memory, or owner APIs. |
| **2. Approval-First Outbound Gate** | `--confirm` submits a draft. Each approval binds a single action to the paired peer and the exact message, including reply and topic metadata. An owner may opt in to fixed replies such as `release = Received` in the browser. Only an exact reply to a matching incoming topic qualifies. Existing free-text rules require reconfiguration. |
| **3. Reception Modes & Privacy Fence** | Per-peer reception levels: `notify` (quiet note only, **never wakes AI**), `advise` (default read-only advice wrapped in untrusted delimiters & privacy rules), and `propose`. Pure peer turns automatically arm `instructions.md` anti-tamper protection. |
| **4. Outbound Secret Blocker** | Scans every outbound message (human or AI) for private keys, `clp_`/GitHub/API/Bearer tokens, and local Hub secrets before bytes leave the machine. |
| **5. Instant Kill Switch** | Per-peer pause, revoke, blocklist (`peer_blocklist`), and a global receive master toggle. |

---

## Quick Start

```bash
# 1. Enable the repository's Git hooks once per clone, then verify
./scripts/install-hooks.sh
./scripts/verify.sh

# 2. Build a single self-contained binary (Go 1.24+, zero Node build step)
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=v0.9.65" -o ~/.local/bin/swag .

# 3. Start the Hub and pair your phone PWA or remote compute nodes
swag serve -addr 0.0.0.0:7788 -url http://<your-hub-ip>:7788
swag pair               # One-time QR code for mobile PWA
swag pair --computer    # One-time join command for another machine
```

> Rolling out to a remote Linux Hub over SSH:
> `SWAG_HUB_SSH=your-hub-host ./scripts/deploy-devbox.sh`

### Before publishing

The offline check uses Git and Node.js. Run `node scripts/check-sensitive.cjs verify` to check the index and working tree, including non-ignored untracked files. The full verification suite runs this first.

The hooks check staged files, Git identities, commit messages and outgoing history. They stop a push when a rule matches, even if a later commit removed the value. Fix the affected commits before retrying. Rotate any credential that has already been exposed.

For private project or machine names, put one literal substring per line in `$(git rev-parse --git-common-dir)/swag-private-terms`. Matching ignores case. Blank lines and lines starting with `#` are ignored. Keep this list local. Do not put credentials in it.

The installer only changes this clone. If you already use hooks, chain the scripts under `.githooks/` from your existing hooks. Local checks can be bypassed and cannot identify every secret, so review the staged diff too.

---

## CLI Reference

```bash
swag list                                     # Connected machines, Router, and active workers
swag send --interrupt <worker> "<msg>"        # Interrupt and steer a running worker in place
swag show --source transcript <worker>        # Inspect live transcript tail of a worker
swag peer invite                              # Copy your Collie/Swag-compatible P2P business card
swag peer pair "<invite-url-or-code>"         # Send a friend request to a colleague's Hub
swag peer ls                                  # List paired peers, link mode, and approval status
```

<details>
<summary><strong>More Commands &amp; Repository Layout</strong></summary>

<br/>

```bash
swag timer ls                                 # List recurring & one-shot timers
swag timer add "weekdays 09:00" "..."         # Schedule an automated check
swag todo add --title "..." --due "..."       # Add a tracked item to the Todo center
swag todo ls                                  # List open and completed todos
```

```text
main.go              CLI and server entrypoint
internal/swag/       Hub, Node, Router/Worker orchestration, P2P Pals, SQLite WAL,
                     Dream memory & git snapshots, Model Pool, Lark Card 2.0, CLI
web/                 Embedded zero-build Web UI & PWA (vanilla HTML/CSS/JS)
assets/              Dark/Light adaptive Apple-style animated SVGs for README
docs/                Interactive GitHub Pages showcase (andy-swag.github.io/swag)
templates/memory/    Starter memory templates & playbooks
scripts/             Verification suite (verify.sh) & SSH rollout helper
```

See [FEATURES.md](FEATURES.md) for the executable feature-to-test map.

</details>

---

<div align="center">
  <p>Crafted in Go &amp; vanilla Web &middot; <a href="https://andy-swag.github.io/swag/">Live Showcase</a> &middot; <a href="LICENSE">MIT License</a></p>
</div>
