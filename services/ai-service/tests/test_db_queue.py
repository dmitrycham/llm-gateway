"""The indexing queue (migration 000003, ai_service.queue) against PostgreSQL.

Marked `db`: `make test-db` runs them against the Compose PostgreSQL. The upload side
(documents, versions and enqueue) runs as ai_service inside workspace_transaction, the
worker side (claim, heartbeat, complete, retry, fail, reap) as ai_worker. Rows are read
and adjusted directly as migrator, the table's owner, on an autocommit connection:
ai.ingestion_jobs is not under RLS. Without the variables of db_settings.py they skip, or
fail under AI_SERVICE_TEST_REQUIRE_DB.

claim takes the next due job of any workspace, so every test starts and ends with an
empty ai.ingestion_jobs (the `empty_queue` fixture). Versions get fresh random ids.

A lease expires by moving locked_until into the past, and a job becomes due by moving
run_after. Only the tests about elapsed time (lock waits, a long transaction) sleep.
Times are compared with the database clock (now()), never with the test host's. A row
lock of another transaction comes from `locker`, a migrator transaction left open; the
connection under test gets lock_timeout = 1s, and for reap also statement_timeout = 1s
(its dead path has a 2s lock_timeout of its own and catches LockNotAvailable). So code
that waits for the lock instead of skipping the row fails fast instead of hanging.
"""

import asyncio
import os
import uuid
from collections.abc import AsyncIterator, Awaitable, Callable
from dataclasses import dataclass
from datetime import datetime, timedelta
from typing import Any, LiteralString

import psycopg
import pytest
from psycopg import errors, sql
from psycopg.pq import TransactionStatus
from psycopg.rows import dict_row

from ai_service import queue
from ai_service.db import workspace_transaction
from ai_service.queue import LEASE_EXPIRED, MAX_ERROR_MESSAGE_LENGTH, Job, QueueConfig, ReapResult
from db_rows import Conn, ConnectFactory, insert_document, insert_version
from db_settings import DatabaseSettings, load_database_settings

pytestmark = pytest.mark.db

CONFIG = QueueConfig(max_attempts=3)
WORKER_ID = "test-worker"
ERROR_CODE = "test_error"
ERROR_MESSAGE = "something went wrong"
# Slack for "about now() + delta": the statements of one test run within it.
TOLERANCE = timedelta(minutes=1)
# The tests about elapsed time (a lock wait, a long transaction) wait this long, and
# allow CLOCK_TOLERANCE, well below it: a time taken before the wait fails them.
WAIT_S = 1.5
CLOCK_TOLERANCE = timedelta(milliseconds=500)
# clock_timestamp() is read once per column, so locked_until and heartbeat_at of one
# statement may be microseconds apart.
SAME_STATEMENT = timedelta(milliseconds=1)
# Awaiting a call that waited on a lock: far more than any wait the code allows (reap's is
# 2s per locked version) means it hangs.
NO_HANG_S = 15.0


@dataclass(frozen=True)
class Version:
    workspace_id: uuid.UUID
    document_id: uuid.UUID
    version_id: uuid.UUID


@pytest.fixture
def database_settings() -> DatabaseSettings:
    return load_database_settings(os.environ)


@pytest.fixture
async def service(database_settings: DatabaseSettings) -> AsyncIterator[Conn]:
    """An ai_service connection: the upload side."""
    conn = await psycopg.AsyncConnection.connect(database_settings.url)
    yield conn
    await conn.close()


@pytest.fixture
async def connect_worker(database_settings: DatabaseSettings) -> AsyncIterator[ConnectFactory]:
    """Open ai_worker connections; all of them are closed after the test."""
    opened: list[Conn] = []

    async def open_connection() -> Conn:
        conn = await psycopg.AsyncConnection.connect(
            database_settings.worker_url, password=database_settings.worker_password
        )
        opened.append(conn)
        return conn

    yield open_connection
    for conn in opened:
        await conn.close()


@pytest.fixture
async def worker(connect_worker: ConnectFactory) -> Conn:
    return await connect_worker()


@pytest.fixture
async def db(database_settings: DatabaseSettings) -> AsyncIterator[Conn]:
    """migrator in autocommit: reads and adjusts job rows outside the code under test."""
    conn = await psycopg.AsyncConnection.connect(
        database_settings.migrator_url,
        password=database_settings.migrator_password,
        autocommit=True,
    )
    yield conn
    await conn.close()


@pytest.fixture(autouse=True)
async def empty_queue(db: Conn) -> AsyncIterator[None]:
    # claim is not scoped to a workspace: a job left by another test or run would be
    # claimed instead of this test's own.
    await db.execute("DELETE FROM ai.ingestion_jobs")
    yield
    await db.execute("DELETE FROM ai.ingestion_jobs")


@pytest.fixture
async def locker(database_settings: DatabaseSettings) -> AsyncIterator[Conn]:
    """migrator in a transaction left open, to hold row locks as another worker would.

    Rolled back after the test, before empty_queue's final DELETE (pytest tears fixtures
    down in reverse order, and the autouse one was set up first), so that never waits.
    """
    conn = await psycopg.AsyncConnection.connect(
        database_settings.migrator_url, password=database_settings.migrator_password
    )
    yield conn
    await conn.rollback()
    await conn.close()


# --- Setup helpers ---------------------------------------------------------------------


async def seed_version(service: Conn, *, state: str = "pending") -> Version:
    v = Version(uuid.uuid4(), uuid.uuid4(), uuid.uuid4())
    async with workspace_transaction(service, v.workspace_id):
        await insert_document(service, document_id=v.document_id, workspace_id=v.workspace_id)
        await insert_version(
            service,
            version_id=v.version_id,
            document_id=v.document_id,
            workspace_id=v.workspace_id,
            state=state,
        )
    return v


async def enqueue(service: Conn, v: Version, config: QueueConfig = CONFIG) -> uuid.UUID:
    async with workspace_transaction(service, v.workspace_id):
        return await queue.enqueue(
            service,
            workspace_id=v.workspace_id,
            document_id=v.document_id,
            version_id=v.version_id,
            config=config,
        )


async def seed_job(
    service: Conn, *, state: str = "pending", config: QueueConfig = CONFIG
) -> tuple[Version, uuid.UUID]:
    v = await seed_version(service, state=state)
    return v, await enqueue(service, v, config)


async def claim(worker: Conn, config: QueueConfig = CONFIG) -> Job:
    job = await queue.claim(worker, worker_id=WORKER_ID, config=config)
    assert job is not None, "no job was claimed"
    return job


async def retry(
    worker: Conn, job: Job, *, message: str = ERROR_MESSAGE, config: QueueConfig = CONFIG
) -> str | None:
    async with workspace_transaction(worker, job.workspace_id):
        return await queue.retry(
            worker, job, error_code=ERROR_CODE, error_message=message, config=config
        )


async def fail(worker: Conn, job: Job, *, message: str = ERROR_MESSAGE) -> bool:
    async with workspace_transaction(worker, job.workspace_id):
        return await queue.fail(worker, job, error_code=ERROR_CODE, error_message=message)


async def complete(worker: Conn, job: Job) -> bool:
    async with workspace_transaction(worker, job.workspace_id):
        return await queue.complete(worker, job)


async def job_row(db: Conn, job_id: uuid.UUID) -> dict[str, Any]:
    async with db.cursor(row_factory=dict_row) as cur:
        await cur.execute("SELECT * FROM ai.ingestion_jobs WHERE id = %s", (job_id,))
        row = await cur.fetchone()
    assert row is not None, f"job {job_id} does not exist"
    return row


async def job_count(db: Conn) -> int:
    cur = await db.execute("SELECT count(*) FROM ai.ingestion_jobs")
    row = await cur.fetchone()
    assert row is not None
    count: int = row[0]
    return count


async def version_state(service: Conn, v: Version) -> str:
    async with workspace_transaction(service, v.workspace_id):
        cur = await service.execute(
            "SELECT state FROM ai.document_versions WHERE id = %s", (v.version_id,)
        )
        row = await cur.fetchone()
    assert row is not None
    state: str = row[0]
    return state


async def offset_from_now(db: Conn, job_id: uuid.UUID, column: LiteralString) -> timedelta:
    """Return ``column - now()`` of the job row on the database clock."""
    cur = await db.execute(
        sql.SQL("SELECT {} - now() FROM ai.ingestion_jobs WHERE id = %s").format(
            sql.Identifier(column)
        ),
        (job_id,),
    )
    row = await cur.fetchone()
    assert row is not None
    assert row[0] is not None, f"{column} is NULL"
    offset: timedelta = row[0]
    return offset


def assert_about(offset: timedelta, expected: timedelta) -> None:
    """The timestamp was set to now() + expected by a statement at most TOLERANCE ago."""
    assert expected - TOLERANCE < offset <= expected


def assert_same_statement(difference: timedelta, expected: timedelta) -> None:
    """Two clock_timestamp() values of one statement: expected apart, give or take µs."""
    assert abs(difference - expected) <= SAME_STATEMENT, difference


async def db_clock(db: Conn) -> datetime:
    """The database's current time; reads no table, so a table lock does not block it."""
    cur = await db.execute("SELECT clock_timestamp()")
    row = await cur.fetchone()
    assert row is not None
    clock: datetime = row[0]
    return clock


async def update_job(db: Conn, job_id: uuid.UUID, assignment: LiteralString) -> None:
    cur = await db.execute(
        sql.SQL("UPDATE ai.ingestion_jobs SET {} WHERE id = %s").format(sql.SQL(assignment)),
        (job_id,),
    )
    assert cur.rowcount == 1


async def expire_lease(db: Conn, job_id: uuid.UUID) -> None:
    await update_job(db, job_id, "locked_until = now() - interval '1 second'")


async def make_due(db: Conn, job_id: uuid.UUID) -> None:
    await update_job(db, job_id, "run_after = now() - interval '1 second'")


async def set_attempts(db: Conn, job_id: uuid.UUID, attempts: int) -> None:
    cur = await db.execute(
        "UPDATE ai.ingestion_jobs SET attempts = %s WHERE id = %s", (attempts, job_id)
    )
    assert cur.rowcount == 1


async def lock_jobs(locker: Conn, *job_ids: uuid.UUID) -> None:
    """Lock the job rows in locker's transaction and leave it open."""
    cur = await locker.execute(
        "SELECT id FROM ai.ingestion_jobs WHERE id = ANY(%s) FOR UPDATE", (list(job_ids),)
    )
    assert cur.rowcount == len(job_ids)
    assert locker.info.transaction_status == TransactionStatus.INTRANS


async def fail_fast_on_row_locks(conn: Conn) -> None:
    """A statement that waits for a row lock raises LockNotAvailable after 1s.

    A regression that waits instead of skipping then fails the test, instead of hanging
    it until the lock holder's teardown.
    """
    # SET, not SET LOCAL: it outlives the commit and holds for the session.
    await conn.execute("SET lock_timeout = '1s'")
    await conn.commit()
    cur = await conn.execute("SHOW lock_timeout")
    assert await cur.fetchone() == ("1s",)
    await conn.commit()


async def fail_reap_fast_on_row_locks(conn: Conn) -> None:
    """fail_fast_on_row_locks, plus statement_timeout = 1s for reap's dead path.

    That path sets its own SET LOCAL lock_timeout = '2s' (over the session's 1s) and
    treats LockNotAvailable as "try again next pass". A _REAP_DEAD that waited for the job
    row instead of skipping it would take that branch, and a "skips the locked row" test
    would still pass. The statement timeout fires first, with QueryCanceled, which reap
    does not catch. Not for the version-lock test: there reap's own 2s must decide.
    """
    await fail_fast_on_row_locks(conn)
    await conn.execute("SET statement_timeout = '1s'")
    await conn.commit()
    cur = await conn.execute("SHOW statement_timeout")
    assert await cur.fetchone() == ("1s",)
    await conn.commit()


async def lock_version(locker: Conn, v: Version) -> None:
    """Lock the version row in locker's transaction and leave it open.

    FORCE RLS binds migrator, the owner, too: the setting is needed to see the row.
    """
    await locker.execute("SELECT set_config('app.workspace_id', %s, true)", (str(v.workspace_id),))
    cur = await locker.execute(
        "SELECT id FROM ai.document_versions WHERE id = %s FOR UPDATE", (v.version_id,)
    )
    assert cur.rowcount == 1
    assert locker.info.transaction_status == TransactionStatus.INTRANS


# --- Role and RLS ----------------------------------------------------------------------


async def test_worker_role_is_ai_worker_without_rls_bypass(worker: Conn) -> None:
    cur = await worker.execute(
        "SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user"
    )
    # The other tests prove what ai_worker may do only if they really run as it.
    assert await cur.fetchone() == ("ai_worker", False, False)
    await worker.rollback()


async def test_ingestion_jobs_is_not_under_rls(db: Conn) -> None:
    cur = await db.execute(
        "SELECT relrowsecurity, relforcerowsecurity FROM pg_class"
        " WHERE oid = 'ai.ingestion_jobs'::regclass"
    )
    assert await cur.fetchone() == (False, False)


async def test_worker_reads_and_writes_jobs_without_workspace_setting(
    service: Conn, connect_worker: ConnectFactory, db: Conn
) -> None:
    v = await seed_version(service)
    job_id = uuid.uuid4()
    fresh = await connect_worker()

    async with fresh.transaction():
        cur = await fresh.execute("SELECT current_setting('app.workspace_id', true)")
        assert await cur.fetchone() == (None,)
        await fresh.execute(
            "INSERT INTO ai.ingestion_jobs (id, workspace_id, document_id, version_id,"
            " max_attempts) VALUES (%s, %s, %s, %s, 3)",
            (job_id, v.workspace_id, v.document_id, v.version_id),
        )
        cur = await fresh.execute("SELECT id FROM ai.ingestion_jobs WHERE id = %s", (job_id,))
        assert await cur.fetchall() == [(job_id,)]
        cur = await fresh.execute(
            "UPDATE ai.ingestion_jobs SET run_after = now() WHERE id = %s", (job_id,)
        )
        assert cur.rowcount == 1

    assert (await job_row(db, job_id))["status"] == "queued"
    async with fresh.transaction():
        cur = await fresh.execute("DELETE FROM ai.ingestion_jobs WHERE id = %s", (job_id,))
        assert cur.rowcount == 1
    assert await job_count(db) == 0


# --- enqueue ---------------------------------------------------------------------------


async def test_enqueue_inserts_a_queued_job(service: Conn, db: Conn) -> None:
    v, job_id = await seed_job(service, config=QueueConfig(max_attempts=7))

    row = await job_row(db, job_id)
    assert (row["workspace_id"], row["document_id"], row["version_id"]) == (
        v.workspace_id,
        v.document_id,
        v.version_id,
    )
    assert row["kind"] == "index"
    assert row["status"] == "queued"
    assert (row["attempts"], row["max_attempts"]) == (0, 7)
    assert row["lease_token"] is None
    assert row["locked_until"] is None
    assert row["finished_at"] is None
    assert row["error_code"] is None
    # Due at once.
    assert await offset_from_now(db, job_id, "run_after") <= timedelta(0)


async def test_enqueue_rolls_back_with_its_transaction(
    service: Conn, worker: Conn, db: Conn
) -> None:
    class BoomError(Exception):
        pass

    v = Version(uuid.uuid4(), uuid.uuid4(), uuid.uuid4())
    with pytest.raises(BoomError):
        async with workspace_transaction(service, v.workspace_id):
            await insert_document(service, document_id=v.document_id, workspace_id=v.workspace_id)
            await insert_version(
                service,
                version_id=v.version_id,
                document_id=v.document_id,
                workspace_id=v.workspace_id,
            )
            job_id = await queue.enqueue(
                service,
                workspace_id=v.workspace_id,
                document_id=v.document_id,
                version_id=v.version_id,
                config=CONFIG,
            )
            raise BoomError

    cur = await db.execute("SELECT count(*) FROM ai.ingestion_jobs WHERE id = %s", (job_id,))
    assert await cur.fetchone() == (0,)
    assert await queue.claim(worker, worker_id=WORKER_ID, config=CONFIG) is None


# --- claim -----------------------------------------------------------------------------


async def test_claim_returns_none_on_an_empty_queue(worker: Conn) -> None:
    assert await queue.claim(worker, worker_id=WORKER_ID, config=CONFIG) is None
    assert worker.info.transaction_status == TransactionStatus.IDLE


async def test_claim_sets_the_lease(service: Conn, worker: Conn, db: Conn) -> None:
    config = QueueConfig(lease_duration=timedelta(hours=2), max_attempts=4)
    v, job_id = await seed_job(service, config=config)

    job = await claim(worker, config)

    assert job == Job(
        id=job_id,
        workspace_id=v.workspace_id,
        document_id=v.document_id,
        version_id=v.version_id,
        kind="index",
        attempts=1,
        max_attempts=4,
        lease_token=job.lease_token,
    )
    # claim commits its own transaction: the row is processing for everyone else.
    assert worker.info.transaction_status == TransactionStatus.IDLE
    row = await job_row(db, job_id)
    assert row["status"] == "processing"
    assert row["attempts"] == 1
    assert row["lease_token"] == job.lease_token
    assert row["locked_by"] == WORKER_ID
    assert_same_statement(row["locked_until"] - row["heartbeat_at"], config.lease_duration)
    assert_about(await offset_from_now(db, job_id, "locked_until"), config.lease_duration)


async def test_claim_skips_a_job_that_is_not_due(service: Conn, worker: Conn, db: Conn) -> None:
    _, job_id = await seed_job(service)
    await update_job(db, job_id, "run_after = now() + interval '1 hour'")

    assert await queue.claim(worker, worker_id=WORKER_ID, config=CONFIG) is None
    assert (await job_row(db, job_id))["status"] == "queued"

    await make_due(db, job_id)
    assert (await claim(worker)).id == job_id


async def test_claim_takes_the_oldest_job_first(service: Conn, worker: Conn, db: Conn) -> None:
    _, newer = await seed_job(service)
    _, older = await seed_job(service)
    # Enqueued second but created first: the order is created_at, not insertion.
    await update_job(db, older, "created_at = created_at - interval '1 hour'")

    assert (await claim(worker)).id == older
    assert (await claim(worker)).id == newer
    assert await queue.claim(worker, worker_id=WORKER_ID, config=CONFIG) is None


async def test_claim_skips_a_job_that_used_all_attempts(
    service: Conn, worker: Conn, db: Conn
) -> None:
    _, job_id = await seed_job(service)
    # Not reachable through the queue code (retry and the reaper end such a job), but a
    # claim must not hit the attempts CHECK on it.
    await update_job(db, job_id, "status = 'retry_wait', attempts = max_attempts")

    assert await queue.claim(worker, worker_id=WORKER_ID, config=CONFIG) is None
    assert worker.info.transaction_status == TransactionStatus.IDLE


async def test_concurrent_claims_take_one_job_once(
    service: Conn, connect_worker: ConnectFactory, db: Conn
) -> None:
    _, job_id = await seed_job(service)
    a, b = await connect_worker(), await connect_worker()

    results = await asyncio.gather(
        queue.claim(a, worker_id="a", config=CONFIG),
        queue.claim(b, worker_id="b", config=CONFIG),
    )

    claimed = [job for job in results if job is not None]
    assert len(claimed) == 1, results
    assert claimed[0].id == job_id
    row = await job_row(db, job_id)
    assert row["attempts"] == 1
    assert row["lease_token"] == claimed[0].lease_token


async def test_concurrent_claims_take_different_jobs(
    service: Conn, connect_worker: ConnectFactory
) -> None:
    _, first = await seed_job(service)
    _, second = await seed_job(service)
    a, b = await connect_worker(), await connect_worker()

    results = await asyncio.gather(
        queue.claim(a, worker_id="a", config=CONFIG),
        queue.claim(b, worker_id="b", config=CONFIG),
    )

    assert None not in results, results
    assert {job.id for job in results if job is not None} == {first, second}


async def test_claim_skips_a_row_locked_by_another_transaction(
    service: Conn, worker: Conn, db: Conn, locker: Conn
) -> None:
    _, older = await seed_job(service)
    _, newer = await seed_job(service)
    await update_job(db, older, "created_at = created_at - interval '1 hour'")
    await fail_fast_on_row_locks(worker)
    await lock_jobs(locker, older)

    # The oldest due job is locked: the claim takes the next one instead of waiting.
    assert (await claim(worker)).id == newer
    # Only the locked job is left: nothing to claim, and no wait either.
    assert await queue.claim(worker, worker_id=WORKER_ID, config=CONFIG) is None
    assert worker.info.transaction_status == TransactionStatus.IDLE
    assert (await job_row(db, older))["status"] == "queued"

    # Released, it is claimable again.
    await locker.rollback()
    assert (await claim(worker)).id == older


async def test_claim_after_a_table_lock_wait_counts_the_lease_from_the_end_of_the_wait(
    service: Conn, worker: Conn, db: Conn, locker: Conn
) -> None:
    _, job_id = await seed_job(service)
    # Blocks every claim, which SKIP LOCKED (a row-level option) cannot skip.
    await locker.execute("LOCK TABLE ai.ingestion_jobs IN ACCESS EXCLUSIVE MODE")

    claiming = asyncio.create_task(queue.claim(worker, worker_id=WORKER_ID, config=CONFIG))
    # A sleep: the behaviour under test is about elapsed time.
    await asyncio.sleep(WAIT_S)
    assert not claiming.done(), "the claim did not wait for the table lock"
    released_at = await db_clock(db)
    await locker.rollback()

    job = await asyncio.wait_for(claiming, NO_HANG_S)
    assert job is not None
    assert job.id == job_id
    row = await job_row(db, job_id)
    # The claim's transaction began before released_at - WAIT_S; its lease starts after
    # the wait. With now() both would be about WAIT_S earlier.
    assert row["heartbeat_at"] >= released_at
    assert_same_statement(row["locked_until"] - row["heartbeat_at"], CONFIG.lease_duration)
    offset = await offset_from_now(db, job_id, "locked_until")
    assert CONFIG.lease_duration - CLOCK_TOLERANCE <= offset <= CONFIG.lease_duration


# --- Leases, heartbeat and the reaper --------------------------------------------------


async def test_expired_lease_is_reaped_and_reclaimed_under_a_new_token(
    service: Conn, connect_worker: ConnectFactory, db: Conn
) -> None:
    v, job_id = await seed_job(service)
    old_worker, new_worker = await connect_worker(), await connect_worker()
    old = await claim(old_worker)
    await expire_lease(db, job_id)

    assert await queue.reap(new_worker, config=CONFIG) == ReapResult(retried=1, dead=0)
    assert new_worker.info.transaction_status == TransactionStatus.IDLE
    row = await job_row(db, job_id)
    assert row["status"] == "retry_wait"
    assert row["error_code"] == LEASE_EXPIRED
    assert row["error_message"]
    assert row["finished_at"] is None
    # Backoff after attempt 1: backoff_base.
    assert_about(await offset_from_now(db, job_id, "run_after"), CONFIG.backoff_base)
    assert await queue.claim(new_worker, worker_id=WORKER_ID, config=CONFIG) is None

    await make_due(db, job_id)
    new = await claim(new_worker)
    assert new.id == job_id
    assert new.attempts == 2
    assert new.lease_token != old.lease_token

    # The old lease is fenced off: nothing it does changes the row.
    assert await queue.heartbeat(old_worker, old, config=CONFIG) is False
    assert await complete(old_worker, old) is False
    row = await job_row(db, job_id)
    assert row["status"] == "processing"
    assert row["lease_token"] == new.lease_token
    assert await version_state(service, v) == "pending"

    # The new lease is alive, and a heartbeat extends it.
    await update_job(db, job_id, "locked_until = now() + interval '1 second'")
    assert await queue.heartbeat(new_worker, new, config=CONFIG) is True
    assert new_worker.info.transaction_status == TransactionStatus.IDLE
    assert_about(await offset_from_now(db, job_id, "locked_until"), CONFIG.lease_duration)
    assert_about(await offset_from_now(db, job_id, "heartbeat_at"), timedelta(0))


async def test_live_lease_is_not_reaped(service: Conn, worker: Conn, db: Conn) -> None:
    _, job_id = await seed_job(service)
    job = await claim(worker)

    assert await queue.reap(worker, config=CONFIG) == ReapResult(retried=0, dead=0)

    row = await job_row(db, job_id)
    assert row["status"] == "processing"
    assert row["lease_token"] == job.lease_token
    assert await queue.heartbeat(worker, job, config=CONFIG) is True


async def test_reap_ends_job_at_max_attempts_as_dead(service: Conn, worker: Conn, db: Conn) -> None:
    v, job_id = await seed_job(service, config=QueueConfig(max_attempts=1))
    job = await claim(worker)
    await expire_lease(db, job_id)

    assert await queue.reap(worker, config=CONFIG) == ReapResult(retried=0, dead=1)

    assert worker.info.transaction_status == TransactionStatus.IDLE
    row = await job_row(db, job_id)
    assert row["status"] == "dead"
    assert row["finished_at"] is not None
    assert row["error_code"] == LEASE_EXPIRED
    assert await version_state(service, v) == "failed"
    assert await queue.heartbeat(worker, job, config=CONFIG) is False
    assert await queue.claim(worker, worker_id=WORKER_ID, config=CONFIG) is None
    # A second reaper finds nothing left to do.
    assert await queue.reap(worker, config=CONFIG) == ReapResult(retried=0, dead=0)


async def test_reap_handles_retries_and_dead_jobs_of_several_workspaces(
    service: Conn, worker: Conn, db: Conn
) -> None:
    v_retry, retried = await seed_job(service)
    v_dead_a, dead_a = await seed_job(service, config=QueueConfig(max_attempts=1))
    v_dead_b, dead_b = await seed_job(service, config=QueueConfig(max_attempts=1))
    v_live, live = await seed_job(service)
    for _ in range(4):
        await claim(worker)
    for job_id in (retried, dead_a, dead_b):
        await expire_lease(db, job_id)

    assert await queue.reap(worker, config=CONFIG) == ReapResult(retried=1, dead=2)

    statuses = {j: (await job_row(db, j))["status"] for j in (retried, dead_a, dead_b, live)}
    assert statuses == {
        retried: "retry_wait",
        dead_a: "dead",
        dead_b: "dead",
        live: "processing",
    }
    # Each dead job's version is in its own workspace, under RLS.
    assert await version_state(service, v_dead_a) == "failed"
    assert await version_state(service, v_dead_b) == "failed"
    assert await version_state(service, v_retry) == "pending"
    assert await version_state(service, v_live) == "pending"


# --- The reaper and locked rows ------------------------------------------------------


@pytest.mark.parametrize(
    ("max_attempts", "after_release"),
    [(3, ReapResult(retried=1, dead=0)), (1, ReapResult(retried=0, dead=1))],
    ids=["would-retry", "would-die"],
)
async def test_reap_skips_an_expired_job_whose_row_is_locked(
    service: Conn,
    worker: Conn,
    db: Conn,
    locker: Conn,
    max_attempts: int,
    after_release: ReapResult,
) -> None:
    v, job_id = await seed_job(service, config=QueueConfig(max_attempts=max_attempts))
    job = await claim(worker)
    await expire_lease(db, job_id)
    await fail_reap_fast_on_row_locks(worker)
    await lock_jobs(locker, job_id)

    assert await queue.reap(worker, config=CONFIG) == ReapResult(retried=0, dead=0)

    assert worker.info.transaction_status == TransactionStatus.IDLE
    row = await job_row(db, job_id)
    assert (row["status"], row["lease_token"]) == ("processing", job.lease_token)
    assert row["error_code"] is None
    assert row["finished_at"] is None
    assert await version_state(service, v) == "pending"

    # Released, the next reap takes it back.
    await locker.rollback()
    assert await queue.reap(worker, config=CONFIG) == after_release


async def test_reap_takes_back_other_expired_jobs_around_locked_ones(
    service: Conn, worker: Conn, db: Conn, locker: Conn
) -> None:
    v_locked_retry, locked_retry = await seed_job(service)
    v_locked_dead, locked_dead = await seed_job(service, config=QueueConfig(max_attempts=1))
    v_free_retry, free_retry = await seed_job(service)
    v_free_dead, free_dead = await seed_job(service, config=QueueConfig(max_attempts=1))
    jobs = (locked_retry, locked_dead, free_retry, free_dead)
    for _ in jobs:
        await claim(worker)
    for job_id in jobs:
        await expire_lease(db, job_id)
    await fail_reap_fast_on_row_locks(worker)
    await lock_jobs(locker, locked_retry, locked_dead)

    assert await queue.reap(worker, config=CONFIG) == ReapResult(retried=1, dead=1)

    statuses = {j: (await job_row(db, j))["status"] for j in jobs}
    assert statuses == {
        locked_retry: "processing",
        locked_dead: "processing",
        free_retry: "retry_wait",
        free_dead: "dead",
    }
    assert await version_state(service, v_locked_retry) == "pending"
    assert await version_state(service, v_locked_dead) == "pending"
    assert await version_state(service, v_free_retry) == "pending"
    assert await version_state(service, v_free_dead) == "failed"


async def test_reap_keeps_a_job_whose_heartbeat_is_in_flight(
    service: Conn, worker: Conn, connect_worker: ConnectFactory, db: Conn
) -> None:
    v, job_id = await seed_job(service)
    job = await claim(worker)
    await expire_lease(db, job_id)
    beating, reaper = await connect_worker(), await connect_worker()
    await fail_reap_fast_on_row_locks(reaper)
    # heartbeat's own statement, in a transaction that has not committed yet: its row
    # lock is held while the reaper runs.
    cur = await beating.execute(
        "UPDATE ai.ingestion_jobs SET locked_until = now() + %s, heartbeat_at = now()"
        " WHERE id = %s AND lease_token = %s AND status = 'processing'",
        (CONFIG.lease_duration, job.id, job.lease_token),
    )
    assert cur.rowcount == 1

    assert await queue.reap(reaper, config=CONFIG) == ReapResult(retried=0, dead=0)
    await beating.commit()
    # Committed, the lease is live again: still nothing to reap.
    assert await queue.reap(reaper, config=CONFIG) == ReapResult(retried=0, dead=0)

    row = await job_row(db, job_id)
    assert (row["status"], row["lease_token"]) == ("processing", job.lease_token)
    assert_about(await offset_from_now(db, job_id, "locked_until"), CONFIG.lease_duration)
    assert await version_state(service, v) == "pending"
    assert await queue.heartbeat(worker, job, config=CONFIG) is True


async def test_reap_after_a_table_lock_wait_gives_the_full_backoff(
    service: Conn, worker: Conn, db: Conn, locker: Conn
) -> None:
    _, job_id = await seed_job(service)
    await claim(worker)
    await expire_lease(db, job_id)
    # Blocks reap's first statement, which SKIP LOCKED (a row-level option) cannot skip.
    # No timeouts on worker: this test is about the wait.
    await locker.execute("LOCK TABLE ai.ingestion_jobs IN ACCESS EXCLUSIVE MODE")

    reaping = asyncio.create_task(queue.reap(worker, config=CONFIG))
    # A sleep: the behaviour under test is about elapsed time.
    await asyncio.sleep(WAIT_S)
    assert not reaping.done(), "reap did not wait for the table lock"
    released_at = await db_clock(db)
    await locker.rollback()

    assert await asyncio.wait_for(reaping, NO_HANG_S) == ReapResult(retried=1, dead=0)
    row = await job_row(db, job_id)
    assert row["status"] == "retry_wait"
    # Attempt 1: backoff_base, counted from after the wait. With now() it would count
    # from the reap transaction's start, about WAIT_S before released_at.
    assert row["run_after"] >= released_at + CONFIG.backoff_base
    assert_about(await offset_from_now(db, job_id, "run_after"), CONFIG.backoff_base)


async def test_reap_leaves_a_dead_job_whose_version_is_locked_for_the_next_pass(
    service: Conn, worker: Conn, db: Conn, locker: Conn
) -> None:
    dead_config = QueueConfig(max_attempts=1)
    v_locked, locked = await seed_job(service, config=dead_config)
    v_free_a, free_a = await seed_job(service, config=dead_config)
    v_free_b, free_b = await seed_job(service, config=dead_config)
    jobs = (locked, free_a, free_b)
    for _ in jobs:
        await claim(worker)
    for job_id in jobs:
        await expire_lease(db, job_id)
    token = (await job_row(db, locked))["lease_token"]
    await lock_version(locker, v_locked)

    # No lock_timeout of the test's own: reap must bound the wait itself. Two free jobs,
    # so whatever the loop order, a free job is still reaped after the locked one fails,
    # unless the locked one comes last.
    result = await asyncio.wait_for(queue.reap(worker, config=CONFIG), NO_HANG_S)

    assert result == ReapResult(retried=0, dead=2)
    assert worker.info.transaction_status == TransactionStatus.IDLE
    for job_id, v in ((free_a, v_free_a), (free_b, v_free_b)):
        assert (await job_row(db, job_id))["status"] == "dead"
        assert await version_state(service, v) == "failed"
    # The locked one rolled back whole: still processing and expired, version untouched.
    row = await job_row(db, locked)
    assert (row["status"], row["lease_token"]) == ("processing", token)
    assert row["finished_at"] is None
    assert row["error_code"] is None
    assert await offset_from_now(db, locked, "locked_until") < timedelta(0)
    assert await version_state(service, v_locked) == "pending"

    # Released, the next pass ends it.
    await locker.rollback()
    result = await asyncio.wait_for(queue.reap(worker, config=CONFIG), NO_HANG_S)
    assert result == ReapResult(retried=0, dead=1)
    row = await job_row(db, locked)
    assert row["status"] == "dead"
    assert row["error_code"] == LEASE_EXPIRED
    assert await version_state(service, v_locked) == "failed"


# The heartbeat may wait for the job row's lock (a reaper holding it while it waits for a
# version lock). The new deadline must count from when the heartbeat lands, not from when
# it started waiting.


# rollback: the lock holder changed nothing. commit-update: it committed a change of the
# row, so PostgreSQL re-evaluates the heartbeat's UPDATE on the new row version.
@pytest.mark.parametrize("release", ["rollback", "commit-update"])
async def test_heartbeat_after_a_lock_wait_counts_the_lease_from_the_end_of_the_wait(
    service: Conn, worker: Conn, db: Conn, locker: Conn, release: str
) -> None:
    _, job_id = await seed_job(service)
    job = await claim(worker)
    await lock_jobs(locker, job_id)

    beat = asyncio.create_task(queue.heartbeat(worker, job, config=CONFIG))
    # A sleep: the behaviour under test is about elapsed time.
    await asyncio.sleep(WAIT_S)
    assert not beat.done(), "the heartbeat did not wait for the row lock"
    if release == "rollback":
        await locker.rollback()
    else:
        cur = await locker.execute(
            "UPDATE ai.ingestion_jobs SET heartbeat_at = heartbeat_at WHERE id = %s", (job_id,)
        )
        assert cur.rowcount == 1
        await locker.commit()

    assert await asyncio.wait_for(beat, NO_HANG_S) is True
    # Read after the heartbeat returned, so its deadline is at most this + lease.
    offset = await offset_from_now(db, job_id, "locked_until")
    assert CONFIG.lease_duration - CLOCK_TOLERANCE <= offset <= CONFIG.lease_duration, (
        f"locked_until is now() + {offset}, expected about now() + {CONFIG.lease_duration}"
    )
    beat_offset = await offset_from_now(db, job_id, "heartbeat_at")
    assert -CLOCK_TOLERANCE <= beat_offset <= timedelta(0)


# --- retry -----------------------------------------------------------------------------


async def test_retry_below_max_attempts_schedules_another_attempt(
    service: Conn, worker: Conn, db: Conn
) -> None:
    v, job_id = await seed_job(service)
    job = await claim(worker)

    assert await retry(worker, job) == "retry_wait"

    row = await job_row(db, job_id)
    assert row["status"] == "retry_wait"
    assert row["finished_at"] is None
    assert (row["error_code"], row["error_message"]) == (ERROR_CODE, ERROR_MESSAGE)
    assert await offset_from_now(db, job_id, "run_after") > timedelta(0)
    assert await version_state(service, v) == "pending"
    # Not due yet; once due, the next attempt gets a new lease.
    assert await queue.claim(worker, worker_id=WORKER_ID, config=CONFIG) is None
    await make_due(db, job_id)
    again = await claim(worker)
    assert (again.id, again.attempts) == (job_id, 2)
    assert again.lease_token != job.lease_token


async def test_retry_late_in_a_long_transaction_counts_the_backoff_from_the_call(
    service: Conn, worker: Conn, db: Conn
) -> None:
    # A backoff shorter than the wait: counted from the transaction start, run_after
    # would already be in the past and the job due at once.
    config = QueueConfig(backoff_base=timedelta(seconds=1), backoff_cap=timedelta(minutes=10))
    _, job_id = await seed_job(service, config=config)
    job = await claim(worker, config)

    async with workspace_transaction(worker, job.workspace_id):
        # A sleep: the behaviour under test is about elapsed time.
        await asyncio.sleep(WAIT_S)
        cur = await worker.execute("SELECT clock_timestamp() - now()")
        row = await cur.fetchone()
        assert row is not None
        transaction_age: timedelta = row[0]
        # The setup is real: the transaction started well before the call.
        assert transaction_age >= timedelta(seconds=WAIT_S) - CLOCK_TOLERANCE
        status = await queue.retry(
            worker, job, error_code=ERROR_CODE, error_message=ERROR_MESSAGE, config=config
        )
    assert status == "retry_wait"

    # Read right after the commit: about backoff_base ahead, not backoff_base - WAIT_S.
    offset = await offset_from_now(db, job_id, "run_after")
    assert config.backoff_base - CLOCK_TOLERANCE <= offset <= config.backoff_base


@pytest.mark.parametrize(
    ("attempts", "expected"),
    [
        (1, timedelta(hours=1)),
        (2, timedelta(hours=2)),
        (3, timedelta(hours=3)),
        (6, timedelta(hours=3)),
    ],
    ids=["first", "doubled", "capped", "far-past-cap"],
)
async def test_retry_backoff_doubles_up_to_the_cap(
    service: Conn, worker: Conn, db: Conn, attempts: int, expected: timedelta
) -> None:
    config = QueueConfig(
        max_attempts=10, backoff_base=timedelta(hours=1), backoff_cap=timedelta(hours=3)
    )
    _, job_id = await seed_job(service, config=config)
    # The claim adds one.
    cur = await db.execute(
        "UPDATE ai.ingestion_jobs SET attempts = %s WHERE id = %s", (attempts - 1, job_id)
    )
    assert cur.rowcount == 1
    job = await claim(worker, config)
    assert job.attempts == attempts

    assert await retry(worker, job, config=config) == "retry_wait"

    assert_about(await offset_from_now(db, job_id, "run_after"), expected)


async def test_reap_backoff_uses_the_attempts_of_the_row(
    service: Conn, worker: Conn, db: Conn
) -> None:
    config = QueueConfig(
        max_attempts=10, backoff_base=timedelta(hours=1), backoff_cap=timedelta(hours=8)
    )
    _, job_id = await seed_job(service, config=config)
    await update_job(db, job_id, "attempts = 2")
    await claim(worker, config)
    await expire_lease(db, job_id)

    assert await queue.reap(worker, config=config) == ReapResult(retried=1, dead=0)

    # Attempt 3: base * 2^2.
    assert_about(await offset_from_now(db, job_id, "run_after"), timedelta(hours=4))


# 3h * 2^30 would overflow PostgreSQL's interval: the exponent must stop at the cap's
# (1 here), not at a fixed 30.
LARGE_BACKOFF = QueueConfig(
    backoff_base=timedelta(hours=3), backoff_cap=timedelta(hours=6), max_attempts=40
)


@pytest.mark.parametrize("attempts", [31, 32, 39])
async def test_retry_backoff_with_many_attempts_stays_at_the_cap(
    service: Conn, worker: Conn, db: Conn, attempts: int
) -> None:
    _, job_id = await seed_job(service, config=LARGE_BACKOFF)
    await set_attempts(db, job_id, attempts - 1)
    job = await claim(worker, LARGE_BACKOFF)
    assert job.attempts == attempts

    assert await retry(worker, job, config=LARGE_BACKOFF) == "retry_wait"

    assert_about(await offset_from_now(db, job_id, "run_after"), LARGE_BACKOFF.backoff_cap)


@pytest.mark.parametrize("attempts", [31, 32, 39])
async def test_reap_backoff_with_many_attempts_stays_at_the_cap(
    service: Conn, worker: Conn, db: Conn, attempts: int
) -> None:
    _, job_id = await seed_job(service, config=LARGE_BACKOFF)
    await set_attempts(db, job_id, attempts - 1)
    assert (await claim(worker, LARGE_BACKOFF)).attempts == attempts
    await expire_lease(db, job_id)

    assert await queue.reap(worker, config=LARGE_BACKOFF) == ReapResult(retried=1, dead=0)

    assert (await job_row(db, job_id))["status"] == "retry_wait"
    assert_about(await offset_from_now(db, job_id, "run_after"), LARGE_BACKOFF.backoff_cap)


async def test_retry_at_max_attempts_ends_job_as_dead(
    service: Conn, worker: Conn, db: Conn
) -> None:
    v, job_id = await seed_job(service, config=QueueConfig(max_attempts=1))
    job = await claim(worker)

    assert await retry(worker, job) == "dead"

    row = await job_row(db, job_id)
    assert row["status"] == "dead"
    assert row["finished_at"] is not None
    assert (row["error_code"], row["error_message"]) == (ERROR_CODE, ERROR_MESSAGE)
    assert await version_state(service, v) == "failed"
    assert await queue.claim(worker, worker_id=WORKER_ID, config=CONFIG) is None


async def test_retry_decides_by_the_rows_attempts_not_the_job_object(
    service: Conn, worker: Conn, db: Conn
) -> None:
    v, job_id = await seed_job(service)
    job = await claim(worker)
    assert job.attempts < job.max_attempts
    await update_job(db, job_id, "attempts = max_attempts")

    assert await retry(worker, job) == "dead"

    assert (await job_row(db, job_id))["status"] == "dead"
    assert await version_state(service, v) == "failed"


# --- fail ------------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("state", "expected"),
    [
        ("pending", "failed"),
        ("indexing", "failed"),
        # Already searchable, or replaced: a failed job does not take that back.
        ("indexed", "indexed"),
        ("superseded", "superseded"),
    ],
)
async def test_fail_ends_job_and_marks_a_waiting_version_failed(
    service: Conn, worker: Conn, db: Conn, state: str, expected: str
) -> None:
    v, job_id = await seed_job(service, state=state)
    job = await claim(worker)

    assert await fail(worker, job) is True

    row = await job_row(db, job_id)
    assert row["status"] == "failed"
    assert row["finished_at"] is not None
    assert (row["error_code"], row["error_message"]) == (ERROR_CODE, ERROR_MESSAGE)
    assert await version_state(service, v) == expected
    assert await queue.heartbeat(worker, job, config=CONFIG) is False


@pytest.mark.parametrize("state", ["pending", "indexing"])
async def test_dead_job_marks_a_waiting_version_failed(
    service: Conn, worker: Conn, state: str
) -> None:
    v, _ = await seed_job(service, state=state, config=QueueConfig(max_attempts=1))
    job = await claim(worker)

    assert await retry(worker, job) == "dead"

    assert await version_state(service, v) == "failed"


async def test_dead_job_keeps_an_indexed_version(service: Conn, worker: Conn) -> None:
    v, _ = await seed_job(service, state="indexed", config=QueueConfig(max_attempts=1))
    job = await claim(worker)

    assert await retry(worker, job) == "dead"

    assert await version_state(service, v) == "indexed"


# --- complete --------------------------------------------------------------------------


async def test_complete_ends_job_and_clears_the_earlier_error(
    service: Conn, worker: Conn, db: Conn
) -> None:
    v, job_id = await seed_job(service)
    first = await claim(worker)
    assert await retry(worker, first) == "retry_wait"
    await make_due(db, job_id)
    job = await claim(worker)

    assert await complete(worker, job) is True

    row = await job_row(db, job_id)
    assert row["status"] == "completed"
    assert row["finished_at"] is not None
    assert row["error_code"] is None
    assert row["error_message"] is None
    # Activation is the caller's business, in the same transaction.
    assert await version_state(service, v) == "pending"
    # The job is over: the lease is gone and a second complete changes nothing.
    assert await queue.heartbeat(worker, job, config=CONFIG) is False
    assert await complete(worker, job) is False


async def test_complete_rolls_back_with_the_callers_transaction(
    service: Conn, worker: Conn, db: Conn
) -> None:
    class BoomError(Exception):
        pass

    _, job_id = await seed_job(service)
    job = await claim(worker)

    with pytest.raises(BoomError):
        async with workspace_transaction(worker, job.workspace_id):
            assert await queue.complete(worker, job) is True
            raise BoomError

    row = await job_row(db, job_id)
    assert row["status"] == "processing"
    assert row["finished_at"] is None
    assert await queue.heartbeat(worker, job, config=CONFIG) is True


# --- Lost lease ------------------------------------------------------------------------


async def _retry_lost(worker: Conn, job: Job) -> object:
    return await retry(worker, job)


async def _fail_lost(worker: Conn, job: Job) -> object:
    return await fail(worker, job)


async def _complete_lost(worker: Conn, job: Job) -> object:
    return await complete(worker, job)


async def _heartbeat_lost(worker: Conn, job: Job) -> object:
    return await queue.heartbeat(worker, job, config=CONFIG)


type LeaseCall = Callable[[Conn, Job], Awaitable[object]]


@pytest.mark.parametrize(
    ("call", "lost"),
    [(_retry_lost, None), (_fail_lost, False), (_complete_lost, False), (_heartbeat_lost, False)],
    ids=["retry", "fail", "complete", "heartbeat"],
)
async def test_stale_lease_changes_neither_job_nor_version(
    service: Conn, connect_worker: ConnectFactory, db: Conn, call: LeaseCall, lost: object
) -> None:
    # max_attempts=1 would make a fenced-through retry end the job dead and fail the
    # version, so a broken fence shows in both.
    v, job_id = await seed_job(service, config=QueueConfig(max_attempts=2))
    old_worker, new_worker = await connect_worker(), await connect_worker()
    old = await claim(old_worker)
    await expire_lease(db, job_id)
    assert await queue.reap(new_worker, config=CONFIG) == ReapResult(retried=1, dead=0)
    await make_due(db, job_id)
    new = await claim(new_worker)
    before = await job_row(db, job_id)

    assert await call(old_worker, old) is lost

    assert await job_row(db, job_id) == before
    assert await version_state(service, v) == "pending"
    assert await queue.heartbeat(new_worker, new, config=CONFIG) is True


# --- Error messages --------------------------------------------------------------------


async def _retry_with(worker: Conn, job: Job, message: str) -> object:
    return await retry(worker, job, message=message)


async def _fail_with(worker: Conn, job: Job, message: str) -> object:
    return await fail(worker, job, message=message)


type ErrorCall = Callable[[Conn, Job, str], Awaitable[object]]


@pytest.mark.parametrize("call", [_retry_with, _fail_with], ids=["retry", "fail"])
@pytest.mark.parametrize("length", [MAX_ERROR_MESSAGE_LENGTH, MAX_ERROR_MESSAGE_LENGTH + 1, 5000])
async def test_error_message_is_cut_to_the_maximum_length(
    service: Conn, worker: Conn, db: Conn, call: ErrorCall, length: int
) -> None:
    _, job_id = await seed_job(service)
    job = await claim(worker)
    message = "".join(str(i % 10) for i in range(length))

    assert await call(worker, job, message) in ("retry_wait", True)

    stored = (await job_row(db, job_id))["error_message"]
    assert stored == message[:MAX_ERROR_MESSAGE_LENGTH]
    assert len(stored) == min(length, MAX_ERROR_MESSAGE_LENGTH)


@pytest.mark.parametrize("call", [_retry_with, _fail_with], ids=["retry", "fail"])
@pytest.mark.parametrize(
    ("message", "stored"),
    [
        ("before\x00after", "before\ufffdafter"),
        ("\x00\x00", "\ufffd\ufffd"),
        # Replaced, then cut: the stored text is still at most the maximum.
        ("\x00" * 1500, "\ufffd" * MAX_ERROR_MESSAGE_LENGTH),
    ],
    ids=["inside", "only-nul", "nul-and-truncated"],
)
async def test_nul_in_error_message_is_replaced(
    service: Conn, worker: Conn, db: Conn, call: ErrorCall, message: str, stored: str
) -> None:
    # PostgreSQL text cannot hold NUL: unreplaced, the write fails and loses the error.
    _, job_id = await seed_job(service)
    job = await claim(worker)

    assert await call(worker, job, message) in ("retry_wait", True)

    assert (await job_row(db, job_id))["error_message"] == stored


# A str that UTF-8 cannot encode: what bytes.decode(..., "surrogateescape") makes of an
# invalid byte (0xff becomes the lone surrogate U+DCFF).
SURROGATE_ESCAPED = b"bad \xff byte".decode("utf-8", "surrogateescape")
# One code point in a Python str (no surrogate pair), four bytes in UTF-8.
EMOJI = "\U0001f600"


@pytest.mark.parametrize("call", [_retry_with, _fail_with], ids=["retry", "fail"])
@pytest.mark.parametrize(
    ("message", "stored"),
    [
        (SURROGATE_ESCAPED, "bad \ufffd byte"),
        ("a\ud800b", "a\ufffdb"),
        ("\udfff", "\ufffd"),
        # A high and a low surrogate as two code points of a str are two unstorable
        # characters, not an emoji. Built with chr: the literal "\\ud83d\\ude00" can
        # compile to the one code point U+1F600.
        (chr(0xD83D) + chr(0xDE00), "\ufffd\ufffd"),
        ("nul\x00 and \udcff", "nul\ufffd and \ufffd"),
        ("\udcff" * 1500, "\ufffd" * MAX_ERROR_MESSAGE_LENGTH),
        # Valid Unicode is stored as is.
        (f"ошибка {EMOJI}", f"ошибка {EMOJI}"),
        # The limit counts code points: the emoji is the 1000th and is kept whole.
        ("a" * 999 + EMOJI + "tail", "a" * 999 + EMOJI),
    ],
    ids=[
        "surrogateescape",
        "lone-high",
        "lone-low",
        "surrogate-pair-in-str",
        "nul-and-surrogate",
        "surrogates-truncated",
        "valid-non-ascii-and-emoji",
        "emoji-at-the-limit",
    ],
)
async def test_unencodable_characters_in_error_message_are_replaced(
    service: Conn, worker: Conn, db: Conn, call: ErrorCall, message: str, stored: str
) -> None:
    # A lone surrogate cannot be sent as UTF-8: unreplaced, the write fails and loses the
    # error.
    _, job_id = await seed_job(service)
    job = await claim(worker)

    assert await call(worker, job, message) in ("retry_wait", True)

    assert (await job_row(db, job_id))["error_message"] == stored


# --- Guards ----------------------------------------------------------------------------


async def test_transactional_calls_refuse_an_idle_connection(
    service: Conn, worker: Conn, db: Conn
) -> None:
    v, job_id = await seed_job(service)
    job = await claim(worker)
    assert worker.info.transaction_status == TransactionStatus.IDLE

    with pytest.raises(RuntimeError, match="IDLE"):
        await queue.enqueue(
            service,
            workspace_id=v.workspace_id,
            document_id=v.document_id,
            version_id=v.version_id,
            config=CONFIG,
        )
    with pytest.raises(RuntimeError, match="IDLE"):
        await queue.complete(worker, job)
    with pytest.raises(RuntimeError, match="IDLE"):
        await queue.retry(worker, job, error_code="e", error_message="m", config=CONFIG)
    with pytest.raises(RuntimeError, match="IDLE"):
        await queue.fail(worker, job, error_code="e", error_message="m")

    assert await job_count(db) == 1
    row = await job_row(db, job_id)
    assert (row["status"], row["lease_token"]) == ("processing", job.lease_token)


async def test_own_transaction_calls_refuse_an_open_transaction(
    service: Conn, worker: Conn, db: Conn
) -> None:
    _, queued = await seed_job(service)
    _, claimed = await seed_job(service)
    job = await claim(worker)
    assert job.id in (queued, claimed)
    other = claimed if job.id == queued else queued
    await expire_lease(db, job.id)

    async with worker.transaction():
        with pytest.raises(RuntimeError, match="INTRANS"):
            await queue.claim(worker, worker_id=WORKER_ID, config=CONFIG)
        with pytest.raises(RuntimeError, match="INTRANS"):
            await queue.heartbeat(worker, job, config=CONFIG)
        with pytest.raises(RuntimeError, match="INTRANS"):
            await queue.reap(worker, config=CONFIG)

    # Nothing was claimed, extended or reaped.
    assert (await job_row(db, other))["status"] == "queued"
    row = await job_row(db, job.id)
    assert row["status"] == "processing"
    assert await offset_from_now(db, job.id, "locked_until") < timedelta(0)


async def _retry_guarded(worker: Conn, job: Job) -> object:
    return await queue.retry(worker, job, error_code="e", error_message="m", config=CONFIG)


async def _fail_guarded(worker: Conn, job: Job) -> object:
    return await queue.fail(worker, job, error_code="e", error_message="m")


@pytest.mark.parametrize("call", [_retry_guarded, _fail_guarded], ids=["retry", "fail"])
@pytest.mark.parametrize("scope", ["other-workspace", "no-workspace"])
async def test_retry_and_fail_refuse_a_transaction_of_another_workspace(
    service: Conn, worker: Conn, db: Conn, call: LeaseCall, scope: str
) -> None:
    v, job_id = await seed_job(service, config=QueueConfig(max_attempts=1))
    job = await claim(worker)

    # max_attempts=1: had the guard let them through, both would end the job and, under
    # RLS of the wrong workspace, silently leave the version pending.
    with pytest.raises(RuntimeError, match=r"workspace_transaction\(conn, job.workspace_id\)"):
        if scope == "other-workspace":
            async with workspace_transaction(worker, uuid.uuid4()):
                await call(worker, job)
        else:
            async with worker.transaction():
                await call(worker, job)

    assert worker.info.transaction_status == TransactionStatus.IDLE
    row = await job_row(db, job_id)
    assert (row["status"], row["lease_token"]) == ("processing", job.lease_token)
    assert await version_state(service, v) == "pending"


# --- One active job per version --------------------------------------------------------


async def _queued(worker: Conn, db: Conn, job_id: uuid.UUID) -> None:
    pass


async def _processing(worker: Conn, db: Conn, job_id: uuid.UUID) -> None:
    await claim(worker)


async def _retry_wait(worker: Conn, db: Conn, job_id: uuid.UUID) -> None:
    assert await retry(worker, await claim(worker)) == "retry_wait"


async def _completed(worker: Conn, db: Conn, job_id: uuid.UUID) -> None:
    assert await complete(worker, await claim(worker)) is True


async def _failed(worker: Conn, db: Conn, job_id: uuid.UUID) -> None:
    assert await fail(worker, await claim(worker)) is True


async def _dead(worker: Conn, db: Conn, job_id: uuid.UUID) -> None:
    await update_job(db, job_id, "max_attempts = 1")
    assert await retry(worker, await claim(worker)) == "dead"


type ToStatus = Callable[[Conn, Conn, uuid.UUID], Awaitable[None]]


@pytest.mark.parametrize(
    ("to_status", "status"),
    [(_queued, "queued"), (_processing, "processing"), (_retry_wait, "retry_wait")],
    ids=["queued", "processing", "retry_wait"],
)
async def test_second_active_job_for_a_version_is_rejected(
    service: Conn, worker: Conn, db: Conn, to_status: ToStatus, status: str
) -> None:
    v, job_id = await seed_job(service)
    await to_status(worker, db, job_id)
    assert (await job_row(db, job_id))["status"] == status

    with pytest.raises(errors.UniqueViolation, match="ingestion_jobs_one_active_per_version_idx"):
        await enqueue(service, v)

    assert await job_count(db) == 1


@pytest.mark.parametrize(
    ("to_status", "status"),
    [(_completed, "completed"), (_failed, "failed"), (_dead, "dead")],
    ids=["completed", "failed", "dead"],
)
async def test_new_job_for_a_version_is_allowed_after_the_last_one_ended(
    service: Conn, worker: Conn, db: Conn, to_status: ToStatus, status: str
) -> None:
    v, job_id = await seed_job(service)
    await to_status(worker, db, job_id)
    assert (await job_row(db, job_id))["status"] == status

    new_id = await enqueue(service, v)

    assert (await job_row(db, new_id))["status"] == "queued"
    assert (await claim(worker)).id == new_id


# --- Foreign keys ----------------------------------------------------------------------


@pytest.mark.parametrize("mismatch", ["workspace", "document", "version"])
async def test_job_must_carry_its_versions_own_workspace_and_document(
    service: Conn, worker: Conn, db: Conn, mismatch: str
) -> None:
    a = await seed_version(service)
    b = await seed_version(service)
    workspace_id = b.workspace_id if mismatch == "workspace" else a.workspace_id
    document_id = b.document_id if mismatch == "document" else a.document_id
    version_id = uuid.uuid4() if mismatch == "version" else a.version_id

    # The worker has no app.workspace_id: foreign key checks bypass RLS, so the only
    # reason to reject is the key itself.
    with pytest.raises(errors.ForeignKeyViolation):
        async with worker.transaction():
            await queue.enqueue(
                worker,
                workspace_id=workspace_id,
                document_id=document_id,
                version_id=version_id,
                config=CONFIG,
            )
    assert await job_count(db) == 0

    # Control: the version's own ids are accepted on the same connection.
    async with worker.transaction():
        await queue.enqueue(
            worker,
            workspace_id=a.workspace_id,
            document_id=a.document_id,
            version_id=a.version_id,
            config=CONFIG,
        )
    assert await job_count(db) == 1


# --- CHECK constraints -----------------------------------------------------------------

# A column value computed by the database, not a literal.
NOW = sql.SQL("now()")


@dataclass(frozen=True)
class RowCase:
    """Columns set on an otherwise valid queued job row (one change for a negative case)."""

    id: str
    columns: dict[str, object]


INVALID_ROWS = [
    RowCase("unknown-status", {"status": "paused"}),
    RowCase("unknown-kind", {"kind": "purge"}),
    RowCase("max-attempts-zero", {"max_attempts": 0}),
    RowCase("attempts-above-max", {"attempts": 4, "max_attempts": 3}),
    RowCase("attempts-negative", {"attempts": -1}),
    RowCase(
        "processing-without-lease-token",
        {"status": "processing", "locked_until": NOW},
    ),
    RowCase(
        "processing-without-locked-until",
        {"status": "processing", "lease_token": uuid.UUID(int=1)},
    ),
    RowCase("completed-without-finished-at", {"status": "completed"}),
    RowCase("failed-without-finished-at", {"status": "failed", "error_code": "e"}),
    RowCase("dead-without-finished-at", {"status": "dead", "error_code": "e"}),
    RowCase("queued-with-finished-at", {"finished_at": NOW}),
    RowCase("retry-wait-with-finished-at", {"status": "retry_wait", "finished_at": NOW}),
    RowCase("failed-without-error-code", {"status": "failed", "finished_at": NOW}),
    RowCase("dead-without-error-code", {"status": "dead", "finished_at": NOW}),
]

# The positive controls: each negative case above differs from one of these in one column.
VALID_ROWS = [
    RowCase("queued", {}),
    RowCase("max-attempts-one", {"max_attempts": 1, "attempts": 1}),
    RowCase(
        "processing",
        {"status": "processing", "lease_token": uuid.UUID(int=1), "locked_until": NOW},
    ),
    RowCase("retry-wait", {"status": "retry_wait", "error_code": "e"}),
    RowCase("completed", {"status": "completed", "finished_at": NOW}),
    RowCase("failed", {"status": "failed", "finished_at": NOW, "error_code": "e"}),
    RowCase("dead", {"status": "dead", "finished_at": NOW, "error_code": "e"}),
]


def _row_id(case: RowCase) -> str:
    return case.id


async def insert_job_row(conn: Conn, v: Version, columns: dict[str, object]) -> uuid.UUID:
    job_id = uuid.uuid4()
    row: dict[str, object] = {
        "id": job_id,
        "workspace_id": v.workspace_id,
        "document_id": v.document_id,
        "version_id": v.version_id,
        "max_attempts": 3,
        **columns,
    }
    values = [
        value if isinstance(value, sql.Composable) else sql.Literal(value) for value in row.values()
    ]
    await conn.execute(
        sql.SQL("INSERT INTO ai.ingestion_jobs ({}) VALUES ({})").format(
            sql.SQL(", ").join(map(sql.Identifier, row)), sql.SQL(", ").join(values)
        )
    )
    return job_id


@pytest.mark.parametrize("case", INVALID_ROWS, ids=_row_id)
async def test_check_constraint_rejects_invalid_row(
    service: Conn, worker: Conn, db: Conn, case: RowCase
) -> None:
    v = await seed_version(service)

    with pytest.raises(errors.CheckViolation):
        async with worker.transaction():
            await insert_job_row(worker, v, case.columns)

    assert await job_count(db) == 0


@pytest.mark.parametrize("case", VALID_ROWS, ids=_row_id)
async def test_check_constraints_accept_valid_row(
    service: Conn, worker: Conn, db: Conn, case: RowCase
) -> None:
    v = await seed_version(service)

    async with worker.transaction():
        job_id = await insert_job_row(worker, v, case.columns)

    assert (await job_row(db, job_id))["status"] == case.columns.get("status", "queued")
