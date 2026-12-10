"""The worker process (ai_service.worker) against PostgreSQL.

Marked `db`, like test_db_queue.py, whose fixtures and rules it shares: the upload side
runs as ai_service, the worker as ai_worker, and migrator reads and adjusts job rows.

Workers run in this process, or as tests/blocking_worker.py where a signal ends them.
Leases are short (2s, a heartbeat every 0.5s) and real: the tests about an expired lease
wait for it. A retried job gets a long backoff where the test looks at its row, so the
worker does not claim it again.
"""

import asyncio
import logging
import signal
import uuid
from collections.abc import AsyncIterator, Awaitable, Callable
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any

import psycopg
import pytest
from psycopg.conninfo import make_conninfo

import blocking_worker
from ai_service import queue
from ai_service.db import workspace_transaction
from ai_service.queue import LEASE_EXPIRED, Job, QueueConfig
from ai_service.worker.handler import (
    Activate,
    Conn,
    FinalJobError,
    JobErrorCode,
    JobHandler,
    RetryableJobError,
)
from ai_service.worker.health import ENV_DIR, HealthFiles
from ai_service.worker.runner import Worker
from ai_service.worker.settings import WorkerSettings
from db_rows import JOB_CONFIG, job_row, seed_job, version_state
from db_settings import DatabaseSettings
from worker_process import WorkerProcess, clean_environment, python_process

pytestmark = [pytest.mark.db, pytest.mark.usefixtures("empty_queue")]

LEASE_S = 2.0
NO_HANG_S = 20.0
# A retried job stays in retry_wait for the rest of the test.
LONG_BACKOFF_S = 600.0
SHORT_BACKOFF_S = 0.2
SECRET = "secret-marker"  # noqa: S105
ONE_ATTEMPT = QueueConfig(max_attempts=1)

type Process = Callable[[Conn, Job], Awaitable[Activate]]


def timings(*, backoff_s: float, shutdown_timeout_s: float = 5.0) -> dict[str, float]:
    return {
        "queue_lease_s": LEASE_S,
        "queue_heartbeat_s": LEASE_S / 4,
        "queue_backoff_base_s": backoff_s,
        "queue_backoff_cap_s": backoff_s,
        "worker_poll_interval_s": 0.05,
        "worker_reap_interval_s": 0.2,
        "worker_shutdown_timeout_s": shutdown_timeout_s,
    }


class FunctionHandler:
    """A JobHandler around a function; records the jobs it got."""

    def __init__(self, process: Process) -> None:
        self._process = process
        self.jobs: list[Job] = []

    async def process(self, conn: Conn, job: Job) -> Activate:
        self.jobs.append(job)
        return await self._process(conn, job)


@asynccontextmanager
async def running_worker(
    database: DatabaseSettings,
    handler: JobHandler | None,
    health_dir: Path,
    *,
    backoff_s: float = LONG_BACKOFF_S,
) -> AsyncIterator[HealthFiles]:
    """Run a Worker in this process for the length of the block, then stop it."""
    settings = WorkerSettings.model_validate(
        {
            # PGPASSWORD holds the ai_service password (scripts/test-db.sh).
            "database_url": make_conninfo(database.worker_url, password=database.worker_password),
            **timings(backoff_s=backoff_s),
        }
    )
    stop = asyncio.Event()
    health = HealthFiles(health_dir)
    worker = Worker(settings, handler, stop=stop, health=health)
    async with asyncio.timeout(2 * NO_HANG_S), asyncio.TaskGroup() as group:
        group.create_task(worker.run())
        try:
            yield health
        finally:
            stop.set()


@asynccontextmanager
async def blocking_process(
    database: DatabaseSettings, health_dir: Path, job_id: uuid.UUID, *, shutdown_timeout_s: float
) -> AsyncIterator[WorkerProcess]:
    """A worker process that has claimed the job and will never finish it."""
    values = timings(backoff_s=LONG_BACKOFF_S, shutdown_timeout_s=shutdown_timeout_s)
    env = clean_environment(
        AI_SERVICE_DATABASE_URL=database.worker_url,
        PGPASSWORD=database.worker_password,
        **{ENV_DIR: str(health_dir)},
        **{f"AI_SERVICE_{name.upper()}": str(value) for name, value in values.items()},
    )
    async with python_process(blocking_worker.__file__, env=env) as process:
        await process.wait_for_line(f"{blocking_worker.CLAIMED} {job_id}")
        yield process


async def wait_for_status(db: Conn, job_id: uuid.UUID, status: str) -> dict[str, Any]:
    """Poll the job row until it has the status, and return it."""
    loop = asyncio.get_running_loop()
    deadline = loop.time() + NO_HANG_S
    while True:
        row = await job_row(db, job_id)
        if row["status"] == status:
            return row
        assert loop.time() < deadline, f"still not {status}: {row}"
        await asyncio.sleep(0.05)


async def set_version_state(conn: Conn, job: Job, state: str) -> None:
    """In the caller's transaction, which must be in the job's workspace."""
    cur = await conn.execute(
        "UPDATE ai.document_versions SET state = %s WHERE id = %s", (state, job.version_id)
    )
    assert cur.rowcount == 1


def indexing(job: Job) -> Activate:
    """The last step of a successful job: the version becomes searchable."""

    async def activate(conn: Conn) -> None:
        await set_version_state(conn, job, "indexed")

    return activate


# --- How a job ends --------------------------------------------------------------------


@pytest.mark.parametrize(
    ("error", "config", "status", "error_code", "state"),
    [
        (None, JOB_CONFIG, "completed", None, "indexed"),
        (
            RetryableJobError(JobErrorCode.INTERNAL_ERROR),
            JOB_CONFIG,
            "retry_wait",
            "internal_error",
            "indexing",
        ),
        (
            FinalJobError(JobErrorCode.INTERNAL_ERROR),
            JOB_CONFIG,
            "failed",
            "internal_error",
            "failed",
        ),
        (ValueError("x"), ONE_ATTEMPT, "dead", "internal_error", "failed"),
    ],
    ids=["completed", "retry_wait", "failed", "dead"],
)
async def test_job_and_version_end_in_the_expected_state(
    database_settings: DatabaseSettings,
    service: Conn,
    db: Conn,
    tmp_path: Path,
    error: Exception | None,
    config: QueueConfig,
    status: str,
    error_code: str | None,
    state: str,
) -> None:
    v, job_id = await seed_job(service, config=config)

    async def process(conn: Conn, job: Job) -> Activate:
        # The handler's own connection is ready for the job's workspace.
        async with workspace_transaction(conn, job.workspace_id):
            await set_version_state(conn, job, "indexing")
        if error is not None:
            raise error
        return indexing(job)

    handler = FunctionHandler(process)
    async with running_worker(database_settings, handler, tmp_path):
        row = await wait_for_status(db, job_id, status)

    assert [job.id for job in handler.jobs] == [job_id]
    assert row["attempts"] == 1
    assert row["error_code"] == error_code
    assert row["error_message"] == (None if error is None else JobErrorCode.INTERNAL_ERROR.message)
    assert (row["finished_at"] is None) == (status == "retry_wait")
    assert await version_state(service, v) == state


async def test_error_in_activate_rolls_back_the_completion_and_its_writes(
    database_settings: DatabaseSettings, service: Conn, db: Conn, tmp_path: Path
) -> None:
    v, job_id = await seed_job(service)
    written: list[uuid.UUID] = []

    async def process(_: Conn, job: Job) -> Activate:
        async def activate(conn: Conn) -> None:
            await set_version_state(conn, job, "indexed")
            written.append(job.id)
            raise ValueError("x")

        return activate

    async with running_worker(database_settings, FunctionHandler(process), tmp_path):
        row = await wait_for_status(db, job_id, "retry_wait")

    assert written == [job_id]
    assert row["error_code"] == "internal_error"
    assert row["finished_at"] is None
    assert await version_state(service, v) == "pending"


async def bad_cast(conn: Conn) -> None:
    """A database error that quotes the value, as an error about document content would."""
    await conn.execute("SELECT %s::int", (SECRET,))


async def bad_value(_: Conn) -> None:
    raise ValueError(SECRET)


@pytest.mark.parametrize("fail", [bad_value, bad_cast], ids=["python", "database"])
@pytest.mark.parametrize("where", ["handler", "activate"])
async def test_exception_message_reaches_neither_the_row_nor_the_log(
    database_settings: DatabaseSettings,
    service: Conn,
    db: Conn,
    tmp_path: Path,
    caplog: pytest.LogCaptureFixture,
    fail: Callable[[Conn], Awaitable[None]],
    where: str,
) -> None:
    caplog.set_level(logging.DEBUG)
    _, job_id = await seed_job(service)
    messages: list[str] = []

    async def fail_and_record(conn: Conn) -> None:
        try:
            await fail(conn)
        except (ValueError, psycopg.Error) as exc:
            messages.append(str(exc))
            raise

    async def process(conn: Conn, _: Job) -> Activate:
        if where == "handler":
            await fail_and_record(conn)
        return fail_and_record

    async with running_worker(database_settings, FunctionHandler(process), tmp_path):
        row = await wait_for_status(db, job_id, "retry_wait")

    # The exception did carry the marker.
    assert len(messages) == 1
    assert SECRET in messages[0]
    assert row["error_message"] == JobErrorCode.INTERNAL_ERROR.message
    assert SECRET not in repr(row)
    assert f"job {job_id}: internal_error" in caplog.text
    assert SECRET not in caplog.text


# --- Leases ----------------------------------------------------------------------------


async def test_job_longer_than_its_lease_is_processed_once(
    database_settings: DatabaseSettings, service: Conn, db: Conn, tmp_path: Path
) -> None:
    v, job_id = await seed_job(service)

    async def process(_: Conn, job: Job) -> Activate:
        # A sleep: the behaviour under test is about elapsed time.
        await asyncio.sleep(1.75 * LEASE_S)
        return indexing(job)

    # One handler for both workers: it records every time the job was processed.
    handler = FunctionHandler(process)
    async with (
        running_worker(database_settings, handler, tmp_path / "a", backoff_s=SHORT_BACKOFF_S) as a,
        running_worker(database_settings, handler, tmp_path / "b", backoff_s=SHORT_BACKOFF_S) as b,
    ):
        row = await wait_for_status(db, job_id, "completed")
        # Both reapers were running, whichever worker got the job.
        assert a.is_ready()
        assert b.is_ready()

    assert len(handler.jobs) == 1
    assert row["attempts"] == 1
    assert await version_state(service, v) == "indexed"


async def test_lost_lease_cancels_the_handler_and_leaves_the_row_alone(
    database_settings: DatabaseSettings, service: Conn, db: Conn, tmp_path: Path
) -> None:
    v, job_id = await seed_job(service)
    started, cancelled = asyncio.Event(), asyncio.Event()

    async def process(_: Conn, job: Job) -> Activate:
        started.set()
        try:
            await asyncio.sleep(NO_HANG_S)
        except asyncio.CancelledError:
            cancelled.set()
            raise
        return indexing(job)

    async with running_worker(database_settings, FunctionHandler(process), tmp_path):
        await asyncio.wait_for(started.wait(), NO_HANG_S)
        # As if the reaper took the job back and another worker claimed it.
        await db.execute(
            "UPDATE ai.ingestion_jobs SET lease_token = gen_random_uuid(),"
            " locked_by = 'another-worker', locked_until = now() + interval '1 hour',"
            " attempts = attempts + 1 WHERE id = %s",
            (job_id,),
        )
        taken_over = await job_row(db, job_id)
        assert taken_over["status"] == "processing"
        await asyncio.wait_for(cancelled.wait(), NO_HANG_S)

    # The worker has ended, so nothing it still had to write is missing here.
    assert await job_row(db, job_id) == taken_over
    assert await version_state(service, v) == "pending"


async def test_worker_without_a_handler_reaps_but_does_not_claim(
    database_settings: DatabaseSettings,
    service: Conn,
    db: Conn,
    connect_worker: Callable[[], Awaitable[Conn]],
    tmp_path: Path,
) -> None:
    _, expired = await seed_job(service)
    crashed = await connect_worker()
    claimed = await queue.claim(crashed, worker_id="crashed", config=JOB_CONFIG)
    assert claimed is not None
    await db.execute(
        "UPDATE ai.ingestion_jobs SET locked_until = now() - interval '1 second' WHERE id = %s",
        (expired,),
    )
    _, queued = await seed_job(service)

    async with running_worker(database_settings, None, tmp_path, backoff_s=SHORT_BACKOFF_S) as h:
        row = await wait_for_status(db, expired, "retry_wait")
        # Past the backoff: both jobs are due, and still nobody claims them.
        await asyncio.sleep(3 * SHORT_BACKOFF_S)
        assert h.is_ready()

    assert row["error_code"] == LEASE_EXPIRED
    assert (await job_row(db, expired))["status"] == "retry_wait"
    assert (await job_row(db, queued))["status"] == "queued"


# --- Processes that end with a job -----------------------------------------------------


async def test_job_of_a_killed_worker_is_reaped_and_completed_by_another(
    database_settings: DatabaseSettings, service: Conn, db: Conn, tmp_path: Path
) -> None:
    v, job_id = await seed_job(service)

    async with blocking_process(
        database_settings, tmp_path / "killed", job_id, shutdown_timeout_s=5
    ) as process:
        process.send(signal.SIGKILL)
        assert await process.wait_for_exit() == -signal.SIGKILL
    row = await job_row(db, job_id)
    assert (row["status"], row["attempts"]) == ("processing", 1)

    async def finish(_: Conn, job: Job) -> Activate:
        return indexing(job)

    handler = FunctionHandler(finish)
    async with running_worker(
        database_settings, handler, tmp_path / "second", backoff_s=SHORT_BACKOFF_S
    ):
        row = await wait_for_status(db, job_id, "completed")

    assert row["attempts"] == 2
    assert [(job.id, job.attempts) for job in handler.jobs] == [(job_id, 2)]
    assert await version_state(service, v) == "indexed"


@pytest.mark.parametrize(
    ("config", "status", "state"),
    [(JOB_CONFIG, "retry_wait", "pending"), (ONE_ATTEMPT, "dead", "failed")],
    ids=["attempts-left", "last-attempt"],
)
async def test_sigterm_gives_the_running_job_back(
    database_settings: DatabaseSettings,
    service: Conn,
    db: Conn,
    tmp_path: Path,
    config: QueueConfig,
    status: str,
    state: str,
) -> None:
    v, job_id = await seed_job(service, config=config)

    async with blocking_process(
        database_settings, tmp_path, job_id, shutdown_timeout_s=0.5
    ) as process:
        process.send(signal.SIGTERM)
        assert await process.wait_for_exit() == 0, process.output

    row = await job_row(db, job_id)
    assert row["status"] == status
    assert row["error_code"] == "worker_shutdown"
    assert row["error_message"] == JobErrorCode.WORKER_SHUTDOWN.message
    assert (row["finished_at"] is None) == (status == "retry_wait")
    assert await version_state(service, v) == state
