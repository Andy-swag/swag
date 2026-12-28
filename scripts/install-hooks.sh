#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
export PATH="/opt/homebrew/bin:/usr/local/bin:$HOME/.local/bin:$PATH"
node --check scripts/check-sensitive.cjs
for hook in pre-commit commit-msg pre-push; do
  test -x ".githooks/$hook" || { echo "Swag: missing or non-executable $hook" >&2; exit 1; }
done

# core.hooksPath replaces the entire hooks directory, including unrelated hooks.
case "$(git config --get core.hooksPath || true)" in
  .githooks) ;;
  '') for existing in "$(git rev-parse --git-path hooks)"/*; do
        case "$existing" in *.sample) continue ;; esac
        if [ -x "$existing" ]; then
          echo 'Swag: existing Git hooks detected. Chain the three .githooks scripts manually.' >&2
          exit 1
        fi
      done ;;
  *) echo 'Swag: custom hooksPath detected. Chain the three .githooks scripts manually.' >&2; exit 1 ;;
esac
git config --local core.hooksPath .githooks
echo 'Swag: sensitive-data hooks enabled in this clone.'
