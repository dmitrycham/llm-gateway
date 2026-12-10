"""Fixtures for the worker's unit tests: no database, and a virtual clock."""

import asyncio
import os
from collections.abc import AsyncIterator, Callable, Iterator, Mapping
from contextlib import AbstractAsyncContextManager, asynccontextmanager
from pathlib import Path

import pytest

from ai_service.worker.handler import JobHandler
from ai_service.worker.health import ENV_DIR, HealthFiles
from ai_service.worker.runner import Worker
from ai_service.worker.settings import WorkerSettings

from .fakes import FakeDatabase, StuckHandler
from .virtual_time import VirtualTimeLoop

# Virtual seconds: far more than any test needs, so reaching it means a hang.
LIMIT_S = 7_200.0

type RunWorker = Callable[..., AbstractAsyncContextManager[asyncio.Event]]


def pytest_asyncio_loop_factories() -> Mapping[str, Callable[[], asyncio.AbstractEventLoop]]:
    """Every async test of this directory runs on the virtual clock."""
    return {"virtual-time": VirtualTimeLoop}


@pytest.fixture(autouse=True)
def health_dir(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> Path:
    """No AI_SERVICE_* setting of the machine, and health files of this test alone."""
    for name in list(os.environ):
        if name.startswith("AI_SERVICE_"):
            monkeypatch.delenv(name)
    directory = tmp_path / "health"
    monkeypatch.setenv(ENV_DIR, str(directory))
    return directory


@pytest.fixture
def health(health_dir: Path) -> HealthFiles:
    """Reads the health files of the worker that ``run_worker`` starts."""
    return HealthFiles(health_dir)


@pytest.fixture
def db(monkeypatch: pytest.MonkeyPatch) -> Iterator[FakeDatabase]:
    database = FakeDatabase()
    database.install(monkeypatch)
    yield database
    assert database.open_connections == [], "the worker left connections open"


@pytest.fixture
async def stuck_handler(db: FakeDatabase) -> AsyncIterator[StuckHandler]:
    handler = StuckHandler(db)
    yield handler
    handler.release.set()
    # Before db checks that every connection is closed.
    if tasks := asyncio.all_tasks() - {asyncio.current_task()}:
        _, pending = await asyncio.wait(tasks, timeout=LIMIT_S)
        assert not pending


@pytest.fixture
def touches(monkeypatch: pytest.MonkeyPatch) -> list[float]:
    """The virtual times at which the worker touched its alive file.

    The file's own age is real time: on the virtual clock, is_live only tells that the file
    exists.
    """
    times: list[float] = []
    touch_alive = HealthFiles.touch_alive

    def record_and_touch(files: HealthFiles) -> None:
        times.append(asyncio.get_running_loop().time())
        touch_alive(files)

    monkeypatch.setattr(HealthFiles, "touch_alive", record_and_touch)
    return times


def make_settings(**overrides: float) -> WorkerSettings:
    return WorkerSettings.model_validate(
        {"database_url": "postgres://ai_worker@db.test/llm", **overrides}
    )


@pytest.fixture
def run_worker(health_dir: Path) -> RunWorker:
    """Run a Worker for the length of the block, then stop it and wait for its end.

    Yields the stop event, for tests that stop it earlier. A crash of the worker ends the
    block and fails the test.
    """

    @asynccontextmanager
    async def run(handler: JobHandler | None, **settings: float) -> AsyncIterator[asyncio.Event]:
        stop = asyncio.Event()
        worker = Worker(
            make_settings(**settings), handler, stop=stop, health=HealthFiles(health_dir)
        )
        async with asyncio.timeout(LIMIT_S), asyncio.TaskGroup() as group:
            group.create_task(worker.run())
            try:
                yield stop
            finally:
                stop.set()

    return run
