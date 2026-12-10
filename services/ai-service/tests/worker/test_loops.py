"""The claim and reaper loops: recovery from database errors, backoff and readiness."""

import asyncio
from pathlib import Path

import psycopg
import pytest

from ai_service.queue import Job, ReapResult
from ai_service.worker.handler import Activate
from ai_service.worker.health import ALIVE_MAX_AGE_S, HealthFiles
from ai_service.worker.runner import DB_TIMEOUT_S, REAP_TIMEOUT_S, Worker

from .conftest import LIMIT_S, RunWorker, make_settings
from .fakes import HANG, Delay, FakeDatabase, FakeHandler, gaps, make_job

DB_DOWN = psycopg.OperationalError("connection refused")
# The waits after successive errors.
BACKOFF_S = [1, 2, 4, 8, 16, 30, 30, 30]


def handler_for(db: FakeDatabase) -> FakeHandler:
    async def process(_: Job) -> Activate:
        return db.activate

    return FakeHandler(process)


async def test_connects_to_the_configured_database(db: FakeDatabase, run_worker: RunWorker) -> None:
    async with run_worker(handler_for(db)):
        await db.until("claim")
        await db.until("reap")

    assert db.conninfos == {make_settings().database_url}


async def test_jobs_are_processed_one_after_another_without_a_pause(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    jobs = [make_job() for _ in range(3)]
    db.jobs.extend(jobs)
    handler = handler_for(db)

    async with run_worker(handler, worker_poll_interval_s=60):
        await db.until("claim", 5)

    assert handler.jobs == jobs
    # The poll interval only after a claim that found nothing.
    assert gaps(db.times("claim")) == pytest.approx([0, 0, 0, 60])


@pytest.mark.parametrize(
    ("failed", "recovered_after_s"),
    [(DB_DOWN, 1), (OSError("network is unreachable"), 1), (HANG, DB_TIMEOUT_S + 1)],
    ids=["database-error", "os-error", "timeout"],
)
async def test_claim_loop_recovers(
    db: FakeDatabase,
    run_worker: RunWorker,
    failed: BaseException | Delay,
    recovered_after_s: float,
) -> None:
    job = make_job()
    db.jobs.append(job)
    db.claims.then(failed)

    async with run_worker(handler_for(db)):
        await db.until("commit")

    assert db.only("complete").job == job
    assert gaps(db.times("claim"))[0] == pytest.approx(recovered_after_s)


@pytest.mark.parametrize(
    ("failed", "recovered_after_s"),
    [(DB_DOWN, 1), (OSError("network is unreachable"), 1), (HANG, REAP_TIMEOUT_S + 1)],
    ids=["database-error", "os-error", "timeout"],
)
async def test_reaper_loop_recovers(
    db: FakeDatabase,
    run_worker: RunWorker,
    failed: BaseException | Delay,
    recovered_after_s: float,
) -> None:
    db.reaps.then(failed)

    async with run_worker(None, worker_reap_interval_s=45):
        await db.until("reap", 3)

    assert gaps(db.times("reap")) == pytest.approx([recovered_after_s, 45])


async def test_connection_that_hangs_is_cut_off(db: FakeDatabase, run_worker: RunWorker) -> None:
    db.connects.then(HANG)

    async with run_worker(None):
        started_at = asyncio.get_running_loop().time()
        await db.until("reap")

    assert db.times("reap")[0] - started_at == pytest.approx(DB_TIMEOUT_S + 1)


async def test_claim_backoff_doubles_to_its_maximum_and_resets(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    errors = [DB_DOWN] * len(BACKOFF_S)
    db.claims.then(*errors, None, DB_DOWN)

    async with run_worker(handler_for(db), worker_poll_interval_s=5):
        await db.until("claim", len(errors) + 3)

    # The claim that found no job is followed by the poll interval; the next error starts
    # from the first wait again.
    assert gaps(db.times("claim")) == pytest.approx([*BACKOFF_S, 5, 1])


async def test_reaper_backoff_doubles_to_its_maximum_and_resets(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    errors = [DB_DOWN] * len(BACKOFF_S)
    db.reaps.then(*errors, ReapResult(retried=1, dead=1), DB_DOWN)

    async with run_worker(None, worker_reap_interval_s=45):
        await db.until("reap", len(errors) + 3)

    assert gaps(db.times("reap")) == pytest.approx([*BACKOFF_S, 45, 1])


async def test_worker_without_a_handler_reaps_and_never_claims(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    job = make_job()
    db.jobs.append(job)

    async with run_worker(None):
        await db.until("reap", 5)

    assert db.times("claim") == []
    assert list(db.jobs) == [job]


async def test_reaper_keeps_running_during_a_job(db: FakeDatabase, run_worker: RunWorker) -> None:
    db.jobs.append(make_job())

    async def process(_: Job) -> Activate:
        await db.until("reap", 4)
        return db.activate

    async with run_worker(FakeHandler(process)):
        await db.until("commit")

    assert len([at for at in db.times("reap") if at <= db.only("complete").at]) >= 4


# --- The end of the claim loop ---------------------------------------------------------


async def test_worker_fails_if_the_claim_loop_is_cancelled_before_the_stop(
    db: FakeDatabase, health: HealthFiles
) -> None:
    # A task that ends as cancelled does not end its group: the worker would go on, live and
    # ready, and never claim again.
    db.claims.then(None, asyncio.CancelledError())
    stop = asyncio.Event()
    worker = Worker(make_settings(), handler_for(db), stop=stop, health=health)

    with pytest.RaisesGroup(pytest.RaisesExc(RuntimeError, match="claim loop")):
        async with asyncio.timeout(LIMIT_S):
            await worker.run()

    assert not stop.is_set()
    assert len(db.times("claim")) == 2


@pytest.mark.parametrize("stop_at", ["before-the-start", "during-a-claim", "between-claims"])
async def test_normal_stop_ends_without_an_error(
    db: FakeDatabase, health: HealthFiles, stop_at: str
) -> None:
    stop = asyncio.Event()
    worker = Worker(make_settings(), handler_for(db), stop=stop, health=health)
    if stop_at == "before-the-start":
        stop.set()
    elif stop_at == "during-a-claim":
        db.claims.then(Delay(DB_TIMEOUT_S / 2))

    async with asyncio.timeout(LIMIT_S):
        running = asyncio.create_task(worker.run())
        await asyncio.sleep(DB_TIMEOUT_S / 4)
        stop.set()
        # Raises if the worker failed.
        await running

    assert bool(db.times("claim")) == (stop_at != "before-the-start")


# --- Health files ----------------------------------------------------------------------


async def test_ready_follows_the_last_reaper_pass(
    db: FakeDatabase, run_worker: RunWorker, health: HealthFiles
) -> None:
    db.reaps.then(DB_DOWN, ReapResult(retried=0, dead=0), DB_DOWN)
    # A file left by the process before a container restart.
    health.start()
    health.set_ready(True)

    ready = []
    async with run_worker(None, worker_reap_interval_s=45):
        for count in range(1, 5):
            await db.until("reap", count)
            # The pass has been recorded; give the worker time to see its result.
            await asyncio.sleep(0.5)
            ready.append(health.is_ready())

    assert ready == [False, True, False, True]


async def test_worker_is_not_ready_before_the_first_reaper_pass(
    db: FakeDatabase, run_worker: RunWorker, health: HealthFiles
) -> None:
    health.start()
    health.set_ready(True)
    db.reaps.then(Delay(30))

    async with run_worker(None):
        await db.until("reap")
        assert health.is_live()
        assert not health.is_ready()


async def test_worker_stays_live_while_the_database_is_down(
    db: FakeDatabase,
    run_worker: RunWorker,
    health: HealthFiles,
    health_dir: Path,
    touches: list[float],
) -> None:
    ready_file = health_dir / "ready"

    async with run_worker(handler_for(db)):
        await db.until("reap")
        await asyncio.sleep(1)
        assert ready_file.exists()
        db.connects.default = DB_DOWN
        db.claims.default = DB_DOWN
        await asyncio.sleep(600)

        # The file itself: is_ready is also false without a live worker.
        assert not ready_file.exists()
        assert health.is_live()

    assert touches[-1] - touches[0] >= 600 - ALIVE_MAX_AGE_S
    # Several missed touches fit into the age at which the probe gives up.
    assert max(gaps(touches)) <= ALIVE_MAX_AGE_S / 3
