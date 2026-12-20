"""The upload form: a body without its closing delimiter is refused (LGW-70, section 9).

Before the fix, complete `file` and `title` parts followed by a `document_id` part that was cut
off passed: the parser dropped the part without an error, and the upload created a new document
instead of a new version.
"""

from collections.abc import Callable
from pathlib import Path

import pytest
from fastapi import FastAPI

from uploads.fakes import FakeDb

from .conftest import ClientFactory
from .upload_http import (
    BOUNDARY,
    error_of,
    file_part,
    files_under,
    multipart,
    post,
    text_part,
    upload_body,
)

SECOND = b"second version"
CLOSING = f"--{BOUNDARY}--".encode()
ID_HEAD = f'--{BOUNDARY}\r\nContent-Disposition: form-data; name="document_id"\r\n\r\n'.encode()


async def first_upload(app: FastAPI, make_client: ClientFactory) -> str:
    async with make_client(app) as client:
        response = await post(client, upload_body())
    assert response.status_code == 202
    document_id: str = response.json()["document_id"]
    return document_id


def head(*, data: bytes = SECOND) -> bytes:
    """A complete file part and title part: what comes before `document_id`."""
    return file_part(data) + text_part("title", "A title")


def complete(document_id: str) -> bytes:
    return head() + text_part("document_id", document_id) + CLOSING + b"\r\n"


# --- Bodies that are cut off -----------------------------------------------------------


def cut_bodies(document_id: str) -> dict[str, bytes]:
    full = complete(document_id)
    value = text_part("document_id", document_id)
    return {
        "inside-the-value": head() + ID_HEAD + document_id[:12].encode(),
        "after-the-value": head() + ID_HEAD + document_id.encode(),
        "after-the-value-line-end": head() + value,
        # The body ends with `--`, but of the next delimiter, which is not the closing one.
        "right-after-the-dashes": head() + value + b"--",
        "inside-the-boundary-name": head() + value + b"--" + BOUNDARY.encode()[:5],
        "after-the-boundary-name": head() + value + b"--" + BOUNDARY.encode(),
        "one-dash-of-the-closing": head() + value + b"--" + BOUNDARY.encode() + b"-",
        "closing-without-the-last-dash": full[: -len(b"-\r\n")],
        "inside-the-head-of-the-id-part": head() + ID_HEAD[:30],
        "after-the-title": head(),
        "inside-the-title": file_part(SECOND) + text_part("title", "A title")[:-12],
    }


@pytest.mark.parametrize(
    "name",
    [
        "inside-the-value",
        "after-the-value",
        "after-the-value-line-end",
        "right-after-the-dashes",
        "inside-the-boundary-name",
        "after-the-boundary-name",
        "one-dash-of-the-closing",
        "closing-without-the-last-dash",
        "inside-the-head-of-the-id-part",
        "after-the-title",
        "inside-the-title",
    ],
)
async def test_a_body_that_is_cut_off_is_400_and_creates_nothing(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    name: str,
) -> None:
    document_id = await first_upload(upload_app, make_client)
    rows, files = fake_db.rows(), files_under(docs_dir)

    async with make_client(upload_app) as client:
        response = await post(client, cut_bodies(document_id)[name])

    assert response.status_code == 400
    assert error_of(response)["code"] == "invalid_request"
    # No new document, version, job or file: the cut `document_id` must not make a new document.
    assert fake_db.rows() == rows
    assert files_under(docs_dir) == files


async def test_a_cut_document_id_does_not_create_a_new_document(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb
) -> None:
    # The exact case of the bug: complete `file` and `title`, then a `document_id` that is cut.
    document_id = await first_upload(upload_app, make_client)
    body = head() + ID_HEAD + document_id.encode() + b"\r\n--"

    async with make_client(upload_app) as client:
        response = await post(client, body)

    assert response.status_code == 400
    assert len(fake_db.documents) == 1


# --- Bodies that are complete ----------------------------------------------------------


async def test_a_complete_body_with_a_document_id_adds_a_version(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb
) -> None:
    document_id = await first_upload(upload_app, make_client)

    async with make_client(upload_app) as client:
        response = await post(client, complete(document_id))

    assert response.status_code == 202
    assert response.json()["document_id"] == document_id
    assert [v.number for v in fake_db.versions] == [1, 2]


async def test_a_complete_body_without_a_document_id_creates_a_document(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb
) -> None:
    async with make_client(upload_app) as client:
        response = await post(client, multipart(head()))

    assert response.status_code == 202
    assert len(fake_db.documents) == 1


@pytest.mark.parametrize(
    "ending",
    [b"", b"\r", b"\n", b" ", b"\t \r\n", b"\r\n\r\n", b"\n\n"],
    ids=["no-line-end", "cr", "lf", "space", "blank", "two-crlf", "two-lf"],
)
async def test_spaces_and_line_ends_after_the_closing_delimiter_are_allowed(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, ending: bytes
) -> None:
    document_id = await first_upload(upload_app, make_client)
    body = head() + text_part("document_id", document_id) + CLOSING + ending

    async with make_client(upload_app) as client:
        response = await post(client, body)

    assert response.status_code == 202
    assert [v.number for v in fake_db.versions] == [1, 2]


@pytest.mark.parametrize("quote", ['"', ""], ids=["quoted", "plain"])
async def test_a_quoted_boundary_is_found(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, quote: str
) -> None:
    document_id = await first_upload(upload_app, make_client)
    content_type = f"multipart/form-data; boundary={quote}{BOUNDARY}{quote}"

    async with make_client(upload_app) as client:
        response = await post(client, complete(document_id), content_type=content_type)

    assert response.status_code == 202
    assert [v.number for v in fake_db.versions] == [1, 2]


async def test_a_quoted_boundary_with_a_cut_body_is_400(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb
) -> None:
    document_id = await first_upload(upload_app, make_client)
    content_type = f'multipart/form-data; boundary="{BOUNDARY}"'
    body = head() + text_part("document_id", document_id) + b"--"

    async with make_client(upload_app) as client:
        response = await post(client, body, content_type=content_type)

    assert response.status_code == 400
    assert len(fake_db.versions) == 1


async def test_a_boundary_with_other_parameters_after_it_is_found(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb
) -> None:
    content_type = f"multipart/form-data; boundary={BOUNDARY}; charset=utf-8"

    async with make_client(upload_app) as client:
        response = await post(client, multipart(head()), content_type=content_type)

    assert response.status_code == 202
    assert len(fake_db.documents) == 1


# --- Text after the closing delimiter --------------------------------------------------


@pytest.mark.parametrize(
    "epilogue",
    [b"epilogue", b"\r\nepilogue\r\n", b" x", b"--", b"\r\n--other--\r\n"],
    ids=["text", "line-end-then-text", "space-then-text", "dashes", "other-delimiter"],
)
async def test_an_epilogue_is_400(
    upload_app: FastAPI,
    make_client: ClientFactory,
    fake_db: FakeDb,
    docs_dir: Path,
    epilogue: bytes,
) -> None:
    body = multipart(head()) + epilogue

    async with make_client(upload_app) as client:
        response = await post(client, body)

    assert response.status_code == 400
    assert error_of(response)["code"] == "invalid_request"
    assert fake_db.rows() == (0, 0, 0)
    assert files_under(docs_dir) == []


# --- The order of the other errors -----------------------------------------------------


async def test_a_cut_body_that_is_not_the_form_keeps_the_error_of_the_form(
    upload_app: FastAPI, make_client: ClientFactory
) -> None:
    async with make_client(upload_app) as client:
        no_boundary = await post(client, multipart(head()), content_type="multipart/form-data")
        other_boundary = await post(
            client, multipart(head()), content_type="multipart/form-data; boundary=other"
        )

    assert no_boundary.status_code == 400
    assert other_boundary.status_code == 400


async def test_a_file_that_is_too_large_is_still_413_when_the_body_is_cut_off(
    make_upload_app: Callable[..., FastAPI], make_client: ClientFactory
) -> None:
    app = make_upload_app(upload_max_bytes=100)
    body = file_part(b"x" * 500) + text_part("title", "t")

    async with make_client(app) as client:
        response = await post(client, body)

    assert response.status_code == 413
