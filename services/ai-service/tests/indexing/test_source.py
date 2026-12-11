"""The source file: what may be read, and how its bytes become text."""

import hashlib
import traceback
from pathlib import Path

import pytest

from ai_service.indexing.source import FilesystemSourceReader, decode_source
from ai_service.worker.handler import (
    FinalJobError,
    JobErrorCode,
    RetryableJobError,
    describe_exception,
)

SECRET = "secret-marker"  # noqa: S105
CONTENT = b"# Title\r\n\xff raw bytes"


def sha256(data: bytes) -> bytes:
    return hashlib.sha256(data).digest()


# --- Decoding --------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("data", "text"),
    [
        ("# Заголовок\n\n- текст 😀\n".encode(), "# Заголовок\n\n- текст 😀\n"),
        (b"\xef\xbb\xbftext", "text"),
        (b"a\r\nb\r\n\r\nc", "a\nb\n\nc"),
        (b"a\rb\r\rc", "a\nb\n\nc"),
        (b"a\x00b\x00", "ab"),
        # Without the NUL this is one line end, not two.
        (b"a\r\x00\nb", "a\nb"),
        (b"", ""),
    ],
    ids=["plain", "bom", "crlf", "cr", "nul", "nul-inside-crlf", "empty"],
)
def test_decodes_and_normalizes(data: bytes, text: str) -> None:
    # The hash is the one of the uploaded bytes, before any change.
    assert decode_source(data, sha256(data)) == text


@pytest.mark.parametrize(
    "data",
    [
        SECRET.encode() + b"\xff",
        SECRET.encode() + b"\xd0",
        SECRET.encode() + b"\xed\xa0\x80",
        SECRET.encode("utf-16"),
        f"{SECRET} текст".encode("cp1251"),
    ],
    ids=["invalid-byte", "cut-off", "surrogate", "utf-16", "cp1251"],
)
def test_text_that_is_not_utf8_is_a_final_error(data: bytes) -> None:
    with pytest.raises(FinalJobError) as caught:
        decode_source(data, sha256(data))

    assert caught.value.code == JobErrorCode.INVALID_ENCODING
    # A UnicodeDecodeError holds the whole file.
    printed = "".join(traceback.format_exception(caught.value))
    assert SECRET not in printed
    assert "UnicodeDecodeError" not in printed


@pytest.mark.parametrize("data", [b"other text", b"", b"\xff"], ids=["changed", "empty", "invalid"])
def test_file_that_differs_from_the_upload_is_a_final_error(data: bytes) -> None:
    with pytest.raises(FinalJobError) as caught:
        decode_source(data, sha256(b"uploaded text"))

    assert caught.value.code == JobErrorCode.SOURCE_CORRUPTED


# --- Reading ---------------------------------------------------------------------------


@pytest.fixture
def root(tmp_path: Path) -> Path:
    """The documents directory, with files in it and next to it.

    A link leads to each kind of target, one inside the root and two outside.
    """
    root = tmp_path / "documents"
    (root / "ws").mkdir(parents=True)
    (root / "ws" / "a.md").write_bytes(CONTENT)
    (tmp_path / f"{SECRET}.md").write_bytes(CONTENT)
    # Its name starts with the root's: a comparison of strings would let it through.
    (tmp_path / "documents-old").mkdir()
    (tmp_path / "documents-old" / "a.md").write_bytes(CONTENT)
    (root / "inside.md").symlink_to(root / "ws" / "a.md")
    (root / "outside.md").symlink_to(tmp_path / f"{SECRET}.md")
    (root / "outside").symlink_to(tmp_path, target_is_directory=True)
    return root


@pytest.mark.parametrize("key", ["ws/a.md", "ws/../ws/a.md", "inside.md"])
async def test_reads_the_bytes_of_a_file_in_the_root(root: Path, key: str) -> None:
    assert await FilesystemSourceReader(root).read(key) == CONTENT


async def test_root_may_be_a_symlink(root: Path, tmp_path: Path) -> None:
    link = tmp_path / "link"
    link.symlink_to(root, target_is_directory=True)

    assert await FilesystemSourceReader(link).read("ws/a.md") == CONTENT


@pytest.mark.parametrize(
    "key",
    [
        f"ws/{SECRET}.md",
        "ws/a.md/b.md",
        "ws",
        "",
        f"../{SECRET}.md",
        "../documents-old/a.md",
        f"ws/../../{SECRET}.md",
        "outside.md",
        f"outside/{SECRET}.md",
        f"{SECRET}\x00.md",
        f"{SECRET * 100}.md",
    ],
    ids=[
        "missing",
        "below-a-file",
        "directory",
        "empty",
        "parent",
        "sibling-with-the-same-prefix",
        "parent-later",
        "symlink",
        "symlinked-directory",
        "nul",
        "name-too-long",
    ],
)
async def test_anything_else_is_source_unavailable(root: Path, key: str) -> None:
    with pytest.raises(RetryableJobError) as caught:
        await FilesystemSourceReader(root).read(key)

    assert caught.value.code == JobErrorCode.SOURCE_UNAVAILABLE
    # What the worker logs of it: a path may hold a file name of the user.
    assert SECRET not in describe_exception(caught.value)


async def test_absolute_path_is_refused_even_inside_the_root(root: Path) -> None:
    with pytest.raises(RetryableJobError) as caught:
        await FilesystemSourceReader(root).read(str(root / "ws" / "a.md"))

    assert caught.value.code == JobErrorCode.SOURCE_UNAVAILABLE


async def test_missing_root_is_source_unavailable(tmp_path: Path) -> None:
    # The volume is not mounted: a later attempt may find it.
    with pytest.raises(RetryableJobError) as caught:
        await FilesystemSourceReader(tmp_path / "missing").read("ws/a.md")

    assert caught.value.code == JobErrorCode.SOURCE_UNAVAILABLE
