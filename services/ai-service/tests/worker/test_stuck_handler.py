"""A handler that is slow to end after its cancellation, or ignores it.

The worker waits CANCEL_TIMEOUT_S for it. On shutdown it then gives the job back and ends.
After a lost lease it claims nothing while the old handler runs, and lets its alive file go
stale, so that the liveness probe restarts it.
"""

import asyncio
import gc
import logging

import pytest

from ai_service.queue import Job
from ai_service.worker.handler import Activate, JobErrorCode
from ai_service.worker.health import ALIVE_INTERVAL_S, ALIVE_MAX_AGE_S
from ai_service.worker.runner import CANCEL_TIMEOUT_S

from .conftest import RunWorker
from .fakes import HANG, FakeDatabase, FakeHandler, StuckHandler, gaps, make_job

SHUTDOWN_TIMEOUT_S = 20.0
# Long after the alive file has gone stale.
LONG_S = 10 * ALIVE_MAX_AGE_S
SECRET = "secret-marker"  # noqa: S105


def now() -> float:
    return asyncio.get_running_loop().time()


async def test_shutdown_gives_the_job_back_without_waiting_for_a_stuck_handler(
    db: FakeDatabase, run_worker: RunWorker, stuck_handler: StuckHandler
) -> None:
    job = make_job()
    db.jobs.append(job)

    async with run_worker(stuck_handler, worker_shutdown_timeout_s=SHUTDOWN_TIMEOUT_S):
        await stuck_handler.started.wait()
        await asyncio.sleep(1)
        stopped_at = now()

    # The worker has ended, and the handler still runs.
    assert not stuck_handler.ended.is_set()
    assert stuck_handler.cancelled_at == pytest.approx([stopped_at + SHUTDOWN_TIMEOUT_S])
    assert db.ending() == ["retry", "commit"]
    retry = db.only("retry")
    assert retry.job == job
    assert retry.error_code == "worker_shutdown"
    assert retry.error_message == JobErrorCode.WORKER_SHUTDOWN.message
    assert retry.at == pytest.approx(stopped_at + SHUTDOWN_TIMEOUT_S + CANCEL_TIMEOUT_S)
    assert now() == pytest.approx(retry.at)


async def test_lost_lease_with_a_stuck_handler_stops_claims_and_touches(
    db: FakeDatabase, run_worker: RunWorker, stuck_handler: StuckHandler, touches: list[float]
) -> None:
    lost, waiting = make_job(), make_job()
    db.jobs.extend([lost, waiting])
    db.heartbeats.then(False)

    async with run_worker(stuck_handler):
        await db.until("heartbeat")
        lost_at = now()
        await asyncio.sleep(LONG_S)

        assert not stuck_handler.ended.is_set()
        assert db.ending() == []
        assert len(db.times("claim")) == 1
        assert list(db.jobs) == [waiting]
        # Touched while the handler had time to end, and not after it.
        assert touches[-1] <= lost_at + CANCEL_TIMEOUT_S
        assert touches[-1] >= lost_at + CANCEL_TIMEOUT_S - ALIVE_INTERVAL_S


async def test_worker_goes_on_when_a_stuck_handler_ends_later(
    db: FakeDatabase, run_worker: RunWorker, stuck_handler: StuckHandler, touches: list[float]
) -> None:
    lost, waiting = make_job(), make_job()
    db.jobs.extend([lost, waiting])
    db.heartbeats.then(False)

    async with run_worker(stuck_handler):
        await db.until("heartbeat")
        await asyncio.sleep(LONG_S)
        assert len(db.times("claim")) == 1
        stuck_handler.release.set()
        released_at = now()
        await db.until("commit")
        await asyncio.sleep(LONG_S)

    # The lost job's result is dropped, although its handler succeeded in the end.
    assert db.ending() == ["complete", "activate", "commit"]
    assert db.only("complete").job == waiting
    assert db.times("claim")[1] == pytest.approx(released_at)
    touched_since = [at for at in touches if at >= released_at]
    assert touched_since[0] - released_at <= ALIVE_INTERVAL_S
    assert touched_since[-1] - released_at >= LONG_S - ALIVE_INTERVAL_S
    assert max(gaps(touched_since)) <= ALIVE_INTERVAL_S + 0.001


async def test_shutdown_while_the_handler_of_a_lost_job_is_stuck(
    db: FakeDatabase, run_worker: RunWorker, stuck_handler: StuckHandler
) -> None:
    db.jobs.extend([make_job(), make_job()])
    db.heartbeats.then(False)

    async with run_worker(stuck_handler, worker_shutdown_timeout_s=SHUTDOWN_TIMEOUT_S):
        await db.until("heartbeat")
        await asyncio.sleep(LONG_S)
        stopped_at = now()

    # At once: the handler has had its time, and the job is not this worker's any more.
    assert now() == stopped_at
    assert not stuck_handler.ended.is_set()
    assert db.ending() == []
    assert len(db.times("claim")) == 1


@pytest.mark.parametrize("cancelled_by", ["shutdown", "lost-lease"])
async def test_handler_gets_time_to_clean_up_after_its_cancellation(
    db: FakeDatabase, run_worker: RunWorker, touches: list[float], cancelled_by: str
) -> None:
    # Not from CANCEL_TIMEOUT_S: the grace periods of Compose and Helm count on 10s.
    cleanup_s = 9.0
    db.jobs.append(make_job())
    started = asyncio.Event()
    cleaned_up: list[float] = []

    async def process(_: Job) -> Activate:
        started.set()
        try:
            await asyncio.sleep(HANG.seconds)
        finally:
            await asyncio.sleep(cleanup_s)
            cleaned_up.append(now())
        return db.activate

    async with run_worker(
        FakeHandler(process), worker_shutdown_timeout_s=SHUTDOWN_TIMEOUT_S
    ) as stop:
        await started.wait()
        if cancelled_by == "shutdown":
            stop.set()
            cancelled_at = now() + SHUTDOWN_TIMEOUT_S
            await db.until("commit")
        else:
            db.heartbeats.then(False)
            await db.until("heartbeat")
            cancelled_at = now()
            await db.until("claim", 2)
            await asyncio.sleep(LONG_S)

    assert cleaned_up == pytest.approx([cancelled_at + cleanup_s])
    if cancelled_by == "shutdown":
        assert db.ending() == ["retry", "commit"]
        assert db.only("retry").at == pytest.approx(cleaned_up[0])
        assert db.only("retry").error_code == "worker_shutdown"
    else:
        assert db.ending() == []
        assert db.times("claim")[1] == pytest.approx(cleaned_up[0])
    assert touches[-1] >= cleaned_up[0] - ALIVE_INTERVAL_S
    assert max(gaps(touches)) <= ALIVE_INTERVAL_S + 0.001


@pytest.mark.parametrize("cancelled_by", ["shutdown", "lost-lease"])
async def test_error_of_a_stuck_handler_stays_hidden(
    db: FakeDatabase,
    run_worker: RunWorker,
    stuck_handler: StuckHandler,
    caplog: pytest.LogCaptureFixture,
    cancelled_by: str,
) -> None:
    caplog.set_level(logging.DEBUG)
    stuck_handler.error = ValueError(SECRET)
    db.jobs.append(make_job())

    async with run_worker(stuck_handler):
        await stuck_handler.started.wait()
        if cancelled_by == "lost-lease":
            db.heartbeats.then(False)
            await db.until("heartbeat")
            await asyncio.sleep(LONG_S)
            stuck_handler.release.set()
            await db.until("claim", 2)
    # On shutdown the worker has ended before the handler raises.
    stuck_handler.release.set()
    await stuck_handler.ended.wait()
    await asyncio.sleep(1)
    # Nothing refers to the task any more: asyncio reports an exception nobody has seen.
    gc.collect()
    await asyncio.sleep(0)

    assert "the handler still runs 10s after its cancellation" in caplog.text
    assert SECRET not in caplog.text
    assert "never retrieved" not in caplog.text
    assert SECRET not in repr(db.calls)
