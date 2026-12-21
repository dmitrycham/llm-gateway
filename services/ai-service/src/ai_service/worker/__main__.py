"""Entry point: ``python -m ai_service.worker``."""

import asyncio
import logging
import sys

from opentelemetry.trace import TracerProvider
from pydantic import ValidationError

from ai_service.gateway.embeddings import HttpEmbeddingClient
from ai_service.gateway.http import new_http_client
from ai_service.indexing.handler import IndexingHandler
from ai_service.indexing.source import FilesystemSourceReader
from ai_service.telemetry import configure_tracing, flush
from ai_service.worker.handler import describe_exception
from ai_service.worker.runner import serve
from ai_service.worker.settings import WorkerSettings

logger = logging.getLogger("ai_service.worker")


async def run(settings: WorkerSettings) -> None:
    """Serve until the shutdown, then export the spans that are left."""
    tracer_provider = configure_tracing(default_service_name="ai-worker")
    try:
        await _serve(settings, tracer_provider)
    finally:
        # The last job has ended and its row is written. With an unreachable collector this
        # can take longer than the margin of the grace period (stop_grace_period in
        # compose.yaml). That is accepted: the worker can be killed here only when it also
        # needed its whole shutdown budget, and then only spans are lost.
        flush(tracer_provider)


async def _serve(settings: WorkerSettings, tracer_provider: TracerProvider) -> None:
    """Serve with the indexing handler, or without any if there is no documents directory."""
    directory = settings.documents_dir
    token = settings.gateway_service_token
    provider = settings.embedding_provider
    # WorkerSettings requires the other two with the directory; here they only narrow types.
    if directory is None or token is None or provider is None:
        # Claiming without a handler would fail real jobs: the worker then only reaps.
        await serve(settings, None)
        return
    async with new_http_client(settings.embedding_timeout_s, tracer_provider) as client:
        handler = IndexingHandler(
            FilesystemSourceReader(directory),
            HttpEmbeddingClient(client, base_url=settings.gateway_url, token=token),
            provider=provider,
            batch_size=settings.embedding_batch_size,
            embedding_timeout_s=settings.embedding_timeout_s,
            chunk_max_tokens=settings.chunk_max_tokens,
            chunk_overlap_tokens=settings.chunk_overlap_tokens,
        )
        await serve(settings, handler)


def main() -> int:
    logging.basicConfig(
        level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s"
    )
    # A line per request at INFO; the handler logs each batch itself.
    logging.getLogger("httpx").setLevel(logging.WARNING)
    try:
        settings = WorkerSettings()
    except ValidationError as exc:
        logger.critical("invalid settings: %s", exc)
        return 2
    try:
        asyncio.run(run(settings))
    except BaseException as exc:
        # Not a traceback: it would print exception messages (ai_service.worker.handler).
        # BaseException: a task group may raise a BaseExceptionGroup.
        logger.critical("worker crashed: %s", describe_exception(exc))
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
