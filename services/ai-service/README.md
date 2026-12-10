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

Every access to the search tables goes through `ai_service.db.workspace_transaction`
(the queue table has its own rules, see [Indexing queue](#indexing-queue)):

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
them as `ai_service`, and the queue and worker tests also as `ai_worker`. It rolls the
`gateway` and `ai` migrations down and up first, so it deletes every `gateway.*` and `ai.*`
row. It stops a running `ai-worker` for the tests and starts it again at the end.

## Indexing queue

Indexing jobs live in `ai.ingestion_jobs`
([ADR-002](../../docs/decisions/002-indexing-queue-in-postgresql.md)); the code is
`ai_service.queue`. A job goes `queued` → `processing` → `completed`. A retryable error or
an expired lease sends it to `retry_wait` with an exponential backoff and then back to
`processing`. A final error ends it as `failed`, and reaching `max_attempts` ends it as
`dead`. Both `failed` and `dead` also mark the document version `failed` (only a version
that is still `pending` or `indexing`). At most one job per version is active at a time,
so a failed version is retried by enqueueing a new job.

The table is not under RLS: a worker claims the next job of any workspace, then works on
the search tables in `workspace_transaction(conn, job.workspace_id)`.

| Call | Role | Transaction |
| --- | --- | --- |
| `enqueue` | `ai_service` (upload) | the caller's, together with the version insert |
| `claim`, `heartbeat`, `reap` | `ai_worker` | their own; the connection must be idle |
| `complete` | `ai_worker` | the caller's, together with the version activation |
| `retry`, `fail` | `ai_worker` | the caller's `workspace_transaction` for the job's workspace |

A claim gives the job a new `lease_token` and a lease of `lease_duration` (5 minutes). The
worker sends a heartbeat every `heartbeat_interval` (30 seconds) on a connection of its
own. Every later change is fenced by the token: it applies only while the job is still
`processing` under that claim. When `heartbeat`, `complete` or `fail` returns `False`, or
`retry` returns `None`, the lease is lost (the reaper took the job back, and another
worker may already have it), and the worker must stop the job at once and roll back its
transaction. `reap` moves jobs whose lease expired to `retry_wait`, or to `dead` at
`max_attempts`. It skips job rows that another transaction holds locked, and leaves a dead
job for the next pass when its version row stays locked for 2 seconds, so one stuck
transaction cannot stop the recovery of other jobs. The settings are in `QueueConfig`; the
worker reads them from its environment (see [Indexing worker](#indexing-worker)).

To end a job, the worker:

1. stops its heartbeat task. A heartbeat that is still running waits for the ending
   transaction and then returns `False`, which after the end is expected;
2. calls `complete`, `retry` or `fail` first in the ending transaction, before it writes
   the version. The reaper locks the job row before the version row, and the opposite
   order can deadlock with it.

## Indexing worker

`python -m ai_service.worker` runs the queue: the `ai-worker` service in Compose and the
`ai-worker` Deployment in the Helm chart, both from the ai-service image. It connects as
`ai_worker`, processes one job at a time (run more replicas for more), and reaps expired
leases.

**No job handler exists yet.** Until the indexing pipeline adds one, the worker only runs
the reaper and claims nothing, because claiming without a handler would fail real jobs.

| Variable | Default | Meaning |
| --- | --- | --- |
| `AI_SERVICE_DATABASE_URL` | required | Connection URL without a password; libpq reads `PGPASSWORD` |
| `AI_SERVICE_QUEUE_LEASE_S` | `300` | Lease of a claimed job, seconds |
| `AI_SERVICE_QUEUE_HEARTBEAT_S` | `30` | Time between heartbeats; at most half of the lease |
| `AI_SERVICE_QUEUE_BACKOFF_BASE_S` | `10` | Delay before the second attempt; doubles after each one |
| `AI_SERVICE_QUEUE_BACKOFF_CAP_S` | `600` | Longest delay between attempts |
| `AI_SERVICE_WORKER_POLL_INTERVAL_S` | `1` | Time between claims while the queue is empty |
| `AI_SERVICE_WORKER_REAP_INTERVAL_S` | `30` | Time between reaper passes |
| `AI_SERVICE_WORKER_SHUTDOWN_TIMEOUT_S` | `20` | How long a running job may go on after SIGTERM |
| `AI_SERVICE_WORKER_HEALTH_DIR` | `<temp dir>/ai-worker` | Directory of the health files |

**Handlers.** A `JobHandler` (`ai_service.worker.handler`) does the long work in `process`
and returns an `activate` callable. The worker runs `activate` in the transaction that
completes the job, after `complete`, so a handler cannot get the lock order wrong.

| What happens | Result |
| --- | --- |
| `process` and `activate` succeed | `completed` |
| `RetryableJobError`, or any unexpected exception | `retry_wait`, or `dead` at `max_attempts` |
| `FinalJobError` | `failed` |
| The lease is lost | `process` is cancelled; the job and the version are left alone, but what `process` has already committed stays |
| SIGTERM, and the job does not finish in time | `process` is cancelled; `retry_wait` or `dead` with `worker_shutdown` |
| The database is down when the job ends | left to the reaper, once the lease expires |

**Errors.** An exception message can quote the document, so it never reaches
`error_message` or the log. A job error is a `JobErrorCode` with a fixed text, and the log
gets only the exception types and code positions (`describe_exception`).

**Health.** The worker has no HTTP listener. `python -m ai_service.worker.health live`
passes while the event loop runs, and `... ready` while the last reaper pass reached the
database. A database outage makes the worker not ready but does not restart it: it
reconnects with a backoff of 1 to 30 seconds. `live` also fails when a handler keeps
running for more than 10 seconds after its cancellation for a lost lease, because the
worker claims nothing until that handler ends. Kubernetes then restarts the pod; Compose
only marks the container unhealthy.

`AI_SERVICE_WORKER_SHUTDOWN_TIMEOUT_S` is part of the grace period in `compose.yaml`
(`stop_grace_period`) and in the chart (`aiWorker.shutdownTimeoutSeconds`). Raise them
together.
