"""HttpGatewayClient: the requests of chat, condense and lookup, and its typed errors."""

import asyncio
import json
import traceback
import uuid
from typing import Any

import httpx
import pytest
from opentelemetry.trace import NoOpTracerProvider
from pydantic import JsonValue, SecretStr

from ai_service.gateway import (
    CallContext,
    ChatMessage,
    ChatRequest,
    ChatResult,
    EmbeddingResult,
    EmbedRequest,
    GatewayBudgetExceededError,
    GatewayClient,
    GatewayError,
    GatewayRateLimitedError,
    GatewayTimeoutError,
    GatewayUnavailableError,
    HttpGatewayClient,
    IdempotencyHashes,
    LookupRequest,
    Operation,
    Usage,
)
from ai_service.gateway.http import new_http_client

BASE_URL = "http://gateway.test:8081"
TOKEN = "token-marker"  # noqa: S105
QUESTION = "question-marker"
ANSWER = "answer-marker"
SITE = uuid.UUID("00000000-0000-0000-0000-0000000000bb")
HASHES = IdempotencyHashes(key_hash="a" * 64, request_hash="b" * 64)
METADATA: dict[str, JsonValue] = {"sources": {"S1": {"title_at_generation": "Return policy"}}}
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


async def with_client[T](gateway: Gateway, call: Any) -> T:  # noqa: ANN401
    transport = httpx.MockTransport(gateway.handle)
    async with (
        asyncio.timeout(NO_HANG_S),
        new_http_client(NO_HANG_S, NoOpTracerProvider(), transport=transport) as http_client,
    ):
        client: GatewayClient = HttpGatewayClient(
            http_client, base_url=BASE_URL, token=SecretStr(TOKEN)
        )
        result: T = await call(client)
        return result


async def chat(gateway: Gateway, request: ChatRequest) -> ChatResult:
    return await with_client(gateway, lambda client: client.chat(request))


async def lookup(gateway: Gateway, request: LookupRequest) -> ChatResult | None:
    return await with_client(gateway, lambda client: client.lookup(request))


def generate_request(context: CallContext, **changes: Any) -> ChatRequest:  # noqa: ANN401
    values: dict[str, Any] = {
        "context": context,
        "operation": Operation.GENERATE,
        "messages": [
            ChatMessage(role="system", content="rules"),
            ChatMessage(role="user", content=QUESTION),
        ],
        "max_output_tokens": 800,
        **changes,
    }
    return ChatRequest(**values)


def lookup_request(context: CallContext) -> LookupRequest:
    return LookupRequest(context=context, idempotency=HASHES)


def answer(**changes: object) -> dict[str, object]:
    """A 200 body as gateway.yaml describes it, with ``changes``."""
    return {
        "content": f"{ANSWER} [S1]",
        "finish_reason": "stop",
        "provider": "ollama",
        "model": "chat-model",
        "usage": {
            "input_tokens": 100,
            "output_tokens": 20,
            "cache_write_tokens": 3,
            "cache_read_tokens": 4,
        },
        "usage_source": "provider",
        "latency_ms": 12,
        "replayed": False,
        "client_metadata": METADATA,
        "request_id": "req-1",
        **changes,
    }


def ok(body: object) -> httpx.Response:
    return httpx.Response(200, content=json.dumps(body))


def error(
    status: int, code: str, *, retryable: bool = False, headers: dict[str, str] | None = None
) -> httpx.Response:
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
    return httpx.Response(status, json=body, headers=headers)


def own_headers(request: httpx.Request) -> dict[str, str]:
    return {
        name: value
        for name, value in request.headers.items()
        if name.startswith("x-") or name == "authorization"
    }


async def failure(gateway: Gateway, call: Any) -> GatewayError:  # noqa: ANN401
    """The error of the call, checked for what no error of this client may do."""
    with pytest.raises(GatewayError) as caught:
        await with_client(gateway, call)
    # ADR-003: a retry here could pay for the same call twice.
    assert len(gateway.requests) == 1
    printed = "".join(traceback.format_exception(caught.value))
    for text in (str(caught.value), repr(caught.value), printed):
        for secret in (TOKEN, QUESTION, ANSWER):
            assert secret not in text
    return caught.value


# --- The requests ----------------------------------------------------------------------


async def test_generate_sends_the_request_of_the_contract(
    call_context: CallContext, workspace_id: uuid.UUID
) -> None:
    gateway = Gateway(ok(answer()))
    request = generate_request(
        call_context, site_id=SITE, idempotency=HASHES, client_metadata=METADATA
    )

    await chat(gateway, request)

    (sent,) = gateway.requests
    assert sent.method == "POST"
    assert str(sent.url) == f"{BASE_URL}/internal/v1/chat/completions"
    assert sent.headers["Content-Type"] == "application/json"
    assert own_headers(sent) == {
        "authorization": f"Bearer {TOKEN}",
        "x-workspace-id": str(workspace_id),
        "x-request-id": "req-1",
        # The 30s of call_context minus the 2s margin.
        "x-request-deadline-ms": "28000",
        "x-site-id": str(SITE),
        "x-idempotency-key-hash": HASHES.key_hash,
        "x-idempotency-request-hash": HASHES.request_hash,
    }
    # The gateway answers 422 to any other field.
    assert json.loads(sent.content) == {
        "operation": "generate",
        "messages": [
            {"role": "system", "content": "rules"},
            {"role": "user", "content": QUESTION},
        ],
        "max_output_tokens": 800,
        "client_metadata": METADATA,
    }


async def test_a_request_without_the_optional_fields_sends_none_of_them(
    call_context: CallContext,
) -> None:
    gateway = Gateway(ok(answer(client_metadata=None)))

    await chat(gateway, generate_request(call_context))

    (sent,) = gateway.requests
    assert set(json.loads(sent.content)) == {"operation", "messages", "max_output_tokens"}
    assert set(own_headers(sent)) == {
        "authorization",
        "x-workspace-id",
        "x-request-id",
        "x-request-deadline-ms",
    }
    assert b"null" not in sent.content


@pytest.mark.parametrize("temperature", [0.0, 0.2, 2.0])
@pytest.mark.parametrize("operation", [Operation.GENERATE, Operation.CONDENSE])
async def test_the_temperature_is_never_sent(
    call_context: CallContext, temperature: float, operation: Operation
) -> None:
    # The gateway refuses it for a model that does not support it, such as the Claude models.
    gateway = Gateway(ok(answer(client_metadata=None)))

    await chat(
        gateway, generate_request(call_context, operation=operation, temperature=temperature)
    )

    (sent,) = gateway.requests
    assert "temperature" not in json.loads(sent.content)
    assert b"temperature" not in sent.content


async def test_condense_sends_the_site_and_no_hashes(call_context: CallContext) -> None:
    gateway = Gateway(ok(answer(client_metadata=None)))

    await chat(gateway, generate_request(call_context, operation=Operation.CONDENSE, site_id=SITE))

    (sent,) = gateway.requests
    assert json.loads(sent.content)["operation"] == "condense"
    assert own_headers(sent)["x-site-id"] == str(SITE)
    assert "x-idempotency-key-hash" not in own_headers(sent)
    assert "x-idempotency-request-hash" not in own_headers(sent)
    assert "client_metadata" not in json.loads(sent.content)


async def test_lookup_sends_the_hashes_and_no_body(
    call_context: CallContext, workspace_id: uuid.UUID
) -> None:
    gateway = Gateway(ok(answer(replayed=True)))

    await lookup(gateway, lookup_request(call_context))

    (sent,) = gateway.requests
    assert sent.method == "GET"
    assert str(sent.url) == f"{BASE_URL}/internal/v1/generations/lookup"
    assert sent.content == b""
    assert own_headers(sent) == {
        "authorization": f"Bearer {TOKEN}",
        "x-workspace-id": str(workspace_id),
        "x-request-id": "req-1",
        "x-request-deadline-ms": "28000",
        "x-idempotency-key-hash": HASHES.key_hash,
        "x-idempotency-request-hash": HASHES.request_hash,
    }


async def test_embeddings_through_this_client_have_no_site_and_no_hashes(
    call_context: CallContext,
) -> None:
    body = {
        "vectors": [[0.1, 0.2]],
        "provider": "mock",
        "model": "embed",
        "dimensions": 2,
        "usage": {"input_tokens": 3, "output_tokens": 0},
        "usage_source": "estimated",
        "request_id": "req-1",
    }
    gateway = Gateway(ok(body))
    request = EmbedRequest(context=call_context, operation=Operation.EMBED_QUERY, texts=[QUESTION])

    result: EmbeddingResult = await with_client(gateway, lambda client: client.embed(request))

    (sent,) = gateway.requests
    assert str(sent.url) == f"{BASE_URL}/internal/v1/embeddings"
    assert set(own_headers(sent)) == {
        "authorization",
        "x-workspace-id",
        "x-request-id",
        "x-request-deadline-ms",
    }
    assert json.loads(sent.content) == {"operation": "embed_query", "texts": [QUESTION]}
    assert result.vectors == [[0.1, 0.2]]


# --- The answer ------------------------------------------------------------------------


async def test_the_result_has_every_field_of_the_response(call_context: CallContext) -> None:
    gateway = Gateway(ok(answer(finish_reason="length", replayed=True)))

    result = await chat(gateway, generate_request(call_context, idempotency=HASHES))

    assert result == ChatResult(
        content=f"{ANSWER} [S1]",
        provider="ollama",
        model="chat-model",
        usage=Usage(input_tokens=100, output_tokens=20, cache_write_tokens=3, cache_read_tokens=4),
        usage_source="provider",
        finish_reason="length",
        latency_ms=12,
        replayed=True,
        client_metadata=METADATA,
    )
    assert len(gateway.requests) == 1


async def test_the_cache_token_counts_may_be_missing(call_context: CallContext) -> None:
    usage = {"input_tokens": 5, "output_tokens": 2}
    gateway = Gateway(ok(answer(usage=usage)))

    result = await chat(gateway, generate_request(call_context))

    assert result.usage == Usage(input_tokens=5, output_tokens=2)


async def test_a_response_without_client_metadata_has_none(call_context: CallContext) -> None:
    body = {k: v for k, v in answer().items() if k != "client_metadata"}

    result = await chat(Gateway(ok(body)), generate_request(call_context))

    assert result.client_metadata is None


async def test_lookup_returns_the_stored_result(call_context: CallContext) -> None:
    result = await lookup(Gateway(ok(answer(replayed=True))), lookup_request(call_context))

    assert result is not None
    assert result.replayed is True
    assert result.client_metadata == METADATA
    assert result.content == f"{ANSWER} [S1]"


@pytest.mark.parametrize(
    "response",
    [
        ok({k: v for k, v in answer().items() if k != "replayed"}),
        ok({k: v for k, v in answer().items() if k != "request_id"}),
        ok({k: v for k, v in answer().items() if k != "finish_reason"}),
        ok(answer(usage=f"{QUESTION} {ANSWER} {TOKEN}")),
        ok(answer(latency_ms=-1)),
        ok(answer(usage_source="made-up")),
        ok(answer(unknown=f"{QUESTION}")),
        ok([]),
        ok(None),
        httpx.Response(200, content=f"<html>{QUESTION} {ANSWER} {TOKEN}</html>"),
        httpx.Response(200, content=json.dumps(answer())[:-20]),
        httpx.Response(200),
        httpx.Response(204),
    ],
    ids=[
        "no-replayed",
        "no-request-id",
        "no-finish-reason",
        "usage-not-an-object",
        "negative-latency",
        "unknown-usage-source",
        "unknown-field",
        "not-an-object",
        "null",
        "html",
        "cut-off-json",
        "empty",
        "no-content",
    ],
)
@pytest.mark.parametrize("which", ["chat", "lookup"])
async def test_an_unreadable_answer_is_an_unexpected_response_after_one_request(
    call_context: CallContext, response: httpx.Response, which: str
) -> None:
    def call(client: GatewayClient) -> Any:  # noqa: ANN401
        if which == "chat":
            return client.chat(generate_request(call_context))
        return client.lookup(lookup_request(call_context))

    err = await failure(Gateway(response), call)

    assert (err.code, err.status, err.retryable) == ("unexpected_response", None, True)
    assert err.request_id == "req-1"
    assert err.__cause__ is None
    assert err.__suppress_context__ is True


async def test_a_body_that_cannot_be_decoded_is_an_unexpected_response(
    call_context: CallContext,
) -> None:
    gateway = Gateway(httpx.DecodingError(f"{QUESTION} {TOKEN}"))

    err = await failure(gateway, lambda client: client.chat(generate_request(call_context)))

    assert err.code == "unexpected_response"


# --- The lookup ------------------------------------------------------------------------


async def test_a_404_not_found_is_no_stored_result(call_context: CallContext) -> None:
    gateway = Gateway(error(404, "not_found"))

    assert await lookup(gateway, lookup_request(call_context)) is None
    assert len(gateway.requests) == 1


@pytest.mark.parametrize(
    "response",
    [
        error(404, "model_not_found"),
        error(404, "route_not_found"),
        httpx.Response(404, content=f"<html>{QUESTION} not found</html>"),
        httpx.Response(404),
        error(400, "not_found"),
        error(410, "not_found"),
    ],
    ids=["other-code", "other-code-2", "html", "empty", "400", "410"],
)
async def test_any_other_404_is_an_error_and_not_a_missing_result(
    call_context: CallContext, response: httpx.Response
) -> None:
    # A wrong address taken for "no result" would let a retry pay again.
    err = await failure(
        Gateway(response), lambda client: client.lookup(lookup_request(call_context))
    )

    assert err.status == response.status_code


async def test_a_not_found_of_chat_is_an_error(call_context: CallContext) -> None:
    err = await failure(
        Gateway(error(404, "not_found")),
        lambda client: client.chat(generate_request(call_context)),
    )

    assert (err.code, err.status) == ("not_found", 404)


async def test_a_409_of_the_lookup_keeps_its_retry_after(call_context: CallContext) -> None:
    response = error(409, "request_in_progress", retryable=True, headers={"Retry-After": "7"})

    err = await failure(
        Gateway(response), lambda client: client.lookup(lookup_request(call_context))
    )

    assert (err.code, err.status, err.retryable, err.retry_after) == (
        "request_in_progress",
        409,
        True,
        7.0,
    )


# --- Errors ----------------------------------------------------------------------------

CODES = [
    (400, "invalid_request", False, GatewayError),
    (401, "unauthenticated", False, GatewayError),
    (402, "budget_exceeded", False, GatewayBudgetExceededError),
    (409, "request_in_progress", True, GatewayError),
    (422, "idempotency_key_reuse", False, GatewayError),
    (422, "validation_failed", False, GatewayError),
    (429, "rate_limited", True, GatewayRateLimitedError),
    (502, "provider_error", True, GatewayError),
    (502, "provider_error", False, GatewayError),
    (503, "provider_unavailable", True, GatewayUnavailableError),
    (503, "dependency_unavailable", True, GatewayUnavailableError),
    (504, "timeout", False, GatewayTimeoutError),
]


@pytest.mark.parametrize("which", ["chat", "lookup"])
@pytest.mark.parametrize(("status", "code", "retryable", "cls"), CODES)
async def test_every_error_code_is_typed_with_its_status_and_flag(
    call_context: CallContext,
    which: str,
    status: int,
    code: str,
    retryable: bool,
    cls: type[GatewayError],
) -> None:
    def call(client: GatewayClient) -> Any:  # noqa: ANN401
        if which == "chat":
            return client.chat(generate_request(call_context))
        return client.lookup(lookup_request(call_context))

    err = await failure(
        Gateway(error(status, code, retryable=retryable, headers={"Retry-After": "3"})), call
    )

    assert type(err) is cls
    assert (err.code, err.status, err.retryable, err.retry_after) == (
        code,
        status,
        retryable,
        3.0,
    )
    assert err.request_id == "req-of-the-gateway"


@pytest.mark.parametrize("status", [400, 500, 502, 503, 504])
@pytest.mark.parametrize("which", ["chat", "lookup"])
async def test_an_error_without_the_error_format_is_an_unexpected_response(
    call_context: CallContext, status: int, which: str
) -> None:
    response = httpx.Response(status, content=f"<html>{QUESTION} {ANSWER} {TOKEN}</html>")

    def call(client: GatewayClient) -> Any:  # noqa: ANN401
        if which == "chat":
            return client.chat(generate_request(call_context))
        return client.lookup(lookup_request(call_context))

    err = await failure(Gateway(response), call)

    assert (err.code, err.status) == ("unexpected_response", status)
    assert err.retryable is (status >= 500)


@pytest.mark.parametrize("which", ["chat", "lookup"])
@pytest.mark.parametrize(
    ("exc", "retryable"),
    [
        (httpx.ConnectError(f"{QUESTION} {TOKEN}"), True),
        (httpx.ConnectTimeout(f"{QUESTION} {TOKEN}"), True),
        (httpx.PoolTimeout(f"{QUESTION} {TOKEN}"), True),
        # The request was sent, so the gateway may have paid for the call.
        (httpx.ReadTimeout(f"{QUESTION} {TOKEN}"), False),
        (httpx.ReadError(f"{QUESTION} {TOKEN}"), False),
        (httpx.RemoteProtocolError(f"{QUESTION} {TOKEN}"), False),
    ],
    ids=lambda value: type(value).__name__ if isinstance(value, Exception) else None,
)
async def test_a_connection_error_is_gateway_unavailable_after_one_request(
    call_context: CallContext, which: str, exc: httpx.TransportError, retryable: bool
) -> None:
    def call(client: GatewayClient) -> Any:  # noqa: ANN401
        if which == "chat":
            return client.chat(generate_request(call_context))
        return client.lookup(lookup_request(call_context))

    err = await failure(Gateway(exc), call)

    assert type(err) is GatewayUnavailableError
    assert (err.status, err.retryable, err.request_id) == (None, retryable, "req-1")


@pytest.mark.parametrize("which", ["chat", "lookup"])
async def test_no_answer_before_the_deadline_is_a_timeout(
    workspace_id: uuid.UUID, which: str
) -> None:
    # The real clock: the deadline limits the whole call, whatever httpx's own timeouts are.
    context = CallContext.with_timeout(workspace_id, "req-1", timeout_s=0.05)

    def call(client: GatewayClient) -> Any:  # noqa: ANN401
        if which == "chat":
            return client.chat(generate_request(context))
        return client.lookup(lookup_request(context))

    err = await failure(Gateway(None), call)

    assert type(err) is GatewayTimeoutError
    # The gateway may have paid for the call already.
    assert (err.code, err.status, err.retryable) == ("timeout", None, False)
    assert err.request_id == "req-1"


async def test_cancellation_passes_through(call_context: CallContext) -> None:
    gateway = Gateway(None)
    call = asyncio.create_task(chat(gateway, generate_request(call_context)))
    async with asyncio.timeout(NO_HANG_S):
        await gateway.arrived.wait()

    call.cancel()

    with pytest.raises(asyncio.CancelledError):
        await call
    assert len(gateway.requests) == 1


# --- The models ------------------------------------------------------------------------


@pytest.mark.parametrize(
    "extra",
    [{"idempotency": HASHES}, {"client_metadata": METADATA}],
    ids=["idempotency", "client-metadata"],
)
def test_condense_with_idempotency_or_metadata_is_refused(
    call_context: CallContext, extra: dict[str, Any]
) -> None:
    with pytest.raises(ValueError, match="only allowed with generate"):
        generate_request(call_context, operation=Operation.CONDENSE, **extra)


@pytest.mark.parametrize(
    "hashes",
    [
        {"key_hash": "A" * 64, "request_hash": "b" * 64},
        {"key_hash": "a" * 63, "request_hash": "b" * 64},
        {"key_hash": "a" * 64, "request_hash": "b" * 65},
        {"key_hash": "a" * 64, "request_hash": ""},
    ],
)
def test_the_hashes_must_be_lower_case_sha256_hex(hashes: dict[str, str]) -> None:
    with pytest.raises(ValueError, match="String should match pattern"):
        IdempotencyHashes(**hashes)


def test_an_error_of_the_models_does_not_quote_the_question(call_context: CallContext) -> None:
    with pytest.raises(ValueError) as caught:
        generate_request(call_context, max_output_tokens=0, extra_field=QUESTION)

    assert QUESTION not in str(caught.value)
