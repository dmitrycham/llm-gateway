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
# (llm-gateway), DEPLOYMENT (llm-gateway-gateway), ROLLOUT_TIMEOUT (300s). kubectl must point at
# the cluster.
set -euo pipefail

: "${GATEWAY_API_KEY:?set GATEWAY_API_KEY to a key issued in the cluster}"
BASE_URL="${BASE_URL:-https://k3s.orb.local}"
CA_CERT="${CA_CERT:-$HOME/.config/llm-gateway/k3s-ca.crt}"
WORKERS="${WORKERS:-8}"
PROMPT_WORDS="${PROMPT_WORDS:-100}"
NAMESPACE="${NAMESPACE:-llm-gateway}"
DEPLOYMENT="${DEPLOYMENT:-llm-gateway-gateway}"
ROLLOUT_TIMEOUT="${ROLLOUT_TIMEOUT:-300s}"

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

# One line per request in $work/<worker>.log: "ok" or "fail <reason>".
worker() {
  local id="$1" out="$work/$1.out" code
  while [[ ! -e "$work/stop" ]]; do
    if ! code="$(curl -sS -N --max-time 90 -K "$work/curl.conf" \
      -H 'Content-Type: application/json' --data-binary "@$work/body.json" \
      -o "$out" -w '%{http_code}' "$BASE_URL/v1/chat/completions" 2>"$out.err")"; then
      echo "fail curl: $(tr '\n' ' ' <"$out.err")" >>"$work/$id.log"
    elif [[ "$code" != 200 ]]; then
      echo "fail http $code: $(head -c 200 "$out")" >>"$work/$id.log"
    elif ! grep -q '^data: \[DONE\]' "$out"; then
      echo "fail stream ended without [DONE]" >>"$work/$id.log"
    else
      echo ok >>"$work/$id.log"
    fi
  done
}

for ((w = 1; w <= WORKERS; w++)); do
  worker "$w" &
done

echo "load: $WORKERS workers against $BASE_URL"
sleep 5
echo "rollout: restarting deployment/$DEPLOYMENT in $NAMESPACE"
kubectl -n "$NAMESPACE" rollout restart "deployment/$DEPLOYMENT"
kubectl -n "$NAMESPACE" rollout status "deployment/$DEPLOYMENT" --timeout="$ROLLOUT_TIMEOUT"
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
  exit 1
fi
if ((total == 0)); then
  echo "FAIL: no requests completed" >&2
  exit 1
fi
echo "ok    rolling restart with no failed requests"
