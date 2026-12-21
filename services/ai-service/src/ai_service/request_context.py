"""The ID of the request being served or the job being run, for code without a ``Request``.

``RequestIdMiddleware`` sets it for each HTTP request, and the worker for each job. Tasks
started inside (``asyncio.gather``, ``create_task``) copy the context, so they see the same
ID. Readers: the upload, which stores it with the job, the span processor that puts
``request_id`` on every span (ADR-011) and the HTTP client that forwards ``X-Request-ID`` to
the gateway (ADR-001).
"""

import re
import uuid
from contextvars import ContextVar
from typing import Final

# Same patterns as `RequestId` in internal-ai.yaml: UUID or ULID.
UUID_PATTERN: Final = re.compile(r"[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}")
ULID_PATTERN: Final = re.compile(r"[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25}")

request_id_var: ContextVar[str | None] = ContextVar("request_id", default=None)


def current_request_id() -> str | None:
    return request_id_var.get()


def is_valid_request_id(value: str) -> bool:
    return bool(UUID_PATTERN.fullmatch(value) or ULID_PATTERN.fullmatch(value))


def new_request_id() -> str:
    return str(uuid.uuid4())
