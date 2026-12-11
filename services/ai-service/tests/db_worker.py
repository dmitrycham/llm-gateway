"""Runs a Worker in the test's own process against PostgreSQL, for the `db` tests.

Leases are short (2s, a heartbeat every 0.5s) and real. A retried job gets a long backoff
where the test looks at its row, so the worker does not claim it again.
"""

import asyncio
import uuid
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any, Final

from psycopg.conninfo import make_conninfo

from ai_service.worker.handler import JobHandler
from ai_service.worker.health import HealthFiles
from ai_service.worker.runner import Worker
from ai_service.worker.settings import WorkerSettings
from db_rows import Conn, job_row
from db_settings import DatabaseSettings

LEASE_S: Final = 2.0
NO_HANG_S: Final = 20.0
# A retried job stays in retry_wait for the rest of the test.
LONG_BACKOFF_S: Final = 600.0
SHORT_BACKOFF_S: Final = 0.2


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
