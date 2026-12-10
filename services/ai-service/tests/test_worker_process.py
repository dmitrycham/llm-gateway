"""``python -m ai_service.worker`` as a process, without a database."""

import signal
from pathlib import Path

from ai_service.worker.health import ENV_DIR
from worker_process import clean_environment, python_process

# Port 1: nothing listens there, so the connection is refused at once.
UNREACHABLE_URL = "postgres://ai_worker@127.0.0.1:1/llm?connect_timeout=1"
PASSWORD = "not-a-real-password"  # noqa: S105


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
