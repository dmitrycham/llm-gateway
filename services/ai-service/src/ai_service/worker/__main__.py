"""Entry point: ``python -m ai_service.worker``."""

import asyncio
import logging
import sys

from pydantic import ValidationError

from ai_service.worker.handler import describe_exception
from ai_service.worker.runner import serve
from ai_service.worker.settings import WorkerSettings

logger = logging.getLogger("ai_service.worker")


def main() -> int:
    logging.basicConfig(
        level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s"
    )
    try:
        settings = WorkerSettings()
    except ValidationError as exc:
        logger.critical("invalid settings: %s", exc)
        return 2
    try:
        # No handler until the indexing pipeline exists: the worker then only runs the
        # reaper. Claiming without a handler would fail real jobs.
        asyncio.run(serve(settings, handler=None))
    except BaseException as exc:
        # Not a traceback: it would print exception messages (ai_service.worker.handler).
        # BaseException: a task group may raise a BaseExceptionGroup.
        logger.critical("worker crashed: %s", describe_exception(exc))
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
