#!/usr/bin/env bash
set -euo pipefail

export PATH="/usr/local/go/bin:/opt/homebrew/bin:/usr/local/bin:$HOME/.local/bin:$PATH"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

echo "==> [1/4] sensitive data in Git index and working tree"
node scripts/check-sensitive.cjs verify

echo "==> [2/4] go vet ./..."
go vet ./...

echo "==> [3/4] go test -race ./... (includes AST architectural guardrails)"
go test -race ./...

echo "==> [4/4] JavaScript syntax, attention lifecycle and Git hooks"
for file in web/*.js; do node --check "$file"; done
node --test scripts/attention.test.cjs scripts/check-sensitive.test.cjs

if [[ "${1:-}" == "--live" ]]; then
  : "${SWAG_HUB_URL:?Set SWAG_HUB_URL to the deployed Hub URL}"
  echo "==> [live] verifying Hub & local UI + memory mirror"
  for url in "${SWAG_HUB_URL%/}" http://127.0.0.1:17788; do
    for file in index.html workspace.css app.css app.js activity.js attention.js session-list.js chat_engine.js approval-preview.js approval-preview.css todo-groups.js todo-groups.css panels.js peers.js wallpaper.js workspace.js \
        icon.svg signature.svg petals.svg manifest.webmanifest icon-512.png app-icon-{192,512}.png app-icon-maskable-{192,512}.png; do
      path="$file"
      if [[ "$file" == index.html ]]; then path=""; fi
      curl --max-time 20 -fsS "$url/$path" | cmp - "web/$file"
    done
    echo "deployed web assets match"
  done
  test -f "$HOME/.swag/memory-mirror/instructions.md"
  echo "local memory-mirror -> OK"
fi

echo "ALL CHECKS PASSED"
