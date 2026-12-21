"""The document upload (ai_service.documents) against PostgreSQL, as ``ai_service``.

Marked `db`, like test_db_queue.py, whose fixtures and rules it shares: the upload side runs as
ai_service, the worker as ai_worker, and migrator adjusts job rows. Without a database the
tests skip. The uploads run through a real connection pool and real files; the unit tests of
the steps are in tests/uploads/.

Every test uses a workspace of its own: the rows of other tests stay in the database.
"""

import asyncio
import hashlib
import io
import uuid
from collections.abc import AsyncIterator, Callable
from pathlib import Path
from typing import Any, Final

import pytest
from httpx import ASGITransport, AsyncClient
from opentelemetry.sdk.trace import TracerProvider
from psycopg.rows import dict_row
from psycopg_pool import AsyncConnectionPool
from pydantic import SecretStr

from ai_service import queue
from ai_service.api import create_app
from ai_service.api.health import ReadinessChecks
from ai_service.api.settings import Settings
from ai_service.db import workspace_transaction
from ai_service.documents.storage import DocumentStorage
from ai_service.documents.upload import (
    DocumentNotFoundError,
    DocumentUploader,
    NewUpload,
    TooManyJobsError,
    UploadResult,
)
from ai_service.indexing.handler import IndexingHandler
from ai_service.indexing.source import FilesystemSourceReader
from ai_service.indexing.store import EmbeddingProfile
from ai_service.queue import QueueConfig
from db_rows import Conn
from db_settings import DatabaseSettings
from db_worker import running_worker, wait_for_status
from indexing.fakes import FakeEmbedder

pytestmark = [pytest.mark.db, pytest.mark.usefixtures("empty_queue")]

# The mock provider's profile, as migration 000004 registers it.
MOCK: Final = EmbeddingProfile(id=1, provider="mock", model="embed", dimensions=768)
TEXT: Final = b"# Guide\n\nFirst paragraph.\n\nSecond paragraph."
LIMIT: Final = 3
# What the tests set a job to; every CHECK of ai.ingestion_jobs holds.
JOB_STATES: Final = {
    "completed": "status = 'completed', finished_at = now()",
    "failed": "status = 'failed', finished_at = now(), error_code = 'internal_error'",
    "dead": "status = 'dead', finished_at = now(), error_code = 'internal_error'",
    "retry_wait": "status = 'retry_wait'",
}


@pytest.fixture
def ws() -> uuid.UUID:
    return uuid.uuid4()


@pytest.fixture
def root(tmp_path: Path) -> Path:
    directory = tmp_path / "documents"
    directory.mkdir()
    return directory


@pytest.fixture
async def pool(database_settings: DatabaseSettings) -> AsyncIterator[AsyncConnectionPool[Conn]]:
    """As the app's pool: autocommit, and the password from PGPASSWORD."""
    opened: AsyncConnectionPool[Conn] = AsyncConnectionPool(
        database_settings.url,
        kwargs={"autocommit": True},
        min_size=1,
        max_size=10,
        open=False,
    )
    await opened.open(wait=True, timeout=10)
    yield opened
    await opened.close()


def make_uploader(
    pool: AsyncConnectionPool[Conn], root: Path, limit: int = LIMIT
) -> DocumentUploader:
    return DocumentUploader(pool, DocumentStorage(root), max_active_jobs=limit)


@pytest.fixture
def uploader(pool: AsyncConnectionPool[Conn], root: Path) -> DocumentUploader:
    return make_uploader(pool, root)


async def put(
    uploader: DocumentUploader,
    workspace_id: uuid.UUID,
    data: bytes = TEXT,
    *,
    document_id: uuid.UUID | None = None,
    title: str = "A title",
) -> UploadResult:
    return await uploader.upload(
        NewUpload(
            workspace_id=workspace_id, title=title, document_id=document_id, source=io.BytesIO(data)
        )
    )


# --- Rows and files ------------------------------------------------------------------


async def documents_of(service: Conn, workspace_id: uuid.UUID) -> list[dict[str, Any]]:
    async with (
        workspace_transaction(service, workspace_id),
        service.cursor(row_factory=dict_row) as cur,
    ):
        await cur.execute(
            "SELECT id, title, active_version_id, deleted_at, fts_config FROM ai.documents"
            " WHERE workspace_id = %s ORDER BY created_at, id",
            (workspace_id,),
        )
        return await cur.fetchall()


async def versions_of(service: Conn, workspace_id: uuid.UUID) -> list[dict[str, Any]]:
    async with (
        workspace_transaction(service, workspace_id),
        service.cursor(row_factory=dict_row) as cur,
    ):
        await cur.execute(
            "SELECT id, document_id, version, state, content_hash, storage_path"
            " FROM ai.document_versions WHERE workspace_id = %s ORDER BY created_at, id",
            (workspace_id,),
        )
        return await cur.fetchall()


async def jobs_of(db: Conn, workspace_id: uuid.UUID) -> list[dict[str, Any]]:
    async with db.cursor(row_factory=dict_row) as cur:
        await cur.execute(
            "SELECT id, document_id, version_id, status, max_attempts FROM ai.ingestion_jobs"
            " WHERE workspace_id = %s ORDER BY created_at, id",
            (workspace_id,),
        )
        return await cur.fetchall()


async def counts(service: Conn, db: Conn, workspace_id: uuid.UUID) -> tuple[int, int, int]:
    return (
        len(await documents_of(service, workspace_id)),
        len(await versions_of(service, workspace_id)),
        len(await jobs_of(db, workspace_id)),
    )


async def set_version(
    service: Conn, workspace_id: uuid.UUID, version_id: uuid.UUID, state: str
) -> None:
    async with workspace_transaction(service, workspace_id):
        cur = await service.execute(
            "UPDATE ai.document_versions SET state = %s WHERE id = %s", (state, version_id)
        )
        assert cur.rowcount == 1


async def set_active(
    service: Conn, workspace_id: uuid.UUID, document_id: uuid.UUID, version_id: uuid.UUID
) -> None:
    async with workspace_transaction(service, workspace_id):
        cur = await service.execute(
            "UPDATE ai.documents SET active_version_id = %s WHERE id = %s",
            (version_id, document_id),
        )
        assert cur.rowcount == 1


async def delete_document(service: Conn, workspace_id: uuid.UUID, document_id: uuid.UUID) -> None:
    async with workspace_transaction(service, workspace_id):
        cur = await service.execute(
            "UPDATE ai.documents SET deleted_at = now() WHERE id = %s", (document_id,)
        )
        assert cur.rowcount == 1


async def set_jobs(db: Conn, workspace_id: uuid.UUID, state: str) -> None:
    # The statements are the constants of JOB_STATES, never user input.
    cur = await db.execute(
        f"UPDATE ai.ingestion_jobs SET {JOB_STATES[state]} WHERE workspace_id = %s",  # noqa: S608
        (workspace_id,),
    )
    assert cur.rowcount >= 1


def stored(root: Path) -> list[str]:
    return sorted(str(p.relative_to(root)) for p in root.rglob("*") if p.is_file())


def digest(data: bytes) -> bytes:
    return hashlib.sha256(data).digest()


# --- A new document ------------------------------------------------------------------


async def test_a_new_document_has_its_rows_its_hash_its_file_and_a_queued_job(
    uploader: DocumentUploader, service: Conn, db: Conn, root: Path, ws: uuid.UUID
) -> None:
    result = await put(uploader, ws, title="Guide")

    assert not result.deduplicated
    (document,) = await documents_of(service, ws)
    assert (document["id"], document["title"]) == (result.document_id, "Guide")
    assert document["active_version_id"] is None
    assert document["deleted_at"] is None
    assert document["fts_config"]
    (version,) = await versions_of(service, ws)
    assert version["id"] == result.version_id
    assert (version["document_id"], version["version"]) == (result.document_id, 1)
    assert (version["state"], bytes(version["content_hash"])) == ("pending", digest(TEXT))
    key = version["storage_path"]
    assert key.startswith(f"workspaces/{ws}/sha256/{digest(TEXT).hex()}/")
    # The file as the worker reads it.
    assert await FilesystemSourceReader(root).read(key) == TEXT
    assert stored(root) == [key]
    (job,) = await jobs_of(db, ws)
    assert job["id"] == result.job_id
    assert (job["version_id"], job["status"]) == (result.version_id, "queued")
    assert job["max_attempts"] == QueueConfig().max_attempts


async def test_the_indexing_worker_indexes_the_upload_and_a_second_version_waits_for_its_turn(
    uploader: DocumentUploader,
    database_settings: DatabaseSettings,
    service: Conn,
    db: Conn,
    root: Path,
    ws: uuid.UUID,
    tmp_path: Path,
) -> None:
    handler = IndexingHandler(
        FilesystemSourceReader(root),
        FakeEmbedder(MOCK),
        provider="mock",
        batch_size=2,
        embedding_timeout_s=60.0,
        chunk_max_tokens=100,
        chunk_overlap_tokens=0,
    )
    first = await put(uploader, ws)
    async with running_worker(database_settings, handler, tmp_path / "health-1"):
        await wait_for_status(db, first.job_id, "completed")
    (document,) = await documents_of(service, ws)
    assert document["active_version_id"] == first.version_id

    second = await put(uploader, ws, b"# Second\n\nChanged text.", document_id=first.document_id)

    assert second.document_id == first.document_id
    assert second.version_id != first.version_id
    # The old version serves searches until the new one is indexed.
    (document,) = await documents_of(service, ws)
    assert document["active_version_id"] == first.version_id
    states = {v["id"]: v["state"] for v in await versions_of(service, ws)}
    assert states == {first.version_id: "indexed", second.version_id: "pending"}

    async with running_worker(database_settings, handler, tmp_path / "health-2"):
        await wait_for_status(db, second.job_id, "completed")
    (document,) = await documents_of(service, ws)
    assert document["active_version_id"] == second.version_id
    states = {v["id"]: v["state"] for v in await versions_of(service, ws)}
    assert states == {first.version_id: "superseded", second.version_id: "indexed"}


async def test_a_document_id_adds_the_next_version_number(
    uploader: DocumentUploader, service: Conn, ws: uuid.UUID
) -> None:
    first = await put(uploader, ws, b"one")

    await put(uploader, ws, b"two", document_id=first.document_id, title="Ignored")
    await put(uploader, ws, b"three", document_id=first.document_id)

    assert [v["version"] for v in await versions_of(service, ws)] == [1, 2, 3]
    assert [d["title"] for d in await documents_of(service, ws)] == ["A title"]


# --- Deduplication -------------------------------------------------------------------


@pytest.mark.parametrize("state", ["pending", "indexing", "indexed"])
async def test_the_same_content_creates_nothing_and_returns_the_existing_ids(
    uploader: DocumentUploader,
    service: Conn,
    db: Conn,
    root: Path,
    ws: uuid.UUID,
    state: str,
) -> None:
    first = await put(uploader, ws)
    await set_version(service, ws, first.version_id, state)
    before = await counts(service, db, ws)
    files = stored(root)

    again = await put(uploader, ws, title="Another title")

    assert again == UploadResult(first.document_id, first.version_id, first.job_id, True)
    assert await counts(service, db, ws) == before
    assert stored(root) == files
    assert [d["title"] for d in await documents_of(service, ws)] == ["A title"]


async def test_the_content_of_another_document_is_found_by_hash(
    uploader: DocumentUploader, service: Conn, db: Conn, ws: uuid.UUID
) -> None:
    original = await put(uploader, ws)
    other = await put(uploader, ws, b"something else")
    before = await counts(service, db, ws)

    again = await put(uploader, ws, document_id=other.document_id)

    assert again == UploadResult(original.document_id, original.version_id, original.job_id, True)
    assert await counts(service, db, ws) == before


async def test_a_deleted_document_does_not_count(
    uploader: DocumentUploader, service: Conn, ws: uuid.UUID
) -> None:
    first = await put(uploader, ws)
    await delete_document(service, ws, first.document_id)

    again = await put(uploader, ws)

    assert not again.deduplicated
    assert again.document_id != first.document_id
    assert again.version_id != first.version_id


async def test_another_workspace_does_not_count(
    uploader: DocumentUploader, service: Conn, ws: uuid.UUID
) -> None:
    other_workspace = uuid.uuid4()
    first = await put(uploader, other_workspace)

    again = await put(uploader, ws)

    assert not again.deduplicated
    assert again.document_id != first.document_id
    assert len(await versions_of(service, other_workspace)) == 1


async def test_a_superseded_version_of_another_document_does_not_count(
    uploader: DocumentUploader, service: Conn, ws: uuid.UUID
) -> None:
    first = await put(uploader, ws)
    await set_version(service, ws, first.version_id, "superseded")

    again = await put(uploader, ws)

    assert not again.deduplicated
    assert again.document_id != first.document_id


async def test_a_superseded_version_of_the_target_document_is_returned(
    uploader: DocumentUploader, service: Conn, db: Conn, ws: uuid.UUID
) -> None:
    first = await put(uploader, ws, b"one")
    await put(uploader, ws, b"two", document_id=first.document_id)
    await set_version(service, ws, first.version_id, "superseded")
    before = await counts(service, db, ws)

    again = await put(uploader, ws, b"one", document_id=first.document_id)

    assert again == UploadResult(first.document_id, first.version_id, first.job_id, True)
    assert await counts(service, db, ws) == before
    # It does not become active again: that is the job of the reindex operation.
    states = {v["id"]: v["state"] for v in await versions_of(service, ws)}
    assert states[first.version_id] == "superseded"


# --- Failed versions -----------------------------------------------------------------


async def fail(service: Conn, db: Conn, ws: uuid.UUID, result: UploadResult) -> None:
    await set_version(service, ws, result.version_id, "failed")
    await set_jobs(db, ws, "failed")


async def test_a_failed_version_gets_a_new_job_and_file_and_keeps_its_id(
    uploader: DocumentUploader, service: Conn, db: Conn, root: Path, ws: uuid.UUID
) -> None:
    first = await put(uploader, ws)
    (before,) = await versions_of(service, ws)
    await fail(service, db, ws, first)

    again = await put(uploader, ws)

    assert not again.deduplicated
    assert (again.document_id, again.version_id) == (first.document_id, first.version_id)
    assert again.job_id != first.job_id
    (version,) = await versions_of(service, ws)
    assert (version["state"], version["version"]) == ("pending", 1)
    assert version["storage_path"] != before["storage_path"]
    assert stored(root) == [version["storage_path"]]
    jobs = await jobs_of(db, ws)
    assert [(j["id"], j["status"]) for j in jobs] == [
        (first.job_id, "failed"),
        (again.job_id, "queued"),
    ]


async def test_a_restarted_version_keeps_its_chunks(
    uploader: DocumentUploader,
    database_settings: DatabaseSettings,
    service: Conn,
    db: Conn,
    root: Path,
    ws: uuid.UUID,
    tmp_path: Path,
) -> None:
    handler = IndexingHandler(
        FilesystemSourceReader(root),
        FakeEmbedder(MOCK),
        provider="mock",
        batch_size=2,
        embedding_timeout_s=60.0,
        chunk_max_tokens=100,
        chunk_overlap_tokens=0,
    )
    first = await put(uploader, ws)
    async with running_worker(database_settings, handler, tmp_path / "health"):
        await wait_for_status(db, first.job_id, "completed")

    async def chunk_ids() -> list[uuid.UUID]:
        async with workspace_transaction(service, ws):
            cur = await service.execute(
                "SELECT id FROM ai.chunks WHERE version_id = %s ORDER BY chunk_index",
                (first.version_id,),
            )
            return [row[0] for row in await cur.fetchall()]

    saved = await chunk_ids()
    assert saved
    await set_version(service, ws, first.version_id, "failed")

    again = await put(uploader, ws)

    assert again.version_id == first.version_id
    assert await chunk_ids() == saved


async def test_a_failed_version_below_a_newer_active_one_gets_the_next_number_and_wins(
    uploader: DocumentUploader,
    database_settings: DatabaseSettings,
    service: Conn,
    db: Conn,
    root: Path,
    ws: uuid.UUID,
    tmp_path: Path,
) -> None:
    old = await put(uploader, ws, b"old text")
    newer = await put(uploader, ws, b"newer text", document_id=old.document_id)
    await set_version(service, ws, old.version_id, "failed")
    await set_version(service, ws, newer.version_id, "indexed")
    await set_active(service, ws, old.document_id, newer.version_id)
    await set_jobs(db, ws, "failed")
    handler = IndexingHandler(
        FilesystemSourceReader(root),
        FakeEmbedder(MOCK),
        provider="mock",
        batch_size=2,
        embedding_timeout_s=60.0,
        chunk_max_tokens=100,
        chunk_overlap_tokens=0,
    )

    again = await put(uploader, ws, b"old text", document_id=old.document_id)

    assert again.version_id == old.version_id
    numbers = {v["id"]: v["version"] for v in await versions_of(service, ws)}
    assert numbers == {old.version_id: 3, newer.version_id: 2}
    async with running_worker(database_settings, handler, tmp_path / "health"):
        await wait_for_status(db, again.job_id, "completed")
    (document,) = await documents_of(service, ws)
    assert document["active_version_id"] == old.version_id
    states = {v["id"]: v["state"] for v in await versions_of(service, ws)}
    assert states == {old.version_id: "indexed", newer.version_id: "superseded"}


async def test_a_failed_version_that_is_not_the_latest_creates_a_new_document(
    uploader: DocumentUploader, service: Conn, db: Conn, ws: uuid.UUID
) -> None:
    old = await put(uploader, ws, b"old text")
    await put(uploader, ws, b"newer text", document_id=old.document_id)
    await set_version(service, ws, old.version_id, "failed")

    again = await put(uploader, ws, b"old text")

    assert not again.deduplicated
    assert again.document_id != old.document_id
    assert again.version_id != old.version_id
    states = {v["id"]: v["state"] for v in await versions_of(service, ws)}
    assert states[old.version_id] == "failed"
    assert len(await documents_of(service, ws)) == 2


# --- 404 -----------------------------------------------------------------------------


@pytest.mark.parametrize("target", ["unknown", "deleted", "foreign"])
async def test_an_unavailable_target_document_is_not_found_and_leaves_nothing(
    uploader: DocumentUploader,
    service: Conn,
    db: Conn,
    root: Path,
    ws: uuid.UUID,
    target: str,
) -> None:
    other_workspace = uuid.uuid4()
    if target == "unknown":
        document_id = uuid.uuid4()
    elif target == "deleted":
        document_id = (await put(uploader, ws, b"deleted")).document_id
        await delete_document(service, ws, document_id)
    else:
        document_id = (await put(uploader, other_workspace, b"foreign")).document_id
    before = await counts(service, db, ws)
    files = stored(root)

    with pytest.raises(DocumentNotFoundError):
        await put(uploader, ws, document_id=document_id)

    assert await counts(service, db, ws) == before
    assert stored(root) == files


# --- The limit -----------------------------------------------------------------------


async def fill(uploader: DocumentUploader, ws: uuid.UUID, count: int = LIMIT) -> list[UploadResult]:
    return [await put(uploader, ws, f"file {n}".encode()) for n in range(count)]


async def test_the_fourth_active_job_is_refused_and_leaves_nothing(
    uploader: DocumentUploader, service: Conn, db: Conn, root: Path, ws: uuid.UUID
) -> None:
    await fill(uploader, ws)
    before = await counts(service, db, ws)
    files = stored(root)

    with pytest.raises(TooManyJobsError) as raised:
        await put(uploader, ws, b"one too many")

    assert raised.value.max_active_jobs == LIMIT
    assert await counts(service, db, ws) == before
    assert stored(root) == files


@pytest.mark.parametrize("state", ["completed", "failed", "dead"])
async def test_finished_jobs_do_not_count(
    uploader: DocumentUploader, db: Conn, ws: uuid.UUID, state: str
) -> None:
    await fill(uploader, ws)
    await set_jobs(db, ws, state)

    result = await put(uploader, ws, b"one more")

    assert not result.deduplicated


async def test_a_job_that_waits_for_a_retry_counts(
    uploader: DocumentUploader, db: Conn, ws: uuid.UUID
) -> None:
    await fill(uploader, ws)
    await set_jobs(db, ws, "retry_wait")

    with pytest.raises(TooManyJobsError):
        await put(uploader, ws, b"one more")


async def test_the_jobs_of_other_workspaces_do_not_count(
    uploader: DocumentUploader, ws: uuid.UUID
) -> None:
    await fill(uploader, uuid.uuid4())

    result = await put(uploader, ws)

    assert not result.deduplicated


async def test_a_duplicate_at_the_limit_is_still_accepted(
    uploader: DocumentUploader, ws: uuid.UUID
) -> None:
    first, *_ = await fill(uploader, ws)

    again = await put(uploader, ws, b"file 0")

    assert again.deduplicated
    assert again.version_id == first.version_id


# --- Atomicity -----------------------------------------------------------------------


async def test_a_failed_transaction_leaves_no_version_and_no_file(
    uploader: DocumentUploader,
    service: Conn,
    db: Conn,
    root: Path,
    ws: uuid.UUID,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    async def broken(*_: object, **__: object) -> uuid.UUID:
        raise RuntimeError("boom")

    monkeypatch.setattr(queue, "enqueue", broken)

    with pytest.raises(RuntimeError, match="boom"):
        await put(uploader, ws)

    # The document and the version were inserted before the job: they are rolled back.
    assert await counts(service, db, ws) == (0, 0, 0)
    assert stored(root) == []


# --- Parallel uploads ----------------------------------------------------------------


async def test_parallel_uploads_of_the_same_content_make_one_document(
    pool: AsyncConnectionPool[Conn],
    service: Conn,
    db: Conn,
    root: Path,
    ws: uuid.UUID,
) -> None:
    uploader = make_uploader(pool, root, limit=10)

    results = await asyncio.gather(*(put(uploader, ws) for _ in range(6)))

    assert sorted(r.deduplicated for r in results) == [False] + [True] * 5
    assert len({(r.document_id, r.version_id, r.job_id) for r in results}) == 1
    assert await counts(service, db, ws) == (1, 1, 1)
    assert len(stored(root)) == 1


async def test_parallel_uploads_of_different_content_get_different_version_numbers(
    pool: AsyncConnectionPool[Conn],
    service: Conn,
    root: Path,
    ws: uuid.UUID,
) -> None:
    uploader = make_uploader(pool, root, limit=10)
    first = await put(uploader, ws, b"first")

    results = await asyncio.gather(
        *(put(uploader, ws, f"text {n}".encode(), document_id=first.document_id) for n in range(4))
    )

    assert not any(r.deduplicated for r in results)
    assert sorted(v["version"] for v in await versions_of(service, ws)) == [1, 2, 3, 4, 5]


async def test_parallel_uploads_beyond_the_limit_are_refused_exactly(
    pool: AsyncConnectionPool[Conn],
    service: Conn,
    db: Conn,
    root: Path,
    ws: uuid.UUID,
) -> None:
    uploader = make_uploader(pool, root)

    outcomes = await asyncio.gather(
        *(put(uploader, ws, f"file {n}".encode()) for n in range(5)), return_exceptions=True
    )

    accepted = [o for o in outcomes if isinstance(o, UploadResult)]
    refused = [o for o in outcomes if isinstance(o, TooManyJobsError)]
    assert (len(accepted), len(refused)) == (LIMIT, 2), outcomes
    assert await counts(service, db, ws) == (LIMIT, LIMIT, LIMIT)
    assert len(stored(root)) == LIMIT


async def test_parallel_failed_retries_start_one_job(
    pool: AsyncConnectionPool[Conn],
    service: Conn,
    db: Conn,
    root: Path,
    ws: uuid.UUID,
) -> None:
    uploader = make_uploader(pool, root, limit=10)
    first = await put(uploader, ws)
    await fail(service, db, ws, first)

    results = await asyncio.gather(*(put(uploader, ws) for _ in range(4)))

    assert sorted(r.deduplicated for r in results) == [False, True, True, True]
    assert {r.version_id for r in results} == {first.version_id}
    assert len(await jobs_of(db, ws)) == 2
    assert len(stored(root)) == 1


# --- Through the HTTP endpoint -------------------------------------------------------


async def test_the_endpoint_accepts_an_upload_and_repeats_it_safely(
    pool: AsyncConnectionPool[Conn],
    database_settings: DatabaseSettings,
    service: Conn,
    root: Path,
    ws: uuid.UUID,
) -> None:
    token = "db-test-token"  # noqa: S105

    async def passing() -> bool:
        return True

    settings = Settings(
        database_url=database_settings.url, documents_dir=root, internal_api_token=SecretStr(token)
    )
    app = create_app(settings, ReadinessChecks(postgres=passing, gateway=passing), pool=pool)
    headers = {
        "Authorization": f"Bearer {token}",
        "X-Request-ID": str(uuid.uuid4()),
        "X-Request-Deadline-Ms": "20000",
    }

    def send(client: AsyncClient) -> Callable[[], Any]:
        async def go() -> Any:  # noqa: ANN401
            return await client.post(
                f"/internal/v1/workspaces/{ws}/documents",
                headers=headers,
                files={"file": ("notes.md", TEXT, "text/markdown")},
                data={"title": "Notes"},
            )

        return go

    transport = ASGITransport(app=app, raise_app_exceptions=False)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        first = await send(client)()
        again = await send(client)()

    assert first.status_code == 202
    assert first.json()["deduplicated"] is False
    assert again.status_code == 202
    assert again.json() == {**first.json(), "deduplicated": True}
    assert len(await versions_of(service, ws)) == 1


# --- The context of the upload (LGW-76) ------------------------------------------------


async def test_an_upload_through_the_app_stores_its_trace_and_request_id_in_the_job(
    pool: AsyncConnectionPool[Conn],
    database_settings: DatabaseSettings,
    db: Conn,
    root: Path,
    ws: uuid.UUID,
) -> None:
    token = "db-test-token"  # noqa: S105

    async def passing() -> bool:
        return True

    settings = Settings(
        database_url=database_settings.url, documents_dir=root, internal_api_token=SecretStr(token)
    )
    app = create_app(
        settings,
        ReadinessChecks(postgres=passing, gateway=passing),
        TracerProvider(),
        pool=pool,
    )
    trace_id = uuid.uuid4().hex
    request_id = str(uuid.uuid4())

    transport = ASGITransport(app=app, raise_app_exceptions=False)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        response = await client.post(
            f"/internal/v1/workspaces/{ws}/documents",
            headers={
                "Authorization": f"Bearer {token}",
                "X-Request-ID": request_id,
                "X-Request-Deadline-Ms": "20000",
                "traceparent": f"00-{trace_id}-00f067aa0ba902b7-01",
            },
            files={"file": ("notes.md", TEXT, "text/markdown")},
            data={"title": "Notes"},
        )

    assert response.status_code == 202, response.text
    cur = await db.execute(
        "SELECT traceparent, request_id FROM ai.ingestion_jobs WHERE workspace_id = %s", (ws,)
    )
    ((traceparent, stored_request_id),) = await cur.fetchall()
    assert traceparent.startswith(f"00-{trace_id}-")
    assert stored_request_id == request_id
