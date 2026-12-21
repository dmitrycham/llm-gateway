"""HTTP client for calls from ai-service to the Go Gateway's internal listener."""

import httpx
from opentelemetry.instrumentation.httpx import HTTPXClientInstrumentor
from opentelemetry.trace import TracerProvider

from ai_service.request_context import current_request_id
from ai_service.telemetry import without_exception_text

HEADER_REQUEST_ID = "X-Request-ID"


async def _forward_request_id(request: httpx.Request) -> None:
    # ADR-001: every internal call carries the request ID of the request being served.
    request_id = current_request_id()
    if request_id is not None:
        request.headers[HEADER_REQUEST_ID] = request_id


def new_http_client(
    timeout_s: float,
    tracer_provider: TracerProvider,
    transport: httpx.AsyncBaseTransport | None = None,
) -> httpx.AsyncClient:
    """Return a client that forwards ``X-Request-ID`` and ``traceparent``.

    The caller closes it (``aclose``). ``transport`` is for tests.
    """
    client = httpx.AsyncClient(
        timeout=timeout_s,
        transport=transport,
        # Calls stay inside the Compose/cluster network: never send them (and their
        # internal headers) through an HTTP(S)_PROXY from the environment.
        trust_env=False,
        event_hooks={"request": [_forward_request_id]},
    )
    # Instruments this client only, not every httpx client in the process.
    HTTPXClientInstrumentor.instrument_client(
        client, tracer_provider=without_exception_text(tracer_provider)
    )
    return client
