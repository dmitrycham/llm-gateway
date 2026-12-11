"""The indexing handler inside a running worker: how its job ends, and how fast it stops.

On the virtual clock, with the tables and the gateway faked (tests/indexing/fakes.py). The
chunks are saved already: the handler would read and chunk the file in a thread, and the
virtual clock does not wait for threads.
"""

import asyncio

import pytest

from ai_service.gateway import GatewayBudgetExceededError, GatewayError, GatewayUnavailableError
from ai_service.indexing.handler import IndexingHandler
from ai_service.worker.handler import JobErrorCode
from indexing.fakes import FakeEmbedder, FakeReader, FakeStore

from .conftest import RunWorker
from .fakes import FakeDatabase, make_job

# The limit of the acceptance criteria.
STOP_LIMIT_S = 10.0


@pytest.fixture
def store(monkeypatch: pytest.MonkeyPatch) -> FakeStore:
    fake = FakeStore()
    fake.install(monkeypatch)
    fake.add_chunks("one", "two", "three")
    return fake


def handler_with(embedder: FakeEmbedder) -> IndexingHandler:
    return IndexingHandler(
        FakeReader(),
        embedder,
        provider="mock",
        batch_size=2,
        embedding_timeout_s=60.0,
        chunk_max_tokens=500,
        chunk_overlap_tokens=80,
    )


def now() -> float:
    return asyncio.get_running_loop().time()


async def test_job_completes_and_activates_in_one_transaction(
    db: FakeDatabase, run_worker: RunWorker, store: FakeStore
) -> None:
    db.jobs.append(make_job())
    embedder = FakeEmbedder()

    async with run_worker(handler_with(embedder)):
        await db.until("claim", 2)

    assert embedder.batches == [["one", "two"], ["three"]]
    assert len(store.vectors) == 3
    assert store.activated_in == [db.only("complete").transaction]
    assert db.times("retry") == db.times("fail") == []


@pytest.mark.parametrize(
    ("error", "ending", "code"),
    [
        (
            GatewayUnavailableError("gateway_unavailable", "x", retryable=False),
            "retry",
            JobErrorCode.EMBEDDING_UNAVAILABLE,
        ),
        (
            GatewayBudgetExceededError("budget_exceeded", "x", retryable=False, status=402),
            "fail",
            JobErrorCode.BUDGET_EXCEEDED,
        ),
    ],
    ids=["retryable", "final"],
)
async def test_gateway_error_ends_the_job_with_its_code(
    db: FakeDatabase,
    run_worker: RunWorker,
    store: FakeStore,
    error: GatewayError,
    ending: str,
    code: JobErrorCode,
) -> None:
    db.jobs.append(make_job())

    async with run_worker(handler_with(FakeEmbedder(failures={1: error}))):
        await db.until("claim", 2)

    recorded = db.only(ending)
    assert (recorded.error_code, recorded.error_message) == (code, code.message)
    assert db.times("complete") == []
    assert store.activated_in == []


async def test_lost_lease_during_a_gateway_call_stops_the_handler_and_activates_nothing(
    db: FakeDatabase, run_worker: RunWorker, store: FakeStore
) -> None:
    db.jobs.append(make_job())
    db.heartbeats.then(False)
    embedder = FakeEmbedder(hang=True)

    async with run_worker(handler_with(embedder)):
        # The second claim: the worker is done with the job.
        await db.until("claim", 2)

    (cancelled_at,) = embedder.cancelled_at
    (lost_at,) = db.times("heartbeat")
    assert 0 <= cancelled_at - lost_at < STOP_LIMIT_S
    assert 0 <= db.times("claim")[1] - lost_at < STOP_LIMIT_S
    assert store.activated_in == []
    assert store.vectors == {}
    # The row belongs to another claim.
    assert db.times("complete") == db.times("retry") == db.times("fail") == []


async def test_shutdown_during_a_gateway_call_gives_the_job_back(
    db: FakeDatabase, run_worker: RunWorker, store: FakeStore
) -> None:
    db.jobs.append(make_job())
    embedder = FakeEmbedder(hang=True)
    shutdown_timeout_s = 20.0

    async with run_worker(
        handler_with(embedder), worker_shutdown_timeout_s=shutdown_timeout_s
    ) as stop:
        await embedder.started.wait()
        stopped_at = now()
        stop.set()
        await db.until("retry")

    # The running call may still end within the shutdown timeout; after it, the handler
    # stops at once.
    (cancelled_at,) = embedder.cancelled_at
    assert cancelled_at - stopped_at == pytest.approx(shutdown_timeout_s)
    recorded = db.only("retry")
    assert 0 <= recorded.at - cancelled_at < STOP_LIMIT_S
    assert recorded.error_code == JobErrorCode.WORKER_SHUTDOWN
    assert db.times("complete") == []
    assert store.activated_in == []
    assert store.vectors == {}
