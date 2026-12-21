"""In-memory stand-ins for the SQL of an upload: the store functions, the queue and the pool.

The real ``DocumentUploader`` and the real ``DocumentStorage`` run on top of them, so the
files are real and only the database is fake. The fake follows the rules of
``ai_service.documents.store`` for the cases the tests need; what the SQL really does, and
the locks, are covered by tests/test_db_upload.py.
"""

import asyncio
import copy
import uuid
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from dataclasses import dataclass, field
from typing import cast

import pytest
from psycopg_pool import AsyncConnectionPool

from ai_service import queue
from ai_service.documents import store, upload
from ai_service.documents.store import Version, VersionState
from ai_service.worker.handler import Conn

ACTIVE_JOBS = ("queued", "processing", "retry_wait")
# What find_document_by_hash prefers, best first.
_RANK = {"indexed": 0, "indexing": 1, "pending": 2, "failed": 3}
_CONN = object()


@dataclass
class Doc:
    workspace_id: uuid.UUID
    title: str
    deleted: bool = False


@dataclass
class Ver:
    id: uuid.UUID
    document_id: uuid.UUID
    workspace_id: uuid.UUID
    number: int
    content_hash: bytes
    state: str
    storage_path: str


@dataclass
class Job:
    id: uuid.UUID
    workspace_id: uuid.UUID
    document_id: uuid.UUID
    version_id: uuid.UUID
    status: str = "queued"
    traceparent: str | None = None
    request_id: str | None = None


@dataclass
class FakeDb:
    documents: dict[uuid.UUID, Doc] = field(default_factory=dict)
    versions: list[Ver] = field(default_factory=list)
    jobs: list[Job] = field(default_factory=list)
    # What a test can make go wrong.
    pool_error: BaseException | None = None
    enqueue_error: BaseException | None = None
    enqueue_hangs: bool = False
    commit_error: BaseException | None = None
    # The COMMIT never answers, as when the deadline ends during it.
    commit_hangs: bool = False
    # The commit_error came after the transaction was applied.
    commit_applies: bool = False
    # What the code did.
    connections: int = 0
    transactions: int = 0
    committed: int = 0
    rolled_back: int = 0

    def install(self, monkeypatch: pytest.MonkeyPatch) -> None:
        monkeypatch.setattr(upload, "workspace_transaction", self.transaction)
        monkeypatch.setattr(queue, "enqueue", self.enqueue)
        for name in (
            "lock_workspace",
            "lock_live_document",
            "lock_version_by_hash",
            "find_document_by_hash",
            "latest_number",
            "newest_job",
            "count_active_jobs",
            "insert_document",
            "insert_version",
            "restart_version",
        ):
            monkeypatch.setattr(store, name, getattr(self, name))

    def pool(self) -> AsyncConnectionPool[Conn]:
        return cast("AsyncConnectionPool[Conn]", _FakePool(self))

    # --- Seeding and reading --------------------------------------------------------

    def add_document(
        self, workspace_id: uuid.UUID, *, title: str = "title", deleted: bool = False
    ) -> uuid.UUID:
        document_id = uuid.uuid4()
        self.documents[document_id] = Doc(workspace_id, title, deleted)
        return document_id

    def add_version(
        self,
        document_id: uuid.UUID,
        content_hash: bytes,
        *,
        state: str = "indexed",
        number: int | None = None,
        storage_path: str = "old/path",
        job_status: str | None = "completed",
    ) -> Ver:
        document = self.documents[document_id]
        if number is None:
            number = 1 + max(
                (v.number for v in self.versions if v.document_id == document_id), default=0
            )
        version = Ver(
            uuid.uuid4(),
            document_id,
            document.workspace_id,
            number,
            content_hash,
            state,
            storage_path,
        )
        self.versions.append(version)
        if job_status is not None:
            self.add_job(version, job_status)
        return version

    def add_job(self, version: Ver, status: str) -> Job:
        job = Job(uuid.uuid4(), version.workspace_id, version.document_id, version.id, status)
        self.jobs.append(job)
        return job

    def rows(self) -> tuple[int, int, int]:
        """The numbers of documents, versions and jobs."""
        return len(self.documents), len(self.versions), len(self.jobs)

    # --- The transaction --------------------------------------------------------------

    @asynccontextmanager
    async def transaction(self, conn: object, workspace_id: uuid.UUID) -> AsyncIterator[object]:
        del workspace_id
        self.transactions += 1
        snapshot = copy.deepcopy((self.documents, self.versions, self.jobs))
        try:
            yield conn
            # The COMMIT.
            if self.commit_hangs:
                await asyncio.Event().wait()
            if self.commit_error is not None:
                raise self.commit_error
        except BaseException:
            if self.commit_applies and self.commit_error is not None:
                self.committed += 1
            else:
                self.documents, self.versions, self.jobs = snapshot
                self.rolled_back += 1
            raise
        self.committed += 1

    # --- queue ------------------------------------------------------------------------

    async def enqueue(
        self,
        conn: object,
        *,
        workspace_id: uuid.UUID,
        document_id: uuid.UUID,
        version_id: uuid.UUID,
        config: object,
        traceparent: str | None = None,
        request_id: str | None = None,
    ) -> uuid.UUID:
        del conn, config
        if self.enqueue_hangs:
            await asyncio.Event().wait()
        if self.enqueue_error is not None:
            raise self.enqueue_error
        job = Job(
            uuid.uuid4(),
            workspace_id,
            document_id,
            version_id,
            traceparent=traceparent,
            request_id=request_id,
        )
        self.jobs.append(job)
        return job.id

    # --- store ------------------------------------------------------------------------

    async def lock_workspace(self, conn: object, workspace_id: uuid.UUID) -> None:
        del conn, workspace_id

    async def lock_live_document(
        self, conn: object, workspace_id: uuid.UUID, document_id: uuid.UUID
    ) -> bool:
        del conn
        document = self.documents.get(document_id)
        return (
            document is not None and document.workspace_id == workspace_id and not document.deleted
        )

    async def lock_version_by_hash(
        self, conn: object, workspace_id: uuid.UUID, document_id: uuid.UUID, content_hash: bytes
    ) -> Version | None:
        del conn
        for v in self.versions:
            if (
                v.workspace_id == workspace_id
                and v.document_id == document_id
                and v.content_hash == content_hash
            ):
                return Version(
                    v.id,
                    v.document_id,
                    v.number,
                    cast("VersionState", v.state),
                    v.storage_path,
                )
        return None

    async def find_document_by_hash(
        self, conn: object, workspace_id: uuid.UUID, content_hash: bytes, *, include_failed: bool
    ) -> uuid.UUID | None:
        del conn
        found: list[Ver] = []
        for v in self.versions:
            document = self.documents[v.document_id]
            if v.workspace_id != workspace_id or v.content_hash != content_hash or document.deleted:
                continue
            latest = max(w.number for w in self.versions if w.document_id == v.document_id)
            if v.state in ("indexed", "indexing", "pending") or (
                v.state == "failed" and include_failed and v.number == latest
            ):
                found.append(v)
        if not found:
            return None
        # min() keeps the first of equals: the oldest.
        return min(found, key=lambda v: _RANK[v.state]).document_id

    async def latest_number(
        self, conn: object, workspace_id: uuid.UUID, document_id: uuid.UUID
    ) -> int:
        del conn
        return max(
            (
                v.number
                for v in self.versions
                if v.document_id == document_id and v.workspace_id == workspace_id
            ),
            default=0,
        )

    async def newest_job(
        self, conn: object, workspace_id: uuid.UUID, version_id: uuid.UUID
    ) -> uuid.UUID:
        del conn
        jobs = [
            j for j in self.jobs if j.version_id == version_id and j.workspace_id == workspace_id
        ]
        return jobs[-1].id

    async def count_active_jobs(self, conn: object, workspace_id: uuid.UUID) -> int:
        del conn
        return sum(
            1 for j in self.jobs if j.workspace_id == workspace_id and j.status in ACTIVE_JOBS
        )

    async def insert_document(
        self, conn: object, workspace_id: uuid.UUID, document_id: uuid.UUID, *, title: str
    ) -> None:
        del conn
        self.documents[document_id] = Doc(workspace_id, title)

    async def insert_version(
        self,
        conn: object,
        workspace_id: uuid.UUID,
        document_id: uuid.UUID,
        version_id: uuid.UUID,
        *,
        number: int,
        content_hash: bytes,
        storage_path: str,
    ) -> None:
        del conn
        self.versions.append(
            Ver(
                version_id,
                document_id,
                workspace_id,
                number,
                content_hash,
                "pending",
                storage_path,
            )
        )

    async def restart_version(
        self,
        conn: object,
        workspace_id: uuid.UUID,
        version_id: uuid.UUID,
        *,
        number: int,
        storage_path: str,
    ) -> None:
        del conn
        for v in self.versions:
            if v.id == version_id and v.workspace_id == workspace_id and v.state == "failed":
                v.state, v.number, v.storage_path = "pending", number, storage_path


class _FakePool:
    def __init__(self, database: FakeDb) -> None:
        self._database = database

    @asynccontextmanager
    async def connection(self) -> AsyncIterator[object]:
        self._database.connections += 1
        if self._database.pool_error is not None:
            raise self._database.pool_error
        yield _CONN

    async def open(self) -> None: ...

    async def close(self) -> None: ...
