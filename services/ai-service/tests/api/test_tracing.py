"""One request across ai-service and its gateway call, as AC1 of LGW-29 sees it in Tempo."""

import asyncio
from collections.abc import AsyncIterator, Callable, Iterator
from pathlib import Path

import httpx
import psycopg
import pytest
from fastapi import FastAPI
from fastapi.responses import StreamingResponse
from opentelemetry.sdk.trace import ReadableSpan, TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from opentelemetry.sdk.trace.sampling import ParentBased
from opentelemetry.trace import SpanKind, StatusCode
from pydantic import SecretStr

from ai_service.api import create_app
from ai_service.api.health import ReadinessChecks, http_check
from ai_service.api.request_id import HEADER_REQUEST_ID
from ai_service.api.settings import Settings
from ai_service.gateway.http import new_http_client
from ai_service.telemetry import REQUEST_ID_ATTRIBUTE, DropHealthProbes, RequestIdSpanProcessor
from uploads.fakes import FakeDb

from .conftest import DATABASE_URL, UPLOAD_TOKEN
from .upload_http import post, upload_body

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


async def test_an_upload_stores_its_trace_and_request_id_with_its_job(
    provider: TracerProvider,
    make_client: ClientFactory,
    exporter: InMemorySpanExporter,
    fake_db: FakeDb,
    docs_dir: Path,
    checks: ReadinessChecks,
) -> None:
    """AC1 of LGW-76 through the app: the middleware and the server span set the context."""
    settings = Settings(
        database_url=DATABASE_URL,
        documents_dir=docs_dir,
        internal_api_token=SecretStr(UPLOAD_TOKEN),
    )
    app = create_app(settings, checks, provider, pool=fake_db.pool())
    request_id = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"

    async with make_client(app) as client:
        response = await post(
            client, upload_body(), request_id=request_id, traceparent=CALLER_TRACEPARENT
        )

    assert response.is_success, response.text
    (job,) = fake_db.jobs
    assert job.request_id == request_id
    (server,) = [s for s in exporter.get_finished_spans() if s.kind.name == "SERVER"]
    assert server.context is not None
    # The job's parent is the span of the upload, not the caller's.
    assert job.traceparent == f"00-{CALLER_TRACE_ID}-{server.context.span_id:016x}-01"


# --- No exception message on a span (LGW-76, AC5) --------------------------------------

SECRET = "secret-marker"  # noqa: S105


@pytest.mark.parametrize(
    "error",
    [httpx.ConnectError(SECRET), httpx.ReadTimeout(SECRET), RuntimeError(SECRET)],
    ids=lambda error: type(error).__name__,
)
async def test_a_failed_call_has_only_the_exception_type_on_its_span(
    provider: TracerProvider, exporter: InMemorySpanExporter, error: Exception
) -> None:
    def gateway(_: httpx.Request) -> httpx.Response:
        raise error

    async with new_http_client(1.0, provider, transport=httpx.MockTransport(gateway)) as client:
        with pytest.raises(type(error)) as raised:
            await client.get(GATEWAY_READY)

    # The caller still gets the exception itself: the gateway client maps it by type.
    assert raised.value is error
    (span,) = exporter.get_finished_spans()
    assert span.kind is SpanKind.CLIENT
    assert span.status.status_code is StatusCode.ERROR
    assert span.status.description == type(error).__name__
    assert not span.events
    assert SECRET not in span.to_json()


async def test_a_cancelled_call_ends_its_span_without_the_message(
    provider: TracerProvider, exporter: InMemorySpanExporter
) -> None:
    def gateway(_: httpx.Request) -> httpx.Response:
        raise asyncio.CancelledError(SECRET)

    async with new_http_client(1.0, provider, transport=httpx.MockTransport(gateway)) as client:
        with pytest.raises(asyncio.CancelledError):
            await client.get(GATEWAY_READY)

    (span,) = exporter.get_finished_spans()
    assert not span.events
    assert SECRET not in span.to_json()


@pytest.mark.parametrize(
    ("code", "status"),
    [(200, StatusCode.UNSET), (429, StatusCode.ERROR), (503, StatusCode.ERROR)],
)
async def test_an_answered_call_has_its_status_and_not_the_body_on_its_span(
    provider: TracerProvider, exporter: InMemorySpanExporter, code: int, status: StatusCode
) -> None:
    def gateway(_: httpx.Request) -> httpx.Response:
        return httpx.Response(code, text=SECRET)

    async with new_http_client(1.0, provider, transport=httpx.MockTransport(gateway)) as client:
        await client.get(GATEWAY_READY)

    (span,) = exporter.get_finished_spans()
    assert span.status.status_code is status
    assert code in (span.attributes or {}).values()
    assert SECRET not in span.to_json()


async def test_an_upload_that_fails_unexpectedly_leaves_no_message_on_any_span(
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    checks: ReadinessChecks,
) -> None:
    settings = Settings(
        database_url=DATABASE_URL,
        documents_dir=docs_dir,
        internal_api_token=SecretStr(UPLOAD_TOKEN),
    )
    app = create_app(settings, checks, provider, pool=fake_db.pool())
    # Not an OperationalError, so only the last-resort handler takes it. PostgreSQL's
    # message can quote a row, so a title or a path.
    fake_db.enqueue_error = psycopg.DataError(SECRET)

    async with make_client(app) as client:
        response = await post(client, upload_body(), traceparent=CALLER_TRACEPARENT)

    assert response.status_code == 500
    spans = exporter.get_finished_spans()
    assert spans
    leaking = [span.name for span in spans if SECRET in span.to_json()]
    assert leaking == []
    (server,) = [s for s in spans if s.kind is SpanKind.SERVER]
    assert server.status.status_code is StatusCode.ERROR
    assert server.status.description == "DataError"
    assert not server.events


def add_failing_route(app: FastAPI, error: Exception, *, midway: bool) -> None:
    """``GET /test/fail`` raises ``error``, before the response or in the middle of its body."""

    async def body() -> AsyncIterator[bytes]:
        yield b"partial"
        raise error

    async def fail() -> StreamingResponse:
        if not midway:
            raise error
        return StreamingResponse(body())

    app.add_api_route("/test/fail", fail)


@pytest.mark.parametrize("midway", [False, True], ids=["before-the-response", "mid-stream"])
@pytest.mark.parametrize(
    "error",
    [ValueError(SECRET), psycopg.DataError(SECRET)],
    ids=lambda error: type(error).__name__,
)
async def test_an_unhandled_error_reaches_the_server_span_only_as_its_type(
    traced_app: FastAPI,
    make_client: ClientFactory,
    exporter: InMemorySpanExporter,
    error: Exception,
    midway: bool,
) -> None:
    add_failing_route(traced_app, error, midway=midway)

    async with make_client(traced_app) as client:
        response = await client.get("/test/fail", headers={"traceparent": CALLER_TRACEPARENT})

    # A response that has started keeps its status: the failure comes after it.
    assert response.status_code == (200 if midway else 500)
    (span,) = exporter.get_finished_spans()
    assert span.kind is SpanKind.SERVER
    assert _trace_id(span) == CALLER_TRACE_ID
    assert (span.attributes or {})[REQUEST_ID_ATTRIBUTE] == response.headers[HEADER_REQUEST_ID]
    assert span.status.status_code is StatusCode.ERROR
    assert span.status.description == type(error).__name__
    assert not span.events
    assert SECRET not in span.to_json()


@pytest.mark.parametrize(
    "error",
    [
        # It has a handler of its own, which cannot answer any more: Starlette raises
        # another error from this one.
        psycopg.OperationalError(SECRET),
        ExceptionGroup(SECRET, [ValueError(SECRET)]),
    ],
    ids=lambda error: type(error).__name__,
)
async def test_a_wrapped_error_in_a_stream_leaves_no_message_on_the_server_span(
    traced_app: FastAPI,
    make_client: ClientFactory,
    exporter: InMemorySpanExporter,
    error: Exception,
) -> None:
    add_failing_route(traced_app, error, midway=True)

    async with make_client(traced_app) as client:
        await client.get("/test/fail")

    (span,) = exporter.get_finished_spans()
    assert span.status.status_code is StatusCode.ERROR
    assert not span.events
    assert SECRET not in span.to_json()


@pytest.mark.parametrize("midway", [False, True], ids=["before-the-response", "mid-stream"])
async def test_an_unhandled_error_still_reaches_the_server_with_its_message(
    traced_app: FastAPI, midway: bool
) -> None:
    """The server logs the traceback of what comes out of the app: tracing changes only spans."""
    error = ValueError(SECRET)
    add_failing_route(traced_app, error, midway=midway)

    transport = httpx.ASGITransport(app=traced_app)
    async with httpx.AsyncClient(transport=transport, base_url="http://test") as client:
        with pytest.raises(ValueError, match=SECRET) as raised:
            await client.get("/test/fail")

    assert raised.value is error


async def test_an_upload_without_a_database_is_an_error_span_without_the_message(
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    checks: ReadinessChecks,
) -> None:
    settings = Settings(
        database_url=DATABASE_URL,
        documents_dir=docs_dir,
        internal_api_token=SecretStr(UPLOAD_TOKEN),
    )
    app = create_app(settings, checks, provider, pool=fake_db.pool())
    fake_db.enqueue_error = psycopg.OperationalError(SECRET)

    async with make_client(app) as client:
        response = await post(client, upload_body(), traceparent=CALLER_TRACEPARENT)

    assert response.status_code == 503
    (span,) = exporter.get_finished_spans()
    # An answered 5xx: no exception reached the span, so there is nothing to name.
    assert span.status.status_code is StatusCode.ERROR
    assert span.status.description is None
    assert not span.events
    assert SECRET not in span.to_json()
