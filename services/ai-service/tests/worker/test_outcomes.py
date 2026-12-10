"""How a job ends: what the worker writes, in which transaction, and what it never logs."""

import asyncio
import gc
import logging
from collections.abc import Awaitable, Callable

import psycopg
import pytest

from ai_service.queue import Job
from ai_service.worker.handler import (
    Activate,
    Conn,
    FinalJobError,
    JobErrorCode,
    RetryableJobError,
)
from ai_service.worker.health import HealthFiles
from ai_service.worker.runner import DB_TIMEOUT_S, Worker

from .conftest import LIMIT_S, RunWorker, make_settings
from .fakes import HANG, FakeDatabase, FakeHandler, make_job

SECRET = "secret-marker"  # noqa: S105
# Not the fallback code, so a test sees that the handler's own code is used.
OWN_CODE = JobErrorCode.WORKER_SHUTDOWN


def raising(error: BaseException) -> FakeHandler:
    async def process(_: Job) -> Activate:
        raise error

    return FakeHandler(process)


def succeeding(db: FakeDatabase) -> FakeHandler:
    async def process(_: Job) -> Activate:
        return db.activate

    return FakeHandler(process)


async def run_one_job(db: FakeDatabase, run_worker: RunWorker, handler: FakeHandler) -> Job:
    """Run the worker until it has ended the job and asked for the next one."""
    job = make_job()
    db.jobs.append(job)
    async with run_worker(handler):
        await db.until("claim", 2)
    assert handler.jobs == [job]
    return job


async def test_success_completes_before_activate_in_one_transaction(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    job = await run_one_job(db, run_worker, succeeding(db))

    assert db.ending() == ["complete", "activate", "commit"]
    complete, activate, commit = (db.only(n) for n in ("complete", "activate", "commit"))
    assert complete.job == job
    assert complete.transaction == activate.transaction == commit.transaction
    assert activate.workspace == str(job.workspace_id)


async def test_retryable_error_is_retried_with_its_code(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    job = await run_one_job(db, run_worker, raising(RetryableJobError(OWN_CODE)))

    assert db.ending() == ["retry", "commit"]
    retry = db.only("retry")
    assert retry.job == job
    assert (retry.error_code, retry.error_message) == (OWN_CODE, OWN_CODE.message)


async def test_final_error_fails_the_job_with_its_code(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    job = await run_one_job(db, run_worker, raising(FinalJobError(OWN_CODE)))

    assert db.ending() == ["fail", "commit"]
    fail = db.only("fail")
    assert fail.job == job
    assert (fail.error_code, fail.error_message) == (OWN_CODE, OWN_CODE.message)


@pytest.mark.parametrize(
    "error",
    # CancelledError: raised by the handler itself, while nobody cancelled the job.
    [ValueError("x"), TimeoutError(), psycopg.OperationalError("x"), asyncio.CancelledError()],
    ids=lambda error: type(error).__name__,
)
async def test_unknown_error_is_retried_as_internal_error(
    db: FakeDatabase, run_worker: RunWorker, error: BaseException
) -> None:
    await run_one_job(db, run_worker, raising(error))

    assert db.ending() == ["retry", "commit"]
    assert db.only("retry").error_code == "internal_error"
    assert db.only("retry").error_message == JobErrorCode.INTERNAL_ERROR.message


async def test_unreachable_database_for_the_handler_connection_is_retried(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    handler = succeeding(db)
    async with run_worker(handler, worker_reap_interval_s=3_600):
        # The claim loop and the reaper have connected: the next connection is the handler's.
        await db.until("claim")
        await db.until("reap")
        db.connects.then(psycopg.OperationalError("connection refused"))
        db.jobs.append(make_job())
        await db.until("claim", 3)

    assert handler.jobs == []
    assert db.ending() == ["retry", "commit"]
    assert db.only("retry").error_code == "internal_error"


@pytest.mark.parametrize(
    ("error", "ending", "code"),
    [
        (ValueError("x"), "retry", JobErrorCode.INTERNAL_ERROR),
        (psycopg.OperationalError("x"), "retry", JobErrorCode.INTERNAL_ERROR),
        (RetryableJobError(OWN_CODE), "retry", OWN_CODE),
        (FinalJobError(OWN_CODE), "fail", OWN_CODE),
    ],
    ids=["unknown", "database", "retryable", "final"],
)
async def test_error_in_activate_rolls_back_and_is_recorded(
    db: FakeDatabase, run_worker: RunWorker, error: Exception, ending: str, code: JobErrorCode
) -> None:
    db.activations.then(error)

    await run_one_job(db, run_worker, succeeding(db))

    assert db.ending() == ["complete", "activate", "rollback", ending, "commit"]
    # A new transaction: the first one is gone with everything activate wrote.
    assert db.only("rollback").transaction == db.only("complete").transaction
    assert db.only(ending).transaction == db.only("commit").transaction
    assert db.only(ending).transaction != db.only("complete").transaction
    assert db.only(ending).error_code == code


async def test_activate_that_hangs_is_cut_off_and_retried(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    db.activations.then(HANG)

    await run_one_job(db, run_worker, succeeding(db))

    assert db.ending() == ["complete", "activate", "rollback", "retry", "commit"]
    waited = db.only("retry").at - db.only("activate").at
    assert waited == pytest.approx(DB_TIMEOUT_S)


async def test_failed_commit_is_recorded_as_an_error(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    db.commits.then(psycopg.OperationalError("connection lost"))
    # The commit did reach the database: the job is no longer processing.
    db.retries.then(None)

    await run_one_job(db, run_worker, succeeding(db))

    assert db.ending() == ["complete", "activate", "rollback", "retry", "commit"]


async def test_lease_lost_at_complete_writes_nothing(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    db.completes.then(False)

    await run_one_job(db, run_worker, succeeding(db))

    assert db.ending() == ["complete", "rollback"]


@pytest.mark.parametrize(
    ("error", "ending"),
    [(ValueError("x"), "retry"), (FinalJobError(OWN_CODE), "fail")],
    ids=["retry", "fail"],
)
async def test_lease_lost_at_the_error_is_not_recorded_twice(
    db: FakeDatabase, run_worker: RunWorker, error: Exception, ending: str
) -> None:
    db.retries.then(None)
    db.fails.then(False)

    await run_one_job(db, run_worker, raising(error))

    assert db.ending() == [ending, "commit"]


@pytest.mark.parametrize("down", ["connect", "retry", "hang"])
async def test_database_error_at_the_end_of_a_job_does_not_stop_the_worker(
    db: FakeDatabase, run_worker: RunWorker, down: str
) -> None:
    lost, after = make_job(), make_job()
    db.jobs.extend([lost, after])

    async def process(job: Job) -> Activate:
        if job == after:
            return db.activate
        if down == "connect":
            db.connects.then(psycopg.OperationalError("connection refused"))
        elif down == "retry":
            db.retries.then(psycopg.OperationalError("server closed the connection"))
        else:
            db.retries.then(HANG)
        raise ValueError

    async with run_worker(FakeHandler(process), worker_reap_interval_s=3_600):
        await db.until("claim", 3)

    # The first job is left to the reaper, and the second one is processed as usual.
    assert db.only("complete").job == after
    assert db.ending()[-3:] == ["complete", "activate", "commit"]


async def test_error_of_a_group_member_raised_again_does_not_stop_the_worker(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    async def fails() -> None:
        raise ValueError(SECRET)

    async def process(_: Job) -> Activate:
        try:
            async with asyncio.TaskGroup() as group:
                group.create_task(fails())
        except ExceptionGroup as group_error:
            raise group_error.exceptions[0]  # noqa: B904
        return db.activate

    await run_one_job(db, run_worker, FakeHandler(process))

    assert db.ending() == ["retry", "commit"]
    assert db.only("retry").error_code == "internal_error"


async def test_activate_that_raises_its_own_cancellation_is_retried_and_the_worker_goes_on(
    db: FakeDatabase, run_worker: RunWorker
) -> None:
    first, second = make_job(), make_job()
    db.jobs.extend([first, second])

    async def activate_with_a_cancelled_task(conn: Conn) -> None:
        await db.activate(conn)
        task = asyncio.create_task(asyncio.sleep(HANG.seconds))
        task.cancel()
        # Raises CancelledError here, although nobody cancelled the worker.
        await task

    async def process(job: Job) -> Activate:
        return activate_with_a_cancelled_task if job == first else db.activate

    async with run_worker(FakeHandler(process)):
        await db.until("claim", 3)

    assert db.ending() == [
        *("complete", "activate", "rollback", "retry", "commit"),
        *("complete", "activate", "commit"),
    ]
    retry = db.only("retry")
    assert (retry.job, retry.error_code) == (first, "internal_error")
    assert [call.job for call in db.calls if call.name == "complete"] == [first, second]


async def test_cancelling_the_worker_during_activate_is_not_a_job_error(
    db: FakeDatabase, health: HealthFiles, caplog: pytest.LogCaptureFixture
) -> None:
    caplog.set_level(logging.DEBUG)
    db.jobs.append(make_job())
    db.activations.then(HANG)
    worker = Worker(make_settings(), succeeding(db), stop=asyncio.Event(), health=health)

    async with asyncio.timeout(LIMIT_S):
        running = asyncio.create_task(worker.run())
        await db.until("activate")
        # Inside the time limit of the transaction, which also cancels activate.
        await asyncio.sleep(DB_TIMEOUT_S / 2)
        running.cancel()
        await asyncio.wait({running})

    assert running.cancelled()
    assert db.ending() == ["complete", "activate", "rollback"]
    assert "internal_error" not in caplog.text


# --- Nothing of an exception message leaves the worker ---------------------------------


def plain() -> BaseException:
    return ValueError(SECRET)


def with_cause() -> BaseException:
    error = RetryableJobError(OWN_CODE)
    error.__cause__ = ValueError(SECRET)
    return error


def with_context() -> BaseException:
    error = RuntimeError("x")
    error.__context__ = ValueError(SECRET)
    return error


def in_group() -> BaseException:
    return ExceptionGroup("x", [ValueError(SECRET), RuntimeError("x")])


def database_error() -> BaseException:
    return psycopg.errors.InvalidTextRepresentation(f'invalid input syntax: "{SECRET}"')


def final_with_cause() -> BaseException:
    error = FinalJobError(OWN_CODE)
    error.__cause__ = ValueError(SECRET)
    return error


class PanicError(BaseException):
    """Not an Exception, like the panic of a Rust extension (PyO3)."""


def panic() -> BaseException:
    return PanicError(SECRET)


def panic_in_group() -> BaseException:
    return BaseExceptionGroup(SECRET, [PanicError(SECRET), ValueError(SECRET)])


LEAKS: list[Callable[[], BaseException]] = [
    plain,
    with_cause,
    with_context,
    in_group,
    database_error,
    final_with_cause,
    panic,
    panic_in_group,
]


async def assert_no_secret(db: FakeDatabase, caplog: pytest.LogCaptureFixture) -> None:
    # asyncio logs the exception of a forgotten task when the task is collected.
    gc.collect()
    await asyncio.sleep(0)
    # caplog.text holds the formatted records, tracebacks included.
    assert "job " in caplog.text
    assert SECRET not in caplog.text
    assert all(SECRET not in repr(vars(record)) for record in caplog.records)
    assert SECRET not in repr(db.calls)


@pytest.mark.parametrize("make_error", LEAKS, ids=lambda make: make.__name__)
@pytest.mark.parametrize("where", ["handler", "activate"])
async def test_exception_message_reaches_neither_log_nor_job(
    db: FakeDatabase,
    run_worker: RunWorker,
    caplog: pytest.LogCaptureFixture,
    make_error: Callable[[], BaseException],
    where: str,
) -> None:
    caplog.set_level(logging.DEBUG)
    caplog.set_level(logging.DEBUG, logger="asyncio")
    error = make_error()
    if where == "handler":
        handler = raising(error)
    else:
        handler = succeeding(db)
        db.activations.then(error)

    await run_one_job(db, run_worker, handler)

    # The error did go through the log and the job, as its type and its code.
    assert type(error).__name__ in caplog.text
    recorded = [call for call in db.calls if call.name in ("retry", "fail")]
    assert len(recorded) == 1
    assert recorded[0].error_message in {code.message for code in JobErrorCode}
    await assert_no_secret(db, caplog)


@pytest.mark.parametrize("make_error", [panic, panic_in_group], ids=lambda make: make.__name__)
@pytest.mark.parametrize("where", ["handler", "activate"])
async def test_error_outside_exception_is_retried_and_the_worker_goes_on(
    db: FakeDatabase, run_worker: RunWorker, make_error: Callable[[], BaseException], where: str
) -> None:
    first, second = make_job(), make_job()
    db.jobs.extend([first, second])
    error = make_error()
    if where == "activate":
        db.activations.then(error)

    async def process(job: Job) -> Activate:
        if where == "handler" and job == first:
            raise error
        return db.activate

    async with run_worker(FakeHandler(process)):
        await db.until("claim", 3)

    retry = db.only("retry")
    assert (retry.job, retry.error_code) == (first, "internal_error")
    assert retry.error_message == JobErrorCode.INTERNAL_ERROR.message
    assert db.ending()[-3:] == ["complete", "activate", "commit"]
    assert [call.job for call in db.calls if call.name == "complete"][-1] == second


async def lose_the_lease(db: FakeDatabase, _: asyncio.Event) -> None:
    db.heartbeats.then(False)


async def shut_down(_: FakeDatabase, stop: asyncio.Event) -> None:
    stop.set()


@pytest.mark.parametrize(
    ("interrupt", "ending"),
    [(lose_the_lease, []), (shut_down, ["retry", "commit"])],
    ids=["lease-lost", "shutdown"],
)
async def test_message_of_an_error_raised_on_cancellation_stays_hidden(
    db: FakeDatabase,
    run_worker: RunWorker,
    caplog: pytest.LogCaptureFixture,
    interrupt: Callable[[FakeDatabase, asyncio.Event], Awaitable[None]],
    ending: list[str],
) -> None:
    caplog.set_level(logging.DEBUG)

    started = asyncio.Event()

    async def process(_: Job) -> Activate:
        started.set()
        try:
            await asyncio.sleep(HANG.seconds)
        except asyncio.CancelledError:
            raise RuntimeError(SECRET) from None
        return db.activate

    db.jobs.append(make_job())
    async with run_worker(FakeHandler(process)) as stop:
        await started.wait()
        await interrupt(db, stop)
        if not stop.is_set():
            await db.until("claim", 2)

    assert db.ending() == ending
    await assert_no_secret(db, caplog)
