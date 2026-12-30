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
| `AI_SERVICE_DATABASE_URL`        | unset      | Connection URL as `ai_service`, without a password; libpq reads `PGPASSWORD`. Unset: no connection pool |
| `AI_SERVICE_DB_POOL_MAX_SIZE`    | `20`       | Largest number of database connections        |
| `AI_SERVICE_INTERNAL_API_TOKEN`  | unset      | Token that callers send to `/internal/v1/*`. Unset: every call is `401` |
| `AI_SERVICE_MAX_DEADLINE_MS`     | `60000`    | Largest accepted `X-Request-Deadline-Ms`      |
| `AI_SERVICE_DOCUMENTS_DIR`       | unset      | Root of the source files, shared with ai-worker. Unset: every upload is `503` |
| `AI_SERVICE_UPLOAD_MAX_BYTES`    | `10485760` | Largest source file                           |
| `AI_SERVICE_UPLOAD_MAX_ACTIVE_JOBS` | `3`     | Active indexing jobs per workspace            |
| `AI_SERVICE_GATEWAY_SERVICE_TOKEN` | unset    | The gateway's `GATEWAY_SERVICE_TOKEN`. Unset: `chat/generate` is `503` |
| `AI_SERVICE_EMBEDDING_PROVIDER`  | unset      | `mock` or `ollama`, the gateway's `LLM_PROVIDER`: picks the embedding profile |
| `AI_SERVICE_CONTEXT_TOP_N`       | `6`        | Most chunks in the prompt, 1 to 10            |
| `AI_SERVICE_CONTEXT_MAX_TOKENS`  | `3000`     | Estimated tokens of all chunks together       |
| `AI_SERVICE_HISTORY_MAX_MESSAGES` | `6`       | Most history messages; more are `422`         |
| `AI_SERVICE_ANSWER_MAX_OUTPUT_TOKENS` | `800` | Longest answer, in tokens of the model        |

`AI_SERVICE_DOCUMENTS_DIR` needs the database URL and `AI_SERVICE_INTERNAL_API_TOKEN`, and
`AI_SERVICE_GATEWAY_SERVICE_TOKEN` needs both of them and `AI_SERVICE_EMBEDDING_PROVIDER`: without
them the service does not start.

The two tokens are different secrets, both printable ASCII without spaces. The service has the
gateway's token because it calls the models itself when it answers a question. Its callers must
not have that token: with it they could call the models directly, for any workspace and without
the citation check. They only get `AI_SERVICE_INTERNAL_API_TOKEN`.

The service starts while PostgreSQL is down. `/internal/health/ready` answers 503 until a
`SELECT 1` through the connection pool succeeds and the gateway reports ready. Without
`AI_SERVICE_DATABASE_URL` (the k3s pods) there is no pool, and the PostgreSQL check only opens a
TCP connection to `AI_SERVICE_POSTGRES_HOST`.

Every `/internal/v1/*` call needs `Authorization: Bearer <AI_SERVICE_INTERNAL_API_TOKEN>`,
`X-Request-ID` and `X-Request-Deadline-Ms`. The token is checked first, before the headers and
before any byte of the body is read. The deadline covers the whole request, the reading of the
body included; when it ends, the answer is `504 timeout`.

## Metrics

`GET /metrics` (Prometheus, ADR-011) is on the same port and needs no token, like the health
probes: the whole listener is internal. It is not in `internal-ai.yaml`. ai-worker has no metrics
yet.

| Metric | Type | Labels |
| --- | --- | --- |
| `ai_service_http_requests_total` | counter | `route`, `status` |
| `ai_service_http_request_duration_seconds` | histogram | `route` |
| `ai_service_http_requests_in_flight` | gauge | none |

- The Python and process metrics of the library (`python_*`, `process_*`) are there too. The
  process ones exist only on Linux.
- `route` is the method and the full path template, for example
  `POST /internal/v1/workspaces/{workspace_id}/documents`, or `unmatched` when the router answers
  `404` or `405`. IDs and unknown methods never become a label.
- `status` is the HTTP status. `499` is used only when the handler produced no response,
  because the client left or the request was cancelled. A disconnect that the handler answers keeps
  that status: usually `200`, or `400` while the body is being read.
- Health probes and `/metrics` itself are not counted, and `/metrics` is never traced.

## Uploading documents

`POST /internal/v1/workspaces/{workspace_id}/documents` takes `multipart/form-data` with `file`,
`title` (1 to 200 characters) and optionally `document_id`, which adds a version to that
document. It answers `202` with `document_id`, `version_id`, `job_id` and `deduplicated` before
the indexing starts. The code is `ai_service.documents`:

1. **Stage.** The file is copied to `tmp/{upload_id}` under the documents directory, hashed
   (SHA-256) and checked: it must be UTF-8 text (a byte order mark is allowed) and have some
   text. The file name and the `Content-Type` of the part are ignored.
2. **Commit.** One transaction takes the workspace's upload lock, looks for the same content,
   checks the job limit, writes the document, the version and the job, and as its last step
   renames the file to `workspaces/{workspace_id}/sha256/{hash}/{upload_id}`. So a committed
   version always has its file ([ADR-015](../../docs/decisions/015-blobstore-volume-then-s3.md)).
3. **Clean up.** The temporary file is always deleted, and the final one too when the transaction
   failed before its `COMMIT`.

**Deduplication.** The same content creates nothing and returns the existing IDs with
`deduplicated: true`, also for parallel uploads. The title does not matter. What counts as the
same content:

| Where the version is | States that count |
| --- | --- |
| In the target document (`document_id`) | Every state; a `failed` one is retried |
| In another document of the workspace | `indexed`, `indexing`, `pending` |
| The same, for an upload without `document_id` | Also `failed`, if it is the document's latest version: it is retried |

Deleted documents and other workspaces never count.

**Retry of a failed version.** The same content again makes the `failed` version `pending` with a
new file and a new job (`deduplicated: false`). Its chunks and embeddings are kept and reused. If
the document has a newer version, the retried one gets the next version number; otherwise the
worker would not activate it.

| Status | `code` | When |
| --- | --- | --- |
| 400 | `invalid_request` | Missing or invalid header; not multipart, or malformed; a second file or a third text field; a body that does not end with its closing boundary, so one that was cut off |
| 401 | `unauthenticated` | Missing or wrong token, or none is configured |
| 404 | `not_found` | `document_id` is unknown, deleted or in another workspace |
| 413 | `file_too_large` | The file is above `AI_SERVICE_UPLOAD_MAX_BYTES` |
| 422 | `validation_failed` | A broken field, a file without text, a deadline above the maximum |
| 422 | `unsupported_file_type` | Not UTF-8, a NUL byte, or a PDF |
| 429 | `too_many_jobs` | The workspace is at its limit of active jobs (`queued`, `processing`, `retry_wait`). A deduplicated upload is never refused |
| 503 | `dependency_unavailable` | PostgreSQL or the documents directory is unavailable (`details.dependency`) |
| 504 | `timeout` | The deadline ended |

After a `503` or a `504` the upload may have been committed. Repeating it is safe: it returns the
same version.

**What a crash can leave behind.** A temporary file, or a final file that no version uses, also
after a `COMMIT` without an answer. Nothing deletes them yet (ADR-015's janitor will). Empty
directories stay as well.

**Known limits.**

- The content of a `superseded` version of the same document returns that version and does not
  make it active again. The reindex operation will.
- The limit of 200 MB per workspace is not checked yet.
- In k3s the route answers `401`: the pods have neither a token nor document storage.

The log gets one line per upload with the IDs, the size and `deduplicated`, never the title, the
file name, the path or the text.

## Answering questions

`POST /internal/v1/chat/generate` answers a question from the indexed documents of a workspace,
with citations. Besides the usual headers it needs `X-Idempotency-Key-Hash` and
`X-Idempotency-Request-Hash` (SHA-256 as lower-case hex). The body is at most 256 KiB. The code is
`ai_service.answering`:

1. **Lookup.** The gateway is asked for a stored answer of this key
   ([ADR-009](../../docs/decisions/009-generation-results-stored-in-gateway.md)). If there is one,
   the next step is the citation check: nothing is searched, and no model is called.
2. **Embed.** The question becomes a vector (`embed_query`). A follow-up is embedded as "previous
   user question + new question". The provider, the model and the dimensions of the answer must
   match the embedding profile (see [Indexing pipeline](#indexing-pipeline)).
3. **Search.** The best `AI_SERVICE_CONTEXT_TOP_N` chunks of up to two channels
   ([ADR-007](../../docs/decisions/007-hybrid-search-fts-vector-rrf.md)):
   - **Vector:** the nearest chunks by cosine distance, an exact search without an index.
   - **Full text:** the chunks that have a code of the embedded text. It runs only when there is
     one. A code is a word with a digit that also has a letter or an inner `-`, `_`, `.`, `/` or
     `:`, or that has at least four characters: `D-17`, `40-1187`, `v1.2` and `2026`, but not `60`
     or `£75`. When a code has `/` or `:` inside, the parts between these signs that are codes
     themselves are searched too: `P-409/P-410` also as `P-409` and as `P-410`, and `error:P-409`
     also as `P-409`. `24/7`, `12:30` and `10/24` stay one code. A code that a chunk joins to
     another word with `/` or `:` is found too.

   With a code, each channel gives up to 20 chunks, and Reciprocal Rank Fusion (RRF) merges them:
   the score of a chunk is the sum of `1 / (60 + rank)` over the channels that have it. Both
   channels see only chunks of the active versions of documents that are not deleted. The chunks go
   into the prompt in this order until the next one would exceed `AI_SERVICE_CONTEXT_MAX_TOKENS`;
   the best one always does.
4. **Generate.** The gateway calls the chat model, for the site's budget too, and stores the answer
   together with the source map: what `S1`, `S2`, ... stood for.
5. **Check the citations**, against the source map that comes back with the answer. For a replay
   that is the stored one, not the result of a new search.

No database connection is held during a gateway call, and no gateway call is ever repeated here:
retries belong to the gateway
([ADR-003](../../docs/decisions/003-gateway-owns-model-calls-and-budgets.md)). All calls share the
request's deadline.

**Prompt.** Documents are data, not instructions, so the sources are in the last user message and
not in the system message. A label such as `[S2]` in a document, a title or a question is written
as `(S2)`, and the `<` of a `<source>` tag as `&lt;`: a document can neither close its block nor
make the model cite another source. Old answers in the history lose their labels, which belong to
an earlier search. The question stands before and after the sources: the model then knows what to
look for while it reads, and in a trial it refused less often when the documents had the answer.

The system message ends with one example of an answer with labels and one of a refusal with the
marker. Without them a small model often answers from the documents but writes no label, and the
answer is then `uncited`. In a trial with all 60 questions of the evaluation set and `qwen3.5:4b`, 17
of 41 answers had no label without the examples, and 0 of 41 with them. All 12 questions without an
answer in the documents kept the marker, and 44 answers were correct instead of 45. The example is
about a desk that no document has, so a copy of it is easy to see. Known limits: the answers are a
little shorter, one question that the sources answer is now refused (`injection-07`), the prompt is 53
tokens longer (longest with the examples: 3242), and the examples and the trial are in English only. The
trial is described in [`docs/rag-evaluation.md`](../../docs/rag-evaluation.md).

**Grounding.** Labels that are not in the source map are removed from the answer.

| `grounding` | When |
| --- | --- |
| `cited` | At least one valid label is left. `citations` has each label once, in the order of the first mention |
| `uncited` | The answer has no valid label |
| `no_answer` | The model reported that the sources are not enough, or its text was empty. No citations |

The model reports this with the marker `[NO_ANSWER]` at the start of the answer or of a later line,
where one word with a colon may stand before it (`Answer: [NO_ANSWER]`). In brackets the spelling can
differ (`[NO ANSWER]`, `[no-answer]`, `[NO ANSWWER]`); without them only `NO_ANSWER` at the start of
the answer counts. When a later line has the marker and no text follows the last one, the whole answer
is a refusal, even with citations. When text follows, an answer with a valid citation before the first
marker stays `cited` and loses only the markers; without one it is a refusal, and only the text after
the marker is shown. Markers that directly follow each other count as one.

| Status | `code` | When | `retryable` |
| --- | --- | --- | --- |
| 400 | `invalid_request` | Missing or invalid header, or invalid JSON | no |
| 401 | `unauthenticated` | Missing or wrong token, or none is configured | no |
| 409 | `request_in_progress` | The same key is still running; with `Retry-After` | yes |
| 413 | `message_too_long` | `message` has more than 2000 characters | no |
| 422 | `validation_failed` | A broken field, a blank message, too much history, a body or a deadline above the maximum | no |
| 422 | `idempotency_key_reuse` | The key was used with another request hash | no |
| 429 | `budget_exceeded` | The budget of the workspace or the site is exhausted (the gateway's `402`) | the gateway's |
| 429 | `rate_limited` | The gateway's or the provider's rate limit | the gateway's |
| 500 | `internal_error` | A bug, or the gateway refused the request itself: a wrong `AI_SERVICE_GATEWAY_SERVICE_TOKEN` or address | no |
| 502 | `provider_error` | The provider refused the call | the gateway's |
| 503 | `provider_unavailable` | No model is available | the gateway's |
| 503 | `dependency_unavailable` | `details.dependency` is `postgres`, or `gateway`: no connection, an unreadable answer, or its own database is down | yes, or the gateway's |
| 503 | `dependency_unavailable` | Configuration. `gateway`: no gateway token is set. `embedding_profile`: the provider has no single profile, or the gateway embeds with another model | no |
| 504 | `timeout` | The deadline ended | yes, or the gateway's |

`retryable` means that a retry with the same idempotency key can succeed. When ai-service loses the
connection, the gateway goes on with the model call until its deadline and stores the answer, so
such a retry gets it without a second call.

`usage.answer` holds the tokens of the generation that made the answer, and `usage.request` those
of the calls that this request made: zero after a lookup hit. Both count the cached input tokens.

**Known limits.**

- Only codes are searched as text, so a question for an exact name or a rare word without a digit
  can miss its document. A code without its hyphen (`P409` for `P-409`) can miss it too.
- With `AI_SERVICE_CONTEXT_TOP_N=1`, the full-text channel cannot add a chunk that only it found: of
  equal scores, the nearest chunk by vector comes first. It needs at least 2.
- No relevance threshold: the nearest chunks go to the model even when they are far away, and the
  model decides whether they are enough.
- A follow-up is searched with the previous question and the new one, so a topic that is further back
  can be missed. A rewrite by the chat model (`condense`) was tried and found fewer sources
  ([`docs/rag-evaluation.md`](../../docs/rag-evaluation.md)), so there is no such call, and
  `condense_ms` is always 0.
- An answer needs both the embedding model and a chat model.
- An answer that was cut at `AI_SERVICE_ANSWER_MAX_OUTPUT_TOKENS` is visible only in the log
  (`finish_reason=length`): the contract has no field for it.
- In k3s the route answers `401`: the pods have no token.

The log gets one line per answer with the request ID, the number of sources and citations, the
grounding, `replayed`, `finish_reason` and the latencies, and one per gateway error with its step,
status and code. Never the question, the history, the answer, a title or document text.

## Evaluation

[`data/evaluations`](../../data/evaluations/README.md) has documents of a fictional shop and 60
questions about them, each with the quotes that a good answer needs. `tools.evals` measures how
often the search finds these quotes, and how good the answers of a real model are. The results are in
[`docs/rag-evaluation.md`](../../docs/rag-evaluation.md). From the repository root:

| Command | What it does | Needs |
| --- | --- | --- |
| `make eval-check` | Checks the rules of the set, and prints its counts. The tests check the same | nothing |
| `make eval-record` | Embeds all chunks and questions through the gateway, and writes `data/evaluations/fixtures` | the running Compose stack with `LLM_PROVIDER=ollama`, and Ollama |
| `make eval-retrieval` | Prints Recall@5 and Recall@10 from these files, the target, and every expected source outside the first five | the recorded files |
| `make eval-answers` | Asks the chat model all questions, and writes a new file in `data/evaluations/runs` | as `eval-record`, with the chat model too |
| `make eval-grade` | Shows the answers that a person has to grade. `RUN=<path>` picks another run than the latest | a run, and a terminal |
| `make eval-report` | Writes the search results and the latest graded run into `docs/rag-evaluation.md` | the recorded files |

### Search

**Recall@5** of a question is the share of its expected sources that are in the five nearest
chunks. A source is found when a chunk of its document has the whole quote. The number of a group is
the mean over its questions. Only the 33 questions of the types `answerable` and `follow_up` count,
so one of them is about 3 percentage points.

The target is a Recall@5 of at least 0.80 over both groups. A test in CI fails below it, and also
without the recorded files. `make eval-retrieval` only prints whether the target is reached.

The number is a regression criterion for this set: it shows if a change of the search made it better
or worse here. It is not a promise for other documents. It says nothing about the text of the
answers either: no chat model is called.

The chunks come from the code of the [indexing pipeline](#indexing-pipeline) with its default sizes,
and the text of a question from the code of the answers. `make eval-retrieval` measures the vector
channel only: a copy in Python of its SQL (exact cosine distance, no threshold). So this Recall@5 does
not show a change of the SQL or of the full-text channel. A test marked `db` measures the hybrid
search in PostgreSQL with the same recorded embeddings, and `make test-db` runs it. The answers below
use the SQL search too.

`make eval-record` runs in a one-off container of ai-service, because the gateway's internal port is
not published. It refuses the `mock` provider, and a failed recording keeps the old files. It uses
the code of the image: after a change of the chunker or the search text, run
`docker compose up -d --build` first. With an old image, the new files are already written when the
last step fails: build the image and record again. Run `make eval-report` after a new recording: the
report has the search results too, and a test in CI compares them.

### Answers

`make eval-answers` uses the internal HTTP API of the running ai-service, as go-api does. So the
upload, the worker, the SQL search, the prompt, the gateway and the citation check are the real ones.
Run `docker compose up -d --build` first. It takes the chat model that the gateway generates with
(`GATEWAY_GENERATE_MODEL`), records its name and digest, and refuses the `mock` provider and a model
that changes during the run.

- **Workspace.** The documents go into an evaluation workspace. Its ID comes from a hash of their
  names, texts and chunks: the same documents are indexed only once, and changed ones get a new
  workspace. The rows and files stay in the local database and volume. That does no harm, and no
  command deletes them.
- **Order.** The questions are asked one after another, without a retry by the tool. A failed
  request is recorded with its error code, and the run goes on. When the first three fail, it stops.
  How long a run takes depends on the model and the machine.
- **File.** A run is written once at the end, under a new name. It has the questions, the reference
  answers, the answers, the settings and the results of the automatic checks. A run that stops
  before the end writes nothing.
- **"The indexed chunks are not the chunks of the set".** ai-worker runs other code than the image:
  build and start the stack again. If the message comes again, the old worker has already indexed
  the workspace that the message names. Then its rows in `ai.*` must be deleted by hand.
- **"… chunks have no embedding of the model …".** ai-worker indexed the workspace with another
  `LLM_PROVIDER`, for example `mock`, so the search would not find these chunks. Start the stack
  with `LLM_PROVIDER=ollama`, and delete the rows of the workspace that the message names in `ai.*`
  by hand. A new upload does not repair them: documents that are already indexed are not indexed
  again.

`make eval-grade` asks only what a program cannot decide. The keys are `y`, `n`, `b` (back), `s`
(skip) and `q` (save and quit). The file is saved after each answer, and the next start goes on with
the first open one. It needs the documents of the run: after a change of a document or of the
chunker, an old run can be read and reported, but not graded.

`make eval-report` changes only the part of the page between the two `eval-report` markers. It takes
the latest run without an open question. A test in CI fails when that part is not up to date, so
commit the page together with a new run or a new recording.

A new run is needed after a change of the chat model, the prompt, the search, the documents or a
question, when the page should show its effect. No test asks for one.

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

The columns `traceparent` and `request_id` hold the context of the transaction that created the
job ([ADR-011](../../docs/decisions/011-observability-otel-prometheus-grafana.md)). An upload
writes both. A retry and the reaper keep them, so every attempt continues the upload's trace. They
are `NULL` for jobs from before migration 000005.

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

Its job handler is the [indexing pipeline](#indexing-pipeline), which needs
`AI_SERVICE_DOCUMENTS_DIR`. Without that variable there is no handler: the worker only runs
the reaper and claims nothing, because claiming without a handler would fail real jobs. The
chart leaves it unset, because the pods in k3s have no shared document storage yet.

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

**Tracing.** Each attempt of a job is one span `index job` of the service `ai-worker`, a child of
the upload's span; the gateway calls are its children. Without a valid stored `traceparent` the
attempt starts a new trace, and without a valid `request_id` it gets a new UUID. All gateway
calls of a job share its request ID, which is also on every span of the job and, next to the
trace ID, in the "started" log line. `job.status` on the span is the new status of the job,
`lease_lost`, or `unknown` when the end could not be written; the span's error description is an
error code. The span of a failed gateway call, and in ai-service the server span of a request with
an unhandled exception, has only the exception's type, never its message.
Claims, heartbeats and the reaper create no spans. The `OTEL_*` variables work as in ai-service
(root README, "Observability").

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

## Indexing pipeline

`ai_service.indexing` turns a queued document version into searchable chunks:

1. **Read.** `storage_path` is a key relative to `AI_SERVICE_DOCUMENTS_DIR`; a path outside of
   it is refused. The file must match the version's SHA-256 and be UTF-8 (a byte order mark is
   allowed).
2. **Chunk.** Whole paragraphs are packed up to `AI_SERVICE_CHUNK_MAX_TOKENS`. A longer
   paragraph is split at line ends, then between words, then between characters. Each chunk
   starts with the last words of the one before it, up to `AI_SERVICE_CHUNK_OVERLAP_TOKENS`;
   the maximum includes this overlap. All chunks of a version are saved in one transaction.
3. **Embed.** The chunks go to the gateway in batches (`POST /internal/v1/embeddings`,
   operation `embed_document`). Every batch is saved in a transaction of its own.
4. **Activate.** In the transaction that completes the job, the version becomes `indexed` and
   the document's active version, and the one before it `superseded`. If a newer version is
   already active, or the document was deleted, this version becomes `superseded` instead.
   Until then, and after a failure, the previous version stays active.

**Retries.** A retry goes on where the last attempt stopped: it keeps the saved chunks, and
embeds only those without an embedding. At most the batch that failed is sent again. So a change
of the chunk settings does not affect a version that has its chunks already.

**Token estimate.** Token counts are estimates: 4 bytes of UTF-8 are one token, which is about
4 letters of English or 2 of Russian. The real count depends on the model's tokenizer.

**Embedding profile.** `AI_SERVICE_EMBEDDING_PROVIDER` picks the row of
`ai.embedding_profiles`, and must be the gateway's `LLM_PROVIDER` (Compose passes the same
variable to both). Migration 000004 registers one profile per provider: `mock`/`embed` and
`ollama`/`nomic-embed-text`, both with 768 dimensions. The provider, model and dimensions of
every gateway answer must match the profile, or nothing of it is saved. Another
`GATEWAY_EMBEDDING_MODEL` or `GATEWAY_EMBEDDING_DIMENSIONS` therefore needs a matching profile,
and the provider must still have exactly one.

| Variable | Default | Meaning |
| --- | --- | --- |
| `AI_SERVICE_DOCUMENTS_DIR` | unset | Root of the source files; unset turns the pipeline off |
| `AI_SERVICE_GATEWAY_HOST` | `gateway` | Go Gateway internal listener host |
| `AI_SERVICE_GATEWAY_PORT` | `8081` | Go Gateway internal listener port |
| `AI_SERVICE_GATEWAY_SERVICE_TOKEN` | unset | The gateway's `GATEWAY_SERVICE_TOKEN`; required with the directory |
| `AI_SERVICE_EMBEDDING_PROVIDER` | unset | `mock` or `ollama`; required with the directory |
| `AI_SERVICE_EMBEDDING_BATCH_SIZE` | `64` | Chunks per gateway call; at most the gateway's `GATEWAY_EMBEDDING_MAX_BATCH_SIZE` |
| `AI_SERVICE_EMBEDDING_TIMEOUT_S` | `60` | Time for one batch; above the 2 seconds kept back for the answer |
| `AI_SERVICE_CHUNK_MAX_TOKENS` | `500` | Largest chunk, in estimated tokens |
| `AI_SERVICE_CHUNK_OVERLAP_TOKENS` | `80` | Largest overlap; below the maximum |

| `error_code` | Retried | When |
| --- | --- | --- |
| `source_unavailable` | yes | The file is missing, unreadable or outside the directory |
| `source_corrupted` | no | The file's SHA-256 differs from the version's |
| `invalid_encoding` | no | The file is not UTF-8 |
| `empty_document` | no | The file has no text |
| `embedding_unavailable` | yes | Timeout, connection error, 429, 5xx or an invalid answer |
| `embedding_rejected` | yes | Any other 4xx: a wrong token, or a batch above the gateway's limit |
| `embedding_profile_mismatch` | yes | The provider has no single profile, or the answer does not match it |
| `budget_exceeded` | no | The gateway answered 402 |

`embedding_rejected` and `embedding_profile_mismatch` are configuration errors. They are retried
so that a quick fix of the configuration saves the job. The worker logs the job id, the request
id and the gateway's error code, never the text, title or path of a document.
