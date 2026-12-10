"""serve and main: signals, the event loop's exception handler and exit codes.

The process as a whole runs in tests/test_worker_process.py.
"""

import asyncio
import functools
import gc
import logging
import signal
from collections.abc import Awaitable, Callable, Iterator

import pytest

from ai_service.queue import Job
from ai_service.worker import __main__ as entry_point
from ai_service.worker.handler import Activate, JobHandler
from ai_service.worker.runner import serve
from ai_service.worker.settings import WorkerSettings

from .conftest import LIMIT_S, make_settings
from .fakes import FakeDatabase, FakeHandler, make_job

SECRET = "secret-marker"  # noqa: S105


@pytest.fixture(autouse=True)
def restored_signal_handlers() -> Iterator[None]:
    """serve takes over SIGTERM and SIGINT of the test process."""
    before = {number: signal.getsignal(number) for number in (signal.SIGTERM, signal.SIGINT)}
    yield
    for number, handler in before.items():
        signal.signal(number, handler)


async def serve_until(
    number: signal.Signals, handler: JobHandler | None, ready_to_stop: Callable[[], Awaitable[None]]
) -> None:
    """Run serve, send the signal after ``ready_to_stop``, and wait until serve ends."""
    before = signal.getsignal(number)
    async with asyncio.timeout(LIMIT_S), asyncio.TaskGroup() as group:
        group.create_task(serve(make_settings(), handler))
        await ready_to_stop()
        # Without serve's own handler the signal would end pytest itself.
        assert signal.getsignal(number) != before
        signal.raise_signal(number)


@pytest.mark.parametrize("number", [signal.SIGTERM, signal.SIGINT])
async def test_serve_stops_on_a_signal(db: FakeDatabase, number: signal.Signals) -> None:
    await serve_until(number, None, lambda: db.until("reap"))

    assert db.times("reap")


async def serve_one_job(db: FakeDatabase, handler: JobHandler) -> None:
    db.jobs.append(make_job())
    await serve_until(signal.SIGTERM, handler, lambda: db.until("commit"))


async def test_forgotten_task_of_a_handler_is_logged_without_its_message(
    db: FakeDatabase, caplog: pytest.LogCaptureFixture
) -> None:
    caplog.set_level(logging.DEBUG)

    async def fails() -> None:
        raise ValueError(SECRET)

    async def process(_: Job) -> Activate:
        task = asyncio.create_task(fails())
        await asyncio.sleep(1)
        # Nobody asks for the result: asyncio reports it when the task is collected.
        del task
        gc.collect()
        return db.activate

    await serve_one_job(db, FakeHandler(process))

    assert "event loop: Task exception was never retrieved: ValueError at" in caplog.text
    assert SECRET not in caplog.text


def failing_callback(text: str) -> None:
    raise ValueError(text)


@pytest.mark.parametrize("debug", [False, True], ids=["normal", "asyncio-debug"])
@pytest.mark.parametrize(
    ("callback", "args"),
    [(failing_callback, (SECRET,)), (functools.partial(failing_callback, SECRET), ())],
    ids=["argument", "partial"],
)
async def test_failed_callback_is_logged_without_its_message_or_arguments(
    db: FakeDatabase,
    caplog: pytest.LogCaptureFixture,
    callback: Callable[..., None],
    args: tuple[str, ...],
    debug: bool,
) -> None:
    caplog.set_level(logging.DEBUG)

    async def process(_: Job) -> Activate:
        loop = asyncio.get_running_loop()
        # In debug mode asyncio puts the arguments into its message. The loop is this test's
        # own, so nothing is restored.
        loop.set_debug(debug)
        loop.call_soon(callback, *args)
        await asyncio.sleep(1)
        return db.activate

    await serve_one_job(db, FakeHandler(process))

    assert "event loop: Exception in callback: ValueError at" in caplog.text
    assert SECRET not in caplog.text


async def test_event_loop_error_without_an_exception_is_logged(
    db: FakeDatabase, caplog: pytest.LogCaptureFixture
) -> None:
    async def process(_: Job) -> Activate:
        asyncio.get_running_loop().call_exception_handler({"message": "transport closed"})
        return db.activate

    await serve_one_job(db, FakeHandler(process))

    assert "event loop: transport closed: no exception" in caplog.text


# --- main ------------------------------------------------------------------------------


def test_main_exits_2_on_invalid_settings(caplog: pytest.LogCaptureFixture) -> None:
    assert entry_point.main() == 2
    assert "database_url" in caplog.text


def test_main_exits_1_on_a_crash_and_hides_the_message(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    monkeypatch.setenv("AI_SERVICE_DATABASE_URL", "postgres://ai_worker@db.test/llm")

    async def crash(_: WorkerSettings, handler: JobHandler | None) -> None:
        # No pipeline yet: the process must not claim jobs it cannot process.
        assert handler is None
        raise ExceptionGroup(SECRET, [ValueError(SECRET)])

    monkeypatch.setattr(entry_point, "serve", crash)

    assert entry_point.main() == 1
    assert "worker crashed: ExceptionGroup(ValueError" in caplog.text
    assert SECRET not in caplog.text
