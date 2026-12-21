"""``python -m ai_service.worker`` as a process, without a database."""

import signal
from pathlib import Path

import pytest

from ai_service.worker.health import ENV_DIR
from worker_process import clean_environment, python_process

# Port 1: nothing listens there, so the connection is refused at once.
UNREACHABLE_URL = "postgres://ai_worker@127.0.0.1:1/llm?connect_timeout=1"
PASSWORD = "not-a-real-password"  # noqa: S105
SECRET = "secret-marker"  # noqa: S105


# The real main() with a serve that raises argv[1], an expression. The marker comes in a
# variable: Python prints the source line of a traceback too.
CRASHING_WORKER = """
import os, sys
from ai_service.worker import __main__ as entry_point

class PanicError(BaseException):
    pass

async def serve(settings, handler):
    marker = os.environ["TEST_MARKER"]
    raise eval(sys.argv[1])

entry_point.serve = serve
sys.exit(entry_point.main())
"""


async def probe(check: str, env: dict[str, str]) -> int:
    async with python_process("-m", "ai_service.worker.health", check, env=env) as process:
        return await process.wait_for_exit()


async def test_worker_without_a_database_stays_up_and_stops_on_sigterm(tmp_path: Path) -> None:
    env = clean_environment(AI_SERVICE_DATABASE_URL=UNREACHABLE_URL, **{ENV_DIR: str(tmp_path)})

    async with python_process("-m", "ai_service.worker", env=env) as worker:
        await worker.wait_for_line("no job handler")
        # It tries, fails, waits and tries again.
        await worker.wait_for_line("reaper: next try in 1s")
        await worker.wait_for_line("reaper: next try in 2s")

        assert await probe("live", env) == 0
        assert await probe("ready", env) == 1

        worker.send(signal.SIGTERM)
        assert await worker.wait_for_exit() == 0, worker.output

    assert "Traceback" not in worker.output


async def test_worker_with_invalid_settings_exits_2_and_hides_the_url(tmp_path: Path) -> None:
    env = clean_environment(
        AI_SERVICE_DATABASE_URL=f"postgres://ai_worker:{PASSWORD}@127.0.0.1:1/llm",
        AI_SERVICE_QUEUE_LEASE_S="10",
        AI_SERVICE_QUEUE_HEARTBEAT_S="9",
        **{ENV_DIR: str(tmp_path)},
    )

    async with python_process("-m", "ai_service.worker", env=env) as worker:
        assert await worker.wait_for_exit() == 2, worker.output

    assert "heartbeat_interval must be at most half of lease_duration" in worker.output
    assert PASSWORD not in worker.output
    assert "Traceback" not in worker.output


@pytest.mark.parametrize(
    "url",
    [
        f"postgres://ai_worker:{PASSWORD}%zz@127.0.0.1:1/llm",
        f"postgres://ai_worker:{PASSWORD}@127.0.0.1:1/llm?no_such_option=1",
        "postgres://ai_worker:FIRST@SECOND@db.invalid:5432/llm",
    ],
    ids=["percent-encoding", "unknown-option", "unescaped-at"],
)
async def test_worker_with_a_malformed_url_exits_2_and_hides_it(tmp_path: Path, url: str) -> None:
    env = clean_environment(AI_SERVICE_DATABASE_URL=url, **{ENV_DIR: str(tmp_path)})

    async with python_process("-m", "ai_service.worker", env=env) as worker:
        assert await worker.wait_for_exit() == 2, worker.output

    assert "database_url" in worker.output
    parts = (PASSWORD, "%zz", "no_such_option", "127.0.0.1", "FIRST", "SECOND", "db.invalid")
    for part in parts:
        assert part not in worker.output
    assert "Traceback" not in worker.output


@pytest.mark.parametrize(
    ("error", "described"),
    [
        ("ValueError(marker)", "ValueError"),
        ("PanicError(marker)", "PanicError"),
        ("BaseExceptionGroup(marker, [PanicError(marker)])", "BaseExceptionGroup(PanicError"),
    ],
    ids=["exception", "base-exception", "base-exception-group"],
)
async def test_crash_exits_1_and_hides_the_message(
    tmp_path: Path, error: str, described: str
) -> None:
    # A process, not caplog: Python prints a traceback to stderr, past the log.
    env = clean_environment(
        AI_SERVICE_DATABASE_URL=UNREACHABLE_URL, TEST_MARKER=SECRET, **{ENV_DIR: str(tmp_path)}
    )

    async with python_process("-c", CRASHING_WORKER, error, env=env) as worker:
        assert await worker.wait_for_exit() == 1, worker.output

    assert f"worker crashed: {described}" in worker.output
    assert SECRET not in worker.output
    assert "Traceback" not in worker.output


async def test_worker_with_an_unreachable_collector_starts_and_stops_with_exit_0(
    tmp_path: Path,
) -> None:
    env = clean_environment(
        AI_SERVICE_DATABASE_URL=UNREACHABLE_URL,
        OTEL_EXPORTER_OTLP_ENDPOINT="http://127.0.0.1:1",
        OTEL_EXPORTER_OTLP_TIMEOUT="1",
        OTEL_SDK_DISABLED="false",
        **{ENV_DIR: str(tmp_path)},
    )

    async with python_process("-m", "ai_service.worker", env=env) as worker:
        await worker.wait_for_line("trace export on")
        await worker.wait_for_line("no job handler")
        worker.send(signal.SIGTERM)
        assert await worker.wait_for_exit() == 0, worker.output

    assert "Traceback" not in worker.output
