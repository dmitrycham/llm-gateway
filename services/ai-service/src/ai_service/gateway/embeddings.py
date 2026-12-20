"""Embedding calls to the Go Gateway: ``POST /internal/v1/embeddings`` (gateway.yaml).

``GatewayTransport`` is here too: the part that every call to the gateway shares.
"""

import asyncio
from collections.abc import Mapping
from typing import Final

import httpx
from pydantic import ConfigDict, SecretStr, ValidationError

from ai_service.gateway.errors import (
    GatewayError,
    GatewayTimeoutError,
    GatewayUnavailableError,
    error_from_response,
)
from ai_service.gateway.models import CallContext, EmbeddingResult, EmbedRequest

HEADER_WORKSPACE_ID: Final = "X-Workspace-ID"
EMBEDDINGS_PATH: Final = "/internal/v1/embeddings"

_ANSWER: Final = "embeddings"

# Raised before the request was sent, so the gateway cannot have started a paid call.
_NOT_SENT: Final = (httpx.ConnectError, httpx.ConnectTimeout, httpx.PoolTimeout)


class GatewayTransport:
    """One request per call, never a retry (ADR-003), and a typed error for every failure.

    Its own errors carry fixed messages and no cause: those of httpx and pydantic can quote
    the request or the answer.
    """

    def __init__(self, client: httpx.AsyncClient, *, base_url: str, token: SecretStr) -> None:
        self._client = client
        # Parsed here, so a malformed host fails at start-up and not in every call.
        self._base_url = httpx.URL(base_url)
        self._token = token

    async def send(
        self,
        method: str,
        path: str,
        context: CallContext,
        *,
        answer: str,
        body: Mapping[str, object] | None = None,
        headers: Mapping[str, str] | None = None,
    ) -> bytes:
        """Return the body of a 2xx answer.

        ``answer`` names the expected answer in an error. ``headers`` are sent on top of those
        that every call has.
        """
        all_headers = {
            "Authorization": f"Bearer {self._token.get_secret_value()}",
            HEADER_WORKSPACE_ID: str(context.workspace_id),
            **context.headers(),
            **(headers or {}),
        }
        try:
            # httpx limits each operation (connect, one read), not the whole call.
            async with asyncio.timeout(context.remaining_ms() / 1000):
                response = await self._client.request(
                    method, self._base_url.join(path), json=body, headers=all_headers
                )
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
            raise unexpected_response(context.request_id, answer) from None
        if not response.is_success:
            raise error_from_response(
                response.status_code, response.content, response.headers.get("Retry-After")
            )
        return response.content


def unexpected_response(request_id: str, answer: str) -> GatewayError:
    return GatewayError(
        "unexpected_response",
        f"the gateway's answer is not a valid {answer} response",
        retryable=True,
        request_id=request_id,
    )


class _Response(EmbeddingResult):
    # EmbeddingResult forbids extra fields, and the contract has one more. No NaN or
    # infinity: pgvector cannot store them.
    model_config = ConfigDict(allow_inf_nan=False)

    request_id: str


class HttpEmbeddingClient:
    """Implements ``EmbeddingClient`` with a ``GatewayTransport``."""

    def __init__(self, client: httpx.AsyncClient, *, base_url: str, token: SecretStr) -> None:
        self._transport = GatewayTransport(client, base_url=base_url, token=token)

    async def embed(self, request: EmbedRequest) -> EmbeddingResult:
        request_id = request.context.request_id
        content = await self._transport.send(
            "POST",
            EMBEDDINGS_PATH,
            request.context,
            answer=_ANSWER,
            # Exactly these two fields: the gateway answers 422 to any other.
            body={"operation": request.operation.value, "texts": request.texts},
        )
        return _parse(content, texts=len(request.texts), request_id=request_id)


def _parse(content: bytes, *, texts: int, request_id: str) -> EmbeddingResult:
    try:
        answer = _Response.model_validate_json(content)
    except ValidationError:
        raise unexpected_response(request_id, _ANSWER) from None
    # A vector belongs to a text by its position, so a wrong number makes all of them useless.
    if len(answer.vectors) != texts:
        raise unexpected_response(request_id, _ANSWER)
    return EmbeddingResult(
        vectors=answer.vectors,
        provider=answer.provider,
        model=answer.model,
        dimensions=answer.dimensions,
        usage=answer.usage,
        usage_source=answer.usage_source,
    )
