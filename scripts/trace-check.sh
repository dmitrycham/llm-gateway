#!/usr/bin/env bash
# Checks that one request is traced across Python and Go, and one upload across ai-service, the
# job queue, ai-worker and the gateway (LGW-29 AC1, LGW-76, ADR-011).
#
# Usage: make up-obs && make trace-check
#
# The requests run inside the ai-service container, because neither ai-service nor Tempo
# publishes a port (spec §11.1):
#   1. wait until ai-service answers /internal/health/ready (no traceparent, not traced);
#   2. send one readiness request with a sampled traceparent; ai-service calls the
#      gateway's readiness probe, which joins the trace;
#   3. poll Tempo until the trace has spans from both ai-service and gateway;
#   4. upload a small document for a new workspace, with a second traceparent;
#   5. poll Tempo until that trace has spans from ai-service, ai-worker and gateway. The
#      worker's span is exported when the attempt has ended. A failed attempt has all three
#      too, so this works without Ollama.
# At the end, also after a failure, the rows and the files of that workspace are deleted. The
# gateway's usage rows stay: audit events reference them.
# The caller's root spans are missing in Grafana on purpose: the traceparents are synthetic.
set -euo pipefail

cd "$(dirname "$0")/.."

worker="$(docker compose ps --status running --quiet ai-worker)"
if [[ -z "$worker" ]]; then
  echo "trace-check: ai-worker is not running, so no upload can be traced (make up-obs)" >&2
  exit 1
fi

# Set once there is something to clean up.
workspace_id=""

# Runs on every exit and keeps the exit code.
cleanup() {
  # Also the guard of the rm below: an empty id would delete the files of every workspace.
  [[ -n "$workspace_id" ]] || return 0
  docker compose exec -T ai-service rm -rf "/data/documents/workspaces/${workspace_id:?}" ||
    echo "could not delete the files of workspace $workspace_id in ai-service" >&2
  # As the superuser, whom RLS does not bind.
  # Single quotes on purpose: $POSTGRES_* and $@ expand inside the container, not here.
  # shellcheck disable=SC2016
  docker compose exec -T postgres \
    sh -c 'exec psql -v ON_ERROR_STOP=1 -qAt -U "$POSTGRES_USER" -d "$POSTGRES_DB" "$@"' psql \
    -v workspace="$workspace_id" <<'SQL' ||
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
}
trap cleanup EXIT

workspace_id="$(docker compose exec -T ai-service python -c 'import uuid; print(uuid.uuid4())')"

docker compose exec -T ai-service python - "$workspace_id" <<'PY'
import json
import os
import secrets
import sys
import time
import urllib.error
import urllib.request
import uuid

import httpx

BASE = "http://127.0.0.1:8000"
READY = BASE + "/internal/health/ready"
TEMPO = "http://tempo:3200/api/v2/traces/"
# The URLs are internal: never send them through an HTTP(S)_PROXY from the container's
# environment, as ai-service's own gateway client does not either.
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))

workspace_id = sys.argv[1]


def get(url, headers=None):
    request = urllib.request.Request(url, headers=headers or {})
    # open() raises HTTPError on 4xx/5xx, so a 503 counts as "not yet".
    with OPENER.open(request, timeout=3) as response:
        return response.status, response.read()


def wait(what, seconds, attempt):
    deadline = time.monotonic() + seconds
    while True:
        try:
            result = attempt()
        except (urllib.error.URLError, OSError) as error:
            result, last = None, error
        else:
            last = None
        if result:
            return result
        if time.monotonic() > deadline:
            sys.exit(f"trace-check: {what} within {seconds} s failed (last error: {last})")
        time.sleep(1)


def services(node, found):
    """Collect every service.name value in Tempo's OTLP JSON."""
    if isinstance(node, dict):
        if node.get("key") == "service.name":
            found.add(node.get("value", {}).get("stringValue"))
        for value in node.values():
            services(value, found)
    elif isinstance(node, list):
        for value in node:
            services(value, found)
    return found


def new_trace():
    """Return a new trace ID and a sampled traceparent of it."""
    trace_id = secrets.token_hex(16)
    return trace_id, f"00-{trace_id}-{secrets.token_hex(8)}-01"


def wait_for_trace(trace_id, want, seconds):
    def trace_complete():
        _, body = get(TEMPO + trace_id)
        found = services(json.loads(body), set())
        return found if want <= found else None

    what = f"trace {trace_id} with spans from {', '.join(sorted(want))}"
    found = wait(what, seconds, trace_complete)
    print(f"trace-check: OK, trace {trace_id} has spans from {', '.join(sorted(found))}")


wait("ai-service readiness", 60, lambda: get(READY)[0] == 200)

trace_id, traceparent = new_trace()
status, _ = get(READY, {"traceparent": traceparent})
print(f"trace-check: sent traced readiness request, status {status}, trace {trace_id}")
wait_for_trace(trace_id, {"ai-service", "gateway"}, 30)

trace_id, traceparent = new_trace()
response = httpx.post(
    f"{BASE}/internal/v1/workspaces/{workspace_id}/documents",
    headers={
        "Authorization": "Bearer " + os.environ["AI_SERVICE_INTERNAL_API_TOKEN"],
        "X-Request-ID": str(uuid.uuid4()),
        "X-Request-Deadline-Ms": "10000",
        "traceparent": traceparent,
    },
    data={"title": "Trace check"},
    files={"file": ("trace-check.md", b"# Trace check\n\nA small document.\n", "text/markdown")},
    timeout=15,
    trust_env=False,
)
if response.status_code != 202:
    sys.exit(f"trace-check: the upload failed, status {response.status_code}: {response.text}")
job_id = response.json()["job_id"]
print(f"trace-check: uploaded a document, job {job_id}, trace {trace_id}")
wait_for_trace(trace_id, {"ai-service", "ai-worker", "gateway"}, 60)
PY

# The published address, as Compose resolved it (GRAFANA_HOST_PORT may come from .env).
grafana_addr="$(docker compose --profile observability port grafana 3000)"
echo "trace-check: open http://${grafana_addr}/explore and search a trace ID in Tempo"
