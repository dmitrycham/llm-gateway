#!/usr/bin/env bash
# Smoke test of the local Compose stack: migrations applied, every service healthy,
# health endpoints answer, and (with LLM_PROVIDER=mock) ai-service takes an upload, the worker
# indexes it through the gateway, ai-service answers a question about it, go-api serves the
# widget page and answers a question in a guest session, an administrator logs in, uploads a
# document and logs out, the internal chat route answers, and an API key has a request quota and
# can be revoked.
# With SMOKE_CLAUDE=mock, the claude alias answers through the Claude adapter and the mock
# Claude API (compose profile mock-claude).
# Run after `docker compose up --build -d`.
#
# Env: SMOKE_TIMEOUT_S (180); SMOKE_CLAUDE (mock, or empty to skip the claude step). The
# go-api address comes from `docker compose port`, so a GO_API_HOST_PORT override in .env is
# picked up.
set -euo pipefail

cd "$(dirname "$0")/.."

TIMEOUT_S="${SMOKE_TIMEOUT_S:-180}"
SERVICES=(postgres redis gateway ai-service ai-worker go-api)
deadline=$((SECONDS + TIMEOUT_S))

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

ok() {
  echo "ok    $*"
}

# Prints "<state>|<health>|<exit code>" of a service's container, empty if it has none.
status() {
  docker compose ps --all --format '{{.State}}|{{.Health}}|{{.ExitCode}}' "$1" 2>/dev/null || true
}

expect() { # name, body, expected substring
  [[ "$2" == *"$3"* ]] || fail "$1: response lacks $3: $2"
  ok "$1"
}

# Runs the SQL on stdin as the superuser, whom RLS does not bind. Prints the rows alone, columns
# separated by "|". The arguments go to psql.
# Single quotes on purpose: $POSTGRES_* and $@ expand inside the container, not here.
# shellcheck disable=SC2016
psql_admin() {
  docker compose exec -T postgres \
    sh -c 'exec psql -v ON_ERROR_STOP=1 -qAt -U "$POSTGRES_USER" -d "$POSTGRES_DB" "$@"' psql "$@"
}

headers=""
# The claude step's Authorization header, in a file so the key is in no command line.
auth_header=""
# The same for the key of the quota step (10).
quota_auth=""
# Set once the indexing step (5) has something to clean up.
workspace_id=""
# What the indexing step uploaded; the question steps (6 and 7) expect citations of it.
smoke_document=""
smoke_version=""
# The new guest session of the widget step (7) and its Authorization header, in files, so the
# session token is in no command line and no output.
widget_session=""
widget_auth=""
# The directory of the admin step (8). The password, the cookie and the CSRF token are in files
# there, so they are in no command line and no output.
admin_dir=""
# The workspace of the internal chat step (9); the claude step (11) reads its usage rows.
chat_workspace=""

# Runs on every exit and keeps the exit code. The gateway's usage rows stay: audit events
# reference them. The rows of app.audit_log stay too: nobody can delete them.
cleanup() {
  [[ -z "$headers" ]] || rm -f "$headers"
  [[ -z "$auth_header" ]] || rm -f "$auth_header"
  [[ -z "$quota_auth" ]] || rm -f "$quota_auth"
  [[ -z "$widget_session" ]] || rm -f "$widget_session"
  [[ -z "$widget_auth" ]] || rm -f "$widget_auth"
  [[ -z "$admin_dir" ]] || rm -rf "$admin_dir"
  # Also the guard of the rm below: an empty id would delete the files of every workspace.
  [[ -n "$workspace_id" ]] || return 0
  docker compose exec -T ai-service rm -rf "/data/documents/workspaces/${workspace_id:?}" ||
    echo "could not delete the files of workspace $workspace_id in ai-service" >&2
  psql_admin -v workspace="$workspace_id" <<'SQL' ||
BEGIN;
DELETE FROM ai.ingestion_jobs WHERE workspace_id = :'workspace';
UPDATE ai.documents SET active_version_id = NULL WHERE workspace_id = :'workspace';
DELETE FROM ai.chunk_embeddings WHERE workspace_id = :'workspace';
DELETE FROM ai.chunks WHERE workspace_id = :'workspace';
DELETE FROM ai.document_versions WHERE workspace_id = :'workspace';
DELETE FROM ai.documents WHERE workspace_id = :'workspace';
COMMIT;
SQL
    echo "could not delete the ai.* rows of workspace $workspace_id" >&2
  # The messages go with their guest session, and the memberships and sessions of an administrator
  # with the user (ON DELETE CASCADE).
  psql_admin -v workspace="$workspace_id" <<'SQL' ||
BEGIN;
DELETE FROM app.visitor_sessions WHERE workspace_id = :'workspace';
DELETE FROM app.sites WHERE workspace_id = :'workspace';
DELETE FROM app.users
WHERE id IN (SELECT user_id FROM app.workspace_members WHERE workspace_id = :'workspace');
DELETE FROM app.workspaces WHERE id = :'workspace';
COMMIT;
SQL
    echo "could not delete the app.* rows of workspace $workspace_id" >&2
}
trap cleanup EXIT

# 1. migrate is a one-shot service: wait for it to exit, then check the exit code.
while :; do
  IFS='|' read -r state _ code <<<"$(status migrate)"
  if [[ "$state" == exited ]]; then
    [[ "$code" == 0 ]] || fail "migrate exited with code $code (docker compose logs migrate)"
    ok "migrate exited 0"
    break
  fi
  ((SECONDS < deadline)) || fail "migrate is '${state:-missing}' after ${TIMEOUT_S}s"
  sleep 2
done

# 2. Every long-running service reports healthy. An exited container fails at once.
for svc in "${SERVICES[@]}"; do
  while :; do
    IFS='|' read -r state health _ <<<"$(status "$svc")"
    if [[ "$health" == healthy ]]; then
      ok "$svc healthy"
      break
    fi
    [[ "$state" != exited && "$state" != dead ]] ||
      fail "$svc is $state (docker compose logs $svc)"
    ((SECONDS < deadline)) ||
      fail "$svc is '${state:-missing}/${health:-no health}' after ${TIMEOUT_S}s"
    sleep 2
  done
done

# 3. Health endpoints. go-api is published; gateway and ai-service are internal, so the
#    requests run inside their containers.
go_api_addr="$(docker compose port go-api 8090)" ||
  fail "go-api: could not resolve the published port"
GO_API_URL="http://$go_api_addr"
headers="$(mktemp)"
body="$(curl -fsS --max-time 5 -D "$headers" "$GO_API_URL/health/live")" ||
  fail "go-api: GET $GO_API_URL/health/live failed"
expect "go-api /health/live" "$body" '"status":"ok"'
grep -qi '^x-request-id: ' "$headers" || fail "go-api: no X-Request-ID header"
ok "go-api X-Request-ID"

body="$(docker compose exec -T gateway \
  wget -q -O - http://127.0.0.1:8081/internal/health/ready)" ||
  fail "gateway: /internal/health/ready failed"
expect "gateway /internal/health/ready" "$body" '"status":"ready"'

# The public listener rejects a request without an API key (ADR-013 error body).
gateway_addr="$(docker compose port gateway 8080)" ||
  fail "gateway: could not resolve the published port"
status_code="$(curl -sS --max-time 5 -o /dev/null -D "$headers" -w '%{http_code}' \
  -X POST -H 'Content-Type: application/json' -d '{}' \
  "http://$gateway_addr/v1/chat/completions")" ||
  fail "gateway: POST /v1/chat/completions failed"
[[ "$status_code" == 401 ]] || fail "gateway: want 401 without an API key, got $status_code"
grep -qi '^x-request-id: ' "$headers" || fail "gateway: no X-Request-ID header on the 401"
ok "gateway public listener: 401 without an API key"

# The 401 above is counted in the gateway metrics, served on the internal listener only
# (ADR-011).
body="$(docker compose exec -T gateway wget -q -O - http://127.0.0.1:8081/metrics)" ||
  fail "gateway: GET :8081/metrics failed"
grep -q '^gateway_http_requests_total{.*status="401"' <<<"$body" ||
  fail "gateway: no gateway_http_requests_total sample with status=\"401\" on /metrics"
ok "gateway /metrics: the 401 is counted"

# Passes when the /metrics text has a sample with both labels, in any order.
has_sample() { # /metrics text, metric, route, status
  grep "^$2{" <<<"$1" | grep -F "route=\"$3\"" | grep -F "status=\"$4\"" >/dev/null
}

# go-api serves /metrics on its internal listener only, so the public one answers 404. That
# 404 is counted.
status_code="$(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' "$GO_API_URL/metrics")" ||
  fail "go-api: GET $GO_API_URL/metrics failed"
[[ "$status_code" == 404 ]] ||
  fail "go-api: want 404 for /metrics on the public listener, got $status_code"
body="$(docker compose exec -T go-api wget -q -O - http://127.0.0.1:8092/metrics)" ||
  fail "go-api: GET :8092/metrics failed"
has_sample "$body" go_api_http_requests_total unmatched 404 ||
  fail "go-api: no go_api_http_requests_total sample with route=\"unmatched\" and status=\"404\" on /metrics"
ok "go-api /metrics: internal only, and the 404 is counted"

# ai-service: a call without a token is 401, and it is counted with the full path of its route.
# The image has no wget.
status_code="$(docker compose exec -T ai-service python -c '
import urllib.error, urllib.request

url = "http://127.0.0.1:8000/internal/v1/chat/generate"
try:
    print(urllib.request.urlopen(url, data=b"{}", timeout=5).status)
except urllib.error.HTTPError as error:
    print(error.code)
')" || fail "ai-service: POST /internal/v1/chat/generate failed"
[[ "$status_code" == 401 ]] || fail "ai-service: want 401 without a token, got $status_code"
body="$(docker compose exec -T ai-service python -c \
  "import urllib.request; print(urllib.request.urlopen('http://127.0.0.1:8000/metrics', timeout=5).read().decode())")" ||
  fail "ai-service: GET :8000/metrics failed"
has_sample "$body" ai_service_http_requests_total "POST /internal/v1/chat/generate" 401 ||
  fail "ai-service: no ai_service_http_requests_total sample for the 401 of chat/generate on /metrics"
ok "ai-service /metrics: the 401 is counted"

body="$(docker compose exec -T ai-service python -c \
  "import urllib.request; print(urllib.request.urlopen('http://127.0.0.1:8000/internal/health/ready', timeout=2).read().decode())")" ||
  fail "ai-service: /internal/health/ready failed"
expect "ai-service /internal/health/ready" "$body" '"status":"ready"'
# Redis is optional for readiness (spec §9.3) but part of this stack, so it must be up.
expect "ai-service redis check" "$body" '"degraded":false'

# 4. Schemas exist and no migration is left dirty.
# Single quotes on purpose: $POSTGRES_* expand inside the container, not here.
# shellcheck disable=SC2016
schemas="$(docker compose exec -T postgres \
  sh -c 'psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At' <<'SQL'
SELECT string_agg(nspname, ',' ORDER BY nspname) FROM pg_namespace
WHERE nspname IN ('app', 'ai', 'gateway');
SELECT count(*) FROM (
  SELECT dirty FROM public.schema_migrations_app
  UNION ALL SELECT dirty FROM public.schema_migrations_ai
  UNION ALL SELECT dirty FROM public.schema_migrations_gateway
) v WHERE dirty;
SQL
)" || fail "postgres: schema query failed"
[[ "$schemas" == $'ai,app,gateway\n0' ]] ||
  fail "postgres: want schemas ai,app,gateway and 0 dirty migrations, got: $schemas"
ok "postgres schemas ai, app, gateway; no dirty migrations"

# Prints a new "<trace id> <request id>".
new_trace_context() {
  docker compose exec -T ai-service python -c \
    'import secrets, uuid; print(secrets.token_hex(16), uuid.uuid4())'
}

# Uploads the smoke document to ai-service, in the given trace, and prints
# "<document id> <version id> <job id> <deduplicated>". The request runs inside the ai-service
# container, which has the token in its environment, so the token is in no command line and no
# output.
upload_document() { # workspace id, trace id, request id
  docker compose exec -T ai-service python -c '
import os, secrets, sys

import httpx

workspace_id, trace_id, request_id = sys.argv[1:]
# About 1200 estimated tokens, so more than one chunk of at most 500.
lines = ["Paragraph %d of the smoke test document, long enough for several chunks." % n for n in range(66)]
text = "# Smoke test\n\n" + "\n\n".join(lines) + "\n"
response = httpx.post(
    "http://127.0.0.1:8000/internal/v1/workspaces/%s/documents" % workspace_id,
    headers={
        "Authorization": "Bearer " + os.environ["AI_SERVICE_INTERNAL_API_TOKEN"],
        "X-Request-ID": request_id,
        "X-Request-Deadline-Ms": "10000",
        "traceparent": "00-%s-%s-01" % (trace_id, secrets.token_hex(8)),
    },
    data={"title": "Smoke test"},
    files={"file": ("smoke.md", text.encode(), "text/markdown")},
    timeout=15,
)
if response.status_code != 202:
    sys.exit("status %d: %s" % (response.status_code, response.text))
body = response.json()
print(body["document_id"], body["version_id"], body["job_id"], body["deduplicated"])
' "$1" "$2" "$3"
}

# Waits until ai-worker has completed the indexing job.
wait_for_job() { # step name, job id
  local error_code row state step_deadline

  step_deadline=$((SECONDS + TIMEOUT_S))
  while :; do
    row="$(psql_admin -v job="$2" \
      <<<"SELECT status, coalesce(error_code, '') FROM ai.ingestion_jobs WHERE id = :'job';")" ||
      fail "$1: could not read the job"
    IFS='|' read -r state error_code <<<"$row"
    case "$state" in
    completed) break ;;
    failed | dead)
      fail "$1: the job is $state with error_code $error_code (docker compose logs ai-worker)"
      ;;
    esac
    ((SECONDS < step_deadline)) ||
      fail "$1: the job is '${state:-missing}' (error_code '$error_code') after ${TIMEOUT_S}s"
    sleep 1
  done
}

# 5. ai-service takes an upload, and the worker indexes it: file -> chunks -> embeddings from
#    the gateway -> active version. The upload's trace ID and request ID reach the job row and
#    the worker's log (ADR-011). Only with the mock provider: Ollama may not run or may not
#    have the model.
index_document() {
  local uploaded repeated version_id job_id deduplicated row state active chunks
  local embedded usage step_deadline context trace_id request_id started worker_log

  # From here on, cleanup deletes the files and the rows.
  workspace_id="$(docker compose exec -T ai-service python -c 'import uuid; print(uuid.uuid4())')" ||
    fail "indexing: could not create a workspace id"

  context="$(new_trace_context)" || fail "indexing: could not create a trace id"
  read -r trace_id request_id <<<"$context"
  uploaded="$(upload_document "$workspace_id" "$trace_id" "$request_id")" ||
    fail "indexing: the upload failed (docker compose logs ai-service)"
  read -r smoke_document version_id job_id deduplicated <<<"$uploaded"
  smoke_version="$version_id"
  [[ "$deduplicated" == False ]] ||
    fail "indexing: want a new document from the first upload, got '$uploaded'"
  ok "ai-service accepted an upload"
  wait_for_job indexing "$job_id"

  # embedded: the chunks with exactly one embedding, of 768 dimensions.
  row="$(
    psql_admin -v version="$version_id" <<'SQL'
SELECT v.state, d.active_version_id IS NOT DISTINCT FROM v.id,
       (SELECT count(*) FROM ai.chunks c WHERE c.version_id = v.id),
       (SELECT count(*) FROM ai.chunks c
        WHERE c.version_id = v.id
          AND (SELECT array_agg(public.vector_dims(e.embedding))
               FROM ai.chunk_embeddings e WHERE e.chunk_id = c.id) = ARRAY[768])
FROM ai.document_versions v
JOIN ai.documents d ON d.id = v.document_id
WHERE v.id = :'version';
SQL
  )" || fail "indexing: could not read the version"
  IFS='|' read -r state active chunks embedded <<<"$row"
  [[ "$state" == indexed && "$active" == t ]] ||
    fail "indexing: want an indexed and active version, got state '$state', active '$active'"
  ((chunks >= 2)) || fail "indexing: want at least 2 chunks, got $chunks"
  [[ "$embedded" == "$chunks" ]] ||
    fail "indexing: $embedded of $chunks chunks have exactly one embedding of 768 dimensions"
  ok "ai-worker indexed a document: $chunks chunks, each with an embedding"

  row="$(psql_admin -v job="$job_id" \
    <<<"SELECT request_id, traceparent FROM ai.ingestion_jobs WHERE id = :'job';")" ||
    fail "indexing: could not read the trace context of the job"
  [[ "$row" == "$request_id|00-$trace_id-"* ]] ||
    fail "indexing: want request $request_id and trace $trace_id in the job row, got '$row'"
  # Into a variable first: with pipefail, grep -q could end docker compose with SIGPIPE.
  worker_log="$(docker compose logs --no-log-prefix ai-worker)" ||
    fail "indexing: could not read the log of ai-worker"
  started="job $job_id: started: request $request_id, trace $trace_id,"
  grep -qF "$started" <<<"$worker_log" ||
    fail "indexing: the log of ai-worker has no line with '$started'"
  ok "ai-worker continued the trace and the request ID of the upload"

  # The same content again, in another trace: the same three ids, and nothing new to index.
  context="$(new_trace_context)" || fail "indexing: could not create a trace id"
  read -r trace_id request_id <<<"$context"
  repeated="$(upload_document "$workspace_id" "$trace_id" "$request_id")" ||
    fail "indexing: the repeated upload failed (docker compose logs ai-service)"
  [[ "$repeated" == "${uploaded% *} True" ]] ||
    fail "indexing: want '${uploaded% *} True' from the repeated upload, got '$repeated'"
  ok "ai-service deduplicated the repeated upload"

  # The gateway writes the usage row after its answer, so the job can be done before it.
  step_deadline=$((SECONDS + 15))
  while :; do
    usage="$(
      psql_admin -v workspace="$workspace_id" <<'SQL'
SELECT count(*) FROM gateway.llm_usage_events
WHERE workspace_id = :'workspace' AND operation = 'embed_document' AND outcome = 'success';
SQL
    )" || fail "indexing: could not read gateway.llm_usage_events"
    ((usage == 0)) || break
    ((SECONDS < step_deadline)) ||
      fail "indexing: no embed_document row in gateway.llm_usage_events"
    sleep 1
  done
  ok "gateway recorded the embed_document calls"
}

# 6. ai-service answers a question about the document of step 5: search, model call through the
#    gateway, citations. The same request again gets the stored answer, without a model call. Only
#    with the mock provider, as above: the mock repeats the prompt, so its answer cites [S1].
answer_question() {
  local recorded site step_deadline

  site="$(docker compose exec -T ai-service python -c 'import uuid; print(uuid.uuid4())')" ||
    fail "question: could not create a site id"

  # From inside the container, as the upload: the token is in no command line and no output.
  docker compose exec -T ai-service python -c '
import os, sys, uuid

import httpx

workspace_id, site_id, document_id, version_id = sys.argv[1:]
headers = {
    "Authorization": "Bearer " + os.environ["AI_SERVICE_INTERNAL_API_TOKEN"],
    "X-Request-Deadline-Ms": "20000",
    "X-Idempotency-Key-Hash": os.urandom(32).hex(),
    "X-Idempotency-Request-Hash": os.urandom(32).hex(),
}
body = {
    "workspace_id": workspace_id,
    "site_id": site_id,
    "session_id": str(uuid.uuid4()),
    "message": "What is in the smoke test document?",
    "history": [],
}


def ask(name, replayed):
    response = httpx.post(
        "http://127.0.0.1:8000/internal/v1/chat/generate",
        headers={**headers, "X-Request-ID": str(uuid.uuid4())},
        json=body,
        timeout=25,
    )
    if response.status_code != 200:
        sys.exit("%s: status %d: %s" % (name, response.status_code, response.text))
    answer = response.json()
    if answer["grounding"] != "cited" or answer["replayed"] is not replayed:
        sys.exit("%s: want grounding cited and replayed %s, got %s" % (name, replayed, answer))
    return answer


first = ask("question", False)
want = {
    "label": "S1",
    "document_id": document_id,
    "version_id": version_id,
    "title_at_generation": "Smoke test",
}
got = {field: first["citations"][0][field] for field in want}
if got != want:
    sys.exit("question: want the first citation %s, got %s" % (want, got))

second = ask("repeated question", True)
for field in ("answer", "citations"):
    if second[field] != first[field]:
        sys.exit("repeated question: want the same %s: %s, got %s" % (field, first, second))
if second["usage"]["request"] != {"input_tokens": 0, "output_tokens": 0}:
    sys.exit("repeated question: want no request usage, got %s" % second["usage"])
' "$workspace_id" "$site" "$smoke_document" "$smoke_version" ||
    fail "question: ai-service gave no cited answer (docker compose logs ai-service gateway)"
  ok "ai-service answered a question with a citation of the uploaded document"
  ok "ai-service replayed the answer of the repeated question"

  # One row per operation also proves that the repeated question made no model call. The gateway
  # writes the embed_query row after its answer.
  step_deadline=$((SECONDS + 15))
  while :; do
    recorded="$(
      psql_admin -v workspace="$workspace_id" -v site="$site" <<'SQL'
SELECT count(*) FILTER (WHERE operation = 'generate'),
       count(*) FILTER (WHERE operation = 'generate' AND site_id = :'site'),
       count(*) FILTER (WHERE operation = 'embed_query')
FROM gateway.llm_usage_events
WHERE workspace_id = :'workspace' AND outcome = 'success';
SQL
    )" || fail "question: could not read gateway.llm_usage_events"
    [[ "$recorded" != '1|1|1' ]] || break
    ((SECONDS < step_deadline)) ||
      fail "question: want the usage rows 1|1|1 (generate|generate with the site|embed_query), got '$recorded'"
    sleep 1
  done
  ok "gateway recorded one embed_query and one generate call for the question"
}

# Sends a request to go-api and prints the body, then the status on its own line. The arguments
# go to curl.
go_api() {
  curl -sS --max-time 70 -w '\n%{http_code}' "$@"
}

# 7. The widget path: go-api serves the page of a site of the workspace of step 5, creates a
#    guest session on the site, and answers a question in it through ai-service. The same request
#    again gets the stored answer. At the end, too many new sessions are refused. Only with the
#    mock provider, as above.
widget_question() {
  local question='{"message":"What is in the smoke test document?"}'
  local first history key messages page_status recorded second session_id site site_key
  local source_pattern step_deadline url

  site_key="smoke-$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
  site="$(
    psql_admin -v workspace="$workspace_id" -v site_key="$site_key" <<'SQL'
INSERT INTO app.workspaces (id, name) VALUES (:'workspace', 'Smoke test');
INSERT INTO app.sites (id, workspace_id, site_key, allowed_origins)
VALUES (uuidv7(), :'workspace', :'site_key', '{https://smoke.example.org}') RETURNING id;
SQL
  )" || fail "widget: could not create a site"

  page_status="$(curl -sS --max-time 10 -o /dev/null -D "$headers" -w '%{http_code}' \
    "$GO_API_URL/embed/$site_key")" ||
    fail "widget: GET /embed/$site_key failed"
  [[ "$page_status" == 200 ]] ||
    fail "widget: want 200 for the page, got $page_status (docker compose logs go-api)"
  grep -qi '^content-type: text/html' "$headers" ||
    fail "widget: want text/html for the page, got $(<"$headers")"
  # The origin ends the header, so no other one is allowed. [[:space:]] is the CR of the line.
  grep -qi '^content-security-policy: .*frame-ancestors https://smoke\.example\.org[[:space:]]*$' \
    "$headers" ||
    fail "widget: want frame-ancestors https://smoke.example.org for the page, got $(<"$headers")"
  ok "go-api served the widget page for the allowed origin of the site"

  widget_session="$(mktemp)"
  widget_auth="$(mktemp)"
  curl -fsS --max-time 10 -o "$widget_session" -X POST \
    "$GO_API_URL/api/v1/sites/$site_key/sessions" ||
    fail "widget: could not create a session (docker compose logs go-api)"
  sed -n 's/.*"session_token":"\([A-Za-z0-9_-]*\)".*/Authorization: Bearer \1/p' \
    "$widget_session" >"$widget_auth"
  session_id="$(sed -n 's/.*"session_id":"\([0-9a-f-]*\)".*/\1/p' "$widget_session")"
  [[ -s "$widget_auth" && -n "$session_id" ]] ||
    fail "widget: the new session has no session_token or no session_id"
  ok "go-api created a guest session"

  url="$GO_API_URL/api/v1/sessions/$session_id/messages"
  history="$(go_api "$url")" || fail "widget: GET messages without a token failed"
  [[ "$history" == *$'\n401' ]] || fail "widget: want 401 without a session token, got $history"
  ok "go-api: 401 without a session token"

  key="$(docker compose exec -T ai-service python -c 'import uuid; print(uuid.uuid4())')" ||
    fail "widget: could not create an idempotency key"
  first="$(go_api -H @"$widget_auth" -H "Idempotency-Key: $key" \
    -H 'Content-Type: application/json' -d "$question" "$url")" ||
    fail "widget: POST messages failed"
  [[ "$first" == *$'\n200' ]] ||
    fail "widget: want 200 for a question, got $first (docker compose logs go-api ai-service)"
  [[ "$first" == *'"status":"completed"'* && "$first" == *'"grounding":"cited"'* ]] ||
    fail "widget: want a completed answer with grounding cited, got $first"
  # The first source of the list.
  source_pattern="\"sources\":\[\{\"label\":\"S[0-9]+\",\"document_id\":\"$smoke_document\",\"chunk_id\":\"[0-9a-f-]+\",\"title\":\"Smoke test\""
  [[ "$first" =~ $source_pattern ]] ||
    fail "widget: want the document $smoke_document as the first source, got $first"
  ok "go-api answered a question with the uploaded document as its source"

  # The whole body is the same, so also the message_id, the answer and the sources.
  second="$(go_api -H @"$widget_auth" -H "Idempotency-Key: $key" \
    -H 'Content-Type: application/json' -d "$question" "$url")" ||
    fail "widget: the repeated POST messages failed"
  [[ "$second" == "$first" ]] ||
    fail "widget: want the same answer for the same key: $first, got $second"
  ok "go-api replayed the answer of the repeated question"

  history="$(go_api -H @"$widget_auth" "$url")" || fail "widget: GET messages failed"
  [[ "$history" == *$'\n200' ]] || fail "widget: want 200 for the history, got $history"
  messages="$(grep -o '"message_id":' <<<"$history" | wc -l | tr -d ' ')" ||
    fail "widget: the history has no messages: $history"
  [[ "$messages" == 2 && "$history" == *'"role":"user"'*'"role":"assistant"'* ]] ||
    fail "widget: want the question and then the answer in the history, got $history"
  ok "go-api listed the question and its answer"

  # Exactly one row also proves that the repeated question made no model call. The gateway
  # writes the row after its answer.
  step_deadline=$((SECONDS + 15))
  while :; do
    recorded="$(
      psql_admin -v site="$site" <<'SQL'
SELECT count(*) FROM gateway.llm_usage_events
WHERE site_id = :'site' AND operation = 'generate' AND outcome = 'success';
SQL
    )" || fail "widget: could not read gateway.llm_usage_events"
    [[ "$recorded" != 1 ]] || break
    ((SECONDS < step_deadline)) ||
      fail "widget: want 1 generate row for site $site, got $recorded"
    sleep 1
  done
  ok "gateway recorded one generate call for the site"

  session_limit "$site_key"
}

# The rate limit of new sessions, counted in Redis. It needs the default limits of go-api
# (GO_API_SESSIONS_PER_MINUTE=5): a higher one is not reached with 10 sessions. The limit is per
# site, so only the site of this run is limited.
session_limit() { # site key
  local site_key="$1"
  local got="" keys metrics

  # The body goes to a file and is only printed for a 429: a new session has its token in it.
  for _ in {1..10}; do
    got="$(curl -sS --max-time 10 -o "$widget_session" -D "$headers" -w '%{http_code}' -X POST \
      "$GO_API_URL/api/v1/sites/$site_key/sessions")" ||
      fail "rate limit: POST sessions failed"
    [[ "$got" == 201 ]] || break
  done
  [[ "$got" == 429 ]] ||
    fail "rate limit: want 429 within 10 new sessions, got $got (are the limits of go-api the defaults?)"
  [[ "$(<"$widget_session")" == *'"code":"rate_limited"'* ]] ||
    fail "rate limit: want the code rate_limited, got $(<"$widget_session")"
  grep -qiE '^retry-after: [1-9][0-9]*[[:space:]]*$' "$headers" ||
    fail "rate limit: want a Retry-After of at least 1, got $(<"$headers")"
  ok "go-api refused too many new sessions with a Retry-After"

  keys="$(docker compose exec -T redis redis-cli --scan --pattern 'go-api:limit:*')" ||
    fail "rate limit: could not list the keys in redis"
  [[ "$keys" == *go-api:limit:session_minute:* ]] ||
    fail "rate limit: want keys of go-api in redis, got: $keys"
  [[ "$keys" != *"$site_key"* ]] || fail "rate limit: a key in redis holds the site key"
  metrics="$(docker compose exec -T go-api wget -q -O - http://127.0.0.1:8092/metrics)" ||
    fail "go-api: GET :8092/metrics failed"
  grep -q '^go_api_rate_limiter_degraded 0$' <<<"$metrics" ||
    fail "rate limit: want go_api_rate_limiter_degraded 0 on /metrics (docker compose logs go-api)"
  ok "go-api counted the limits in redis, without a readable site key"
}

# Sends a request to the admin API of go-api and prints the status. The answer goes to files, and
# one of the auth API is never printed: it may hold the cookie and the CSRF token. The other
# arguments go to curl.
admin_request() { # path below /api/v1, curl arguments
  local path="$1"
  shift
  curl -sS --max-time 10 -o "$admin_dir/body" -D "$admin_dir/headers" -w '%{http_code}' "$@" \
    "$GO_API_URL/api/v1/$path"
}

# The upload of step 8: only with the CSRF token and only into the administrator's own workspace.
# The same file again gives the same IDs, and the same Idempotency-Key the same answer. Every accepted
# upload has its row in the audit log, but not the repeated answer of a key.
admin_upload() {
  local documents first got job_id key other recorded

  documents="workspaces/$workspace_id/documents"
  # Not the content of step 5, which ai-service would recognize.
  printf '# Admin upload\n\nThe administrator of the smoke test uploaded this paragraph.\n' \
    >"$admin_dir/upload.md"

  got="$(admin_request "$documents" -H @"$admin_dir/cookie" -F "file=@$admin_dir/upload.md")" ||
    fail "admin: POST documents failed"
  [[ "$got" == 403 ]] || fail "admin: want 403 for an upload without the CSRF token, got $got"

  got="$(admin_request "$documents" --max-time 70 -H @"$admin_dir/cookie" -H @"$admin_dir/csrf" \
    -F "file=@$admin_dir/upload.md")" || fail "admin: POST documents failed"
  first="$(<"$admin_dir/body")"
  [[ "$got" == 202 && "$first" == *'"deduplicated":false'* ]] ||
    fail "admin: want 202 and a new document, got $got: $first (docker compose logs go-api ai-service)"
  job_id="$(sed -n 's/.*"job_id":"\([0-9a-f-]*\)".*/\1/p' <<<"$first")"
  [[ -n "$job_id" ]] || fail "admin: the upload has no job_id: $first"
  ok "go-api accepted an upload of the administrator, only with the CSRF token"

  got="$(admin_request "$documents" --max-time 70 -H @"$admin_dir/cookie" -H @"$admin_dir/csrf" \
    -F "file=@$admin_dir/upload.md")" || fail "admin: the repeated POST documents failed"
  [[ "$got" == 202 && "$(<"$admin_dir/body")" == "${first/false/true}" ]] ||
    fail "admin: want 202 and ${first/false/true} for the same file, got $got: $(<"$admin_dir/body")"
  ok "go-api returned the same IDs for the same file"

  key="$(docker compose exec -T ai-service python -c 'import uuid; print(uuid.uuid4())')" ||
    fail "admin: could not create an idempotency key"
  # The second request gets the stored answer of the first one.
  for _ in 1 2; do
    got="$(admin_request "$documents" --max-time 70 -H @"$admin_dir/cookie" -H @"$admin_dir/csrf" \
      -H "Idempotency-Key: $key" -F "file=@$admin_dir/upload.md")" ||
      fail "admin: POST documents with an Idempotency-Key failed"
    [[ "$got" == 202 && "$(<"$admin_dir/body")" == "${first/false/true}" ]] ||
      fail "admin: want 202 and ${first/false/true} for the key, got $got: $(<"$admin_dir/body")"
  done
  got="$(admin_request "$documents" --max-time 70 -H @"$admin_dir/cookie" -H @"$admin_dir/csrf" \
    -H "Idempotency-Key: $key" -F "file=@$admin_dir/upload.md" -F title=Other)" ||
    fail "admin: POST documents with a used Idempotency-Key failed"
  [[ "$got" == 422 && "$(<"$admin_dir/body")" == *'"code":"idempotency_key_reuse"'* ]] ||
    fail "admin: want 422 idempotency_key_reuse for another title, got $got: $(<"$admin_dir/body")"
  ok "go-api repeated the answer of an Idempotency-Key, and refused the key for another request"

  # Also before cleanup deletes the rows and the file of the job.
  wait_for_job admin "$job_id"
  ok "ai-worker indexed the upload of the administrator"

  other="$(docker compose exec -T ai-service python -c 'import uuid; print(uuid.uuid4())')" ||
    fail "admin: could not create a workspace id"
  got="$(admin_request "workspaces/$other/documents" -H @"$admin_dir/cookie" -H @"$admin_dir/csrf" \
    -F "file=@$admin_dir/upload.md")" || fail "admin: POST documents failed"
  [[ "$got" == 404 ]] || fail "admin: want 404 for an upload to another workspace, got $got"
  ok "go-api: 404 for an upload to another workspace"

  recorded="$(
    psql_admin -v workspace="$workspace_id" <<'SQL'
SELECT action, count(*) FROM app.audit_log WHERE workspace_id = :'workspace'
GROUP BY action ORDER BY action;
SQL
  )" || fail "admin: could not read app.audit_log"
  # 3 and not 4: the repeated answer of the key has no row.
  [[ "$recorded" == $'admin.created|1\ndocument.uploaded|3' ]] ||
    fail "admin: want 1 admin.created and 3 document.uploaded rows in app.audit_log, got: $recorded"
  ok "go-api recorded the new administrator and the three uploads in the audit log"
}

# 8. An administrator of the workspace of step 5: created with the command, then login, session,
#    upload and logout with the CSRF token. No curl cookie jar: the cookie is Secure and the address
#    is plain HTTP, so curl would not send it.
admin_login() {
  local created email got

  admin_dir="$(mktemp -d)"
  email="smoke-$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')@example.org"
  # Only the password goes to stdout, so $created is the text on stderr.
  created="$(docker compose exec -T go-api go-api create-admin \
    --email "$email" --workspace-id "$workspace_id" 2>&1 >"$admin_dir/password")" ||
    fail "admin: could not create an administrator: $created"
  [[ -s "$admin_dir/password" ]] || fail "admin: create-admin printed no password"
  # printf is a builtin, so the password is in no command line. It is base64url: nothing to escape.
  printf '{"email":"%s","password":"%s"}' "$email" "$(<"$admin_dir/password")" >"$admin_dir/login"
  ok "go-api created an administrator"

  got="$(admin_request auth/login -H 'Content-Type: application/json' \
    -d "{\"email\":\"$email\",\"password\":\"wrong\"}")" || fail "admin: POST login failed"
  [[ "$got" == 401 ]] || fail "admin: want 401 for a wrong password, got $got"
  ok "go-api: 401 for a wrong admin password"

  got="$(admin_request auth/login -H 'Content-Type: application/json' -d @"$admin_dir/login")" ||
    fail "admin: POST login failed"
  [[ "$got" == 200 ]] || fail "admin: want 200 for the login, got $got (docker compose logs go-api)"
  grep -qF "\"workspace_id\":\"$workspace_id\"" "$admin_dir/body" ||
    fail "admin: the login does not list the workspace $workspace_id"
  grep -qF '"role":"owner"' "$admin_dir/body" || fail "admin: the login has no role owner"
  grep -qi '^set-cookie: admin_session=.*; HttpOnly; Secure; SameSite=Lax' "$admin_dir/headers" ||
    fail "admin: want an admin_session cookie with HttpOnly, Secure and SameSite=Lax"
  sed -n 's/^[Ss]et-[Cc]ookie: \(admin_session=[A-Za-z0-9_-]*\);.*/Cookie: \1/p' \
    "$admin_dir/headers" >"$admin_dir/cookie"
  sed -n 's/.*"csrf_token":"\([A-Za-z0-9_-]*\)".*/X-CSRF-Token: \1/p' \
    "$admin_dir/body" >"$admin_dir/csrf"
  [[ -s "$admin_dir/cookie" && -s "$admin_dir/csrf" ]] ||
    fail "admin: could not read the cookie or the csrf_token of the login"
  ok "go-api logged the administrator in"

  got="$(admin_request auth/session -H @"$admin_dir/cookie")" || fail "admin: GET session failed"
  [[ "$got" == 200 ]] || fail "admin: want 200 for the session, got $got"
  ok "go-api returned the admin session"

  admin_upload

  got="$(admin_request auth/logout -X POST -H @"$admin_dir/cookie")" || fail "admin: POST logout failed"
  [[ "$got" == 403 ]] || fail "admin: want 403 for a logout without the CSRF token, got $got"
  got="$(admin_request auth/logout -X POST -H @"$admin_dir/cookie" -H @"$admin_dir/csrf")" ||
    fail "admin: POST logout failed"
  [[ "$got" == 204 ]] || fail "admin: want 204 for the logout, got $got"
  got="$(admin_request auth/session -H @"$admin_dir/cookie")" || fail "admin: GET session failed"
  [[ "$got" == 401 ]] || fail "admin: want 401 after the logout, got $got"
  ok "go-api logged the administrator out, only with the CSRF token"
}

# 9. The internal chat route answers condense and generate for a site, and records each call
#    with its site_id. generate sends the idempotency hash headers, so a retry and the lookup
#    replay its stored answer. Only with the mock provider, as above. The gateway.* rows stay:
#    audit events are append-only, and the generation record expires after 24 hours.
internal_chat() {
  local operation recorded site step_deadline

  chat_workspace="$(docker compose exec -T ai-worker python -c 'import uuid; print(uuid.uuid4())')" ||
    fail "internal chat: could not create a workspace id"
  site="$(docker compose exec -T ai-worker python -c 'import uuid; print(uuid.uuid4())')" ||
    fail "internal chat: could not create a site id"

  for operation in condense generate; do
    # From ai-worker, which has the gateway's address and the token in its environment, so the
    # token is in no command line and no output.
    docker compose exec -T ai-worker python -c '
import json, os, sys, urllib.error, urllib.request, uuid

workspace_id, site_id, operation = sys.argv[1:]
base = "http://%s:%s/internal/v1" % (
    os.environ["AI_SERVICE_GATEWAY_HOST"],
    os.environ["AI_SERVICE_GATEWAY_PORT"],
)
body = {
    "operation": operation,
    "messages": [{"role": "user", "content": "smoke test " + operation}],
    "max_output_tokens": 64,
    "temperature": 0,
}
headers = {
    "Authorization": "Bearer " + os.environ["AI_SERVICE_GATEWAY_SERVICE_TOKEN"],
    "Content-Type": "application/json",
    "X-Workspace-ID": workspace_id,
    "X-Site-ID": site_id,
    "X-Request-Deadline-Ms": "10000",
}
if operation == "generate":
    body["client_metadata"] = {"sources": {"S1": {"title": "a < b & c", "size": 2**53 + 1}}}
    headers["X-Idempotency-Key-Hash"] = os.urandom(32).hex()
    headers["X-Idempotency-Request-Hash"] = os.urandom(32).hex()


# A POST with data, a GET without.
def check(name, path, data, replayed):
    request = urllib.request.Request(
        base + path, data=data, headers={**headers, "X-Request-ID": str(uuid.uuid4())}
    )
    try:
        with urllib.request.urlopen(request, timeout=15) as response:
            status, answer = response.status, json.load(response)
    except urllib.error.HTTPError as error:
        sys.exit("%s: status %d: %s" % (name, error.code, error.read().decode()))
    want = {
        "content": "Mock answer: smoke test " + operation,
        "replayed": replayed,
        "client_metadata": body.get("client_metadata"),
    }
    got = {field: answer.get(field) for field in want}
    if status != 200 or got != want:
        sys.exit("%s: status %d: want %s, got %s" % (name, status, want, answer))


data = json.dumps(body).encode()
check("call", "/chat/completions", data, False)
if operation == "generate":
    check("retry", "/chat/completions", data, True)
    check("lookup", "/generations/lookup", None, True)
' "$chat_workspace" "$site" "$operation" ||
      fail "internal chat: $operation failed (docker compose logs gateway)"
    ok "gateway internal chat: $operation"
    [[ "$operation" != generate ]] || ok "gateway replayed the stored generation on a retry and a lookup"

    # The gateway writes the rows of a call without a key after its answer. Exactly one row for
    # generate also proves that its retry made no model call.
    step_deadline=$((SECONDS + 15))
    while :; do
      recorded="$(
        psql_admin -v workspace="$chat_workspace" -v site="$site" -v operation="$operation" <<'SQL'
SELECT count(*) FROM gateway.llm_usage_events u
JOIN gateway.audit_events a ON a.usage_event_id = u.id
WHERE u.workspace_id = :'workspace' AND u.site_id = :'site' AND u.operation = :'operation'
  AND u.outcome = 'success' AND u.application_id IS NULL
  AND a.workspace_id = u.workspace_id AND a.operation = u.operation
  AND a.outcome = 'success' AND a.application_id IS NULL AND a.pii_mode = 'redact';
SQL
      )" || fail "internal chat: could not read the usage and audit rows"
      [[ "$recorded" != 1 ]] || break
      ((SECONDS < step_deadline)) ||
        fail "internal chat: want 1 usage row with its audit event for $operation, got $recorded"
      sleep 1
    done
    ok "gateway recorded the $operation call"
  done
}

# Sends a chat request with the key of the quota step. Prints the body, then the status on its own
# line; the response headers go to $headers.
quota_chat() {
  curl -sS --max-time 30 -D "$headers" -w '\n%{http_code}' -H @"$quota_auth" \
    -H 'Content-Type: application/json' \
    -d '{"model":"default-chat","messages":[{"role":"user","content":"smoke test quota"}]}' \
    "http://$gateway_addr/v1/chat/completions"
}

# 10. The request quota of an API key, and its revocation, with the operator commands of the
#     gateway. Only with the mock provider, as above. The key is compared with [[ ]] alone, so it
#     is in no command line of another program. The revoked key stays: its events are append-only
#     and reference it.
key_quota() {
  local got key key_id n output outputs="" recorded unknown

  # The IDs go to stderr, the key alone to stdout.
  key="$(docker compose exec -T gateway gateway issue-key --name smoke-quota 2>"$headers")" ||
    fail "key quota: could not issue an API key: $(<"$headers")"
  key_id="$(sed -n 's/.* key_id=\([0-9a-f-]*\) .*/\1/p' "$headers")"
  [[ -n "$key" && -n "$key_id" ]] || fail "key quota: issue-key printed no key or no key_id"
  quota_auth="$(mktemp)"
  printf 'Authorization: Bearer %s\n' "$key" >"$quota_auth"

  output="$(docker compose exec -T gateway gateway key quota --key-id "$key_id" --per-minute 2 2>&1)" ||
    fail "key quota: could not set the quota to 2: $output"
  outputs+="$output"
  for n in 1 2; do
    got="$(quota_chat)" || fail "key quota: POST /v1/chat/completions failed"
    [[ "$got" == *$'\n200' ]] ||
      fail "key quota: want 200 for request $n of 2, got $got (docker compose logs gateway)"
  done
  # The next request fits only 30 seconds after the first one.
  got="$(quota_chat)" || fail "key quota: POST /v1/chat/completions failed"
  [[ "$got" == *'"code":"rate_limited"'*$'\n429' ]] ||
    fail "key quota: want 429 rate_limited above the quota, got $got"
  grep -qiE '^retry-after: [1-9][0-9]*[[:space:]]*$' "$headers" ||
    fail "key quota: want a Retry-After of at least 1, got $(<"$headers")"
  ok "gateway refused a request above the quota of its key with a Retry-After"

  output="$(docker compose exec -T gateway gateway key quota --key-id "$key_id" --per-minute 1000 2>&1)" ||
    fail "key quota: could not set the quota to 1000: $output"
  outputs+="$output"
  got="$(quota_chat)" || fail "key quota: POST /v1/chat/completions failed"
  [[ "$got" == *$'\n200' ]] || fail "key quota: want 200 with the higher quota, got $got"
  ok "gateway applied a higher quota to the next request"

  output="$(docker compose exec -T gateway gateway key revoke --key-id "$key_id" 2>&1)" ||
    fail "key quota: could not revoke the key: $output"
  outputs+="$output"
  got="$(quota_chat)" || fail "key quota: POST /v1/chat/completions failed"
  [[ "$got" == *$'\n401' ]] || fail "key quota: want 401 for the revoked key, got $got"
  output="$(docker compose exec -T gateway gateway key revoke --key-id "$key_id" 2>&1)" ||
    fail "key quota: the repeated revoke failed: $output"
  [[ "$output" == *"already revoked"* ]] ||
    fail "key quota: want 'already revoked' from the repeated revoke, got: $output"
  outputs+="$output"
  ok "gateway revoked the key"

  unknown="$(docker compose exec -T ai-service python -c 'import uuid; print(uuid.uuid4())')" ||
    fail "key quota: could not create a key id"
  if output="$(docker compose exec -T gateway gateway key revoke --key-id "$unknown" 2>&1)"; then
    fail "key quota: want an error for an unknown key ID, got: $output"
  fi
  [[ "$output" == *"no API key has this ID"* ]] ||
    fail "key quota: want 'no API key has this ID' for an unknown key ID, got: $output"
  outputs+="$output"
  ok "gateway refused to revoke an unknown key ID"

  output="$(docker compose exec -T gateway gateway key list 2>&1)" ||
    fail "key quota: could not list the keys: $output"
  outputs+="$output"
  grep -qE "^$key_id .* revoked\$" <<<"$output" ||
    fail "key quota: want the key $key_id as revoked in the list, got: $output"
  # Without the outputs in the message: they would print the key.
  [[ "$outputs" != *"$key"* ]] || fail "key quota: an output of gateway key holds the key $key_id"
  key=""
  ok "gateway listed the key as revoked, and no output holds the key"

  recorded="$(
    psql_admin -v key="$key_id" <<'SQL'
SELECT action, count(*) FROM gateway.key_events WHERE key_id = :'key'
GROUP BY action ORDER BY action;
SQL
  )" || fail "key quota: could not read gateway.key_events"
  [[ "$recorded" == $'key_quota_set|2\nkey_revoked|1' ]] ||
    fail "key quota: want 2 key_quota_set and 1 key_revoked rows in gateway.key_events, got: $recorded"
  ok "gateway recorded both quota changes and one revocation"
}

# 11. The claude alias: one regular call through the Claude adapter to the mock Claude API.
#     Its usage row holds the mock's counts, the cache tokens apart from input_tokens; the
#     answer's prompt_tokens includes them (11 + 5 + 7). The usage rows of the mock adapter
#     (step 9) carry its estimated counts.
claude_chat() {
  local key body request_id row step_deadline

  # A throwaway key of its own application; issue-key prints it alone on stdout.
  key="$(docker compose exec -T gateway gateway issue-key --name smoke-claude)" ||
    fail "claude: could not issue an API key"
  auth_header="$(mktemp)"
  printf 'Authorization: Bearer %s\n' "$key" >"$auth_header"
  key=""

  body="$(curl -fsS --max-time 30 -D "$headers" -H @"$auth_header" \
    -H 'Content-Type: application/json' \
    -d '{"model":"claude","messages":[{"role":"user","content":"smoke test claude"}]}' \
    "http://$gateway_addr/v1/chat/completions")" ||
    fail "claude: POST /v1/chat/completions failed (docker compose logs gateway mock-claude)"
  expect "gateway claude answer" "$body" '"content":"Mock answer: smoke test claude"'
  expect "gateway claude prompt_tokens" "$body" '"prompt_tokens":23'
  request_id="$(grep -i '^x-request-id: ' "$headers" | head -n 1 | cut -d ' ' -f 2 | tr -d '\r')"
  [[ -n "$request_id" ]] || fail "claude: no X-Request-ID header"

  # The gateway writes the usage row after its answer.
  step_deadline=$((SECONDS + 15))
  while :; do
    row="$(
      psql_admin -v request="$request_id" <<'SQL'
SELECT input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, usage_source
FROM gateway.llm_usage_events
WHERE request_id = :'request' AND provider = 'anthropic' AND outcome = 'success';
SQL
    )" || fail "claude: could not read gateway.llm_usage_events"
    [[ "$row" != '11|5|7|13|provider' ]] || break
    ((SECONDS < step_deadline)) ||
      fail "claude: want the usage row 11|5|7|13|provider (input|cache_write|cache_read|output|source), got '$row'"
    sleep 1
  done
  ok "gateway recorded the claude call with its token counts"

  # The row is priced at the seeded claude-opus-5-5 price (migration 000008), and the call
  # settled its reservation in the workspace budget: nothing left reserved, its cost spent.
  # issue-key made a new workspace, so its period holds this call alone.
  row="$(
    psql_admin -v request="$request_id" <<'SQL'
SELECT (u.price_id IS NOT NULL AND u.estimated_cost_usd > 0)::text,
       coalesce((b.reserved_usd = 0 AND b.reserved_tokens = 0 AND b.spent_usd > 0)::text, 'no period')
FROM gateway.llm_usage_events u
LEFT JOIN gateway.budget_periods b
  ON b.scope_type = 'workspace' AND b.scope_id = u.workspace_id
  AND b.period_start = date_trunc('month', now() AT TIME ZONE 'UTC')::date
WHERE u.request_id = :'request' AND u.provider = 'anthropic' AND u.outcome = 'success';
SQL
  )" || fail "claude: could not read the cost and the budget period"
  [[ "$row" == 'true|true' ]] ||
    fail "claude: want a priced usage row and a settled budget period (priced|settled), got '$row'"
  ok "gateway priced the claude call and settled its budget reservation"

  [[ -n "$chat_workspace" ]] || return 0
  row="$(
    psql_admin -v workspace="$chat_workspace" <<'SQL'
SELECT count(*) FROM gateway.llm_usage_events
WHERE workspace_id = :'workspace' AND provider = 'mock' AND outcome = 'success'
  AND usage_source = 'estimated' AND input_tokens > 0;
SQL
  )" || fail "claude: could not read the usage rows of the internal chat step"
  ((row >= 1)) || fail "internal chat: no mock usage row with usage_source estimated and input_tokens > 0"
  ok "gateway recorded the mock adapter's estimated token counts"
}

# Lower-cased, as the gateway does. With tr: macOS Bash 3.2 has no ${provider,,}.
provider="$(docker compose exec -T gateway printenv LLM_PROVIDER | tr '[:upper:]' '[:lower:]')" ||
  fail "gateway: could not read LLM_PROVIDER"
if [[ "$provider" == mock ]]; then
  index_document
  answer_question
  widget_question
  admin_login
  internal_chat
  key_quota
else
  echo "skip  indexing, question, widget, admin login, internal chat and key quota: need LLM_PROVIDER=mock, the gateway runs with '$provider'"
fi

if [[ "${SMOKE_CLAUDE:-}" == mock ]]; then
  claude_chat
else
  echo "skip  claude: needs SMOKE_CLAUDE=mock and the mock-claude profile (README \"Claude API\")"
fi

echo "smoke test passed"
