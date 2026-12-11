"""Embedding calls to the Go Gateway: ``POST /internal/v1/embeddings`` (gateway.yaml)."""

import asyncio
from typing import Final

import httpx
from pydantic import ConfigDict, SecretStr, ValidationError

from ai_service.gateway.errors import (
    GatewayError,
    GatewayTimeoutError,
    GatewayUnavailableError,
    error_from_response,
)
from ai_service.gateway.models import EmbeddingResult, EmbedRequest

HEADER_WORKSPACE_ID: Final = "X-Workspace-ID"
EMBEDDINGS_PATH: Final = "/internal/v1/embeddings"

# Raised before the request was sent, so the gateway cannot have started a paid call.
_NOT_SENT: Final = (httpx.ConnectError, httpx.ConnectTimeout, httpx.PoolTimeout)


class _Response(EmbeddingResult):
    # EmbeddingResult forbids extra fields, and the contract has one more. No NaN or
    # infinity: pgvector cannot store them.
    model_config = ConfigDict(allow_inf_nan=False)

    request_id: str


class HttpEmbeddingClient:
    """Implements ``EmbeddingClient``. One request per call, never a retry (ADR-003).

    Its own errors carry fixed messages and no cause: a pydantic error quotes the answer it
    could not parse.
    """

    def __init__(self, client: httpx.AsyncClient, *, base_url: str, token: SecretStr) -> None:
        self._client = client
        # Parsed here, so a malformed host fails at start-up and not in every job.
        self._url = httpx.URL(base_url).join(EMBEDDINGS_PATH)
        self._token = token

    async def embed(self, request: EmbedRequest) -> EmbeddingResult:
        context = request.context
        headers = {
            "Authorization": f"Bearer {self._token.get_secret_value()}",
            HEADER_WORKSPACE_ID: str(context.workspace_id),
            **context.headers(),
        }
        # Exactly these two fields: the gateway answers 422 to any other.
        body = {"operation": request.operation.value, "texts": request.texts}
        try:
            # httpx limits each operation (connect, one read), not the whole call.
            async with asyncio.timeout(context.remaining_ms() / 1000):
                response = await self._client.post(self._url, json=body, headers=headers)
        except TimeoutError:
            raise GatewayTimeoutError(
                "timeout",
                "no answer from the gateway before the deadline",
                # The gateway may have paid for the call already.
                retryable=False,
                request_id=context.request_id,
            ) from None
        except httpx.TransportError as exc:
            raise GatewayUnavailableError(
                "gateway_unavailable",
                "the connection to the gateway failed",
                retryable=isinstance(exc, _NOT_SENT),
                request_id=context.request_id,
            ) from None
        except httpx.DecodingError:
            raise _unexpected_response(context.request_id) from None
        if not response.is_success:
            raise error_from_response(
                response.status_code, response.content, response.headers.get("Retry-After")
            )
        return _parse(response.content, texts=len(request.texts), request_id=context.request_id)


def _parse(content: bytes, *, texts: int, request_id: str) -> EmbeddingResult:
    try:
        answer = _Response.model_validate_json(content)
    except ValidationError:
        raise _unexpected_response(request_id) from None
    # A vector belongs to a text by its position, so a wrong number makes all of them useless.
    if len(answer.vectors) != texts:
        raise _unexpected_response(request_id)
    return EmbeddingResult(
        vectors=answer.vectors,
        provider=answer.provider,
        model=answer.model,
        dimensions=answer.dimensions,
        usage=answer.usage,
        usage_source=answer.usage_source,
    )


def _unexpected_response(request_id: str) -> GatewayError:
    return GatewayError(
        "unexpected_response",
        "the gateway's answer is not a valid embeddings response",
        retryable=True,
        request_id=request_id,
    )
