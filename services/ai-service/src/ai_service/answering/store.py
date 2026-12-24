"""The two searches over the indexed chunks, by vector and by code: all SQL of the answers.

``answering.retrieval`` merges their results. Both run in the caller's ``workspace_transaction``
and also filter by ``workspace_id``: RLS is the safety net, not the filter (ADR-008).
"""

import re
import uuid
from collections.abc import Sequence
from dataclasses import dataclass, field
from typing import Final

from psycopg.rows import class_row

from ai_service.worker.handler import Conn

# Exact search: every profile is in `exact` mode and has no ANN index. The operator is
# qualified because pgvector lives in `public`. c.id makes the order of equal distances stable.
#
# No relevance threshold. The profiles' `relevance_threshold` is a placeholder of 0 until it is
# measured (LGW-6), and the vectors of the mock provider are random, so about half of their
# similarities are negative. The model decides whether the sources are enough.
_SEARCH: Final = """
SELECT d.id AS document_id, d.active_version_id AS version_id, c.id AS chunk_id,
       d.title, c.content, c.token_count
FROM ai.documents d
JOIN ai.chunk_embeddings e
  ON e.version_id = d.active_version_id AND e.workspace_id = d.workspace_id
JOIN ai.chunks c
  ON c.id = e.chunk_id AND c.version_id = e.version_id AND c.workspace_id = e.workspace_id
WHERE d.workspace_id = %(workspace_id)s AND d.deleted_at IS NULL
  AND e.workspace_id = %(workspace_id)s AND e.profile_id = %(profile_id)s
ORDER BY e.embedding OPERATOR(public.<=>) %(query)s::public.vector, c.id
LIMIT %(limit)s
"""

# The full-text channel (ADR-007).
#
# The configurations are those of the CHECK of `fts_config` in migration 000002. A new language
# must be added here too, or its chunks are never found. Each chunk is searched with the
# configuration that made its `tsv`.
#
# The parser of PostgreSQL can make one token of words that `/` joins, as in a file path:
# `P-409/P-410` can end with the token `/P-410`, so `tsv` does not have the second code. A chunk
# with a joined word and a number of the codes is parsed again, with spaces instead of `/` and
# `:`, and the query text gets the same spaces. The number keeps this to a few chunks, because
# parsing is slow. All other chunks use `tsv`.
#
# MATERIALIZED builds the three queries once. Without it, PostgreSQL moves the function into the
# join and parses the text again for every chunk.
#
# The join with the embeddings gives both channels the same candidates: only chunks that are
# embedded in this profile.
#
# The GIN index on `tsv` is not used: `@@` is not leakproof, so under RLS PostgreSQL checks the
# policy of a row first. The query reads the chunks of the workspace, as the exact search above.
_SEARCH_CODES: Final = """
WITH queries AS MATERIALIZED (
    SELECT config, ('pg_catalog.' || config)::regconfig AS parser_config,
           websearch_to_tsquery(
               ('pg_catalog.' || config)::regconfig, translate(%(codes)s, '/:', '  ')
           ) AS query
    FROM unnest(ARRAY['russian', 'english', 'simple']) AS config
)
SELECT d.id AS document_id, d.active_version_id AS version_id, c.id AS chunk_id,
       d.title, c.content, c.token_count
FROM queries q
JOIN ai.chunks c ON c.fts_config = q.config
CROSS JOIN LATERAL (
    SELECT CASE
        WHEN c.content LIKE ANY (%(numbers)s::text[]) AND c.content ~ '[/:][^[:space:]]'
        THEN to_tsvector(q.parser_config, translate(c.content, '/:', '  '))
        ELSE c.tsv
    END AS tsv
) words
JOIN ai.documents d
  ON d.active_version_id = c.version_id AND d.workspace_id = c.workspace_id
JOIN ai.chunk_embeddings e
  ON e.chunk_id = c.id AND e.version_id = c.version_id AND e.workspace_id = c.workspace_id
WHERE d.workspace_id = %(workspace_id)s AND d.deleted_at IS NULL
  AND c.workspace_id = %(workspace_id)s
  AND e.workspace_id = %(workspace_id)s AND e.profile_id = %(profile_id)s
  AND words.tsv @@ q.query
ORDER BY ts_rank_cd(words.tsv, q.query) DESC, c.id
LIMIT %(limit)s
"""

_NUMBER: Final = re.compile(r"\d+")


@dataclass(frozen=True, slots=True)
class FoundChunk:
    document_id: uuid.UUID
    version_id: uuid.UUID
    chunk_id: uuid.UUID
    # Document text: out of the repr, so it cannot reach a log with it.
    title: str = field(repr=False)
    content: str = field(repr=False)
    token_count: int


async def search(
    conn: Conn, workspace_id: uuid.UUID, *, profile_id: int, query: Sequence[float], limit: int
) -> list[FoundChunk]:
    """Return the chunks nearest to ``query``, the best one first.

    Only chunks of active versions of live documents, embedded in this profile. The caller
    checked that ``query`` comes from the profile's model.
    """
    parameters = {
        "workspace_id": workspace_id,
        "profile_id": profile_id,
        # pgvector's input format. repr is the shortest text that gives the same float back.
        "query": f"[{','.join(map(repr, query))}]",
        "limit": limit,
    }
    async with conn.cursor(row_factory=class_row(FoundChunk)) as cur:
        await cur.execute(_SEARCH, parameters)
        return await cur.fetchall()


async def search_codes(
    conn: Conn, workspace_id: uuid.UUID, *, profile_id: int, codes: Sequence[str], limit: int
) -> list[FoundChunk]:
    """Return the chunks that have at least one of ``codes``, the best one first.

    The same chunks can be found as by ``search``. A code has no quote in it, as
    ``retrieval.find_codes`` returns them.
    """
    parameters = {
        "workspace_id": workspace_id,
        "profile_id": profile_id,
        # Quotes make a phrase: the parts of `P-409` must be next to each other. This syntax
        # never raises an error, whatever the text is.
        "codes": " or ".join(f'"{code}"' for code in codes),
        # LIKE patterns. A chunk with a code has its longest number too, whatever the case of the
        # letters is. Digits need no escape.
        "numbers": [f"%{_longest_number(code)}%" for code in codes],
        "limit": limit,
    }
    async with conn.cursor(row_factory=class_row(FoundChunk)) as cur:
        await cur.execute(_SEARCH_CODES, parameters)
        return await cur.fetchall()


def _longest_number(code: str) -> str:
    return max(_NUMBER.findall(code), key=len, default="")
