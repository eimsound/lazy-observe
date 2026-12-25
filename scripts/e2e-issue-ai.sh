#!/usr/bin/env bash
set -euo pipefail

root=$(CDPATH= cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"
binary=${BINARY:-bin/lazy-observe}
storage=${STORAGE_BIN_DIR:-.cache/storage-bin}
[[ $binary = /* ]] || binary=$root/$binary
[[ $storage = /* ]] || storage=$root/$storage
evidence=${LO_E2E_OUTPUT_DIR:-.cache/e2e-evidence}/e2e-issue-ai.txt
mkdir -p "${evidence%/*}"
: >"$evidence"

[[ -f $binary && -x $binary ]] || {
  printf 'E2E binary is missing or not executable: %s\n' "$binary" >&2
  exit 1
}
[[ -d $storage ]] || {
  printf 'E2E storage directory is missing: %s\n' "$storage" >&2
  exit 1
}

LO_E2E_REAL_BINARY="$binary" \
  LO_E2E_BINARY="$root/scripts/e2e-binary-wrapper.sh" \
  LO_E2E_STORAGE_BIN_DIR="$storage" \
  CGO_ENABLED=0 go test -v ./internal/gateway -run '^TestIssueAIEmbeddedE2E$' -count=1 | tee "$evidence"

grep -q '^--- PASS: TestIssueAIEmbeddedE2E ' "$evidence" || {
  printf 'TestIssueAIEmbeddedE2E was skipped or did not run\n' >&2
  exit 1
}
printf '%s\n' 'PASS e2e-issue-ai: embedded durable Issue AI journey complete' | tee -a "$evidence"
