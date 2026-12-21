"""The indexing queue in ``ai.ingestion_jobs`` (ADR-002, spec §8.3).

A job moves through these statuses::

    queued -> processing -> completed
                         -> retry_wait -> processing ...   (retryable error, expired lease)
                         -> failed                         (final error)
                         -> dead                           (attempts == max_attempts)

The upload handler (``ai_service``) enqueues the job. A worker (``ai_worker``) claims it
under a lease and keeps the lease alive with heartbeats until it ends the job. Every status
change after the claim is fenced: it applies only while the row is ``processing`` and still
carries the claim's ``lease_token``. So a worker that lost its lease (the reaper took the
job back, and maybe another worker claimed it again) changes nothing. A function that
returns ``False`` or ``None`` has lost the lease, and the worker must stop the job at once.

Which transaction each call runs in:

- ``enqueue``, ``complete``, ``retry`` and ``fail`` run in the caller's transaction and
  never open their own. ``enqueue`` commits or rolls back with the version insert, and
  ``complete`` with the version activation (spec §8.2). ``retry`` and ``fail`` also mark
  the version ``failed`` when the job ends for good. ``ai.document_versions`` is under RLS,
  so they need ``workspace_transaction(conn, job.workspace_id)``.
- ``claim``, ``heartbeat`` and ``reap`` need an idle connection and open their own
  transactions. ``ai.ingestion_jobs`` is not under RLS, so a claim needs no workspace.
  The heartbeat runs on a connection of its own while the job is processed on another.

Ending a job: stop the heartbeat task first, and call ``complete``, ``retry`` or ``fail``
before any other write of the ending transaction. They lock the job row, and the reaper
locks the job row before the version row: a transaction that locks the version first can
deadlock with it. A heartbeat still running during the ending call waits for that row lock
and returns False once the job has ended; after the end that False is expected.
"""

import math
import re
import uuid
from collections.abc import Mapping
from dataclasses import dataclass
from datetime import timedelta
from typing import Final, Literal, LiteralString

from psycopg import AsyncConnection, errors
from psycopg.pq import TransactionStatus
from psycopg.rows import class_row, tuple_row

from ai_service.db import workspace_transaction

# The reaper's error code: the worker stopped heartbeating (crashed, hung or cut off).
LEASE_EXPIRED: Final = "lease_expired"
# Error messages are for diagnostics; a full stack trace does not belong in a row.
MAX_ERROR_MESSAGE_LENGTH: Final = 1000
MAX_BACKOFF_CAP: Final = timedelta(days=365)
# Far above any useful number of tries, and far below the integer column's limit.
MAX_ATTEMPTS: Final = 100
# Characters an error message cannot carry into the database (see _error).
_UNSTORABLE: Final = re.compile("[\x00\ud800-\udfff]")

# Every query below is a complete literal: no SQL is built from strings.
#
# Fencing (spec §8.3): a change after the claim ends with
#     WHERE id = %(id)s AND lease_token = %(lease_token)s AND status = 'processing'
# so it applies only while the row is still processing under this claim.
#
# Backoff: the delay before the next attempt is backoff_base * 2^(attempts - 1), at most
# backoff_cap. least() computes the product before it caps it, so the exponent stops at
# QueueConfig.backoff_max_exponent: the product then stays below 2 * backoff_cap, and a
# large max_attempts cannot overflow the interval type. No jitter: few jobs, and workers
# poll rather than wake together.
#
# The reaper skips rows that another transaction has locked (SKIP LOCKED): their owner is
# still changing them, and one stuck transaction must not stop the recovery of every other
# job.

_CLAIM: Final = """
WITH next AS (
    SELECT id
    FROM ai.ingestion_jobs
    WHERE status IN ('queued', 'retry_wait')
      AND run_after <= now()
      -- retry and the reaper end a job at max_attempts, so this only guards the CHECK.
      AND attempts < max_attempts
    ORDER BY created_at
    LIMIT 1
    FOR UPDATE SKIP LOCKED
)
UPDATE ai.ingestion_jobs j
SET status = 'processing',
    locked_by = %(worker_id)s,
    lease_token = gen_random_uuid(),
    -- clock_timestamp(), not now() (the transaction start): a claim that waited on a table
    -- lock still gets its full lease. The row itself never makes it wait (SKIP LOCKED).
    locked_until = clock_timestamp() + %(lease_duration)s,
    heartbeat_at = clock_timestamp(),
    attempts = j.attempts + 1
FROM next
WHERE j.id = next.id
RETURNING j.id, j.workspace_id, j.document_id, j.version_id, j.kind, j.attempts,
          j.max_attempts, j.lease_token, j.traceparent, j.request_id
"""

# The heartbeat locks its row first (_HEARTBEAT_LOCK), then extends the lease from
# clock_timestamp(). An UPDATE computes its new values before it waits on a row lock, and
# recomputes them only if the lock holder changed the row; after a holder that only locked
# it (a reaper that rolled back), the deadline would count from before the wait. now() is
# no better: it is the start of the transaction.
_HEARTBEAT_LOCK: Final = """
SELECT 1
FROM ai.ingestion_jobs
WHERE id = %(id)s AND lease_token = %(lease_token)s AND status = 'processing'
FOR UPDATE
"""

_HEARTBEAT: Final = """
UPDATE ai.ingestion_jobs
SET locked_until = clock_timestamp() + %(lease_duration)s,
    heartbeat_at = clock_timestamp()
WHERE id = %(id)s AND lease_token = %(lease_token)s AND status = 'processing'
"""

_COMPLETE: Final = """
UPDATE ai.ingestion_jobs
SET status = 'completed',
    finished_at = now(),
    error_code = NULL,
    error_message = NULL
WHERE id = %(id)s AND lease_token = %(lease_token)s AND status = 'processing'
"""

# The row's own attempts decide between another try and the end, so a stale Job object
# cannot keep a job alive past max_attempts.
_RETRY: Final = """
UPDATE ai.ingestion_jobs
SET status = CASE WHEN attempts >= max_attempts THEN 'dead' ELSE 'retry_wait' END,
    run_after = CASE
        WHEN attempts >= max_attempts THEN run_after
        -- clock_timestamp(): the caller's transaction may have started long before.
        ELSE clock_timestamp() + least(%(backoff_cap)s::interval,
                           %(backoff_base)s::interval
                           * power(2, least(attempts - 1, %(backoff_max_exponent)s)))
    END,
    finished_at = CASE WHEN attempts >= max_attempts THEN now() END,
    error_code = %(error_code)s,
    error_message = %(error_message)s
WHERE id = %(id)s AND lease_token = %(lease_token)s AND status = 'processing'
RETURNING status
"""

_FAIL: Final = """
UPDATE ai.ingestion_jobs
SET status = 'failed',
    finished_at = now(),
    error_code = %(error_code)s,
    error_message = %(error_message)s
WHERE id = %(id)s AND lease_token = %(lease_token)s AND status = 'processing'
"""

# FOR UPDATE rechecks the condition on the newest row version, so a heartbeat that
# committed after this statement's snapshot keeps its job.
_REAP_RETRY: Final = """
WITH expired AS (
    SELECT id
    FROM ai.ingestion_jobs
    WHERE status = 'processing' AND locked_until < now() AND attempts < max_attempts
    FOR UPDATE SKIP LOCKED
)
UPDATE ai.ingestion_jobs j
SET status = 'retry_wait',
    -- clock_timestamp(), not now(): a reaper that waited on a table lock still gives the
    -- job its full backoff. Which jobs expired is still judged at the start (now()).
    run_after = clock_timestamp()
                + least(%(backoff_cap)s::interval,
                        %(backoff_base)s::interval
                        * power(2, least(j.attempts - 1, %(backoff_max_exponent)s))),
    error_code = %(error_code)s,
    error_message = %(error_message)s
FROM expired
WHERE j.id = expired.id
"""

_REAP_SELECT_DEAD: Final = """
SELECT id, workspace_id, version_id, lease_token
FROM ai.ingestion_jobs
WHERE status = 'processing' AND locked_until < now() AND attempts >= max_attempts
"""

# Rechecks the expiry and the token seen by the SELECT: a heartbeat that came in between
# keeps the job, and a second reaper finds nothing left to do.
_REAP_DEAD: Final = """
WITH expired AS (
    SELECT id
    FROM ai.ingestion_jobs
    WHERE id = %(id)s AND lease_token = %(lease_token)s AND status = 'processing'
      AND locked_until < now()
    FOR UPDATE SKIP LOCKED
)
UPDATE ai.ingestion_jobs j
SET status = 'dead',
    finished_at = now(),
    error_code = %(error_code)s,
    error_message = %(error_message)s
FROM expired
WHERE j.id = expired.id
"""

# The dead-job path skips a locked job row, but must then lock the version row. Another
# transaction (an upload, a purge) may hold it: wait a little, then leave the job for the
# next pass instead of stalling every other dead job behind it.
_REAP_VERSION_LOCK_TIMEOUT: Final = "SET LOCAL lock_timeout = '2s'"

# Only a version that is still waiting for this job. An indexed or superseded version keeps
# its state: it is already searchable, or replaced.
_MARK_VERSION_FAILED: Final = (
    "UPDATE ai.document_versions SET state = 'failed'"
    " WHERE id = %s AND workspace_id = %s AND state IN ('pending', 'indexing')"
)


@dataclass(frozen=True)
class QueueConfig:
    """Lease and retry settings. The worker reads them in ``ai_service.worker.settings``."""

    lease_duration: timedelta = timedelta(minutes=5)
    heartbeat_interval: timedelta = timedelta(seconds=30)
    max_attempts: int = 5
    backoff_base: timedelta = timedelta(seconds=10)
    backoff_cap: timedelta = timedelta(minutes=10)

    def __post_init__(self) -> None:
        durations = {
            "lease_duration": self.lease_duration,
            "heartbeat_interval": self.heartbeat_interval,
            "backoff_base": self.backoff_base,
            "backoff_cap": self.backoff_cap,
        }
        for name, value in durations.items():
            if value <= timedelta(0):
                raise ValueError(f"{name} must be positive, got {value}")
        if self.max_attempts < 1:
            raise ValueError(f"max_attempts must be at least 1, got {self.max_attempts}")
        if self.max_attempts > MAX_ATTEMPTS:
            raise ValueError(
                f"max_attempts must be at most {MAX_ATTEMPTS}, got {self.max_attempts}"
            )
        # One late heartbeat must not cost the lease.
        if 2 * self.heartbeat_interval > self.lease_duration:
            raise ValueError("heartbeat_interval must be at most half of lease_duration")
        if self.backoff_base > self.backoff_cap:
            raise ValueError("backoff_base must not exceed backoff_cap")
        # 2 * backoff_cap must fit PostgreSQL's interval (see backoff_max_exponent); a year
        # is far above any sensible wait and far below that limit.
        if self.backoff_cap > MAX_BACKOFF_CAP:
            raise ValueError(f"backoff_cap must be at most {MAX_BACKOFF_CAP}")

    @property
    def backoff_max_exponent(self) -> int:
        """The smallest k with backoff_base * 2^k >= backoff_cap.

        A larger exponent cannot change the capped delay, so the SQL stops there and the
        uncapped product stays below 2 * backoff_cap.
        """
        return math.ceil(math.log2(self.backoff_cap / self.backoff_base))


@dataclass(frozen=True)
class Job:
    """A claimed job and the lease that every later call is fenced by."""

    id: uuid.UUID
    workspace_id: uuid.UUID
    document_id: uuid.UUID
    version_id: uuid.UUID
    kind: str
    attempts: int
    max_attempts: int
    lease_token: uuid.UUID
    # From the transaction that created the job (ADR-011), as stored: maybe missing or invalid.
    traceparent: str | None = None
    request_id: str | None = None


@dataclass(frozen=True)
class ReapResult:
    retried: int
    dead: int


@dataclass(frozen=True)
class _ExpiredJob:
    id: uuid.UUID
    workspace_id: uuid.UUID
    version_id: uuid.UUID
    lease_token: uuid.UUID


async def enqueue[Row](
    conn: AsyncConnection[Row],
    *,
    workspace_id: uuid.UUID,
    document_id: uuid.UUID,
    version_id: uuid.UUID,
    config: QueueConfig,
    traceparent: str | None = None,
    request_id: str | None = None,
) -> uuid.UUID:
    """Add an index job for the version in the caller's transaction; return its id.

    ``traceparent`` and ``request_id`` are the caller's context. Every attempt of the job
    continues it.
    """
    _require_transaction(conn, "enqueue")
    # uuid4, not the UUIDv7 the spec recommends: uuid.uuid7 needs Python 3.14, and the
    # claim orders by created_at, not by id.
    job_id = uuid.uuid4()
    await conn.execute(
        "INSERT INTO ai.ingestion_jobs"
        " (id, workspace_id, document_id, version_id, max_attempts, traceparent, request_id)"
        " VALUES (%s, %s, %s, %s, %s, %s, %s)",
        (
            job_id,
            workspace_id,
            document_id,
            version_id,
            config.max_attempts,
            traceparent,
            request_id,
        ),
    )
    return job_id


async def claim[Row](
    conn: AsyncConnection[Row], *, worker_id: str, config: QueueConfig
) -> Job | None:
    """Claim the oldest due job under a new lease, or return None if there is none.

    ``worker_id`` is stored in ``locked_by`` for diagnostics only.
    """
    _require_idle(conn, "claim")
    async with conn.transaction(), conn.cursor(row_factory=class_row(Job)) as cur:
        await cur.execute(_CLAIM, {"worker_id": worker_id, "lease_duration": config.lease_duration})
        return await cur.fetchone()


async def heartbeat[Row](conn: AsyncConnection[Row], job: Job, *, config: QueueConfig) -> bool:
    """Extend the lease by ``lease_duration``. False: the lease is lost, stop the job."""
    _require_idle(conn, "heartbeat")
    async with conn.transaction():
        if await _rowcount(conn, _HEARTBEAT_LOCK, _lease(job)) != 1:
            return False
        params = {**_lease(job), "lease_duration": config.lease_duration}
        return await _rowcount(conn, _HEARTBEAT, params) == 1


async def complete[Row](conn: AsyncConnection[Row], job: Job) -> bool:
    """Mark the job completed in the caller's transaction. False: the lease is lost.

    It does not touch the version: activation (spec §8.2) runs in the same transaction and
    must roll back when this returns False.
    """
    _require_transaction(conn, "complete")
    return await _rowcount(conn, _COMPLETE, _lease(job)) == 1


async def retry[Row](
    conn: AsyncConnection[Row],
    job: Job,
    *,
    error_code: str,
    error_message: str,
    config: QueueConfig,
) -> Literal["retry_wait", "dead"] | None:
    """Schedule another attempt after a retryable error, or end the job at max_attempts.

    Runs in ``workspace_transaction(conn, job.workspace_id)``: a dead job marks its version
    failed. Returns the new status, or None when the lease is lost.
    """
    _require_transaction(conn, "retry")
    await _require_job_workspace(conn, job, "retry")
    params = {
        **_lease(job),
        **_error(error_code, error_message),
        **_backoff(config),
    }
    async with conn.cursor(row_factory=tuple_row) as cur:
        await cur.execute(_RETRY, params)
        row = await cur.fetchone()
    if row is None:
        return None
    status: Literal["retry_wait", "dead"] = row[0]
    if status == "dead":
        await _mark_version_failed(conn, job.version_id, job.workspace_id)
    return status


async def fail[Row](
    conn: AsyncConnection[Row], job: Job, *, error_code: str, error_message: str
) -> bool:
    """End the job after a final error and mark its version failed. False: lease lost.

    Runs in ``workspace_transaction(conn, job.workspace_id)``.
    """
    _require_transaction(conn, "fail")
    await _require_job_workspace(conn, job, "fail")
    if await _rowcount(conn, _FAIL, {**_lease(job), **_error(error_code, error_message)}) != 1:
        return False
    await _mark_version_failed(conn, job.version_id, job.workspace_id)
    return True


async def reap[Row](conn: AsyncConnection[Row], *, config: QueueConfig) -> ReapResult:
    """Take back jobs whose lease expired: retry them, or end them at max_attempts.

    A dead job marks its version failed. That needs the job's workspace for RLS, so each
    dead job gets a transaction of its own; the retries are one statement. A dead job whose
    version row stays locked for 2 seconds is left for the next pass.
    """
    _require_idle(conn, "reap")
    error = _error(LEASE_EXPIRED, "lease expired: the worker stopped sending heartbeats")
    async with conn.transaction():
        retried = await _rowcount(
            conn,
            _REAP_RETRY,
            {**error, **_backoff(config)},
        )
        async with conn.cursor(row_factory=class_row(_ExpiredJob)) as cur:
            await cur.execute(_REAP_SELECT_DEAD)
            expired = await cur.fetchall()

    dead = 0
    for job in expired:
        ended = False
        try:
            async with workspace_transaction(conn, job.workspace_id):
                await conn.execute(_REAP_VERSION_LOCK_TIMEOUT)
                params = {"id": job.id, "lease_token": job.lease_token, **error}
                if await _rowcount(conn, _REAP_DEAD, params) == 1:
                    await _mark_version_failed(conn, job.version_id, job.workspace_id)
                    ended = True
        except errors.LockNotAvailable:
            # Rolled back: the job stays expired and the next reap tries it again.
            continue
        if ended:
            dead += 1
    return ReapResult(retried=retried, dead=dead)


def _lease(job: Job) -> dict[str, uuid.UUID]:
    return {"id": job.id, "lease_token": job.lease_token}


def _error(error_code: str, error_message: str) -> dict[str, str]:
    # An exception message may quote raw bytes of a broken document: NUL, which PostgreSQL
    # text cannot hold, or lone surrogates (from surrogateescape), which UTF-8 cannot
    # encode. Either would make the write fail and leave the error unrecorded.
    message = _UNSTORABLE.sub("\ufffd", error_message)[:MAX_ERROR_MESSAGE_LENGTH]
    return {"error_code": error_code, "error_message": message}


def _backoff(config: QueueConfig) -> dict[str, object]:
    return {
        "backoff_base": config.backoff_base,
        "backoff_cap": config.backoff_cap,
        "backoff_max_exponent": config.backoff_max_exponent,
    }


async def _rowcount[Row](
    conn: AsyncConnection[Row], query: LiteralString, params: Mapping[str, object]
) -> int:
    async with conn.cursor() as cur:
        await cur.execute(query, params)
        return cur.rowcount


async def _mark_version_failed[Row](
    conn: AsyncConnection[Row], version_id: uuid.UUID, workspace_id: uuid.UUID
) -> None:
    await conn.execute(_MARK_VERSION_FAILED, (version_id, workspace_id))


def _require_transaction[Row](conn: AsyncConnection[Row], name: str) -> None:
    status = conn.info.transaction_status
    if status != TransactionStatus.INTRANS:
        raise RuntimeError(f"{name} runs in the caller's open transaction, got {status.name}")


def _require_idle[Row](conn: AsyncConnection[Row], name: str) -> None:
    # Inside an open transaction conn.transaction() is only a savepoint: the claim or the
    # lease change would commit with the caller's work, or roll back with it.
    status = conn.info.transaction_status
    if status != TransactionStatus.IDLE:
        raise RuntimeError(f"{name} needs an idle connection, got {status.name}")


async def _require_job_workspace[Row](conn: AsyncConnection[Row], job: Job, name: str) -> None:
    # Under RLS, the version update in another workspace's transaction would match no row
    # and fail silently, leaving the version pending forever.
    async with conn.cursor(row_factory=tuple_row) as cur:
        await cur.execute(
            "SELECT coalesce(nullif(current_setting('app.workspace_id', true), '')::uuid = %s,"
            " false)",
            (job.workspace_id,),
        )
        row = await cur.fetchone()
    if row is None or row[0] is not True:
        raise RuntimeError(f"{name} needs workspace_transaction(conn, job.workspace_id)")
