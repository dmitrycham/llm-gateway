"""The steps of one answer: lookup, profile, embedding, search, generation, citation check.

The gateway owns the stored answers (ADR-009) and every retry (ADR-003), so nothing here calls
it twice for one step. No database connection is held during a gateway call: the pool is
small, and a model can take a minute.

The log gets IDs and configuration. Never the question, the history or document text.
"""

import logging
import uuid
from collections.abc import Iterator, Sequence
from contextlib import contextmanager
from dataclasses import dataclass, field
from time import monotonic
from typing import Final, Literal

from psycopg_pool import AsyncConnectionPool
from pydantic import ValidationError

from ai_service.answering import retrieval
from ai_service.answering.citations import CheckedAnswer, SourceMap, check_citations
from ai_service.answering.prompt import build_messages, search_text, select_chunks, source_map
from ai_service.answering.store import FoundChunk
from ai_service.db import workspace_transaction
from ai_service.gateway.client import GatewayClient
from ai_service.gateway.errors import GatewayError
from ai_service.gateway.models import (
    CallContext,
    ChatMessage,
    ChatRequest,
    ChatResult,
    EmbeddingResult,
    EmbedRequest,
    IdempotencyHashes,
    LookupRequest,
    Operation,
    Usage,
)
from ai_service.indexing import store as indexing_store
from ai_service.indexing.store import EmbeddingProfile
from ai_service.worker.handler import Conn

logger = logging.getLogger(__name__)

type Step = Literal["lookup", "embed_query", "generate", "citations"]


class AnswerError(Exception):
    """A gateway call of the answer failed."""

    def __init__(self, step: Step, error: GatewayError) -> None:
        super().__init__(f"{step}: {error.code}")
        self.step = step
        self.error = error


class EmbeddingProfileError(Exception):
    """The provider has no single profile, or the gateway embeds with another model."""


@dataclass(frozen=True, slots=True)
class Question:
    context: CallContext
    site_id: uuid.UUID
    idempotency: IdempotencyHashes
    message: str = field(repr=False)
    # Oldest first, without a system message.
    history: Sequence[ChatMessage] = field(repr=False)


@dataclass(frozen=True, slots=True)
class Tokens:
    input_tokens: int = 0
    output_tokens: int = 0

    @classmethod
    def of(cls, usage: Usage) -> "Tokens":
        # The whole input: the providers count the cached part apart (spec §6.3).
        return cls(
            usage.input_tokens + usage.cache_write_tokens + usage.cache_read_tokens,
            usage.output_tokens,
        )

    def __add__(self, other: "Tokens") -> "Tokens":
        return Tokens(
            self.input_tokens + other.input_tokens, self.output_tokens + other.output_tokens
        )


@dataclass(frozen=True, slots=True)
class Answer:
    checked: CheckedAnswer
    # The size of the source map.
    sources: int
    replayed: bool
    provider: str
    model: str
    finish_reason: str
    # Of the generation that made the text, and of the calls that this request made.
    answer_usage: Tokens
    request_usage: Tokens
    # 0 for a step that did not run.
    retrieval_ms: int
    llm_ms: int


NO_TOKENS: Final = Tokens()


def elapsed_ms(since: float) -> int:
    return round((monotonic() - since) * 1000)


class AnswerService:
    """``provider`` picks the embedding profile, as in the indexing worker."""

    def __init__(
        self,
        pool: AsyncConnectionPool[Conn],
        gateway: GatewayClient,
        *,
        provider: str,
        top_n: int,
        context_max_tokens: int,
        max_output_tokens: int,
    ) -> None:
        self._pool = pool
        self._gateway = gateway
        self._provider = provider
        self._top_n = top_n
        self._context_max_tokens = context_max_tokens
        self._max_output_tokens = max_output_tokens

    async def answer(self, question: Question) -> Answer:
        """Raises ``AnswerError`` and ``EmbeddingProfileError``; a database error comes through."""
        # Before anything is paid for. Its error ends the request: going on could pay for an
        # answer that is already stored.
        with _failing_as("lookup"):
            stored = await self._gateway.lookup(
                LookupRequest(context=question.context, idempotency=question.idempotency)
            )
        if stored is not None:
            return _checked(stored, request_usage=NO_TOKENS)

        started = monotonic()
        embedding, chunks = await self._retrieve(question)
        retrieval_ms = elapsed_ms(started)

        started = monotonic()
        # Without chunks too: the contract wants the provider and the model of every answer, and
        # the stored result makes a retry free.
        with _failing_as("generate"):
            result = await self._gateway.chat(self._chat_request(question, chunks))
        llm_ms = elapsed_ms(started)

        request_usage = Tokens.of(embedding.usage)
        if not result.replayed:
            request_usage += Tokens.of(result.usage)
        return _checked(
            result, request_usage=request_usage, retrieval_ms=retrieval_ms, llm_ms=llm_ms
        )

    async def _retrieve(self, question: Question) -> tuple[EmbeddingResult, list[FoundChunk]]:
        context = question.context
        # First the profile: without it, the embedding would be paid for nothing.
        async with (
            self._pool.connection() as conn,
            workspace_transaction(conn, context.workspace_id),
        ):
            profile = await indexing_store.load_profile(conn, self._provider)
        if profile is None:
            logger.error(
                "request %s: the provider %r does not have exactly one embedding profile",
                context.request_id,
                self._provider,
            )
            raise EmbeddingProfileError

        # Both channels search for the same text: the one that is embedded.
        text = search_text(question.message, question.history)
        with _failing_as("embed_query"):
            embedding = await self._gateway.embed(
                EmbedRequest(context=context, operation=Operation.EMBED_QUERY, texts=[text])
            )
        _check_profile(embedding, profile, context.request_id)

        async with (
            self._pool.connection() as conn,
            workspace_transaction(conn, context.workspace_id),
        ):
            found = await retrieval.search(
                conn,
                context.workspace_id,
                profile_id=profile.id,
                query=embedding.vectors[0],
                text=text,
                limit=self._top_n,
            )
        return embedding, select_chunks(found, max_tokens=self._context_max_tokens)

    def _chat_request(self, question: Question, chunks: Sequence[FoundChunk]) -> ChatRequest:
        return ChatRequest(
            context=question.context,
            operation=Operation.GENERATE,
            messages=build_messages(question.message, question.history, chunks),
            max_output_tokens=self._max_output_tokens,
            site_id=question.site_id,
            idempotency=question.idempotency,
            client_metadata=source_map(chunks).model_dump(mode="json"),
        )


@contextmanager
def _failing_as(step: Step) -> Iterator[None]:
    """Name the step of a gateway error: the error itself does not say which call it was."""
    try:
        yield
    except GatewayError as exc:
        raise AnswerError(step, exc) from None


def _check_profile(result: EmbeddingResult, profile: EmbeddingProfile, request_id: str) -> None:
    """Refuse a vector of another model: the search would give wrong results without an error."""
    # EmbeddingResult has checked each vector against its dimensions.
    if (result.provider, result.model, result.dimensions) == (
        profile.provider,
        profile.model,
        profile.dimensions,
    ):
        return
    # All of it configuration, none of it text.
    logger.error(
        "request %s: the gateway embeds with %s/%s (%d dimensions),"
        " but profile %d is %s/%s (%d dimensions)",
        request_id,
        result.provider,
        result.model,
        result.dimensions,
        profile.id,
        profile.provider,
        profile.model,
        profile.dimensions,
    )
    raise EmbeddingProfileError


def _checked(
    result: ChatResult, *, request_usage: Tokens, retrieval_ms: int = 0, llm_ms: int = 0
) -> Answer:
    """Check the citations against the source map that came back with the answer.

    Not against the one of this request: another request may have stored its answer after our
    lookup, and then the labels belong to its search.
    """
    with _failing_as("citations"):
        sources = _stored_sources(result)
    return Answer(
        checked=check_citations(result.content, sources.sources),
        sources=len(sources.sources),
        replayed=result.replayed,
        provider=result.provider,
        model=result.model,
        finish_reason=result.finish_reason,
        answer_usage=Tokens.of(result.usage),
        request_usage=request_usage,
        retrieval_ms=retrieval_ms,
        llm_ms=llm_ms,
    )


def _stored_sources(result: ChatResult) -> SourceMap:
    try:
        return SourceMap.model_validate(result.client_metadata)
    except ValidationError:
        # Without the cause, which holds parts of the map.
        raise GatewayError(
            "unexpected_response",
            "the answer has no valid source map",
            retryable=True,
        ) from None
