"""The steps of one upload, on a fake database and real files.

What the SQL and the locks do is covered by tests/test_db_upload.py.
"""

import asyncio
import hashlib
import io
import logging
import uuid
from pathlib import Path

import psycopg
import pytest
from opentelemetry.sdk.trace import TracerProvider

from ai_service.documents.storage import (
    DocumentStorage,
    EmptyFileError,
    StorageUnavailableError,
    UnsupportedFileError,
)
from ai_service.documents.upload import (
    DocumentNotFoundError,
    DocumentUploader,
    NewUpload,
    TooManyJobsError,
    UploadResult,
)
from ai_service.request_context import request_id_var

from .fakes import FakeDb

WORKSPACE = uuid.UUID("00000000-0000-0000-0000-0000000000aa")
OTHER_WORKSPACE = uuid.UUID("00000000-0000-0000-0000-0000000000bb")
TEXT = b"# Hello\n\nsome text"
LIMIT = 3
REQUEST_ID = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"
OTHER_REQUEST_ID = "01JDQ8Z6M3K4Y5W6V7T8S9R0QP"


def digest(data: bytes) -> bytes:
    return hashlib.sha256(data).digest()


@pytest.fixture
def db(monkeypatch: pytest.MonkeyPatch) -> FakeDb:
    database = FakeDb()
    database.install(monkeypatch)
    return database


@pytest.fixture
def root(tmp_path: Path) -> Path:
    directory = tmp_path / "documents"
    directory.mkdir()
    return directory


def make_uploader(
    db: FakeDb, root: Path, storage: DocumentStorage | None = None, limit: int = LIMIT
) -> DocumentUploader:
    return DocumentUploader(db.pool(), storage or DocumentStorage(root), max_active_jobs=limit)


async def put(
    uploader: DocumentUploader,
    data: bytes = TEXT,
    *,
    document_id: uuid.UUID | None = None,
    workspace_id: uuid.UUID = WORKSPACE,
    title: str = "A title",
) -> UploadResult:
    return await uploader.upload(
        NewUpload(
            workspace_id=workspace_id,
            title=title,
            document_id=document_id,
            source=io.BytesIO(data),
        )
    )


def files(root: Path) -> list[Path]:
    return sorted(p for p in root.rglob("*") if p.is_file())


def final_files(root: Path) -> list[Path]:
    return [p for p in files(root) if p.relative_to(root).parts[0] == "workspaces"]


def temporary_files(root: Path) -> list[Path]:
    return [p for p in files(root) if p.relative_to(root).parts[0] == "tmp"]


# --- A new document and a new version ------------------------------------------------


async def test_a_new_document_gets_a_version_a_job_and_a_file(db: FakeDb, root: Path) -> None:
    result = await put(make_uploader(db, root), title="Guide")

    assert not result.deduplicated
    (document,) = db.documents.items()
    assert document[0] == result.document_id
    assert document[1].title == "Guide"
    assert document[1].workspace_id == WORKSPACE
    (version,) = db.versions
    assert (version.id, version.number, version.state) == (result.version_id, 1, "pending")
    assert version.content_hash == digest(TEXT)
    (job,) = db.jobs
    assert (job.id, job.version_id, job.status) == (result.job_id, result.version_id, "queued")
    (path,) = final_files(root)
    assert path.relative_to(root).as_posix() == version.storage_path
    assert version.storage_path.startswith(f"workspaces/{WORKSPACE}/sha256/{digest(TEXT).hex()}/")
    assert path.read_bytes() == TEXT
    assert temporary_files(root) == []
    assert (db.committed, db.rolled_back) == (1, 0)


async def test_a_new_version_gets_the_next_number_and_its_own_file(db: FakeDb, root: Path) -> None:
    uploader = make_uploader(db, root)
    first = await put(uploader, b"one")

    second = await put(uploader, b"two", document_id=first.document_id, title="Ignored")

    assert second.document_id == first.document_id
    assert second.version_id != first.version_id
    assert not second.deduplicated
    assert [v.number for v in db.versions] == [1, 2]
    # The title is used only when a document is created.
    assert {d.title for d in db.documents.values()} == {"A title"}
    assert len(final_files(root)) == 2


async def test_the_same_content_again_writes_nothing_and_returns_the_same_ids(
    db: FakeDb, root: Path
) -> None:
    uploader = make_uploader(db, root)
    first = await put(uploader)
    rows = db.rows()

    again = await put(uploader, title="Another title")

    assert again == UploadResult(
        first.document_id, first.version_id, first.job_id, deduplicated=True
    )
    assert db.rows() == rows
    assert len(final_files(root)) == 1
    assert temporary_files(root) == []


@pytest.mark.parametrize("state", ["pending", "indexing", "indexed"])
async def test_content_of_another_document_is_found_by_hash(
    db: FakeDb, root: Path, state: str
) -> None:
    document_id = db.add_document(WORKSPACE)
    version = db.add_version(document_id, digest(TEXT), state=state, job_status="completed")
    job_id = db.jobs[0].id

    result = await put(make_uploader(db, root))

    assert result == UploadResult(document_id, version.id, job_id, deduplicated=True)
    assert db.rows() == (1, 1, 1)


async def test_the_best_state_wins_and_then_the_oldest(db: FakeDb, root: Path) -> None:
    pending_doc = db.add_document(WORKSPACE)
    db.add_version(pending_doc, digest(TEXT), state="pending", job_status="queued")
    indexed_doc = db.add_document(WORKSPACE)
    indexed = db.add_version(indexed_doc, digest(TEXT), state="indexed")

    result = await put(make_uploader(db, root))

    assert (result.document_id, result.version_id) == (indexed_doc, indexed.id)


@pytest.mark.parametrize(
    "case",
    ["deleted", "other-workspace", "superseded-of-another-document"],
)
async def test_what_does_not_count_creates_a_new_document(
    db: FakeDb, root: Path, case: str
) -> None:
    if case == "deleted":
        document_id = db.add_document(WORKSPACE, deleted=True)
    elif case == "other-workspace":
        document_id = db.add_document(OTHER_WORKSPACE)
    else:
        document_id = db.add_document(WORKSPACE)
    state = "superseded" if case == "superseded-of-another-document" else "indexed"
    old = db.add_version(document_id, digest(TEXT), state=state)

    result = await put(make_uploader(db, root))

    assert not result.deduplicated
    assert result.document_id != document_id
    assert result.version_id != old.id
    assert len(final_files(root)) == 1


async def test_a_superseded_version_of_the_target_document_is_returned(
    db: FakeDb, root: Path
) -> None:
    document_id = db.add_document(WORKSPACE)
    old = db.add_version(document_id, digest(TEXT), state="superseded")
    db.add_version(document_id, digest(b"newer"), state="indexed")
    rows = db.rows()

    result = await put(make_uploader(db, root), document_id=document_id)

    assert result.deduplicated
    assert result.version_id == old.id
    assert db.rows() == rows


async def test_a_duplicate_returns_the_newest_job_of_the_version(db: FakeDb, root: Path) -> None:
    document_id = db.add_document(WORKSPACE)
    version = db.add_version(document_id, digest(TEXT), state="indexed", job_status="failed")
    newest = db.add_job(version, "completed")

    result = await put(make_uploader(db, root), document_id=document_id)

    assert result.job_id == newest.id


# --- Failed versions ----------------------------------------------------------------


async def test_a_failed_version_is_restarted_with_a_new_job_and_file(
    db: FakeDb, root: Path
) -> None:
    uploader = make_uploader(db, root)
    first = await put(uploader)
    old_path = root / db.versions[0].storage_path
    db.versions[0].state = "failed"
    db.jobs[0].status = "failed"

    again = await put(uploader)

    assert not again.deduplicated
    assert (again.document_id, again.version_id) == (first.document_id, first.version_id)
    assert again.job_id != first.job_id
    (version,) = db.versions
    assert (version.state, version.number) == ("pending", 1)
    assert [j.status for j in db.jobs] == ["failed", "queued"]
    assert not old_path.exists()
    assert [p.relative_to(root).as_posix() for p in final_files(root)] == [version.storage_path]
    assert version.storage_path != old_path.relative_to(root).as_posix()


async def test_a_failed_version_below_a_newer_one_gets_the_next_number(
    db: FakeDb, root: Path
) -> None:
    document_id = db.add_document(WORKSPACE)
    failed = db.add_version(document_id, digest(TEXT), state="failed", job_status="failed")
    db.add_version(document_id, digest(b"newer"), state="indexed")

    result = await put(make_uploader(db, root), document_id=document_id)

    assert result.version_id == failed.id
    assert (failed.state, failed.number) == ("pending", 3)


async def test_a_failed_version_that_is_not_the_latest_is_not_reused_without_a_document(
    db: FakeDb, root: Path
) -> None:
    document_id = db.add_document(WORKSPACE)
    failed = db.add_version(document_id, digest(TEXT), state="failed", job_status="failed")
    db.add_version(document_id, digest(b"newer"), state="indexed")

    result = await put(make_uploader(db, root))

    assert not result.deduplicated
    assert result.document_id != document_id
    assert result.version_id != failed.id
    assert failed.state == "failed"


async def test_the_latest_failed_version_of_another_document_is_restarted(
    db: FakeDb, root: Path
) -> None:
    document_id = db.add_document(WORKSPACE)
    failed = db.add_version(document_id, digest(TEXT), state="failed", job_status="failed")

    result = await put(make_uploader(db, root))

    assert not result.deduplicated
    assert (result.document_id, result.version_id) == (document_id, failed.id)
    assert failed.state == "pending"


async def test_a_failed_version_of_another_document_is_ignored_with_a_target(
    db: FakeDb, root: Path
) -> None:
    other = db.add_document(WORKSPACE)
    failed = db.add_version(other, digest(TEXT), state="failed", job_status="failed")
    target = db.add_document(WORKSPACE)
    db.add_version(target, digest(b"x"), state="indexed")

    result = await put(make_uploader(db, root), document_id=target)

    assert result.document_id == target
    assert result.version_id != failed.id
    assert failed.state == "failed"


async def test_a_failed_delete_of_the_old_file_is_only_a_log_line(
    db: FakeDb, root: Path, caplog: pytest.LogCaptureFixture
) -> None:
    class DeleteFails(DocumentStorage):
        async def delete(self, key: str) -> None:
            if not key.startswith("tmp/"):
                raise StorageUnavailableError

    uploader = make_uploader(db, root, DeleteFails(root))
    await put(uploader)
    db.versions[0].state = "failed"
    db.jobs[0].status = "failed"
    old_key = db.versions[0].storage_path
    caplog.set_level(logging.DEBUG)

    again = await put(uploader)

    assert not again.deduplicated
    assert (root / old_key).exists()
    assert "not needed was not deleted" in caplog.text
    assert old_key not in caplog.text


# --- Refusals leave nothing ---------------------------------------------------------


async def test_a_refused_file_takes_no_connection_and_leaves_no_file(
    db: FakeDb, root: Path
) -> None:
    uploader = make_uploader(db, root)

    with pytest.raises(UnsupportedFileError):
        await put(uploader, b"\xff\xfe")
    with pytest.raises(EmptyFileError):
        await put(uploader, b"  ")

    assert db.connections == 0
    assert files(root) == []


@pytest.mark.parametrize("target", ["unknown", "deleted", "foreign"])
async def test_an_unavailable_target_document_is_not_found(
    db: FakeDb, root: Path, target: str
) -> None:
    document_id = {
        "unknown": uuid.uuid4(),
        "deleted": db.add_document(WORKSPACE, deleted=True),
        "foreign": db.add_document(OTHER_WORKSPACE),
    }[target]
    rows = db.rows()

    with pytest.raises(DocumentNotFoundError):
        await put(make_uploader(db, root), document_id=document_id)

    assert db.rows() == rows
    assert files(root) == []


async def test_a_not_found_target_wins_over_a_duplicate_elsewhere(db: FakeDb, root: Path) -> None:
    other = db.add_document(WORKSPACE)
    db.add_version(other, digest(TEXT))

    with pytest.raises(DocumentNotFoundError):
        await put(make_uploader(db, root), document_id=uuid.uuid4())


async def test_the_limit_of_active_jobs_refuses_the_next_upload(db: FakeDb, root: Path) -> None:
    uploader = make_uploader(db, root)
    for number in range(LIMIT):
        await put(uploader, f"file {number}".encode())
    rows = db.rows()
    kept = final_files(root)

    with pytest.raises(TooManyJobsError) as raised:
        await put(uploader, b"one too many")

    assert raised.value.max_active_jobs == LIMIT
    assert db.rows() == rows
    assert final_files(root) == kept
    assert temporary_files(root) == []


@pytest.mark.parametrize("status", ["completed", "failed", "dead"])
async def test_finished_jobs_do_not_count(db: FakeDb, root: Path, status: str) -> None:
    document_id = db.add_document(WORKSPACE)
    for number in range(LIMIT):
        db.add_version(document_id, digest(f"v{number}".encode()), job_status=status)

    result = await put(make_uploader(db, root))

    assert not result.deduplicated


@pytest.mark.parametrize("status", ["queued", "processing", "retry_wait"])
async def test_every_active_status_counts(db: FakeDb, root: Path, status: str) -> None:
    document_id = db.add_document(WORKSPACE)
    for number in range(LIMIT):
        db.add_version(document_id, digest(f"v{number}".encode()), job_status=status)

    with pytest.raises(TooManyJobsError):
        await put(make_uploader(db, root))


async def test_jobs_of_other_workspaces_do_not_count(db: FakeDb, root: Path) -> None:
    other = db.add_document(OTHER_WORKSPACE)
    for number in range(LIMIT):
        db.add_version(other, digest(f"v{number}".encode()), job_status="queued")

    result = await put(make_uploader(db, root))

    assert not result.deduplicated


async def test_a_duplicate_at_the_limit_is_still_accepted(db: FakeDb, root: Path) -> None:
    uploader = make_uploader(db, root)
    first = await put(uploader, b"file 0")
    for number in range(1, LIMIT):
        await put(uploader, f"file {number}".encode())

    again = await put(uploader, b"file 0")

    assert again.deduplicated
    assert again.version_id == first.version_id


async def test_a_retry_of_a_failed_version_at_the_limit_is_refused(db: FakeDb, root: Path) -> None:
    document_id = db.add_document(WORKSPACE)
    failed = db.add_version(document_id, digest(TEXT), state="failed", job_status="failed")
    for number in range(LIMIT):
        db.add_version(document_id, digest(f"v{number}".encode()), job_status="queued")

    with pytest.raises(TooManyJobsError):
        await put(make_uploader(db, root), document_id=document_id)

    assert failed.state == "failed"


# --- Files and transactions ---------------------------------------------------------


async def test_an_error_before_the_commit_deletes_the_final_file(db: FakeDb, root: Path) -> None:
    class PublishThenFail(DocumentStorage):
        async def publish(self, upload_id: uuid.UUID, key: str) -> None:
            await super().publish(upload_id, key)
            assert (self._root / key).exists()
            raise StorageUnavailableError

    with pytest.raises(StorageUnavailableError):
        await put(make_uploader(db, root, PublishThenFail(root)))

    assert files(root) == []
    assert db.rows() == (0, 0, 0)
    assert (db.committed, db.rolled_back) == (0, 1)


async def test_an_error_in_the_transaction_leaves_no_file(db: FakeDb, root: Path) -> None:
    db.enqueue_error = RuntimeError("boom")

    with pytest.raises(RuntimeError, match="boom"):
        await put(make_uploader(db, root))

    assert files(root) == []
    assert db.rows() == (0, 0, 0)


async def test_an_error_of_the_commit_keeps_the_final_file(db: FakeDb, root: Path) -> None:
    db.commit_error = psycopg.OperationalError("connection lost")
    db.commit_applies = True

    with pytest.raises(psycopg.OperationalError):
        await put(make_uploader(db, root))

    # The version may exist: a file without a version is better than the other way round.
    (path,) = final_files(root)
    assert path.read_bytes() == TEXT
    assert temporary_files(root) == []
    assert db.versions[0].storage_path == path.relative_to(root).as_posix()


async def test_a_cancelled_commit_keeps_the_final_file(db: FakeDb, root: Path) -> None:
    db.commit_hangs = True

    with pytest.raises(TimeoutError):
        async with asyncio.timeout(0.2):
            await put(make_uploader(db, root))

    assert len(final_files(root)) == 1
    assert temporary_files(root) == []


async def test_a_deadline_during_the_transaction_leaves_nothing(db: FakeDb, root: Path) -> None:
    db.enqueue_hangs = True

    with pytest.raises(TimeoutError):
        async with asyncio.timeout(0.2):
            await put(make_uploader(db, root))

    assert files(root) == []


async def test_an_unreachable_database_leaves_no_file(db: FakeDb, root: Path) -> None:
    db.pool_error = psycopg.OperationalError("connection refused")

    with pytest.raises(psycopg.OperationalError):
        await put(make_uploader(db, root))

    assert files(root) == []
    assert db.rows() == (0, 0, 0)


async def test_an_unavailable_volume_is_reported_and_takes_no_connection(
    db: FakeDb, tmp_path: Path
) -> None:
    uploader = make_uploader(db, tmp_path / "missing")

    with pytest.raises(StorageUnavailableError):
        await put(uploader)

    assert db.connections == 0


# --- The context that goes with the job (LGW-76) ---------------------------------------


async def test_the_job_gets_the_current_trace_and_request_id(db: FakeDb, root: Path) -> None:
    tracer = TracerProvider().get_tracer("test")
    token = request_id_var.set(REQUEST_ID)
    try:
        with tracer.start_as_current_span("upload") as span:
            await put(make_uploader(db, root))
    finally:
        request_id_var.reset(token)

    ids = span.get_span_context()
    (job,) = db.jobs
    assert job.traceparent == f"00-{ids.trace_id:032x}-{ids.span_id:016x}-{ids.trace_flags:02x}"
    assert job.request_id == REQUEST_ID


async def test_an_upload_without_a_context_stores_none(db: FakeDb, root: Path) -> None:
    await put(make_uploader(db, root))

    (job,) = db.jobs
    assert (job.traceparent, job.request_id) == (None, None)


async def test_a_deduplicated_upload_keeps_the_context_of_the_first_one(
    db: FakeDb, root: Path
) -> None:
    uploader = make_uploader(db, root)
    token = request_id_var.set(REQUEST_ID)
    try:
        await put(uploader)
        request_id_var.set(OTHER_REQUEST_ID)
        again = await put(uploader)
    finally:
        request_id_var.reset(token)

    assert again.deduplicated
    assert [job.request_id for job in db.jobs] == [REQUEST_ID]


async def test_a_restarted_failed_version_gets_a_job_with_the_new_context(
    db: FakeDb, root: Path
) -> None:
    document_id = db.add_document(WORKSPACE)
    db.add_version(document_id, digest(TEXT), state="failed", job_status="failed")

    token = request_id_var.set(REQUEST_ID)
    try:
        result = await put(make_uploader(db, root), document_id=document_id)
    finally:
        request_id_var.reset(token)

    assert not result.deduplicated
    assert [job.request_id for job in db.jobs] == [None, REQUEST_ID]
