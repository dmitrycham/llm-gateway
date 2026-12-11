"""HttpEmbeddingClient: the request it sends, and a typed error for every failure."""

import asyncio
import json
import traceback
import uuid

import httpx
import pytest
from opentelemetry.trace import NoOpTracerProvider
from pydantic import SecretStr

from ai_service.gateway import (
    CallContext,
    EmbeddingClient,
    EmbeddingResult,
    EmbedRequest,
    GatewayBudgetExceededError,
    GatewayError,
    GatewayRateLimitedError,
    GatewayTimeoutError,
    GatewayUnavailableError,
    HttpEmbeddingClient,
    Operation,
    Usage,
)
from ai_service.gateway.http import new_http_client

BASE_URL = "http://gateway.test:8081"
TOKEN = "token-marker"  # noqa: S105
TEXT = "document-marker"
# Far more than any call here takes: reaching it means a hang.
NO_HANG_S = 10.0


class Gateway:
    """Records every request and answers with ``outcome``; None never answers."""

    def __init__(self, outcome: httpx.Response | Exception | None) -> None:
        self._outcome = outcome
        self.requests: list[httpx.Request] = []
        self.arrived = asyncio.Event()

    async def handle(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        self.arrived.set()
        if self._outcome is None:
            await asyncio.Event().wait()
            raise AssertionError("the event is never set")
        if isinstance(self._outcome, Exception):
            raise self._outcome
        return self._outcome


async def embed(gateway: Gateway, request: EmbedRequest) -> EmbeddingResult:
    transport = httpx.MockTransport(gateway.handle)
    async with (
        asyncio.timeout(NO_HANG_S),
        new_http_client(NO_HANG_S, NoOpTracerProvider(), transport=transport) as http_client,
    ):
        client: EmbeddingClient = HttpEmbeddingClient(
            http_client, base_url=BASE_URL, token=SecretStr(TOKEN)
        )
        return await client.embed(request)


async def failure(gateway: Gateway, request: EmbedRequest) -> GatewayError:
    """The error of the call, checked for what no error of this client may do."""
    with pytest.raises(GatewayError) as caught:
        await embed(gateway, request)
    # ADR-003: a retry here could pay for the same call twice.
    assert len(gateway.requests) == 1
    # What a traceback in a log would print, the chained exceptions included.
    printed = "".join(traceback.format_exception(caught.value))
    for text in (str(caught.value), repr(caught.value), printed):
        assert TOKEN not in text
        assert TEXT not in text
    return caught.value


def request_for(context: CallContext, *texts: str) -> EmbedRequest:
    return EmbedRequest(context=context, operation=Operation.EMBED_DOCUMENT, texts=list(texts))


def answer(vectors: list[list[float]], /, **changes: object) -> dict[str, object]:
    """A 200 body as gateway.yaml describes it, with ``changes``."""
    return {
        "vectors": vectors,
        "provider": "mock",
        "model": "embed",
        "dimensions": 2,
        "usage": {"input_tokens": 3, "output_tokens": 0},
        "usage_source": "estimated",
        "request_id": "req-1",
        **changes,
    }


def ok(body: object) -> httpx.Response:
    # json.dumps, and not json=: one test needs NaN, which httpx refuses to write.
    return httpx.Response(200, content=json.dumps(body))


def error(status: int, code: str, *, retryable: bool) -> httpx.Response:
    body = {
        "error": {
            "message": "details",
            "type": "api_error",
            "code": code,
            "param": None,
            "retryable": retryable,
        },
        "request_id": "req-of-the-gateway",
    }
    return httpx.Response(status, json=body)


# --- The request -----------------------------------------------------------------------


async def test_sends_the_request_of_the_contract(
    call_context: CallContext, workspace_id: uuid.UUID
) -> None:
    gateway = Gateway(ok(answer([[0.1, 0.2], [0.3, 0.4]])))

    await embed(gateway, request_for(call_context, "one", "два"))

    (sent,) = gateway.requests
    assert sent.method == "POST"
    assert str(sent.url) == f"{BASE_URL}/internal/v1/embeddings"
    assert sent.headers["Content-Type"] == "application/json"
    own = {
        name: value
        for name, value in sent.headers.items()
        if name.startswith("x-") or name == "authorization"
    }
    assert own == {
        "authorization": f"Bearer {TOKEN}",
        "x-workspace-id": str(workspace_id),
        "x-request-id": "req-1",
        # The 30s of call_context minus the 2s margin.
        "x-request-deadline-ms": "28000",
    }
    # The gateway answers 422 to any other field.
    assert json.loads(sent.content) == {"operation": "embed_document", "texts": ["one", "два"]}


# --- The answer ------------------------------------------------------------------------


async def test_returns_the_vectors_in_the_order_of_the_texts(call_context: CallContext) -> None:
    vectors = [[0.5, -0.5], [1.0, 0.0], [0.25, 1e-07]]
    gateway = Gateway(ok(answer(vectors)))

    result = await embed(gateway, request_for(call_context, "a", "b", "c"))

    assert result == EmbeddingResult(
        vectors=vectors,
        provider="mock",
        model="embed",
        dimensions=2,
        usage=Usage(input_tokens=3),
        usage_source="estimated",
    )
    assert len(gateway.requests) == 1


ONE_VECTOR = [[0.1, 0.2]]


@pytest.mark.parametrize(
    "response",
    [
        ok(answer([])),
        ok(answer([[0.1, 0.2], [0.3, 0.4]])),
        ok(answer([[0.1, 0.2, 0.3]])),
        ok(answer(ONE_VECTOR, dimensions=3)),
        ok(answer([[0.1, float("nan")]])),
        ok(answer([[0.1, float("inf")]])),
        ok(answer(ONE_VECTOR, vectors=[[0.1, None]])),
        # pydantic quotes the value it cannot parse.
        ok(answer(ONE_VECTOR, vectors=f"{TEXT} {TOKEN}")),
        ok({key: value for key, value in answer(ONE_VECTOR).items() if key != "model"}),
        ok([]),
        httpx.Response(200, content=f"<html>{TEXT} {TOKEN}</html>"),
        httpx.Response(200, content=json.dumps(answer(ONE_VECTOR))[:-10]),
        httpx.Response(200),
    ],
    ids=[
        "no-vectors",
        "too-many-vectors",
        "vector-too-long",
        "declared-dimensions",
        "nan",
        "infinity",
        "null-number",
        "vectors-not-a-list",
        "missing-field",
        "not-an-object",
        "html",
        "cut-off",
        "empty",
    ],
)
async def test_invalid_answer_is_an_unexpected_response(
    call_context: CallContext, response: httpx.Response
) -> None:
    err = await failure(Gateway(response), request_for(call_context, TEXT))

    assert err.code == "unexpected_response"
    assert err.retryable is True
    assert err.request_id == "req-1"


async def test_fewer_vectors_than_texts_is_an_unexpected_response(
    call_context: CallContext,
) -> None:
    # One vector for two texts: nothing says which of them it belongs to.
    err = await failure(Gateway(ok(answer(ONE_VECTOR))), request_for(call_context, TEXT, "b"))

    assert err.code == "unexpected_response"


async def test_undecodable_answer_is_an_unexpected_response(call_context: CallContext) -> None:
    gateway = Gateway(httpx.DecodingError(f"{TEXT} {TOKEN}"))

    err = await failure(gateway, request_for(call_context, TEXT))

    assert err.code == "unexpected_response"
    assert err.retryable is True


# --- Error answers ---------------------------------------------------------------------


@pytest.mark.parametrize(
    ("status", "code", "retryable", "want"),
    [
        (400, "invalid_request", False, GatewayError),
        (401, "unauthenticated", False, GatewayError),
        (402, "budget_exceeded", False, GatewayBudgetExceededError),
        (422, "validation_failed", False, GatewayError),
        (429, "rate_limited", True, GatewayRateLimitedError),
        (502, "provider_error", False, GatewayError),
        (503, "provider_unavailable", True, GatewayUnavailableError),
        # An attempt with an unknown outcome was sent (gateway.yaml, unknownAttempt).
        (503, "provider_unavailable", False, GatewayUnavailableError),
        (504, "timeout", False, GatewayTimeoutError),
    ],
)
async def test_error_answer_becomes_a_typed_error_with_its_status(
    call_context: CallContext, status: int, code: str, retryable: bool, want: type[GatewayError]
) -> None:
    gateway = Gateway(error(status, code, retryable=retryable))

    err = await failure(gateway, request_for(call_context, TEXT))

    assert type(err) is want
    assert (err.status, err.code, err.retryable) == (status, code, retryable)
    assert err.request_id == "req-of-the-gateway"


async def test_error_answer_keeps_retry_after(call_context: CallContext) -> None:
    response = error(429, "rate_limited", retryable=True)
    response.headers["Retry-After"] = "3"

    err = await failure(Gateway(response), request_for(call_context, TEXT))

    assert err.retry_after == 3.0


@pytest.mark.parametrize("status", [401, 404, 502, 503])
async def test_error_answer_without_a_json_body_keeps_its_status(
    call_context: CallContext, status: int
) -> None:
    # A proxy, or a gateway that crashed.
    response = httpx.Response(status, content=f"<html>{TEXT} {TOKEN}</html>")

    err = await failure(Gateway(response), request_for(call_context, TEXT))

    assert (err.status, err.code) == (status, "unexpected_response")


async def test_redirect_is_an_error_and_is_not_followed(call_context: CallContext) -> None:
    # Following it would send the service token and the texts to another host.
    response = httpx.Response(307, headers={"Location": "http://elsewhere.test/"})

    err = await failure(Gateway(response), request_for(call_context, TEXT))

    assert err.status == 307


# --- No answer -------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("exc", "retryable"),
    [
        (httpx.ConnectError(f"{TEXT} {TOKEN}"), True),
        (httpx.ConnectTimeout(f"{TEXT} {TOKEN}"), True),
        (httpx.PoolTimeout(f"{TEXT} {TOKEN}"), True),
        # The request was sent, so the gateway may have paid for the call.
        (httpx.ReadTimeout(f"{TEXT} {TOKEN}"), False),
        (httpx.ReadError(f"{TEXT} {TOKEN}"), False),
        (httpx.RemoteProtocolError(f"{TEXT} {TOKEN}"), False),
    ],
    ids=lambda value: type(value).__name__ if isinstance(value, Exception) else None,
)
async def test_connection_error_is_gateway_unavailable(
    call_context: CallContext, exc: httpx.TransportError, retryable: bool
) -> None:
    err = await failure(Gateway(exc), request_for(call_context, TEXT))

    assert type(err) is GatewayUnavailableError
    assert (err.status, err.retryable, err.request_id) == (None, retryable, "req-1")


async def test_no_answer_before_the_deadline_is_a_timeout(workspace_id: uuid.UUID) -> None:
    # The real clock: the deadline limits the whole call, whatever httpx's own timeouts are.
    context = CallContext.with_timeout(workspace_id, "req-1", timeout_s=0.05)

    err = await failure(Gateway(None), request_for(context, TEXT))

    assert type(err) is GatewayTimeoutError
    # The gateway may have paid for the call already.
    assert (err.code, err.status, err.retryable) == ("timeout", None, False)
    assert err.request_id == "req-1"


async def test_cancellation_passes_through(call_context: CallContext) -> None:
    gateway = Gateway(None)
    call = asyncio.create_task(embed(gateway, request_for(call_context, TEXT)))
    async with asyncio.timeout(NO_HANG_S):
        await gateway.arrived.wait()

    call.cancel()

    with pytest.raises(asyncio.CancelledError):
        await call
    assert len(gateway.requests) == 1
