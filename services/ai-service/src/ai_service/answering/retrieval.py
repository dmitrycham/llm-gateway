"""The hybrid search: the vector channel and, for exact codes, the full-text one (ADR-007).

Only the codes of the text go to the full-text channel: the vectors often miss a code such as
``P-409``. The other words do not, because they did not make the results better in a trial
(ADR-007). Without a code, the search is the vector search alone.
"""

import re
import uuid
from collections.abc import Sequence
from typing import Final

from ai_service.answering import store
from ai_service.answering.store import FoundChunk
from ai_service.worker.handler import Conn

# Of each channel.
CANDIDATES: Final = 20
# The usual constant of Reciprocal Rank Fusion: with it, a chunk in both channels beats a chunk
# in one of them (ADR-007).
RRF_K: Final = 60
# A question has a few. The limit keeps the query small for a text that is a list of numbers.
MAX_CODES: Final = 20

# Letters and digits, with single separators inside. The possessive quantifiers never go back, so
# the time is linear in the text. No quote and no space can be in a match: `store.search_codes`
# puts it in quotes.
_WORD: Final = re.compile(r"[^\W_]++(?:[-_./:][^\W_]++)*+")
_DIGIT: Final = re.compile(r"\d")
# The separators that also stand between two codes, or between a word and a code.
_JOINT: Final = re.compile(r"[/:]")
# A shorter plain number ("60 days", "£75") is in too many chunks to find the right one.
_MIN_NUMBER_LENGTH: Final = 4


def find_codes(text: str) -> list[str]:
    """Return the codes of ``text``: words with a digit, such as ``P-409``, ``AB12`` or ``2026``.

    A number without a letter or a separator needs four digits. A code with ``/`` or ``:`` inside
    also gives its parts that are codes themselves: ``P-409/P-410`` gives ``P-409`` and ``P-410``
    too, and ``error:P-409`` gives ``P-409`` too. ``24/7`` stays one code.

    Each code comes once, the last one of the text first, and at most ``MAX_CODES``: the new
    question is at the end of the text, so its codes win over those of the previous one. A whole
    word comes before its parts, so the limit never drops it in favour of them.
    """
    codes: list[str] = []
    for word in _WORD.findall(text):
        if _is_code(word):
            # Without a joint, the only part is the word itself: one more duplicate to remove.
            codes.extend(part for part in _JOINT.split(word) if _is_code(part))
            codes.append(word)
    return list(dict.fromkeys(reversed(codes)))[:MAX_CODES]


def _is_code(word: str) -> bool:
    if _DIGIT.search(word) is None:
        return False
    return not word.isdecimal() or len(word) >= _MIN_NUMBER_LENGTH


def fuse(nearest: Sequence[FoundChunk], matched: Sequence[FoundChunk]) -> list[FoundChunk]:
    """Merge the two channels by Reciprocal Rank Fusion, the best chunk first.

    The score of a chunk is the sum of ``1 / (RRF_K + rank)`` over the channels that have it. Of
    equal scores, the chunks of ``nearest`` come first, in their order.
    """
    chunks: dict[uuid.UUID, FoundChunk] = {}
    scores: dict[uuid.UUID, float] = {}
    for channel in (nearest, matched):
        for rank, chunk in enumerate(channel, start=1):
            chunks.setdefault(chunk.chunk_id, chunk)
            scores[chunk.chunk_id] = scores.get(chunk.chunk_id, 0.0) + 1 / (RRF_K + rank)
    # The sort is stable, also with `reverse`: equal scores keep the order of insertion.
    return sorted(chunks.values(), key=lambda chunk: scores[chunk.chunk_id], reverse=True)


async def search(
    conn: Conn,
    workspace_id: uuid.UUID,
    *,
    profile_id: int,
    query: Sequence[float],
    text: str,
    limit: int,
) -> list[FoundChunk]:
    """Return the best ``limit`` chunks for ``text``, whose vector is ``query``.

    ``limit`` is ``context_top_n``, at most 10, so ``CANDIDATES`` of each channel are enough.

    The caller's transaction is READ COMMITTED: when a version becomes active between the two
    queries, one result can have chunks of the old version and of the new one. Accepted, because
    the next question does not see it.
    """
    codes = find_codes(text)
    if not codes:
        return await store.search(
            conn, workspace_id, profile_id=profile_id, query=query, limit=limit
        )
    nearest = await store.search(
        conn, workspace_id, profile_id=profile_id, query=query, limit=CANDIDATES
    )
    matched = await store.search_codes(
        conn, workspace_id, profile_id=profile_id, codes=codes, limit=CANDIDATES
    )
    return fuse(nearest, matched)[:limit]
