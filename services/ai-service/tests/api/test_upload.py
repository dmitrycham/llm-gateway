"""``POST /internal/v1/workspaces/{workspace_id}/documents``: the contract's answers.

Real app, real files under a temporary directory, fake database (tests/uploads/fakes.py).
The SQL and the parallel uploads are covered by tests/test_db_upload.py.
"""

import asyncio
import hashlib
import logging
import threading
import uuid
from collections.abc import Callable, Iterator
from pathlib import Path
from typing import Any

import psycopg
import pytest
from fastapi import FastAPI
from httpx import Response

from ai_service.documents.storage import DocumentStorage
from ai_service.indexing.source import FilesystemSourceReader
from uploads.fakes import FakeDb

from .conftest import ClientFactory
from .upload_http import (
    CONTENT_TYPE,
    EXTRA_BYTES,
    MARKER,
    TEXT,
    URL,
    WORKSPACE,
    CountingBody,
    error_of,
    file_part,
    files_under,
    headers,
    multipart,
    post,
    text_part,
    upload_body,
)

MakeApp = Callable[..., FastAPI]
LIMIT = 1000


async def upload(
    app: FastAPI,
    make_client: ClientFactory,
    body: bytes | None = None,
    **kwargs: Any,  # noqa: ANN401
) -> Response:
    async with make_client(app) as client:
        return await post(client, upload_body() if body is None else body, **kwargs)


def fields_of(response: Response) -> list[dict[str, str]]:
    fields: list[dict[str, str]] = error_of(response)["details"]["fields"]
    return fields


def assert_nothing_left(fake_db: FakeDb, docs_dir: Path) -> None:
    assert fake_db.rows() == (0, 0, 0)
    assert files_under(docs_dir) == []


# --- 202 ----------------------------------------------------------------------------


async def test_a_markdown_file_is_accepted_and_its_file_can_be_read_back(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    request_id = str(uuid.uuid4())

    response = await upload(upload_app, make_client, request_id=request_id)

    assert response.status_code == 202
    assert response.headers["X-Request-ID"] == request_id
    body = response.json()
    assert set(body) == {"document_id", "version_id", "job_id", "deduplicated"}
    assert body["deduplicated"] is False
    for key in ("document_id", "version_id", "job_id"):
        uuid.UUID(body[key])
    ((document_id, document),) = fake_db.documents.items()
    (version,) = fake_db.versions
    (job,) = fake_db.jobs
    assert str(document_id) == body["document_id"]
    assert (document.workspace_id, document.title) == (WORKSPACE, "A title")
    assert str(version.id) == body["version_id"]
    assert (version.number, version.state) == (1, "pending")
    assert version.content_hash == hashlib.sha256(TEXT).digest()
    assert str(job.id) == body["job_id"]
    assert job.status == "queued"
    # What the worker reads: the key relative to the directory.
    assert await FilesystemSourceReader(docs_dir).read(version.storage_path) == TEXT
    assert files_under(docs_dir) == [version.storage_path]


async def test_the_same_content_again_is_deduplicated_with_the_same_ids(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    first = await upload(upload_app, make_client)

    again = await upload(upload_app, make_client, upload_body(title="Another title"))

    assert again.status_code == 202
    assert again.json() == {**first.json(), "deduplicated": True}
    assert fake_db.rows() == (1, 1, 1)
    assert len(files_under(docs_dir)) == 1


async def test_a_document_id_adds_the_next_version(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb
) -> None:
    first = (await upload(upload_app, make_client)).json()

    response = await upload(
        upload_app,
        make_client,
        upload_body(b"second", document_id=first["document_id"]),
    )

    assert response.status_code == 202
    body = response.json()
    assert body["document_id"] == first["document_id"]
    assert body["version_id"] != first["version_id"]
    assert body["deduplicated"] is False
    assert [v.number for v in fake_db.versions] == [1, 2]


async def test_cyrillic_title_and_text_are_accepted(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    text = "Привет, мир! Это документ.".encode()

    response = await upload(upload_app, make_client, upload_body(text, title="Заголовок"))

    assert response.status_code == 202
    assert next(iter(fake_db.documents.values())).title == "Заголовок"
    assert (docs_dir / fake_db.versions[0].storage_path).read_bytes() == text


async def test_a_multibyte_character_across_a_chunk_border_is_accepted(
    upload_app: FastAPI, make_client: ClientFactory
) -> None:
    data = b"a" * (1024 * 1024 - 1) + "я".encode() + b" end"

    response = await upload(upload_app, make_client, upload_body(data))

    assert response.status_code == 202


async def test_the_file_name_and_the_part_type_are_ignored(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    body = multipart(
        file_part(TEXT, filename="../../evil.pdf", content_type="application/pdf"),
        text_part("title", "A title"),
    )

    response = await upload(upload_app, make_client, body)

    assert response.status_code == 202
    (path,) = files_under(docs_dir)
    assert path == fake_db.versions[0].storage_path
    assert "evil" not in path
    assert not (docs_dir.parent / "evil.pdf").exists()


@pytest.mark.parametrize(
    "request_id", ["01ARZ3NDEKTSV4RRFFQ69G5FAV", str(uuid.uuid4()).upper()], ids=["ulid", "upper"]
)
async def test_a_ulid_or_an_uppercase_uuid_is_a_valid_request_id(
    upload_app: FastAPI, make_client: ClientFactory, request_id: str
) -> None:
    response = await upload(upload_app, make_client, request_id=request_id)

    assert response.status_code == 202
    assert response.headers["X-Request-ID"] == request_id


async def test_an_invalid_traceparent_is_accepted(
    upload_app: FastAPI, make_client: ClientFactory
) -> None:
    response = await upload(upload_app, make_client, traceparent="not-a-traceparent")

    assert response.status_code == 202


# --- 400 ----------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("overrides", "header"),
    [
        ({"request_id": "not-an-id"}, "X-Request-ID"),
        ({"request_id": "0123456789"}, "X-Request-ID"),
        ({"deadline_ms": None}, "X-Request-Deadline-Ms"),
        ({"deadline_ms": "soon"}, "X-Request-Deadline-Ms"),
        ({"deadline_ms": "0"}, "X-Request-Deadline-Ms"),
        ({"deadline_ms": "-5"}, "X-Request-Deadline-Ms"),
        ({"deadline_ms": "1.5"}, "X-Request-Deadline-Ms"),
    ],
    ids=["bad-id", "short-id", "no-deadline", "text-deadline", "zero", "negative", "fraction"],
)
async def test_a_bad_header_is_400_and_names_the_header(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    overrides: dict[str, Any],
    header: str,
) -> None:
    response = await upload(upload_app, make_client, **overrides)

    assert response.status_code == 400
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("invalid_request", False)
    assert error["details"] == {"header": header}
    assert_nothing_left(fake_db, docs_dir)


async def test_a_missing_request_id_is_400(upload_app: FastAPI, make_client: ClientFactory) -> None:
    request_headers = headers()
    del request_headers["X-Request-ID"]

    async with make_client(upload_app) as client:
        response = await client.post(URL, content=upload_body(), headers=request_headers)

    assert response.status_code == 400
    assert error_of(response)["details"] == {"header": "X-Request-ID"}


@pytest.mark.parametrize(
    ("content_type", "body"),
    [
        ("application/json", b'{"title": "t"}'),
        ("text/plain", b"hello"),
        (None, b"hello"),
        ("multipart/form-data", upload_body()),
        ("multipart/form-data; boundary=other", upload_body()),
        (CONTENT_TYPE, b"garbage without any boundary line"),
        (CONTENT_TYPE, b""),
        (
            CONTENT_TYPE,
            multipart(
                file_part(TEXT), file_part(b"second", filename="b.md"), text_part("title", "t")
            ),
        ),
        (
            CONTENT_TYPE,
            multipart(text_part("title", "a"), text_part("document_id", "b"), text_part("x", "c")),
        ),
        (CONTENT_TYPE, multipart(file_part(TEXT), text_part("title", "t"), closed=False)),
        (CONTENT_TYPE, multipart(file_part(TEXT), closed=False)[:-6]),
    ],
    ids=[
        "json",
        "text",
        "no-content-type",
        "no-boundary",
        "wrong-boundary",
        "garbage",
        "empty",
        "two-files",
        "three-fields",
        "cut-off-after-title",
        "cut-off-in-file",
    ],
)
async def test_a_body_that_is_not_the_form_is_400(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    content_type: str | None,
    body: bytes,
) -> None:
    async with make_client(upload_app) as client:
        response = await post(client, body, content_type=content_type)

    assert response.status_code == 400
    assert error_of(response)["code"] == "invalid_request"
    assert MARKER not in response.text
    assert_nothing_left(fake_db, docs_dir)


# --- 422 ----------------------------------------------------------------------------

VALID_ID = "3f1d2c4e-8a6b-4c1d-9e2f-0a1b2c3d4e5f"


@pytest.mark.parametrize(
    ("parts", "paths"),
    [
        ([text_part("title", "t")], ["file"]),
        ([file_part(TEXT)], ["title"]),
        ([file_part(TEXT), text_part("title", "")], ["title"]),
        ([file_part(TEXT), text_part("title", "   \t")], ["title"]),
        ([file_part(TEXT), text_part("title", f"{MARKER}" + "t" * 200)], ["title"]),
        ([file_part(TEXT), text_part("title", f"{MARKER}\x00")], ["title"]),
        ([file_part(TEXT), text_part("title", "a"), text_part("title", "b")], ["title"]),
        (
            [file_part(TEXT), text_part("title", "t"), text_part("document_id", f"{MARKER}-x")],
            ["document_id"],
        ),
        (
            [file_part(TEXT), text_part("title", "t"), text_part("document_id", f"{{{VALID_ID}}}")],
            ["document_id"],
        ),
        (
            [
                file_part(TEXT),
                text_part("title", "t"),
                text_part("document_id", VALID_ID.replace("-", "")),
            ],
            ["document_id"],
        ),
        (
            [
                file_part(TEXT),
                text_part("document_id", VALID_ID),
                text_part("document_id", VALID_ID),
            ],
            ["title", "document_id"],
        ),
        ([file_part(TEXT), text_part("title", "t"), text_part(f"{MARKER}-field", "v")], ["body"]),
        ([text_part("file", f"{MARKER} as text"), text_part("title", "t")], ["file"]),
        ([file_part(TEXT, name="title")], ["file", "title"]),
        ([text_part("other", f"{MARKER}")], ["file", "title", "body"]),
    ],
    ids=[
        "no-file",
        "no-title",
        "empty-title",
        "blank-title",
        "title-201",
        "nul-in-title",
        "two-titles",
        "bad-document-id",
        "braces-document-id",
        "no-hyphens-document-id",
        "two-document-ids",
        "unknown-field",
        "file-as-text",
        "title-as-file",
        "everything-wrong",
    ],
)
async def test_a_broken_field_is_422_with_its_path_and_never_its_value(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    parts: list[bytes],
    paths: list[str],
) -> None:
    response = await upload(upload_app, make_client, multipart(*parts))

    assert response.status_code == 422
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("validation_failed", False)
    assert [f["path"] for f in fields_of(response)] == paths
    assert all(set(f) == {"path", "reason"} for f in fields_of(response))
    assert MARKER not in response.text
    assert_nothing_left(fake_db, docs_dir)


async def test_a_title_of_exactly_200_characters_is_accepted(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb
) -> None:
    response = await upload(upload_app, make_client, upload_body(title="я" * 200))

    assert response.status_code == 202
    assert next(iter(fake_db.documents.values())).title == "я" * 200


@pytest.mark.parametrize(
    "data", [b"", b" \n\t ", b"\xef\xbb\xbf"], ids=["empty", "whitespace", "bom-only"]
)
async def test_a_file_without_text_is_422_for_the_file(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    data: bytes,
) -> None:
    response = await upload(upload_app, make_client, upload_body(data))

    assert response.status_code == 422
    assert error_of(response)["code"] == "validation_failed"
    assert fields_of(response) == [{"path": "file", "reason": "has no text"}]
    assert_nothing_left(fake_db, docs_dir)


@pytest.mark.parametrize(
    "data",
    [
        b"\xff\xfe\xfd",
        b"text then a cut \xd1",
        b"nul \x00 inside",
        b"%PDF-1.7\n%\xe2\xe3",
        b"%PDF-1.4 plain text, but a PDF",
    ],
    ids=["invalid-utf8", "cut-multibyte", "nul", "pdf", "pdf-text"],
)
async def test_a_file_that_is_not_text_is_422_unsupported(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    data: bytes,
) -> None:
    response = await upload(upload_app, make_client, upload_body(data))

    assert response.status_code == 422
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("unsupported_file_type", False)
    assert "details" not in error
    assert_nothing_left(fake_db, docs_dir)


async def test_an_invalid_workspace_id_is_422(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb
) -> None:
    async with make_client(upload_app) as client:
        response = await post(
            client, upload_body(), url=f"/internal/v1/workspaces/{MARKER}/documents"
        )

    assert response.status_code == 422
    assert error_of(response)["code"] == "validation_failed"
    assert [f["path"] for f in fields_of(response)] == ["path.workspace_id"]
    assert MARKER not in response.text
    assert fake_db.connections == 0


async def test_a_deadline_above_the_maximum_is_422(
    make_upload_app: MakeApp, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    app = make_upload_app(max_deadline_ms=5000)

    over = await upload(app, make_client, deadline_ms=5001)
    exact = await upload(app, make_client, deadline_ms=5000)

    assert over.status_code == 422
    assert error_of(over)["code"] == "validation_failed"
    assert fields_of(over) == [
        {"path": "header.X-Request-Deadline-Ms", "reason": "must be at most 5000"}
    ]
    assert exact.status_code == 202


# --- 404, 429 -----------------------------------------------------------------------


@pytest.mark.parametrize("target", ["unknown", "deleted", "foreign"])
async def test_a_document_that_is_unknown_deleted_or_foreign_is_404(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    target: str,
) -> None:
    document_id = {
        "unknown": uuid.uuid4(),
        "deleted": fake_db.add_document(WORKSPACE, deleted=True),
        "foreign": fake_db.add_document(uuid.uuid4()),
    }[target]
    rows = fake_db.rows()

    response = await upload(upload_app, make_client, upload_body(document_id=str(document_id)))

    assert response.status_code == 404
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("not_found", False)
    assert str(document_id) not in response.text
    assert fake_db.rows() == rows
    assert files_under(docs_dir) == []


async def test_the_fourth_active_job_is_429_and_a_duplicate_is_not(
    make_upload_app: MakeApp,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
) -> None:
    app = make_upload_app()
    for number in range(3):
        accepted = await upload(app, make_client, upload_body(f"file {number}".encode()))
        assert accepted.status_code == 202
    kept = files_under(docs_dir)

    refused = await upload(app, make_client, upload_body(b"one too many"))
    duplicate = await upload(app, make_client, upload_body(b"file 0"))

    assert refused.status_code == 429
    error = error_of(refused)
    assert (error["code"], error["retryable"]) == ("too_many_jobs", True)
    assert error["details"] == {"max_active_jobs": 3}
    assert duplicate.status_code == 202
    assert duplicate.json()["deduplicated"] is True
    assert fake_db.rows() == (3, 3, 3)
    assert files_under(docs_dir) == kept


async def test_the_limit_comes_from_the_settings(
    make_upload_app: MakeApp, make_client: ClientFactory
) -> None:
    app = make_upload_app(upload_max_active_jobs=1)

    first = await upload(app, make_client, upload_body(b"one"))
    second = await upload(app, make_client, upload_body(b"two"))

    assert (first.status_code, second.status_code) == (202, 429)
    assert error_of(second)["details"] == {"max_active_jobs": 1}


# --- 413 ----------------------------------------------------------------------------


@pytest.fixture
def small_app(make_upload_app: MakeApp) -> FastAPI:
    return make_upload_app(upload_max_bytes=LIMIT)


async def test_a_file_of_exactly_the_limit_passes_and_one_byte_more_does_not(
    small_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    refused = await upload(small_app, make_client, upload_body(b"a" * (LIMIT + 1)))
    assert_nothing_left(fake_db, docs_dir)
    accepted = await upload(small_app, make_client, upload_body(b"a" * LIMIT))

    assert accepted.status_code == 202
    assert refused.status_code == 413
    error = error_of(refused)
    assert (error["code"], error["retryable"]) == ("file_too_large", False)
    assert error["details"] == {"max_bytes": LIMIT}


async def test_a_content_length_over_the_limit_is_refused_before_the_body_is_read(
    small_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    body = CountingBody([upload_body()])

    async with make_client(small_app) as client:
        response = await post(client, body, **{"Content-Length": str(LIMIT + EXTRA_BYTES + 1)})

    assert response.status_code == 413
    assert error_of(response)["code"] == "file_too_large"
    assert body.consumed == 0
    assert_nothing_left(fake_db, docs_dir)


async def test_a_huge_content_length_is_refused_without_an_error(
    small_app: FastAPI, make_client: ClientFactory
) -> None:
    body = CountingBody([upload_body()])

    async with make_client(small_app) as client:
        response = await post(client, body, **{"Content-Length": "9" * 4000})

    assert response.status_code == 413
    assert body.consumed == 0


async def test_without_a_content_length_the_reading_stops_early(
    small_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    chunks = [file_part(b"")[:-2]] + [b"a" * 65_536] * 20
    body = CountingBody(chunks)

    async with make_client(small_app) as client:
        response = await post(client, body)

    assert response.status_code == 413
    assert error_of(response)["details"] == {"max_bytes": LIMIT}
    assert body.consumed < len(chunks)
    assert_nothing_left(fake_db, docs_dir)


async def test_a_text_field_above_64_kib_is_400(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    response = await upload(upload_app, make_client, upload_body(title="t" * (EXTRA_BYTES * 2)))

    assert response.status_code == 400
    assert error_of(response)["code"] == "invalid_request"
    assert_nothing_left(fake_db, docs_dir)


# --- 503 ----------------------------------------------------------------------------


async def test_no_documents_directory_is_503_and_not_retryable(
    make_upload_app: MakeApp, make_client: ClientFactory, fake_db: FakeDb
) -> None:
    app = make_upload_app(documents_dir=None, database_url=None)

    response = await upload(app, make_client)

    assert response.status_code == 503
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("dependency_unavailable", False)
    assert error["details"] == {"dependency": "storage"}
    assert fake_db.connections == 0


async def test_a_missing_directory_is_503_and_is_not_created(
    make_upload_app: MakeApp, make_client: ClientFactory, tmp_path: Path, fake_db: FakeDb
) -> None:
    missing = tmp_path / "not-mounted"
    app = make_upload_app(documents_dir=missing)

    response = await upload(app, make_client)

    assert response.status_code == 503
    error = error_of(response)
    assert (error["retryable"], error["details"]) == (True, {"dependency": "storage"})
    assert not missing.exists()
    assert str(missing) not in response.text
    assert fake_db.connections == 0


async def test_a_full_disk_is_503_and_leaves_no_file(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    def full(*_: object, **__: object) -> None:
        raise OSError(28, "No space left on device", str(docs_dir))

    monkeypatch.setattr(DocumentStorage, "_stage", full)

    response = await upload(upload_app, make_client)

    assert response.status_code == 503
    error = error_of(response)
    assert (error["retryable"], error["details"]) == (True, {"dependency": "storage"})
    assert str(docs_dir) not in response.text
    assert_nothing_left(fake_db, docs_dir)


async def test_an_unreachable_database_is_503_without_the_driver_message(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    fake_db.pool_error = psycopg.OperationalError(f"connection to {MARKER}:5432 refused")
    caplog.set_level(logging.DEBUG)

    response = await upload(upload_app, make_client)

    assert response.status_code == 503
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("dependency_unavailable", True)
    assert error["details"] == {"dependency": "postgres"}
    assert MARKER not in response.text
    assert MARKER not in caplog.text
    assert_nothing_left(fake_db, docs_dir)


async def test_an_error_of_the_commit_is_503_and_keeps_the_file(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    fake_db.commit_error = psycopg.OperationalError("lost")
    fake_db.commit_applies = True

    response = await upload(upload_app, make_client)

    assert response.status_code == 503
    assert error_of(response)["details"] == {"dependency": "postgres"}
    assert files_under(docs_dir) == [fake_db.versions[0].storage_path]


async def test_an_unexpected_error_is_500_and_leaves_no_file(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    fake_db.enqueue_error = RuntimeError(MARKER)

    response = await upload(upload_app, make_client)

    assert response.status_code == 500
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("internal_error", False)
    assert MARKER not in response.text
    assert_nothing_left(fake_db, docs_dir)


# --- 504 ----------------------------------------------------------------------------

DEADLINE_MS = 150


def assert_timeout(response: Response) -> None:
    assert response.status_code == 504
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("timeout", True)


async def test_the_deadline_ends_during_the_body(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    body = CountingBody([upload_body()[:40]], then_hang=True)

    async with make_client(upload_app) as client:
        response = await post(client, body, deadline_ms=DEADLINE_MS)

    assert_timeout(response)
    assert_nothing_left(fake_db, docs_dir)


class Blocker:
    """Holds a file operation in its thread until the test lets it go."""

    def __init__(self) -> None:
        self.entered = threading.Event()
        self.release = threading.Event()

    def wrap(self, original: Callable[..., Any]) -> Callable[..., Any]:
        def blocked(*args: Any, **kwargs: Any) -> Any:  # noqa: ANN401
            self.entered.set()
            assert self.release.wait(10), "the test never released the operation"
            return original(*args, **kwargs)

        return blocked


@pytest.mark.parametrize("operation", ["_stage", "_publish"])
async def test_the_deadline_ends_during_a_file_operation_and_nothing_is_left_behind(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    monkeypatch: pytest.MonkeyPatch,
    operation: str,
) -> None:
    blocker = Blocker()
    monkeypatch.setattr(
        DocumentStorage, operation, blocker.wrap(getattr(DocumentStorage, operation))
    )

    async with make_client(upload_app) as client:
        request = asyncio.create_task(post(client, upload_body(), deadline_ms=DEADLINE_MS))
        await asyncio.to_thread(blocker.entered.wait, 10)
        await asyncio.sleep(DEADLINE_MS * 3 / 1000)
        # The deadline has passed, but the thread still runs: the answer waits for it, so
        # that its late rename cannot leave a file behind the clean-up.
        assert not request.done()
        blocker.release.set()
        response = await request

    assert_timeout(response)
    assert_nothing_left(fake_db, docs_dir)


async def test_the_deadline_ends_during_the_transaction(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    fake_db.enqueue_hangs = True

    response = await upload(upload_app, make_client, deadline_ms=DEADLINE_MS)

    assert_timeout(response)
    assert_nothing_left(fake_db, docs_dir)


async def test_the_deadline_ends_during_the_commit_and_the_file_stays(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    fake_db.commit_hangs = True

    response = await upload(upload_app, make_client, deadline_ms=DEADLINE_MS)

    assert_timeout(response)
    # The version may exist, so its file does.
    assert len(files_under(docs_dir)) == 1
    assert files_under(docs_dir)[0].startswith("workspaces/")


# --- A client that goes away, and the logs -------------------------------------------


async def test_a_client_that_disconnects_is_no_unhandled_error(
    upload_app: FastAPI,
    fake_db: FakeDb,
    docs_dir: Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    caplog.set_level(logging.DEBUG)
    messages: Iterator[dict[str, Any]] = iter(
        [
            {"type": "http.request", "body": upload_body()[:40], "more_body": True},
            {"type": "http.disconnect"},
        ]
    )
    sent: list[dict[str, Any]] = []

    async def receive() -> dict[str, Any]:
        return next(messages)

    async def send(message: dict[str, Any]) -> None:
        sent.append(message)

    request_headers = [(k.lower().encode(), v.encode()) for k, v in headers().items()]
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
        "headers": request_headers,
        "client": ("127.0.0.1", 1234),
        "server": ("test", 80),
    }

    await upload_app(scope, receive, send)  # type: ignore[arg-type]

    # Nobody reads the answer; the point is that no error comes out of the app or the log.
    assert not [r for r in caplog.records if r.levelno >= logging.ERROR]
    assert "Traceback" not in caplog.text
    assert_nothing_left(fake_db, docs_dir)


async def test_one_log_line_per_upload_with_ids_and_no_user_text(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    caplog.set_level(logging.DEBUG)
    text = f"{MARKER} text of the file".encode()
    body = multipart(
        file_part(text, filename=f"{MARKER}.md"), text_part("title", f"{MARKER} title")
    )
    request_id = str(uuid.uuid4())

    response = await upload(upload_app, make_client, body, request_id=request_id)

    assert response.status_code == 202
    lines = [r.getMessage() for r in caplog.records if r.getMessage().startswith("upload:")]
    assert len(lines) == 1
    ids = response.json()
    for expected in (
        f"request_id={request_id}",
        f"document_id={ids['document_id']}",
        f"version_id={ids['version_id']}",
        f"job_id={ids['job_id']}",
        f"size={len(text)}",
        "deduplicated=False",
    ):
        assert expected in lines[0]
    assert MARKER not in caplog.text
    assert str(docs_dir) not in caplog.text
    assert fake_db.versions[0].storage_path not in caplog.text


async def test_no_refusal_logs_user_text(
    upload_app: FastAPI,
    make_client: ClientFactory,
    caplog: pytest.LogCaptureFixture,
) -> None:
    caplog.set_level(logging.DEBUG)
    bodies = [
        upload_body(f"{MARKER}".encode() + b"\xff", title=f"{MARKER} title"),
        upload_body(f"{MARKER} \x00".encode(), title=MARKER),
        upload_body(f"{MARKER}".encode(), title=MARKER, document_id=str(uuid.uuid4())),
        multipart(file_part(MARKER.encode(), filename=MARKER), text_part(MARKER, MARKER)),
    ]

    for body in bodies:
        await upload(upload_app, make_client, body)

    assert MARKER not in caplog.text
