"""serve and main: signals, the event loop's exception handler and exit codes.

The process as a whole runs in tests/test_worker_process.py.
"""

import asyncio
import functools
import gc
import hashlib
import logging
import signal
from collections.abc import Awaitable, Callable, Iterator
from dataclasses import replace
from pathlib import Path
from typing import cast

import httpx
import pytest
from opentelemetry.trace import NoOpTracerProvider, TracerProvider

from ai_service.gateway.http import new_http_client
from ai_service.queue import Job
from ai_service.worker import __main__ as entry_point
from ai_service.worker.handler import Activate, Conn, JobHandler
from ai_service.worker.runner import serve
from ai_service.worker.settings import WorkerSettings
from indexing.fakes import PROFILE, STORAGE_PATH, FakeStore

from .conftest import LIMIT_S, make_settings
from .fakes import FakeConnection, FakeDatabase, FakeHandler, make_job

SECRET = "secret-marker"  # noqa: S105
DOCUMENT = b"# One short document"


@pytest.fixture(autouse=True)
def restored_httpx_log_level() -> Iterator[None]:
    """main raises the level of the httpx logger for the whole process."""
    httpx_logger = logging.getLogger("httpx")
    before = httpx_logger.level
    yield
    httpx_logger.setLevel(before)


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
        # No documents directory: the process must not claim jobs it cannot process.
        assert handler is None
        raise ExceptionGroup(SECRET, [ValueError(SECRET)])

    monkeypatch.setattr(entry_point, "serve", crash)

    assert entry_point.main() == 1
    assert "worker crashed: ExceptionGroup(ValueError" in caplog.text
    assert SECRET not in caplog.text


# --- main with the indexing pipeline ---------------------------------------------------


@pytest.fixture
def indexing_environ(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    """Every setting a worker with a job handler needs, and a document in its directory."""
    (tmp_path / "ws").mkdir()
    (tmp_path / STORAGE_PATH).write_bytes(DOCUMENT)
    for name, value in {
        "DATABASE_URL": "postgres://ai_worker@db.test/llm",
        "DOCUMENTS_DIR": str(tmp_path),
        "GATEWAY_HOST": "gateway.test",
        "GATEWAY_SERVICE_TOKEN": SECRET,
        "EMBEDDING_PROVIDER": "mock",
    }.items():
        monkeypatch.setenv(f"AI_SERVICE_{name}", value)


@pytest.mark.usefixtures("indexing_environ")
@pytest.mark.parametrize("empty", [False, True], ids=["missing", "empty"])
@pytest.mark.parametrize("field", ["gateway_service_token", "embedding_provider"])
def test_main_exits_2_without_a_setting_the_pipeline_needs(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture, field: str, empty: bool
) -> None:
    variable = f"AI_SERVICE_{field.upper()}"
    if empty:
        monkeypatch.setenv(variable, "")
    else:
        monkeypatch.delenv(variable)

    assert entry_point.main() == 2
    assert f"{field} is required" in caplog.text
    assert SECRET not in caplog.text


@pytest.mark.usefixtures("indexing_environ")
def test_main_serves_with_a_handler_that_reads_the_directory_and_calls_the_gateway(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    caplog.set_level(logging.INFO)
    store = FakeStore()
    store.version = replace(store.version, content_hash=hashlib.sha256(DOCUMENT).digest())
    store.install(monkeypatch)
    requests: list[httpx.Request] = []
    clients: list[httpx.AsyncClient] = []

    def gateway(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        answer = {
            "vectors": [[0.0, 0.0, 0.0, 1.0]],
            "provider": PROFILE.provider,
            "model": PROFILE.model,
            "dimensions": PROFILE.dimensions,
            "usage": {"input_tokens": 1, "output_tokens": 0},
            "usage_source": "estimated",
            "request_id": request.headers["X-Request-ID"],
        }
        return httpx.Response(200, json=answer)

    def client_of_the_fake_gateway(
        timeout_s: float, tracer_provider: TracerProvider
    ) -> httpx.AsyncClient:
        client = new_http_client(timeout_s, tracer_provider, transport=httpx.MockTransport(gateway))
        clients.append(client)
        return client

    async def process_one_job(_: WorkerSettings, handler: JobHandler | None) -> None:
        assert handler is not None
        await handler.process(cast(Conn, FakeConnection(FakeDatabase())), make_job())
        assert not clients[0].is_closed

    monkeypatch.setattr(entry_point, "new_http_client", client_of_the_fake_gateway)
    monkeypatch.setattr(entry_point, "serve", process_one_job)

    assert entry_point.main() == 0, caplog.text

    assert store.providers == ["mock"]
    assert [chunk.content for chunk in store.chunks] == [DOCUMENT.decode()]
    assert list(store.vectors.values()) == [[0.0, 0.0, 0.0, 1.0]]
    (sent,) = requests
    assert str(sent.url) == "http://gateway.test:8081/internal/v1/embeddings"
    assert sent.headers["Authorization"] == f"Bearer {SECRET}"
    (client,) = clients
    assert client.is_closed
    # httpx logs a line per request at INFO: the handler has its own.
    assert "HTTP Request" not in caplog.text
    assert SECRET not in caplog.text


# --- Tracing of the process (LGW-76) ---------------------------------------------------


@pytest.mark.parametrize("crashes", [False, True], ids=["ends", "serve-raises"])
@pytest.mark.parametrize("with_handler", [False, True], ids=["no-handler", "handler"])
def test_run_traces_as_ai_worker_and_flushes_after_serve(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path, with_handler: bool, crashes: bool
) -> None:
    monkeypatch.setenv("AI_SERVICE_DATABASE_URL", "postgres://ai_worker@db.test/llm")
    if with_handler:
        monkeypatch.setenv("AI_SERVICE_DOCUMENTS_DIR", str(tmp_path))
        monkeypatch.setenv("AI_SERVICE_GATEWAY_SERVICE_TOKEN", SECRET)
        monkeypatch.setenv("AI_SERVICE_EMBEDDING_PROVIDER", "mock")
    provider = NoOpTracerProvider()
    events: list[object] = []

    def configure(*, default_service_name: str) -> TracerProvider:
        events.append(("configure", default_service_name))
        return provider

    def client(timeout_s: float, tracer_provider: TracerProvider) -> httpx.AsyncClient:
        assert tracer_provider is provider
        events.append("client")
        return new_http_client(timeout_s, tracer_provider)

    async def serving(_: WorkerSettings, handler: JobHandler | None) -> None:
        assert (handler is not None) is with_handler
        events.append("serve")
        if crashes:
            raise ValueError(SECRET)

    monkeypatch.setattr(entry_point, "configure_tracing", configure)
    monkeypatch.setattr(entry_point, "new_http_client", client)
    monkeypatch.setattr(entry_point, "serve", serving)
    monkeypatch.setattr(entry_point, "flush", lambda tp: events.append(("flush", tp)))

    assert entry_point.main() == (1 if crashes else 0)

    assert events == [
        ("configure", "ai-worker"),
        *(["client"] if with_handler else []),
        "serve",
        ("flush", provider),
    ]
