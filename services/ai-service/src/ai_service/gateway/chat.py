"""The whole gateway client: chat calls, the lookup of a stored answer, and embeddings.

``POST /internal/v1/chat/completions`` and ``GET /internal/v1/generations/lookup``
(gateway.yaml, ADR-009).
"""

from typing import Final

import httpx
from pydantic import SecretStr, ValidationError

from ai_service.gateway.embeddings import (
    GatewayTransport,
    HttpEmbeddingClient,
    unexpected_response,
)
from ai_service.gateway.errors import GatewayError
from ai_service.gateway.models import (
    ChatRequest,
    ChatResult,
    EmbeddingResult,
    EmbedRequest,
    IdempotencyHashes,
    LookupRequest,
)

HEADER_SITE_ID: Final = "X-Site-ID"
HEADER_KEY_HASH: Final = "X-Idempotency-Key-Hash"
HEADER_REQUEST_HASH: Final = "X-Idempotency-Request-Hash"
CHAT_PATH: Final = "/internal/v1/chat/completions"
LOOKUP_PATH: Final = "/internal/v1/generations/lookup"

_ANSWER: Final = "chat"


class _Response(ChatResult):
    # ChatResult forbids extra fields, and the contract has one more. It also always says
    # whether the answer is a replay.
    replayed: bool
    request_id: str


class HttpGatewayClient:
    """Implements ``GatewayClient``. One request per call, never a retry (ADR-003)."""

    def __init__(self, client: httpx.AsyncClient, *, base_url: str, token: SecretStr) -> None:
        self._transport = GatewayTransport(client, base_url=base_url, token=token)
        self._embeddings = HttpEmbeddingClient(client, base_url=base_url, token=token)

    async def embed(self, request: EmbedRequest) -> EmbeddingResult:
        return await self._embeddings.embed(request)

    async def chat(self, request: ChatRequest) -> ChatResult:
        headers: dict[str, str] = {}
        if request.site_id is not None:
            headers[HEADER_SITE_ID] = str(request.site_id)
        if request.idempotency is not None:
            headers |= _hash_headers(request.idempotency)
        content = await self._transport.send(
            "POST",
            CHAT_PATH,
            request.context,
            answer=_ANSWER,
            body=_chat_body(request),
            headers=headers,
        )
        return _parse(content, request.context.request_id)

    async def lookup(self, request: LookupRequest) -> ChatResult | None:
        try:
            content = await self._transport.send(
                "GET",
                LOOKUP_PATH,
                request.context,
                answer=_ANSWER,
                headers=_hash_headers(request.idempotency),
            )
        except GatewayError as exc:
            # Any other 404 comes from a wrong address. Taken for "no stored result", it
            # would let a retry pay again.
            if exc.status == httpx.codes.NOT_FOUND and exc.code == "not_found":
                return None
            raise
        return _parse(content, request.context.request_id)


def _hash_headers(hashes: IdempotencyHashes) -> dict[str, str]:
    return {HEADER_KEY_HASH: hashes.key_hash, HEADER_REQUEST_HASH: hashes.request_hash}


def _chat_body(request: ChatRequest) -> dict[str, object]:
    """The fields of the contract, and only those that are set: the gateway refuses others.

    ``temperature`` is never sent. The gateway refuses it for a model that does not support
    it, such as the Claude models, so a change of the model would fail every call.
    """
    body: dict[str, object] = {
        "operation": request.operation.value,
        "messages": [{"role": m.role, "content": m.content} for m in request.messages],
        "max_output_tokens": request.max_output_tokens,
    }
    if request.client_metadata is not None:
        body["client_metadata"] = request.client_metadata
    return body


def _parse(content: bytes, request_id: str) -> ChatResult:
    try:
        answer = _Response.model_validate_json(content)
    except ValidationError:
        raise unexpected_response(request_id, _ANSWER) from None
    return ChatResult(
        content=answer.content,
        provider=answer.provider,
        model=answer.model,
        usage=answer.usage,
        usage_source=answer.usage_source,
        finish_reason=answer.finish_reason,
        latency_ms=answer.latency_ms,
        replayed=answer.replayed,
        client_metadata=answer.client_metadata,
    )
