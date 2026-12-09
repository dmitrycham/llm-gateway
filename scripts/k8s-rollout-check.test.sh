#!/usr/bin/env bash
# Tests for scripts/k8s-rollout-check.sh without a cluster. curl, kubectl, sleep and mktemp are
# replaced by stubs on PATH:
# - curl answers at once, writes the -D header file (with an X-Request-ID) and prints
#   "<code> <version>" for -w, per STUB_CURL: ok (200 with data: [DONE]), mixed (worker 1 gets
#   502, the rest ok), nodone (200 without [DONE]), auth401 (every request gets 401 with
#   WWW-Authenticate and a JSON body) or curlfail (worker 1's first request is ok, every later
#   one fails with a curl error, no headers or body, "000 0"; the other workers are ok);
# - kubectl `rollout restart` succeeds; `rollout status` waits until every worker has logged a
#   request, then succeeds, or fails with STUB_KUBECTL=fail;
# - sleep returns at once, so the script's 5s + 10s pauses cost nothing;
# - mktemp -d makes the script's work directory inside the case directory (macOS mktemp ignores
#   TMPDIR without a template), so the test can see it and check that it is removed.
# The default BASE_URL is https, so the cases that use it get a readable fake CA via CA_CERT.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/k8s-rollout-check.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/k8s-rollout-check-test.XXXXXX")"
# stop_workers <case dir>: makes the stop file in each script work directory, which ends any
# worker the script left running. (A glob on the stop file itself would match nothing.)
stop_workers() {
  local d
  for d in "$1"/tmp/*/; do
    [[ -d "$d" ]] && touch "$d/stop"
  done
  return 0
}
cleanup() {
  local c
  for c in "$work"/case-*/; do
    [[ -d "$c" ]] && stop_workers "$c"
  done
  rm -rf "$work"
}
trap cleanup EXIT

REAL_SLEEP="$(command -v sleep)"
REAL_MKTEMP="$(command -v mktemp)"
export REAL_SLEEP REAL_MKTEMP
# Nothing may come from the caller's environment: every case sets its own key, the checks expect
# the script's defaults for the rest, and the stub modes are set per case.
unset GATEWAY_API_KEY BASE_URL CA_CERT NAMESPACE DEPLOYMENT ROLLOUT_TIMEOUT FAIL_DETAILS STUB_CURL \
  STUB_KUBECTL
key="test-key-$$"

mkdir -p "$work/bin"
# A readable stand-in for the cluster CA (the default BASE_URL is https); a space in the path
# checks the quoting in the curl config.
ca="$work/fake ca/k3s-ca.crt"
mkdir -p "$work/fake ca"
printf -- '-----BEGIN CERTIFICATE-----\nZmFrZS1jYQ==\n-----END CERTIFICATE-----\n' >"$ca"

# The stubs log each call to $STUB_DIR/calls.
cat >"$work/bin/curl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
echo "curl $*" >>"$STUB_DIR/calls"
out="" conf="" hdr="" wfmt=""
while (($#)); do
  case "$1" in
    -o) out="$2"; shift ;;
    -K) conf="$2"; shift ;;
    -D) hdr="$2"; shift ;;
    -w) wfmt="$2"; shift ;;
  esac
  shift
done
# Workers run in parallel: copy to a name of this process, then rename into place (atomic).
# A plain cp to one name races: GNU cp creates a missing target with O_EXCL and fails with
# "File exists" when another worker created it first.
if [[ -n "$conf" ]]; then
  cp "$conf" "$STUB_DIR/curl.conf.$$"
  mv -f "$STUB_DIR/curl.conf.$$" "$STUB_DIR/curl.conf"
fi
dirname "$out" >"$STUB_DIR/workdir"
# Requests of one worker run one after another, so a counter file per worker needs no lock.
worker="$(basename "$out" .out)"
n=$(($(cat "$STUB_DIR/n-$worker" 2>/dev/null || echo 0) + 1))
echo "$n" >"$STUB_DIR/n-$worker"
code=200 version=2 extra="" ctype="text/event-stream" rid="req-ok-$worker-$n"
body=$'data: {"choices":[{"delta":{"content":"word1 "}}]}\n\ndata: [DONE]\n'
case "${STUB_CURL:-ok}" in
  ok) ;;
  mixed) if [[ "$worker" == 1 ]]; then code=502 body='{"error":"bad gateway"}'; fi ;;
  nodone) body=$'data: {"choices":[{"delta":{"content":"word1 "}}]}\n' ;;
  auth401)
    code=401 ctype=application/json rid="rid-401-$worker-$n" extra=$'WWW-Authenticate: Bearer\r\n'
    body='{"error":{"message":"invalid API key","type":"authentication_error"}}' ;;
  curlfail)
    if [[ "$worker" == 1 && $n -gt 1 ]]; then
      echo "curl: (56) Recv failure: Connection reset by peer" >&2
      if [[ -n "$wfmt" ]]; then printf '000 0'; fi
      "$REAL_SLEEP" 0.02
      exit 56
    fi ;;
  *) echo "stub curl: unknown STUB_CURL=$STUB_CURL" >&2; exit 2 ;;
esac
if [[ -n "$hdr" ]]; then
  printf 'HTTP/%s %s\r\nContent-Type: %s\r\nX-Request-ID: %s\r\n%s\r\n' \
    "$version" "$code" "$ctype" "$rid" "$extra" >"$hdr"
fi
printf '%s' "$body" >"$out"
if [[ -n "$wfmt" ]]; then printf '%s %s' "$code" "$version"; else printf '%s' "$code"; fi
# A worker loops straight into the next request; a short pause keeps a run that leaks workers
# from starving the test of CPU. The checks never depend on it.
"$REAL_SLEEP" 0.02
SH

cat >"$work/bin/kubectl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
echo "kubectl $*" >>"$STUB_DIR/calls"
case "$*" in
  *"rollout restart"*) exit 0 ;;
  *"rollout status"*)
    # Hold the rollout until every worker has logged a request (10s at most), so the workers
    # are running when the rollout ends or fails.
    for ((i = 0; i < 200; i++)); do
      n=0
      if [[ -s "$STUB_DIR/workdir" ]]; then
        for f in "$(cat "$STUB_DIR/workdir")"/*.log; do [[ -s "$f" ]] && n=$((n + 1)); done
      fi
      if ((n >= WORKERS)); then
        if [[ "${STUB_KUBECTL:-ok}" == fail ]]; then
          echo 'error: timed out waiting for the condition' >&2
          exit 1
        fi
        echo 'deployment "llm-gateway-gateway" successfully rolled out'
        exit 0
      fi
      "$REAL_SLEEP" 0.05
    done
    echo "stub kubectl: the workers logged no requests" >&2
    exit 1 ;;
esac
echo "stub kubectl: unexpected call" >&2
exit 3
SH

# shellcheck disable=SC2016 # $STUB_DIR and $* are for the stub to expand, not this script.
printf '#!/bin/sh\necho "sleep $*" >>"$STUB_DIR/calls"\n' >"$work/bin/sleep"

cat >"$work/bin/mktemp" <<'SH'
#!/bin/sh
echo "mktemp $*" >>"$STUB_DIR/calls"
[ "$*" = "-d" ] || { echo "stub mktemp: unexpected arguments: $*" >&2; exit 2; }
exec "$REAL_MKTEMP" -d "$STUB_DIR/tmp/tmp.XXXXXX"
SH

chmod +x "$work/bin/"*

failures=0
out="" rc=0 dir=""

report() { # message, details
  echo "FAIL  $1"
  while IFS= read -r line; do printf '      %s\n' "$line"; done <<< "$2"
  failures=$((failures + 1))
}

# run <name> [env...]: runs the script with the stubs in a fresh case directory; sets out, rc
# and dir. The output goes through a FIFO that every process of the run inherits, the background
# workers included, so the reader sees end-of-file only once the script and all its workers have
# exited: a finished run means stopped workers. A run whose output is still open after 30s is
# stopped (workers told to stop, script killed) and gets rc 124.
run() {
  local name="$1" pid reader deadline
  shift
  dir="$work/case-$name"
  mkdir -p "$dir/tmp"
  mkfifo "$dir/pipe"
  cat "$dir/pipe" >"$dir/output" &
  reader=$!
  env PATH="$work/bin:$PATH" STUB_DIR="$dir" WORKERS=2 PROMPT_WORDS=3 "$@" "$script" \
    >"$dir/pipe" 2>&1 &
  pid=$!
  # Wall-clock limit: under load each pass of the loop can take far longer than its sleep.
  deadline=$((SECONDS + 30))
  while kill -0 "$reader" 2>/dev/null && ((SECONDS < deadline)); do
    "$REAL_SLEEP" 0.05
  done
  rc=0
  if kill -0 "$reader" 2>/dev/null; then
    stop_workers "$dir"
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
    wait "$reader" 2>/dev/null || true
    rc=124
  else
    wait "$pid" || rc=$?
  fi
  out="$(cat "$dir/output")"
}

# check <cond-description> <test command...>: records a failure for the current case.
problems=()
check() {
  local what="$1"
  shift
  "$@" || problems+=("$what")
}
has() { [[ "$out" == *"$1"* ]]; }
lacks() { [[ "$out" != *"$1"* ]]; }
called() { grep -qF -- "$1" "$dir/calls" 2>/dev/null; }
not_called() { ! called "$1"; }
not_grep() { [[ -f "$2" ]] && ! grep -q -- "$1" "$2"; }
cleaned() { [[ -z "$(ls -A "$dir/tmp")" ]]; }
rc_is() { [[ $rc -eq $1 ]]; }
rc_fail() { [[ $rc -ne 0 && $rc -ne 124 ]]; }
# has_line <ERE>: some line of the output matches.
has_line() { grep -qE -- "$1" <<<"$out"; }
# lines_of <fixed string>: how many output lines contain it.
lines_of() { grep -cF -- "$1" <<<"$out" || true; }
# failed_count: the "failed: N" of the summary line (empty without one).
failed_count() { sed -n 's/^requests: [0-9]*, failed: \([0-9]*\)$/\1/p' <<<"$out"; }
is_num() { [[ "$1" =~ ^[0-9]+$ ]]; }
eq() { [[ "$1" == "$2" ]]; }
ge() { [[ "$1" -ge "$2" ]]; }
# before <fixed a> <fixed b>: the first line with a comes before the first line with b.
before() {
  local a b
  a="$(grep -nF -- "$1" <<<"$out" | head -n 1 | cut -d: -f1)"
  b="$(grep -nF -- "$2" <<<"$out" | head -n 1 | cut -d: -f1)"
  [[ -n "$a" && -n "$b" && "$a" -lt "$b" ]]
}

finish() { # name
  if ((${#problems[@]} > 0)); then
    report "$1: $(IFS=';'; echo "${problems[*]}") (exit $rc)" "$out"
  else
    echo "ok    $1"
  fi
  problems=()
}

# 1-3. No usable key: refused before any tool runs or the work directory exists.
for c in "unset" "empty GATEWAY_API_KEY=" "unset-with-overrides BASE_URL=http://example.invalid NAMESPACE=x"; do
  read -r -a args <<< "$c"
  run "${args[@]}"
  check "want a failing exit" rc_fail
  check "output lacks 'set GATEWAY_API_KEY'" has "set GATEWAY_API_KEY"
  check "called curl" not_called "curl "
  check "called kubectl" not_called "kubectl "
  check "called mktemp" not_called "mktemp "
  finish "refused: ${args[0]}"
done

# 4. Every stream completes: exit 0 with nothing failed. With no "fail" line the grep in the
#    count exits 1, which must not end the script under pipefail. BASE_URL is the default
#    (https), so the run needs a readable CA_CERT.
run all-ok GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=ok
check "want exit 0" rc_is 0
check "output lacks 'failed: 0'" has "failed: 0"
check "output lacks the ok line" has "ok    rolling restart with no failed requests"
check "requests counted as 0" lacks "requests: 0,"
check "no rollout restart of the default deployment" \
  called "kubectl -n llm-gateway rollout restart deployment/llm-gateway-gateway"
check "no rollout status" called "kubectl -n llm-gateway rollout status deployment/llm-gateway-gateway --timeout=300s"
check "work directory left behind" cleaned
# Added: the key reaches curl only through the -K config file, never in its arguments.
check "API key in curl arguments" not_called "$key"
check "curl config lacks the Authorization header" \
  grep -qxF "header = \"Authorization: Bearer $key\"" "$dir/curl.conf"
check "curl not sent to the default BASE_URL" called "https://k3s.orb.local/v1/chat/completions"
check "curl config lacks the cacert line" grep -qxF "cacert = \"$ca\"" "$dir/curl.conf"
finish "all streams complete"

# 5. Some requests get 502: exit 1, and the reason is listed.
run some-502 GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=mixed
check "want exit 1" rc_is 1
check "output lacks the 502 reason" has 'fail http 502: {"error":"bad gateway"}'
check "output says nothing failed" lacks "failed: 0"
check "output has the ok line" lacks "ok    rolling restart"
check "work directory left behind" cleaned
finish "some requests get 502"

# 6. 200 responses without [DONE]: exit 1 with that reason.
run no-done GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=nodone
check "want exit 1" rc_is 1
check "output lacks the [DONE] reason" has "fail stream ended without [DONE]"
check "output has the ok line" lacks "ok    rolling restart"
check "work directory left behind" cleaned
finish "streams end without [DONE]"

# 7. Rollout status fails while the workers run: the script fails, its workers stop (run waits
#    for all of them, see above) and its work directory is removed.
run rollout-fails GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=ok STUB_KUBECTL=fail
check "want a failing exit within 30s, with every worker stopped" rc_fail
check "output lacks the kubectl error" has "timed out waiting for the condition"
check "output has a summary" lacks "requests:"
check "workers never sent a request" called "curl "
check "work directory left behind" cleaned
finish "rollout status fails"

# 8. https without a readable CA: refused before any request, kubectl call or work directory.
#    Once with CA_CERT unset (the default under $HOME, here an empty directory), once named.
for c in default named; do
  name="ca-missing-$c"
  home="$work/case-$name/home"
  if [[ "$c" == default ]]; then
    want="$home/.config/llm-gateway/k3s-ca.crt"
    run "$name" GATEWAY_API_KEY="$key" HOME="$home"
  else
    want="$work/missing/k3s-ca.crt"
    run "$name" GATEWAY_API_KEY="$key" HOME="$home" BASE_URL=https://gw.example.test CA_CERT="$want"
  fi
  check "want exit 1" rc_is 1
  check "output lacks 'CA_CERT $want is not readable'" has "CA_CERT $want is not readable"
  check "called curl" not_called "curl "
  check "called kubectl" not_called "kubectl "
  check "called mktemp" not_called "mktemp "
  finish "refused: https with a missing CA ($c path)"
done

# 9. An https BASE_URL: curl trusts the given CA through its config file.
run https-ca GATEWAY_API_KEY="$key" BASE_URL=https://gw.example.test CA_CERT="$ca" STUB_CURL=ok
check "want exit 0" rc_is 0
check "curl not sent to BASE_URL" called "https://gw.example.test/v1/chat/completions"
check "curl config lacks the cacert line" grep -qxF "cacert = \"$ca\"" "$dir/curl.conf"
check "curl config lacks the Authorization header" \
  grep -qxF "header = \"Authorization: Bearer $key\"" "$dir/curl.conf"
check "curl config has other lines" [ "$(wc -l <"$dir/curl.conf" | tr -d ' ')" -eq 2 ]
check "work directory left behind" cleaned
finish "https BASE_URL adds the CA to the curl config"

# 10. An http BASE_URL: no CA check (CA_CERT names a missing file) and no cacert line.
run http-no-ca GATEWAY_API_KEY="$key" BASE_URL=http://gw.example.test CA_CERT="$work/missing/k3s-ca.crt" \
  STUB_CURL=ok
check "want exit 0" rc_is 0
check "output has the CA error" lacks "is not readable"
check "curl not sent to BASE_URL" called "http://gw.example.test/v1/chat/completions"
check "curl config has a cacert line" not_grep "cacert" "$dir/curl.conf"
check "curl config lacks the Authorization header" \
  grep -qxF "header = \"Authorization: Bearer $key\"" "$dir/curl.conf"
check "work directory left behind" cleaned
finish "http BASE_URL: no CA check, no cacert line"

# 11. Added (LGW-51): every request gets a 401 with headers and a JSON body. The report keeps
#     the grouped summary, then shows the first FAIL_DETAILS (default 5) records in full: the
#     reason with +Ns, the HTTP version, the response headers (without \r) and the body. The
#     rollout start and end carry +Ns too. The key appears nowhere in the output.
run auth-401 GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=auth401
m="$(failed_count)"
check "want exit 1" rc_is 1
check "no failed count in the summary" is_num "$m"
if is_num "$m"; then
  shown=$((m < 5 ? m : 5))
  check "output lacks 'first $shown of $m failed requests in full:'" \
    has "first $shown of $m failed requests in full:"
  check "want $shown records in full" eq "$(lines_of "--- worker ")" "$shown"
fi
check "output lacks the grouped 401 reason" \
  has_line '^ *[0-9]+ fail http 401: \{"error":\{"message":"invalid API key"'
check "grouped summary not before the records" before "fail http 401:" "failed requests in full:"
check "record lacks the reason with +Ns" \
  has_line '^--- worker [12] request [0-9]+, at \+[0-9]+s: http 401: \{"error":\{"message":"invalid API key"'
check "record lacks 'HTTP version: 2'" has_line '^HTTP version: 2$'
check "record lacks the headers title" has_line '^response headers:$'
check "record lacks the status line" has_line '^  HTTP/2 401$'
check "record lacks X-Request-ID" has_line '^  X-Request-ID: rid-401-[12]-[0-9]+$'
check "record lacks WWW-Authenticate" has_line '^  WWW-Authenticate: Bearer$'
check "record lacks the body title" has_line '^body \(first 1000 bytes\):$'
check "record lacks the body" \
  has_line '^  \{"error":\{"message":"invalid API key","type":"authentication_error"\}\}$'
check "output has a carriage return" lacks $'\r'
check "rollout start lacks +Ns" \
  has_line '^rollout: restarting deployment/llm-gateway-gateway in llm-gateway at \+[0-9]+s$'
check "rollout end lacks +Ns" has_line '^rollout: done at \+[0-9]+s$'
check "API key in the output" lacks "$key"
check "API key in curl arguments" not_called "$key"
check "work directory left behind" cleaned
finish "401 with headers and body: records in full"

# 12. Added (LGW-51): FAIL_DETAILS=1 with more failures than that (both workers fail every
#     request, so at least 2): one record, and the line counts all of them.
run fail-details-1 GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=auth401 FAIL_DETAILS=1
m="$(failed_count)"
check "want exit 1" rc_is 1
check "want at least 2 failed requests" ge "${m:-0}" 2
check "output lacks 'first 1 of $m failed requests in full:'" has "first 1 of $m failed requests in full:"
check "want 1 record in full" eq "$(lines_of "--- worker ")" 1
check "record lacks the body" has '  {"error":{"message":"invalid API key"'
check "output lacks the grouped 401 reason" has "fail http 401:"
check "API key in the output" lacks "$key"
check "work directory left behind" cleaned
finish "FAIL_DETAILS=1: one record of many"

# 13. Added (LGW-51): FAIL_DETAILS=0: the grouped summary only, no record.
run fail-details-0 GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=auth401 FAIL_DETAILS=0
check "want exit 1" rc_is 1
check "output lacks the grouped 401 reason" has "fail http 401:"
check "output has the records line" lacks "failed requests in full"
check "output has a record" lacks "--- worker "
check "output has record headers" lacks "response headers:"
check "work directory left behind" cleaned
finish "FAIL_DETAILS=0: no records"

# 14. Added (LGW-51): FAIL_DETAILS that is not a whole number: refused before any request,
#     kubectl call or work directory.
for v in abc -1 1.5 " 3"; do
  run "fail-details-invalid" GATEWAY_API_KEY="$key" CA_CERT="$ca" FAIL_DETAILS="$v"
  check "want exit 1" rc_is 1
  check "output lacks 'FAIL_DETAILS must be a whole number, got '$v''" \
    has "FAIL_DETAILS must be a whole number, got '$v'"
  check "called curl" not_called "curl "
  check "called kubectl" not_called "kubectl "
  check "called mktemp" not_called "mktemp "
  finish "refused: FAIL_DETAILS='$v'"
  rm -rf "$dir"
done

# 14b. Added: a whole number with a leading zero (FAIL_DETAILS=08) passes the check above, so it
#      must either be refused up front too or show the records; bash arithmetic reads 08 as a
#      bad octal number.
run fail-details-08 GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=auth401 FAIL_DETAILS=08
check "want exit 1" rc_is 1
check "output has a bash arithmetic error" lacks "value too great for base"
if not_called "curl "; then
  check "refused without saying why" has "FAIL_DETAILS"
else
  check "output lacks the records line" has "failed requests in full:"
  check "output lacks a record" has "--- worker "
fi
check "work directory left behind" cleaned
finish "FAIL_DETAILS=08: refused or records shown"

# 15. Added (LGW-51): curl fails (no response): the record keeps curl's stderr and the version
#     curl's -w gives ("0"), and none of the headers of the worker's previous, successful request.
run curl-fails GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=curlfail
check "want exit 1" rc_is 1
check "output lacks the grouped curl reason" \
  has_line '^ *[0-9]+ fail curl: curl: \(56\) Recv failure: Connection reset by peer'
check "record lacks the reason with +Ns" \
  has_line '^--- worker 1 request [0-9]+, at \+[0-9]+s: curl: curl: \(56\) Recv failure'
check "record lacks 'HTTP version: 0'" has_line '^HTTP version: 0$'
check "record lacks the curl stderr line" has_line '^curl: curl: \(56\) Recv failure: Connection reset by peer'
check "record has the previous request's headers" lacks "req-ok-"
check "record has a status line" lacks "  HTTP/"
check "a worker 2 request recorded as failed" lacks "--- worker 2 "
check "API key in the output" lacks "$key"
check "work directory left behind" cleaned
finish "curl failure recorded with its stderr"

if ((failures > 0)); then
  echo "$failures failed"
  exit 1
fi
echo "all passed"
