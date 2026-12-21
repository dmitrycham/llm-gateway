"""``GET /metrics``: what is counted, and which labels it can have (ADR-011)."""

import asyncio
from collections.abc import Callable
from http import HTTPStatus

import pytest
from fastapi import APIRouter, FastAPI, Response
from fastapi.responses import StreamingResponse
from httpx import AsyncClient
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from prometheus_client import CONTENT_TYPE_LATEST
from prometheus_client.parser import text_string_to_metric_families
from starlette.types import Message, Receive, Scope, Send

from ai_service.api import create_app
from ai_service.api.health import ReadinessChecks
from ai_service.api.metrics import Metrics, MetricsMiddleware
from ai_service.api.settings import Settings

from .conftest import ClientFactory
from .upload_http import URL, WORKSPACE, post, upload_body

REQUESTS = "ai_service_http_requests_total"
DURATION = "ai_service_http_request_duration_seconds"
IN_FLIGHT = "ai_service_http_requests_in_flight"
CHAT_URL = "/internal/v1/chat/generate"
CHAT_ROUTE = "POST /internal/v1/chat/generate"
UPLOAD_ROUTE = "POST /internal/v1/workspaces/{workspace_id}/documents"
UNMATCHED = "unmatched"
BUCKETS = ["0.05", "0.1", "0.25", "0.5", "1.0", "2.5", "5.0", "10.0", "20.0", "30.0", "60.0"]


async def scrape(client: AsyncClient) -> str:
    response = await client.get("/metrics")
    assert response.status_code == 200
    return response.text


def samples(text: str, name: str) -> list[tuple[dict[str, str], float]]:
    return [
        (sample.labels, sample.value)
        for family in text_string_to_metric_families(text)
        for sample in family.samples
        if sample.name == name
    ]


def requests(text: str) -> dict[tuple[str, str], float]:
    """The request counter as ``{(route, status): value}``."""
    return {(labels["route"], labels["status"]): value for labels, value in samples(text, REQUESTS)}


def in_flight(text: str) -> float:
    ((_, value),) = samples(text, IN_FLIGHT)
    return value


# --- the endpoint ------------------------------------------------------------------------------


async def test_metrics_needs_no_token_and_is_the_prometheus_text_format(
    upload_app: FastAPI, make_client: ClientFactory
) -> None:
    # upload_app has a token, so /internal/v1/* refuses requests without it.
    async with make_client(upload_app) as client:
        response = await client.get("/metrics")

    assert response.status_code == 200
    assert response.headers["content-type"] == CONTENT_TYPE_LATEST
    families = {family.name for family in text_string_to_metric_families(response.text)}
    # python_gc_* and python_info: the collectors of the library. process_* needs /proc.
    assert {DURATION, IN_FLIGHT, "python_info", "python_gc_objects_collected"} <= families
    assert f"# TYPE {REQUESTS} counter" in response.text


def test_metrics_is_not_in_the_openapi_schema(app: FastAPI) -> None:
    assert "/metrics" not in app.openapi()["paths"]


async def test_duration_has_the_buckets_of_the_gateway(
    app: FastAPI, make_client: ClientFactory
) -> None:
    async with make_client(app) as client:
        await client.get("/nope")
        text = await scrape(client)

    buckets = [labels["le"] for labels, _ in samples(text, f"{DURATION}_bucket")]
    assert buckets == [*BUCKETS, "+Inf"]
    assert samples(text, f"{DURATION}_count") == [({"route": UNMATCHED}, 1.0)]


@pytest.mark.parametrize(
    "url", ["/metrics", "/metrics?name[]=python_info"], ids=["plain", "with a query"]
)
async def test_a_scrape_creates_no_span(
    checks: ReadinessChecks, make_client: ClientFactory, url: str
) -> None:
    exporter = InMemorySpanExporter()
    provider = TracerProvider()  # samples everything
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    app = create_app(Settings(), checks, provider)

    async with make_client(app) as client:
        response = await client.get(url)
        assert response.status_code == 200
        assert exporter.get_finished_spans() == ()
        # The control: this provider does record a request.
        await client.get("/nope")

    assert len(exporter.get_finished_spans()) == 1


# --- the labels --------------------------------------------------------------------------------


async def test_a_refused_chat_request_has_the_full_path_of_its_route(
    upload_app: FastAPI, make_client: ClientFactory
) -> None:
    async with make_client(upload_app) as client:
        first = await client.post(CHAT_URL, json={})
        await client.post(CHAT_URL, json={})
        text = await scrape(client)

    assert first.status_code == 401
    assert requests(text) == {(CHAT_ROUTE, "401"): 2.0}


@pytest.mark.parametrize("token", [None, "upload-token-marker"], ids=["refused", "accepted"])
async def test_a_workspace_id_never_becomes_a_label(
    upload_app: FastAPI, make_client: ClientFactory, token: str | None
) -> None:
    async with make_client(upload_app) as client:
        response = await post(client, upload_body(), url=URL, token=token)
        text = await scrape(client)

    assert (response.status_code == 401) is (token is None)
    assert requests(text) == {(UPLOAD_ROUTE, str(response.status_code)): 1.0}
    assert str(WORKSPACE) not in text


@pytest.mark.parametrize(
    ("method", "path", "status"),
    [
        ("GET", "/nope/path-marker", 404),
        ("GET", CHAT_URL, 405),
        ("BREWMARKER", CHAT_URL, 405),
        ("BREWMARKER", "/nope/path-marker", 404),
        ("GET", CHAT_URL + "/path-marker", 404),
        ("POST", CHAT_URL + "/", 307),
    ],
    ids=["unknown", "wrong method", "invented", "invented unknown", "longer path", "slash"],
)
async def test_what_no_route_serves_is_unmatched(
    app: FastAPI, make_client: ClientFactory, method: str, path: str, status: int
) -> None:
    async with make_client(app) as client:
        response = await client.request(method, path)
        text = await scrape(client)

    assert response.status_code == status
    assert requests(text) == {(UNMATCHED, str(status)): 1.0}
    assert "BREWMARKER" not in text
    assert "path-marker" not in text


# --- health probes and scrapes -------------------------------------------------------------------


async def test_health_probes_and_scrapes_are_not_counted(
    app: FastAPI, make_client: ClientFactory
) -> None:
    async with make_client(app) as client:
        assert (await client.get("/internal/health/live")).status_code == 200
        assert (await client.get("/internal/health/ready")).status_code == 200
        await client.get("/internal/health/nope")
        await scrape(client)
        text = await scrape(client)

    assert requests(text) == {}
    assert samples(text, f"{DURATION}_count") == []
    assert in_flight(text) == 0


# --- statuses and in flight ----------------------------------------------------------------------


def add_route(app: FastAPI, endpoint: Callable[..., object]) -> None:
    """``GET /test/{item}`` under a router prefix, before the first request."""
    router = APIRouter(prefix="/test")
    router.add_api_route("/{item}", endpoint, methods=["GET"])
    app.include_router(router)


ITEM_ROUTE = "GET /test/{item}"


async def test_a_route_that_raises_is_500(app: FastAPI, make_client: ClientFactory) -> None:
    async def boom() -> None:
        raise RuntimeError("boom")

    add_route(app, boom)
    async with make_client(app) as client:
        response = await client.get("/test/1")
        text = await scrape(client)

    assert response.status_code == 500
    assert requests(text) == {(ITEM_ROUTE, "500"): 1.0}
    assert in_flight(text) == 0


async def test_an_error_after_the_response_started_keeps_the_sent_status(
    app: FastAPI, make_client: ClientFactory
) -> None:
    async def broken() -> StreamingResponse:
        async def body() -> object:
            yield b"partial"
            raise RuntimeError("boom")

        return StreamingResponse(body())  # type: ignore[arg-type]

    add_route(app, broken)
    async with make_client(app) as client:
        await client.get("/test/1")
        text = await scrape(client)

    assert requests(text) == {(ITEM_ROUTE, "200"): 1.0}
    assert in_flight(text) == 0


async def test_an_http_status_enum_is_counted_as_its_number(
    app: FastAPI, make_client: ClientFactory
) -> None:
    async def created() -> Response:
        return Response(status_code=HTTPStatus.CREATED)

    add_route(app, created)
    async with make_client(app) as client:
        await client.get("/test/1")
        text = await scrape(client)

    assert requests(text) == {(ITEM_ROUTE, "201"): 1.0}


async def test_a_cancelled_request_is_499_and_in_flight_until_then(
    app: FastAPI, make_client: ClientFactory
) -> None:
    started = asyncio.Event()

    async def hang() -> None:
        started.set()
        await asyncio.Event().wait()

    add_route(app, hang)
    async with make_client(app) as client:
        request = asyncio.create_task(client.get("/test/1"))
        async with asyncio.timeout(5):
            await started.wait()
        assert in_flight(await scrape(client)) == 1

        request.cancel()
        with pytest.raises(asyncio.CancelledError):
            await request
        text = await scrape(client)

    assert requests(text) == {(ITEM_ROUTE, "499"): 1.0}
    assert in_flight(text) == 0


async def test_an_app_that_returns_without_a_response_is_499() -> None:
    """The client left, and the app stopped without sending anything."""

    async def silent(scope: Scope, receive: Receive, send: Send) -> None:
        return None

    async def receive() -> Message:
        return {"type": "http.disconnect"}

    async def send(message: Message) -> None:
        raise AssertionError(message)

    metrics = Metrics()
    scope: Scope = {"type": "http", "method": "GET", "path": "/x"}
    await MetricsMiddleware(silent, metrics)(scope, receive, send)

    labels = {"route": UNMATCHED, "status": "499"}
    assert metrics.registry.get_sample_value(REQUESTS, labels) == 1
    assert metrics.registry.get_sample_value(IN_FLIGHT) == 0


async def test_a_non_http_scope_is_passed_through_and_not_counted() -> None:
    seen: list[str] = []

    async def inner(scope: Scope, receive: Receive, send: Send) -> None:
        seen.append(scope["type"])

    async def receive() -> Message:
        return {"type": "lifespan.startup"}

    async def send(message: Message) -> None:
        del message

    metrics = Metrics()
    await MetricsMiddleware(inner, metrics)({"type": "lifespan"}, receive, send)

    assert seen == ["lifespan"]
    assert metrics.registry.get_sample_value(f"{DURATION}_count", {"route": UNMATCHED}) is None


# --- one registry per app ------------------------------------------------------------------------


async def test_two_apps_in_one_process_count_separately(
    checks: ReadinessChecks, make_client: ClientFactory
) -> None:
    first = create_app(Settings(), checks)
    second = create_app(Settings(), checks)

    async with make_client(first) as client:
        await client.get("/nope")
        first_text = await scrape(client)
    async with make_client(second) as client:
        second_text = await scrape(client)

    assert requests(first_text) == {(UNMATCHED, "404"): 1.0}
    assert requests(second_text) == {}
