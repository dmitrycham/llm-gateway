"""IndexingHandler: batches, resuming, the error table, and what never reaches the log.

Without a database or a gateway (see fakes.py). The handler inside a running worker is in
tests/worker/test_indexing.py, and against PostgreSQL in tests/test_db_indexing.py.
"""

import asyncio
import hashlib
import json
import logging
import uuid
from dataclasses import dataclass, replace
from typing import cast

import pytest

from ai_service.db import workspace_transaction
from ai_service.gateway import (
    GatewayError,
    GatewayTimeoutError,
    GatewayUnavailableError,
    Operation,
    error_from_response,
)
from ai_service.gateway.fake import fake_vector
from ai_service.indexing.handler import IndexingHandler
from ai_service.indexing.store import EmbeddingProfile, StoredChunk
from ai_service.worker.handler import (
    Activate,
    Conn,
    FinalJobError,
    JobError,
    JobErrorCode,
    RetryableJobError,
    describe_exception,
)
from worker.fakes import FakeConnection, FakeDatabase, make_job

from .fakes import PROFILE, STORAGE_PATH, FakeEmbedder, FakeReader, FakeStore

SECRET = "secret-marker"  # noqa: S105
NO_HANG_S = 10.0
TIMEOUT_S = 60.0
# One token each, so with max_tokens=1 every paragraph is a chunk of its own.
PARAGRAPHS = [f"{i:04d}" for i in range(65)]


@pytest.fixture
def store(monkeypatch: pytest.MonkeyPatch) -> FakeStore:
    fake = FakeStore()
    fake.install(monkeypatch)
    return fake


@dataclass
class Rig:
    """A handler for one job, with the fakes around it."""

    store: FakeStore
    reader: FakeReader
    embedder: FakeEmbedder
    handler: IndexingHandler
    conn: FakeConnection

    def __post_init__(self) -> None:
        self.job = make_job()

    async def process(self) -> Activate:
        async with asyncio.timeout(NO_HANG_S):
            return await self.handler.process(cast(Conn, self.conn), self.job)

    async def failure(self) -> JobError:
        with pytest.raises(JobError) as caught:
            await self.process()
        assert self.store.activated_in == []
        return caught.value


def make_rig(
    store: FakeStore,
    data: bytes,
    *,
    read_error: Exception | None = None,
    failures: dict[int, Exception] | None = None,
    hang: bool = False,
    chunk_max_tokens: int = 1,
) -> Rig:
    conn = FakeConnection(FakeDatabase())
    reader = FakeReader(data, error=read_error, conn=conn)
    embedder = FakeEmbedder(failures=failures, hang=hang, conn=conn)
    store.version = replace(store.version, content_hash=hashlib.sha256(data).digest())
    handler = IndexingHandler(
        reader,
        embedder,
        provider="mock",
        batch_size=64,
        embedding_timeout_s=TIMEOUT_S,
        chunk_max_tokens=chunk_max_tokens,
        chunk_overlap_tokens=0,
    )
    return Rig(store, reader, embedder, handler, conn)


def text_of(paragraphs: list[str]) -> bytes:
    return "\n\n".join(paragraphs).encode()


def gateway_error(status: int, code: str, *, retryable: bool = False) -> GatewayError:
    error = {"code": code, "message": SECRET, "retryable": retryable}
    return error_from_response(status, json.dumps({"error": error}))


# --- The way to the end ----------------------------------------------------------------


async def test_embeds_every_chunk_in_batches(store: FakeStore) -> None:
    rig = make_rig(store, text_of(PARAGRAPHS))

    await rig.process()

    assert rig.reader.keys == [STORAGE_PATH]
    assert [chunk.content for chunk in store.chunks] == PARAGRAPHS
    assert store.fts_configs == ["english"]
    assert store.providers == ["mock"]
    assert rig.embedder.batches == [PARAGRAPHS[:64], PARAGRAPHS[64:]]
    # Every chunk has the vector of its own text.
    assert store.vectors == {
        chunk.id: fake_vector(chunk.content, PROFILE.dimensions) for chunk in store.chunks
    }


async def test_every_request_has_the_jobs_workspace_and_an_id_and_deadline_of_its_own(
    store: FakeStore,
) -> None:
    rig = make_rig(store, text_of(PARAGRAPHS))

    await rig.process()

    requests = rig.embedder.requests
    assert {request.operation for request in requests} == {Operation.EMBED_DOCUMENT}
    contexts = [request.context for request in requests]
    assert {context.workspace_id for context in contexts} == {rig.job.workspace_id}
    assert len({uuid.UUID(context.request_id) for context in contexts}) == len(requests) == 2
    for context in contexts:
        # All of the batch's time, less what this test has used since.
        assert (TIMEOUT_S - NO_HANG_S) * 1000 < context.remaining_ms() <= TIMEOUT_S * 1000


async def test_activation_is_left_to_the_returned_function(store: FakeStore) -> None:
    rig = make_rig(store, text_of(["text"]))

    activate = await rig.process()
    # The worker runs it later, in the transaction that completes the job.
    assert store.activated_in == []

    async with workspace_transaction(cast(Conn, rig.conn), rig.job.workspace_id) as conn:
        await activate(conn)
        assert store.activated_in == [rig.conn.transaction_id]


# --- Another attempt -------------------------------------------------------------------


async def test_retry_embeds_only_the_chunks_without_a_vector(store: FakeStore) -> None:
    down = GatewayUnavailableError("gateway_unavailable", "x", retryable=False)
    rig = make_rig(store, text_of(PARAGRAPHS), failures={2: down})

    assert (await rig.failure()).code == JobErrorCode.EMBEDDING_UNAVAILABLE
    # The first batch is saved.
    assert len(store.vectors) == 64
    chunks = list(store.chunks)

    await rig.process()

    assert rig.embedder.batches == [PARAGRAPHS[:64], PARAGRAPHS[64:], PARAGRAPHS[64:]]
    assert store.chunks == chunks
    assert store.vectors.keys() == {chunk.id for chunk in chunks}
    # Nor was the file read again.
    assert len(rig.reader.keys) == 1


async def test_version_with_all_vectors_needs_no_gateway_call(store: FakeStore) -> None:
    rig = make_rig(store, text_of(["text"]))
    await rig.process()

    await rig.process()

    assert len(rig.embedder.requests) == 1


async def test_chunks_of_an_overlapping_attempt_are_the_ones_embedded(store: FakeStore) -> None:
    rig = make_rig(store, text_of(["mine"]))
    other = StoredChunk(uuid.uuid4(), "other")
    store.chunks_of_another_attempt = [other]

    await rig.process()

    assert store.chunks == [other]
    assert rig.embedder.batches == [["other"]]
    assert store.vectors.keys() == {other.id}


# --- A deleted document ----------------------------------------------------------------


async def test_deleted_document_is_neither_read_nor_embedded(store: FakeStore) -> None:
    rig = make_rig(store, text_of(["text"]))
    store.version = replace(store.version, deleted=True)

    activate = await rig.process()

    assert rig.reader.keys == []
    assert rig.embedder.requests == []
    # The last step still runs: it marks the version superseded.
    async with workspace_transaction(cast(Conn, rig.conn), rig.job.workspace_id) as conn:
        await activate(conn)
    assert len(store.activated_in) == 1


# --- The error table -------------------------------------------------------------------


@pytest.mark.parametrize(
    ("data", "code"),
    [
        (b"", JobErrorCode.EMPTY_DOCUMENT),
        (b"\xef\xbb\xbf \r\n\x00\r\n\t", JobErrorCode.EMPTY_DOCUMENT),
        (b"text \xff", JobErrorCode.INVALID_ENCODING),
    ],
    ids=["empty", "blank", "invalid-encoding"],
)
async def test_unusable_file_is_a_final_error(
    store: FakeStore, data: bytes, code: JobErrorCode
) -> None:
    rig = make_rig(store, data)

    error = await rig.failure()

    assert isinstance(error, FinalJobError)
    assert error.code == code
    assert store.chunks == []
    assert rig.embedder.requests == []


async def test_file_that_differs_from_the_upload_is_a_final_error(store: FakeStore) -> None:
    rig = make_rig(store, b"text")
    store.version = replace(store.version, content_hash=hashlib.sha256(b"uploaded").digest())

    error = await rig.failure()

    assert isinstance(error, FinalJobError)
    assert error.code == JobErrorCode.SOURCE_CORRUPTED
    assert store.chunks == []
    assert rig.embedder.requests == []


async def test_unavailable_file_is_retryable(store: FakeStore) -> None:
    unavailable = RetryableJobError(JobErrorCode.SOURCE_UNAVAILABLE)
    rig = make_rig(store, b"text", read_error=unavailable)

    assert await rig.failure() is unavailable
    assert store.chunks == []
    assert rig.embedder.requests == []


@pytest.mark.parametrize(
    ("gateway", "kind", "code"),
    [
        (
            gateway_error(400, "invalid_request"),
            RetryableJobError,
            JobErrorCode.EMBEDDING_REJECTED,
        ),
        (
            gateway_error(401, "unauthenticated"),
            RetryableJobError,
            JobErrorCode.EMBEDDING_REJECTED,
        ),
        (error_from_response(404, "<html>"), RetryableJobError, JobErrorCode.EMBEDDING_REJECTED),
        (
            gateway_error(422, "validation_failed"),
            RetryableJobError,
            JobErrorCode.EMBEDDING_REJECTED,
        ),
        (gateway_error(402, "budget_exceeded"), FinalJobError, JobErrorCode.BUDGET_EXCEEDED),
        # The status is enough.
        (error_from_response(402, "<html>"), FinalJobError, JobErrorCode.BUDGET_EXCEEDED),
        (
            gateway_error(429, "rate_limited", retryable=True),
            RetryableJobError,
            JobErrorCode.EMBEDDING_UNAVAILABLE,
        ),
        (
            gateway_error(500, "internal_error"),
            RetryableJobError,
            JobErrorCode.EMBEDDING_UNAVAILABLE,
        ),
        (
            gateway_error(502, "provider_error"),
            RetryableJobError,
            JobErrorCode.EMBEDDING_UNAVAILABLE,
        ),
        (error_from_response(502, "<html>"), RetryableJobError, JobErrorCode.EMBEDDING_UNAVAILABLE),
        # retryable=False is about repeating a paid call at once, not about the job.
        (
            gateway_error(503, "provider_unavailable", retryable=False),
            RetryableJobError,
            JobErrorCode.EMBEDDING_UNAVAILABLE,
        ),
        (
            gateway_error(504, "timeout", retryable=False),
            RetryableJobError,
            JobErrorCode.EMBEDDING_UNAVAILABLE,
        ),
        # Without an answer there is no status.
        (
            GatewayTimeoutError("timeout", SECRET, retryable=False),
            RetryableJobError,
            JobErrorCode.EMBEDDING_UNAVAILABLE,
        ),
        (
            GatewayUnavailableError("gateway_unavailable", SECRET, retryable=False),
            RetryableJobError,
            JobErrorCode.EMBEDDING_UNAVAILABLE,
        ),
        (
            GatewayError("unexpected_response", SECRET, retryable=True),
            RetryableJobError,
            JobErrorCode.EMBEDDING_UNAVAILABLE,
        ),
    ],
    ids=[
        "400",
        "401",
        "404-html",
        "422",
        "402",
        "402-html",
        "429",
        "500",
        "502",
        "502-html",
        "503-not-retryable",
        "504-not-retryable",
        "own-timeout",
        "connection",
        "invalid-answer",
    ],
)
async def test_gateway_error_gives_the_job_error_of_the_table(
    store: FakeStore, gateway: GatewayError, kind: type[JobError], code: JobErrorCode
) -> None:
    rig = make_rig(store, text_of(["text"]), failures={1: gateway})

    error = await rig.failure()

    assert type(error) is kind
    assert error.code == code
    assert store.vectors == {}
    # The queue repeats the job, the handler never a call (ADR-003).
    assert len(rig.embedder.requests) == 1


async def test_without_exactly_one_profile_nothing_is_read_or_sent(store: FakeStore) -> None:
    rig = make_rig(store, text_of(["text"]))
    store.profile = None

    error = await rig.failure()

    assert isinstance(error, RetryableJobError)
    assert error.code == JobErrorCode.EMBEDDING_PROFILE_MISMATCH
    assert rig.reader.keys == []
    assert rig.embedder.requests == []


@pytest.mark.parametrize(
    "answering",
    [
        replace(PROFILE, provider="ollama"),
        replace(PROFILE, model="another-model"),
        replace(PROFILE, dimensions=PROFILE.dimensions + 1),
    ],
    ids=["provider", "model", "dimensions"],
)
async def test_answer_that_does_not_match_the_profile_saves_nothing(
    store: FakeStore, answering: EmbeddingProfile
) -> None:
    rig = make_rig(store, text_of(["text"]))
    rig.embedder.profile = answering

    error = await rig.failure()

    assert isinstance(error, RetryableJobError)
    assert error.code == JobErrorCode.EMBEDDING_PROFILE_MISMATCH
    assert store.vectors == {}
    assert len(rig.embedder.requests) == 1


# --- Cancellation ----------------------------------------------------------------------


async def test_cancellation_during_a_gateway_call_ends_the_handler(store: FakeStore) -> None:
    rig = make_rig(store, text_of(PARAGRAPHS), hang=True)
    work = asyncio.create_task(rig.process())
    async with asyncio.timeout(NO_HANG_S):
        await rig.embedder.started.wait()

        work.cancel()
        with pytest.raises(asyncio.CancelledError):
            await work

    assert len(rig.embedder.requests) == 1
    assert store.vectors == {}
    assert store.activated_in == []
    assert rig.conn.transaction_id is None


# --- The log ---------------------------------------------------------------------------


async def test_log_names_the_job_the_request_and_the_number_of_chunks(
    store: FakeStore, caplog: pytest.LogCaptureFixture
) -> None:
    caplog.set_level(logging.INFO)
    rig = make_rig(store, text_of(PARAGRAPHS))

    await rig.process()

    for request, count in zip(rig.embedder.requests, (64, 1), strict=True):
        (line,) = [m for m in caplog.messages if request.context.request_id in m]
        assert str(rig.job.id) in line
        assert f"{count} chunks" in line


async def test_log_of_a_gateway_error_has_its_code_and_request(
    store: FakeStore, caplog: pytest.LogCaptureFixture
) -> None:
    caplog.set_level(logging.INFO)
    rig = make_rig(
        store, text_of(["text"]), failures={1: gateway_error(503, "provider_unavailable")}
    )

    await rig.failure()

    (request,) = rig.embedder.requests
    (line,) = [m for m in caplog.messages if request.context.request_id in m]
    assert str(rig.job.id) in line
    assert "provider_unavailable" in line


@pytest.mark.parametrize(
    "outcome", ["success", "gateway-error", "mismatch", "no-profile", "corrupted", "encoding"]
)
async def test_document_text_and_path_reach_neither_the_log_nor_the_error(
    store: FakeStore, caplog: pytest.LogCaptureFixture, outcome: str
) -> None:
    caplog.set_level(logging.DEBUG)
    data = f"# {SECRET}\n\n{SECRET} text".encode()
    if outcome == "encoding":
        data += b"\xff"
    # Large enough to keep the marker in one piece.
    rig = make_rig(store, data, chunk_max_tokens=100)
    store.version = replace(store.version, storage_path=f"ws/{SECRET}.md")
    if outcome == "gateway-error":
        rig.embedder.failures[1] = gateway_error(422, "validation_failed")
    elif outcome == "mismatch":
        rig.embedder.profile = replace(PROFILE, model="another-model")
    elif outcome == "no-profile":
        store.profile = None
    elif outcome == "corrupted":
        store.version = replace(store.version, content_hash=hashlib.sha256(b"x").digest())

    if outcome == "success":
        await rig.process()
        # The marker did go through the handler.
        assert SECRET in rig.embedder.batches[0][0]
    else:
        error = await rig.failure()
        # What the worker logs, and what it writes to the job row.
        assert SECRET not in describe_exception(error)
        assert SECRET not in error.code.message

    assert SECRET not in caplog.text
