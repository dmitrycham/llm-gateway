"""The vector search over the indexed chunks: all SQL of the answers.

It runs in the caller's ``workspace_transaction`` and also filters by ``workspace_id``: RLS is
the safety net, not the filter (ADR-008).
"""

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
