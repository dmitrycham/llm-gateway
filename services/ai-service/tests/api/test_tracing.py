"""One request across ai-service and its gateway call, as AC1 of LGW-29 sees it in Tempo."""

from collections.abc import Callable, Iterator

import httpx
import pytest
from fastapi import FastAPI
from opentelemetry.sdk.trace import ReadableSpan, TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from opentelemetry.sdk.trace.sampling import ParentBased

from ai_service.api import create_app
from ai_service.api.health import ReadinessChecks, http_check
from ai_service.api.request_id import HEADER_REQUEST_ID
from ai_service.api.settings import Settings
from ai_service.gateway.http import new_http_client
from ai_service.telemetry import REQUEST_ID_ATTRIBUTE, DropHealthProbes, RequestIdSpanProcessor

ClientFactory = Callable[[FastAPI], httpx.AsyncClient]

CALLER_TRACE_ID = "4bf92f3577b34da6a3ce929d0e0e4736"
CALLER_TRACEPARENT = f"00-{CALLER_TRACE_ID}-00f067aa0ba902b7-01"
GATEWAY_READY = "http://gateway:8081/internal/health/ready"


async def _passing() -> bool:
    return True


@pytest.fixture
def exporter() -> InMemorySpanExporter:
    return InMemorySpanExporter()


@pytest.fixture
def provider(exporter: InMemorySpanExporter) -> Iterator[TracerProvider]:
    # Same sampler and processors as the exporting mode of build_tracer_provider.
    tp = TracerProvider(sampler=ParentBased(root=DropHealthProbes()))
    tp.add_span_processor(RequestIdSpanProcessor())
    tp.add_span_processor(SimpleSpanProcessor(exporter))
    yield tp
    tp.shutdown()


@pytest.fixture
def gateway_requests() -> list[httpx.Request]:
    return []


@pytest.fixture
def traced_app(provider: TracerProvider, gateway_requests: list[httpx.Request]) -> FastAPI:
    def gateway(request: httpx.Request) -> httpx.Response:
        gateway_requests.append(request)
        return httpx.Response(200, json={"status": "ready"})

    http_client = new_http_client(1.0, provider, transport=httpx.MockTransport(gateway))
    checks = ReadinessChecks(postgres=_passing, gateway=http_check(http_client, GATEWAY_READY))
    return create_app(Settings(), checks, provider)


def _trace_id(span: ReadableSpan) -> str:
    assert span.context is not None
    return format(span.context.trace_id, "032x")


async def test_ready_with_traceparent_is_one_trace_with_request_id(
    traced_app: FastAPI,
    make_client: ClientFactory,
    exporter: InMemorySpanExporter,
    gateway_requests: list[httpx.Request],
) -> None:
    async with make_client(traced_app) as client:
        response = await client.get(
            "/internal/health/ready", headers={"traceparent": CALLER_TRACEPARENT}
        )
    assert response.status_code == 200
    request_id = response.headers[HEADER_REQUEST_ID]

    spans = exporter.get_finished_spans()
    kinds = sorted(span.kind.name for span in spans)
    assert kinds == ["CLIENT", "SERVER"]
    assert all(_trace_id(s) == CALLER_TRACE_ID for s in spans)
    assert all((s.attributes or {}).get(REQUEST_ID_ATTRIBUTE) == request_id for s in spans)

    # The gateway receives the same trace and request ID.
    (sent,) = gateway_requests
    assert sent.headers["traceparent"].split("-")[1] == CALLER_TRACE_ID
    assert sent.headers[HEADER_REQUEST_ID] == request_id


async def test_ready_without_traceparent_is_not_traced(
    traced_app: FastAPI,
    make_client: ClientFactory,
    exporter: InMemorySpanExporter,
    gateway_requests: list[httpx.Request],
) -> None:
    async with make_client(traced_app) as client:
        response = await client.get("/internal/health/ready")
    assert response.status_code == 200
    assert exporter.get_finished_spans() == ()
    # Still forwarded: the request ID is not a tracing feature.
    assert gateway_requests[0].headers[HEADER_REQUEST_ID] == response.headers[HEADER_REQUEST_ID]


async def test_live_is_never_traced(
    traced_app: FastAPI, make_client: ClientFactory, exporter: InMemorySpanExporter
) -> None:
    async with make_client(traced_app) as client:
        response = await client.get(
            "/internal/health/live", headers={"traceparent": CALLER_TRACEPARENT}
        )
    assert response.status_code == 200
    assert exporter.get_finished_spans() == ()


async def test_lifespan_closes_the_gateway_client(
    provider: TracerProvider, make_client: ClientFactory, caplog: pytest.LogCaptureFixture
) -> None:
    # Default checks, so the gateway check uses the client that create_app owns.
    app = create_app(Settings(gateway_host="127.0.0.1", gateway_port=1), None, provider)
    async with app.router.lifespan_context(app):
        pass
    async with make_client(app) as client:
        response = await client.get("/internal/health/ready")

    assert response.status_code == 503
    assert response.json()["checks"]["gateway"] == "fail"
    # A closed httpx client raises RuntimeError before it connects; a refused connection
    # would be an httpx.HTTPError, which the check reports without logging.
    (record,) = [r for r in caplog.records if r.getMessage() == "readiness check gateway raised"]
    assert record.exc_info is not None
    assert isinstance(record.exc_info[1], RuntimeError)


async def test_client_outside_a_request_sends_no_request_id(provider: TracerProvider) -> None:
    seen: list[httpx.Request] = []

    def gateway(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200)

    async with new_http_client(1.0, provider, transport=httpx.MockTransport(gateway)) as client:
        await client.get(GATEWAY_READY)
    assert HEADER_REQUEST_ID not in seen[0].headers


async def test_client_ignores_proxy_environment(
    provider: TracerProvider, monkeypatch: pytest.MonkeyPatch
) -> None:
    # httpx would otherwise route the internal call through this proxy.
    monkeypatch.setenv("HTTP_PROXY", "http://proxy.invalid:3128")
    monkeypatch.delenv("NO_PROXY", raising=False)
    async with new_http_client(1.0, provider) as client:
        assert client._transport_for_url(httpx.URL(GATEWAY_READY)) is client._transport
