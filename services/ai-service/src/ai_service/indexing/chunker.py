"""Splits a text into overlapping chunks. Pure and deterministic, with no I/O.

Paragraphs are kept whole when they fit. A longer one is split at line ends, a longer line
at spaces, and a longer word between characters. A chunk starts with the last words of the
one before it, so a sentence cut by a chunk border can still be found.

The time is linear in the size of the text. It is CPU work all the same: call it through
``asyncio.to_thread``.
"""

from collections.abc import Iterator
from dataclasses import dataclass, field
from typing import Final

BYTES_PER_TOKEN: Final = 4


def estimate_tokens(text: str) -> int:
    """About how many tokens an embedding model makes of ``text``.

    An estimate, not a tokenizer: 4 bytes of UTF-8 per token. That is 4 letters in English
    and 2 in Russian, close to what real tokenizers do with each.
    """
    return _tokens(_size(text))


@dataclass(frozen=True, slots=True)
class Chunk:
    # Document text: out of the repr, so it cannot reach a log with it.
    content: str = field(repr=False)
    token_count: int


@dataclass(frozen=True, slots=True)
class _Piece:
    """A part that is never split further, and what joins it to the part before it."""

    separator: str
    text: str


def chunk_text(text: str, *, max_tokens: int, overlap_tokens: int) -> list[Chunk]:
    """Split ``text`` into chunks of at most ``max_tokens``, the overlap included.

    The overlap is whole words, at most ``overlap_tokens``. It gets shorter, down to nothing,
    when the text after it needs the room: every chunk holds new text. No chunk is blank, so
    a blank text gives none.

    Lines lose trailing whitespace, and blank lines between paragraphs become one. The words
    of a line that is split are joined by single spaces.
    """
    if max_tokens < 1:
        raise ValueError(f"max_tokens must be at least 1, got {max_tokens}")
    if not 0 <= overlap_tokens < max_tokens:
        raise ValueError(f"overlap_tokens must be from 0 to max_tokens - 1, got {overlap_tokens}")
    # Sizes are in bytes: unlike token estimates, they add up.
    max_size = max_tokens * BYTES_PER_TOKEN
    overlap_size = overlap_tokens * BYTES_PER_TOKEN

    chunks: list[Chunk] = []
    parts: list[str] = []
    size = 0
    for piece in _pieces(text, max_size):
        piece_size = _size(piece.text)
        joined_size = _size(piece.separator) + piece_size
        if parts and size + joined_size > max_size:
            content = "".join(parts)
            chunks.append(Chunk(content, _tokens(size)))
            overlap = _last_words(content, min(overlap_size, max_size - joined_size))
            parts = [overlap] if overlap else []
            size = _size(overlap)
        if parts:
            parts += (piece.separator, piece.text)
            size += joined_size
        else:
            parts = [piece.text]
            size = piece_size
    if parts:
        chunks.append(Chunk("".join(parts), _tokens(size)))
    return chunks


def _size(text: str) -> int:
    return len(text.encode())


def _tokens(size: int) -> int:
    return -(-size // BYTES_PER_TOKEN)


def _pieces(text: str, max_size: int) -> Iterator[_Piece]:
    for lines in _paragraphs(text):
        paragraph = "\n".join(lines)
        if _size(paragraph) <= max_size:
            yield _Piece("\n\n", paragraph)
            continue
        separator = "\n\n"
        for line in lines:
            yield from _split_line(line, separator, max_size)
            separator = "\n"


def _paragraphs(text: str) -> Iterator[list[str]]:
    """Runs of lines between blank ones."""
    lines: list[str] = []
    for line in text.split("\n"):
        if stripped := line.rstrip():
            lines.append(stripped)
        elif lines:
            yield lines
            lines = []
    if lines:
        yield lines


def _split_line(line: str, separator: str, max_size: int) -> Iterator[_Piece]:
    if _size(line) <= max_size:
        yield _Piece(separator, line)
        return
    for word in line.split():
        for part in _split_word(word, max_size):
            yield _Piece(separator, part)
            separator = ""
        separator = " "


def _split_word(word: str, max_size: int) -> Iterator[str]:
    if _size(word) <= max_size:
        yield word
        return
    start = size = 0
    for i, char in enumerate(word):
        char_size = _size(char)
        # A character has at most 4 bytes, which is one token, so a part is never empty.
        if size + char_size > max_size:
            yield word[start:i]
            start, size = i, 0
        size += char_size
    yield word[start:]


def _last_words(text: str, max_size: int) -> str:
    """The longest run of whole words at the end of ``text`` that fits."""
    start = len(text)
    size = 0
    while start > 0:
        size += _size(text[start - 1])
        if size > max_size:
            break
        start -= 1
    # Cut inside a word: leave the rest of that word out.
    if start > 0 and not text[start - 1].isspace():
        while start < len(text) and not text[start].isspace():
            start += 1
    return text[start:].lstrip()
