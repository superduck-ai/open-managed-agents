#!/usr/bin/env bash
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "$REPO_ROOT"

CTL_BINARY="$REPO_ROOT/tmp/dev-ctl/exe/dev-init"
mkdir -p "$(dirname "$CTL_BINARY")"

needs_build=0
if [[ ! -x "$CTL_BINARY" || "$REPO_ROOT/go.mod" -nt "$CTL_BINARY" ]]; then
  needs_build=1
elif [[ -n "$(find "$REPO_ROOT/cmd/dev-init" "$REPO_ROOT/internal/devinit" "$REPO_ROOT/internal/harnessworker" -name '*.go' -newer "$CTL_BINARY" -print -quit 2>/dev/null)" ]]; then
  needs_build=1
fi

if [[ "$needs_build" -eq 1 ]]; then
  if ! gen_output="$(./scripts/generate-go.sh --cached 2>&1)"; then
    printf '%s\n' "$gen_output" >&2
    exit 1
  fi
  CTL_TMP="$CTL_BINARY.tmp.$$"
  trap 'rm -f "$CTL_TMP"' EXIT
  go build -o "$CTL_TMP" ./cmd/dev-init
  mv -f "$CTL_TMP" "$CTL_BINARY"
  trap - EXIT
fi

exec "$CTL_BINARY" ctl "$@"
