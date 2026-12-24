"""The ai search tables (migration 000002) under Row-Level Security (ADR-008).

Marked `db`: `make test-db` runs them against the Compose PostgreSQL as ai_service, the
role under the RLS policies, and registers embedding profiles as migrator (ai_service may
only read them). Without the variables of db_settings.py (AI_SERVICE_TEST_DATABASE_URL and
the others) they skip, or fail under AI_SERVICE_TEST_REQUIRE_DB.

Every test uses fresh random workspace and row ids, so a rerun without rolling the
migrations back does not collide with earlier rows. Embedding profiles are global: they
get random ids (retried on a clash) and are deleted after each test.

The RLS policy is evaluated per row, so the fail-closed tests seed a row first: on an
empty table a query has no row to check and returns nothing.

Negative tests change exactly one thing about an otherwise valid row: unique indexes are
checked at row insert, before the foreign keys (after triggers at statement end), so a
row that also clashes with a unique would fail for the wrong reason.
"""

import secrets
import uuid
from collections.abc import AsyncIterator, Awaitable, Callable
from dataclasses import dataclass
from typing import LiteralString

import psycopg
import pytest
from psycopg import errors, sql
from psycopg.pq import TransactionStatus
from psycopg.rows import TupleRow

from ai_service.db import workspace_transaction
from db_rows import Conn, ConnectFactory, insert_document, insert_version
from db_settings import DatabaseSettings

pytestmark = pytest.mark.db

ENGLISH_CONTENT = "The quick brown foxes were jumping over the lazy dogs"
TEST_DIMENSIONS = 3


@pytest.fixture
async def connect(database_settings: DatabaseSettings) -> AsyncIterator[ConnectFactory]:
    """Open ai_service connections; all of them are closed after the test."""
    opened: list[Conn] = []

    async def open_connection() -> Conn:
        conn = await psycopg.AsyncConnection.connect(database_settings.url)
        opened.append(conn)
        return conn

    yield open_connection
    for conn in opened:
        await conn.close()


@pytest.fixture
async def conn(connect: ConnectFactory) -> Conn:
    return await connect()


@pytest.fixture
async def migrator(database_settings: DatabaseSettings) -> AsyncIterator[Conn]:
    conn = await psycopg.AsyncConnection.connect(
        database_settings.migrator_url, password=database_settings.migrator_password
    )
    yield conn
    await conn.close()


async def insert_chunk(
    conn: Conn,
    *,
    chunk_id: uuid.UUID,
    version_id: uuid.UUID,
    workspace_id: uuid.UUID,
    chunk_index: int = 0,
    content: str = ENGLISH_CONTENT,
    token_count: int = 10,
    fts_config: str = "english",
) -> None:
    await conn.execute(
        "INSERT INTO ai.chunks"
        " (id, version_id, workspace_id, chunk_index, content, token_count, fts_config)"
        " VALUES (%s, %s, %s, %s, %s, %s, %s)",
        (chunk_id, version_id, workspace_id, chunk_index, content, token_count, fts_config),
    )


async def insert_embedding(
    conn: Conn,
    *,
    chunk_id: uuid.UUID,
    profile_id: int,
    workspace_id: uuid.UUID,
    version_id: uuid.UUID,
    dimensions: int = TEST_DIMENSIONS,
) -> None:
    vector = "[" + ",".join(str(0.1 * (i + 1)) for i in range(dimensions)) + "]"
    await conn.execute(
        "INSERT INTO ai.chunk_embeddings"
        " (chunk_id, profile_id, workspace_id, version_id, embedding)"
        " VALUES (%s, %s, %s, %s, %s::public.vector)",
        (chunk_id, profile_id, workspace_id, version_id, vector),
    )


@dataclass(frozen=True)
class Tenant:
    """One workspace with a document, its version, a chunk and the chunk's embedding."""

    workspace_id: uuid.UUID
    document_id: uuid.UUID
    version_id: uuid.UUID
    chunk_id: uuid.UUID
    content_hash: bytes
    profile_id: int


class SearchData:
    """Seeds workspaces as ai_service and registers embedding profiles as migrator.

    Profiles are global, so cleanup() deletes them. Their embeddings go first, workspace
    by workspace: FORCE RLS binds migrator, the owner, too.
    """

    def __init__(self, conn: Conn, migrator: Conn) -> None:
        self.conn = conn
        self.migrator = migrator
        self._profiles: list[int] = []
        self._workspaces: list[uuid.UUID] = []

    async def create_profile(self, dimensions: int = TEST_DIMENSIONS) -> int:
        """Insert a profile with a random free smallint id and return the id."""
        for _ in range(20):
            profile_id = secrets.randbelow(32767) + 1
            try:
                async with self.migrator.transaction():
                    await self.migrator.execute(
                        "INSERT INTO ai.embedding_profiles"
                        " (id, provider, model, dimensions, version, relevance_threshold)"
                        " VALUES (%s, %s, %s, %s, %s, %s)",
                        (profile_id, "test", f"model-{uuid.uuid4()}", dimensions, "1", 0.5),
                    )
            except errors.UniqueViolation:
                continue
            self._profiles.append(profile_id)
            return profile_id
        raise AssertionError("no free ai.embedding_profiles id after 20 attempts")

    async def seed_tenant(
        self,
        profile_id: int,
        *,
        fts_config: str = "english",
        content: str = ENGLISH_CONTENT,
    ) -> Tenant:
        conn = self.conn
        tenant = Tenant(
            workspace_id=uuid.uuid4(),
            document_id=uuid.uuid4(),
            version_id=uuid.uuid4(),
            chunk_id=uuid.uuid4(),
            content_hash=secrets.token_bytes(32),
            profile_id=profile_id,
        )
        self._workspaces.append(tenant.workspace_id)
        async with workspace_transaction(conn, tenant.workspace_id):
            await insert_document(
                conn,
                document_id=tenant.document_id,
                workspace_id=tenant.workspace_id,
                fts_config=fts_config,
            )
            await insert_version(
                conn,
                version_id=tenant.version_id,
                document_id=tenant.document_id,
                workspace_id=tenant.workspace_id,
                content_hash=tenant.content_hash,
            )
            await insert_chunk(
                conn,
                chunk_id=tenant.chunk_id,
                version_id=tenant.version_id,
                workspace_id=tenant.workspace_id,
                content=content,
                fts_config=fts_config,
            )
            await insert_embedding(
                conn,
                chunk_id=tenant.chunk_id,
                profile_id=profile_id,
                workspace_id=tenant.workspace_id,
                version_id=tenant.version_id,
            )
        return tenant

    async def cleanup(self) -> None:
        if not self._profiles:
            return
        # A test may leave migrator's transaction open or failed; start clean.
        await self.migrator.rollback()
        for workspace_id in self._workspaces:
            async with workspace_transaction(self.migrator, workspace_id):
                await self.migrator.execute(
                    "DELETE FROM ai.chunk_embeddings WHERE profile_id = ANY(%s)",
                    (self._profiles,),
                )
        async with self.migrator.transaction():
            await self.migrator.execute(
                "DELETE FROM ai.embedding_profiles WHERE id = ANY(%s)", (self._profiles,)
            )


@pytest.fixture
async def data(conn: Conn, migrator: Conn) -> AsyncIterator[SearchData]:
    search_data = SearchData(conn, migrator)
    yield search_data
    await search_data.cleanup()


@pytest.fixture
async def profile_id(data: SearchData) -> int:
    return await data.create_profile()


@dataclass(frozen=True)
class TableCase:
    """A tenant table, the column that identifies a tenant's row, and a real change."""

    table: LiteralString
    key: LiteralString
    tenant_key: Callable[[Tenant], uuid.UUID]
    change: LiteralString

    @property
    def ident(self) -> sql.Identifier:
        return sql.Identifier("ai", self.table)


# Parents first: the order rows are inserted in. Deletes go in reverse.
TABLE_CASES = [
    TableCase("documents", "id", lambda t: t.document_id, "title = 'changed'"),
    TableCase("document_versions", "id", lambda t: t.version_id, "state = 'failed'"),
    TableCase("chunks", "id", lambda t: t.chunk_id, "token_count = 999"),
    TableCase("chunk_embeddings", "chunk_id", lambda t: t.chunk_id, "embedding = '[9,9,9]'"),
]


def _table_id(case: TableCase) -> str:
    return case.table


async def _rows_by_key(conn: Conn, case: TableCase, key: uuid.UUID) -> list[TupleRow]:
    cur = await conn.execute(
        sql.SQL("SELECT * FROM {} WHERE {} = %s").format(case.ident, sql.Identifier(case.key)),
        (key,),
    )
    return await cur.fetchall()


# --- Role ------------------------------------------------------------------------------


async def test_ai_service_role_is_not_superuser_and_does_not_bypass_rls(conn: Conn) -> None:
    cur = await conn.execute(
        "SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user"
    )
    # The current_user check guards the other tests: as any other role they prove nothing.
    assert await cur.fetchone() == ("ai_service", False, False)


async def test_rls_is_enabled_and_forced_on_tenant_tables_only(conn: Conn) -> None:
    cur = await conn.execute(
        "SELECT relname, relrowsecurity, relforcerowsecurity FROM pg_class"
        " WHERE relnamespace = 'ai'::regnamespace AND relname = ANY(%s) ORDER BY relname",
        (["embedding_profiles", *(case.table for case in TABLE_CASES)],),
    )
    assert await cur.fetchall() == [
        ("chunk_embeddings", True, True),
        ("chunks", True, True),
        ("document_versions", True, True),
        ("documents", True, True),
        ("embedding_profiles", False, False),
    ]


@pytest.mark.parametrize("role", ["ai_service", "ai_worker"])
async def test_service_roles_may_only_read_embedding_profiles(conn: Conn, role: str) -> None:
    cur = await conn.execute(
        "SELECT p, has_table_privilege(%s, 'ai.embedding_profiles', p)"
        " FROM unnest(ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE', 'TRUNCATE']) AS p",
        (role,),
    )
    assert dict(await cur.fetchall()) == {
        "SELECT": True,
        "INSERT": False,
        "UPDATE": False,
        "DELETE": False,
        "TRUNCATE": False,
    }


@pytest.mark.parametrize(
    "statement",
    [
        "INSERT INTO ai.embedding_profiles"
        " (id, provider, model, dimensions, version, relevance_threshold)"
        # The existing id: the privilege check comes first, and if it ever passed, the
        # duplicate key still fails the test with UniqueViolation.
        " VALUES (%(id)s, 'test', 'written-by-ai-service', 3, '1', 0.5)",
        "UPDATE ai.embedding_profiles SET relevance_threshold = 0.9 WHERE id = %(id)s",
        "DELETE FROM ai.embedding_profiles WHERE id = %(id)s",
    ],
    ids=["insert", "update", "delete"],
)
async def test_ai_service_cannot_write_embedding_profiles(
    conn: Conn, profile_id: int, statement: LiteralString
) -> None:
    with pytest.raises(errors.InsufficientPrivilege, match="permission denied"):
        async with conn.transaction():
            await conn.execute(statement, {"id": profile_id})

    # The profile is unchanged.
    cur = await conn.execute(
        "SELECT relevance_threshold FROM ai.embedding_profiles WHERE id = %s", (profile_id,)
    )
    assert await cur.fetchall() == [(0.5,)]
    await conn.rollback()


async def test_ai_service_reads_embedding_profiles(conn: Conn, profile_id: int) -> None:
    cur = await conn.execute(
        "SELECT dimensions, distance, search_mode FROM ai.embedding_profiles WHERE id = %s",
        (profile_id,),
    )
    assert await cur.fetchall() == [(TEST_DIMENSIONS, "cosine", "exact")]
    await conn.rollback()


# --- Isolation -------------------------------------------------------------------------


@pytest.mark.parametrize("case", TABLE_CASES, ids=_table_id)
async def test_select_returns_only_rows_of_current_workspace(
    conn: Conn, data: SearchData, profile_id: int, case: TableCase
) -> None:
    a = await data.seed_tenant(profile_id)
    b = await data.seed_tenant(profile_id)

    async with workspace_transaction(conn, a.workspace_id):
        cur = await conn.execute(
            sql.SQL("SELECT {}, workspace_id FROM {}").format(sql.Identifier(case.key), case.ident)
        )
        # Workspace A is fresh: exactly its own row, nothing of B or of earlier runs.
        assert await cur.fetchall() == [(case.tenant_key(a), a.workspace_id)]
        # Not even when asked for B's row by its id.
        assert await _rows_by_key(conn, case, case.tenant_key(b)) == []


async def test_update_and_delete_do_not_reach_other_workspace_rows(
    conn: Conn, data: SearchData, profile_id: int
) -> None:
    a = await data.seed_tenant(profile_id)
    b = await data.seed_tenant(profile_id)
    async with workspace_transaction(conn, b.workspace_id):
        before = {c.table: await _rows_by_key(conn, c, c.tenant_key(b)) for c in TABLE_CASES}

    async with workspace_transaction(conn, a.workspace_id):
        for case in TABLE_CASES:
            cur = await conn.execute(
                sql.SQL("UPDATE {} SET {} WHERE {} = %s").format(
                    case.ident, sql.SQL(case.change), sql.Identifier(case.key)
                ),
                (case.tenant_key(b),),
            )
            assert cur.rowcount == 0, f"UPDATE reached B's row in ai.{case.table}"
        # Children first, so a broken policy shows as rowcount 1, not as an FK error.
        for case in reversed(TABLE_CASES):
            cur = await conn.execute(
                sql.SQL("DELETE FROM {} WHERE {} = %s").format(
                    case.ident, sql.Identifier(case.key)
                ),
                (case.tenant_key(b),),
            )
            assert cur.rowcount == 0, f"DELETE reached B's row in ai.{case.table}"

    async with workspace_transaction(conn, b.workspace_id):
        after = {c.table: await _rows_by_key(conn, c, c.tenant_key(b)) for c in TABLE_CASES}
    assert after == before
    assert all(len(rows) == 1 for rows in after.values())


# --- WITH CHECK ------------------------------------------------------------------------


async def _insert_document_of(conn: Conn, t: Tenant, new_id: uuid.UUID, _profile: int) -> None:
    await insert_document(conn, document_id=new_id, workspace_id=t.workspace_id)


async def _insert_version_of(conn: Conn, t: Tenant, new_id: uuid.UUID, _profile: int) -> None:
    await insert_version(
        conn,
        version_id=new_id,
        document_id=t.document_id,
        workspace_id=t.workspace_id,
        version=2,
    )


async def _insert_chunk_of(conn: Conn, t: Tenant, new_id: uuid.UUID, _profile: int) -> None:
    await insert_chunk(
        conn,
        chunk_id=new_id,
        version_id=t.version_id,
        workspace_id=t.workspace_id,
        chunk_index=1,
    )


async def _insert_embedding_of(conn: Conn, t: Tenant, _new_id: uuid.UUID, profile: int) -> None:
    await insert_embedding(
        conn,
        chunk_id=t.chunk_id,
        profile_id=profile,
        workspace_id=t.workspace_id,
        version_id=t.version_id,
    )


type TenantInsert = Callable[[Conn, Tenant, uuid.UUID, int], Awaitable[None]]


@pytest.mark.parametrize(
    "insert",
    [_insert_document_of, _insert_version_of, _insert_chunk_of, _insert_embedding_of],
    ids=["documents", "document_versions", "chunks", "chunk_embeddings"],
)
async def test_insert_of_other_workspace_row_is_rejected(
    conn: Conn, data: SearchData, profile_id: int, insert: TenantInsert
) -> None:
    a = await data.seed_tenant(profile_id)
    b = await data.seed_tenant(profile_id)
    other_profile = await data.create_profile()
    new_id = uuid.uuid4()

    # The row references B's own parents, so under A only the policy can reject it.
    with pytest.raises(errors.InsufficientPrivilege, match="row-level security"):
        async with workspace_transaction(conn, a.workspace_id):
            await insert(conn, b, new_id, other_profile)

    # Control: the same row is valid in its own workspace.
    async with workspace_transaction(conn, b.workspace_id):
        await insert(conn, b, new_id, other_profile)


@pytest.mark.parametrize("case", TABLE_CASES, ids=_table_id)
async def test_update_cannot_move_row_to_other_workspace(
    conn: Conn, data: SearchData, profile_id: int, case: TableCase
) -> None:
    a = await data.seed_tenant(profile_id)
    b = await data.seed_tenant(profile_id)

    with pytest.raises(errors.InsufficientPrivilege, match="row-level security"):
        async with workspace_transaction(conn, a.workspace_id):
            await conn.execute(
                sql.SQL("UPDATE {} SET workspace_id = %s WHERE {} = %s").format(
                    case.ident, sql.Identifier(case.key)
                ),
                (b.workspace_id, case.tenant_key(a)),
            )


# --- Fail-closed -----------------------------------------------------------------------


@pytest.mark.parametrize("case", TABLE_CASES, ids=_table_id)
async def test_query_on_connection_that_never_set_workspace_raises(
    conn: Conn, connect: ConnectFactory, data: SearchData, profile_id: int, case: TableCase
) -> None:
    await data.seed_tenant(profile_id)
    fresh = await connect()

    # current_setting without missing_ok: the setting was never made on this session.
    with pytest.raises(errors.UndefinedObject):
        await fresh.execute(sql.SQL("SELECT * FROM {}").format(case.ident))


@pytest.mark.parametrize("case", TABLE_CASES, ids=_table_id)
async def test_workspace_does_not_carry_over_to_next_transaction(
    conn: Conn, data: SearchData, profile_id: int, case: TableCase
) -> None:
    # seed_tenant ends with a workspace_transaction on this same connection.
    await data.seed_tenant(profile_id)
    assert conn.info.transaction_status == TransactionStatus.IDLE

    # After the block the setting is '' on this session, and ''::uuid raises.
    with pytest.raises(errors.InvalidTextRepresentation):
        await conn.execute(sql.SQL("SELECT * FROM {}").format(case.ident))
    await conn.rollback()


# --- workspace_transaction -------------------------------------------------------------


@pytest.mark.parametrize("autocommit", [False, True], ids=["transactional", "autocommit"])
async def test_workspace_setting_lives_only_inside_the_block(conn: Conn, autocommit: bool) -> None:
    await conn.set_autocommit(autocommit)
    workspace = uuid.uuid4()

    async with workspace_transaction(conn, workspace) as yielded:
        assert yielded is conn
        cur = await conn.execute("SELECT current_setting('app.workspace_id')")
        assert await cur.fetchone() == (str(workspace),)

    assert conn.info.transaction_status == TransactionStatus.IDLE
    cur = await conn.execute("SELECT current_setting('app.workspace_id', true)")
    row = await cur.fetchone()
    assert row is not None
    assert row[0] in ("", None)
    await conn.rollback()


async def test_refuses_connection_inside_open_transaction(conn: Conn) -> None:
    await conn.execute("SELECT 1")
    assert conn.info.transaction_status == TransactionStatus.INTRANS

    with pytest.raises(RuntimeError, match="INTRANS"):
        async with workspace_transaction(conn, uuid.uuid4()):
            pytest.fail("the block must not run inside an open transaction")

    # The open transaction got no setting: it would have outlived the block.
    cur = await conn.execute("SELECT current_setting('app.workspace_id', true)")
    assert await cur.fetchone() == (None,)
    await conn.rollback()


async def test_refuses_connection_in_failed_transaction(conn: Conn) -> None:
    with pytest.raises(errors.DivisionByZero):
        await conn.execute("SELECT 1 / 0")
    assert conn.info.transaction_status == TransactionStatus.INERROR

    with pytest.raises(RuntimeError, match="INERROR"):
        async with workspace_transaction(conn, uuid.uuid4()):
            pytest.fail("the block must not run inside a failed transaction")
    await conn.rollback()


async def test_block_commits_on_normal_exit(conn: Conn, connect: ConnectFactory) -> None:
    workspace, document = uuid.uuid4(), uuid.uuid4()
    async with workspace_transaction(conn, workspace):
        await insert_document(conn, document_id=document, workspace_id=workspace)

    other = await connect()
    async with workspace_transaction(other, workspace):
        cur = await other.execute("SELECT id FROM ai.documents WHERE id = %s", (document,))
        assert await cur.fetchall() == [(document,)]


async def test_exception_in_block_rolls_back(conn: Conn) -> None:
    class BoomError(Exception):
        pass

    workspace, document = uuid.uuid4(), uuid.uuid4()
    with pytest.raises(BoomError):
        async with workspace_transaction(conn, workspace):
            await insert_document(conn, document_id=document, workspace_id=workspace)
            raise BoomError

    assert conn.info.transaction_status == TransactionStatus.IDLE
    async with workspace_transaction(conn, workspace):
        cur = await conn.execute("SELECT count(*) FROM ai.documents WHERE id = %s", (document,))
        assert await cur.fetchone() == (0,)


# --- Composite foreign keys ------------------------------------------------------------


async def _version_of_other_document(conn: Conn, a: Tenant, b: Tenant, profile: int) -> None:
    # version=2: A's document already has version 1 (UNIQUE (document_id, version)).
    await insert_version(
        conn,
        version_id=uuid.uuid4(),
        document_id=a.document_id,
        workspace_id=b.workspace_id,
        version=2,
    )


async def _chunk_of_other_version(conn: Conn, a: Tenant, b: Tenant, profile: int) -> None:
    # chunk_index=1: A's version already has chunk 0 (UNIQUE (version_id, chunk_index)).
    await insert_chunk(
        conn,
        chunk_id=uuid.uuid4(),
        version_id=a.version_id,
        workspace_id=b.workspace_id,
        chunk_index=1,
    )


async def _embedding_of_other_chunk(conn: Conn, a: Tenant, b: Tenant, profile: int) -> None:
    # A's chunk with A's version: everything but the workspace is consistent. profile is
    # a fresh one, so the (chunk_id, profile_id) key does not clash.
    await insert_embedding(
        conn,
        chunk_id=a.chunk_id,
        profile_id=profile,
        workspace_id=b.workspace_id,
        version_id=a.version_id,
    )


async def _embedding_of_other_version(conn: Conn, a: Tenant, b: Tenant, profile: int) -> None:
    await insert_embedding(
        conn,
        chunk_id=b.chunk_id,
        profile_id=profile,
        workspace_id=b.workspace_id,
        version_id=a.version_id,
    )


type CrossInsert = Callable[[Conn, Tenant, Tenant, int], Awaitable[None]]

EMBEDDING_CHUNK_FKEY = "chunk_embeddings_chunk_id_version_id_workspace_id_fkey"


@pytest.mark.parametrize(
    ("insert", "constraint"),
    [
        (_version_of_other_document, "document_versions_document_id_workspace_id_fkey"),
        (_chunk_of_other_version, "chunks_version_id_workspace_id_fkey"),
        (_embedding_of_other_chunk, EMBEDDING_CHUNK_FKEY),
        (_embedding_of_other_version, EMBEDDING_CHUNK_FKEY),
    ],
    ids=["version-document", "chunk-version", "embedding-chunk", "embedding-version"],
)
async def test_child_with_parent_from_other_workspace_is_rejected(
    conn: Conn, data: SearchData, profile_id: int, insert: CrossInsert, constraint: str
) -> None:
    a = await data.seed_tenant(profile_id)
    b = await data.seed_tenant(profile_id)
    other_profile = await data.create_profile()

    # Under B the row passes the policy (workspace_id = B); its parent belongs to A.
    # Foreign-key checks bypass RLS, so the composite key is what rejects it.
    with pytest.raises(errors.ForeignKeyViolation) as exc_info:
        async with workspace_transaction(conn, b.workspace_id):
            await insert(conn, a, b, other_profile)
    assert exc_info.value.diag.constraint_name == constraint


@pytest.mark.parametrize("same_document", [True, False], ids=["same-document", "other-document"])
async def test_embedding_version_must_be_its_chunks_own_version(
    conn: Conn, data: SearchData, profile_id: int, same_document: bool
) -> None:
    tenant = await data.seed_tenant(profile_id)
    ws = tenant.workspace_id
    other_profile = await data.create_profile()
    other_version = uuid.uuid4()
    async with workspace_transaction(conn, ws):
        document_id = tenant.document_id
        if not same_document:
            document_id = uuid.uuid4()
            await insert_document(conn, document_id=document_id, workspace_id=ws)
        await insert_version(
            conn, version_id=other_version, document_id=document_id, workspace_id=ws, version=2
        )

    # Same workspace, a real version, but not the chunk's: a purge by version_id would
    # miss this embedding, so the key rejects it.
    with pytest.raises(errors.ForeignKeyViolation) as exc_info:
        async with workspace_transaction(conn, ws):
            await insert_embedding(
                conn,
                chunk_id=tenant.chunk_id,
                profile_id=other_profile,
                workspace_id=ws,
                version_id=other_version,
            )
    assert exc_info.value.diag.constraint_name == EMBEDDING_CHUNK_FKEY

    # Control: the same embedding with the chunk's own version is accepted.
    async with workspace_transaction(conn, ws):
        await insert_embedding(
            conn,
            chunk_id=tenant.chunk_id,
            profile_id=other_profile,
            workspace_id=ws,
            version_id=tenant.version_id,
        )


async def test_active_version_must_belong_to_the_document(
    conn: Conn, data: SearchData, profile_id: int
) -> None:
    a = await data.seed_tenant(profile_id)
    b = await data.seed_tenant(profile_id)
    other_document, other_version = uuid.uuid4(), uuid.uuid4()
    async with workspace_transaction(conn, a.workspace_id):
        await insert_document(conn, document_id=other_document, workspace_id=a.workspace_id)
        await insert_version(
            conn,
            version_id=other_version,
            document_id=other_document,
            workspace_id=a.workspace_id,
        )

    set_active = "UPDATE ai.documents SET active_version_id = %s WHERE id = %s"
    # Another document's version in the same workspace.
    with pytest.raises(errors.ForeignKeyViolation) as exc_info:
        async with workspace_transaction(conn, a.workspace_id):
            await conn.execute(set_active, (other_version, a.document_id))
    assert exc_info.value.diag.constraint_name == "documents_active_version_fkey"

    # A version of another workspace's document.
    with pytest.raises(errors.ForeignKeyViolation) as exc_info:
        async with workspace_transaction(conn, b.workspace_id):
            await conn.execute(set_active, (a.version_id, b.document_id))
    assert exc_info.value.diag.constraint_name == "documents_active_version_fkey"

    # Control: the document's own version is accepted.
    async with workspace_transaction(conn, a.workspace_id):
        cur = await conn.execute(set_active, (a.version_id, a.document_id))
        assert cur.rowcount == 1


# --- Unique and CHECK constraints ------------------------------------------------------


async def _duplicate_chunk_index(conn: Conn, t: Tenant) -> None:
    await insert_chunk(
        conn, chunk_id=uuid.uuid4(), version_id=t.version_id, workspace_id=t.workspace_id
    )


async def _duplicate_version_number(conn: Conn, t: Tenant) -> None:
    await insert_version(
        conn,
        version_id=uuid.uuid4(),
        document_id=t.document_id,
        workspace_id=t.workspace_id,
        version=1,
    )


async def _duplicate_content_hash(conn: Conn, t: Tenant) -> None:
    await insert_version(
        conn,
        version_id=uuid.uuid4(),
        document_id=t.document_id,
        workspace_id=t.workspace_id,
        version=2,
        content_hash=t.content_hash,
    )


async def _duplicate_embedding(conn: Conn, t: Tenant) -> None:
    await insert_embedding(
        conn,
        chunk_id=t.chunk_id,
        profile_id=t.profile_id,
        workspace_id=t.workspace_id,
        version_id=t.version_id,
    )


type DuplicateInsert = Callable[[Conn, Tenant], Awaitable[None]]


@pytest.mark.parametrize(
    ("insert", "constraint"),
    [
        (_duplicate_chunk_index, "chunks_version_id_chunk_index_key"),
        (_duplicate_version_number, "document_versions_document_id_version_key"),
        (_duplicate_content_hash, "document_versions_document_id_content_hash_key"),
        (_duplicate_embedding, "chunk_embeddings_pkey"),
    ],
    ids=["chunk-index", "version-number", "content-hash", "embedding-chunk-profile"],
)
async def test_duplicate_is_rejected(
    conn: Conn, data: SearchData, profile_id: int, insert: DuplicateInsert, constraint: str
) -> None:
    tenant = await data.seed_tenant(profile_id)

    with pytest.raises(errors.UniqueViolation) as exc_info:
        async with workspace_transaction(conn, tenant.workspace_id):
            await insert(conn, tenant)
    assert exc_info.value.diag.constraint_name == constraint


async def test_uniques_are_scoped_to_their_parent(
    conn: Conn, data: SearchData, profile_id: int
) -> None:
    tenant = await data.seed_tenant(profile_id)
    ws = tenant.workspace_id
    version_2, other_document = uuid.uuid4(), uuid.uuid4()

    async with workspace_transaction(conn, ws):
        # A new version number with a new file.
        await insert_version(
            conn, version_id=version_2, document_id=tenant.document_id, workspace_id=ws, version=2
        )
        # Chunk index 0 again, in the other version.
        await insert_chunk(conn, chunk_id=uuid.uuid4(), version_id=version_2, workspace_id=ws)
        # The same file in another document.
        await insert_document(conn, document_id=other_document, workspace_id=ws)
        await insert_version(
            conn,
            version_id=uuid.uuid4(),
            document_id=other_document,
            workspace_id=ws,
            content_hash=tenant.content_hash,
        )


async def _version_with(conn: Conn, t: Tenant, **overrides: object) -> None:
    await conn.execute(
        "INSERT INTO ai.document_versions"
        " (id, document_id, workspace_id, version, content_hash, storage_path, state)"
        " VALUES (%(id)s, %(document_id)s, %(workspace_id)s, %(version)s, %(content_hash)s,"
        " 'test', %(state)s)",
        {
            "id": uuid.uuid4(),
            "document_id": t.document_id,
            "workspace_id": t.workspace_id,
            "version": 2,
            "content_hash": secrets.token_bytes(32),
            "state": "pending",
            **overrides,
        },
    )


async def _chunk_with(conn: Conn, t: Tenant, **overrides: object) -> None:
    await conn.execute(
        "INSERT INTO ai.chunks"
        " (id, version_id, workspace_id, chunk_index, content, token_count, fts_config)"
        " VALUES (%(id)s, %(version_id)s, %(workspace_id)s, %(chunk_index)s, 'text',"
        " %(token_count)s, 'english')",
        {
            "id": uuid.uuid4(),
            "version_id": t.version_id,
            "workspace_id": t.workspace_id,
            "chunk_index": 1,
            "token_count": 1,
            **overrides,
        },
    )


@pytest.mark.parametrize(
    ("insert", "overrides", "constraint"),
    [
        (_version_with, {"version": 0}, "document_versions_version_check"),
        (
            _version_with,
            {"content_hash": secrets.token_bytes(31)},
            "document_versions_content_hash_check",
        ),
        (
            _version_with,
            {"content_hash": secrets.token_bytes(33)},
            "document_versions_content_hash_check",
        ),
        (_version_with, {"state": "done"}, "document_versions_state_check"),
        (_chunk_with, {"chunk_index": -1}, "chunks_chunk_index_check"),
        (_chunk_with, {"token_count": -1}, "chunks_token_count_check"),
    ],
    ids=[
        "version-0",
        "hash-31-bytes",
        "hash-33-bytes",
        "unknown-state",
        "negative-chunk-index",
        "negative-token-count",
    ],
)
async def test_check_constraint_rejects_invalid_row(
    conn: Conn,
    data: SearchData,
    profile_id: int,
    insert: Callable[..., Awaitable[None]],
    overrides: dict[str, object],
    constraint: str,
) -> None:
    tenant = await data.seed_tenant(profile_id)

    with pytest.raises(errors.CheckViolation) as exc_info:
        async with workspace_transaction(conn, tenant.workspace_id):
            await insert(conn, tenant, **overrides)
    assert exc_info.value.diag.constraint_name == constraint


@pytest.mark.parametrize("dimensions", [0, 16001])
async def test_profile_dimensions_outside_pgvector_range_are_rejected(
    data: SearchData, dimensions: int
) -> None:
    with pytest.raises(errors.CheckViolation) as exc_info:
        await data.create_profile(dimensions=dimensions)
    assert exc_info.value.diag.constraint_name == "embedding_profiles_dimensions_check"


async def _document_in_config(conn: Conn, t: Tenant, fts_config: str) -> None:
    await insert_document(
        conn, document_id=uuid.uuid4(), workspace_id=t.workspace_id, fts_config=fts_config
    )


async def _chunk_in_config(conn: Conn, t: Tenant, fts_config: str) -> None:
    await insert_chunk(
        conn,
        chunk_id=uuid.uuid4(),
        version_id=t.version_id,
        workspace_id=t.workspace_id,
        chunk_index=1,
        fts_config=fts_config,
    )


type ConfigInsert = Callable[[Conn, Tenant, str], Awaitable[None]]


@pytest.mark.parametrize(
    ("insert", "constraint"),
    [
        (_document_in_config, "documents_fts_config_check"),
        (_chunk_in_config, "chunks_fts_config_check"),
    ],
    ids=["documents", "chunks"],
)
async def test_fts_config_outside_the_list_is_rejected(
    conn: Conn, data: SearchData, profile_id: int, insert: ConfigInsert, constraint: str
) -> None:
    tenant = await data.seed_tenant(profile_id)

    # german is a valid PostgreSQL configuration, but not one of the three the schema
    # (and the tsv CASE) supports.
    with pytest.raises(errors.CheckViolation) as exc_info:
        async with workspace_transaction(conn, tenant.workspace_id):
            await insert(conn, tenant, "german")
    assert exc_info.value.diag.constraint_name == constraint

    # Control: a supported one is accepted.
    async with workspace_transaction(conn, tenant.workspace_id):
        await insert(conn, tenant, "simple")


# --- Full-text search ------------------------------------------------------------------


@pytest.mark.parametrize(
    ("fts_config", "content", "query", "absent"),
    [
        ("english", ENGLISH_CONTENT, "fox jumped", "elephant"),
        ("russian", "Быстрый поиск документов по базе знаний", "документы поиска", "слон"),
        # simple neither stems nor drops stop words: "the" matches, "fox" does not.
        ("simple", ENGLISH_CONTENT, "the foxes", "fox"),
    ],
    ids=["english", "russian", "simple"],
)
async def test_chunk_tsv_is_built_with_the_chunk_config(
    conn: Conn,
    data: SearchData,
    profile_id: int,
    fts_config: str,
    content: str,
    query: str,
    absent: str,
) -> None:
    # english and russian: the query words are other forms of the content words, so only
    # the config's stemmer makes them match. simple: only the exact words match.
    tenant = await data.seed_tenant(profile_id, fts_config=fts_config, content=content)
    search = "SELECT id FROM ai.chunks WHERE tsv @@ websearch_to_tsquery(fts_config::regconfig, %s)"

    async with workspace_transaction(conn, tenant.workspace_id):
        cur = await conn.execute(search, (query,))
        assert await cur.fetchall() == [(tenant.chunk_id,)]
        cur = await conn.execute(search, (absent,))
        assert await cur.fetchall() == []


@pytest.mark.parametrize("fts_config", ["russian", "english", "simple"])
@pytest.mark.parametrize(
    ("content", "code"),
    [
        pytest.param("Errors P-409/P-410: check the filter.", "P-409", id="before-the-slash"),
        pytest.param("Errors P-409/P-410: check the filter.", "P-410", id="after-the-slash"),
        pytest.param("The screen says error:P-409 then.", "P-409", id="after-the-colon"),
        pytest.param("See https://shop.example/p/40-1187", "40-1187", id="end-of-a-link"),
    ],
)
async def test_chunk_tsv_has_the_words_that_a_slash_or_a_colon_joins(
    conn: Conn,
    data: SearchData,
    profile_id: int,
    fts_config: str,
    content: str,
    code: str,
) -> None:
    tenant = await data.seed_tenant(profile_id, fts_config=fts_config, content=content)
    # Quotes make a phrase query, as the search for codes does.
    search = (
        "SELECT id, content FROM ai.chunks"
        " WHERE tsv @@ websearch_to_tsquery(fts_config::regconfig, %s)"
    )

    async with workspace_transaction(conn, tenant.workspace_id):
        cur = await conn.execute(search, (f'"{code}"',))
        # Only `tsv` has spaces instead of the signs: the stored text is unchanged.
        assert await cur.fetchall() == [(tenant.chunk_id, content)]


# --- Embeddings ------------------------------------------------------------------------


async def test_chunk_embeddings_take_a_different_dimension_per_profile(
    conn: Conn, data: SearchData, profile_id: int
) -> None:
    wide_profile = await data.create_profile(dimensions=5)
    tenant = await data.seed_tenant(profile_id)

    async with workspace_transaction(conn, tenant.workspace_id):
        await insert_embedding(
            conn,
            chunk_id=tenant.chunk_id,
            profile_id=wide_profile,
            workspace_id=tenant.workspace_id,
            version_id=tenant.version_id,
            dimensions=5,
        )
        cur = await conn.execute(
            "SELECT profile_id, public.vector_dims(embedding) FROM ai.chunk_embeddings"
            " WHERE chunk_id = %s",
            (tenant.chunk_id,),
        )
        rows = await cur.fetchall()

    assert sorted(rows) == sorted([(profile_id, TEST_DIMENSIONS), (wide_profile, 5)])
