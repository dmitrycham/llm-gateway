"""Requests for the upload endpoint: multipart bodies written by hand, and what to check in them.

Written by hand, not with httpx's ``files=``: the tests need parts that httpx would not send
(two files, a file part named like a text field, a cut-off body) and a body that is read
chunk by chunk.
"""

import asyncio
import uuid
from collections.abc import AsyncIterable, AsyncIterator
from pathlib import Path
from typing import Any, Final

from httpx import AsyncClient, Response

from .conftest import UPLOAD_TOKEN

WORKSPACE: Final = uuid.UUID("00000000-0000-0000-0000-0000000000aa")
URL: Final = f"/internal/v1/workspaces/{WORKSPACE}/documents"
BOUNDARY: Final = "test-boundary"
CONTENT_TYPE: Final = f"multipart/form-data; boundary={BOUNDARY}"
TEXT: Final = b"# Hello\n\nsome text"
# Whatever must never come back in an error body or a log line.
MARKER: Final = "SECRET-MARKER"
# The body size beyond the file that the endpoint allows: the two text fields and the framing.
EXTRA_BYTES: Final = 128 * 1024


def text_part(name: str, value: str) -> bytes:
    return (
        f'--{BOUNDARY}\r\nContent-Disposition: form-data; name="{name}"\r\n\r\n{value}\r\n'
    ).encode()


def file_part(
    data: bytes,
    *,
    name: str = "file",
    filename: str = "notes.md",
    content_type: str = "text/markdown",
) -> bytes:
    head = (
        f'--{BOUNDARY}\r\nContent-Disposition: form-data; name="{name}"; filename="{filename}"\r\n'
        f"Content-Type: {content_type}\r\n\r\n"
    ).encode()
    return head + data + b"\r\n"


def multipart(*parts: bytes, closed: bool = True) -> bytes:
    return b"".join(parts) + (f"--{BOUNDARY}--\r\n".encode() if closed else b"")


def upload_body(data: bytes = TEXT, *, title: str = "A title", **fields: str) -> bytes:
    """The usual body: a file, a title, and any other text fields."""
    texts = [text_part(name, value) for name, value in fields.items()]
    return multipart(file_part(data), text_part("title", title), *texts)


def headers(
    *,
    token: str | None = UPLOAD_TOKEN,
    request_id: str | None = None,
    deadline_ms: int | str | None = 10_000,
    content_type: str | None = CONTENT_TYPE,
    **extra: str,
) -> dict[str, str]:
    values: dict[str, str] = {}
    if token is not None:
        values["Authorization"] = f"Bearer {token}"
    values["X-Request-ID"] = request_id if request_id is not None else str(uuid.uuid4())
    if deadline_ms is not None:
        values["X-Request-Deadline-Ms"] = str(deadline_ms)
    if content_type is not None:
        values["Content-Type"] = content_type
    return {**values, **extra}


async def post(
    client: AsyncClient,
    body: bytes | AsyncIterable[bytes] = b"",
    *,
    url: str = URL,
    **kwargs: Any,  # noqa: ANN401
) -> Response:
    """POST with the usual headers; ``kwargs`` go to ``headers()``."""
    return await client.post(url, content=body, headers=headers(**kwargs))


class CountingBody:
    """A request body that counts the chunks the server has read."""

    def __init__(self, chunks: list[bytes], *, then_hang: bool = False) -> None:
        self._chunks = chunks
        self._then_hang = then_hang
        self.consumed = 0

    async def __aiter__(self) -> AsyncIterator[bytes]:
        for chunk in self._chunks:
            self.consumed += 1
            yield chunk
        if self._then_hang:
            await asyncio.Event().wait()


def files_under(root: Path) -> list[str]:
    return sorted(str(p.relative_to(root)) for p in root.rglob("*") if p.is_file())


def error_of(response: Response) -> dict[str, Any]:
    """The ``error`` object of an error body, after checking the rest of its shape."""
    body = response.json()
    assert set(body) == {"error", "request_id"}
    assert body["request_id"] == response.headers["X-Request-ID"]
    error: dict[str, Any] = body["error"]
    assert {"code", "message", "retryable"} <= set(error)
    return error
