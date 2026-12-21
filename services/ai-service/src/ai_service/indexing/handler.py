"""The job handler that indexes a document version: read, chunk, embed, activate (spec §8.2).

``process`` commits its progress in short transactions, so a retry goes on where the last
attempt stopped: it keeps the chunks, and embeds only those without a vector. The version
becomes searchable in ``activate`` alone, in the transaction that completes the job.

The log gets ids, counts and error codes. Never a chunk, a title, a path or the message of a
gateway error.
"""

import asyncio
import logging
import uuid
from collections.abc import Sequence

from ai_service.db import workspace_transaction
from ai_service.gateway.client import EmbeddingClient
from ai_service.gateway.errors import GatewayBudgetExceededError, GatewayError
from ai_service.gateway.models import CallContext, EmbeddingResult, EmbedRequest, Operation
from ai_service.indexing import store
from ai_service.indexing.chunker import Chunk, chunk_text
from ai_service.indexing.source import SourceReader, decode_source
from ai_service.indexing.store import EmbeddingProfile, SourceVersion, StoredChunk
from ai_service.queue import Job
from ai_service.request_context import current_request_id
from ai_service.worker.handler import (
    Activate,
    Conn,
    FinalJobError,
    JobError,
    JobErrorCode,
    RetryableJobError,
)

logger = logging.getLogger(__name__)


class IndexingHandler:
    """Implements ``JobHandler``. ``provider`` picks the embedding profile."""

    def __init__(
        self,
        reader: SourceReader,
        embedder: EmbeddingClient,
        *,
        provider: str,
        batch_size: int,
        embedding_timeout_s: float,
        chunk_max_tokens: int,
        chunk_overlap_tokens: int,
    ) -> None:
        self._reader = reader
        self._embedder = embedder
        self._provider = provider
        self._batch_size = batch_size
        self._embedding_timeout_s = embedding_timeout_s
        self._chunk_max_tokens = chunk_max_tokens
        self._chunk_overlap_tokens = chunk_overlap_tokens

    async def process(self, conn: Conn, job: Job) -> Activate:
        async def activate(ending_conn: Conn) -> None:
            await store.activate(ending_conn, job)

        async with workspace_transaction(conn, job.workspace_id):
            version = await store.load_version(conn, job)
            if version.deleted:
                logger.info("job %s: the document is deleted, nothing to index", job.id)
                return activate
            profile = await store.load_profile(conn, self._provider)
            if profile is None:
                logger.error(
                    "job %s: the provider %r does not have exactly one embedding profile",
                    job.id,
                    self._provider,
                )
                raise RetryableJobError(JobErrorCode.EMBEDDING_PROFILE_MISMATCH)
            await store.mark_indexing(conn, job)
            chunked = await store.has_chunks(conn, job)

        # No transaction is open during a file read, the chunking or a gateway call.
        if not chunked:
            await self._save_chunks(conn, job, version)
        while batch := await self._next_batch(conn, job, profile):
            await self._embed(conn, job, profile, batch)
        return activate

    async def _save_chunks(self, conn: Conn, job: Job, version: SourceVersion) -> None:
        data = await self._reader.read(version.storage_path)
        chunks = await asyncio.to_thread(self._chunk, data, version.content_hash)
        async with workspace_transaction(conn, job.workspace_id):
            saved = await store.insert_chunks(conn, job, chunks, fts_config=version.fts_config)
        if saved:
            logger.info("job %s: %d chunks", job.id, len(chunks))
        else:
            logger.info("job %s: another attempt has saved the chunks", job.id)

    def _chunk(self, data: bytes, content_hash: bytes) -> list[Chunk]:
        chunks = chunk_text(
            decode_source(data, content_hash),
            max_tokens=self._chunk_max_tokens,
            overlap_tokens=self._chunk_overlap_tokens,
        )
        if not chunks:
            raise FinalJobError(JobErrorCode.EMPTY_DOCUMENT)
        return chunks

    async def _next_batch(
        self, conn: Conn, job: Job, profile: EmbeddingProfile
    ) -> list[StoredChunk]:
        async with workspace_transaction(conn, job.workspace_id):
            return await store.chunks_to_embed(
                conn, job, profile_id=profile.id, limit=self._batch_size
            )

    async def _embed(
        self, conn: Conn, job: Job, profile: EmbeddingProfile, batch: Sequence[StoredChunk]
    ) -> None:
        # The job's ID, shared by all its batches (ADR-001). The HTTP client sends that one
        # anyway: a new ID per batch would be in this log but never reach the gateway.
        request_id = current_request_id() or str(uuid.uuid4())
        request = EmbedRequest(
            context=CallContext.with_timeout(
                job.workspace_id, request_id, self._embedding_timeout_s
            ),
            operation=Operation.EMBED_DOCUMENT,
            texts=[chunk.content for chunk in batch],
        )
        try:
            result = await self._embedder.embed(request)
        except GatewayError as exc:
            logger.warning("job %s: request %s: gateway error %s", job.id, request_id, exc.code)
            raise _job_error(exc) from exc
        if not _matches(result, profile):
            # All of it configuration, none of it document text.
            logger.error(
                "job %s: request %s: the gateway embeds with %s/%s (%d dimensions),"
                " but profile %d is %s/%s (%d dimensions)",
                job.id,
                request_id,
                result.provider,
                result.model,
                result.dimensions,
                profile.id,
                profile.provider,
                profile.model,
                profile.dimensions,
            )
            raise RetryableJobError(JobErrorCode.EMBEDDING_PROFILE_MISMATCH)
        async with workspace_transaction(conn, job.workspace_id):
            await store.insert_embeddings(
                conn, job, profile_id=profile.id, chunks=batch, vectors=result.vectors
            )
        logger.info("job %s: request %s: embedded %d chunks", job.id, request_id, len(batch))


def _matches(result: EmbeddingResult, profile: EmbeddingProfile) -> bool:
    # EmbeddingResult has checked each vector against its dimensions.
    return (result.provider, result.model, result.dimensions) == (
        profile.provider,
        profile.model,
        profile.dimensions,
    )


def _job_error(exc: GatewayError) -> JobError:
    """Classify by status, and not by ``exc.retryable``.

    That flag speaks about repeating a paid call at once, so it is false for a timeout or an
    outage after the request was sent. The queue tries again later, with a backoff.
    """
    if isinstance(exc, GatewayBudgetExceededError) or exc.status == 402:
        return FinalJobError(JobErrorCode.BUDGET_EXCEEDED)
    if exc.status is not None and 400 <= exc.status < 500 and exc.status != 429:
        # A wrong token or a batch above the gateway's limit. Retryable: a quick fix of the
        # configuration saves the job.
        return RetryableJobError(JobErrorCode.EMBEDDING_REJECTED)
    return RetryableJobError(JobErrorCode.EMBEDDING_UNAVAILABLE)
