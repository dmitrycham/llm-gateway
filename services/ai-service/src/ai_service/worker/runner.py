"""The worker process: claim loop, heartbeat, reaper loop and shutdown.

One job at a time per process; run more replicas for more. The process holds one polling
connection. The reaper, every heartbeat, the handler and the end of a job each open a
connection of their own: they are rare next to the length of a job, and a broken
connection then needs no repair.

A database error never ends the process. The loops log it and try again with a backoff,
and a job whose end could not be written is left to the reaper.
"""

import asyncio
import logging
import os
import signal
import socket
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager, suppress
from typing import Any, Final

import psycopg
from opentelemetry import trace
from opentelemetry.trace import Span, SpanKind, Status, StatusCode, TracerProvider
from psycopg import AsyncConnection

from ai_service import queue
from ai_service.db import workspace_transaction
from ai_service.queue import Job
from ai_service.request_context import is_valid_request_id, new_request_id, request_id_var
from ai_service.telemetry import context_from_traceparent
from ai_service.worker.handler import (
    Activate,
    Conn,
    FinalJobError,
    JobError,
    JobErrorCode,
    JobHandler,
    describe_exception,
)
from ai_service.worker.health import ALIVE_INTERVAL_S, HealthFiles
from ai_service.worker.settings import WorkerSettings

logger = logging.getLogger(__name__)

# Time limit of one database step (connect, claim, heartbeat, the end of a job), so a dead
# TCP connection cannot hang a loop. When it cuts off a running query, psycopg may take
# another 10s to cancel it. Part of the shutdown budget: see compose.yaml and the Helm chart
# (_helpers.tpl).
DB_TIMEOUT_S: Final = 10.0
# How long a cancelled handler may take to clean up. Also part of the shutdown budget.
CANCEL_TIMEOUT_S: Final = 10.0
# A reaper pass may wait 2s for each dead job whose version row is locked.
REAP_TIMEOUT_S: Final = 60.0
BACKOFF_FIRST_S: Final = 1.0
BACKOFF_MAX_S: Final = 30.0

# What an unreachable or restarting database raises. OSError includes TimeoutError.
DB_ERRORS: Final = (psycopg.Error, OSError)

SPAN_NAME: Final = "index job"
# The span attribute with the outcome of an attempt: the new status of the job row, or one of
# the two below.
JOB_STATUS_ATTRIBUTE: Final = "job.status"
STATUS_LEASE_LOST: Final = "lease_lost"
# The end could not be written, so the reaper decides.
STATUS_UNKNOWN: Final = "unknown"


class _LeaseLostError(Exception):
    """Rolls back the ending transaction: the job belongs to another claim."""


class _Backoff:
    def __init__(self) -> None:
        self._next = BACKOFF_FIRST_S

    def next(self) -> float:
        delay = self._next
        self._next = min(2 * delay, BACKOFF_MAX_S)
        return delay

    def reset(self) -> None:
        self._next = BACKOFF_FIRST_S


class Worker:
    """Runs until ``stop`` is set. Without a handler it only reaps and claims nothing."""

    def __init__(
        self,
        settings: WorkerSettings,
        handler: JobHandler | None,
        *,
        stop: asyncio.Event,
        health: HealthFiles,
        tracer_provider: TracerProvider | None = None,
    ) -> None:
        """Without a ``tracer_provider``, the spans go to the global one."""
        self._settings = settings
        self._queue_config = settings.queue_config
        self._handler = handler
        self._stop = stop
        self._health = health
        self._tracer = trace.get_tracer(__name__, tracer_provider=tracer_provider)
        self._worker_id = f"{socket.gethostname()}:{os.getpid()}"
        # A cancelled handler that does not end holds the claim loop, and only a restart
        # helps: the alive file is then left to go stale.
        self._handler_stuck = False

    async def run(self) -> None:
        self._health.start()
        async with asyncio.TaskGroup() as group:
            alive = group.create_task(self._alive_loop())
            reaper = group.create_task(self._reap_loop())
            claims = (
                None
                if self._handler is None
                else group.create_task(self._claim_loop(self._handler))
            )
            logger.info(
                "worker %s started%s",
                self._worker_id,
                "" if claims else "; no job handler, so it only runs the reaper",
            )
            stopped = group.create_task(self._stop.wait())
            if claims is not None:
                await asyncio.wait({claims, stopped}, return_when=asyncio.FIRST_COMPLETED)
                if not self._stop.is_set():
                    # The group ignores a task that ends as cancelled. Without this, the
                    # worker would stay live and ready but never claim again.
                    raise RuntimeError("the claim loop ended before the shutdown")
            await stopped
            logger.info("worker %s is stopping", self._worker_id)
            # A cancelled reaper pass rolls back; another worker or the next start repeats it.
            reaper.cancel()
            if claims is not None:
                # Not `await claims`: the group already collects its exception.
                await asyncio.wait({claims})
            alive.cancel()
        logger.info("worker %s stopped", self._worker_id)

    # --- Loops -------------------------------------------------------------------------

    async def _alive_loop(self) -> None:
        while True:
            if not self._handler_stuck:
                self._health.touch_alive()
            await asyncio.sleep(ALIVE_INTERVAL_S)

    async def _reap_loop(self) -> None:
        """Also decides readiness: it is the one loop that runs with and without jobs."""
        backoff = _Backoff()
        while True:
            try:
                async with asyncio.timeout(REAP_TIMEOUT_S), self._connect() as conn:
                    result = await queue.reap(conn, config=self._queue_config)
            except DB_ERRORS as exc:
                self._health.set_ready(False)
                delay = backoff.next()
                logger.warning("reaper: next try in %.0fs: %s", delay, _db_error(exc))
            else:
                self._health.set_ready(True)
                backoff.reset()
                delay = self._settings.worker_reap_interval_s
                if result.retried or result.dead:
                    logger.warning(
                        "reaper: expired leases: %d to retry, %d dead", result.retried, result.dead
                    )
            await asyncio.sleep(delay)

    async def _claim_loop(self, handler: JobHandler) -> None:
        backoff = _Backoff()
        while not self._stop.is_set():
            try:
                async with self._connect() as conn:
                    await self._claim_jobs(conn, handler, backoff)
            except DB_ERRORS as exc:
                delay = backoff.next()
                logger.warning("claim: next try in %.0fs: %s", delay, _db_error(exc))
                await self._pause(delay)

    async def _claim_jobs(self, conn: Conn, handler: JobHandler, backoff: _Backoff) -> None:
        loop = asyncio.get_running_loop()
        while not self._stop.is_set():
            # Read before the claim, so the local deadline is never later than the real one.
            claimed_at = loop.time()
            async with asyncio.timeout(DB_TIMEOUT_S):
                job = await queue.claim(conn, worker_id=self._worker_id, config=self._queue_config)
            backoff.reset()
            if job is None:
                await self._pause(self._settings.worker_poll_interval_s)
            else:
                await self._run_job(handler, job, claimed_at)

    async def _pause(self, delay_s: float) -> None:
        """Sleep, but wake up at once on shutdown."""
        with suppress(TimeoutError):
            async with asyncio.timeout(delay_s):
                await self._stop.wait()

    @asynccontextmanager
    async def _connect(self) -> AsyncIterator[Conn]:
        # autocommit: every transaction is an explicit block, so a connection never stays
        # idle in a transaction, and queue.claim, heartbeat and reap find it idle.
        async with asyncio.timeout(DB_TIMEOUT_S):
            conn = await AsyncConnection.connect(
                self._settings.database_url, autocommit=True, application_name="ai-worker"
            )
        try:
            yield conn
        finally:
            await conn.close()

    # --- One job -----------------------------------------------------------------------

    async def _run_job(self, handler: JobHandler, job: Job, claimed_at: float) -> None:
        """Run one attempt in the context of the upload: its trace and its request ID.

        Both are set before the attempt creates its tasks, because a task copies the context
        when it is created.
        """
        request_id = job.request_id
        if request_id is None or not is_valid_request_id(request_id):
            request_id = new_request_id()
        token = request_id_var.set(request_id)
        try:
            with self._tracer.start_as_current_span(
                SPAN_NAME,
                context=context_from_traceparent(job.traceparent),
                kind=SpanKind.CONSUMER,
                attributes={
                    "job.id": str(job.id),
                    "job.attempt": job.attempts,
                    "workspace_id": str(job.workspace_id),
                    "document_id": str(job.document_id),
                    "version_id": str(job.version_id),
                },
                # By default the span stores an exception's message and stack trace, and a
                # message can quote the document (ai_service.worker.handler).
                record_exception=False,
                set_status_on_exception=False,
            ) as span:
                await self._run_attempt(handler, job, claimed_at, request_id, span)
        finally:
            request_id_var.reset(token)

    async def _run_attempt(
        self, handler: JobHandler, job: Job, claimed_at: float, request_id: str, span: Span
    ) -> None:
        """Run the handler while the lease holds, then write the result.

        Handler exceptions never leave this method: the claim loop logs the message of a
        database error, and the message of a handler error must not reach the log.
        """
        logger.info(
            "job %s: started: request %s, trace %s, workspace %s, version %s, attempt %d of %d",
            job.id,
            request_id,
            _trace_id(span),
            job.workspace_id,
            job.version_id,
            job.attempts,
            job.max_attempts,
        )
        work = asyncio.create_task(self._process(handler, job))
        lease = asyncio.create_task(self._keep_lease(job, claimed_at))
        stop = asyncio.create_task(self._stop.wait())
        interrupted = False
        try:
            await asyncio.wait({work, lease, stop}, return_when=asyncio.FIRST_COMPLETED)
            if not work.done() and not lease.done():
                timeout_s = self._settings.worker_shutdown_timeout_s
                logger.info("job %s: shutdown, %.0fs left to finish", job.id, timeout_s)
                await asyncio.wait(
                    {work, lease}, timeout=timeout_s, return_when=asyncio.FIRST_COMPLETED
                )
                interrupted = not work.done() and not lease.done()
            lease_lost = lease.done()
        finally:
            # The heartbeat stops before the job ends (see ai_service.queue).
            still_running = await _cancel(work, lease, stop)

        if work in still_running:
            logger.error(
                "job %s: the handler still runs %.0fs after its cancellation",
                job.id,
                CANCEL_TIMEOUT_S,
            )
        if lease_lost:
            # Raises if the heartbeat task failed on a bug rather than lost the lease.
            lease.result()
            logger.warning("job %s: lease lost, its result is dropped", job.id)
            _set_outcome(span, STATUS_LEASE_LOST, STATUS_LEASE_LOST)
            if work in still_running:
                await self._wait_for_stuck_handler(work)
            return

        fallback = JobErrorCode.WORKER_SHUTDOWN if interrupted else JobErrorCode.INTERNAL_ERROR
        if work in still_running:
            # Only on shutdown. Give the job back without waiting: the handler ends with the
            # process, at the latest when the grace period is over.
            await self._record_error(job, TimeoutError(), fallback, span)
            return
        try:
            activate = work.result()
        except (KeyboardInterrupt, SystemExit):
            raise
        except BaseException as exc:
            # CancelledError (ours or the handler's own), and errors outside Exception, such
            # as the panic of a Rust extension.
            await self._record_error(job, exc, fallback, span)
        else:
            await self._complete(job, activate, span)

    async def _wait_for_stuck_handler(self, work: asyncio.Task[Activate]) -> None:
        """Claim nothing while the old handler runs, and let the liveness probe fail."""
        stop = asyncio.create_task(self._stop.wait())
        self._handler_stuck = True
        try:
            await asyncio.wait({work, stop}, return_when=asyncio.FIRST_COMPLETED)
        finally:
            stop.cancel()
        self._handler_stuck = not work.done()

    async def _process(self, handler: JobHandler, job: Job) -> Activate:
        async with self._connect() as conn:
            return await handler.process(conn, job)

    async def _keep_lease(self, job: Job, claimed_at: float) -> None:
        """Send heartbeats; return when the lease is lost."""
        loop = asyncio.get_running_loop()
        expires_at = claimed_at + self._settings.queue_lease_s
        while True:
            await asyncio.sleep(self._settings.queue_heartbeat_s)
            sent_at = loop.time()
            try:
                async with asyncio.timeout(DB_TIMEOUT_S), self._connect() as conn:
                    held = await queue.heartbeat(conn, job, config=self._queue_config)
            except DB_ERRORS as exc:
                logger.warning("job %s: heartbeat failed: %s", job.id, _db_error(exc))
                # The lease may be over and the job claimed again by now. Without an answer
                # from the database, stop; fencing covers the time until then.
                if loop.time() >= expires_at:
                    return
                continue
            if not held:
                return
            expires_at = sent_at + self._settings.queue_lease_s

    @asynccontextmanager
    async def _ending(self, job: Job) -> AsyncIterator[Conn]:
        """The transaction that ends the job, in the job's workspace."""
        async with (
            asyncio.timeout(DB_TIMEOUT_S),
            self._connect() as conn,
            workspace_transaction(conn, job.workspace_id),
        ):
            yield conn

    async def _complete(self, job: Job, activate: Activate, span: Span) -> None:
        try:
            async with self._ending(job) as conn:
                # First, before any write of activate: the lock order of ai_service.queue.
                if not await queue.complete(conn, job):
                    raise _LeaseLostError
                await activate(conn)
        except _LeaseLostError:
            logger.warning("job %s: lease lost, result rolled back", job.id)
            _set_outcome(span, STATUS_LEASE_LOST, STATUS_LEASE_LOST)
        except (KeyboardInterrupt, SystemExit):
            raise
        except BaseException as exc:
            if isinstance(exc, asyncio.CancelledError) and _is_being_cancelled():
                raise
            # Like the handler, activate may raise anything, its own CancelledError included.
            # If the commit did reach the database before the connection broke, the job is
            # no longer processing, and this changes nothing.
            await self._record_error(job, exc, JobErrorCode.INTERNAL_ERROR, span)
        else:
            logger.info("job %s: completed", job.id)
            _set_outcome(span, "completed")

    async def _record_error(
        self, job: Job, exc: BaseException, fallback: JobErrorCode, span: Span
    ) -> None:
        code = exc.code if isinstance(exc, JobError) else fallback
        logger.warning("job %s: %s: %s", job.id, code, describe_exception(exc))
        status: str | None
        try:
            async with self._ending(job) as conn:
                if isinstance(exc, FinalJobError):
                    ended = await queue.fail(conn, job, error_code=code, error_message=code.message)
                    status = "failed" if ended else None
                else:
                    status = await queue.retry(
                        conn,
                        job,
                        error_code=code,
                        error_message=code.message,
                        config=self._queue_config,
                    )
        except DB_ERRORS as db_exc:
            logger.error(
                "job %s: could not write the error, left to the reaper: %s",
                job.id,
                _db_error(db_exc),
            )
            _set_outcome(span, STATUS_UNKNOWN, code)
            return
        if status is None:
            logger.warning("job %s: lease lost, error not recorded", job.id)
            _set_outcome(span, STATUS_LEASE_LOST, STATUS_LEASE_LOST)
        else:
            logger.info("job %s: %s", job.id, status)
            _set_outcome(span, status, code)


def _set_outcome(span: Span, status: str, error: str | None = None) -> None:
    """``error`` is a ``JobErrorCode`` or ``lease_lost``, never the text of an exception."""
    span.set_attribute(JOB_STATUS_ATTRIBUTE, status)
    if error is not None:
        span.set_status(Status(StatusCode.ERROR, str(error)))


def _trace_id(span: Span) -> str:
    context = span.get_span_context()
    return trace.format_trace_id(context.trace_id) if context.is_valid else "-"


async def _cancel(*tasks: asyncio.Task[Any]) -> set[asyncio.Task[Any]]:
    """Cancel the tasks and wait for them; return those still running after the time limit."""
    for task in tasks:
        task.add_done_callback(_mark_exception_seen)
        task.cancel()
    _, still_running = await asyncio.wait(tasks, timeout=CANCEL_TIMEOUT_S)
    return still_running


def _mark_exception_seen(task: asyncio.Task[Any]) -> None:
    """asyncio would otherwise log the exception of a task that nobody awaits."""
    if not task.cancelled():
        task.exception()


def _is_being_cancelled() -> bool:
    """Whether a CancelledError was meant for this task, not raised by code it awaited."""
    task = asyncio.current_task()
    return task is not None and task.cancelling() > 0


def _db_error(exc: BaseException) -> str:
    """The message of an error from the worker's own queries, for the operator.

    Only for those: they hold no document data. Handler errors go through
    ``describe_exception``.
    """
    # libpq spreads a connection error over several lines; a log record stays on one.
    return f"{type(exc).__name__}: {' '.join(str(exc).split()) or 'no details'}"


_CALLBACK_ERROR: Final = "Exception in callback"


def _log_loop_error(_: asyncio.AbstractEventLoop, context: dict[str, Any]) -> None:
    # The default handler prints the traceback, with the exception's message.
    exc = context.get("exception")
    message = str(context.get("message", "error"))
    # In debug mode asyncio adds the callback's arguments, which can hold document text.
    if message.startswith(_CALLBACK_ERROR):
        message = _CALLBACK_ERROR
    logger.error(
        "event loop: %s: %s",
        message,
        "no exception" if exc is None else describe_exception(exc),
    )


async def serve(settings: WorkerSettings, handler: JobHandler | None) -> None:
    """Run a worker until SIGTERM or SIGINT."""
    loop = asyncio.get_running_loop()
    loop.set_exception_handler(_log_loop_error)
    stop = asyncio.Event()
    for signum in (signal.SIGTERM, signal.SIGINT):
        loop.add_signal_handler(signum, stop.set)
    await Worker(settings, handler, stop=stop, health=HealthFiles()).run()
