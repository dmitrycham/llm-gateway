#!/usr/bin/env bash
# Tests for scripts/k8s-rollout-check.sh that need no cluster: argument validation only.
# curl and kubectl are replaced by stubs that record any call.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/k8s-rollout-check.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/k8s-rollout-check-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT

mkdir -p "$work/bin"
for tool in curl kubectl; do
  # shellcheck disable=SC2016 # $0 and $* are for the stub to expand, not this script.
  printf '#!/bin/sh\necho "$0 $*" >>"%s/calls"\nexit 1\n' "$work" >"$work/bin/$tool"
  chmod +x "$work/bin/$tool"
done

failures=0

report() { # message, script output
  echo "FAIL  $1"
  while IFS= read -r line; do printf '      %s\n' "$line"; done <<< "$2"
  failures=$((failures + 1))
}

# expect_refused <name> [env...]: the script exits non-zero with the GATEWAY_API_KEY message,
# before it calls curl or kubectl or makes its temp directory.
expect_refused() {
  local name="$1"
  shift
  local tmp="$work/tmp-$name" out rc=0
  mkdir -p "$tmp"
  rm -f "$work/calls"
  out="$(env -u GATEWAY_API_KEY PATH="$work/bin:$PATH" TMPDIR="$tmp" "$@" "$script" 2>&1)" || rc=$?
  if [[ $rc -eq 0 ]]; then
    report "$name: want failure, got exit 0" "$out"; return
  fi
  if [[ "$out" != *"set GATEWAY_API_KEY"* ]]; then
    report "$name: output lacks 'set GATEWAY_API_KEY'" "$out"; return
  fi
  if [[ -e "$work/calls" ]]; then
    report "$name: called a tool" "$(cat "$work/calls")"; return
  fi
  if [[ -n "$(ls -A "$tmp")" ]]; then
    report "$name: left files in TMPDIR" "$(ls -A "$tmp")"; return
  fi
  echo "ok    $name"
}

# 1. No key at all.
expect_refused unset
# 2. An empty key is no key (${var:?} treats empty as unset).
expect_refused empty GATEWAY_API_KEY=
# 3. Other settings do not stand in for the key.
expect_refused unset-with-overrides BASE_URL=http://example.invalid WORKERS=1 NAMESPACE=x

if ((failures > 0)); then
  echo "$failures failed"
  exit 1
fi
echo "all passed"
