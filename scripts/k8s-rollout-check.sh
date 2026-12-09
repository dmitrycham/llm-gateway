#!/usr/bin/env bash
# Rolling restart of the gateway under streaming load (LGW-45, LGW-49): workers keep sending
# streamed completions through the Ingress while `kubectl rollout restart` replaces every
# gateway pod. Any failed request fails the check. Needs the mock provider: its echo model
# streams the prompt back word by word (GATEWAY_MOCK_CHUNK_DELAY apart), so each request is
# in flight for a while.
#
# Env: GATEWAY_API_KEY (required; `gateway issue-key`, see docs/runbooks/ops-local.md),
# BASE_URL (https://k3s.orb.local), CA_CERT (~/.config/llm-gateway/k3s-ca.crt: the cluster's
# local CA, exported by the runbook; ADR-018), WORKERS (8), PROMPT_WORDS (100), NAMESPACE
# (llm-gateway), DEPLOYMENT (llm-gateway-gateway), ROLLOUT_TIMEOUT (300s), FAIL_DETAILS (5: how
# many failed requests the report shows in full), FAIL_LOG (unset: a file that gets every failed
# request in full; the work directory with the records is removed at exit). kubectl must point at
# the cluster.
#
# Every failed request is kept with its status, HTTP version, response headers and body (LGW-51):
# after LGW-50's password rotation a run saw 8 x 401 with nothing else recorded. A gateway reply
# carries X-Request-ID, so the headers also tell a gateway 401 from one sent by something else.
set -euo pipefail

: "${GATEWAY_API_KEY:?set GATEWAY_API_KEY to a key issued in the cluster}"
BASE_URL="${BASE_URL:-https://k3s.orb.local}"
CA_CERT="${CA_CERT:-$HOME/.config/llm-gateway/k3s-ca.crt}"
WORKERS="${WORKERS:-8}"
PROMPT_WORDS="${PROMPT_WORDS:-100}"
NAMESPACE="${NAMESPACE:-llm-gateway}"
DEPLOYMENT="${DEPLOYMENT:-llm-gateway-gateway}"
ROLLOUT_TIMEOUT="${ROLLOUT_TIMEOUT:-300s}"
FAIL_DETAILS="${FAIL_DETAILS:-5}"
FAIL_LOG="${FAIL_LOG:-}"
# No leading zero: bash arithmetic would read 08 as a bad octal number.
if [[ ! "$FAIL_DETAILS" =~ ^(0|[1-9][0-9]*)$ ]]; then
  echo "FAIL_DETAILS must be a whole number, got '$FAIL_DETAILS'" >&2
  exit 1
fi

# FAIL_LOG is written only at the end, after minutes of load: a path that cannot be written
# would then lose every record, so it is checked now (without creating the file).
if [[ -n "$FAIL_LOG" ]]; then
  log_dir="$(dirname "$FAIL_LOG")"
  if [[ -d "$FAIL_LOG" ]]; then
    echo "FAIL_LOG $FAIL_LOG is a directory: name a file" >&2
    exit 1
  fi
  if [[ ! -d "$log_dir" || ! -w "$log_dir" || (-e "$FAIL_LOG" && ! -w "$FAIL_LOG") ]]; then
    echo "FAIL_LOG $FAIL_LOG cannot be written: its directory must exist and be writable" >&2
    exit 1
  fi
fi

# Checked here: without it every request would fail on the certificate and the run would only
# report a wall of curl errors.
if [[ "$BASE_URL" == https://* && ! -r "$CA_CERT" ]]; then
  echo "CA_CERT $CA_CERT is not readable: export the cluster CA (docs/runbooks/ops-local.md)" >&2
  exit 1
fi

work="$(mktemp -d)"
trap 'touch "$work/stop"; wait; rm -rf "$work"' EXIT

prompt="$(for ((i = 1; i <= PROMPT_WORDS; i++)); do printf 'word%d ' "$i"; done)"
printf '{"model":"default-chat","stream":true,"messages":[{"role":"user","content":"%s"}]}' \
  "$prompt" >"$work/body.json"
# The key goes to curl through a config file, not argv, which other users can read.
# mktemp -d makes the directory 0700, so only this user can read the file.
printf 'header = "Authorization: Bearer %s"\n' "$GATEWAY_API_KEY" >"$work/curl.conf"
if [[ "$BASE_URL" == https://* ]]; then
  printf 'cacert = "%s"\n' "$CA_CERT" >>"$work/curl.conf"
fi

mkdir "$work/fail"

# keep_failure <worker> <request n> <reason> <http version>: one file per failed request in
# $work/fail, named by second, worker and request (zero-padded), so a glob lists them by second
# and, within a second, by worker. Only the response is kept: the key is in the request config
# alone, so it cannot reach the report.
keep_failure() {
  local id="$1" n="$2" out="$work/$1.out"
  {
    echo "--- worker $id request $n, at +${SECONDS}s: $3"
    echo "HTTP version: $4"
    echo "response headers:"
    if [[ -s "$out.hdr" ]]; then tr -d '\r' <"$out.hdr" | LC_ALL=C sed -e '/^$/d' -e 's/^/  /'; fi
    echo "body (first 1000 bytes):"
    if [[ -s "$out" ]]; then head -c 1000 "$out" | LC_ALL=C sed 's/^/  /'; echo; fi
    if [[ -s "$out.err" ]]; then echo "curl: $(tr '\n' ' ' <"$out.err")"; fi
  } >"$work/fail/$(printf '%06d-%04d-%06d' "$SECONDS" "$id" "$n")"
}

# One line per request in $work/<worker>.log: "ok" or "fail <reason>".
worker() {
  local id="$1" out="$work/$1.out" n=0 res code version reason
  while [[ ! -e "$work/stop" ]]; do
    n=$((n + 1))
    # A failed connection writes no headers or body: drop the previous request's.
    rm -f "$out" "$out.hdr" "$out.err"
    reason=""
    # -w still prints after a curl error ("000 0"), so the version is known either way.
    if ! res="$(curl -sS -N --max-time 90 -K "$work/curl.conf" \
      -H 'Content-Type: application/json' --data-binary "@$work/body.json" \
      -D "$out.hdr" -o "$out" -w '%{http_code} %{http_version}' \
      "$BASE_URL/v1/chat/completions" 2>"$out.err")"; then
      reason="curl: $(tr '\n' ' ' <"$out.err")"
    fi
    code="${res%% *}"
    version="?"
    if [[ "$res" == *" "* ]]; then version="${res#* }"; fi
    if [[ -z "$reason" && "$code" != 200 ]]; then
      # Without the request_id (last in a gateway error body) the same error from many requests
      # groups into one line of the summary below; the record keeps the whole body. A reply
      # without a body leaves no file, which must not end the worker under set -e.
      reason="http $code: $({ LC_ALL=C sed -E 's/,"request_id":"[^"]*"//' "$out" 2>/dev/null || true; } | head -c 200)"
    elif [[ -z "$reason" ]] && ! grep -q '^data: \[DONE\]' "$out"; then
      reason="stream ended without [DONE]"
    fi
    if [[ -z "$reason" ]]; then
      echo ok >>"$work/$id.log"
    else
      echo "fail $reason" >>"$work/$id.log"
      keep_failure "$id" "$n" "$reason" "$version"
    fi
  done
}

for ((w = 1; w <= WORKERS; w++)); do
  worker "$w" &
done

echo "load: $WORKERS workers against $BASE_URL"
sleep 5
echo "rollout: restarting deployment/$DEPLOYMENT in $NAMESPACE at +${SECONDS}s"
kubectl -n "$NAMESPACE" rollout restart "deployment/$DEPLOYMENT"
kubectl -n "$NAMESPACE" rollout status "deployment/$DEPLOYMENT" --timeout="$ROLLOUT_TIMEOUT"
echo "rollout: done at +${SECONDS}s"
# Old pods keep draining after the rollout reports done; keep the load on a little longer.
sleep 10
touch "$work/stop"
wait

shopt -s nullglob
logs=("$work"/*.log)
total=0 failed=0
if ((${#logs[@]} > 0)); then
  total="$(cat "${logs[@]}" | wc -l | tr -d ' ')"
  # grep exits 1 when nothing failed; with pipefail that would end the script.
  failed="$({ grep -h -c '^fail' "${logs[@]}" || true; } | awk '{ n += $1 } END { print n + 0 }')"
fi
echo "requests: $total, failed: $failed"
if ((failed > 0)); then
  grep -h '^fail' "${logs[@]}" | sort | uniq -c | sort -rn | head -20 >&2
  records=("$work"/fail/*)
  # bash 3.2 (macOS) calls an empty array unbound under set -u, hence the length test.
  if ((FAIL_DETAILS > 0 && ${#records[@]} > 0)); then
    echo "first $((FAIL_DETAILS < ${#records[@]} ? FAIL_DETAILS : ${#records[@]})) of ${#records[@]} failed requests in full:" >&2
    for r in "${records[@]:0:FAIL_DETAILS}"; do
      cat "$r" >&2
    done
  fi
  if ((${#records[@]} > 0)) && [[ -n "$FAIL_LOG" ]]; then
    cat "${records[@]}" >"$FAIL_LOG"
    echo "all ${#records[@]} failed requests in full: $FAIL_LOG" >&2
  elif ((${#records[@]} > FAIL_DETAILS)); then
    echo "$((${#records[@]} - FAIL_DETAILS)) more not shown: set FAIL_LOG=<file> to keep them all" >&2
  fi
  exit 1
fi
if ((total == 0)); then
  echo "FAIL: no requests completed" >&2
  exit 1
fi
echo "ok    rolling restart with no failed requests"
