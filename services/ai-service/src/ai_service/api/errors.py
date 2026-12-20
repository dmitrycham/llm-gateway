"""Single error format of internal-ai.yaml (`ErrorResponse`) and the handlers that emit it.

The document routes have codes of their own in the same format (`DocumentErrorResponse`): a
new code in the shared list would be a breaking change for every other operation.
"""

import logging
from collections.abc import Mapping, Sequence
from http import HTTPStatus
from typing import Annotated, Any, Literal

import psycopg
from fastapi import FastAPI
from fastapi.exceptions import RequestValidationError
from fastapi.responses import JSONResponse
from pydantic import BaseModel, ConfigDict, Field
from pydantic.json_schema import SkipJsonSchema
from starlette.exceptions import HTTPException as StarletteHTTPException
from starlette.requests import Request

from ai_service.api.request_id import (
    HEADER_REQUEST_ID,
    REQUEST_ID_JSON_SCHEMA,
    get_request_id,
)

logger = logging.getLogger(__name__)

ErrorCode = Literal[
    "invalid_request",
    "unauthenticated",
    "request_in_progress",
    "message_too_long",
    "validation_failed",
    "idempotency_key_reuse",
    "rate_limited",
    "budget_exceeded",
    "provider_error",
    "provider_unavailable",
    "dependency_unavailable",
    "timeout",
    "internal_error",
]

DocumentErrorCode = Literal[
    "not_found",
    "file_too_large",
    "unsupported_file_type",
    "validation_failed",
    "too_many_jobs",
]


def _drop_default(schema: dict[str, Any]) -> None:
    del schema["default"]


# Optional in the contract, but never null: a body without details has no such key.
# Plain aliases: with `type`, pydantic applies the Field to the alias and not to the field.
_Details = Annotated[dict[str, Any] | SkipJsonSchema[None], Field(json_schema_extra=_drop_default)]
_RequestId = Annotated[str, Field(json_schema_extra=REQUEST_ID_JSON_SCHEMA)]


class _Model(BaseModel):
    model_config = ConfigDict(frozen=True, extra="forbid")


class Error(_Model):
    code: ErrorCode
    # Never holds secrets or user message text (internal-ai.yaml).
    message: str
    retryable: bool
    details: _Details = None


class ErrorResponse(_Model):
    error: Error
    request_id: _RequestId


class DocumentError(_Model):
    code: DocumentErrorCode
    # Never holds a title, a file name or document text.
    message: str
    retryable: bool
    details: _Details = None


class DocumentErrorResponse(_Model):
    error: DocumentError
    request_id: _RequestId


class ApiError(Exception):
    """Ends the request with this error. For code that has no response to return."""

    def __init__(
        self,
        status_code: int,
        error: Error | DocumentError,
        headers: Mapping[str, str] | None = None,
    ) -> None:
        super().__init__(error.code)
        self.status_code = status_code
        self.error = error
        self.headers = headers


def dependency_unavailable(dependency: str, *, retryable: bool = True) -> ApiError:
    """The 503 for a dependency that is down, or not configured (``retryable=False``)."""
    error = Error(
        code="dependency_unavailable",
        message="A required dependency is unavailable",
        retryable=retryable,
        details={"dependency": dependency},
    )
    return ApiError(HTTPStatus.SERVICE_UNAVAILABLE, error)


def error_response(
    request: Request,
    status_code: int,
    error: Error | DocumentError,
    headers: Mapping[str, str] | None = None,
) -> JSONResponse:
    request_id = get_request_id(request)
    body = (
        DocumentErrorResponse(error=error, request_id=request_id)
        if isinstance(error, DocumentError)
        else ErrorResponse(error=error, request_id=request_id)
    )
    return JSONResponse(
        body.model_dump(mode="json", exclude_none=True),
        status_code=status_code,
        # Set here too: the 500 handler runs outside RequestIdMiddleware.
        headers={**(headers or {}), HEADER_REQUEST_ID: request_id},
    )


def _is_request_error(error: Mapping[str, Any]) -> bool:
    """A bad header or a body that is not JSON is 400; a broken field rule is 422."""
    loc = tuple(error.get("loc", ()))
    return (
        error.get("type") == "json_invalid"
        or (len(loc) > 0 and loc[0] == "header")
        # Empty body on a route that requires one: no JSON value at all, not a field rule.
        # A JSON `null` fails with another error type and stays 422.
        or (error.get("type") == "missing" and loc == ("body",))
    )


def _is_message_too_long(error: Mapping[str, Any]) -> bool:
    return (
        tuple(error.get("loc", ())) == ("body", "message")
        and error.get("type") == "string_too_long"
    )


def _field_path(loc: Sequence[Any]) -> str:
    # Body fields are reported as in the contract (`session_id`, not `body.session_id`);
    # other sources keep their prefix (`query.limit`).
    parts = loc[1:] if loc and loc[0] == "body" else loc
    return ".".join(str(part) for part in parts)


async def _on_validation_error(request: Request, exc: RequestValidationError) -> JSONResponse:
    errors: Sequence[Mapping[str, Any]] = exc.errors()
    request_errors = [e for e in errors if _is_request_error(e)]
    if request_errors:
        first = request_errors[0]
        if first["loc"][0] == "body":
            error = Error(
                code="invalid_request",
                message="Request body is not valid JSON",
                retryable=False,
            )
        else:
            header = str(first["loc"][-1])
            error = Error(
                code="invalid_request",
                message=f"Header {header} is missing or invalid",
                retryable=False,
                details={"header": header},
            )
        return error_response(request, HTTPStatus.BAD_REQUEST, error)

    # The one exception to 422 in internal-ai.yaml: an oversized `message` is 413, even
    # when other fields are broken too.
    too_long = next((e for e in errors if _is_message_too_long(e)), None)
    if too_long is not None:
        max_length = too_long.get("ctx", {}).get("max_length")
        error = Error(
            code="message_too_long",
            message="The message exceeds the maximum length",
            retryable=False,
            details={"max_length": max_length} if max_length is not None else None,
        )
        return error_response(request, HTTPStatus.REQUEST_ENTITY_TOO_LARGE, error)

    # `msg` only: `input` may echo user text, which must not reach the error body.
    fields = [{"path": _field_path(e.get("loc", ())), "reason": e.get("msg", "")} for e in errors]
    error = Error(
        code="validation_failed",
        message="Request body failed validation",
        retryable=False,
        details={"fields": fields},
    )
    return error_response(request, HTTPStatus.UNPROCESSABLE_ENTITY, error)


async def _on_http_error(request: Request, exc: StarletteHTTPException) -> JSONResponse:
    if exc.status_code >= HTTPStatus.INTERNAL_SERVER_ERROR:
        return _internal_error(request)
    message = exc.detail if exc.detail else HTTPStatus(exc.status_code).phrase
    error = Error(code="invalid_request", message=message, retryable=False)
    # Keep headers such as `Allow` on 405.
    return error_response(request, exc.status_code, error, headers=exc.headers)


async def _on_api_error(request: Request, exc: ApiError) -> JSONResponse:
    return error_response(request, exc.status_code, exc.error, headers=exc.headers)


async def _on_database_error(request: Request, exc: psycopg.OperationalError) -> JSONResponse:
    # The type and the SQLSTATE only: libpq's message names the host, port and user.
    logger.warning(
        "postgres unavailable: %s sqlstate=%s request_id=%s",
        type(exc).__name__,
        exc.sqlstate,
        get_request_id(request),
    )
    return await _on_api_error(request, dependency_unavailable("postgres"))


def _internal_error(request: Request) -> JSONResponse:
    # Not retryable: the failure may have happened after a paid gateway call.
    error = Error(code="internal_error", message="Internal server error", retryable=False)
    return error_response(request, HTTPStatus.INTERNAL_SERVER_ERROR, error)


async def _on_unhandled_error(request: Request, exc: Exception) -> JSONResponse:
    # No traceback here: ServerErrorMiddleware re-raises after the response, and the
    # server logs it. This line links that traceback to the request ID. The ID is in the
    # text, not only in `extra`: the default logging setup does not print extra fields.
    request_id = get_request_id(request)
    logger.error(
        "unhandled error %s request_id=%s",
        type(exc).__name__,
        request_id,
        extra={"request_id": request_id},
    )
    return _internal_error(request)


def install_error_handlers(app: FastAPI) -> None:
    """Replace FastAPI's default error bodies with the shared `ErrorResponse`."""
    app.exception_handler(RequestValidationError)(_on_validation_error)
    # Starlette's class, not FastAPI's subclass: router 404/405 raise the Starlette one.
    app.exception_handler(StarletteHTTPException)(_on_http_error)
    app.exception_handler(ApiError)(_on_api_error)
    # The pool's PoolTimeout is one too. Other psycopg errors are bugs, so they stay a 500.
    app.exception_handler(psycopg.OperationalError)(_on_database_error)
    # Runs in ServerErrorMiddleware, outside RequestIdMiddleware.
    app.exception_handler(Exception)(_on_unhandled_error)
