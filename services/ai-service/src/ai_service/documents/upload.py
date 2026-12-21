"""One document upload: file on the volume, then rows and job in one transaction (spec §4.5).

Lock order: the workspace's upload lock, the document, the version, the new job row. The
worker locks job, document, version, and the reaper job, version. An upload never locks a job
row that exists, so there is no cycle.

The file gets its final name as the last step before COMMIT, so a committed version always has
its file. The other way round is possible: a crash, or a COMMIT without an answer, can leave a
file that no version uses.
"""

import logging
import uuid
from dataclasses import dataclass, field
from typing import BinaryIO, Final

from psycopg_pool import AsyncConnectionPool

from ai_service import queue
from ai_service.db import workspace_transaction
from ai_service.documents import store
from ai_service.documents.storage import (
    DocumentStorage,
    StagedFile,
    StorageUnavailableError,
    final_key,
    temporary_key,
)
from ai_service.documents.store import Version
from ai_service.queue import QueueConfig
from ai_service.request_context import current_request_id
from ai_service.telemetry import current_traceparent
from ai_service.worker.handler import Conn

logger = logging.getLogger(__name__)

_QUEUE_CONFIG: Final = QueueConfig()


class DocumentNotFoundError(Exception):
    """The target document is unknown, deleted or in another workspace."""


class TooManyJobsError(Exception):
    """The workspace has reached its limit of active indexing jobs."""

    def __init__(self, max_active_jobs: int) -> None:
        super().__init__(f"at most {max_active_jobs} active jobs")
        self.max_active_jobs = max_active_jobs


@dataclass(frozen=True, slots=True)
class NewUpload:
    workspace_id: uuid.UUID
    # Used only if the upload creates a document.
    title: str = field(repr=False)
    # Add a version to this document; None: create one.
    document_id: uuid.UUID | None
    source: BinaryIO = field(repr=False)


@dataclass(frozen=True, slots=True)
class UploadResult:
    document_id: uuid.UUID
    version_id: uuid.UUID
    job_id: uuid.UUID
    # The content was already there: nothing was written.
    deduplicated: bool


class DocumentUploader:
    def __init__(
        self,
        pool: AsyncConnectionPool[Conn],
        storage: DocumentStorage,
        *,
        max_active_jobs: int,
    ) -> None:
        self._pool = pool
        self._storage = storage
        self._max_active_jobs = max_active_jobs

    async def upload(self, new: NewUpload) -> UploadResult:
        """Store the file and queue its indexing, or return the version that has its content.

        Safe to repeat. Raises ``UnsupportedFileError``, ``EmptyFileError``,
        ``DocumentNotFoundError``, ``TooManyJobsError`` and ``StorageUnavailableError``; a
        database error comes through as it is.
        """
        upload_id = uuid.uuid4()
        try:
            staged = await self._storage.stage(new.source, upload_id)
            # The connection is taken only now: a slow client or disk must not hold one.
            return await self._commit(new, upload_id, staged)
        finally:
            await self._discard(temporary_key(upload_id), upload_id)

    async def _commit(
        self, new: NewUpload, upload_id: uuid.UUID, staged: StagedFile
    ) -> UploadResult:
        key = final_key(new.workspace_id, staged.content_hash, upload_id)
        publishing = committing = False
        try:
            async with (
                self._pool.connection() as conn,
                workspace_transaction(conn, new.workspace_id),
            ):
                found = await self._find(conn, new, staged.content_hash)
                if found is not None and found.state != "failed":
                    job_id = await store.newest_job(conn, new.workspace_id, found.id)
                    return UploadResult(found.document_id, found.id, job_id, deduplicated=True)
                active_jobs = await store.count_active_jobs(conn, new.workspace_id)
                if active_jobs >= self._max_active_jobs:
                    raise TooManyJobsError(self._max_active_jobs)
                result = await self._write(conn, new, found, staged.content_hash, key)
                # Set before the call: a cancelled publish has still moved the file.
                publishing = True
                await self._storage.publish(upload_id, key)
                # The last statement: from here on, the COMMIT may have reached the database.
                committing = True
        except BaseException:
            # After a failed COMMIT the version may exist. A file without a version is better
            # than a version without its file.
            if publishing and not committing:
                await self._discard(key, upload_id)
            raise
        if found is not None:
            # The restarted version has the new file now.
            await self._discard(found.storage_path, upload_id)
        return result

    async def _find(self, conn: Conn, new: NewUpload, content_hash: bytes) -> Version | None:
        """Take the locks, and return the version to reuse or to restart."""
        workspace_id = new.workspace_id
        await store.lock_workspace(conn, workspace_id)
        if new.document_id is not None:
            if not await store.lock_live_document(conn, workspace_id, new.document_id):
                raise DocumentNotFoundError
            own = await store.lock_version_by_hash(
                conn, workspace_id, new.document_id, content_hash
            )
            if own is not None:
                return own
        # A failed version of another document is no reason to leave the target alone.
        include_failed = new.document_id is None
        while True:
            document_id = await store.find_document_by_hash(
                conn, workspace_id, content_hash, include_failed=include_failed
            )
            if document_id is None:
                return None
            if not await store.lock_live_document(conn, workspace_id, document_id):
                continue
            version = await store.lock_version_by_hash(
                conn, workspace_id, document_id, content_hash
            )
            if version is not None and await self._is_usable(
                conn, workspace_id, version, include_failed=include_failed
            ):
                return version
            # Changed between the search and the lock. That change is committed, so the next
            # search sees it and cannot return the same version for the same reason.

    async def _is_usable(
        self, conn: Conn, workspace_id: uuid.UUID, version: Version, *, include_failed: bool
    ) -> bool:
        """The conditions of ``find_document_by_hash`` again, on the locked rows."""
        if version.state == "superseded":
            return False
        if version.state != "failed":
            return True
        latest = await store.latest_number(conn, workspace_id, version.document_id)
        return include_failed and version.number == latest

    async def _write(
        self,
        conn: Conn,
        new: NewUpload,
        failed: Version | None,
        content_hash: bytes,
        key: str,
    ) -> UploadResult:
        """Restart the failed version, or add a new one; then enqueue its job."""
        workspace_id = new.workspace_id
        if failed is not None:
            document_id, version_id = failed.document_id, failed.id
            latest = await store.latest_number(conn, workspace_id, document_id)
            # Activation never replaces a newer version, so an old number would end the new job
            # as superseded.
            number = failed.number if failed.number == latest else latest + 1
            await store.restart_version(
                conn, workspace_id, version_id, number=number, storage_path=key
            )
        else:
            version_id = uuid.uuid4()
            if new.document_id is None:
                document_id, number = uuid.uuid4(), 1
                await store.insert_document(conn, workspace_id, document_id, title=new.title)
            else:
                document_id = new.document_id
                number = await store.latest_number(conn, workspace_id, document_id) + 1
            await store.insert_version(
                conn,
                workspace_id,
                document_id,
                version_id,
                number=number,
                content_hash=content_hash,
                storage_path=key,
            )
        job_id = await queue.enqueue(
            conn,
            workspace_id=workspace_id,
            document_id=document_id,
            version_id=version_id,
            config=_QUEUE_CONFIG,
            traceparent=current_traceparent(),
            request_id=current_request_id(),
        )
        return UploadResult(document_id, version_id, job_id, deduplicated=False)

    async def _discard(self, key: str, upload_id: uuid.UUID) -> None:
        """Delete a file that nothing needs any more. A failure does not fail the upload."""
        try:
            await self._storage.delete(key)
        except StorageUnavailableError:
            # Not the key: the one of an old version came from the database.
            logger.warning("upload %s: a file that is not needed was not deleted", upload_id)
