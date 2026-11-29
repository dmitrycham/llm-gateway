#!/usr/bin/env bash
# Checks that one request is traced across Python and Go (LGW-29 AC1, ADR-011).
#
# Usage: make up-obs && make trace-check
#
# Everything runs inside the ai-service container, because neither ai-service nor Tempo
# publishes a port (spec §11.1):
#   1. wait until ai-service answers /internal/health/ready (no traceparent, not traced);
#   2. send one readiness request with a sampled traceparent; ai-service calls the
#      gateway's readiness probe, which joins the trace;
#   3. poll Tempo until the trace has spans from both ai-service and gateway.
# The caller's root span is missing in Grafana on purpose: the traceparent is synthetic.
set -euo pipefail

cd "$(dirname "$0")/.."

docker compose exec -T ai-service python - <<'PY'
import json
import secrets
import sys
import time
import urllib.error
import urllib.request

READY = "http://127.0.0.1:8000/internal/health/ready"
TEMPO = "http://tempo:3200/api/v2/traces/"
WANT = {"ai-service", "gateway"}
# Both URLs are internal: never send them through an HTTP(S)_PROXY from the container's
# environment, as ai-service's own gateway client does not either.
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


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


wait("ai-service readiness", 60, lambda: get(READY)[0] == 200)

trace_id, span_id = secrets.token_hex(16), secrets.token_hex(8)
status, _ = get(READY, {"traceparent": f"00-{trace_id}-{span_id}-01"})
print(f"trace-check: sent traced readiness request, status {status}, trace {trace_id}")


def trace_complete():
    _, body = get(TEMPO + trace_id)
    found = services(json.loads(body), set())
    return found if WANT <= found else None


found = wait("trace with spans from " + " and ".join(sorted(WANT)), 30, trace_complete)
print(f"trace-check: OK, trace {trace_id} has spans from {', '.join(sorted(found))}")
PY

# The published address, as Compose resolved it (GRAFANA_HOST_PORT may come from .env).
grafana_addr="$(docker compose --profile observability port grafana 3000)"
echo "trace-check: open http://${grafana_addr}/explore and search the trace ID in Tempo"
