"""``POST /internal/v1/chat/generate`` (internal-ai.yaml, tag `chat`).

The handler reads the body itself. With a body parameter, FastAPI would read it before the token
check and outside the deadline.
"""

import logging
import math
import uuid
from collections.abc import Mapping
from http import HTTPStatus
from time import monotonic
from typing import Annotated, Any, Final, Literal

from fastapi import APIRouter, Header
from fastapi.exceptions import RequestValidationError
from pydantic import BaseModel, ConfigDict, Field, ValidationError, WithJsonSchema
from starlette.requests import ClientDisconnect, Request

from ai_service.answering.citations import Grounding
from ai_service.answering.service import (
    Answer,
    AnswerError,
    AnswerService,
    EmbeddingProfileError,
    Question,
    Tokens,
    elapsed_ms,
)
from ai_service.api.errors import (
    ApiError,
    Error,
    ErrorCode,
    ErrorResponse,
    dependency_unavailable,
)
from ai_service.api.internal import (
    DeadlineMsHeader,
    RequestIdHeader,
    TraceparentHeader,
    request_deadline,
)
from ai_service.api.request_id import REQUEST_ID_JSON_SCHEMA
from ai_service.gateway.errors import GatewayError, GatewayTimeoutError
from ai_service.gateway.models import CallContext, ChatMessage, IdempotencyHashes

# uvicorn configures only its own loggers (see ai_service.api.documents).
logger = logging.getLogger("uvicorn.error")

MAX_MESSAGE_LENGTH: Final = 2000
MAX_BODY_BYTES: Final = 256 * 1024
# For a 409 of the gateway without Retry-After, which the contract requires.
DEFAULT_RETRY_AFTER_S: Final = 5

_SHA256_HEX: Final = r"^[0-9a-f]{64}$"
KeyHashHeader = Annotated[str, Header(alias="X-Idempotency-Key-Hash", pattern=_SHA256_HEX)]
RequestHashHeader = Annotated[str, Header(alias="X-Idempotency-Request-Hash", pattern=_SHA256_HEX)]


class _Model(BaseModel):
    # hide_input_in_errors: the models hold the question and the answer, and an error may reach
    # the log.
    model_config = ConfigDict(frozen=True, extra="forbid", hide_input_in_errors=True)


class HistoryMessage(_Model):
    role: Literal["user", "assistant"]
    content: str = Field(min_length=1, repr=False)


class GenerateRequest(_Model):
    workspace_id: uuid.UUID
    site_id: uuid.UUID
    session_id: uuid.UUID
    message: str = Field(min_length=1, max_length=MAX_MESSAGE_LENGTH, repr=False)
    history: list[HistoryMessage]


class CitationItem(_Model):
    label: str = Field(pattern=r"^S[1-9][0-9]*$")
    document_id: uuid.UUID
    version_id: uuid.UUID
    chunk_id: uuid.UUID
    title_at_generation: str = Field(repr=False)
    # Always null for now: the chunks have no section yet. The schema is written out, because
    # pydantic's own `anyOf` is not the one of the contract.
    section: Annotated[str | None, WithJsonSchema({"type": ["string", "null"]})] = None


class TokenUsage(_Model):
    input_tokens: int = Field(ge=0)
    output_tokens: int = Field(ge=0)


class Usage(_Model):
    answer: TokenUsage
    request: TokenUsage


class Latency(_Model):
    total_ms: int = Field(ge=0)
    condense_ms: int = Field(ge=0)
    retrieval_ms: int = Field(ge=0)
    llm_ms: int = Field(ge=0)


class GenerateResponse(_Model):
    answer: str = Field(repr=False)
    grounding: Grounding
    citations: list[CitationItem]
    replayed: bool
    provider: str
    model: str
    usage: Usage
    latency: Latency
    request_id: Annotated[str, Field(json_schema_extra=REQUEST_ID_JSON_SCHEMA)]


def _request_body() -> dict[str, Any]:
    """`GenerateRequest` for the exported schema, because the route has no body parameter."""
    schema = GenerateRequest.model_json_schema()
    # Inlined: a $ref would point into `components`, where FastAPI does not put this model.
    schema["properties"]["history"]["items"] = schema.pop("$defs")["HistoryMessage"]
    return {"required": True, "content": {"application/json": {"schema": schema}}}


_RETRY_AFTER: Final[dict[str, Any]] = {"schema": {"type": "integer", "minimum": 0}}
_RESPONSES: Final[dict[int | str, dict[str, Any]]] = {
    HTTPStatus.BAD_REQUEST: {"model": ErrorResponse},
    HTTPStatus.UNAUTHORIZED: {
        "model": ErrorResponse,
        "headers": {"WWW-Authenticate": {"required": True, "schema": {"type": "string"}}},
    },
    HTTPStatus.CONFLICT: {
        "model": ErrorResponse,
        "headers": {"Retry-After": {"required": True, **_RETRY_AFTER}},
    },
    HTTPStatus.REQUEST_ENTITY_TOO_LARGE: {"model": ErrorResponse},
    HTTPStatus.UNPROCESSABLE_ENTITY: {"model": ErrorResponse},
    HTTPStatus.TOO_MANY_REQUESTS: {
        "model": ErrorResponse,
        "headers": {"Retry-After": _RETRY_AFTER},
    },
    HTTPStatus.INTERNAL_SERVER_ERROR: {"model": ErrorResponse},
    HTTPStatus.BAD_GATEWAY: {"model": ErrorResponse},
    HTTPStatus.SERVICE_UNAVAILABLE: {
        "model": ErrorResponse,
        "headers": {"Retry-After": _RETRY_AFTER},
    },
    HTTPStatus.GATEWAY_TIMEOUT: {"model": ErrorResponse},
}


def build_chat_router(
    service: AnswerService | None, *, history_max_messages: int, max_deadline_ms: int
) -> APIRouter:
    """Without a service (no gateway token) every request is ``503``."""
    router = APIRouter(tags=["chat"])

    @router.post(
        "/chat/generate",
        operation_id="generateChatAnswer",
        responses=_RESPONSES,
        openapi_extra={"requestBody": _request_body()},
    )
    async def generate_chat_answer(
        request: Request,
        request_id: RequestIdHeader,
        deadline_ms: DeadlineMsHeader,
        key_hash: KeyHashHeader,
        request_hash: RequestHashHeader,
        traceparent: TraceparentHeader = None,
    ) -> GenerateResponse:
        started = monotonic()
        async with request_deadline(deadline_ms, max_ms=max_deadline_ms):
            if service is None:
                # Configuration: another try cannot help.
                raise dependency_unavailable("gateway", retryable=False)
            body = _parse_body(await _read_body(request), history_max_messages)
            question = Question(
                context=CallContext(
                    workspace_id=body.workspace_id,
                    request_id=request_id,
                    # One deadline for all calls, and the time for reading the body counts.
                    deadline=started + deadline_ms / 1000,
                ),
                site_id=body.site_id,
                idempotency=IdempotencyHashes(key_hash=key_hash, request_hash=request_hash),
                message=body.message,
                history=[ChatMessage(role=m.role, content=m.content) for m in body.history],
            )
            try:
                answer = await service.answer(question)
            except AnswerError as exc:
                raise _gateway_failure(exc, request_id) from None
            except EmbeddingProfileError:
                # Configuration too; the service has logged it.
                raise dependency_unavailable("embedding_profile", retryable=False) from None
            return _respond(answer, request_id, started)

    return router


async def _read_body(request: Request) -> bytes:
    body = bytearray()
    try:
        async for chunk in request.stream():
            body += chunk
            if len(body) > MAX_BODY_BYTES:
                raise _validation_failed([("body", f"must have at most {MAX_BODY_BYTES} bytes")])
    except ClientDisconnect:
        # Nobody reads the answer; it keeps the disconnect out of the error log.
        error = Error(
            code="invalid_request", message="The client closed the connection", retryable=False
        )
        raise ApiError(HTTPStatus.BAD_REQUEST, error) from None
    return bytes(body)


def _parse_body(data: bytes, history_max_messages: int) -> GenerateRequest:
    try:
        body = GenerateRequest.model_validate_json(data)
    except ValidationError as exc:
        # As FastAPI reports a body parameter, so its handler answers 400, 413 or 422.
        errors = exc.errors(include_url=False, include_input=False)
        raise RequestValidationError(
            [{**error, "loc": ("body", *error["loc"])} for error in errors]
        ) from None
    broken: list[tuple[str, str]] = []
    if not body.message.strip():
        broken.append(("message", "must not be blank"))
    if len(body.history) > history_max_messages:
        broken.append(("history", f"must have at most {history_max_messages} messages"))
    if broken:
        raise _validation_failed(broken)
    return body


def _validation_failed(fields: list[tuple[str, str]]) -> ApiError:
    error = Error(
        code="validation_failed",
        message="Request body failed validation",
        retryable=False,
        details={"fields": [{"path": path, "reason": reason} for path, reason in fields]},
    )
    return ApiError(HTTPStatus.UNPROCESSABLE_ENTITY, error)


def _respond(answer: Answer, request_id: str, started: float) -> GenerateResponse:
    latency = Latency(
        total_ms=elapsed_ms(started),
        # There is no condense call: a follow-up is searched with the question before it.
        condense_ms=0,
        retrieval_ms=answer.retrieval_ms,
        llm_ms=answer.llm_ms,
    )
    checked = answer.checked
    # Numbers and codes only: never the question, the answer or a title. finish_reason is here
    # because the contract has no field for it, and `length` means that the answer was cut.
    logger.info(
        "answer: request_id=%s sources=%s citations=%s grounding=%s replayed=%s"
        " finish_reason=%s total_ms=%s retrieval_ms=%s llm_ms=%s",
        request_id,
        answer.sources,
        len(checked.citations),
        checked.grounding,
        answer.replayed,
        answer.finish_reason,
        latency.total_ms,
        latency.retrieval_ms,
        latency.llm_ms,
    )
    return GenerateResponse(
        answer=checked.text,
        grounding=checked.grounding,
        citations=[
            CitationItem(
                label=citation.label,
                document_id=citation.source.document_id,
                version_id=citation.source.version_id,
                chunk_id=citation.source.chunk_id,
                title_at_generation=citation.source.title_at_generation,
            )
            for citation in checked.citations
        ],
        replayed=answer.replayed,
        provider=answer.provider,
        model=answer.model,
        usage=Usage(
            answer=_token_usage(answer.answer_usage), request=_token_usage(answer.request_usage)
        ),
        latency=latency,
        request_id=request_id,
    )


def _token_usage(tokens: Tokens) -> TokenUsage:
    return TokenUsage(input_tokens=tokens.input_tokens, output_tokens=tokens.output_tokens)


def _gateway_failure(failure: AnswerError, request_id: str) -> ApiError:
    """Log the gateway's error, and return the one of our contract for it."""
    exc = failure.error
    answer = _map_gateway_error(exc)
    # Not the gateway's message. A 500 is a wrong token or a bug, so somebody has to look at it.
    logger.log(
        logging.ERROR
        if answer.status_code == HTTPStatus.INTERNAL_SERVER_ERROR
        else logging.WARNING,
        "gateway error: request_id=%s step=%s status=%s code=%s",
        request_id,
        failure.step,
        exc.status,
        exc.code,
    )
    return answer


def _map_gateway_error(exc: GatewayError) -> ApiError:
    """``retryable`` of our answer means: a retry with the same idempotency key can succeed.

    For an answer of the gateway, its own flag is used. Our own failures (no answer, or an
    unreadable one) are retryable, although the client marks most of them as not: its flag speaks
    about repeating a paid call without a key. A keyed `generate` goes on in the gateway after we
    disconnect, and its result is stored, so a retry with the key gets that answer.
    """
    match exc.status, exc.code:
        case HTTPStatus.CONFLICT, "request_in_progress":
            return _error(
                HTTPStatus.CONFLICT,
                "request_in_progress",
                "A request with this idempotency key is still being processed",
                retryable=True,
                retry_after=(DEFAULT_RETRY_AFTER_S if exc.retry_after is None else exc.retry_after),
            )
        case HTTPStatus.UNPROCESSABLE_ENTITY, "idempotency_key_reuse":
            return _error(
                HTTPStatus.UNPROCESSABLE_ENTITY,
                "idempotency_key_reuse",
                "This idempotency key was already used with a different request",
                retryable=False,
            )
        case HTTPStatus.PAYMENT_REQUIRED, "budget_exceeded":
            return _error(
                HTTPStatus.TOO_MANY_REQUESTS,
                "budget_exceeded",
                "The budget is exhausted",
                retryable=exc.retryable,
            )
        case HTTPStatus.TOO_MANY_REQUESTS, "rate_limited":
            return _error(
                HTTPStatus.TOO_MANY_REQUESTS,
                "rate_limited",
                "Too many requests, retry later",
                retryable=exc.retryable,
                retry_after=exc.retry_after,
            )
        case HTTPStatus.BAD_GATEWAY, "provider_error":
            return _error(
                HTTPStatus.BAD_GATEWAY,
                "provider_error",
                "The model provider returned an error",
                retryable=exc.retryable,
            )
        case HTTPStatus.SERVICE_UNAVAILABLE, "provider_unavailable":
            return _error(
                HTTPStatus.SERVICE_UNAVAILABLE,
                "provider_unavailable",
                "The answer service is temporarily unavailable",
                retryable=exc.retryable,
                retry_after=exc.retry_after,
            )
        case HTTPStatus.SERVICE_UNAVAILABLE, "dependency_unavailable":
            return _gateway_unavailable(retryable=exc.retryable, retry_after=exc.retry_after)
        case HTTPStatus.GATEWAY_TIMEOUT, "timeout":
            return _timeout(retryable=exc.retryable)
        case None, _ if isinstance(exc, GatewayTimeoutError):
            return _timeout(retryable=True)
        case None, _:
            # No connection, or a 2xx answer that we cannot read.
            return _gateway_unavailable(retryable=True)
        case status, "unexpected_response" if status >= HTTPStatus.INTERNAL_SERVER_ERROR:
            # A proxy, or a gateway that crashed. A lower status without our error format comes
            # from a wrong address, which no retry can cure.
            return _gateway_unavailable(retryable=True)
        case _:
            return _error(
                HTTPStatus.INTERNAL_SERVER_ERROR,
                "internal_error",
                "Internal server error",
                retryable=False,
            )


def _timeout(*, retryable: bool) -> ApiError:
    return _error(
        HTTPStatus.GATEWAY_TIMEOUT, "timeout", "The request deadline expired", retryable=retryable
    )


def _gateway_unavailable(*, retryable: bool, retry_after: float | None = None) -> ApiError:
    return _error(
        HTTPStatus.SERVICE_UNAVAILABLE,
        "dependency_unavailable",
        "A required dependency is unavailable",
        retryable=retryable,
        retry_after=retry_after,
        details={"dependency": "gateway"},
    )


def _error(
    status: HTTPStatus,
    code: ErrorCode,
    message: str,
    *,
    retryable: bool,
    retry_after: float | None = None,
    details: dict[str, Any] | None = None,
) -> ApiError:
    # Rounded up: a whole number of seconds, and never too early.
    headers: Mapping[str, str] | None = (
        None if retry_after is None else {"Retry-After": str(math.ceil(retry_after))}
    )
    error = Error(code=code, message=message, retryable=retryable, details=details)
    return ApiError(status, error, headers)
