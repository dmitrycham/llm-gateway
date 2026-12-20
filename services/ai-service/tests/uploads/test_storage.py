"""The files of an upload: the text check, the hash, the keys, and what a failure leaves."""

import asyncio
import hashlib
import io
import logging
import threading
import uuid
from pathlib import Path
from typing import BinaryIO, cast

import pytest

from ai_service.documents import storage
from ai_service.documents.storage import (
    DocumentStorage,
    EmptyFileError,
    StorageUnavailableError,
    UnsupportedFileError,
    final_key,
    temporary_key,
)

BOM = b"\xef\xbb\xbf"
CHUNK = 1024 * 1024
WORKSPACE = uuid.UUID("00000000-0000-0000-0000-0000000000aa")


@pytest.fixture
def root(tmp_path: Path) -> Path:
    directory = tmp_path / "documents"
    directory.mkdir()
    return directory


@pytest.fixture
def files(root: Path) -> DocumentStorage:
    return DocumentStorage(root)


def source(data: bytes) -> BinaryIO:
    return io.BytesIO(data)


def listing(root: Path) -> list[str]:
    return sorted(str(p.relative_to(root)) for p in root.rglob("*") if p.is_file())


def test_keys_follow_adr_015() -> None:
    upload_id = uuid.uuid4()
    digest = hashlib.sha256(b"x").digest()

    assert temporary_key(upload_id) == f"tmp/{upload_id}"
    assert final_key(WORKSPACE, digest, upload_id) == (
        f"workspaces/{WORKSPACE}/sha256/{digest.hex()}/{upload_id}"
    )


@pytest.mark.parametrize(
    "data",
    [
        b"# Title\n\nbody",
        "Привет, мир".encode(),
        BOM + b"text",
        b"x %PDF- is fine away from the start",
        b"\n\n  a  \n",
    ],
    ids=["ascii", "cyrillic", "bom", "pdf-marker-inside", "whitespace-around"],
)
async def test_stage_accepts_text_and_hashes_the_bytes_as_they_are(
    files: DocumentStorage, root: Path, data: bytes
) -> None:
    upload_id = uuid.uuid4()

    staged = await files.stage(source(data), upload_id)

    assert staged.content_hash == hashlib.sha256(data).digest()
    assert staged.size == len(data)
    assert (root / temporary_key(upload_id)).read_bytes() == data


async def test_a_multibyte_character_across_the_chunk_border_is_accepted(
    files: DocumentStorage,
) -> None:
    # "я" is two bytes, and the first chunk ends after the first of them.
    data = b"a" * (CHUNK - 1) + "я".encode() + b" end"

    staged = await files.stage(source(data), uuid.uuid4())

    assert staged.size == len(data)
    assert staged.content_hash == hashlib.sha256(data).digest()


@pytest.mark.parametrize(
    "data",
    [
        b"\xff\xfe\xfd",
        b"abc\xd1",
        b"\xf0\x9f",
        b"a\x00b",
        b"%PDF-1.7 and more",
        BOM + b"%PDF-1.4",
        b"a" * CHUNK + b"\x00",
        b"a" * (CHUNK - 1) + b"\xd1",
        b"a" * CHUNK + b"\xff",
    ],
    ids=[
        "invalid-utf8",
        "cut-multibyte",
        "cut-four-byte",
        "nul",
        "pdf",
        "bom-pdf",
        "nul-in-second-chunk",
        "cut-at-chunk-border-end",
        "invalid-in-second-chunk",
    ],
)
async def test_stage_refuses_what_is_not_text(files: DocumentStorage, data: bytes) -> None:
    with pytest.raises(UnsupportedFileError):
        await files.stage(source(data), uuid.uuid4())


@pytest.mark.parametrize(
    "data", [b"", b" \n\t ", BOM, BOM + b"\n"], ids=["empty", "whitespace", "bom", "bom-newline"]
)
async def test_stage_refuses_a_file_without_text(files: DocumentStorage, data: bytes) -> None:
    with pytest.raises(EmptyFileError):
        await files.stage(source(data), uuid.uuid4())


async def test_a_refused_file_stays_for_the_caller_to_delete(
    files: DocumentStorage, root: Path
) -> None:
    upload_id = uuid.uuid4()

    with pytest.raises(UnsupportedFileError):
        await files.stage(source(b"\xff"), upload_id)
    await files.delete(temporary_key(upload_id))

    assert listing(root) == []


async def test_publish_moves_the_file_to_its_key(files: DocumentStorage, root: Path) -> None:
    upload_id = uuid.uuid4()
    staged = await files.stage(source(b"hello"), upload_id)
    key = final_key(WORKSPACE, staged.content_hash, upload_id)

    await files.publish(upload_id, key)

    assert listing(root) == [key]
    assert (root / key).read_bytes() == b"hello"


async def test_delete_removes_the_file_and_a_missing_one_is_fine(
    files: DocumentStorage, root: Path
) -> None:
    upload_id = uuid.uuid4()
    await files.stage(source(b"hello"), upload_id)
    key = temporary_key(upload_id)

    await files.delete(key)
    await files.delete(key)

    assert listing(root) == []


async def test_delete_removes_a_symlink_and_not_its_target(
    files: DocumentStorage, root: Path, tmp_path: Path
) -> None:
    target = tmp_path / "outside.txt"
    target.write_text("keep me", encoding="utf-8")
    (root / "tmp").mkdir()
    (root / "tmp" / "link").symlink_to(target)

    await files.delete("tmp/link")

    assert not (root / "tmp" / "link").exists(follow_symlinks=False)
    assert target.read_text(encoding="utf-8") == "keep me"


@pytest.mark.parametrize("key", ["../outside.txt", "tmp/../../outside.txt"])
async def test_delete_refuses_a_key_outside_of_the_directory(
    files: DocumentStorage, tmp_path: Path, key: str
) -> None:
    outside = tmp_path / "outside.txt"
    outside.write_text("keep me", encoding="utf-8")

    with pytest.raises(StorageUnavailableError):
        await files.delete(key)

    assert outside.read_text(encoding="utf-8") == "keep me"


async def test_a_missing_documents_directory_is_unavailable_and_is_not_created(
    tmp_path: Path, caplog: pytest.LogCaptureFixture
) -> None:
    missing = tmp_path / "not-mounted"
    caplog.set_level(logging.DEBUG)

    with pytest.raises(StorageUnavailableError):
        await DocumentStorage(missing).stage(source(b"text"), uuid.uuid4())

    assert not missing.exists()
    # The errno, never the path.
    assert "ENOENT" in caplog.text
    assert str(missing) not in caplog.text


async def test_a_read_only_directory_is_unavailable(
    files: DocumentStorage, root: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    def refuse(*_: object, **__: object) -> None:
        raise OSError(30, "Read-only file system", str(root))

    monkeypatch.setattr(Path, "open", refuse)

    with pytest.raises(StorageUnavailableError) as raised:
        await files.stage(source(b"text"), uuid.uuid4())

    assert isinstance(raised.value.__cause__, OSError)


async def test_publish_syncs_every_directory_up_to_the_root(
    files: DocumentStorage, root: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    upload_id = uuid.uuid4()
    staged = await files.stage(source(b"hello"), upload_id)
    key = final_key(WORKSPACE, staged.content_hash, upload_id)
    synced: list[Path] = []
    monkeypatch.setattr(storage, "_fsync_directory", synced.append)

    await files.publish(upload_id, key)

    expected = (root / key).parent
    assert synced[0] == expected
    assert synced[-1] == root
    assert len(synced) == len(Path(key).parts)


class BlockingSource:
    """A source whose read waits in the thread until the test releases it."""

    def __init__(self, data: bytes) -> None:
        self._data = io.BytesIO(data)
        self.entered = threading.Event()
        self.release = threading.Event()

    def read(self, size: int) -> bytes:
        self.entered.set()
        assert self.release.wait(timeout=10), "the test never released the read"
        return self._data.read(size)


async def test_a_cancelled_stage_waits_for_its_thread_before_it_ends(
    files: DocumentStorage, root: Path
) -> None:
    blocking = BlockingSource(b"hello")
    upload_id = uuid.uuid4()
    task = asyncio.create_task(files.stage(cast("BinaryIO", blocking), upload_id))
    await asyncio.to_thread(blocking.entered.wait, 10)

    task.cancel()
    # The thread cannot be stopped: the call must not end while it runs.
    for _ in range(20):
        await asyncio.sleep(0)
    assert not task.done()
    blocking.release.set()
    with pytest.raises(asyncio.CancelledError):
        await task

    # The file is complete when the caller's clean-up runs, so that it can delete it.
    assert (root / temporary_key(upload_id)).read_bytes() == b"hello"
