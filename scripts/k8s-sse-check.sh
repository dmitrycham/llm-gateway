#!/usr/bin/env bash
# SSE through the Ingress without buffering (LGW-51, ADR-012): streams one completion per HTTP
# version and records when each chunk arrives. Needs the mock provider: its echo model sends
# the prompt back one word per chunk, GATEWAY_MOCK_CHUNK_DELAY apart, so an unbuffered stream
# arrives spread out at that interval. The check fails when the chunks arrive together (a
# proxy held the response back) or in bursts (a proxy flushing on a timer), and when the
# status, the negotiated HTTP version or the end of the stream is wrong.
#
# Env: GATEWAY_API_KEY (required; `gateway issue-key`, see docs/runbooks/ops-local.md),
# BASE_URL (https://k3s.orb.local), CA_CERT (~/.config/llm-gateway/k3s-ca.crt: the cluster's
# local CA, exported by the runbook; ADR-018), PROMPT_WORDS (100), CHUNK_DELAY_MS (20: must
# match the chart's gateway.mockChunkDelay), HTTP_VERSIONS ("2 1.1" for https; "1.1" for http,
# where the gateway serves no h2c), MAX_TIME (90, seconds per request).
set -euo pipefail

: "${GATEWAY_API_KEY:?set GATEWAY_API_KEY to a key issued in the cluster}"
BASE_URL="${BASE_URL:-https://k3s.orb.local}"
CA_CERT="${CA_CERT:-$HOME/.config/llm-gateway/k3s-ca.crt}"
PROMPT_WORDS="${PROMPT_WORDS:-100}"
CHUNK_DELAY_MS="${CHUNK_DELAY_MS:-20}"
MAX_TIME="${MAX_TIME:-90}"
if [[ "$BASE_URL" == https://* ]]; then
  HTTP_VERSIONS="${HTTP_VERSIONS:-2 1.1}"
else
  HTTP_VERSIONS="${HTTP_VERSIONS:-1.1}"
fi

for var in PROMPT_WORDS CHUNK_DELAY_MS MAX_TIME; do
  if [[ ! "${!var}" =~ ^[1-9][0-9]*$ ]]; then
    echo "$var must be a positive integer, got '${!var}'" >&2
    exit 1
  fi
done
# The timing checks need gaps between chunks, so at least two of them.
if ((PROMPT_WORDS < 2)); then
  echo "PROMPT_WORDS must be at least 2: one chunk has no gap to time" >&2
  exit 1
fi
versions=0
for v in $HTTP_VERSIONS; do
  if [[ "$v" != 2 && "$v" != 1.1 ]]; then
    echo "HTTP_VERSIONS takes 2 and 1.1, got '$v'" >&2
    exit 1
  fi
  versions=$((versions + 1))
done
# Otherwise no stream would be checked and the run would still end with "ok".
if ((versions == 0)); then
  echo "HTTP_VERSIONS names no version: give 2, 1.1 or both" >&2
  exit 1
fi

# Checked here: without it the request would fail on the certificate with a curl error only.
if [[ "$BASE_URL" == https://* && ! -r "$CA_CERT" ]]; then
  echo "CA_CERT $CA_CERT is not readable: export the cluster CA (docs/runbooks/ops-local.md)" >&2
  exit 1
fi

# perl stamps the chunks (check below). It ships with macOS and Ubuntu, but without it every
# request would only show up as a failed pipeline.
if ! perl -MTime::HiRes -e 1 2>/dev/null; then
  echo "perl with Time::HiRes is required to time the chunks" >&2
  exit 1
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

prompt="$(for ((i = 1; i <= PROMPT_WORDS; i++)); do printf 'word%d ' "$i"; done)"
printf '{"model":"default-chat","stream":true,"messages":[{"role":"user","content":"%s"}]}' \
  "$prompt" >"$work/body.json"
# The key goes to curl through a config file, not argv, which other users can read.
# mktemp -d makes the directory 0700, so only this user can read the file.
printf 'header = "Authorization: Bearer %s"\n' "$GATEWAY_API_KEY" >"$work/curl.conf"
if [[ "$BASE_URL" == https://* ]]; then
  printf 'cacert = "%s"\n' "$CA_CERT" >>"$work/curl.conf"
fi

delay_s="$(awk -v ms="$CHUNK_DELAY_MS" 'BEGIN { printf "%.3f", ms / 1000 }')"
echo "sse: $BASE_URL, $PROMPT_WORDS words, chunk delay ${CHUNK_DELAY_MS}ms, HTTP $HTTP_VERSIONS"

# check <version>: one streamed request; prints an ok or FAIL line and returns 1 on FAIL.
check() {
  local v="$1" flag rc=0 pst="0 0" status got_version median summary
  case "$v" in
    2) flag=--http2 ;;
    *) flag=--http1.1 ;;
  esac
  rm -f "$work/headers" "$work/stamped" "$work/gaps" "$work/curl.rc"
  # curl -N writes each chunk as it comes; perl stamps every line with the seconds since the
  # pipeline started ($| = 1: no buffering on its side either). bash has no sub-second clock
  # before 5.0, and macOS ships 3.2.
  # curl's exit code goes to a file and perl's comes from PIPESTATUS, so a failure of either
  # is reported as what it is. (Under pipefail the pipeline's status could be either side's:
  # a killed curl side would read as a perl failure.)
  {
    rc=0
    curl -sS -N "$flag" --max-time "$MAX_TIME" -K "$work/curl.conf" \
      -H 'Content-Type: application/json' --data-binary "@$work/body.json" \
      -D "$work/headers" "$BASE_URL/v1/chat/completions" 2>"$work/curl.err" || rc=$?
    echo "$rc" >"$work/curl.rc"
  } |
    perl -MTime::HiRes=time -ne 'BEGIN { $| = 1; $t0 = time } printf "%.4f %s", time - $t0, $_' \
      >"$work/stamped" || pst="${PIPESTATUS[*]}"
  if [[ "${pst#* }" != 0 ]]; then
    echo "FAIL  HTTP/$v: the timestamping perl exited ${pst#* }"
    return 1
  fi
  # A missing or odd code (the curl side was killed before writing it) must not read as success.
  if ! rc="$(cat "$work/curl.rc" 2>/dev/null)" || [[ ! "$rc" =~ ^[0-9]+$ ]]; then
    echo "FAIL  HTTP/$v: curl's exit code was not recorded"
    return 1
  fi
  if ((rc != 0)); then
    echo "FAIL  HTTP/$v: curl exit $rc: $(tr '\n' ' ' <"$work/curl.err")"
    return 1
  fi

  # The last status line: an interim 1xx comes before the final one.
  status="$(grep '^HTTP/' "$work/headers" | tail -n 1 | tr -d '\r')"
  got_version="$(awk '{ sub(/^HTTP\//, "", $1); print $1 }' <<<"$status")"
  if [[ "$(awk '{ print $2 }' <<<"$status")" != 200 ]]; then
    echo "FAIL  HTTP/$v: status '$status': $(cut -d ' ' -f 2- "$work/stamped" | head -c 300)"
    return 1
  fi
  if [[ "$got_version" != "$v" ]]; then
    echo "FAIL  HTTP/$v: the server answered with HTTP/$got_version"
    return 1
  fi

  # Content chunks are the data lines with non-empty text; the role chunk carries
  # "content":"" and the finish and usage chunks none. Writes the gaps between content chunks
  # to $work/gaps and prints: count, time of the first, time of the last, last data line.
  summary="$(awk -v gaps="$work/gaps" '
    {
      t = $1
      line = substr($0, index($0, " ") + 1)
      sub(/\r$/, "", line)
    }
    line ~ /^data: / { last = line }
    line ~ /^data: / && line ~ /"content":"[^"]/ {
      n++
      if (n == 1) first = t
      else printf "%.4f\n", t - prev > gaps
      prev = t
    }
    END { printf "%d %.4f %.4f %s\n", n, first + 0, prev + 0, last }
  ' "$work/stamped")"
  local n first lastt last_line
  read -r n first lastt last_line <<<"$summary"
  median=0
  if [[ -s "$work/gaps" ]]; then
    median="$(sort -n "$work/gaps" | awk '{ v[NR] = $1 } END { print (NR % 2) ? v[(NR + 1) / 2] : (v[NR / 2] + v[NR / 2 + 1]) / 2 }')"
  fi

  # Thresholds: half the spread and half the gap the mock's delay gives. Buffering squeezes
  # the spread towards 0; a timed flush (Traefik's flushInterval is 100ms for responses it
  # does not treat as streams) sends several chunks per flush, so most gaps are about 0.
  awk -v v="$v" -v n="$n" -v first="$first" -v lastt="$lastt" -v median="$median" \
    -v d="$delay_s" -v words="$PROMPT_WORDS" -v last="$last_line" '
    BEGIN {
      spread = lastt - first
      want = (n - 1) * d
      fails = ""
      if (last != "data: [DONE]") fails = fails "; stream ended without [DONE]"
      if (n < words) fails = fails "; " n " content chunks, want at least " words
      if (spread < want / 2) fails = fails "; chunks arrived within " sprintf("%.2f", spread) "s, want at least " sprintf("%.2f", want / 2) "s (buffered?)"
      if (median < d / 2) fails = fails "; median gap " sprintf("%.0f", median * 1000) "ms, want at least " sprintf("%.0f", d * 500) "ms (flushed in bursts?)"
      line = sprintf("HTTP/%s: %d chunks over %.2fs (expected %.2fs), median gap %.0fms, first chunk %.2fs",
        v, n, spread, want, median * 1000, first)
      if (fails != "") {
        print "FAIL  " line ": " substr(fails, 3)
        exit 1
      }
      print "ok    " line
    }'
}

failed=0
for v in $HTTP_VERSIONS; do
  check "$v" || failed=$((failed + 1))
done
if ((failed > 0)); then
  echo "FAIL: $failed of the streams look buffered or broken" >&2
  exit 1
fi
echo "ok    streams arrive unbuffered"
