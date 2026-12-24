"""``answering.retrieval``: which words are codes, the fusion, and which channels are searched.

No database: the two store functions are recorded stand-ins. What their SQL does is covered by
tests/test_db_answering.py.
"""

import time
import uuid
from collections.abc import Sequence
from dataclasses import dataclass, field
from typing import cast

import pytest

from ai_service.answering import retrieval, store
from ai_service.answering.retrieval import find_codes, fuse
from ai_service.answering.store import FoundChunk
from ai_service.worker.handler import Conn

from .fakes import found

NO_HANG_S = 5.0
WORKSPACE = uuid.UUID(int=1)
CONN = cast("Conn", object())


# --- What is a code ---------------------------------------------------------------------


@pytest.mark.parametrize(
    "code",
    ["D-17", "p-409", "40-1187", "LF_620", "v1.2.3", "ORD-2024-0017", "AB12", "2026"],
)
@pytest.mark.parametrize(
    "sentence",
    [
        "What does {} mean?",
        "I see ({}) on the screen.",
        'The label says "{}", why?',
        "My order is {}.",
        "Is it {}?",
        "Order №{} is late",
        "{}",
    ],
)
def test_a_code_is_found_next_to_punctuation(code: str, sentence: str) -> None:
    assert find_codes(sentence.format(code)) == [code]


@pytest.mark.parametrize(
    "text",
    [
        "60",
        "Within 60 days",
        "600",
        "It costs £75.",
        "1,000",
        "Send an e-mail",
        "rug",
        "What is the return policy?",
        "🙂",
        "_-_",
        "- . / : _",
        "",
    ],
)
def test_words_that_are_not_codes(text: str) -> None:
    assert find_codes(text) == []


@pytest.mark.parametrize(
    ("text", "codes"),
    [
        # A plain number needs four digits, unless a letter or a separator is there.
        ("999 1000", ["1000"]),
        ("A1", ["A1"]),
        ("1.5", ["1.5"]),
        ("12:30", ["12:30"]),
        ("10/24", ["10/24"]),
        # The digit may be in any part of the word.
        ("wi-fi-6", ["wi-fi-6"]),
        # Separators only count inside a word, one at a time.
        ("-D-17-", ["D-17"]),
        ("_AB12_", ["AB12"]),
        ("D--17", []),
        # Letters and digits of other scripts.
        ("код АБ-12", ["АБ-12"]),
    ],
)
def test_the_rule_for_a_code(text: str, codes: list[str]) -> None:
    assert find_codes(text) == codes


@pytest.mark.parametrize(
    ("text", "codes"),
    [
        # The whole word first, then its parts, the last one first.
        ("P-409/P-410", ["P-409/P-410", "P-410", "P-409"]),
        ("error:P-409", ["error:P-409", "P-409"]),
        ("code:P-409/D-17", ["code:P-409/D-17", "D-17", "P-409"]),
        # Only the parts that are codes themselves.
        ("P-409/410", ["P-409/410", "P-409"]),
        ("2024/12", ["2024/12", "2024"]),
        ("P-409/often", ["P-409/often", "P-409"]),
        ("example.com/p/AB12", ["example.com/p/AB12", "AB12"]),
        # No part is a code: the word stays one code, or none.
        ("24/7", ["24/7"]),
        ("10/24/26", ["10/24/26"]),
        ("and/or", []),
        # Only `/` and `:` split a word.
        ("AB12-CD34_EF56.GH78", ["AB12-CD34_EF56.GH78"]),
        # A separator at the end of a word, or two together, are not inside a word.
        ("/P-409:", ["P-409"]),
        ("P-409//P-410", ["P-410", "P-409"]),
    ],
)
def test_the_parts_of_a_joined_word_are_codes_too(text: str, codes: list[str]) -> None:
    assert find_codes(text) == codes


@pytest.mark.parametrize(
    ("text", "codes"),
    [
        ("P-409/P-409", ["P-409/P-409", "P-409"]),
        ("P-409, then error:P-409", ["error:P-409", "P-409"]),
        ("error:P-409, then P-409", ["P-409", "error:P-409"]),
        ("P-1/P-2 P-3/P-4", ["P-3/P-4", "P-4", "P-3", "P-1/P-2", "P-2", "P-1"]),
    ],
)
def test_a_part_comes_once_like_any_other_code(text: str, codes: list[str]) -> None:
    assert find_codes(text) == codes


def test_the_limit_never_drops_a_long_joined_word_in_favour_of_its_parts() -> None:
    parts = [f"E-{i}" for i in range(25)]
    word = "/".join(parts)

    assert find_codes(word) == [word, *reversed(parts)][: retrieval.MAX_CODES]


def test_each_code_comes_once_and_the_last_one_first() -> None:
    assert find_codes("P-409 then D-17, again P-409") == ["P-409", "D-17"]
    assert find_codes("What does D-17 mean?\nAnd P-409?") == ["P-409", "D-17"]


def test_only_the_last_codes_are_kept() -> None:
    codes = [f"E-{i}" for i in range(25)]

    assert retrieval.MAX_CODES == 20
    assert find_codes(" ".join(codes)) == list(reversed(codes))[:20]


def test_repeats_do_not_take_the_place_of_other_codes() -> None:
    assert find_codes("D-17 " + "P-409 " * 30) == ["P-409", "D-17"]


def test_no_code_holds_a_quote_or_a_space() -> None:
    # `store.search_codes` puts each code in quotes.
    text = '"P-409" or \'D-17\' "40-1187"x AB12\u00a0CD34\tEF56\nGH78 a:1&b2|c3 !!1-'

    codes = find_codes(text)

    assert {"P-409", "D-17", "40-1187", "AB12", "CD34", "a:1", "b2", "c3"} <= set(codes)
    assert not any(char == '"' or char.isspace() for code in codes for char in code)


@pytest.mark.parametrize(
    "text",
    [
        "a-" * 500_000,
        "1-" * 500_000,
        "9" * 1_000_000,
        "P-1 " * 250_000,
        "a" * 1_000_000,
        "-" * 1_000_000,
        "1--" * 300_000,
        "P-1/" * 250_000,
        "1:" * 500_000,
        "/".join(f"E-{i}" for i in range(100_000)),
    ],
    ids=[
        "letter-dashes",
        "digit-dashes",
        "digits",
        "many-codes",
        "letters",
        "dashes",
        "double-dashes",
        "joined-codes",
        "joined-numbers",
        "many-distinct-parts",
    ],
)
def test_the_codes_of_a_long_text_are_found_in_linear_time(text: str) -> None:
    started = time.perf_counter()

    find_codes(text)

    assert time.perf_counter() - started < NO_HANG_S


# --- The fusion -------------------------------------------------------------------------


def channel(*numbers: int) -> list[FoundChunk]:
    return [found(n) for n in numbers]


def numbers_of(chunks: Sequence[FoundChunk]) -> list[int]:
    return [chunk.document_id.int for chunk in chunks]


@pytest.mark.parametrize(
    ("nearest", "matched", "expected"),
    [
        pytest.param([], [], [], id="nothing"),
        pytest.param([3, 1, 2], [], [3, 1, 2], id="no-text-match-keeps-the-vector-order"),
        pytest.param([], [2, 1], [2, 1], id="only-text-matches-keep-their-order"),
        pytest.param([1, 2, 3], [3], [3, 1, 2], id="both-channels-beat-one"),
        pytest.param([1, 2], [9], [1, 9, 2], id="a-text-only-chunk-gets-in"),
        pytest.param([1], [2], [1, 2], id="a-tie-puts-the-vector-chunk-first"),
        pytest.param([2], [1], [2, 1], id="a-tie-does-not-depend-on-the-ids"),
        pytest.param([1, 2, 3], [4, 5, 6], [1, 4, 2, 5, 3, 6], id="ties-at-every-rank"),
        pytest.param([1, 2], [2, 1], [1, 2], id="swapped-ranks-keep-the-vector-order"),
    ],
)
def test_the_fusion_of_the_two_channels(
    nearest: list[int], matched: list[int], expected: list[int]
) -> None:
    assert numbers_of(fuse(channel(*nearest), channel(*matched))) == expected


def test_the_last_chunk_of_both_channels_beats_the_first_of_one() -> None:
    nearest = channel(*range(1, 21))
    matched = channel(*range(31, 50), 20)

    assert numbers_of(fuse(nearest, matched))[0] == 20


def test_no_chunk_comes_twice() -> None:
    fused = fuse(channel(1, 2, 3, 4), channel(4, 3, 9))

    assert sorted(numbers_of(fused)) == [1, 2, 3, 4, 9]


# --- Which channels are searched --------------------------------------------------------


@dataclass
class Channels:
    nearest: list[FoundChunk] = field(default_factory=list)
    matched: list[FoundChunk] = field(default_factory=list)
    vector_calls: list[dict[str, object]] = field(default_factory=list)
    code_calls: list[dict[str, object]] = field(default_factory=list)

    async def search(
        self, conn: object, workspace_id: uuid.UUID, **kwargs: object
    ) -> list[FoundChunk]:
        self.vector_calls.append({"conn": conn, "workspace_id": workspace_id, **kwargs})
        return self.nearest[: cast("int", kwargs["limit"])]

    async def search_codes(
        self, conn: object, workspace_id: uuid.UUID, **kwargs: object
    ) -> list[FoundChunk]:
        self.code_calls.append({"conn": conn, "workspace_id": workspace_id, **kwargs})
        return self.matched[: cast("int", kwargs["limit"])]


@pytest.fixture
def channels(monkeypatch: pytest.MonkeyPatch) -> Channels:
    fake = Channels()
    monkeypatch.setattr(store, "search", fake.search)
    monkeypatch.setattr(store, "search_codes", fake.search_codes)
    return fake


async def run_search(text: str, *, limit: int = 6) -> list[FoundChunk]:
    return await retrieval.search(
        CONN, WORKSPACE, profile_id=7, query=[1.0, 0.0], text=text, limit=limit
    )


@pytest.mark.parametrize("text", ["How long does a refund take?", "Within 60 days?", ""])
async def test_without_a_code_only_the_vector_search_runs_with_the_given_limit(
    channels: Channels, text: str
) -> None:
    channels.nearest = channel(*range(1, 31))

    chunks = await run_search(text, limit=4)

    assert numbers_of(chunks) == [1, 2, 3, 4]
    assert channels.vector_calls == [
        {"conn": CONN, "workspace_id": WORKSPACE, "profile_id": 7, "query": [1.0, 0.0], "limit": 4}
    ]
    assert channels.code_calls == []


async def test_with_a_code_both_channels_give_twenty_candidates(channels: Channels) -> None:
    channels.nearest = channel(*range(1, 31))
    channels.matched = channel(99)

    chunks = await run_search("What does P-409 mean?", limit=6)

    assert numbers_of(chunks) == [1, 99, 2, 3, 4, 5]
    assert channels.vector_calls == [
        {"conn": CONN, "workspace_id": WORKSPACE, "profile_id": 7, "query": [1.0, 0.0], "limit": 20}
    ]
    assert channels.code_calls == [
        {"conn": CONN, "workspace_id": WORKSPACE, "profile_id": 7, "codes": ["P-409"], "limit": 20}
    ]


async def test_a_candidate_beyond_the_limit_can_win_by_being_in_both_channels(
    channels: Channels,
) -> None:
    channels.nearest = channel(*range(1, 31))
    channels.matched = channel(20)

    chunks = await run_search("P-409", limit=3)

    assert numbers_of(chunks) == [20, 1, 2]


@pytest.mark.parametrize(
    ("limit", "expected"),
    [
        # The known limit of the README: the two first chunks tie, and the vector one wins.
        pytest.param(1, [1], id="one-chunk-is-the-vector-one"),
        pytest.param(2, [1, 99], id="two-chunks-have-the-text-match"),
    ],
)
async def test_a_chunk_of_the_text_channel_alone_needs_a_limit_of_two(
    channels: Channels, limit: int, expected: list[int]
) -> None:
    channels.nearest = channel(1, 2, 3)
    channels.matched = channel(99)

    assert numbers_of(await run_search("P-409", limit=limit)) == expected


async def test_a_code_without_a_match_gives_the_vector_order(channels: Channels) -> None:
    channels.nearest = channel(5, 3, 8, 1)

    assert numbers_of(await run_search("Where is ZZ-999?")) == [5, 3, 8, 1]
