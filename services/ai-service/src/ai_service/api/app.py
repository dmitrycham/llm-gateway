"""FastAPI application factory.

Run with ``uvicorn ai_service.api.app:create_app --factory``.
"""

from collections.abc import AsyncIterator
from contextlib import asynccontextmanager

from fastapi import FastAPI
from opentelemetry.instrumentation.fastapi import FastAPIInstrumentor
from opentelemetry.trace import TracerProvider

from ai_service.api.errors import install_error_handlers
from ai_service.api.health import ReadinessChecks, build_health_router, checks_from_settings
from ai_service.api.request_id import RequestIdMiddleware
from ai_service.api.settings import Settings
from ai_service.gateway.http import new_http_client
from ai_service.telemetry import configure_tracing, flush


def create_app(
    settings: Settings | None = None,
    checks: ReadinessChecks | None = None,
    tracer_provider: TracerProvider | None = None,
) -> FastAPI:
    """Build the app. ``tracer_provider`` is for tests; by default the global one is set up."""
    settings = settings or Settings()
    provider = tracer_provider or configure_tracing()
    # Created here, not in the lifespan, because the readiness checks need it now. httpx
    # opens connections on first use, so no event loop is needed yet.
    http_client = new_http_client(settings.readiness_timeout_s, provider)

    @asynccontextmanager
    async def lifespan(_: FastAPI) -> AsyncIterator[None]:
        try:
            yield
        finally:
            await http_client.aclose()
            flush(provider)

    app = FastAPI(
        title="AI Service internal API",
        version="0.1.0",
        # Internal service: no docs UI and no schema route. internal-ai.yaml is the source
        # of truth (ADR-005); a schema export for the contract check uses app.openapi().
        docs_url=None,
        redoc_url=None,
        openapi_url=None,
        lifespan=lifespan,
    )
    app.add_middleware(RequestIdMiddleware)
    install_error_handlers(app)
    app.include_router(
        build_health_router(
            checks or checks_from_settings(settings, http_client),
            timeout_s=settings.readiness_timeout_s,
        )
    )
    # Wraps the whole middleware stack, so RequestIdMiddleware runs inside the server span.
    # /live is never traced; untraced /ready probes are dropped by the sampler. The ASGI
    # send/receive spans add nothing for these endpoints and would lack request_id.
    FastAPIInstrumentor.instrument_app(
        app,
        tracer_provider=provider,
        excluded_urls="/internal/health/live",
        exclude_spans=["receive", "send"],
    )
    return app
