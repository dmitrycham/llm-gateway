"""The request ID of the request being served, for code that has no ``Request`` object.

``RequestIdMiddleware`` sets it for each HTTP request. Tasks started inside the request
(``asyncio.gather``, ``create_task``) copy the context, so they see the same ID. Readers:
the span processor that puts ``request_id`` on every span (ADR-011) and the HTTP client
that forwards ``X-Request-ID`` to the gateway (ADR-001).
"""

from contextvars import ContextVar

request_id_var: ContextVar[str | None] = ContextVar("request_id", default=None)


def current_request_id() -> str | None:
    return request_id_var.get()
