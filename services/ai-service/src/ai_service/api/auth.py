"""The service token of ``/internal/v1/*`` (internal-ai.yaml, `serviceToken`)."""

import hmac
from collections.abc import Awaitable, Callable
from http import HTTPStatus
from typing import Annotated, Final

from fastapi import Security
from fastapi.security import HTTPAuthorizationCredentials, HTTPBearer
from pydantic import SecretStr

from ai_service.api.errors import ApiError, Error

# auto_error=False: FastAPI's own refusal is not an `ErrorResponse`.
_BEARER: Final = HTTPBearer(scheme_name="serviceToken", auto_error=False)

type _Credentials = Annotated[HTTPAuthorizationCredentials | None, Security(_BEARER)]


def require_service_token(expected: SecretStr | None) -> Callable[..., Awaitable[None]]:
    """Return a dependency that refuses a request without the token.

    Without a configured token it refuses every request. FastAPI runs the dependencies of a
    router before it checks the parameters of the route, so a wrong token always wins.
    """
    expected_bytes = None if expected is None else expected.get_secret_value().encode()

    async def check(credentials: _Credentials) -> None:
        # Bytes: compare_digest refuses a str that is not ASCII, and a header may hold one.
        if (
            expected_bytes is None
            or credentials is None
            or not hmac.compare_digest(credentials.credentials.encode(), expected_bytes)
        ):
            error = Error(
                code="unauthenticated",
                message="Service token is missing or invalid",
                retryable=False,
            )
            raise ApiError(HTTPStatus.UNAUTHORIZED, error, {"WWW-Authenticate": "Bearer"})

    return check
