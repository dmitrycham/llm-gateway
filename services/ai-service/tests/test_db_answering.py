"""The vector and hybrid search and a whole answer (ai_service.answering) against PostgreSQL.

Marked `db`, like test_db_search_tables.py, whose rules it shares: the search runs as
``ai_service``, the role under the RLS policies, and profiles are registered as migrator
(``ai_service`` may only read them). Without a database the tests skip.

Every test uses a workspace of its own and a profile of its own (a random provider, so that
no other profile of the database gets in the way of ``load_profile``). The rows of other tests
stay in the database.
"""

import io
import secrets
import uuid
from collections.abc import AsyncIterator, Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import Final

import pytest
from psycopg.rows import dict_row
from psycopg_pool import AsyncConnectionPool

from ai_service.answering import retrieval, store
from ai_service.answering.service import AnswerService, Question
from ai_service.answering.store import FoundChunk
from ai_service.api.chat import MAX_MESSAGE_LENGTH
from ai_service.db import workspace_transaction
from ai_service.documents.storage import DocumentStorage
from ai_service.documents.upload import DocumentUploader, NewUpload
from ai_service.gateway import (
    CallContext,
    EmbeddingResult,
    EmbedRequest,
    FakeGatewayClient,
    IdempotencyHashes,
)
from ai_service.indexing.handler import IndexingHandler
from ai_service.indexing.source import FilesystemSourceReader
from ai_service.indexing.store import EmbeddingProfile
from db_rows import Conn, insert_version
from db_settings import DatabaseSettings
from db_worker import running_worker, wait_for_status
from indexing.fakes import FakeEmbedder
from tools.evals import retrieval as eval_retrieval
from tools.evals.dataset import load_dataset
from tools.evals.fixtures import load_fixtures

pytestmark = pytest.mark.db

# The mock provider's profile, as migration 000004 registers it.
MOCK: Final = EmbeddingProfile(id=1, provider="mock", model="embed", dimensions=768)
DIMENSIONS: Final = 3
TEXT: Final = b"# Refunds\n\nRefunds are paid within 14 days.\n\nShipping is free."
QUERY: Final = [1.0, 0.0, 0.0]
EVAL_DATA: Final = Path(__file__).resolve().parents[3] / "data" / "evaluations"


@dataclass(frozen=True)
class Indexed:
    """A document with an active version and its chunks, in the order of the vectors."""

    workspace_id: uuid.UUID
    document_id: uuid.UUID
    version_id: uuid.UUID
    chunk_ids: list[uuid.UUID]


class Seed:
    """Writes rows as ai_service, and profiles as migrator. ``cleanup`` removes the profiles."""

    def __init__(self, service: Conn, db: Conn) -> None:
        self._service = service
        self._db = db
        self._profiles: list[int] = []
        self._workspaces: set[uuid.UUID] = set()

    async def profile(self, *, dimensions: int = DIMENSIONS) -> int:
        """Register a profile with a random free id and a provider of its own."""
        for _ in range(20):
            profile_id = secrets.randbelow(32000) + 100
            cur = await self._db.execute(
                "INSERT INTO ai.embedding_profiles"
                " (id, provider, model, dimensions, version, relevance_threshold)"
                " VALUES (%s, %s, %s, %s, %s, %s) ON CONFLICT DO NOTHING RETURNING id",
                (profile_id, f"test-{uuid.uuid4().hex}", "model", dimensions, "1", 0),
            )
            if await cur.fetchone() is not None:
                self._profiles.append(profile_id)
                return profile_id
        raise AssertionError("no free ai.embedding_profiles id after 20 attempts")

    async def document(self, workspace_id: uuid.UUID, *, title: str = "Return policy") -> uuid.UUID:
        document_id = uuid.uuid4()
        self._workspaces.add(workspace_id)
        async with workspace_transaction(self._service, workspace_id):
            await self._service.execute(
                "INSERT INTO ai.documents (id, workspace_id, title, fts_config)"
                " VALUES (%s, %s, %s, 'english')",
                (document_id, workspace_id, title),
            )
        return document_id

    async def version(
        self,
        workspace_id: uuid.UUID,
        document_id: uuid.UUID,
        *,
        number: int = 1,
        state: str = "indexed",
    ) -> uuid.UUID:
        version_id = uuid.uuid4()
        async with workspace_transaction(self._service, workspace_id):
            await insert_version(
                self._service,
                version_id=version_id,
                document_id=document_id,
                workspace_id=workspace_id,
                version=number,
                state=state,
            )
        return version_id

    async def chunk(
        self,
        workspace_id: uuid.UUID,
        version_id: uuid.UUID,
        profile_id: int,
        vector: Sequence[float],
        *,
        chunk_id: uuid.UUID | None = None,
        index: int = 0,
        content: str = "Refunds are paid within 14 days.",
        tokens: int = 10,
        fts_config: str = "english",
    ) -> uuid.UUID:
        chunk_id = chunk_id or uuid.uuid4()
        text = "[" + ",".join(map(repr, vector)) + "]"
        async with workspace_transaction(self._service, workspace_id):
            await self._service.execute(
                "INSERT INTO ai.chunks"
                " (id, version_id, workspace_id, chunk_index, content, token_count, fts_config)"
                " VALUES (%s, %s, %s, %s, %s, %s, %s)",
                (chunk_id, version_id, workspace_id, index, content, tokens, fts_config),
            )
            await self._service.execute(
                "INSERT INTO ai.chunk_embeddings"
                " (chunk_id, profile_id, workspace_id, version_id, embedding)"
                " VALUES (%s, %s, %s, %s, %s::public.vector)",
                (chunk_id, profile_id, workspace_id, version_id, text),
            )
        return chunk_id

    async def activate(
        self, workspace_id: uuid.UUID, document_id: uuid.UUID, version_id: uuid.UUID
    ) -> None:
        async with workspace_transaction(self._service, workspace_id):
            await self._service.execute(
                "UPDATE ai.documents SET active_version_id = %s"
                " WHERE id = %s AND workspace_id = %s",
                (version_id, document_id, workspace_id),
            )

    async def delete(self, workspace_id: uuid.UUID, document_id: uuid.UUID) -> None:
        async with workspace_transaction(self._service, workspace_id):
            await self._service.execute(
                "UPDATE ai.documents SET deleted_at = now() WHERE id = %s AND workspace_id = %s",
                (document_id, workspace_id),
            )

    async def indexed(
        self,
        workspace_id: uuid.UUID,
        profile_id: int,
        vectors: Sequence[Sequence[float]],
        *,
        title: str = "Return policy",
        chunk_ids: Sequence[uuid.UUID] | None = None,
    ) -> Indexed:
        """A document whose only version is active, with one chunk for each vector."""
        document_id = await self.document(workspace_id, title=title)
        version_id = await self.version(workspace_id, document_id)
        ids = [
            await self.chunk(
                workspace_id,
                version_id,
                profile_id,
                vector,
                chunk_id=None if chunk_ids is None else chunk_ids[i],
                index=i,
            )
            for i, vector in enumerate(vectors)
        ]
        await self.activate(workspace_id, document_id, version_id)
        return Indexed(workspace_id, document_id, version_id, ids)

    async def cleanup(self) -> None:
        if not self._profiles:
            return
        # A test may leave the connection in a failed transaction; start clean.
        await self._db.rollback()
        for workspace_id in self._workspaces:
            async with workspace_transaction(self._db, workspace_id):
                await self._db.execute(
                    "DELETE FROM ai.chunk_embeddings WHERE profile_id = ANY(%s)", (self._profiles,)
                )
        await self._db.execute(
            "DELETE FROM ai.embedding_profiles WHERE id = ANY(%s)", (self._profiles,)
        )


@pytest.fixture
async def seed(service: Conn, db: Conn) -> AsyncIterator[Seed]:
    seeded = Seed(service, db)
    yield seeded
    await seeded.cleanup()


@pytest.fixture
def ws() -> uuid.UUID:
    return uuid.uuid4()


@pytest.fixture
async def profile_id(seed: Seed) -> int:
    return await seed.profile()


async def find(
    service: Conn,
    workspace_id: uuid.UUID,
    profile_id: int,
    query: Sequence[float] = QUERY,
    limit: int = 10,
    *,
    transaction_of: uuid.UUID | None = None,
) -> list[FoundChunk]:
    """Run the search as the service does: in a transaction of the workspace."""
    async with workspace_transaction(service, transaction_of or workspace_id):
        return await store.search(
            service, workspace_id, profile_id=profile_id, query=query, limit=limit
        )


# --- The order and the limit ------------------------------------------------------------


async def test_chunks_come_in_the_order_of_their_cosine_distance(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    # In the order of insertion: far, near, nearest, opposite.
    vectors = [[0.0, 1.0, 0.0], [1.0, 1.0, 0.0], [1.0, 0.0, 0.0], [-1.0, 0.0, 0.0]]
    doc = await seed.indexed(ws, profile_id, vectors, title="Return policy")

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == [doc.chunk_ids[i] for i in (2, 1, 0, 3)]
    best = found[0]
    assert best.document_id == doc.document_id
    assert best.version_id == doc.version_id
    assert best.title == "Return policy"
    assert best.content == "Refunds are paid within 14 days."
    assert best.token_count == 10


async def test_the_distance_is_the_angle_and_not_the_length(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    # A long vector in a worse direction must not beat a short one in the right direction.
    doc = await seed.indexed(ws, profile_id, [[100.0, 100.0, 0.0], [0.01, 0.0, 0.0]])

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == [doc.chunk_ids[1], doc.chunk_ids[0]]


async def test_the_query_may_have_negative_and_exponent_numbers(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    doc = await seed.indexed(ws, profile_id, [[1e-07, 1.0, -0.5], [1.0, 0.0, 0.0]])

    found = await find(service, ws, profile_id, [1e-07, 0.9, -0.4])

    assert [c.chunk_id for c in found] == [doc.chunk_ids[0], doc.chunk_ids[1]]


async def test_equal_distances_are_ordered_by_chunk_id(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    ids = sorted(uuid.uuid4() for _ in range(4))
    # Inserted in the reverse order, all at the same distance.
    doc = await seed.indexed(ws, profile_id, [QUERY] * 4, chunk_ids=list(reversed(ids)))

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == ids
    assert set(doc.chunk_ids) == set(ids)


async def test_the_limit_keeps_the_nearest_chunks(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    vectors = [[0.0, 1.0, 0.0], [1.0, 3.0, 0.0], [1.0, 1.0, 0.0], [1.0, 0.0, 0.0], [1.0, 0.1, 0.0]]
    doc = await seed.indexed(ws, profile_id, vectors)

    two = await find(service, ws, profile_id, limit=2)
    one = await find(service, ws, profile_id, limit=1)
    many = await find(service, ws, profile_id, limit=50)

    assert [c.chunk_id for c in two] == [doc.chunk_ids[3], doc.chunk_ids[4]]
    assert [c.chunk_id for c in one] == [doc.chunk_ids[3]]
    assert len(many) == 5


async def test_chunks_of_several_documents_are_ranked_together(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    far = await seed.indexed(ws, profile_id, [[0.0, 1.0, 0.0]], title="Far")
    near = await seed.indexed(ws, profile_id, [[1.0, 0.0, 0.0]], title="Near")

    found = await find(service, ws, profile_id)

    assert [(c.title, c.document_id) for c in found] == [
        ("Near", near.document_id),
        ("Far", far.document_id),
    ]


async def test_there_is_no_relevance_threshold(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    # The opposite direction has a negative similarity, and is still returned.
    doc = await seed.indexed(ws, profile_id, [[-1.0, 0.0, 0.0]])

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == doc.chunk_ids


# --- What is not found ------------------------------------------------------------------


async def test_an_empty_workspace_has_no_rows(
    service: Conn, ws: uuid.UUID, profile_id: int
) -> None:
    assert await find(service, ws, profile_id) == []


async def test_a_document_without_chunks_has_no_rows(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    document_id = await seed.document(ws)
    version_id = await seed.version(ws, document_id)
    await seed.activate(ws, document_id, version_id)

    assert await find(service, ws, profile_id) == []


async def test_another_workspace_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    other = uuid.uuid4()
    mine = await seed.indexed(ws, profile_id, [[0.0, 1.0, 0.0]])
    theirs = await seed.indexed(other, profile_id, [[1.0, 0.0, 0.0]])

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == mine.chunk_ids
    assert [c.chunk_id for c in await find(service, other, profile_id)] == theirs.chunk_ids


async def test_the_search_filters_by_the_workspace_it_is_given_too(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    other = uuid.uuid4()
    await seed.indexed(ws, profile_id, [QUERY])
    await seed.indexed(other, profile_id, [QUERY])

    # The transaction belongs to `ws`, and the search asks for `other`: RLS and the filter
    # agree on no row at all, so neither workspace leaks into the other.
    assert await find(service, other, profile_id, transaction_of=ws) == []


async def test_a_deleted_document_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    control = await seed.indexed(ws, profile_id, [[0.0, 1.0, 0.0]])
    gone = await seed.indexed(ws, profile_id, [QUERY])
    await seed.delete(ws, gone.document_id)

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == control.chunk_ids


async def test_a_superseded_version_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    document_id = await seed.document(ws)
    old = await seed.version(ws, document_id, number=1, state="superseded")
    new = await seed.version(ws, document_id, number=2)
    await seed.chunk(ws, old, profile_id, QUERY)
    new_chunk = await seed.chunk(ws, new, profile_id, [0.0, 1.0, 0.0])
    await seed.activate(ws, document_id, new)

    found = await find(service, ws, profile_id)

    assert [(c.chunk_id, c.version_id) for c in found] == [(new_chunk, new)]


async def test_a_version_that_is_not_active_yet_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    document_id = await seed.document(ws)
    active = await seed.version(ws, document_id, number=1)
    pending = await seed.version(ws, document_id, number=2, state="indexing")
    active_chunk = await seed.chunk(ws, active, profile_id, [0.0, 1.0, 0.0])
    await seed.chunk(ws, pending, profile_id, QUERY)
    await seed.activate(ws, document_id, active)

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == [active_chunk]


async def test_a_document_with_no_active_version_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    document_id = await seed.document(ws)
    version_id = await seed.version(ws, document_id, state="indexing")
    await seed.chunk(ws, version_id, profile_id, QUERY)

    assert await find(service, ws, profile_id) == []


async def test_another_profile_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    other_profile = await seed.profile()
    mine = await seed.indexed(ws, profile_id, [[0.0, 1.0, 0.0]])
    await seed.indexed(ws, other_profile, [QUERY])

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == mine.chunk_ids
    assert len(await find(service, ws, other_profile)) == 1


async def test_after_a_second_version_is_active_only_its_chunks_are_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    document_id = await seed.document(ws)
    first = await seed.version(ws, document_id, number=1)
    first_chunks = [
        await seed.chunk(ws, first, profile_id, QUERY, index=0),
        await seed.chunk(ws, first, profile_id, [1.0, 0.1, 0.0], index=1),
    ]
    await seed.activate(ws, document_id, first)
    assert {c.chunk_id for c in await find(service, ws, profile_id)} == set(first_chunks)

    second = await seed.version(ws, document_id, number=2)
    second_chunk = await seed.chunk(ws, second, profile_id, [0.0, 1.0, 0.0])
    # Indexed, but the old version serves until the activation.
    assert {c.chunk_id for c in await find(service, ws, profile_id)} == set(first_chunks)
    await seed.activate(ws, document_id, second)

    found = await find(service, ws, profile_id)

    assert [(c.chunk_id, c.version_id) for c in found] == [(second_chunk, second)]


# --- The hybrid search ------------------------------------------------------------------

FAR: Final = [0.0, 1.0, 0.0]
CODE_TEXT: Final = "Error P-409: the drawer is open."
# A `/` joins two words: `tsv` has each of them because migration 000006 puts a space there.
JOINED_TEXT: Final = "Errors P-408/P-409: check the filter."


async def find_by_codes(
    service: Conn,
    workspace_id: uuid.UUID,
    profile_id: int,
    codes: Sequence[str] = ("P-409",),
    limit: int = 20,
    *,
    transaction_of: uuid.UUID | None = None,
) -> list[FoundChunk]:
    async with workspace_transaction(service, transaction_of or workspace_id):
        return await store.search_codes(
            service, workspace_id, profile_id=profile_id, codes=codes, limit=limit
        )


async def hybrid(
    service: Conn,
    workspace_id: uuid.UUID,
    profile_id: int,
    text: str,
    *,
    query: Sequence[float] = QUERY,
    limit: int = 6,
) -> list[FoundChunk]:
    async with workspace_transaction(service, workspace_id):
        return await retrieval.search(
            service, workspace_id, profile_id=profile_id, query=query, text=text, limit=limit
        )


async def one_chunk(
    seed: Seed,
    workspace_id: uuid.UUID,
    profile_id: int,
    content: str,
    *,
    vector: Sequence[float] = FAR,
    chunk_id: uuid.UUID | None = None,
    fts_config: str = "english",
) -> Indexed:
    """A document whose only version is active, with one chunk of this text."""
    document_id = await seed.document(workspace_id)
    version_id = await seed.version(workspace_id, document_id)
    chunk_id = await seed.chunk(
        workspace_id,
        version_id,
        profile_id,
        vector,
        chunk_id=chunk_id,
        content=content,
        fts_config=fts_config,
    )
    await seed.activate(workspace_id, document_id, version_id)
    return Indexed(workspace_id, document_id, version_id, [chunk_id])


async def test_a_code_finds_its_chunk_although_many_chunks_are_nearer(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    await seed.indexed(ws, profile_id, [[1.0, i / 1000, 0.0] for i in range(25)])
    target = await one_chunk(seed, ws, profile_id, CODE_TEXT, vector=[-1.0, 0.0, 0.0])

    by_vector = await find(service, ws, profile_id, limit=20)
    chunks = await hybrid(service, ws, profile_id, "What does P-409 mean?")

    assert target.chunk_ids[0] not in [c.chunk_id for c in by_vector]
    assert len(chunks) == 6
    (match,) = [c for c in chunks if c.chunk_id == target.chunk_ids[0]]
    assert (match.document_id, match.version_id) == (target.document_id, target.version_id)
    assert (match.title, match.content, match.token_count) == ("Return policy", CODE_TEXT, 10)


@pytest.mark.parametrize(
    ("text", "content"),
    [
        pytest.param("What does P-409/P-410 mean?", "Error P-410: the filter is full.", id="slash"),
        pytest.param("I see error:P-409 on the screen.", CODE_TEXT, id="colon"),
    ],
)
async def test_a_part_of_a_joined_word_finds_its_chunk(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int, text: str, content: str
) -> None:
    await seed.indexed(ws, profile_id, [[1.0, i / 1000, 0.0] for i in range(25)])
    target = await one_chunk(seed, ws, profile_id, content, vector=[-1.0, 0.0, 0.0])

    chunks = await hybrid(service, ws, profile_id, text)

    assert target.chunk_ids[0] in [c.chunk_id for c in chunks]


# The other side: the document joins the codes, and the question has one of them.
@pytest.mark.parametrize(
    ("code", "content"),
    [
        pytest.param("P-409", "Errors P-409/P-410: check the filter.", id="before-the-slash"),
        pytest.param("P-410", "Errors P-409/P-410: check the filter.", id="after-the-slash"),
        pytest.param("P-409", "The screen says error:P-409 then.", id="after-the-colon"),
        pytest.param("P-409", "Press P-409:reset to go on.", id="before-the-colon"),
        pytest.param("P-409", "Errors P-408/P-409/P-410.", id="in-the-middle-of-a-chain"),
        pytest.param("P-409", "Open /errors/P-409 for help.", id="at-the-end-of-a-path"),
        pytest.param(
            "P-409", "See https://example.com/errors/P-409 for help.", id="at-the-end-of-a-url"
        ),
        pytest.param("P-410", "errors p-409/p-410", id="in-lower-case"),
        pytest.param(
            "P-409/P-410", "Errors P-409/P-410: check the filter.", id="the-whole-joined-word"
        ),
        pytest.param("40-1187", "Order it at https://shop.example/p/40-1187", id="product-link"),
    ],
)
async def test_a_code_finds_a_chunk_that_joins_it_to_another_word(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int, code: str, content: str
) -> None:
    target = await one_chunk(seed, ws, profile_id, content)

    chunks = await find_by_codes(service, ws, profile_id, [code])

    assert [c.chunk_id for c in chunks] == target.chunk_ids


# `tsv` has one expression for each configuration, so the spaces are checked in each one. The
# product's default is `russian`.
@pytest.mark.parametrize("fts_config", ["russian", "english", "simple"])
async def test_a_joined_chunk_is_found_with_every_text_configuration(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int, fts_config: str
) -> None:
    target = await one_chunk(
        seed, ws, profile_id, "Ошибки P-409/P-410: проверьте фильтр.", fts_config=fts_config
    )

    chunks = await find_by_codes(service, ws, profile_id, ["P-410"])

    assert [c.chunk_id for c in chunks] == target.chunk_ids


@pytest.mark.parametrize(
    "code",
    ["D-17", "p-409", "40-1187", "LF_620", "v1.2.3", "ORD-2024-0017", "AB12", "2026"],
)
@pytest.mark.parametrize("joined", ["Q-1/{}", "{}/Q-1"], ids=["after", "before"])
async def test_each_kind_of_code_finds_a_chunk_that_joins_it(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int, code: str, joined: str
) -> None:
    content = f"The labels say {joined.format(code.upper())} here."
    target = await one_chunk(seed, ws, profile_id, content)
    await one_chunk(seed, ws, profile_id, "The labels say Q-1/Q-55555 here.")

    chunks = await find_by_codes(service, ws, profile_id, [code])

    assert [c.chunk_id for c in chunks] == target.chunk_ids


# The chunk and the question write the code in the same way, with its `/` or `:`.
@pytest.mark.parametrize(
    ("text", "content"),
    [
        pytest.param("Is support open 24/7?", "Support is open 24/7.", id="round-the-clock"),
        pytest.param("What happens on 10/24?", "The sale ends on 10/24.", id="date"),
        pytest.param("Who calls at 12:30?", "We call you at 12:30.", id="time"),
        pytest.param("What is P-409/P-410?", "Errors P-409/P-410: the filter.", id="two-codes"),
        pytest.param("What is error:P-409?", "The screen says error:P-409.", id="colon"),
    ],
)
async def test_a_whole_joined_code_finds_its_chunk(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int, text: str, content: str
) -> None:
    target = await one_chunk(seed, ws, profile_id, content)
    await one_chunk(seed, ws, profile_id, "Shipping is free.")

    chunks = await find_by_codes(service, ws, profile_id, retrieval.find_codes(text))

    assert [c.chunk_id for c in chunks] == target.chunk_ids


# Each chunk has a joined word and the number of the code: the spaces must not make the code.
@pytest.mark.parametrize(
    "content",
    [
        pytest.param("See pages 408/409 of part P.", id="the-number-alone"),
        pytest.param("Errors P-4090/P-4091.", id="a-longer-number"),
        pytest.param("Errors P/409 and Q-1/P.", id="the-parts-apart"),
        pytest.param("Errors D-409/D-410.", id="another-letter"),
    ],
)
async def test_splitting_a_joined_word_does_not_find_another_code(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int, content: str
) -> None:
    await one_chunk(seed, ws, profile_id, content)

    assert await find_by_codes(service, ws, profile_id) == []


async def test_a_joined_chunk_is_ranked_by_all_of_its_codes(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    low, high = sorted(uuid.uuid4() for _ in range(2))
    await one_chunk(seed, ws, profile_id, "P-409 is an error.", chunk_id=low)
    await one_chunk(seed, ws, profile_id, "Q-1/P-409, Q-2/P-409, Q-3/P-409.", chunk_id=high)

    chunks = await find_by_codes(service, ws, profile_id)

    assert [c.chunk_id for c in chunks] == [high, low]


async def test_a_code_after_a_slash_in_a_document_gets_into_the_chunks_of_the_answer(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    await seed.indexed(ws, profile_id, [[1.0, i / 1000, 0.0] for i in range(25)])
    content = "Errors P-409/P-410: check the filter."
    target = await one_chunk(
        seed, ws, profile_id, content, vector=[-1.0, 0.0, 0.0], fts_config="russian"
    )

    chunks = await hybrid(service, ws, profile_id, "What does P-410 mean?")

    (match,) = [c for c in chunks if c.chunk_id == target.chunk_ids[0]]
    # The text of the chunk comes as it is stored, with its `/`.
    assert match.content == content


@pytest.mark.parametrize(
    "text", ["How long does a refund take?", "What does ZZ-999 mean?", "Is 2031 a leap year?"]
)
async def test_without_a_matching_code_the_chunks_are_those_of_the_vector_search(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int, text: str
) -> None:
    await seed.indexed(ws, profile_id, [[1.0, i / 10, 0.0] for i in range(25)])
    await one_chunk(seed, ws, profile_id, CODE_TEXT)

    chunks = await hybrid(service, ws, profile_id, text)

    assert chunks == await find(service, ws, profile_id, limit=6)


@pytest.mark.parametrize(
    "code",
    ["D-17", "p-409", "40-1187", "LF_620", "v1.2.3", "ORD-2024-0017", "AB12", "2026"],
)
async def test_each_kind_of_code_finds_its_chunk(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int, code: str
) -> None:
    target = await one_chunk(seed, ws, profile_id, f"The label says {code.upper()} here.")
    await one_chunk(seed, ws, profile_id, "The label says Q-55555 here.")

    codes = retrieval.find_codes(f"What does {code} mean?")
    chunks = await find_by_codes(service, ws, profile_id, codes)

    assert [c.chunk_id for c in chunks] == target.chunk_ids


async def test_the_parts_of_a_code_must_be_next_to_each_other(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    await one_chunk(seed, ws, profile_id, "Part P of the manual has 409 pages.")

    assert await find_by_codes(service, ws, profile_id) == []


async def test_a_chunk_with_any_of_the_codes_is_found_once(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    first = await one_chunk(seed, ws, profile_id, "Code D-17.")
    second = await one_chunk(seed, ws, profile_id, "Code P-409.")
    both = await one_chunk(seed, ws, profile_id, "Codes D-17 and P-409.")

    chunks = await find_by_codes(service, ws, profile_id, ["D-17", "P-409"])

    assert sorted(c.chunk_id for c in chunks) == sorted(
        first.chunk_ids + second.chunk_ids + both.chunk_ids
    )


async def test_every_text_configuration_is_searched(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    expected: list[uuid.UUID] = []
    for config in ("russian", "english", "simple"):
        indexed = await one_chunk(seed, ws, profile_id, CODE_TEXT, fts_config=config)
        expected += indexed.chunk_ids

    chunks = await find_by_codes(service, ws, profile_id)

    assert sorted(c.chunk_id for c in chunks) == sorted(expected)


async def test_equal_full_text_ranks_are_ordered_by_chunk_id(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    ids = sorted(uuid.uuid4() for _ in range(4))
    for chunk_id in reversed(ids):
        await one_chunk(seed, ws, profile_id, CODE_TEXT, chunk_id=chunk_id)

    assert [c.chunk_id for c in await find_by_codes(service, ws, profile_id)] == ids


async def test_the_limit_of_the_code_search_keeps_the_best_ranks(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    low, high = sorted(uuid.uuid4() for _ in range(2))
    # The better chunk has the greater ID, so the order of the IDs alone would not keep it.
    await one_chunk(seed, ws, profile_id, "P-409 is an error.", chunk_id=low)
    await one_chunk(seed, ws, profile_id, "P-409. P-409 again. P-409.", chunk_id=high)

    assert [c.chunk_id for c in await find_by_codes(service, ws, profile_id)] == [high, low]
    assert [c.chunk_id for c in await find_by_codes(service, ws, profile_id, limit=1)] == [high]


@pytest.mark.parametrize("content", [CODE_TEXT, JOINED_TEXT], ids=["plain", "joined"])
async def test_neither_channel_finds_what_is_not_searchable(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int, content: str
) -> None:
    other_profile = await seed.profile()
    other = uuid.uuid4()
    control = await one_chunk(seed, ws, profile_id, content)
    theirs = await one_chunk(seed, other, profile_id, content)
    await one_chunk(seed, ws, other_profile, content)
    gone = await one_chunk(seed, ws, profile_id, content)
    await seed.delete(ws, gone.document_id)
    document_id = await seed.document(ws)
    old = await seed.version(ws, document_id, number=1, state="superseded")
    new = await seed.version(ws, document_id, number=2)
    pending = await seed.version(ws, document_id, number=3, state="indexing")
    await seed.chunk(ws, old, profile_id, QUERY, content=content)
    await seed.chunk(ws, pending, profile_id, QUERY, content=content)
    new_chunk = await seed.chunk(ws, new, profile_id, FAR, content="No code here.")
    await seed.activate(ws, document_id, new)

    by_codes = await find_by_codes(service, ws, profile_id)
    both = await hybrid(service, ws, profile_id, "P-409", limit=10)

    assert [c.chunk_id for c in by_codes] == control.chunk_ids
    assert sorted(c.chunk_id for c in both) == sorted([*control.chunk_ids, new_chunk])
    theirs_found = await find_by_codes(service, other, profile_id)
    assert [c.chunk_id for c in theirs_found] == theirs.chunk_ids
    # The transaction belongs to `ws`, and the search asks for `other`: no row at all.
    assert await find_by_codes(service, other, profile_id, transaction_of=ws) == []


@pytest.mark.parametrize(
    "text",
    [
        '"P-409" or (D-17)',
        "a:1&b2|c3",
        "A-1",
        "!!1-",
        "'x1'",
        "<->4-",
        "back\\slash \\1a\\",
        "🙂 P-409 🙂",
        "the or and a",
        'or OR "or"',
        "🙂",
        "",
        # The longest message, as one code of many parts, and as one very long word.
        "1-" * (MAX_MESSAGE_LENGTH // 2),
        "9" * MAX_MESSAGE_LENGTH,
        # And as one word that also gives its parts.
        "P-1/" * (MAX_MESSAGE_LENGTH // 4),
    ],
    ids=[
        "quotes-and-or",
        "operators",
        "short",
        "negation",
        "single-quotes",
        "phrase-operator",
        "backslash",
        "emoji-and-code",
        "stop-words",
        "or",
        "emoji",
        "empty",
        "many-parts",
        "long-word",
        "many-joints",
    ],
)
@pytest.mark.parametrize(
    "content",
    # The second one has numbers of the codes and words joined with `/` and `:`.
    [CODE_TEXT, "Codes P-1/x1, a:1&b2|c3, 4/409 and 9999/1a."],
    ids=["plain", "joined"],
)
async def test_no_question_makes_the_search_fail(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int, text: str, content: str
) -> None:
    indexed = await one_chunk(seed, ws, profile_id, content)

    codes = retrieval.find_codes(text)
    if codes:
        await find_by_codes(service, ws, profile_id, codes)
    chunks = await hybrid(service, ws, profile_id, text)

    assert [c.chunk_id for c in chunks] == indexed.chunk_ids


async def test_a_code_in_no_chunk_gives_no_rows(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    await one_chunk(seed, ws, profile_id, CODE_TEXT)

    assert await find_by_codes(service, ws, profile_id, ["ZZ-999"]) == []


async def test_the_recall_of_the_hybrid_search_over_the_evaluation_set(
    service: Conn, seed: Seed, ws: uuid.UUID
) -> None:
    dataset = load_dataset(EVAL_DATA)
    fixtures = load_fixtures(EVAL_DATA, dataset)
    profile_id = await seed.profile(dimensions=fixtures.manifest.dimensions)
    # IDs in the order of (document, index): equal distances then have the order of
    # `rank_chunks`. The random upper half keeps them free in a database that has old rows.
    base = secrets.randbits(63) << 64
    ordered = sorted(
        zip(dataset.chunks, fixtures.chunk_vectors, strict=True),
        key=lambda item: (item[0].document, item[0].index),
    )
    ids = {chunk.id: uuid.UUID(int=base + i) for i, (chunk, _) in enumerate(ordered)}
    by_id = {ids[chunk.id]: chunk for chunk, _ in ordered}
    for document in dataset.documents:
        document_id = await seed.document(ws, title=document.name)
        version_id = await seed.version(ws, document_id)
        for chunk, vector in ordered:
            if chunk.document == document.name:
                await seed.chunk(
                    ws,
                    version_id,
                    profile_id,
                    vector,
                    chunk_id=ids[chunk.id],
                    index=chunk.index,
                    content=chunk.text,
                    fts_config="russian",
                )
        await seed.activate(ws, document_id, version_id)

    results: list[eval_retrieval.CaseResult] = []
    with_code: list[str] = []
    for case, vector in zip(dataset.cases, fixtures.question_vectors, strict=True):
        if case.type not in eval_retrieval.GROUPS:
            continue
        chunks = await hybrid(service, ws, profile_id, case.search_text, query=vector, limit=20)
        ranked = [by_id[c.chunk_id] for c in chunks]
        if retrieval.find_codes(case.search_text):
            with_code.append(case.id)
        else:
            nearest = eval_retrieval.rank_chunks(vector, dataset.chunks, fixtures.chunk_vectors)
            assert ranked[:10] == nearest[:10], case.id
        ranks = tuple(
            next(
                (
                    rank
                    for rank, chunk in enumerate(ranked, start=1)
                    if eval_retrieval.has_source(chunk, source)
                ),
                # Not among the candidates: outside every k.
                len(dataset.chunks) + 1,
            )
            for source in case.expected
        )
        results.append(eval_retrieval.CaseResult(case, ranks))

    assert len(results) == 33
    assert with_code == ["answerable-05", "answerable-10", "answerable-14"]
    recall = eval_retrieval.mean_recall(results, 5)
    assert recall >= eval_retrieval.mean_recall(eval_retrieval.evaluate(dataset, fixtures), 5)
    assert recall >= eval_retrieval.RECALL_TARGET


# --- A whole answer ---------------------------------------------------------------------


class MockProfileGateway(FakeGatewayClient):
    """The fake gateway, answering embeddings as the mock provider's profile does."""

    def __init__(self) -> None:
        super().__init__(MOCK.dimensions)

    async def embed(self, request: EmbedRequest) -> EmbeddingResult:
        result = await super().embed(request)
        return result.model_copy(update={"provider": MOCK.provider, "model": MOCK.model})


@pytest.fixture
async def pool(database_settings: DatabaseSettings) -> AsyncIterator[AsyncConnectionPool[Conn]]:
    """As the app's pool: autocommit, and the password from PGPASSWORD."""
    opened: AsyncConnectionPool[Conn] = AsyncConnectionPool(
        database_settings.url,
        kwargs={"autocommit": True},
        min_size=1,
        max_size=10,
        open=False,
    )
    await opened.open(wait=True, timeout=10)
    yield opened
    await opened.close()


def question_of(workspace_id: uuid.UUID, message: str) -> Question:
    return Question(
        context=CallContext.with_timeout(workspace_id, "req-1", timeout_s=30.0),
        site_id=uuid.uuid4(),
        idempotency=IdempotencyHashes(
            key_hash=secrets.token_hex(32), request_hash=secrets.token_hex(32)
        ),
        message=message,
        history=[],
    )


async def chunk_ids_of(
    service: Conn, workspace_id: uuid.UUID, version_id: uuid.UUID
) -> set[uuid.UUID]:
    async with (
        workspace_transaction(service, workspace_id),
        service.cursor(row_factory=dict_row) as cur,
    ):
        await cur.execute("SELECT id FROM ai.chunks WHERE version_id = %s", (version_id,))
        return {row["id"] for row in await cur.fetchall()}


@pytest.mark.usefixtures("empty_queue")
async def test_an_uploaded_document_is_found_and_cited_and_a_second_version_replaces_it(
    pool: AsyncConnectionPool[Conn],
    database_settings: DatabaseSettings,
    service: Conn,
    db: Conn,
    ws: uuid.UUID,
    tmp_path: Path,
) -> None:
    root = tmp_path / "documents"
    root.mkdir()
    uploader = DocumentUploader(pool, DocumentStorage(root), max_active_jobs=3)
    handler = IndexingHandler(
        FilesystemSourceReader(root),
        FakeEmbedder(MOCK),
        provider="mock",
        batch_size=2,
        embedding_timeout_s=60.0,
        chunk_max_tokens=100,
        chunk_overlap_tokens=0,
    )
    answers = AnswerService(
        pool,
        MockProfileGateway(),
        provider="mock",
        top_n=6,
        context_max_tokens=3000,
        max_output_tokens=800,
    )
    first = await uploader.upload(
        NewUpload(workspace_id=ws, title="Smoke test", document_id=None, source=io.BytesIO(TEXT))
    )
    async with running_worker(database_settings, handler, tmp_path / "health-1"):
        await wait_for_status(db, first.job_id, "completed")

    answer = await answers.answer(question_of(ws, "How long does the refund take?"))

    assert answer.checked.grounding == "cited"
    (citation,) = answer.checked.citations
    assert citation.label == "S1"
    assert citation.source.document_id == first.document_id
    assert citation.source.version_id == first.version_id
    assert citation.source.title_at_generation == "Smoke test"
    assert citation.source.chunk_id in await chunk_ids_of(service, ws, first.version_id)
    assert answer.replayed is False

    second = await uploader.upload(
        NewUpload(
            workspace_id=ws,
            title="Ignored",
            document_id=first.document_id,
            source=io.BytesIO(b"# Refunds\n\nRefunds now take 30 days."),
        )
    )
    async with running_worker(database_settings, handler, tmp_path / "health-2"):
        await wait_for_status(db, second.job_id, "completed")

    after = await answers.answer(question_of(ws, "How long does the refund take?"))

    (citation,) = after.checked.citations
    assert citation.source.document_id == first.document_id
    assert citation.source.version_id == second.version_id
    assert citation.source.chunk_id in await chunk_ids_of(service, ws, second.version_id)
    assert after.sources == len(await chunk_ids_of(service, ws, second.version_id))


async def test_an_answer_in_an_empty_workspace_has_no_sources_and_is_not_cited(
    pool: AsyncConnectionPool[Conn], ws: uuid.UUID
) -> None:
    answers = AnswerService(
        pool,
        MockProfileGateway(),
        provider="mock",
        top_n=6,
        context_max_tokens=3000,
        max_output_tokens=800,
    )

    answer = await answers.answer(question_of(ws, "Anything there?"))

    assert answer.sources == 0
    assert answer.checked.citations == ()
    assert answer.checked.grounding == "uncited"
