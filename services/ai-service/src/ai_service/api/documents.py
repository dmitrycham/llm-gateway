"""``POST /internal/v1/workspaces/{workspace_id}/documents`` (internal-ai.yaml, tag `documents`).

The handler reads the form itself. With ``File()`` and ``Form()`` parameters, FastAPI would
read the whole body before it runs the token check.
"""

import logging
import re
import uuid
from dataclasses import dataclass
from http import HTTPStatus
from typing import Any, Final

from fastapi import APIRouter
from pydantic import BaseModel, ConfigDict
from python_multipart.multipart import parse_options_header
from starlette.datastructures import FormData, UploadFile
from starlette.requests import ClientDisconnect, Request
from starlette.types import Message

from ai_service.api.errors import (
    ApiError,
    DocumentError,
    DocumentErrorResponse,
    Error,
    ErrorResponse,
    dependency_unavailable,
)
from ai_service.api.internal import (
    DeadlineMsHeader,
    RequestIdHeader,
    TraceparentHeader,
    request_deadline,
)
from ai_service.documents.storage import (
    EmptyFileError,
    StorageUnavailableError,
    UnsupportedFileError,
)
from ai_service.documents.upload import (
    DocumentNotFoundError,
    DocumentUploader,
    NewUpload,
    TooManyJobsError,
)

# uvicorn configures only its own loggers, so an INFO line on ai_service.* is not shown (see
# ai_service.telemetry).
logger = logging.getLogger("uvicorn.error")

MAX_TITLE_LENGTH: Final = 200
MAX_PART_BYTES: Final = 64 * 1024
# On top of the file: the two text fields and the multipart overhead.
MAX_EXTRA_BYTES: Final = 2 * MAX_PART_BYTES

# Spaces and line ends that may follow the closing delimiter of a form. Clients send one CRLF.
_MAX_TRAILING_SPACE: Final = 64
_MULTIPART: Final = "multipart/form-data"
# Stricter than uuid.UUID(), which also takes braces, "urn:uuid:" and no hyphens.
_UUID: Final = re.compile(r"[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}")


class IngestionAccepted(BaseModel):
    model_config = ConfigDict(frozen=True, extra="forbid")

    document_id: uuid.UUID
    version_id: uuid.UUID
    job_id: uuid.UUID
    deduplicated: bool


# `UploadDocumentRequest` in the contract. Written out, because the route has no body parameter.
_REQUEST_BODY: Final[dict[str, Any]] = {
    "required": True,
    "content": {
        _MULTIPART: {
            "schema": {
                "type": "object",
                "additionalProperties": False,
                "required": ["file", "title"],
                "properties": {
                    "file": {"type": "string", "contentMediaType": "application/octet-stream"},
                    "title": {"type": "string", "minLength": 1, "maxLength": MAX_TITLE_LENGTH},
                    "document_id": {"type": "string", "format": "uuid"},
                },
            },
            "encoding": {"file": {"contentType": "*/*"}},
        }
    },
}

_RESPONSES: Final[dict[int | str, dict[str, Any]]] = {
    HTTPStatus.BAD_REQUEST: {"model": ErrorResponse},
    HTTPStatus.UNAUTHORIZED: {
        "model": ErrorResponse,
        "headers": {"WWW-Authenticate": {"required": True, "schema": {"type": "string"}}},
    },
    HTTPStatus.NOT_FOUND: {"model": DocumentErrorResponse},
    HTTPStatus.REQUEST_ENTITY_TOO_LARGE: {"model": DocumentErrorResponse},
    HTTPStatus.UNPROCESSABLE_ENTITY: {"model": DocumentErrorResponse},
    HTTPStatus.TOO_MANY_REQUESTS: {"model": DocumentErrorResponse},
    HTTPStatus.INTERNAL_SERVER_ERROR: {"model": ErrorResponse},
    HTTPStatus.SERVICE_UNAVAILABLE: {
        "model": ErrorResponse,
        "headers": {"Retry-After": {"schema": {"type": "integer", "minimum": 0}}},
    },
    HTTPStatus.GATEWAY_TIMEOUT: {"model": ErrorResponse},
}


@dataclass(frozen=True, slots=True)
class _Fields:
    file: UploadFile
    title: str
    document_id: uuid.UUID | None


def build_documents_router(
    uploader: DocumentUploader | None, *, max_file_bytes: int, max_deadline_ms: int
) -> APIRouter:
    """Without an uploader (no documents directory) every upload is ``503``."""
    router = APIRouter(tags=["documents"])

    @router.post(
        "/workspaces/{workspace_id}/documents",
        operation_id="uploadDocument",
        status_code=HTTPStatus.ACCEPTED,
        responses=_RESPONSES,
        openapi_extra={"requestBody": _REQUEST_BODY},
    )
    async def upload_document(
        request: Request,
        workspace_id: uuid.UUID,
        request_id: RequestIdHeader,
        deadline_ms: DeadlineMsHeader,
        traceparent: TraceparentHeader = None,
    ) -> IngestionAccepted:
        async with request_deadline(deadline_ms, max_ms=max_deadline_ms):
            if uploader is None:
                # Configuration: another try cannot help.
                raise dependency_unavailable("storage", retryable=False)
            form = await _read_form(request, max_file_bytes)
            try:
                fields = _check_fields(form)
                new = NewUpload(
                    workspace_id=workspace_id,
                    title=fields.title,
                    document_id=fields.document_id,
                    source=fields.file.file,
                )
                try:
                    result = await uploader.upload(new)
                except _REFUSALS as exc:
                    raise _refusal(exc) from exc
                # IDs and numbers only: never the title, the file name, the path or the text.
                logger.info(
                    "upload: request_id=%s document_id=%s version_id=%s job_id=%s size=%s"
                    " deduplicated=%s",
                    request_id,
                    result.document_id,
                    result.version_id,
                    result.job_id,
                    fields.file.size,
                    result.deduplicated,
                )
            finally:
                await form.close()
            return IngestionAccepted(
                document_id=result.document_id,
                version_id=result.version_id,
                job_id=result.job_id,
                deduplicated=result.deduplicated,
            )

    return router


class _BodyReader:
    """The request's ``receive``, which stops the upload once the body is too large."""

    def __init__(self, request: Request, max_bytes: int, max_file_bytes: int) -> None:
        self._receive = request.receive
        self._max_bytes = max_bytes
        self._max_file_bytes = max_file_bytes
        self._size = 0
        # The parser takes the boundary from the header with the same function. Without one,
        # it refuses the body itself.
        _, options = parse_options_header(request.headers.get("content-type"))
        self._closing = b"--" + options.get(b"boundary", b"") + b"--"
        self._tail_size = len(self._closing) + _MAX_TRAILING_SPACE
        self._tail = b""

    async def __call__(self) -> Message:
        message = await self._receive()
        body: bytes = message.get("body", b"")
        self._size += len(body)
        if self._size > self._max_bytes:
            raise _file_too_large(self._max_file_bytes)
        self._tail = (self._tail + body[-self._tail_size :])[-self._tail_size :]
        return message

    @property
    def cut_off(self) -> bool:
        """Whether the body does not end with ``--boundary--``; the parser allows that.

        The whole delimiter counts: a body cut right after the ``--`` of the next one ends with
        ``--`` too. Text after it (an epilogue) is refused as well; no known client sends one.
        """
        return not self._tail.rstrip(b" \t\r\n").endswith(self._closing)


async def _read_form(request: Request, max_file_bytes: int) -> FormData:
    """Read the body into a form. The caller closes it."""
    content_type = request.headers.get("content-type", "").partition(";")[0].strip().lower()
    if content_type != _MULTIPART:
        # Starlette returns an empty form for another type.
        raise _invalid_body(f"The request body must be {_MULTIPART}")
    max_bytes = max_file_bytes + MAX_EXTRA_BYTES
    content_length = request.headers.get("content-length", "")
    # Cut to 20 digits: int() refuses a number with thousands of them.
    if content_length.isdecimal() and int(content_length[:20]) > max_bytes:
        raise _file_too_large(max_file_bytes)

    reader = _BodyReader(request, max_bytes, max_file_bytes)
    try:
        # Starlette answers a malformed body, a second file or a third field with 400.
        form = await Request(request.scope, reader).form(
            max_files=1, max_fields=2, max_part_size=MAX_PART_BYTES
        )
    except ClientDisconnect:
        # Nobody reads the answer; it keeps the disconnect out of the error log.
        raise _invalid_body("The client closed the connection") from None
    except OSError as exc:
        # The parser keeps a large file in the temporary directory.
        raise dependency_unavailable("storage") from exc
    try:
        files = [value for value in form.values() if isinstance(value, UploadFile)]
        if any((file.size or 0) > max_file_bytes for file in files):
            raise _file_too_large(max_file_bytes)
        if reader.cut_off:
            # The parser drops the part that was cut off without an error. Without this check, an
            # upload that lost its `document_id` would create a new document.
            raise _invalid_body("The multipart body is incomplete")
    except ApiError:
        await form.close()
        raise
    return form


def _check_fields(form: FormData) -> _Fields:
    """Check every field, and report all broken ones together, without their values."""
    errors: list[tuple[str, str]] = []

    files = form.getlist("file")
    file = files[0] if len(files) == 1 else None
    if not isinstance(file, UploadFile):
        errors.append(("file", "exactly one file is required"))

    titles = form.getlist("title")
    title = titles[0] if len(titles) == 1 else None
    if not isinstance(title, str):
        errors.append(("title", "exactly one text field is required"))
    elif reason := _title_problem(title):
        errors.append(("title", reason))

    document_ids = form.getlist("document_id")
    document_id: uuid.UUID | None = None
    if document_ids:
        value = document_ids[0]
        if len(document_ids) == 1 and isinstance(value, str) and _UUID.fullmatch(value):
            document_id = uuid.UUID(value)
        else:
            errors.append(("document_id", "must be one UUID"))

    if form.keys() - {"file", "title", "document_id"}:
        # Not its name: that comes from the client too.
        errors.append(("body", "only file, title and document_id are allowed"))

    if errors or not isinstance(file, UploadFile) or not isinstance(title, str):
        raise _validation_failed(errors)
    return _Fields(file=file, title=title, document_id=document_id)


def _title_problem(title: str) -> str | None:
    if not 1 <= len(title) <= MAX_TITLE_LENGTH:
        return f"must have 1 to {MAX_TITLE_LENGTH} characters"
    if not title.strip():
        return "must not be blank"
    # PostgreSQL text holds neither a NUL nor a lone surrogate, which some charsets of the
    # Content-Type header can decode to.
    if any(char == "\x00" or "\ud800" <= char <= "\udfff" for char in title):
        return "must not contain a NUL or an invalid character"
    return None


_REFUSALS: Final = (
    DocumentNotFoundError,
    EmptyFileError,
    StorageUnavailableError,
    TooManyJobsError,
    UnsupportedFileError,
)


def _refusal(exc: Exception) -> ApiError:
    """The answer for an expected error of the upload (``_REFUSALS``)."""
    match exc:
        case DocumentNotFoundError():
            return ApiError(
                HTTPStatus.NOT_FOUND,
                DocumentError(code="not_found", message="Document not found", retryable=False),
            )
        case TooManyJobsError(max_active_jobs=limit):
            return ApiError(
                HTTPStatus.TOO_MANY_REQUESTS,
                DocumentError(
                    code="too_many_jobs",
                    message="The workspace has too many active indexing jobs",
                    retryable=True,
                    details={"max_active_jobs": limit},
                ),
            )
        case UnsupportedFileError():
            return ApiError(
                HTTPStatus.UNPROCESSABLE_ENTITY,
                DocumentError(
                    code="unsupported_file_type",
                    message="The file must be UTF-8 text",
                    retryable=False,
                ),
            )
        case EmptyFileError():
            return _validation_failed([("file", "has no text")])
        case _:
            return dependency_unavailable("storage")


def _validation_failed(errors: list[tuple[str, str]]) -> ApiError:
    return ApiError(
        HTTPStatus.UNPROCESSABLE_ENTITY,
        DocumentError(
            code="validation_failed",
            message="Request body failed validation",
            retryable=False,
            details={"fields": [{"path": path, "reason": reason} for path, reason in errors]},
        ),
    )


def _file_too_large(max_file_bytes: int) -> ApiError:
    return ApiError(
        HTTPStatus.REQUEST_ENTITY_TOO_LARGE,
        DocumentError(
            code="file_too_large",
            message="The file exceeds the maximum size",
            retryable=False,
            details={"max_bytes": max_file_bytes},
        ),
    )


def _invalid_body(message: str) -> ApiError:
    error = Error(code="invalid_request", message=message, retryable=False)
    return ApiError(HTTPStatus.BAD_REQUEST, error)
