"""The chunker: where it cuts, what it repeats, and that it never loses text.

Sizes in the examples: a token is 4 bytes of UTF-8, so ``max_tokens=4`` is 16 bytes.
"""

from itertools import pairwise

import pytest

from ai_service.indexing.chunker import Chunk, chunk_text, estimate_tokens


def contents(text: str, *, max_tokens: int, overlap_tokens: int = 0) -> list[str]:
    chunks = chunk_text(text, max_tokens=max_tokens, overlap_tokens=overlap_tokens)
    return [chunk.content for chunk in chunks]


def without_whitespace(text: str) -> str:
    return "".join(text.split())


@pytest.mark.parametrize(
    ("text", "tokens"),
    [("", 0), ("a", 1), ("abcd", 1), ("abcde", 2), ("да", 1), ("дом", 2), ("😀", 1), ("😀a", 2)],
)
def test_estimate_is_the_utf8_size_over_four_rounded_up(text: str, tokens: int) -> None:
    assert estimate_tokens(text) == tokens


# --- Where it cuts ---------------------------------------------------------------------


@pytest.mark.parametrize("text", ["", " ", "\n", "\n\n\n", " \t\n \n\t"])
def test_blank_text_gives_no_chunk(text: str) -> None:
    assert contents(text, max_tokens=500, overlap_tokens=80) == []


def test_short_paragraph_is_one_chunk() -> None:
    chunks = chunk_text("Hello world.", max_tokens=500, overlap_tokens=80)

    assert chunks == [Chunk("Hello world.", token_count=3)]


def test_paragraphs_are_packed_and_blank_lines_between_them_become_one() -> None:
    text = "\n\none  \n  \n\n\ntwo\nlines\n"

    assert contents(text, max_tokens=500) == ["one\n\ntwo\nlines"]


def test_packing_stops_exactly_at_the_maximum() -> None:
    # 7 bytes, 2 for the blank line, and 7 more: 16, the maximum.
    assert contents("aaaaaaa\n\nbbbbbbb", max_tokens=4) == ["aaaaaaa\n\nbbbbbbb"]
    assert contents("aaaaaaa\n\nbbbbbbbb", max_tokens=4) == ["aaaaaaa", "bbbbbbbb"]


@pytest.mark.parametrize(
    ("text", "max_tokens", "expected"),
    [
        ("aaaaaa\nbbbbbb\ncccccc", 4, ["aaaaaa\nbbbbbb", "cccccc"]),
        ("one two three four", 2, ["one two", "three", "four"]),
        ("abcdefghij", 1, ["abcd", "efgh", "ij"]),
        # 2 bytes a letter: a character is never cut in half.
        ("жжж", 1, ["жж", "ж"]),
        ("aжж", 1, ["aж", "ж"]),
        ("😀😀", 1, ["😀", "😀"]),
    ],
    ids=["lines", "words", "characters", "cyrillic", "mixed-width", "emoji"],
)
def test_long_paragraph_is_split_at_lines_then_words_then_characters(
    text: str, max_tokens: int, expected: list[str]
) -> None:
    assert contents(text, max_tokens=max_tokens) == expected


# --- The overlap -----------------------------------------------------------------------


def test_chunk_starts_with_the_last_words_of_the_one_before() -> None:
    # 8 bytes of "one two three" are "wo three": only whole words are repeated.
    assert contents("one two three four five", max_tokens=4, overlap_tokens=2) == [
        "one two three",
        "three four five",
    ]


def test_overlap_shrinks_when_the_next_paragraph_needs_the_room() -> None:
    # "one two" fits the overlap, but next to it only 4 bytes are left, and then none.
    assert contents(f"one two\n\n{'x' * 10}", max_tokens=4, overlap_tokens=2) == [
        "one two",
        f"two\n\n{'x' * 10}",
    ]
    assert contents(f"one two\n\n{'x' * 14}", max_tokens=4, overlap_tokens=2) == [
        "one two",
        "x" * 14,
    ]


# --- Properties ------------------------------------------------------------------------


def document(prefix: str, *, lines: bool = True) -> str:
    """1000 different words, as paragraphs of 50 words in lines of 9, or as one line."""
    parts: list[str] = []
    for i in range(1000):
        end = " "
        if lines and i % 50 == 49:
            end = "\n\n"
        elif lines and i % 9 == 8:
            end = "\n"
        parts.append(f"{prefix}{i}{end}")
    return "".join(parts)


DOCUMENTS = {
    "english": document("word"),
    "russian": document("слово"),
    "emoji": document("😀"),
    "one-line": document("word", lines=False),
}
# The longest word (a Russian one, 13 bytes) fits every maximum here, so no word is cut.
LIMITS = [(4, 0), (4, 3), (20, 0), (20, 5), (500, 0), (500, 80), (500, 499)]


@pytest.mark.parametrize("name", DOCUMENTS)
@pytest.mark.parametrize(("max_tokens", "overlap_tokens"), LIMITS)
def test_every_word_is_kept_in_order_within_the_limits(
    name: str, max_tokens: int, overlap_tokens: int
) -> None:
    words = DOCUMENTS[name].split()
    position = {word: i for i, word in enumerate(words)}

    chunks = chunk_text(DOCUMENTS[name], max_tokens=max_tokens, overlap_tokens=overlap_tokens)

    covered = 0
    for chunk in chunks:
        assert chunk.token_count == estimate_tokens(chunk.content) <= max_tokens
        own = chunk.content.split()
        # A run of the document's words that starts in the part already covered (the
        # overlap) or right after it, and ends with new text.
        start = position[own[0]]
        assert own == words[start : start + len(own)]
        assert start <= covered < start + len(own)
        assert estimate_tokens(" ".join(words[start:covered])) <= overlap_tokens
        covered = start + len(own)
    assert covered == len(words)


@pytest.mark.parametrize("name", DOCUMENTS)
def test_default_limits_do_overlap(name: str) -> None:
    chunks = contents(DOCUMENTS[name], max_tokens=500, overlap_tokens=80)

    assert len(chunks) > 1
    for before, after in pairwise(chunks):
        assert after.split()[0] in before.split()


@pytest.mark.parametrize("overlap_tokens", [0, 2])
@pytest.mark.parametrize("text", ["abcdefghi" * 500, "слово" * 500, "a😀ж" * 500])
def test_word_longer_than_the_maximum_is_kept(text: str, overlap_tokens: int) -> None:
    chunks = chunk_text(f"before {text} after", max_tokens=5, overlap_tokens=overlap_tokens)

    assert all(0 < chunk.token_count <= 5 for chunk in chunks)
    joined = without_whitespace("".join(chunk.content for chunk in chunks))
    if overlap_tokens == 0:
        assert joined == f"before{text}after"
    else:
        # Only whole words are repeated, and the long one is not whole anywhere.
        assert text in joined


@pytest.mark.parametrize("name", DOCUMENTS)
def test_same_input_gives_the_same_chunks(name: str) -> None:
    first = chunk_text(DOCUMENTS[name], max_tokens=20, overlap_tokens=5)

    assert chunk_text(DOCUMENTS[name], max_tokens=20, overlap_tokens=5) == first


# --- The interface ---------------------------------------------------------------------


@pytest.mark.parametrize(
    ("max_tokens", "overlap_tokens", "name"),
    [(0, 0, "max_tokens"), (5, -1, "overlap_tokens"), (5, 5, "overlap_tokens")],
)
def test_rejects_unusable_limits(max_tokens: int, overlap_tokens: int, name: str) -> None:
    with pytest.raises(ValueError, match=f"^{name} must be"):
        chunk_text("text", max_tokens=max_tokens, overlap_tokens=overlap_tokens)


def test_repr_never_shows_the_text() -> None:
    (chunk,) = chunk_text("secret-marker", max_tokens=500, overlap_tokens=0)

    assert "token_count=4" in repr(chunk)
    assert "secret-marker" not in repr(chunk)
