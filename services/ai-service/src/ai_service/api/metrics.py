"""Prometheus metrics of the HTTP API (ADR-011), served as ``GET /metrics``.

The whole listener is internal, so the route needs no token, like the health probes.

Every label value is bounded: ``route`` is the method and the path template of a registered
route, or ``unmatched``. No ID, path value or client-chosen method ever becomes a label.
"""

import time
from collections.abc import Sequence
from http import HTTPStatus
from typing import Final

from fastapi import APIRouter, Response
from fastapi.routing import iter_route_contexts
from prometheus_client import (
    CONTENT_TYPE_LATEST,
    CollectorRegistry,
    Counter,
    Gauge,
    GCCollector,
    Histogram,
    PlatformCollector,
    ProcessCollector,
    generate_latest,
)
from starlette.routing import BaseRoute
from starlette.types import ASGIApp, Message, Receive, Scope, Send

from ai_service.telemetry import HEALTH_PATH_PREFIX

METRICS_PATH: Final = "/metrics"
# The route label of a request that no route serves: 404, 405, or the redirect of a trailing slash.
ROUTE_UNMATCHED: Final = "unmatched"
# The status label of a request that ended before a response started, because the client left or
# the request was cancelled. nginx's "client closed request"; the gateway uses the same value.
STATUS_CLIENT_GONE: Final = 499

# The gateway's buckets: a request may take AI_SERVICE_MAX_DEADLINE_MS, 60 s by default.
_DURATION_BUCKETS: Final = (0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60)


class Metrics:
    """The metrics of one app and their registry.

    Not the global registry: it refuses a second metric of the same name, and the tests create
    many apps in one process.
    """

    def __init__(self) -> None:
        self.registry = CollectorRegistry()
        ProcessCollector(registry=self.registry)
        PlatformCollector(registry=self.registry)
        GCCollector(registry=self.registry)
        self.requests = Counter(
            "ai_service_http_requests_total",
            "Requests by route and HTTP status. Health probes and /metrics are not counted.",
            ["route", "status"],
            registry=self.registry,
        )
        self.request_duration = Histogram(
            "ai_service_http_request_duration_seconds",
            "Time from arrival until the app has finished the request, by route.",
            ["route"],
            buckets=_DURATION_BUCKETS,
            registry=self.registry,
        )
        self.in_flight = Gauge(
            "ai_service_http_requests_in_flight",
            "Requests being served now, without health probes and /metrics.",
            registry=self.registry,
        )


class MetricsMiddleware:
    """Pure ASGI middleware, not ``BaseHTTPMiddleware``: that one buffers and breaks SSE.

    Health probes and scrapes are not counted: they come every few seconds and would hide the
    real traffic.
    """

    def __init__(self, app: ASGIApp, metrics: Metrics) -> None:
        self.app = app
        self._metrics = metrics
        self._paths: dict[int, str] | None = None

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http" or _not_counted(scope["path"]):
            await self.app(scope, receive, send)
            return

        status: int | None = None

        async def send_with_status(message: Message) -> None:
            nonlocal status
            if message["type"] == "http.response.start":
                # int: an HTTPStatus would become the label "HTTPStatus.OK".
                status = int(message["status"])
            await send(message)

        start = time.perf_counter()
        self._metrics.in_flight.inc()
        try:
            await self.app(scope, receive, send_with_status)
        except Exception:
            # ServerErrorMiddleware, outside this one, sends the 500.
            if status is None:
                status = int(HTTPStatus.INTERNAL_SERVER_ERROR)
            raise
        finally:
            self._metrics.in_flight.dec()
            # After the app, because the router sets scope["route"].
            route = self._route_label(scope)
            label = str(STATUS_CLIENT_GONE if status is None else status)
            self._metrics.requests.labels(route=route, status=label).inc()
            self._metrics.request_duration.labels(route=route).observe(time.perf_counter() - start)

    def _route_label(self, scope: Scope) -> str:
        route = scope.get("route")
        # The router also sets the route of a known path with another method (405).
        if route is None or scope["method"] not in (getattr(route, "methods", None) or ()):
            return ROUTE_UNMATCHED
        if self._paths is None:
            # On the first request: every route is registered by then.
            self._paths = _full_paths(scope["app"].routes)
        path = self._paths.get(id(route))
        return ROUTE_UNMATCHED if path is None else f"{scope['method']} {path}"


def _not_counted(path: str) -> bool:
    return path == METRICS_PATH or path.startswith(HEALTH_PATH_PREFIX)


def _full_paths(routes: Sequence[BaseRoute]) -> dict[int, str]:
    """Map the ``id`` of each route to its full path template.

    ``route.path`` lacks the prefixes of the routers that include the route.
    """
    return {
        id(context.original_route): context.path
        for context in iter_route_contexts(routes)
        if context.path is not None
    }


def build_metrics_router(metrics: Metrics) -> APIRouter:
    router = APIRouter()

    # Not in the schema: internal-ai.yaml describes the API for callers, not for Prometheus.
    @router.get(METRICS_PATH, include_in_schema=False)
    async def get_metrics() -> Response:
        return Response(
            generate_latest(metrics.registry), headers={"Content-Type": CONTENT_TYPE_LATEST}
        )

    return router
