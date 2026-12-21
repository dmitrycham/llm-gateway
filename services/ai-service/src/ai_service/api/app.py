"""FastAPI application factory.

Run with ``uvicorn ai_service.api.app:create_app --factory``.
"""

import logging
from collections.abc import AsyncIterator
from contextlib import AsyncExitStack, asynccontextmanager
from typing import Final

from fastapi import FastAPI
from opentelemetry.instrumentation.fastapi import FastAPIInstrumentor
from opentelemetry.trace import TracerProvider
from psycopg_pool import AsyncConnectionPool

from ai_service.answering.service import AnswerService
from ai_service.api.chat import build_chat_router
from ai_service.api.documents import build_documents_router
from ai_service.api.errors import install_error_handlers
from ai_service.api.health import ReadinessChecks, build_health_router, checks_from_settings
from ai_service.api.internal import build_internal_router
from ai_service.api.metrics import Metrics, MetricsMiddleware, build_metrics_router
from ai_service.api.request_id import RequestIdMiddleware
from ai_service.api.settings import Settings
from ai_service.documents.storage import DocumentStorage
from ai_service.documents.upload import DocumentUploader
from ai_service.gateway.chat import HttpGatewayClient
from ai_service.gateway.client import GatewayClient
from ai_service.gateway.http import new_http_client
from ai_service.telemetry import configure_tracing, flush, without_exception_text
from ai_service.worker.handler import Conn

logger = logging.getLogger(__name__)

# How long a request waits for a free connection before it is 503.
POOL_TIMEOUT_S: Final = 5.0
# The pool doubles its wait between failed connects up to this time, and starts again at the
# next request. Its default of 5 minutes could keep the service not ready for minutes after
# the database is back.
POOL_RECONNECT_TIMEOUT_S: Final = 15.0


def _new_pool(url: str, max_size: int) -> AsyncConnectionPool[Conn]:
    """Return a closed pool; it needs no event loop yet."""
    return AsyncConnectionPool(
        url,
        # autocommit: every transaction is an explicit block, as in the worker.
        kwargs={"autocommit": True, "application_name": "ai-service"},
        min_size=1,
        max_size=max_size,
        open=False,
        # A connection that broke while it was idle is replaced, not handed out.
        check=AsyncConnectionPool.check_connection,
        timeout=POOL_TIMEOUT_S,
        reconnect_timeout=POOL_RECONNECT_TIMEOUT_S,
    )


def _new_uploader(
    settings: Settings, pool: AsyncConnectionPool[Conn] | None
) -> DocumentUploader | None:
    # Settings requires the database URL with the directory.
    if settings.documents_dir is None or pool is None:
        return None
    return DocumentUploader(
        pool,
        DocumentStorage(settings.documents_dir),
        max_active_jobs=settings.upload_max_active_jobs,
    )


def _new_answer_service(
    settings: Settings, pool: AsyncConnectionPool[Conn] | None, gateway: GatewayClient | None
) -> AnswerService | None:
    # Settings requires the database URL and the provider with the gateway's token.
    if gateway is None or pool is None or settings.embedding_provider is None:
        return None
    return AnswerService(
        pool,
        gateway,
        provider=settings.embedding_provider,
        top_n=settings.context_top_n,
        context_max_tokens=settings.context_max_tokens,
        max_output_tokens=settings.answer_max_output_tokens,
    )


def create_app(
    settings: Settings | None = None,
    checks: ReadinessChecks | None = None,
    tracer_provider: TracerProvider | None = None,
    pool: AsyncConnectionPool[Conn] | None = None,
    gateway: GatewayClient | None = None,
) -> FastAPI:
    """Build the app.

    ``tracer_provider``, ``pool`` and ``gateway`` are for tests. By default the global provider
    is set up, the pool comes from ``settings.database_url``, and the gateway client from
    ``settings.gateway_service_token``.
    """
    settings = settings or Settings()
    if pool is None and settings.database_url is not None:
        pool = _new_pool(settings.database_url, settings.db_pool_max_size)
    provider = tracer_provider or configure_tracing()
    # Created here, not in the lifespan, because the readiness checks need it now. httpx
    # opens connections on first use, so no event loop is needed yet.
    http_clients = [new_http_client(settings.readiness_timeout_s, provider)]
    if gateway is None and settings.gateway_service_token is not None:
        # A client of its own: a model call takes far longer than a readiness check.
        gateway_http_client = new_http_client(settings.max_deadline_ms / 1000, provider)
        http_clients.append(gateway_http_client)
        gateway = HttpGatewayClient(
            gateway_http_client,
            base_url=settings.gateway_url,
            token=settings.gateway_service_token,
        )

    @asynccontextmanager
    async def lifespan(_: FastAPI) -> AsyncIterator[None]:
        if settings.internal_api_token is None:
            logger.warning(
                "AI_SERVICE_INTERNAL_API_TOKEN is not set: every /internal/v1/* request is 401"
            )
        # Runs every callback at the end, the last one first, also when another one fails.
        async with AsyncExitStack() as stack:
            stack.callback(flush, provider)
            for client in http_clients:
                stack.push_async_callback(client.aclose)
            if pool is not None:
                stack.push_async_callback(pool.close)
                # Without wait: the service starts, and answers /live, while PostgreSQL is down.
                await pool.open()
            yield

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
    metrics = Metrics()
    app.add_middleware(RequestIdMiddleware)
    # Added last, so it runs outside RequestIdMiddleware.
    app.add_middleware(MetricsMiddleware, metrics=metrics)
    install_error_handlers(app)
    app.include_router(build_metrics_router(metrics))
    app.include_router(
        build_health_router(
            checks or checks_from_settings(settings, http_clients[0], pool),
            timeout_s=settings.readiness_timeout_s,
        )
    )
    internal = build_internal_router(settings.internal_api_token)
    internal.include_router(
        build_documents_router(
            _new_uploader(settings, pool),
            max_file_bytes=settings.upload_max_bytes,
            max_deadline_ms=settings.max_deadline_ms,
        )
    )
    internal.include_router(
        build_chat_router(
            _new_answer_service(settings, pool, gateway),
            history_max_messages=settings.history_max_messages,
            max_deadline_ms=settings.max_deadline_ms,
        )
    )
    app.include_router(internal)
    # Wraps the whole middleware stack, so RequestIdMiddleware runs inside the server span.
    # /live and /metrics are never traced; untraced /ready probes are dropped by the sampler.
    # The ASGI send/receive spans add nothing for these endpoints and would lack request_id.
    FastAPIInstrumentor.instrument_app(
        app,
        # An unhandled exception reaches the server span only as its type.
        tracer_provider=without_exception_text(provider),
        # A comma-separated list of regular expressions.
        excluded_urls="/internal/health/live,/metrics$",
        exclude_spans=["receive", "send"],
    )
    return app
