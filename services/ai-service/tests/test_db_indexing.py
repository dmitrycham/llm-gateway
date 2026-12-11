"""The indexing pipeline (ai_service.indexing) against PostgreSQL.

Marked `db`, like test_db_queue.py, whose fixtures and rules it shares: the upload side
runs as ai_service, the pipeline as ai_worker, and migrator adjusts job rows. The gateway
is a fake that answers as the mock provider's profile of migration 000004.

Some tests run a whole Worker. Those about the order of two attempts call the handler
themselves and end its job with ``finish``, as the worker does.
"""

import asyncio
import hashlib
import json
import logging
import secrets
import uuid
from collections.abc import Sequence
from dataclasses import replace
from pathlib import Path
from typing import Any

import pytest
from psycopg.rows import dict_row

from ai_service import queue
from ai_service.db import workspace_transaction
from ai_service.gateway import GatewayError, GatewayUnavailableError, error_from_response
from ai_service.gateway.fake import fake_vector
from ai_service.indexing import store
from ai_service.indexing.chunker import chunk_text
from ai_service.indexing.handler import IndexingHandler
from ai_service.indexing.source import FilesystemSourceReader, SourceReader
from ai_service.indexing.store import EmbeddingProfile
from ai_service.queue import Job, QueueConfig
from ai_service.worker.handler import Activate, JobErrorCode
from db_rows import (
    JOB_CONFIG,
    Conn,
    ConnectFactory,
    Version,
    enqueue,
    insert_document,
    insert_version,
    job_row,
    version_state,
)
from db_settings import DatabaseSettings
from db_worker import NO_HANG_S, running_worker, wait_for_status
from indexing.fakes import FakeEmbedder

pytestmark = [pytest.mark.db, pytest.mark.usefixtures("empty_queue")]

SECRET = "secret-marker"  # noqa: S105
# The mock provider's profile, as migration 000004 registers it.
MOCK = EmbeddingProfile(id=1, provider="mock", model="embed", dimensions=768)
# 12 bytes each, so with 4 tokens (16 bytes) every paragraph is a chunk of its own.
PARAGRAPHS = [f"paragraph {i:02d}" for i in range(5)]
TEXT = "\n\n".join(PARAGRAPHS)
ONE_ATTEMPT = QueueConfig(max_attempts=1)


@pytest.fixture
def root(tmp_path: Path) -> Path:
    """The documents directory."""
    directory = tmp_path / "documents"
    (directory / "test").mkdir(parents=True)
    return directory


def new_handler(
    reader: SourceReader, embedder: FakeEmbedder, *, chunk_max_tokens: int = 4
) -> IndexingHandler:
    return IndexingHandler(
        reader,
        embedder,
        provider="mock",
        batch_size=2,
        embedding_timeout_s=60.0,
        chunk_max_tokens=chunk_max_tokens,
        chunk_overlap_tokens=0,
    )


# --- Rows and files --------------------------------------------------------------------


def write_source(root: Path, version_id: uuid.UUID, data: bytes) -> bytes:
    """Write the file where insert_version's storage_path points; return its SHA-256."""
    (root / "test" / str(version_id)).write_bytes(data)
    return hashlib.sha256(data).digest()


async def add_version(
    service: Conn, root: Path, document: Version, *, number: int, data: bytes
) -> Version:
    """Upload another version of the document."""
    v = replace(document, version_id=uuid.uuid4())
    content_hash = write_source(root, v.version_id, data)
    async with workspace_transaction(service, v.workspace_id):
        await insert_version(
            service,
            version_id=v.version_id,
            document_id=v.document_id,
            workspace_id=v.workspace_id,
            version=number,
            content_hash=content_hash,
        )
    return v


async def upload(service: Conn, root: Path, data: bytes = TEXT.encode()) -> Version:
    """Upload a new document, in a workspace of its own."""
    document = Version(uuid.uuid4(), uuid.uuid4(), uuid.uuid4())
    async with workspace_transaction(service, document.workspace_id):
        await insert_document(
            service, document_id=document.document_id, workspace_id=document.workspace_id
        )
    return await add_version(service, root, document, number=1, data=data)


async def delete_document(service: Conn, v: Version) -> None:
    async with workspace_transaction(service, v.workspace_id):
        cur = await service.execute(
            "UPDATE ai.documents SET deleted_at = now() WHERE id = %s", (v.document_id,)
        )
        assert cur.rowcount == 1


async def active_version(service: Conn, v: Version) -> uuid.UUID | None:
    async with workspace_transaction(service, v.workspace_id):
        cur = await service.execute(
            "SELECT active_version_id FROM ai.documents WHERE id = %s", (v.document_id,)
        )
        row = await cur.fetchone()
    assert row is not None
    active: uuid.UUID | None = row[0]
    return active


async def chunk_rows(service: Conn, v: Version) -> list[dict[str, Any]]:
    """The version's chunks in order."""
    async with (
        workspace_transaction(service, v.workspace_id),
        service.cursor(row_factory=dict_row) as cur,
    ):
        await cur.execute(
            "SELECT id, chunk_index, content, token_count, fts_config, metadata"
            " FROM ai.chunks WHERE version_id = %s ORDER BY chunk_index",
            (v.version_id,),
        )
        return await cur.fetchall()


async def embedding_rows(service: Conn, v: Version) -> list[dict[str, Any]]:
    """The version's embeddings, in the order of their chunks."""
    async with (
        workspace_transaction(service, v.workspace_id),
        service.cursor(row_factory=dict_row) as cur,
    ):
        await cur.execute(
            "SELECT e.chunk_id, e.profile_id, public.vector_dims(e.embedding) AS dimensions,"
            " e.embedding::text AS vector"
            " FROM ai.chunk_embeddings e JOIN ai.chunks c ON c.id = e.chunk_id"
            " WHERE e.version_id = %s ORDER BY c.chunk_index",
            (v.version_id,),
        )
        return await cur.fetchall()


def ids(rows: Sequence[dict[str, Any]], column: str) -> list[uuid.UUID]:
    return [row[column] for row in rows]


async def assert_indexed(service: Conn, v: Version, contents: Sequence[str]) -> None:
    """The version is active and has these chunks, each with one vector of the profile."""
    assert await version_state(service, v) == "indexed"
    assert await active_version(service, v) == v.version_id
    chunks = await chunk_rows(service, v)
    assert [chunk["content"] for chunk in chunks] == list(contents)
    embeddings = await embedding_rows(service, v)
    assert ids(embeddings, "chunk_id") == ids(chunks, "id")
    assert {(row["profile_id"], row["dimensions"]) for row in embeddings} == {
        (MOCK.id, MOCK.dimensions)
    }


# --- Jobs without a Worker -------------------------------------------------------------


async def claim_job(conn: Conn, v: Version) -> Job:
    job = await queue.claim(conn, worker_id="test", config=JOB_CONFIG)
    assert job is not None
    assert job.version_id == v.version_id
    return job


async def finish(conn: Conn, job: Job, activate: Activate) -> None:
    """The end of a successful job, as ``Worker`` writes it."""
    async with workspace_transaction(conn, job.workspace_id):
        assert await queue.complete(conn, job)
        await activate(conn)


async def index(service: Conn, worker: Conn, root: Path, v: Version) -> None:
    """Enqueue, process and complete a job for the version."""
    await enqueue(service, v)
    job = await claim_job(worker, v)
    handler = new_handler(FilesystemSourceReader(root), FakeEmbedder(MOCK))
    await finish(worker, job, await handler.process(worker, job))


async def wait_until_blocked(
    db: Conn, waiting: asyncio.Task[None], *, blocked: Conn, blocker: Conn
) -> None:
    """Poll until ``waiting``, which uses ``blocked``, waits for a lock of ``blocker``."""
    loop = asyncio.get_running_loop()
    deadline = loop.time() + NO_HANG_S
    while True:
        cur = await db.execute("SELECT pg_blocking_pids(%s)", (blocked.info.backend_pid,))
        row = await cur.fetchone()
        assert row is not None
        if blocker.info.backend_pid in row[0]:
            return
        assert not waiting.done(), "it ended without waiting for the other transaction"
        assert loop.time() < deadline, f"still not blocked by the other transaction: {row[0]}"
        await asyncio.sleep(0.05)


@pytest.fixture
async def worker(connect_worker: ConnectFactory) -> Conn:
    return await connect_worker()


# --- The whole run ---------------------------------------------------------------------


async def test_markdown_file_becomes_the_active_version_with_a_vector_for_every_chunk(
    database_settings: DatabaseSettings, service: Conn, db: Conn, root: Path, tmp_path: Path
) -> None:
    v = await upload(service, root)
    job_id = await enqueue(service, v)
    embedder = FakeEmbedder(MOCK)

    async with running_worker(
        database_settings, new_handler(FilesystemSourceReader(root), embedder), tmp_path / "health"
    ):
        row = await wait_for_status(db, job_id, "completed")

    assert (row["attempts"], row["error_code"], row["error_message"]) == (1, None, None)
    await assert_indexed(service, v, PARAGRAPHS)
    chunks = await chunk_rows(service, v)
    assert [chunk["chunk_index"] for chunk in chunks] == list(range(5))
    assert {chunk["token_count"] for chunk in chunks} == {3}
    # insert_document's configuration, not the column default.
    assert {chunk["fts_config"] for chunk in chunks} == {"english"}
    assert [chunk["metadata"] for chunk in chunks] == [{}] * 5
    # The vector of the chunk's own text, with the precision of pgvector's float4.
    for paragraph, embedding in zip(PARAGRAPHS, await embedding_rows(service, v), strict=True):
        assert json.loads(embedding["vector"]) == pytest.approx(
            fake_vector(paragraph, MOCK.dimensions), abs=1e-6
        )
    assert embedder.batches == [PARAGRAPHS[:2], PARAGRAPHS[2:4], PARAGRAPHS[4:]]


async def test_retry_keeps_the_chunks_and_embeds_only_what_is_missing(
    database_settings: DatabaseSettings, service: Conn, db: Conn, root: Path, tmp_path: Path
) -> None:
    v = await upload(service, root)
    job_id = await enqueue(service, v)
    down = GatewayUnavailableError("gateway_unavailable", "x", retryable=False)
    embedder = FakeEmbedder(MOCK, failures={2: down})

    async with running_worker(
        database_settings, new_handler(FilesystemSourceReader(root), embedder), tmp_path / "health"
    ):
        row = await wait_for_status(db, job_id, "retry_wait")

        assert row["error_code"] == "embedding_unavailable"
        chunks = await chunk_rows(service, v)
        assert len(chunks) == 5
        assert ids(await embedding_rows(service, v), "chunk_id") == ids(chunks[:2], "id")
        assert await version_state(service, v) == "indexing"
        assert await active_version(service, v) is None

        await db.execute("UPDATE ai.ingestion_jobs SET run_after = now() WHERE id = %s", (job_id,))
        row = await wait_for_status(db, job_id, "completed")

    assert row["attempts"] == 2
    assert await chunk_rows(service, v) == chunks
    await assert_indexed(service, v, PARAGRAPHS)
    # The second batch again, but not the first one.
    assert embedder.batches == [
        PARAGRAPHS[:2],
        PARAGRAPHS[2:4],
        PARAGRAPHS[2:4],
        PARAGRAPHS[4:],
    ]


# --- The error table -------------------------------------------------------------------


def gateway_error(status: int, code: str) -> GatewayError:
    error = {"code": code, "message": SECRET, "retryable": False}
    return error_from_response(status, json.dumps({"error": error}))


DOCUMENT = f"{SECRET} text".encode()


@pytest.mark.parametrize(
    ("data", "stored", "gateway", "status", "code"),
    [
        (DOCUMENT, None, None, "retry_wait", JobErrorCode.SOURCE_UNAVAILABLE),
        (DOCUMENT, DOCUMENT + b"!", None, "failed", JobErrorCode.SOURCE_CORRUPTED),
        (DOCUMENT + b"\xff", DOCUMENT + b"\xff", None, "failed", JobErrorCode.INVALID_ENCODING),
        (b" \n\n ", b" \n\n ", None, "failed", JobErrorCode.EMPTY_DOCUMENT),
        (
            DOCUMENT,
            DOCUMENT,
            gateway_error(503, "provider_unavailable"),
            "retry_wait",
            JobErrorCode.EMBEDDING_UNAVAILABLE,
        ),
        (
            DOCUMENT,
            DOCUMENT,
            gateway_error(401, "unauthenticated"),
            "retry_wait",
            JobErrorCode.EMBEDDING_REJECTED,
        ),
        (
            DOCUMENT,
            DOCUMENT,
            gateway_error(402, "budget_exceeded"),
            "failed",
            JobErrorCode.BUDGET_EXCEEDED,
        ),
    ],
    ids=["missing", "corrupted", "encoding", "empty", "503", "401", "402"],
)
async def test_error_gives_the_job_its_state_and_code_and_no_document_text(
    database_settings: DatabaseSettings,
    service: Conn,
    db: Conn,
    root: Path,
    tmp_path: Path,
    caplog: pytest.LogCaptureFixture,
    data: bytes,
    stored: bytes | None,
    gateway: GatewayError | None,
    status: str,
    code: JobErrorCode,
) -> None:
    caplog.set_level(logging.DEBUG)
    v = await upload(service, root, data)
    source = root / "test" / str(v.version_id)
    if stored is None:
        source.unlink()
    else:
        source.write_bytes(stored)
    job_id = await enqueue(service, v)
    embedder = FakeEmbedder(MOCK, failures={} if gateway is None else {1: gateway})
    handler = new_handler(FilesystemSourceReader(root), embedder, chunk_max_tokens=100)

    async with running_worker(database_settings, handler, tmp_path / "health"):
        row = await wait_for_status(db, job_id, status)

    assert (row["error_code"], row["error_message"]) == (code, code.message)
    assert await version_state(service, v) == ("failed" if status == "failed" else "indexing")
    assert await active_version(service, v) is None
    assert await embedding_rows(service, v) == []
    assert SECRET not in repr(row)
    assert SECRET not in caplog.text


async def test_answer_that_does_not_match_the_profile_saves_no_vector(
    database_settings: DatabaseSettings, service: Conn, db: Conn, root: Path, tmp_path: Path
) -> None:
    v = await upload(service, root)
    job_id = await enqueue(service, v)
    # The column takes a vector of any length: only the worker's check can refuse it.
    embedder = FakeEmbedder(replace(MOCK, dimensions=3))

    async with running_worker(
        database_settings, new_handler(FilesystemSourceReader(root), embedder), tmp_path / "health"
    ):
        row = await wait_for_status(db, job_id, "retry_wait")

    assert row["error_code"] == JobErrorCode.EMBEDDING_PROFILE_MISMATCH
    assert await embedding_rows(service, v) == []
    assert await active_version(service, v) is None


@pytest.mark.parametrize(
    ("config", "status"), [(JOB_CONFIG, "failed"), (ONE_ATTEMPT, "dead")], ids=["failed", "dead"]
)
async def test_failed_new_version_leaves_the_old_one_active(
    database_settings: DatabaseSettings,
    service: Conn,
    db: Conn,
    worker: Conn,
    root: Path,
    tmp_path: Path,
    config: QueueConfig,
    status: str,
) -> None:
    old = await upload(service, root)
    await index(service, worker, root, old)
    new = await add_version(service, root, old, number=2, data=b"new text")
    job_id = await enqueue(service, new, config)
    # A final error, or a retryable one at the last attempt.
    error = (
        gateway_error(402, "budget_exceeded")
        if status == "failed"
        else gateway_error(503, "provider_unavailable")
    )
    handler = new_handler(FilesystemSourceReader(root), FakeEmbedder(MOCK, failures={1: error}))

    async with running_worker(database_settings, handler, tmp_path / "health"):
        await wait_for_status(db, job_id, status)

    assert await version_state(service, new) == "failed"
    await assert_indexed(service, old, PARAGRAPHS)


# --- Two attempts ----------------------------------------------------------------------


class MeetingReader:
    """Returns the file once both attempts have asked for it.

    Both have then seen a version without chunks, and go on to save their own.
    """

    def __init__(self, root: Path) -> None:
        self._files = FilesystemSourceReader(root)
        self._both = asyncio.Barrier(2)

    async def read(self, key: str) -> bytes:
        await self._both.wait()
        return await self._files.read(key)


async def test_overlapping_attempts_leave_the_chunks_of_one(
    service: Conn, connect_worker: ConnectFactory, root: Path
) -> None:
    v = await upload(service, root)
    await enqueue(service, v)
    a, b = await connect_worker(), await connect_worker()
    job = await claim_job(a, v)
    reader = MeetingReader(root)
    # As during a rolling update, with two versions of the chunker.
    small = new_handler(reader, FakeEmbedder(MOCK), chunk_max_tokens=4)
    large = new_handler(reader, FakeEmbedder(MOCK), chunk_max_tokens=8)

    async with asyncio.timeout(NO_HANG_S):
        activate, _ = await asyncio.gather(small.process(a, job), large.process(b, job))
    await finish(a, job, activate)

    contents = [chunk["content"] for chunk in await chunk_rows(service, v)]
    complete = [
        [chunk.content for chunk in chunk_text(TEXT, max_tokens=size, overlap_tokens=0)]
        for size in (4, 8)
    ]
    assert complete[0] != complete[1]
    assert contents in complete
    await assert_indexed(service, v, contents)


async def test_lost_lease_during_embedding_activates_nothing(
    database_settings: DatabaseSettings, service: Conn, db: Conn, root: Path, tmp_path: Path
) -> None:
    v = await upload(service, root)
    job_id = await enqueue(service, v)
    embedder = FakeEmbedder(MOCK, hang=True)

    async with running_worker(
        database_settings, new_handler(FilesystemSourceReader(root), embedder), tmp_path / "health"
    ):
        await asyncio.wait_for(embedder.started.wait(), NO_HANG_S)
        # As if the reaper took the job back and another worker claimed it.
        await db.execute(
            "UPDATE ai.ingestion_jobs SET lease_token = gen_random_uuid(),"
            " locked_by = 'another-worker', locked_until = now() + interval '1 hour',"
            " attempts = attempts + 1 WHERE id = %s",
            (job_id,),
        )
        taken_over = await job_row(db, job_id)
        await asyncio.wait_for(embedder.cancelled.wait(), NO_HANG_S)

    # The worker has ended, so nothing it still had to write is missing here.
    assert await job_row(db, job_id) == taken_over
    assert await version_state(service, v) == "indexing"
    assert await active_version(service, v) is None
    assert await embedding_rows(service, v) == []


# --- Activation ------------------------------------------------------------------------


async def test_old_version_stays_active_until_the_new_one_replaces_it(
    service: Conn, worker: Conn, root: Path
) -> None:
    old = await upload(service, root)
    await index(service, worker, root, old)
    new = await add_version(service, root, old, number=2, data=b"new text")
    await enqueue(service, new)
    job = await claim_job(worker, new)
    handler = new_handler(FilesystemSourceReader(root), FakeEmbedder(MOCK))

    activate = await handler.process(worker, job)

    # Every vector of the new version is saved, and the old one still answers.
    assert len(await embedding_rows(service, new)) == 1
    assert await version_state(service, new) == "indexing"
    await assert_indexed(service, old, PARAGRAPHS)

    await finish(worker, job, activate)

    await assert_indexed(service, new, ["new text"])
    assert await version_state(service, old) == "superseded"


async def test_older_version_that_finishes_last_is_superseded(
    service: Conn, worker: Conn, root: Path
) -> None:
    older = await upload(service, root)
    newer = await add_version(service, root, older, number=2, data=b"new text")
    await enqueue(service, older)
    older_job = await claim_job(worker, older)
    handler = new_handler(FilesystemSourceReader(root), FakeEmbedder(MOCK))
    activate_older = await handler.process(worker, older_job)
    await index(service, worker, root, newer)

    await finish(worker, older_job, activate_older)

    await assert_indexed(service, newer, ["new text"])
    assert await version_state(service, older) == "superseded"


@pytest.mark.parametrize("first_active", [False, True], ids=["none-active", "one-active"])
async def test_older_version_that_waits_for_the_newer_activation_is_superseded(
    service: Conn, connect_worker: ConnectFactory, db: Conn, root: Path, first_active: bool
) -> None:
    a, b = await connect_worker(), await connect_worker()
    first = await upload(service, root)
    if first_active:
        await index(service, a, root, first)
    older = await add_version(service, root, first, number=2, data=b"older text")
    newer = await add_version(service, root, first, number=3, data=b"newer text")
    handler = new_handler(FilesystemSourceReader(root), FakeEmbedder(MOCK))
    await enqueue(service, older)
    older_job = await claim_job(b, older)
    activate_older = await handler.process(b, older_job)
    await enqueue(service, newer)
    newer_job = await claim_job(a, newer)
    activate_newer = await handler.process(a, newer_job)

    # Left from the last to the first: the newer activation commits, then the group waits for
    # the older one.
    async with (
        asyncio.timeout(2 * NO_HANG_S),
        asyncio.TaskGroup() as group,
        workspace_transaction(a, newer_job.workspace_id),
    ):
        assert await queue.complete(a, newer_job)
        await activate_newer(a)
        waiting = group.create_task(finish(b, older_job, activate_older))
        await wait_until_blocked(db, waiting, blocked=b, blocker=a)

    await assert_indexed(service, newer, ["newer text"])
    assert await version_state(service, older) == "superseded"
    assert await version_state(service, first) == ("superseded" if first_active else "pending")


async def test_second_job_for_the_active_version_keeps_it_active(
    service: Conn, worker: Conn, root: Path
) -> None:
    v = await upload(service, root)
    await index(service, worker, root, v)
    chunks = await chunk_rows(service, v)

    await index(service, worker, root, v)

    await assert_indexed(service, v, PARAGRAPHS)
    assert await chunk_rows(service, v) == chunks


async def test_document_deleted_before_the_job_is_not_indexed(
    database_settings: DatabaseSettings, service: Conn, db: Conn, root: Path, tmp_path: Path
) -> None:
    v = await upload(service, root)
    job_id = await enqueue(service, v)
    await delete_document(service, v)
    embedder = FakeEmbedder(MOCK)

    async with running_worker(
        database_settings, new_handler(FilesystemSourceReader(root), embedder), tmp_path / "health"
    ):
        await wait_for_status(db, job_id, "completed")

    assert embedder.requests == []
    assert await chunk_rows(service, v) == []
    assert await version_state(service, v) == "superseded"
    assert await active_version(service, v) is None


async def test_document_deleted_during_the_indexing_is_not_activated(
    service: Conn, worker: Conn, root: Path
) -> None:
    v = await upload(service, root)
    await enqueue(service, v)
    job = await claim_job(worker, v)
    handler = new_handler(FilesystemSourceReader(root), FakeEmbedder(MOCK))
    activate = await handler.process(worker, job)
    await delete_document(service, v)

    await finish(worker, job, activate)

    assert await version_state(service, v) == "superseded"
    assert await active_version(service, v) is None


# --- Workspaces ------------------------------------------------------------------------


async def test_other_workspaces_are_left_alone(service: Conn, worker: Conn, root: Path) -> None:
    own, other = await upload(service, root), await upload(service, root)

    await index(service, worker, root, own)

    await assert_indexed(service, own, PARAGRAPHS)
    assert await version_state(service, other) == "pending"
    assert await active_version(service, other) is None
    assert await chunk_rows(service, other) == []


async def test_job_with_the_ids_of_another_workspace_reads_and_changes_nothing(
    service: Conn, worker: Conn, root: Path
) -> None:
    own, other = await upload(service, root), await upload(service, root)
    await enqueue(service, own)
    job = await claim_job(worker, own)
    forged = replace(job, document_id=other.document_id, version_id=other.version_id)
    embedder = FakeEmbedder(MOCK)

    with pytest.raises(RuntimeError, match="not in its workspace"):
        await new_handler(FilesystemSourceReader(root), embedder).process(worker, forged)
    async with workspace_transaction(worker, forged.workspace_id):
        await store.activate(worker, forged)

    assert embedder.requests == []
    assert await version_state(service, other) == "pending"
    assert await active_version(service, other) is None
    assert await chunk_rows(service, other) == []


# --- The profiles ----------------------------------------------------------------------


async def test_migration_registers_a_profile_for_each_provider(db: Conn) -> None:
    cur = await db.execute(
        "SELECT id, provider, model, dimensions, version, distance, search_mode"
        " FROM ai.embedding_profiles WHERE id IN (1, 2) ORDER BY id"
    )

    assert await cur.fetchall() == [
        (1, "mock", "embed", 768, "1", "cosine", "exact"),
        (2, "ollama", "nomic-embed-text", 768, "1", "cosine", "exact"),
    ]


async def test_profile_is_found_only_if_it_is_the_providers_only_one(
    db: Conn, worker: Conn
) -> None:
    assert await store.load_profile(worker, "mock") == MOCK
    assert await store.load_profile(worker, "no-such-provider") is None

    provider = f"test-{uuid.uuid4()}"
    # Global rows: random ids above those of the migrations, deleted again below.
    first_id = 1_000 + secrets.randbelow(30_000)
    try:
        for i in (0, 1):
            await db.execute(
                "INSERT INTO ai.embedding_profiles"
                " (id, provider, model, dimensions, version, relevance_threshold)"
                " VALUES (%s, %s, %s, 3, '1', 0)",
                (first_id + i, provider, f"model-{i}"),
            )
            profile = await store.load_profile(worker, provider)
            assert (profile is not None) == (i == 0)
    finally:
        await db.execute("DELETE FROM ai.embedding_profiles WHERE provider = %s", (provider,))
