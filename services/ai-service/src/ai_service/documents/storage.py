"""The source files of the documents, on the volume that ai-service shares with ai-worker.

A file is first written to ``tmp/{upload_id}``, outside any transaction, and then renamed to
its final key, so ai-worker never sees a part of one. Keys are relative to the root, as
``ai_service.indexing.source.FilesystemSourceReader`` expects them in ``storage_path``.
"""

import asyncio
import codecs
import errno
import hashlib
import logging
import os
import uuid
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path
from typing import BinaryIO, Final

logger = logging.getLogger(__name__)

_CHUNK_BYTES: Final = 1024 * 1024
_TMP: Final = "tmp"


class StorageUnavailableError(Exception):
    """The volume failed: full, read-only or not mounted. Another try may succeed."""


class UnsupportedFileError(Exception):
    """The file is not UTF-8 text."""


class EmptyFileError(Exception):
    """The file has no text: it is empty or holds only whitespace."""


@dataclass(frozen=True, slots=True)
class StagedFile:
    content_hash: bytes
    size: int


def temporary_key(upload_id: uuid.UUID) -> str:
    return f"{_TMP}/{upload_id}"


def final_key(workspace_id: uuid.UUID, content_hash: bytes, upload_id: uuid.UUID) -> str:
    """The key format of ADR-015. Every upload has its own, so a late delete hits no other."""
    return f"workspaces/{workspace_id}/sha256/{content_hash.hex()}/{upload_id}"


class DocumentStorage:
    """Every method raises ``StorageUnavailableError`` when the file system fails."""

    def __init__(self, root: Path) -> None:
        self._root = root

    async def stage(self, source: BinaryIO, upload_id: uuid.UUID) -> StagedFile:
        """Copy ``source`` to its temporary key, check that it is text, and hash it.

        Raises ``UnsupportedFileError`` or ``EmptyFileError``. The caller deletes the
        temporary file, also after an error.
        """
        return await _run(self._stage, source, upload_id)

    async def publish(self, upload_id: uuid.UUID, key: str) -> None:
        """Move the temporary file to its final key."""
        await _run(self._publish, upload_id, key)

    async def delete(self, key: str) -> None:
        """Delete the file; a missing one is fine."""
        await _run(self._delete, key)

    def _stage(self, source: BinaryIO, upload_id: uuid.UUID) -> StagedFile:
        path = self._root / temporary_key(upload_id)
        # Not the root itself: a missing one means that the volume is not mounted.
        path.parent.mkdir(exist_ok=True)
        digest = hashlib.sha256()
        check = _TextCheck()
        size = 0
        with path.open("xb") as target:
            while chunk := source.read(_CHUNK_BYTES):
                check.feed(chunk)
                digest.update(chunk)
                target.write(chunk)
                size += len(chunk)
            check.finish()
            target.flush()
            os.fsync(target.fileno())
        return StagedFile(content_hash=digest.digest(), size=size)

    def _publish(self, upload_id: uuid.UUID, key: str) -> None:
        target = self._root / key
        target.parent.mkdir(parents=True, exist_ok=True)
        # Atomic: the temporary file is on the same file system.
        os.replace(self._root / temporary_key(upload_id), target)
        # A rename and a new directory survive a power loss only once the directory that
        # holds the entry is synced, so every level up to the root is.
        directory = target.parent
        _fsync_directory(directory)
        while directory != self._root:
            directory = directory.parent
            _fsync_directory(directory)

    def _delete(self, key: str) -> None:
        root = self._root.resolve(strict=True)
        # The directory is resolved, not the file: a symlink is deleted, not its target.
        path = (root / key).parent.resolve() / Path(key).name
        if not path.is_relative_to(root):
            raise PermissionError(errno.EPERM, "the key is outside of the documents directory")
        path.unlink(missing_ok=True)


class _TextCheck:
    """Checks a file chunk by chunk; the rules match what ai-worker can index."""

    def __init__(self) -> None:
        self._decoder = codecs.getincrementaldecoder("utf-8")()
        self._started = False
        self._has_text = False

    def feed(self, chunk: bytes) -> None:
        starts = not self._started
        self._started = True
        # A PDF can be valid UTF-8, but its source is not its text.
        if b"\x00" in chunk or (
            starts and chunk.removeprefix(codecs.BOM_UTF8).startswith(b"%PDF-")
        ):
            raise UnsupportedFileError
        text = self._decode(chunk)
        if starts:
            # A byte order mark is allowed, and is not text.
            text = text.removeprefix("\ufeff")
        self._has_text = self._has_text or bool(text.strip())

    def finish(self) -> None:
        # A character cut off at the end of the file.
        self._decode(b"", final=True)
        if not self._has_text:
            raise EmptyFileError

    def _decode(self, chunk: bytes, *, final: bool = False) -> str:
        try:
            return self._decoder.decode(chunk, final)
        except UnicodeDecodeError:
            # from None: the error holds the text.
            raise UnsupportedFileError from None


def _fsync_directory(path: Path) -> None:
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


async def _run[**P, T](func: Callable[P, T], *args: P.args, **kwargs: P.kwargs) -> T:
    """Run a file operation in a thread, and never leave it running behind.

    Cancelling ``asyncio.to_thread`` does not stop the thread. If the deadline ends during the
    operation, this waits for it first and raises ``CancelledError`` after it. Otherwise the
    clean-up could run before a late rename, and nobody would delete that file.
    """
    work = asyncio.create_task(asyncio.to_thread(func, *args, **kwargs))
    cancelled: asyncio.CancelledError | None = None
    while not work.done():
        try:
            await asyncio.wait({work})
        except asyncio.CancelledError as exc:
            cancelled = exc
    if cancelled is not None:
        if not work.cancelled():
            # Seen here, or asyncio logs it as never retrieved.
            work.exception()
        raise cancelled
    try:
        return work.result()
    except OSError as exc:
        # The errno tells a full disk from a read-only one. Never the message: it has the path.
        logger.warning(
            "document storage: %s failed: %s %s",
            getattr(func, "__name__", "operation").lstrip("_"),
            type(exc).__name__,
            errno.errorcode.get(exc.errno or 0, "no errno"),
        )
        raise StorageUnavailableError from exc
