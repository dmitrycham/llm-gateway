# ai-service

Python RAG service and worker. See the root README.

## Run

From `services/ai-service`:

```sh
uv sync
uv run uvicorn ai_service.api.app:create_app --factory --host 127.0.0.1 --port 8000
curl -i http://127.0.0.1:8000/internal/health/live
```

The HTTP API follows [`internal-ai.yaml`](../../api/openapi/internal-ai.yaml). Every error,
including 404 and validation errors, uses its `ErrorResponse` format. Every response carries
`X-Request-ID`: the incoming value when it is a valid UUID or ULID, otherwise a new one.

Settings come from environment variables only (no `.env` file is read):

| Variable                         | Default    | Meaning                                       |
|----------------------------------|------------|-----------------------------------------------|
| `AI_SERVICE_POSTGRES_HOST`       | `postgres` | PostgreSQL host for the readiness check       |
| `AI_SERVICE_POSTGRES_PORT`       | `5432`     | PostgreSQL port                               |
| `AI_SERVICE_GATEWAY_HOST`        | `gateway`  | Go Gateway internal listener host             |
| `AI_SERVICE_GATEWAY_PORT`        | `8081`     | Go Gateway internal listener port             |
| `AI_SERVICE_REDIS_HOST`          | unset      | Redis host; unset turns off the Redis check   |
| `AI_SERVICE_REDIS_PORT`          | `6379`     | Redis port                                    |
| `AI_SERVICE_READINESS_TIMEOUT_S` | `1.0`      | Timeout of each readiness check, seconds      |

`/internal/health/ready` answers 503 until PostgreSQL and the gateway accept TCP
connections. For now the checks only open a TCP connection; they become real queries once
the database pool and the HTTP gateway client exist.

## Database

The `ai.*` tables are created by the migrations in [`migrations`](migrations). The search
tables (`ai.documents`, `ai.document_versions`, `ai.chunks`, `ai.chunk_embeddings`) are
under Row-Level Security ([ADR-008](../../docs/decisions/008-row-level-security-on-search-tables.md)):
a row is visible and writable only when its `workspace_id` matches the transaction's
`app.workspace_id` setting, and a query without the setting fails as soon as it checks a
row (one that reads no rows returns nothing).

Every access to `ai.*` goes through `ai_service.db.workspace_transaction`:

```python
async with workspace_transaction(conn, workspace_id) as tx:
    await tx.execute("SELECT ... FROM ai.chunks WHERE workspace_id = %s ...", (workspace_id, ...))
```

It opens a transaction on an idle connection and sets `app.workspace_id` for that
transaction only (`set_config(..., true)`), so a pooled connection never carries a
workspace into the next request. Keep the explicit `workspace_id` filter in every query as
well: indexes need it, and RLS is the safety net, not the filter. Never use a plain
`SET app.workspace_id`: it lasts for the whole session.

The DB tests are marked `db` and skip unless `AI_SERVICE_TEST_DATABASE_URL` is set.
`make test-db` (from the repository root, with the Compose stack running) sets it and runs
them as `ai_service`. It rolls the `gateway` and `ai` migrations down and up first, so it
deletes every `gateway.*` and `ai.*` row.
