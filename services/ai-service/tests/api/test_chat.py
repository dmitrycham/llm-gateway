"""``POST /internal/v1/chat/generate``: the contract's answers.

Real app, fake pool, fake store and ``SpyGateway`` (tests/answering/fakes.py). The SQL is covered
by tests/test_db_answering.py, and the HTTP client of the gateway by tests/gateway/.
"""

import json
import logging
import uuid
from collections.abc import Callable, Iterator
from typing import Any

import httpx
import psycopg
import pytest
from fastapi import FastAPI
from httpx import Response
from pydantic import SecretStr

from ai_service.api import create_app
from ai_service.api.health import ReadinessChecks
from ai_service.api.settings import Settings
from ai_service.gateway import (
    ChatRequest,
    EmbedRequest,
    GatewayError,
    GatewayTimeoutError,
    GatewayUnavailableError,
    LookupRequest,
    error_from_response,
)
from ai_service.gateway.http import new_http_client
from answering.fakes import PROFILE, Env, found, make_env

from .conftest import ClientFactory
from .upload_http import CountingBody

TOKEN = "chat-token-marker"  # noqa: S105
URL = "/internal/v1/chat/generate"
WORKSPACE = "00000000-0000-0000-0000-0000000000aa"
SITE = "00000000-0000-0000-0000-0000000000bb"
SESSION = "00000000-0000-0000-0000-0000000000cc"
KEY_HASH = "a" * 64
REQUEST_HASH = "b" * 64
MESSAGE = "How long does the refund take?"
DATABASE_URL = "postgres://ai_service@db.test:5432/llm"
# Whatever must never come back in an error body or a log line.
QUESTION_MARKER = "QUESTION-MARKER"
HISTORY_MARKER = "HISTORY-MARKER"
CHUNK_MARKER = "CHUNK-MARKER"
TITLE_MARKER = "TITLE-MARKER"
ANSWER_MARKER = "ANSWER-MARKER"
GATEWAY_MARKER = "GATEWAY-MESSAGE-MARKER"

MakeApp = Callable[..., FastAPI]


@pytest.fixture
def env(monkeypatch: pytest.MonkeyPatch) -> Env:
    # No deadline check of the fake: the tests with a short deadline want the real cancellation.
    return make_env(monkeypatch, check_deadline=False)


@pytest.fixture
def make_app(env: Env, checks: ReadinessChecks) -> MakeApp:
    def make(**overrides: Any) -> FastAPI:  # noqa: ANN401
        values: dict[str, Any] = {
            "database_url": DATABASE_URL,
            "internal_api_token": TOKEN,
            "embedding_provider": PROFILE.provider,
            **overrides,
        }
        return create_app(Settings(**values), checks, pool=env.pool.as_pool(), gateway=env.gateway)

    return make


@pytest.fixture
def chat_app(make_app: MakeApp) -> FastAPI:
    return make_app()


def payload(**changes: Any) -> dict[str, Any]:  # noqa: ANN401
    return {
        "workspace_id": WORKSPACE,
        "site_id": SITE,
        "session_id": SESSION,
        "message": MESSAGE,
        "history": [],
        **changes,
    }


def headers(
    *,
    token: str | None = TOKEN,
    request_id: str | None = None,
    deadline_ms: int | str | None = 10_000,
    key_hash: str | None = KEY_HASH,
    request_hash: str | None = REQUEST_HASH,
    content_type: str | None = "application/json",
) -> dict[str, str]:
    values: dict[str, str] = {}
    if token is not None:
        values["Authorization"] = f"Bearer {token}"
    values["X-Request-ID"] = request_id if request_id is not None else str(uuid.uuid4())
    if deadline_ms is not None:
        values["X-Request-Deadline-Ms"] = str(deadline_ms)
    if key_hash is not None:
        values["X-Idempotency-Key-Hash"] = key_hash
    if request_hash is not None:
        values["X-Idempotency-Request-Hash"] = request_hash
    if content_type is not None:
        values["Content-Type"] = content_type
    return values


async def generate(
    app: FastAPI,
    make_client: ClientFactory,
    body: dict[str, Any] | bytes | None = None,
    **header_args: Any,  # noqa: ANN401
) -> Response:
    content = body if isinstance(body, bytes) else json.dumps(payload() if body is None else body)
    async with make_client(app) as client:
        return await client.post(URL, content=content, headers=headers(**header_args))


def error_of(response: Response) -> dict[str, Any]:
    body = response.json()
    assert set(body) == {"error", "request_id"}
    assert body["request_id"] == response.headers["X-Request-ID"]
    error: dict[str, Any] = body["error"]
    assert {"code", "message", "retryable"} <= set(error)
    return error


def gateway_error(
    status: int,
    code: str,
    *,
    retryable: bool = False,
    retry_after: str | None = None,
) -> GatewayError:
    """The error that the real client makes from an error answer of the gateway."""
    body = {
        "error": {
            "message": GATEWAY_MARKER,
            "type": "api_error",
            "code": code,
            "param": None,
            "retryable": retryable,
        },
        "request_id": "req-of-the-gateway",
    }
    return error_from_response(status, json.dumps(body), retry_after)


# --- 200 -------------------------------------------------------------------------------


async def test_an_answer_has_the_shape_of_the_contract(
    chat_app: FastAPI, make_client: ClientFactory, env: Env
) -> None:
    request_id = str(uuid.uuid4())

    response = await generate(chat_app, make_client, request_id=request_id)

    assert response.status_code == 200
    assert response.headers["X-Request-ID"] == request_id
    body = response.json()
    assert set(body) == {
        "answer",
        "grounding",
        "citations",
        "replayed",
        "provider",
        "model",
        "usage",
        "latency",
        "request_id",
    }
    assert body["grounding"] == "cited"
    assert body["answer"] == "This is a fake answer based on the provided context [S1]."
    chunk = found()
    assert body["citations"] == [
        {
            "label": "S1",
            "document_id": str(chunk.document_id),
            "version_id": str(chunk.version_id),
            "chunk_id": str(chunk.chunk_id),
            "title_at_generation": "Return policy",
            "section": None,
        }
    ]
    assert body["replayed"] is False
    assert (body["provider"], body["model"]) == ("fake", "fake-chat")
    assert body["request_id"] == request_id
    assert set(body["usage"]) == {"answer", "request"}
    assert set(body["usage"]["answer"]) == {"input_tokens", "output_tokens"}
    assert body["usage"]["request"]["input_tokens"] > body["usage"]["answer"]["input_tokens"]
    assert body["usage"]["request"]["output_tokens"] == body["usage"]["answer"]["output_tokens"]
    assert set(body["latency"]) == {"total_ms", "condense_ms", "retrieval_ms", "llm_ms"}
    assert body["latency"]["condense_ms"] == 0
    assert all(value >= 0 for value in body["latency"].values())
    assert [type(c) for c in env.gateway.calls] == [LookupRequest, EmbedRequest, ChatRequest]


async def test_the_gateway_gets_the_ids_and_hashes_of_the_request(
    chat_app: FastAPI, make_client: ClientFactory, env: Env
) -> None:
    await generate(chat_app, make_client)

    chat = env.gateway.requests_of(ChatRequest)[0]
    assert str(chat.context.workspace_id) == WORKSPACE
    assert str(chat.site_id) == SITE
    assert (chat.idempotency.key_hash, chat.idempotency.request_hash) == (KEY_HASH, REQUEST_HASH)
    # The session is not sent: the gateway has no use for it.
    assert SESSION not in repr(env.gateway.calls)


async def test_the_same_request_again_is_a_replay(
    chat_app: FastAPI, make_client: ClientFactory, env: Env
) -> None:
    first = (await generate(chat_app, make_client)).json()

    again = await generate(chat_app, make_client)

    assert again.status_code == 200
    body = again.json()
    assert body["replayed"] is True
    assert body["answer"] == first["answer"]
    assert body["citations"] == first["citations"]
    assert body["usage"]["request"] == {"input_tokens": 0, "output_tokens": 0}
    assert body["usage"]["answer"] == first["usage"]["answer"]
    assert (body["latency"]["retrieval_ms"], body["latency"]["llm_ms"]) == (0, 0)
    assert len(env.gateway.requests_of(ChatRequest)) == 1
    assert len(env.gateway.requests_of(EmbedRequest)) == 1


async def test_another_request_hash_with_the_same_key_is_422(
    chat_app: FastAPI, make_client: ClientFactory
) -> None:
    await generate(chat_app, make_client)

    response = await generate(chat_app, make_client, request_hash="c" * 64)

    assert response.status_code == 422
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("idempotency_key_reuse", False)


async def test_an_answer_that_is_not_in_the_documents_is_no_answer(
    chat_app: FastAPI, make_client: ClientFactory, env: Env
) -> None:
    env.gateway.chat_changes = {"content": "[NO_ANSWER] The documents do not say. [S1]"}

    body = (await generate(chat_app, make_client)).json()

    assert body["grounding"] == "no_answer"
    assert body["answer"] == "The documents do not say."
    assert body["citations"] == []


async def test_a_cut_answer_is_logged_with_its_finish_reason(
    make_app: MakeApp, make_client: ClientFactory, caplog: pytest.LogCaptureFixture
) -> None:
    app = make_app(answer_max_output_tokens=3)
    caplog.set_level(logging.INFO)
    request_id = str(uuid.uuid4())

    response = await generate(app, make_client, request_id=request_id)

    assert response.status_code == 200
    assert response.json()["grounding"] == "uncited"
    (record,) = [r for r in caplog.records if r.name == "uvicorn.error"]
    text = record.getMessage()
    assert f"request_id={request_id}" in text
    assert "finish_reason=length" in text
    assert "sources=1" in text
    assert "citations=0" in text
    assert "grounding=uncited" in text
    assert "replayed=False" in text


async def test_one_log_line_per_answer_holds_numbers_and_codes_only(
    chat_app: FastAPI, make_client: ClientFactory, caplog: pytest.LogCaptureFixture
) -> None:
    caplog.set_level(logging.DEBUG)

    await generate(chat_app, make_client)

    (record,) = [r for r in caplog.records if r.name == "uvicorn.error"]
    text = record.getMessage()
    for part in (
        "sources=1",
        "citations=1",
        "grounding=cited",
        "replayed=False",
        "finish_reason=stop",
        "total_ms=",
        "retrieval_ms=",
        "llm_ms=",
    ):
        assert part in text


# --- 401 -------------------------------------------------------------------------------


@pytest.mark.parametrize("token", [None, "wrong", "", TOKEN + "x"])
async def test_a_missing_or_wrong_token_is_401_before_any_byte_of_the_body_is_read(
    chat_app: FastAPI, make_client: ClientFactory, env: Env, token: str | None
) -> None:
    body = CountingBody([b'{"workspace_id": '], then_hang=True)
    request_headers = headers(token=token)
    if token == "":
        request_headers["Authorization"] = "Bearer "

    async with make_client(chat_app) as client:
        response = await client.post(URL, content=body, headers=request_headers)

    assert response.status_code == 401
    assert response.headers["WWW-Authenticate"] == "Bearer"
    assert error_of(response)["code"] == "unauthenticated"
    assert body.consumed == 0
    assert env.gateway.calls == []


async def test_the_token_is_checked_before_the_headers(
    chat_app: FastAPI, make_client: ClientFactory
) -> None:
    response = await generate(
        chat_app, make_client, token=None, request_id="not-an-id", deadline_ms="x", key_hash="no"
    )

    assert response.status_code == 401


async def test_without_a_service_token_every_call_is_401(
    make_app: MakeApp, make_client: ClientFactory
) -> None:
    app = make_app(internal_api_token=None)

    response = await generate(app, make_client)

    assert response.status_code == 401


# --- 400 -------------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("changes", "header"),
    [
        ({"request_id": "not-an-id"}, "X-Request-ID"),
        ({"deadline_ms": None}, "X-Request-Deadline-Ms"),
        ({"deadline_ms": "soon"}, "X-Request-Deadline-Ms"),
        ({"deadline_ms": 0}, "X-Request-Deadline-Ms"),
        ({"deadline_ms": -5}, "X-Request-Deadline-Ms"),
        ({"key_hash": None}, "X-Idempotency-Key-Hash"),
        ({"key_hash": "A" * 64}, "X-Idempotency-Key-Hash"),
        ({"key_hash": "a" * 63}, "X-Idempotency-Key-Hash"),
        ({"key_hash": "g" * 64}, "X-Idempotency-Key-Hash"),
        ({"request_hash": None}, "X-Idempotency-Request-Hash"),
        ({"request_hash": "b" * 65}, "X-Idempotency-Request-Hash"),
        ({"request_hash": ""}, "X-Idempotency-Request-Hash"),
    ],
)
async def test_a_missing_or_invalid_header_is_400(
    chat_app: FastAPI,
    make_client: ClientFactory,
    env: Env,
    changes: dict[str, Any],
    header: str,
) -> None:
    response = await generate(chat_app, make_client, **changes)

    assert response.status_code == 400
    error = error_of(response)
    assert error["code"] == "invalid_request"
    assert error["details"] == {"header": header}
    assert env.gateway.calls == []


@pytest.mark.parametrize(
    "body",
    [b"", b"not json", b'{"workspace_id": ', b"[1, 2", b"\xff\xfe"],
    ids=["empty", "text", "cut-off", "unclosed-array", "not-utf8"],
)
async def test_a_body_that_is_not_json_is_400(
    chat_app: FastAPI, make_client: ClientFactory, env: Env, body: bytes
) -> None:
    response = await generate(chat_app, make_client, body)

    assert response.status_code == 400
    assert error_of(response)["code"] == "invalid_request"
    assert env.gateway.calls == []


async def test_a_client_that_disconnects_while_the_body_is_read_is_a_400(
    chat_app: FastAPI, caplog: pytest.LogCaptureFixture
) -> None:
    caplog.set_level(logging.DEBUG)
    messages: Iterator[dict[str, Any]] = iter(
        [
            {"type": "http.request", "body": b'{"workspace_id"', "more_body": True},
            {"type": "http.disconnect"},
        ]
    )
    sent: list[dict[str, Any]] = []

    async def receive() -> dict[str, Any]:
        return next(messages)

    async def send(message: dict[str, Any]) -> None:
        sent.append(message)

    scope = {
        "type": "http",
        "asgi": {"version": "3.0"},
        "http_version": "1.1",
        "method": "POST",
        "scheme": "http",
        "path": URL,
        "raw_path": URL.encode(),
        "root_path": "",
        "query_string": b"",
        "headers": [(k.lower().encode(), v.encode()) for k, v in headers().items()],
        "client": ("127.0.0.1", 1234),
        "server": ("test", 80),
    }

    await chat_app(scope, receive, send)  # type: ignore[arg-type]

    (start,) = [m for m in sent if m["type"] == "http.response.start"]
    assert start["status"] == 400
    assert not [r for r in caplog.records if r.exc_info is not None]


# --- 413 and 422 -----------------------------------------------------------------------


async def test_a_message_of_2000_characters_passes_and_one_more_is_413(
    chat_app: FastAPI, make_client: ClientFactory
) -> None:
    allowed = await generate(chat_app, make_client, payload(message="x" * 2000))
    too_long = await generate(chat_app, make_client, payload(message="x" * 2001))

    assert allowed.status_code == 200
    assert too_long.status_code == 413
    error = error_of(too_long)
    assert (error["code"], error["retryable"]) == ("message_too_long", False)
    assert error["details"] == {"max_length": 2000}


async def test_the_limit_of_the_message_counts_characters_not_bytes(
    chat_app: FastAPI, make_client: ClientFactory
) -> None:
    response = await generate(chat_app, make_client, payload(message="я" * 2000))

    assert response.status_code == 200


def fields_of(response: Response) -> dict[str, str]:
    error = error_of(response)
    assert error["code"] == "validation_failed"
    return {f["path"]: f["reason"] for f in error["details"]["fields"]}


@pytest.mark.parametrize(
    ("body", "path"),
    [
        (payload(message="   \n\t"), "message"),
        (payload(message=""), "message"),
        (payload(history=[{"role": "user", "content": "q"}] * 7), "history"),
        (payload(extra="x"), "extra"),
        (payload(workspace_id="not-a-uuid"), "workspace_id"),
        (payload(site_id="not-a-uuid"), "site_id"),
        (payload(session_id=42), "session_id"),
        (payload(history=[{"role": "system", "content": "q"}]), "history.0.role"),
        (payload(history=[{"role": "user", "content": ""}]), "history.0.content"),
        (payload(history=[{"role": "user", "content": "q", "x": 1}]), "history.0.x"),
        (payload(history=None), "history"),
        ({k: v for k, v in payload().items() if k != "site_id"}, "site_id"),
        ({k: v for k, v in payload().items() if k != "message"}, "message"),
        ({k: v for k, v in payload().items() if k != "history"}, "history"),
    ],
    ids=[
        "blank-message",
        "empty-message",
        "seven-messages",
        "unknown-field",
        "bad-workspace",
        "bad-site",
        "session-not-a-string",
        "bad-role",
        "empty-history-content",
        "unknown-history-field",
        "null-history",
        "no-site",
        "no-message",
        "no-history",
    ],
)
async def test_a_body_that_breaks_a_rule_is_422_with_the_field(
    chat_app: FastAPI,
    make_client: ClientFactory,
    env: Env,
    body: dict[str, Any],
    path: str,
) -> None:
    response = await generate(chat_app, make_client, body)

    assert response.status_code == 422
    assert path in fields_of(response)
    assert env.gateway.calls == []


async def test_six_history_messages_pass_and_the_limit_is_a_setting(
    chat_app: FastAPI, make_app: MakeApp, make_client: ClientFactory
) -> None:
    message = {"role": "user", "content": "q"}

    six = await generate(chat_app, make_client, payload(history=[message] * 6))
    two = await generate(
        make_app(history_max_messages=2), make_client, payload(history=[message] * 3)
    )
    none = await generate(make_app(history_max_messages=0), make_client, payload(history=[message]))

    assert six.status_code == 200
    assert two.status_code == 422
    assert none.status_code == 422


async def test_every_broken_rule_of_the_runtime_checks_is_reported(
    chat_app: FastAPI, make_client: ClientFactory
) -> None:
    body = payload(message="  ", history=[{"role": "user", "content": "q"}] * 7)

    response = await generate(chat_app, make_client, body)

    assert response.status_code == 422
    assert set(fields_of(response)) == {"message", "history"}


async def test_a_body_above_the_limit_is_422_and_is_not_read_to_its_end(
    chat_app: FastAPI, make_client: ClientFactory, env: Env
) -> None:
    chunk = b" " * 64 * 1024
    body = CountingBody([chunk] * 100, then_hang=True)

    async with make_client(chat_app) as client:
        response = await client.post(URL, content=body, headers=headers())

    assert response.status_code == 422
    assert "body" in fields_of(response)
    # 256 KiB are 4 chunks; the fifth one goes over.
    assert body.consumed == 5
    assert env.gateway.calls == []


async def test_a_body_of_exactly_the_limit_is_read(
    chat_app: FastAPI, make_client: ClientFactory
) -> None:
    head = json.dumps(payload()).encode()
    padded = head + b" " * (256 * 1024 - len(head))

    response = await generate(chat_app, make_client, padded)

    assert response.status_code == 200


async def test_a_deadline_above_the_maximum_is_422(
    chat_app: FastAPI, make_app: MakeApp, make_client: ClientFactory, env: Env
) -> None:
    response = await generate(chat_app, make_client, deadline_ms=60_001)
    allowed = await generate(chat_app, make_client, deadline_ms=60_000)
    own = await generate(make_app(max_deadline_ms=1000), make_client, deadline_ms=1001)

    assert response.status_code == 422
    assert fields_of(response) == {
        "header.X-Request-Deadline-Ms": "must be at most 60000",
    }
    assert allowed.status_code == 200
    assert own.status_code == 422
    assert len(env.gateway.requests_of(ChatRequest)) == 1


async def test_a_deadline_above_the_maximum_wins_over_a_bad_body(
    chat_app: FastAPI, make_client: ClientFactory
) -> None:
    response = await generate(chat_app, make_client, b"not json", deadline_ms=60_001)

    assert response.status_code == 422


# --- 503: the configuration ------------------------------------------------------------


@pytest.mark.parametrize("body", [None, b"not json", b""], ids=["valid", "invalid", "empty"])
async def test_without_the_gateway_token_the_route_is_503_and_not_retryable(
    checks: ReadinessChecks, make_client: ClientFactory, body: bytes | None
) -> None:
    app = create_app(Settings(internal_api_token=SecretStr(TOKEN)), checks)

    response = await generate(app, make_client, body)

    assert response.status_code == 503
    error = error_of(response)
    assert error["code"] == "dependency_unavailable"
    assert error["retryable"] is False
    assert error["details"] == {"dependency": "gateway"}


async def test_without_the_configuration_the_headers_are_still_checked(
    checks: ReadinessChecks, make_client: ClientFactory
) -> None:
    app = create_app(Settings(internal_api_token=SecretStr(TOKEN)), checks)

    bad_header = await generate(app, make_client, key_hash="no")
    no_token = await generate(app, make_client, token=None)
    too_late = await generate(app, make_client, deadline_ms=60_001)

    assert [r.status_code for r in (bad_header, no_token, too_late)] == [400, 401, 422]


async def test_without_a_profile_the_answer_is_503_and_nothing_is_paid_for(
    chat_app: FastAPI, make_client: ClientFactory, env: Env
) -> None:
    env.store.profile = None

    response = await generate(chat_app, make_client)

    assert response.status_code == 503
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("dependency_unavailable", False)
    assert error["details"] == {"dependency": "embedding_profile"}
    assert [type(c) for c in env.gateway.calls] == [LookupRequest]


@pytest.mark.parametrize(
    "changes",
    [{"provider": "other"}, {"model": "other"}, {"dimensions": 99}],
    ids=["provider", "model", "dimensions"],
)
async def test_an_embedding_of_another_model_is_503_and_there_is_no_generation(
    chat_app: FastAPI,
    make_client: ClientFactory,
    env: Env,
    changes: dict[str, Any],
) -> None:
    env.gateway.embed_changes = changes

    response = await generate(chat_app, make_client)

    assert response.status_code == 503
    error = error_of(response)
    assert (error["retryable"], error["details"]) == (False, {"dependency": "embedding_profile"})
    assert env.gateway.requests_of(ChatRequest) == []


@pytest.mark.parametrize(
    "metadata",
    [None, {}, {"sources": {"S0": {"title_at_generation": TITLE_MARKER}}}],
    ids=["none", "empty", "invalid"],
)
async def test_a_missing_or_invalid_source_map_is_503_and_retryable(
    chat_app: FastAPI,
    make_client: ClientFactory,
    env: Env,
    metadata: dict[str, Any] | None,
) -> None:
    env.gateway.chat_changes = {"client_metadata": metadata}

    response = await generate(chat_app, make_client)

    assert response.status_code == 503
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("dependency_unavailable", True)
    assert error["details"] == {"dependency": "gateway"}
    assert TITLE_MARKER not in response.text


async def test_a_database_that_is_down_is_503(
    chat_app: FastAPI, make_client: ClientFactory, env: Env
) -> None:
    env.pool.error = psycopg.OperationalError(f"connection to {DATABASE_URL} failed")

    response = await generate(chat_app, make_client)

    assert response.status_code == 503
    assert error_of(response)["details"] == {"dependency": "postgres"}
    assert "db.test" not in response.text
    assert env.gateway.requests_of(ChatRequest) == []


# --- The table of the gateway's errors -------------------------------------------------

# (the gateway's error, the status, the code, retryable, Retry-After, details)
type Row = tuple[GatewayError, int, str, bool, str | None, dict[str, str] | None]
GATEWAY = {"dependency": "gateway"}
ROWS: dict[str, Row] = {
    "in-progress": (
        gateway_error(409, "request_in_progress", retryable=True, retry_after="7"),
        409,
        "request_in_progress",
        True,
        "7",
        None,
    ),
    "in-progress-without-retry-after": (
        gateway_error(409, "request_in_progress", retryable=False),
        409,
        "request_in_progress",
        True,
        "5",
        None,
    ),
    "key-reuse": (
        gateway_error(422, "idempotency_key_reuse", retryable=True),
        422,
        "idempotency_key_reuse",
        False,
        None,
        None,
    ),
    "budget": (
        gateway_error(402, "budget_exceeded", retryable=False),
        429,
        "budget_exceeded",
        False,
        None,
        None,
    ),
    "budget-retryable": (
        gateway_error(402, "budget_exceeded", retryable=True),
        429,
        "budget_exceeded",
        True,
        None,
        None,
    ),
    "rate-limited": (
        gateway_error(429, "rate_limited", retryable=True, retry_after="3"),
        429,
        "rate_limited",
        True,
        "3",
        None,
    ),
    "rate-limited-without-retry-after": (
        gateway_error(429, "rate_limited", retryable=False),
        429,
        "rate_limited",
        False,
        None,
        None,
    ),
    "provider-error": (
        gateway_error(502, "provider_error", retryable=True),
        502,
        "provider_error",
        True,
        None,
        None,
    ),
    "provider-error-not-retryable": (
        gateway_error(502, "provider_error", retryable=False),
        502,
        "provider_error",
        False,
        None,
        None,
    ),
    "provider-unavailable": (
        gateway_error(503, "provider_unavailable", retryable=True, retry_after="2"),
        503,
        "provider_unavailable",
        True,
        "2",
        None,
    ),
    "gateway-dependency": (
        gateway_error(503, "dependency_unavailable", retryable=True, retry_after="4"),
        503,
        "dependency_unavailable",
        True,
        "4",
        GATEWAY,
    ),
    "gateway-dependency-not-retryable": (
        gateway_error(503, "dependency_unavailable", retryable=False),
        503,
        "dependency_unavailable",
        False,
        None,
        GATEWAY,
    ),
    "gateway-timeout": (
        gateway_error(504, "timeout", retryable=False),
        504,
        "timeout",
        False,
        None,
        None,
    ),
    "gateway-timeout-retryable": (
        gateway_error(504, "timeout", retryable=True),
        504,
        "timeout",
        True,
        None,
        None,
    ),
    "own-timeout": (
        GatewayTimeoutError("timeout", GATEWAY_MARKER, retryable=False),
        504,
        "timeout",
        True,
        None,
        None,
    ),
    "no-connection": (
        GatewayUnavailableError("gateway_unavailable", GATEWAY_MARKER, retryable=False),
        503,
        "dependency_unavailable",
        True,
        None,
        GATEWAY,
    ),
    "unreadable-2xx": (
        GatewayError("unexpected_response", GATEWAY_MARKER, retryable=True),
        503,
        "dependency_unavailable",
        True,
        None,
        GATEWAY,
    ),
    "unreadable-5xx": (
        error_from_response(502, "<html>bad gateway</html>"),
        503,
        "dependency_unavailable",
        True,
        None,
        GATEWAY,
    ),
    "unreadable-503-with-retry-after": (
        error_from_response(503, "", "9"),
        503,
        "dependency_unavailable",
        True,
        None,
        GATEWAY,
    ),
    "html-404": (
        error_from_response(404, "<html>not found</html>"),
        500,
        "internal_error",
        False,
        None,
        None,
    ),
    "bad-request": (
        gateway_error(400, "invalid_request", retryable=True),
        500,
        "internal_error",
        False,
        None,
        None,
    ),
    "wrong-token": (
        gateway_error(401, "unauthenticated", retryable=True),
        500,
        "internal_error",
        False,
        None,
        None,
    ),
    "other-404": (
        gateway_error(404, "model_not_found"),
        500,
        "internal_error",
        False,
        None,
        None,
    ),
    "other-422": (
        gateway_error(422, "validation_failed"),
        500,
        "internal_error",
        False,
        None,
        None,
    ),
    "unknown-code": (
        gateway_error(418, "teapot", retryable=True),
        500,
        "internal_error",
        False,
        None,
        None,
    ),
}


@pytest.mark.parametrize("step", ["lookup", "embed", "chat"])
@pytest.mark.parametrize("row", list(ROWS))
async def test_every_gateway_error_gets_the_code_of_the_contract(
    chat_app: FastAPI, make_client: ClientFactory, env: Env, step: str, row: str
) -> None:
    error, status, code, retryable, retry_after, details = ROWS[row]
    env.gateway.fail[step] = error

    response = await generate(chat_app, make_client)

    assert response.status_code == status
    body = error_of(response)
    assert body["code"] == code
    assert body["retryable"] is retryable
    assert body.get("details") == details
    assert response.headers.get("Retry-After") == retry_after
    # A fixed message: never the gateway's.
    assert GATEWAY_MARKER not in response.text


@pytest.mark.parametrize(
    ("retry_after", "expected"), [(2.2, "3"), (2.0, "2"), (0.0, "0"), (0.01, "1")]
)
async def test_retry_after_is_an_integer_rounded_up(
    chat_app: FastAPI,
    make_client: ClientFactory,
    env: Env,
    retry_after: float,
    expected: str,
) -> None:
    env.gateway.fail["chat"] = GatewayError(
        "rate_limited", "m", retryable=True, status=429, retry_after=retry_after
    )

    response = await generate(chat_app, make_client)

    assert response.status_code == 429
    assert response.headers["Retry-After"] == expected


@pytest.mark.parametrize(
    ("step", "expected"),
    [("lookup", "lookup"), ("embed", "embed_query"), ("chat", "generate")],
)
async def test_a_mapped_error_is_logged_once_as_a_warning_with_step_status_and_code(
    chat_app: FastAPI,
    make_client: ClientFactory,
    env: Env,
    caplog: pytest.LogCaptureFixture,
    step: str,
    expected: str,
) -> None:
    env.gateway.fail[step] = gateway_error(429, "rate_limited", retryable=True, retry_after="3")
    caplog.set_level(logging.DEBUG)
    request_id = str(uuid.uuid4())

    await generate(chat_app, make_client, request_id=request_id)

    (record,) = [r for r in caplog.records if "gateway error" in r.getMessage()]
    assert record.levelno == logging.WARNING
    text = record.getMessage()
    assert f"request_id={request_id}" in text
    assert f"step={expected}" in text
    assert "status=429" in text
    assert "code=rate_limited" in text
    assert GATEWAY_MARKER not in caplog.text


async def test_a_500_is_logged_as_an_error(
    chat_app: FastAPI,
    make_client: ClientFactory,
    env: Env,
    caplog: pytest.LogCaptureFixture,
) -> None:
    env.gateway.fail["lookup"] = gateway_error(401, "unauthenticated")
    caplog.set_level(logging.DEBUG)

    response = await generate(chat_app, make_client)

    assert response.status_code == 500
    (record,) = [r for r in caplog.records if "gateway error" in r.getMessage()]
    assert record.levelno == logging.ERROR
    assert "status=401" in record.getMessage()
    assert "code=unauthenticated" in record.getMessage()


async def test_after_an_error_no_other_gateway_call_is_made(
    chat_app: FastAPI, make_client: ClientFactory, env: Env
) -> None:
    env.gateway.fail["lookup"] = gateway_error(409, "request_in_progress", retry_after="1")

    await generate(chat_app, make_client)

    assert [type(c) for c in env.gateway.calls] == [LookupRequest]


# --- 504: the deadline -----------------------------------------------------------------


@pytest.mark.parametrize("step", ["lookup", "profile", "embed", "search", "chat"])
async def test_the_end_of_the_deadline_in_any_step_is_a_retryable_504(
    chat_app: FastAPI, make_client: ClientFactory, env: Env, step: str
) -> None:
    if step == "profile":
        env.pool.hang_on = 1
    elif step == "search":
        env.pool.hang_on = 2
    else:
        env.gateway.hang.add(step)

    response = await generate(chat_app, make_client, deadline_ms=50)

    assert response.status_code == 504
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("timeout", True)
    assert env.pool.held == 0


async def test_a_gateway_that_has_no_time_left_is_a_504(
    make_app: MakeApp, make_client: ClientFactory, env: Env
) -> None:
    # The real rule of the fake: the margin of 2 s is kept back for the answer.
    env.gateway.check_deadline = True

    response = await generate(make_app(), make_client, deadline_ms=1500)

    assert response.status_code == 504
    assert error_of(response)["code"] == "timeout"
    assert [type(c) for c in env.gateway.calls] == [LookupRequest]


# --- Nothing of the text in a log or an error ------------------------------------------


def everything_logged(caplog: pytest.LogCaptureFixture) -> str:
    parts: list[str] = []
    for record in caplog.records:
        parts += [record.getMessage(), record.name, str(record.args)]
        if record.exc_info is not None:
            parts.append(repr(record.exc_info[1]))
        if record.exc_text:
            parts.append(record.exc_text)
    return "\n".join(parts) + caplog.text


def marked_environment(env: Env) -> dict[str, Any]:
    env.store.chunks = [
        found(1, title=f"{TITLE_MARKER}", content=f"{CHUNK_MARKER} Refunds are paid in 14 days.")
    ]
    env.gateway.chat_changes = {"content": f"{ANSWER_MARKER} [S1]."}
    return payload(
        message=f"{QUESTION_MARKER} how long?",
        history=[
            {"role": "user", "content": f"{HISTORY_MARKER} one"},
            {"role": "assistant", "content": f"{HISTORY_MARKER} two"},
        ],
    )


async def test_the_question_the_history_and_the_documents_are_in_no_log_record(
    chat_app: FastAPI,
    make_client: ClientFactory,
    env: Env,
    caplog: pytest.LogCaptureFixture,
) -> None:
    body = marked_environment(env)
    caplog.set_level(logging.DEBUG)

    response = await generate(chat_app, make_client, body)

    assert response.status_code == 200
    logged = everything_logged(caplog)
    for marker in (QUESTION_MARKER, HISTORY_MARKER, CHUNK_MARKER, TITLE_MARKER, ANSWER_MARKER):
        assert marker not in logged
        assert marker not in repr(response.headers)
    # Only the 200 body holds the answer and the title of a citation.
    assert ANSWER_MARKER in response.text
    assert TITLE_MARKER in response.text
    assert QUESTION_MARKER not in response.text
    assert CHUNK_MARKER not in response.text


@pytest.mark.parametrize("step", ["lookup", "embed", "chat"])
@pytest.mark.parametrize("row", ["in-progress", "no-connection", "wrong-token", "unreadable-2xx"])
async def test_a_failure_leaves_the_text_out_of_the_error_and_the_log(
    chat_app: FastAPI,
    make_client: ClientFactory,
    env: Env,
    caplog: pytest.LogCaptureFixture,
    step: str,
    row: str,
) -> None:
    body = marked_environment(env)
    env.gateway.fail[step] = ROWS[row][0]
    caplog.set_level(logging.DEBUG)

    response = await generate(chat_app, make_client, body)

    logged = everything_logged(caplog)
    for marker in (
        QUESTION_MARKER,
        HISTORY_MARKER,
        CHUNK_MARKER,
        TITLE_MARKER,
        ANSWER_MARKER,
        GATEWAY_MARKER,
    ):
        assert marker not in response.text
        assert marker not in logged


@pytest.mark.parametrize(
    "body",
    [
        payload(message=QUESTION_MARKER * 400),
        payload(message=QUESTION_MARKER, extra=QUESTION_MARKER),
        payload(message=QUESTION_MARKER, workspace_id=QUESTION_MARKER),
        payload(message="  ", history=[{"role": "tool", "content": HISTORY_MARKER}]),
        payload(history=[{"role": "user", "content": HISTORY_MARKER, "x": HISTORY_MARKER}]),
    ],
    ids=["too-long", "unknown-field", "bad-uuid", "bad-role", "unknown-history-field"],
)
async def test_a_refused_body_is_not_echoed_in_the_error_or_the_log(
    chat_app: FastAPI,
    make_client: ClientFactory,
    caplog: pytest.LogCaptureFixture,
    body: dict[str, Any],
) -> None:
    caplog.set_level(logging.DEBUG)

    response = await generate(chat_app, make_client, body)

    assert response.status_code in (413, 422)
    logged = everything_logged(caplog)
    for marker in (QUESTION_MARKER, HISTORY_MARKER):
        assert marker not in response.text
        assert marker not in logged


async def test_invalid_json_is_not_echoed_in_the_error_or_the_log(
    chat_app: FastAPI, make_client: ClientFactory, caplog: pytest.LogCaptureFixture
) -> None:
    caplog.set_level(logging.DEBUG)

    response = await generate(chat_app, make_client, f'{{"message": "{QUESTION_MARKER}'.encode())

    assert response.status_code == 400
    assert QUESTION_MARKER not in response.text
    assert QUESTION_MARKER not in everything_logged(caplog)


async def test_an_unreadable_source_map_does_not_reach_the_log(
    chat_app: FastAPI,
    make_client: ClientFactory,
    env: Env,
    caplog: pytest.LogCaptureFixture,
) -> None:
    env.gateway.chat_changes = {
        "client_metadata": {"sources": {"S1": {"title_at_generation": TITLE_MARKER}}}
    }
    caplog.set_level(logging.DEBUG)

    response = await generate(chat_app, make_client)

    assert response.status_code == 503
    assert TITLE_MARKER not in everything_logged(caplog)


async def test_the_token_is_in_no_response_and_no_log(
    chat_app: FastAPI,
    make_client: ClientFactory,
    caplog: pytest.LogCaptureFixture,
) -> None:
    caplog.set_level(logging.DEBUG)

    ok = await generate(chat_app, make_client)
    refused = await generate(chat_app, make_client, token="wrong")  # noqa: S106

    for response in (ok, refused):
        assert TOKEN not in response.text
        assert TOKEN not in repr(response.headers)
    assert TOKEN not in everything_logged(caplog)


# --- The app ---------------------------------------------------------------------------


class _Recorder:
    def __init__(self) -> None:
        self.clients: list[httpx.AsyncClient] = []


@pytest.fixture
def recorded_clients(monkeypatch: pytest.MonkeyPatch) -> _Recorder:
    recorder = _Recorder()
    original = new_http_client

    def record(*args: Any, **kwargs: Any) -> httpx.AsyncClient:  # noqa: ANN401
        client = original(*args, **kwargs)
        recorder.clients.append(client)
        return client

    monkeypatch.setattr("ai_service.api.app.new_http_client", record)
    return recorder


def gateway_settings(**changes: Any) -> Settings:  # noqa: ANN401
    values: dict[str, Any] = {
        "database_url": DATABASE_URL,
        "internal_api_token": TOKEN,
        "gateway_service_token": "gateway-token-marker",
        "embedding_provider": "MOCK",
        "max_deadline_ms": 45_000,
        **changes,
    }
    return Settings(**values)


async def test_the_gateway_calls_have_a_client_of_their_own_with_the_deadline_as_timeout(
    recorded_clients: _Recorder, env: Env
) -> None:
    create_app(gateway_settings(), pool=env.pool.as_pool())

    readiness, gateway = recorded_clients.clients
    assert readiness.timeout.read == 1.0
    assert gateway.timeout.read == 45.0
    assert readiness is not gateway


async def test_without_the_gateway_token_only_the_readiness_client_exists(
    recorded_clients: _Recorder, env: Env
) -> None:
    create_app(
        Settings(internal_api_token=SecretStr(TOKEN), database_url=DATABASE_URL),
        pool=env.pool.as_pool(),
    )

    assert len(recorded_clients.clients) == 1


async def test_a_gateway_given_to_the_app_gets_no_second_client(
    recorded_clients: _Recorder, make_app: MakeApp
) -> None:
    make_app(gateway_service_token="gateway-token-marker")  # noqa: S106

    assert len(recorded_clients.clients) == 1


async def test_both_http_clients_are_closed_at_shutdown(
    recorded_clients: _Recorder, env: Env
) -> None:
    app = create_app(gateway_settings(), pool=env.pool.as_pool())

    async with app.router.lifespan_context(app):
        assert [c.is_closed for c in recorded_clients.clients] == [False, False]

    assert [c.is_closed for c in recorded_clients.clients] == [True, True]


async def test_the_readiness_client_is_closed_although_the_gateway_client_fails_to_close(
    recorded_clients: _Recorder, env: Env
) -> None:
    app = create_app(gateway_settings(), pool=env.pool.as_pool())
    readiness, gateway = recorded_clients.clients

    async def broken() -> None:
        raise RuntimeError("close failed")

    gateway.aclose = broken  # type: ignore[method-assign]
    with pytest.raises(RuntimeError, match="close failed"):
        async with app.router.lifespan_context(app):
            pass

    assert readiness.is_closed


async def test_the_real_gateway_client_is_used_when_the_token_is_set(
    env: Env, make_client: ClientFactory
) -> None:
    # Nothing listens there: the route is configured (it is not the 503 of a missing token), and
    # the answer is the mapped error of the real client.
    settings = gateway_settings(gateway_host="127.0.0.1", gateway_port=1)
    app = create_app(settings, pool=env.pool.as_pool())

    async with app.router.lifespan_context(app), make_client(app) as client:
        response = await client.post(URL, content=json.dumps(payload()), headers=headers())

    assert response.status_code == 503
    error = error_of(response)
    assert error["details"] == {"dependency": "gateway"}
    assert error["retryable"] is True
    assert "gateway-token-marker" not in response.text
