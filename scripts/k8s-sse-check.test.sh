#!/usr/bin/env bash
# Tests for scripts/k8s-sse-check.sh without a cluster. curl and mktemp are replaced by stubs on
# PATH; sleep is not, because the stub curl needs real gaps between the chunks it prints.
# - curl writes the -D header file, copies its -K config for the checks and streams the prompt
#   back one word per chunk (like the mock provider's echo model), per STUB_CURL:
#     spaced    one content chunk every STUB_DELAY_MS (an unbuffered stream)
#     buffered  every chunk in one write (a proxy that held the response back)
#     bursts    5 chunks in one write, then a pause of 5 x STUB_DELAY_MS (a timed flush)
#     status401 HTTP 401 with a JSON error body
#     downgrade answers HTTP/1.1 whatever version was asked
#     nodone    spaced, but no data: [DONE]
#     short     spaced, one word fewer than the prompt has
#     interim   spaced, with an interim "100 Continue" status before the final one
#     crlf      spaced, every line ends in \r\n
#     fail      exits 60 with a curl error on stderr and prints nothing
#   Every stream starts with the role chunk ("content":"") and ends with a finish and a usage
#   chunk, none of which count as content.
# - perl runs the real perl, per STUB_PERL: real (default), broken (every call exits 1, as a
#   perl without Time::HiRes would), stampfail (the Time::HiRes probe passes; stamping reads all
#   its input, then exits 2), stampdie (the probe passes; stamping exits 2 without reading) or
#   quit0 (the probe passes; stamping exits 0 without reading);
# - mktemp -d makes the script's work directory inside the case directory (macOS mktemp ignores
#   TMPDIR without a template), so the test can see it and check that it is removed.
# Timings: a 20ms delay against the script's 10ms thresholds; sleep never returns early, so a
# loaded machine only makes the spaced gaps longer. The buffered and burst cases print their
# chunks in single writes, so their small gaps do not depend on the machine either.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/k8s-sse-check.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/k8s-sse-check-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT

REAL_MKTEMP="$(command -v mktemp)"
REAL_PERL="$(command -v perl)"
export REAL_MKTEMP REAL_PERL
# Nothing may come from the caller's environment: every case sets its own key, the checks expect
# the script's defaults for the rest, and the stub mode is set per case.
unset GATEWAY_API_KEY BASE_URL CA_CERT PROMPT_WORDS CHUNK_DELAY_MS HTTP_VERSIONS MAX_TIME \
  STUB_CURL STUB_DELAY_MS STUB_PERL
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
hdr="" conf="" body="" asked=""
while (($#)); do
  case "$1" in
    -D) hdr="$2"; shift ;;
    -K) conf="$2"; shift ;;
    --data-binary) body="${2#@}"; shift ;;
    --max-time | -H) shift ;;
    --http2) asked=2 ;;
    --http1.1) asked=1.1 ;;
  esac
  shift
done
if [[ -n "$conf" ]]; then cp "$conf" "$STUB_DIR/curl.conf"; fi
mode="${STUB_CURL:-spaced}"
if [[ "$mode" == fail ]]; then
  echo "curl: (60) SSL certificate problem: unable to get local issuer certificate" >&2
  exit 60
fi
if [[ -z "$hdr" || -z "$body" || -z "$asked" ]]; then
  echo "stub curl: want -D, --data-binary @file and --http2 or --http1.1" >&2
  exit 2
fi
delay="$(awk -v ms="${STUB_DELAY_MS:-20}" 'BEGIN { printf "%.3f", ms / 1000 }')"
pause="$(awk -v ms="${STUB_DELAY_MS:-20}" 'BEGIN { printf "%.3f", 5 * ms / 1000 }')"
eol=$'\n'
if [[ "$mode" == crlf ]]; then eol=$'\r\n'; fi

answer="$asked" code=200 reason=OK
case "$mode" in
  downgrade) answer=1.1 ;;
  status401) code=401 reason=Unauthorized ;;
esac
{
  if [[ "$mode" == interim ]]; then printf 'HTTP/%s 100 Continue\r\n\r\n' "$answer"; fi
  if [[ "$answer" == 2 ]]; then printf 'HTTP/2 %s\r\n' "$code"; else printf 'HTTP/1.1 %s %s\r\n' "$code" "$reason"; fi
  if [[ "$code" == 200 ]]; then
    printf 'content-type: text/event-stream\r\n'
  else
    printf 'content-type: application/json\r\n'
  fi
  printf 'x-request-id: rid-%s\r\n\r\n' "$$"
} >"$hdr"
if [[ "$code" != 200 ]]; then
  printf '{"error":{"message":"invalid API key","type":"authentication_error"}}\n'
  exit 0
fi

words=()
while IFS= read -r w; do words+=("$w"); done < <(grep -o 'word[0-9][0-9]*' "$body")
if [[ "$mode" == short ]]; then unset 'words[${#words[@]}-1]'; fi

ev() { printf 'data: %s%s%s' "$1" "$eol" "$eol"; }
role() { ev '{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}'; }
word() { ev "{\"choices\":[{\"index\":0,\"delta\":{\"content\":\"$1 \"}}]}"; }
tail_events() {
  ev '{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}'
  ev '{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}'
  if [[ "$mode" != nodone ]]; then ev '[DONE]'; fi
}

case "$mode" in
  buffered)
    # One write: the reader sees every chunk at once.
    printf '%s\n\n' "$(role; for w in "${words[@]}"; do word "$w"; done; tail_events)" ;;
  bursts)
    role
    i=0 burst=""
    for w in "${words[@]}"; do
      burst="$burst$(word "$w")$eol$eol"
      i=$((i + 1))
      if ((i % 5 == 0)); then
        printf '%s' "$burst"
        burst=""
        if ((i < ${#words[@]})); then sleep "$pause"; fi
      fi
    done
    printf '%s' "$burst"
    tail_events ;;
  spaced | downgrade | nodone | short | interim | crlf)
    role
    i=0
    for w in "${words[@]}"; do
      if ((i > 0)); then sleep "$delay"; fi
      word "$w"
      i=$((i + 1))
    done
    tail_events ;;
  *) echo "stub curl: unknown STUB_CURL=$mode" >&2; exit 2 ;;
esac
SH

cat >"$work/bin/perl" <<'SH'
#!/bin/sh
echo "perl $*" >>"$STUB_DIR/calls"
stamp=no
for a in "$@"; do [ "$a" = "-ne" ] && stamp=yes; done
case "${STUB_PERL:-real}" in
  real) ;;
  broken)
    echo "Can't locate Time/HiRes.pm in @INC" >&2
    exit 1 ;;
  stampfail) if [ "$stamp" = yes ]; then cat >/dev/null; exit 2; fi ;;
  stampdie) if [ "$stamp" = yes ]; then exit 2; fi ;;
  quit0) if [ "$stamp" = yes ]; then exit 0; fi ;;
  *) echo "stub perl: unknown STUB_PERL=$STUB_PERL" >&2; exit 3 ;;
esac
exec "$REAL_PERL" "$@"
SH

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
# and dir. The defaults keep a stream short (12 words, 20ms apart); a case overrides them by
# naming them again (env takes the last value).
run() {
  local name="$1"
  shift
  dir="$work/case-$name"
  mkdir -p "$dir/tmp"
  rc=0
  env PATH="$work/bin:$PATH" STUB_DIR="$dir" PROMPT_WORDS=12 CHUNK_DELAY_MS=20 STUB_DELAY_MS=20 \
    "$@" "$script" >"$dir/output" 2>&1 || rc=$?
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
has_line() { grep -qE -- "$1" <<<"$out"; }
called() { grep -qF -- "$1" "$dir/calls" 2>/dev/null; }
not_called() { ! called "$1"; }
calls_of() { [[ "$(grep -c '^curl ' "$dir/calls" 2>/dev/null || true)" -eq "$1" ]]; }
not_grep() { [[ -f "$2" ]] && ! grep -q -- "$1" "$2"; }
cleaned() { [[ -z "$(ls -A "$dir/tmp")" ]]; }
rc_is() { [[ $rc -eq $1 ]]; }
rc_fail() { [[ $rc -ne 0 ]]; }
key_hidden() { lacks "$key" && not_called "$key"; }

finish() { # name
  if ((${#problems[@]} > 0)); then
    report "$1: $(IFS=';'; echo "${problems[*]}") (exit $rc)" "$out"
  else
    echo "ok    $1"
  fi
  problems=()
}

# 1-2. No usable key: refused before curl runs or the work directory exists.
for c in "unset" "empty GATEWAY_API_KEY="; do
  read -r -a args <<< "$c"
  run "${args[@]}" CA_CERT="$ca"
  check "want a failing exit" rc_fail
  check "output lacks 'set GATEWAY_API_KEY'" has "set GATEWAY_API_KEY"
  check "called curl" not_called "curl "
  check "called mktemp" not_called "mktemp "
  finish "refused: ${args[0]} key"
done

# 3-4. https without a readable CA: refused before curl or the work directory. Once with
#      CA_CERT unset (the default under $HOME, here an empty directory), once named.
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
  check "called mktemp" not_called "mktemp "
  finish "refused: https with a missing CA ($c path)"
done

# 5. Invalid numbers and HTTP versions: refused before curl or the work directory.
#    (An empty value means the default, so it is not in the list.)
for c in "PROMPT_WORDS=0" "PROMPT_WORDS=abc" "PROMPT_WORDS=-3" "PROMPT_WORDS=010" \
  "CHUNK_DELAY_MS=0" "CHUNK_DELAY_MS=1.5" "CHUNK_DELAY_MS=20ms" "MAX_TIME=0" "MAX_TIME=x" \
  "HTTP_VERSIONS=3" "HTTP_VERSIONS=2,1.1" "HTTP_VERSIONS=1.0" "HTTP_VERSIONS=http2"; do
  var="${c%%=*}"
  run "invalid-$var" GATEWAY_API_KEY="$key" CA_CERT="$ca" "$c"
  check "want exit 1" rc_is 1
  if [[ "$var" == HTTP_VERSIONS ]]; then
    check "output lacks 'HTTP_VERSIONS takes 2 and 1.1, got'" has "HTTP_VERSIONS takes 2 and 1.1, got"
  else
    check "output lacks '$var must be a positive integer, got '${c#*=}''" \
      has "$var must be a positive integer, got '${c#*=}'"
  fi
  check "called curl" not_called "curl "
  check "called mktemp" not_called "mktemp "
  finish "refused: $c"
  rm -rf "$dir"
done

# 6. Added: HTTP_VERSIONS with no version in it (only a space; an empty value means the
#    default) would run no request at all, so it must not report the streams as unbuffered.
run invalid-blank-versions GATEWAY_API_KEY="$key" CA_CERT="$ca" HTTP_VERSIONS=" "
check "want exit 1" rc_is 1
check "output lacks 'HTTP_VERSIONS names no version'" has "HTTP_VERSIONS names no version"
check "output has the ok line with no stream checked" lacks "ok    streams arrive unbuffered"
check "called curl" not_called "curl "
check "called mktemp" not_called "mktemp "
finish "refused: HTTP_VERSIONS with no version"

# 7. Chunks spaced at the delay over https (the default BASE_URL): one ok line per version,
#    both versions asked for, the key only in the curl config, the CA in it too.
run spaced GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=spaced
check "want exit 0" rc_is 0
# 12 content chunks: the role chunk ("content":"") and the finish/usage chunks do not count.
check "output lacks 'ok    HTTP/2: 12 chunks'" has "ok    HTTP/2: 12 chunks"
check "output lacks 'ok    HTTP/1.1: 12 chunks'" has "ok    HTTP/1.1: 12 chunks"
check "output lacks the final ok line" has "ok    streams arrive unbuffered"
check "output has a FAIL line" lacks "FAIL"
check "want 2 curl calls" calls_of 2
check "curl not called with --http2" called " --http2 "
check "curl not called with --http1.1" called " --http1.1 "
check "curl not called with -N (no buffering on curl's side)" called " -N "
check "curl not called with the default --max-time 90" called " --max-time 90 "
check "curl not sent to the default BASE_URL" called "https://k3s.orb.local/v1/chat/completions"
check "API key in curl arguments or output" key_hidden
check "curl config lacks the Authorization header" \
  grep -qxF "header = \"Authorization: Bearer $key\"" "$dir/curl.conf"
check "curl config lacks the cacert line" grep -qxF "cacert = \"$ca\"" "$dir/curl.conf"
check "curl config has other lines" [ "$(wc -l <"$dir/curl.conf" | tr -d ' ')" -eq 2 ]
check "work directory left behind" cleaned
finish "spaced chunks over https: both versions ok"

# 8. Every chunk at once (a proxy buffered the response): the spread check fails it.
run buffered GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=buffered PROMPT_WORDS=20
check "want exit 1" rc_is 1
check "output lacks 'FAIL  HTTP/2: 20 chunks'" has "FAIL  HTTP/2: 20 chunks"
check "output lacks 'FAIL  HTTP/1.1: 20 chunks'" has "FAIL  HTTP/1.1: 20 chunks"
check "output lacks the spread failure" has "(buffered?)"
check "output lacks the count of failed streams" has "FAIL: 2 of the streams look buffered or broken"
check "output has the final ok line" lacks "ok    streams arrive unbuffered"
check "work directory left behind" cleaned
finish "all chunks at once: spread failure"

# 9. Bursts of 5 chunks, 5 delays apart (a timed flush): the total spread is about right, but
#    most gaps are 0, so the median check fails it and the spread check does not.
run bursts GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=bursts PROMPT_WORDS=20
check "want exit 1" rc_is 1
check "output lacks 'FAIL  HTTP/2: 20 chunks'" has "FAIL  HTTP/2: 20 chunks"
check "output lacks 'FAIL  HTTP/1.1: 20 chunks'" has "FAIL  HTTP/1.1: 20 chunks"
check "output lacks the median failure" has "(flushed in bursts?)"
check "output has the spread failure" lacks "(buffered?)"
check "output has the final ok line" lacks "ok    streams arrive unbuffered"
check "work directory left behind" cleaned
finish "chunks in bursts: median gap failure"

# 10. Status 401: fails with the status line and the start of the body.
run status401 GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=status401
check "want exit 1" rc_is 1
check "output lacks the HTTP/2 status failure" has "FAIL  HTTP/2: status 'HTTP/2 401'"
check "output lacks the HTTP/1.1 status failure" has "FAIL  HTTP/1.1: status 'HTTP/1.1 401 Unauthorized'"
check "output lacks the body" has '"message":"invalid API key"'
check "output has the final ok line" lacks "ok    streams arrive unbuffered"
check "API key in curl arguments or output" key_hidden
check "work directory left behind" cleaned
finish "status 401"

# 11. HTTP/2 asked, HTTP/1.1 negotiated: that version fails, the HTTP/1.1 one still passes.
run downgrade GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=downgrade
check "want exit 1" rc_is 1
check "output lacks the version failure" has "FAIL  HTTP/2: the server answered with HTTP/1.1"
check "output lacks 'ok    HTTP/1.1'" has "ok    HTTP/1.1: 12 chunks"
check "output lacks the count of failed streams" has "FAIL: 1 of the streams look buffered or broken"
check "output has the final ok line" lacks "ok    streams arrive unbuffered"
check "work directory left behind" cleaned
finish "HTTP/2 asked, HTTP/1.1 negotiated"

# 12. No data: [DONE] at the end.
run nodone GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=nodone
check "want exit 1" rc_is 1
check "output lacks the [DONE] failure for HTTP/2" has "FAIL  HTTP/2: 12 chunks"
check "output lacks the [DONE] reason" has "stream ended without [DONE]"
check "output has a spread or median failure" lacks "(buffered?)"
check "output has a median failure" lacks "(flushed in bursts?)"
check "output has the final ok line" lacks "ok    streams arrive unbuffered"
check "work directory left behind" cleaned
finish "stream ends without [DONE]"

# 13. One content chunk fewer than the prompt has words. With the role chunk counted the total
#     would be right, so this also checks that "content":"" is not a content chunk.
run short GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=short
check "want exit 1" rc_is 1
check "output lacks the count failure for HTTP/2" has "FAIL  HTTP/2: 11 chunks"
check "output lacks the count reason" has "11 content chunks, want at least 12"
check "output has a spread failure" lacks "(buffered?)"
check "output has the final ok line" lacks "ok    streams arrive unbuffered"
check "work directory left behind" cleaned
finish "too few content chunks"

# 14. curl fails (exit 60): fails with curl's exit code and error.
run curl-fails GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=fail
check "want exit 1" rc_is 1
check "output lacks the HTTP/2 curl failure" \
  has "FAIL  HTTP/2: curl exit 60: curl: (60) SSL certificate problem: unable to get local issuer certificate"
check "output lacks the HTTP/1.1 curl failure" has "FAIL  HTTP/1.1: curl exit 60:"
check "curl failure reported as perl's" lacks "timestamping perl"
check "output has the final ok line" lacks "ok    streams arrive unbuffered"
check "API key in curl arguments or output" key_hidden
check "work directory left behind" cleaned
finish "curl fails"

# 15. An http BASE_URL: only HTTP/1.1 (no h2c), no CA check (CA_CERT names a missing file) and
#     no cacert line.
run http GATEWAY_API_KEY="$key" BASE_URL=http://gw.example.test CA_CERT="$work/missing/k3s-ca.crt"
check "want exit 0" rc_is 0
check "output has the CA error" lacks "is not readable"
check "output lacks 'ok    HTTP/1.1'" has "ok    HTTP/1.1: 12 chunks"
check "output mentions HTTP/2" lacks "HTTP/2"
check "want 1 curl call" calls_of 1
check "curl called with --http2" not_called "--http2"
check "curl not called with --http1.1" called " --http1.1 "
check "curl not sent to BASE_URL" called "http://gw.example.test/v1/chat/completions"
check "curl config has a cacert line" not_grep "cacert" "$dir/curl.conf"
check "curl config lacks the Authorization header" \
  grep -qxF "header = \"Authorization: Bearer $key\"" "$dir/curl.conf"
check "API key in curl arguments or output" key_hidden
check "work directory left behind" cleaned
finish "http BASE_URL: HTTP/1.1 only, no CA check, no cacert line"

# 16. Added: HTTP_VERSIONS=2 over https checks only that version.
run only-h2 GATEWAY_API_KEY="$key" CA_CERT="$ca" HTTP_VERSIONS=2
check "want exit 0" rc_is 0
check "output lacks 'ok    HTTP/2'" has "ok    HTTP/2: 12 chunks"
check "output mentions HTTP/1.1" lacks "HTTP/1.1"
check "want 1 curl call" calls_of 1
check "curl called with --http1.1" not_called "--http1.1"
check "work directory left behind" cleaned
finish "HTTP_VERSIONS=2: HTTP/2 only"

# 17. Added: an interim "100 Continue" before the final status: the final one is checked.
run interim-100 GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_CURL=interim
check "want exit 0" rc_is 0
check "output lacks 'ok    HTTP/2'" has "ok    HTTP/2: 12 chunks"
check "output lacks 'ok    HTTP/1.1'" has "ok    HTTP/1.1: 12 chunks"
check "work directory left behind" cleaned
finish "interim 100 Continue before the final status"

# 18. Added: \r\n line ends in the stream: [DONE] and the chunks are still recognised.
run crlf GATEWAY_API_KEY="$key" BASE_URL=http://gw.example.test STUB_CURL=crlf
check "want exit 0" rc_is 0
check "output lacks 'ok    HTTP/1.1'" has "ok    HTTP/1.1: 12 chunks"
check "work directory left behind" cleaned
finish "CRLF line ends"

# 19. Added: the smallest prompts. Two words give one gap to time: a healthy stream passes. One
#     word gives none, so it is refused before curl or the work directory.
run words-2 GATEWAY_API_KEY="$key" BASE_URL=http://gw.example.test PROMPT_WORDS=2
check "want exit 0" rc_is 0
check "output lacks 'ok    HTTP/1.1: 2 chunks'" has "ok    HTTP/1.1: 2 chunks"
check "work directory left behind" cleaned
finish "PROMPT_WORDS=2 on a healthy stream"

run words-1 GATEWAY_API_KEY="$key" BASE_URL=http://gw.example.test PROMPT_WORDS=1
check "want exit 1" rc_is 1
check "output lacks 'PROMPT_WORDS must be at least 2'" has "PROMPT_WORDS must be at least 2"
check "called curl" not_called "curl "
check "called mktemp" not_called "mktemp "
finish "refused: PROMPT_WORDS=1"

# 20. perl without Time::HiRes (every perl call fails): refused before curl or the work
#     directory, with the reason.
run perl-broken GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_PERL=broken
check "want exit 1" rc_is 1
check "output lacks the perl requirement" has "perl with Time::HiRes is required to time the chunks"
check "perl's own error shown" lacks "Can't locate"
check "perl not probed" called "perl -MTime::HiRes -e 1"
check "called curl" not_called "curl "
check "called mktemp" not_called "mktemp "
finish "refused: perl without Time::HiRes"

# 21. Added: the variable checks come first: a bad PROMPT_WORDS is reported as such even when
#     perl is broken too.
run perl-broken-bad-var GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_PERL=broken PROMPT_WORDS=abc
check "want exit 1" rc_is 1
check "output lacks the PROMPT_WORDS error" has "PROMPT_WORDS must be a positive integer, got 'abc'"
check "output has the perl error" lacks "perl with Time::HiRes"
check "called curl" not_called "curl "
finish "refused: a bad variable is reported before a broken perl"

# 22-23. The probe passes but the stamping perl fails: reported as perl's failure, not curl's,
#        for each version. Once after reading the whole stream (curl exits 0), once at once
#        (added: curl then writes into a closed pipe and fails too, which must not hide it).
for c in stampfail stampdie; do
  run "perl-$c" GATEWAY_API_KEY="$key" CA_CERT="$ca" STUB_PERL="$c"
  check "want exit 1" rc_is 1
  check "output lacks the HTTP/2 perl failure" has "FAIL  HTTP/2: the timestamping perl exited 2"
  check "output lacks the HTTP/1.1 perl failure" has "FAIL  HTTP/1.1: the timestamping perl exited 2"
  check "output has a curl failure" lacks "curl exit"
  check "output lacks the count of failed streams" has "FAIL: 2 of the streams look buffered or broken"
  check "output has the final ok line" lacks "ok    streams arrive unbuffered"
  check "want 2 curl calls" calls_of 2
  check "work directory left behind" cleaned
  finish "stamping perl fails ($c)"
done

# 24. Added: the stamping perl exits 0 at once without reading. curl, cut off, fails writing
#     into the closed pipe (its later chunks come 20ms apart, after perl is gone), so the stream
#     fails as curl's, not as perl's, never as ok, and with a recorded exit code.
run perl-quit0 GATEWAY_API_KEY="$key" BASE_URL=http://gw.example.test STUB_PERL=quit0
check "want exit 1" rc_is 1
check "output lacks a curl failure with its code" has_line '^FAIL  HTTP/1\.1: curl exit [1-9][0-9]*:'
check "output blames perl" lacks "timestamping perl"
check "output says the exit code was not recorded" lacks "was not recorded"
check "output has an ok line" lacks "ok    "
check "work directory left behind" cleaned
finish "stamping perl stops reading early: curl's failure"

if ((failures > 0)); then
  echo "$failures failed"
  exit 1
fi
echo "all passed"
