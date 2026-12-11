"""The source file of a document version: reading it and turning its bytes into text."""

import asyncio
import hashlib
from pathlib import Path, PurePosixPath
from typing import Protocol

from ai_service.worker.handler import FinalJobError, JobErrorCode, RetryableJobError


class SourceReader(Protocol):
    """The reading part of ADR-015's ``BlobStore``."""

    async def read(self, key: str) -> bytes:
        """Return the file. Raises ``RetryableJobError`` (source_unavailable)."""
        ...


class FilesystemSourceReader:
    """Reads files under ``root``, the volume that ai-service and ai-worker share."""

    def __init__(self, root: Path) -> None:
        self._root = root

    async def read(self, key: str) -> bytes:
        return await asyncio.to_thread(self._read, key)

    def _read(self, key: str) -> bytes:
        try:
            # Resolved first, so neither ".." nor a symlink can lead out of the root.
            root = self._root.resolve(strict=True)
            path = (root / key).resolve(strict=True)
            # is_file: opening a FIFO would block the thread forever.
            if (
                not PurePosixPath(key).is_absolute()
                and path.is_relative_to(root)
                and path.is_file()
            ):
                return path.read_bytes()
        except (OSError, ValueError) as exc:
            # ValueError: a NUL in the key. The log gets the type alone, not the path
            # (describe_exception).
            raise RetryableJobError(JobErrorCode.SOURCE_UNAVAILABLE) from exc
        raise RetryableJobError(JobErrorCode.SOURCE_UNAVAILABLE)


def decode_source(data: bytes, content_hash: bytes) -> str:
    """Check the file against the version's SHA-256 and return its text.

    Line ends become ``\\n``. NUL is removed: PostgreSQL text cannot store it. Raises
    ``FinalJobError`` (source_corrupted, invalid_encoding).
    """
    if hashlib.sha256(data).digest() != content_hash:
        raise FinalJobError(JobErrorCode.SOURCE_CORRUPTED)
    try:
        # utf-8-sig: a byte order mark is not text.
        text = data.decode("utf-8-sig")
    except UnicodeDecodeError:
        # from None: the error holds the whole file.
        raise FinalJobError(JobErrorCode.INVALID_ENCODING) from None
    return text.replace("\x00", "").replace("\r\n", "\n").replace("\r", "\n")
