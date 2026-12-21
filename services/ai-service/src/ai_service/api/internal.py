"""What every ``/internal/v1/*`` route shares: the token check, the headers, the deadline."""

import asyncio
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from http import HTTPStatus
from typing import Annotated

from fastapi import APIRouter, Depends, Header
from pydantic import AfterValidator, SecretStr
from pydantic.json_schema import SkipJsonSchema

from ai_service.api.auth import require_service_token
from ai_service.api.errors import ApiError, Error
from ai_service.api.request_id import HEADER_REQUEST_ID, REQUEST_ID_JSON_SCHEMA
from ai_service.request_context import is_valid_request_id

HEADER_DEADLINE_MS = "X-Request-Deadline-Ms"


def _check_request_id(value: str) -> str:
    if not is_valid_request_id(value):
        raise ValueError("must be a UUID or a ULID")
    return value


# RequestIdMiddleware replaces an invalid ID for the response; here the request is refused.
RequestIdHeader = Annotated[
    str,
    AfterValidator(_check_request_id),
    Header(alias=HEADER_REQUEST_ID, json_schema_extra=REQUEST_ID_JSON_SCHEMA),
]
DeadlineMsHeader = Annotated[int, Header(alias=HEADER_DEADLINE_MS, ge=1)]
# Only for the schema: the tracing middleware reads it and ignores an invalid value.
TraceparentHeader = Annotated[str | SkipJsonSchema[None], Header(alias="traceparent")]


def build_internal_router(token: SecretStr | None) -> APIRouter:
    """The parent of every business route, so that none can miss the token check."""
    return APIRouter(prefix="/internal/v1", dependencies=[Depends(require_service_token(token))])


@asynccontextmanager
async def request_deadline(deadline_ms: int, *, max_ms: int) -> AsyncIterator[None]:
    """Cancel the block when the caller's time budget ends, and answer ``504 timeout``.

    Wrap the whole handler in it, the reading of the body included (spec 4.3).
    """
    if deadline_ms > max_ms:
        field = {"path": f"header.{HEADER_DEADLINE_MS}", "reason": f"must be at most {max_ms}"}
        error = Error(
            code="validation_failed",
            message="The request deadline is above the maximum",
            retryable=False,
            details={"fields": [field]},
        )
        raise ApiError(HTTPStatus.UNPROCESSABLE_ENTITY, error)
    scope = asyncio.timeout(deadline_ms / 1000)
    try:
        async with scope:
            yield
    except TimeoutError:
        # Not every TimeoutError is ours: it is an OSError too.
        if not scope.expired():
            raise
        error = Error(code="timeout", message="The request deadline expired", retryable=True)
        raise ApiError(HTTPStatus.GATEWAY_TIMEOUT, error) from None
