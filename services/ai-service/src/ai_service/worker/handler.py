"""What the worker runs for a job, and how a job reports an error.

``error_message`` and the logs must never carry document content or other personal data,
and an exception message may quote either. So a job error is a code from a fixed list with
a fixed text, and :func:`describe_exception` is the only way handler exceptions reach the
logs.
"""

import traceback
from collections.abc import Awaitable, Callable
from enum import StrEnum
from pathlib import PurePath
from typing import Final, Protocol

import psycopg
from psycopg import AsyncConnection
from psycopg.rows import TupleRow

from ai_service.queue import Job

type Conn = AsyncConnection[TupleRow]
type Activate = Callable[[Conn], Awaitable[None]]


class JobHandler(Protocol):
    async def process(self, conn: Conn, job: Job) -> Activate:
        """Do the long work of the job and return its last step.

        ``conn`` is an autocommit connection of this job alone. Use
        ``workspace_transaction(conn, job.workspace_id)`` for the search tables, and keep
        transactions short. Writes must be idempotent: a job may run again, and for a short
        time even next to its new attempt, because a worker notices a lost lease only at its
        next heartbeat. Writes through ``conn`` are not fenced by the lease, so leave every
        change that must happen once, such as the version's state, to ``activate``.

        The returned ``activate`` runs in the transaction that completes the job, after
        the job row is locked, on another connection. Keep it to a few quick statements:
        the transaction has a time limit, and it rolls back if ``activate`` raises.

        Raise ``RetryableJobError`` or ``FinalJobError`` for expected errors. Any other
        exception counts as retryable.

        The worker cancels ``process`` when the lease is lost and on shutdown, and gives it
        10 seconds to end: let ``CancelledError`` through. A handler that goes on after a
        lost lease stops the worker from claiming, until the liveness probe restarts it.

        Never block the event loop: that stops the heartbeat, and the job loses its lease.
        Run CPU-heavy work in short steps in a thread (``asyncio.to_thread``), or in a
        subprocess that is killed on cancellation. A thread cannot be cancelled: it runs on
        next to the following job and keeps the process from exiting.
        """
        ...


class JobErrorCode(StrEnum):
    """Every ``error_code`` the worker writes; the queue adds ``lease_expired``."""

    INTERNAL_ERROR = "internal_error"
    WORKER_SHUTDOWN = "worker_shutdown"
    # The indexing pipeline (ai_service.indexing).
    SOURCE_UNAVAILABLE = "source_unavailable"
    SOURCE_CORRUPTED = "source_corrupted"
    INVALID_ENCODING = "invalid_encoding"
    EMPTY_DOCUMENT = "empty_document"
    EMBEDDING_UNAVAILABLE = "embedding_unavailable"
    EMBEDDING_REJECTED = "embedding_rejected"
    EMBEDDING_PROFILE_MISMATCH = "embedding_profile_mismatch"
    BUDGET_EXCEEDED = "budget_exceeded"

    @property
    def message(self) -> str:
        return _MESSAGES[self]


_MESSAGES: Final = {
    JobErrorCode.INTERNAL_ERROR: "unexpected error while processing the job; see the worker log",
    JobErrorCode.WORKER_SHUTDOWN: "the worker stopped before the job finished",
    JobErrorCode.SOURCE_UNAVAILABLE: "the source file is missing or cannot be read",
    JobErrorCode.SOURCE_CORRUPTED: "the source file differs from the uploaded one",
    JobErrorCode.INVALID_ENCODING: "the source file is not valid UTF-8 text",
    JobErrorCode.EMPTY_DOCUMENT: "the source file has no text",
    JobErrorCode.EMBEDDING_UNAVAILABLE: "the gateway did not return embeddings",
    JobErrorCode.EMBEDDING_REJECTED: (
        "the gateway rejected the embedding request; check the service token and the batch size"
    ),
    JobErrorCode.EMBEDDING_PROFILE_MISMATCH: (
        "the gateway's embedding model does not match an embedding profile"
    ),
    JobErrorCode.BUDGET_EXCEEDED: "the workspace has no budget left for embeddings",
}


class JobError(Exception):
    """An expected error. Takes a code only, so no free text can get into the job row."""

    def __init__(self, code: JobErrorCode) -> None:
        super().__init__(code.value)
        self.code = code


class RetryableJobError(JobError):
    """Another attempt may succeed (network, provider 429 or 5xx)."""


class FinalJobError(JobError):
    """Another attempt cannot succeed (corrupted file, unsupported format)."""


_MAX_FRAMES: Final = 5
_MAX_CHAIN: Final = 5
_MAX_GROUP: Final = 5


def describe_exception(exc: BaseException) -> str:
    """Types and code locations of an exception and its causes, without any message."""
    return _describe_chain(exc, set())


def _describe_chain(exc: BaseException, seen: set[int]) -> str:
    # seen: an exception raised again out of its group has the group as its context, and
    # the group contains the exception. Without it that cycle never ends.
    parts: list[str] = []
    current: BaseException | None = exc
    while current is not None and id(current) not in seen and len(parts) < _MAX_CHAIN:
        seen.add(id(current))
        parts.append(_describe_one(current, seen))
        if current.__cause__ is not None or current.__suppress_context__:
            current = current.__cause__
        else:
            current = current.__context__
    return " <- ".join(parts)


def _describe_one(exc: BaseException, seen: set[int]) -> str:
    text = type(exc).__qualname__
    if isinstance(exc, JobError):
        text += f"[{exc.code}]"
    elif isinstance(exc, psycopg.Error) and exc.sqlstate:
        text += f"[{exc.sqlstate}]"
    if isinstance(exc, BaseExceptionGroup):
        inner = [
            _describe_chain(member, seen)
            for member in exc.exceptions[:_MAX_GROUP]
            if id(member) not in seen
        ]
        text += f"({'; '.join(inner)})"
    # lookup_lines=False: only positions, the source lines are not needed.
    frames = traceback.StackSummary.extract(
        traceback.walk_tb(exc.__traceback__), lookup_lines=False
    )
    if frames:
        places = (f"{PurePath(f.filename).name}:{f.lineno}" for f in frames[-_MAX_FRAMES:])
        text += f" at {' > '.join(places)}"
    return text
