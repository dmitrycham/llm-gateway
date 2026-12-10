"""Heartbeats, a lost lease, and shutdown with a running job."""

import asyncio

import psycopg
import pytest

from ai_service.queue import Job
from ai_service.worker.handler import (
    Activate,
    FinalJobError,
    JobErrorCode,
    JobHandler,
    RetryableJobError,
)
from ai_service.worker.runner import DB_TIMEOUT_S

from .conftest import RunWorker
from .fakes import HANG, Delay, FakeDatabase, FakeHandler, gaps, make_job

LEASE_S = 300.0
HEARTBEAT_S = 30.0
LEASE = {"queue_lease_s": LEASE_S, "queue_heartbeat_s": HEARTBEAT_S}

DB_DOWN = psycopg.OperationalError("connection refused")


def taking(db: FakeDatabase, seconds: float) -> FakeHandler:
    """A handler that succeeds after ``seconds`` of virtual time."""

    async def process(_: Job) -> Activate:
        await asyncio.sleep(seconds)
        return db.activate

    return FakeHandler(process)


def now() -> float:
    return asyncio.get_running_loop().time()


# --- Heartbeat -------------------------------------------------------------------------


async def test_heartbeats_keep_a_job_longer_than_its_lease(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    db.jobs.append(make_job())
    handler = taking(db, 3 * LEASE_S)

    async with run_worker(handler, **LEASE):
        await db.until("commit")

    assert handler.cancelled_at == []
    assert db.ending() == ["complete", "activate", "commit"]
    beats = db.times("heartbeat")
    assert len(beats) >= 3 * LEASE_S / HEARTBEAT_S - 1
    assert gaps(beats) == pytest.approx([HEARTBEAT_S] * (len(beats) - 1))


@pytest.mark.parametrize("failed", [DB_DOWN, HANG], ids=["error", "timeout"])
async def test_failed_heartbeat_followed_by_a_good_one_keeps_the_job(
    db: FakeDatabase, run_worker: RunWorker, failed: BaseException | Delay
) -> None:
    db.jobs.append(make_job())
    # Never a whole lease without a good one, but longer than a lease in total.
    db.heartbeats.then(failed, failed, failed, True, failed, failed, failed, True)
    handler = taking(db, 2 * LEASE_S)

    async with run_worker(handler, **LEASE):
        await db.until("commit")

    assert handler.cancelled_at == []
    assert db.ending() == ["complete", "activate", "commit"]


@pytest.mark.parametrize("failed", [DB_DOWN, HANG], ids=["error", "timeout"])
@pytest.mark.parametrize("good_beats", [0, 1], ids=["since-claim", "since-last-beat"])
async def test_no_good_heartbeat_for_a_whole_lease_cancels_the_job(
    db: FakeDatabase, run_worker: RunWorker, failed: BaseException | Delay, good_beats: int
) -> None:
    db.jobs.append(make_job())
    db.heartbeats.then(*[True] * good_beats)
    db.heartbeats.default = failed
    handler = taking(db, 10 * LEASE_S)

    async with run_worker(handler, **LEASE):
        await db.until("claim", 2)

    assert db.ending() == []
    assert len(handler.cancelled_at) == 1
    lease_start = db.times("heartbeat")[0] if good_beats else db.times("claim")[0]
    without_lease = handler.cancelled_at[0] - lease_start - LEASE_S
    # Not while the lease holds, and at the first failed heartbeat after it ended.
    assert 0 <= without_lease <= HEARTBEAT_S + DB_TIMEOUT_S


async def test_lost_lease_cancels_the_job_at_once_and_the_worker_goes_on(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    lost, after = make_job(), make_job()
    db.jobs.extend([lost, after])
    db.heartbeats.then(False)

    async def process(job: Job) -> Activate:
        if job == lost:
            await asyncio.sleep(10 * LEASE_S)
        return db.activate

    handler = FakeHandler(process)
    async with run_worker(handler, **LEASE):
        await db.until("commit")

    assert handler.cancelled_at == [db.times("heartbeat")[0]]
    # Nothing for the lost job; the next one is processed as usual.
    assert handler.jobs == [lost, after]
    assert db.ending() == ["complete", "activate", "commit"]
    assert db.only("complete").job == after


@pytest.mark.parametrize(
    ("error", "ending"),
    [
        (None, "complete"),
        (RetryableJobError(JobErrorCode.INTERNAL_ERROR), "retry"),
        (FinalJobError(JobErrorCode.INTERNAL_ERROR), "fail"),
    ],
    ids=["complete", "retry", "fail"],
)
async def test_heartbeat_has_ended_before_the_job_ends(
    db: FakeDatabase, run_worker: RunWorker, error: Exception | None, ending: str
) -> None:
    db.jobs.append(make_job())
    # The job ends while its first heartbeat still waits for the database.
    db.heartbeats.default = Delay(DB_TIMEOUT_S / 2)

    async def process(_: Job) -> Activate:
        await db.until("heartbeat")
        await asyncio.sleep(1)
        if error is not None:
            raise error
        return db.activate

    async with run_worker(FakeHandler(process), **LEASE):
        await db.until("commit")
        # Long enough for another heartbeat, if one were left running.
        await asyncio.sleep(3 * HEARTBEAT_S)

    assert db.only("heartbeat").at < db.only(ending).at
    assert db.only("heartbeat").heartbeats_in_flight == 1
    assert db.only(ending).heartbeats_in_flight == 0


# --- Shutdown --------------------------------------------------------------------------


@pytest.mark.parametrize("with_handler", [True, False], ids=["handler", "reaper-only"])
async def test_idle_worker_stops_at_once(
    db: FakeDatabase, run_worker: RunWorker, with_handler: bool
) -> None:
    handler: JobHandler | None = taking(db, 0) if with_handler else None

    async with run_worker(handler, worker_poll_interval_s=3_600, worker_reap_interval_s=3_600):
        # Long after the first claim and reaper pass, long before the next ones.
        await asyncio.sleep(100)
        stopped_at = now()

    assert now() == stopped_at
    assert len(db.times("claim")) == (1 if with_handler else 0)


async def test_worker_waiting_for_the_database_stops_at_once(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    db.connects.default = DB_DOWN

    async with run_worker(taking(db, 0)):
        # The backoff has reached its maximum of 30s by now.
        await asyncio.sleep(100)
        stopped_at = now()

    assert now() == stopped_at


async def test_job_that_finishes_inside_the_shutdown_timeout_completes(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    first, second = make_job(), make_job()
    db.jobs.extend([first, second])
    handler = taking(db, 25)

    async with run_worker(handler, worker_shutdown_timeout_s=20):
        await asyncio.sleep(10)
        stopped_at = now()

    assert now() - stopped_at == pytest.approx(15)
    assert db.ending() == ["complete", "activate", "commit"]
    # No claim after the stop, although a job is waiting.
    assert handler.jobs == [first]
    assert len(db.times("claim")) == 1
    assert list(db.jobs) == [second]


@pytest.mark.parametrize("timeout_s", [20.0, 0.0])
async def test_job_that_does_not_finish_is_cancelled_and_given_back(
    db: FakeDatabase, run_worker: RunWorker, timeout_s: float
) -> None:
    first, second = make_job(), make_job()
    db.jobs.extend([first, second])
    handler = taking(db, 10 * LEASE_S)

    async with run_worker(handler, worker_shutdown_timeout_s=timeout_s):
        await asyncio.sleep(10)
        stopped_at = now()

    assert handler.cancelled_at == pytest.approx([stopped_at + timeout_s])
    assert now() == pytest.approx(stopped_at + timeout_s)
    assert db.ending() == ["retry", "commit"]
    retry = db.only("retry")
    assert retry.job == first
    assert retry.error_code == "worker_shutdown"
    assert retry.error_message == JobErrorCode.WORKER_SHUTDOWN.message
    assert len(db.times("claim")) == 1
    assert list(db.jobs) == [second]


async def test_heartbeats_go_on_during_the_shutdown_timeout(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    db.jobs.append(make_job())
    handler = taking(db, 2 * LEASE_S)

    async with run_worker(handler, worker_shutdown_timeout_s=3 * LEASE_S, **LEASE):
        await asyncio.sleep(10)

    assert db.ending() == ["complete", "activate", "commit"]
    assert db.only("complete").at - db.times("heartbeat")[-1] <= HEARTBEAT_S


async def test_lease_lost_during_the_shutdown_timeout_writes_nothing(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    db.jobs.append(make_job())
    db.heartbeats.then(False)
    handler = taking(db, 10 * LEASE_S)

    async with run_worker(handler, worker_shutdown_timeout_s=LEASE_S, **LEASE):
        await asyncio.sleep(10)

    assert handler.cancelled_at == db.times("heartbeat")
    assert db.ending() == []


async def test_database_error_during_shutdown_still_lets_the_worker_stop(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    db.jobs.append(make_job())
    db.retries.default = DB_DOWN

    async with run_worker(taking(db, 10 * LEASE_S), worker_shutdown_timeout_s=20):
        await asyncio.sleep(10)
        stopped_at = now()

    assert now() == pytest.approx(stopped_at + 20)
    assert db.ending() == ["retry", "rollback"]
