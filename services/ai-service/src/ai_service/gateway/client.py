"""The interface the RAG service and worker use to reach models (ADR-003)."""

from typing import Protocol

from ai_service.gateway.models import (
    ChatRequest,
    ChatResult,
    EmbeddingResult,
    EmbedRequest,
    LookupRequest,
)


class EmbeddingClient(Protocol):
    """The embedding calls alone: all that the indexing worker needs.

    Implementations must not retry or fall back: the gateway owns both,
    and a Python-side retry could pay for the same call twice.
    Failures are raised as ``GatewayError`` subclasses.
    """

    async def embed(self, request: EmbedRequest) -> EmbeddingResult: ...


class GatewayClient(EmbeddingClient, Protocol):
    """All model calls go through the Go Gateway, under the rules of ``EmbeddingClient``."""

    async def chat(self, request: ChatRequest) -> ChatResult: ...

    async def lookup(self, request: LookupRequest) -> ChatResult | None:
        """Return the stored result of the key. None: there is none, so run the pipeline."""
        ...
