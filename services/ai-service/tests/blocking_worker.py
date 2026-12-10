"""A worker process whose handler never finishes: ``python tests/blocking_worker.py``.

For tests/test_db_worker.py, which kills or stops it while it holds a job. Runs the real
``serve`` with settings from the environment, and prints a line for each job it claimed.
"""

import asyncio
import logging

from ai_service.queue import Job
from ai_service.worker.handler import Activate, Conn
from ai_service.worker.runner import serve
from ai_service.worker.settings import WorkerSettings

CLAIMED = "claimed job"


class BlockingHandler:
    async def process(self, conn: Conn, job: Job) -> Activate:
        print(f"{CLAIMED} {job.id}", flush=True)
        await asyncio.Event().wait()
        raise AssertionError("the event is never set")


if __name__ == "__main__":
    logging.basicConfig(level=logging.INFO)
    asyncio.run(serve(WorkerSettings(), BlockingHandler()))
