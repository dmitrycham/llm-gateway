# go-api

Public Go API. See the root README.

## Run

From `services/go-api`:

```sh
go run ./cmd/go-api
curl -i http://127.0.0.1:8090/health/live
```

The HTTP API follows [`public.yaml`](../../api/openapi/public.yaml).
`internal/aiclient` is the ai-service client, generated from
[`internal-ai.yaml`](../../api/openapi/internal-ai.yaml) by oapi-codegen (`make generate`);
do not edit `aiclient.gen.go` by hand.

Every response carries `X-Request-ID`, a new UUIDv7. The Go API is the entry point, so it
always creates the ID and ignores any client value (spec §4.2, ADR-001). The ID is stored
in the request context and added as `request_id` to every log line written with that
context. Logs are JSON on stdout, one access-log line per request (`aborted: true` when a
response was cut off).

The whole request, body included, must arrive within 15 seconds (`ReadTimeout`). Only a document
upload has longer: `GO_API_UPLOAD_DEADLINE`.

On SIGTERM or Ctrl-C the public listener closes at once, so new connections are refused, and
in-flight requests get `GO_API_SHUTDOWN_TIMEOUT` to finish. After that the remaining
connections are closed and the process exits with code 1. The internal listener stops after
the public one, within 2 seconds, so `/metrics` answers during the drain. A second signal
kills the process at once. If one of the two listeners fails, the other one stops too, and
the process exits with code 1.

## Endpoints

| Endpoint | What |
|----------|------|
| `GET /health/live` | Liveness (spec §7.1): `200` while the process serves HTTP |
| `GET /health/ready` | Readiness: `200` when PostgreSQL answers, else `503`. Redis is optional: when it is down, `degraded` is `true`. Both checks take at most 2 s |
| `GET /embed/{site_key}` | The page of the widget, for an iframe (ADR-006) |
| `POST /api/v1/sites/{site_key}/sessions` | Creates a guest session and returns its token, once |
| `POST /api/v1/sessions/{session_id}/messages` | Asks a question and waits for the answer. Needs `Idempotency-Key` |
| `GET /api/v1/sessions/{session_id}/messages` | The history of the session, oldest first |
| `GET /api/v1/sessions/{session_id}/messages/{message_id}` | The state of one question, for the recovery after a timeout |
| `POST /api/v1/auth/login` | Logs an administrator in: sets the `admin_session` cookie and returns the CSRF token |
| `GET /api/v1/auth/session` | The current admin session, with the same CSRF token |
| `POST /api/v1/auth/logout` | Ends the admin session. Needs `X-CSRF-Token` |
| `POST /api/v1/workspaces/{workspace_id}/documents` | Uploads a document and queues its indexing. Needs the admin session, `X-CSRF-Token` and the role `owner` or `editor` |

The guest session routes need `Authorization: Bearer <session token>`. The database keeps only the
SHA-256 of the token.

The site has to exist: `make seed` creates the demo workspace and the site `demo` and prints
their IDs. A second run creates nothing.

### Metrics

`GET /metrics` (Prometheus, ADR-011) is on a listener of its own, `GO_API_INTERNAL_ADDR`, which
must never be published. On the public listener it is `404`.

| Metric | Type | Labels |
|--------|------|--------|
| `go_api_http_requests_total` | counter | `route`, `status` |
| `go_api_http_request_duration_seconds` | histogram | `route` |
| `go_api_http_requests_in_flight` | gauge | none |
| `go_api_rate_limiter_degraded` | gauge | none |

- The Go runtime and process metrics of the library (`go_*`, `process_*`) are there too.
- `route` is the method and the pattern, for example `GET /embed/{site_key}`, or `unmatched` when
  the router answers `404` or `405`. Site keys, IDs and unknown methods never become a label.
- `status` is the HTTP status. `499` is used only when the handler produced no response,
  because the client left or the handler aborted. A disconnect that the handler answers keeps that
  status: `504` for a question.
- Health probes are not counted.
- `go_api_rate_limiter_degraded` is `1` while Redis does not answer and the replica counts the rate
  limits in memory. Refused requests have no metric of their own: they are the `429`s of
  `go_api_http_requests_total`.

### Widget

A site shows the chat in a frame:

```html
<iframe src="https://<go-api host>/embed/{site_key}" title="Chat"></iframe>
```

The browser shows the frame only on the origins in `app.sites.allowed_origins`, which go-api
sends as `frame-ancestors`:

- An entry is an exact origin: `http` or `https`, a lowercase host name or IPv4 address, and an
  optional port, for example `https://shop.example.org`. No path, no `/` at the end, no wildcard.
  An invalid entry is ignored, with a warning in the log. Browsers also accept the `https`
  version of an `http` entry on the same host (CSP scheme matching).
- An empty list, the default, means no site. Opening the address of the page directly always
  works.
- A change applies to the next load of the page.

The admin API cannot change a site yet. To allow an origin for the demo site:

```sh
docker compose exec -T postgres sh -c 'exec psql -U "$POSTGRES_USER" -d "$POSTGRES_DB"' <<'SQL'
UPDATE app.sites SET allowed_origins = '{http://localhost:3000}' WHERE site_key = 'demo';
SQL
```

The page is in `internal/widget/page`: plain HTML, CSS and JavaScript, embedded in the binary and
sent as one document. Its limits: a reload loses the conversation, there is no loader script yet
(Stage 9), and sources are shown without links.

### Questions

- `ai-service` gets the workspace and the site of the session, never values of the client, with
  the last completed messages of the session as the history.
- **Idempotency** (ADR-009). The same key and body get the stored answer, without a call of
  `ai-service`; the same key with another body is `422 idempotency_key_reuse`. A question that
  failed with `retryable: false` gives the same error again. One that failed with
  `retryable: true` runs again and does not count again. While it runs, the same key is
  `409 request_in_progress`.
- A run holds its question for `GO_API_MESSAGE_DEADLINE` + 30 s. If go-api dies during a run, a
  retry takes the question over after that, and the gateway returns its stored answer.
- go-api never repeats a call of `ai-service`: only the gateway retries paid calls (spec §4.2).
  No database connection is held during the call.
- Each question writes one log line (`question`) with its IDs, outcome and latency, never the
  text, a document title, the token or the key.

Errors of `ai-service` become these answers. `retryable` means that a retry with the same key can
succeed; the messages of `ai-service` are never passed on.

| ai-service | Answer | Stored question |
|------------|--------|-----------------|
| `409 request_in_progress` | `409`, `Retry-After` of ai-service or 5 | unchanged |
| `422 idempotency_key_reuse` | `422`, not retryable | failed, final |
| `429 budget_exceeded`, `rate_limited` | `429`, same code, its `retryable` and `Retry-After` (always sent with `rate_limited`) | failed, its `retryable` |
| `502 provider_error` | `502`, its `retryable` | failed, its `retryable` |
| `503 provider_unavailable` | `503`, its `retryable` and `Retry-After` | failed, its `retryable` |
| `503 dependency_unavailable` | `503`, its `retryable` and `Retry-After`, `details.dependency: ai-service` | failed, its `retryable` |
| `504 timeout`, or our own deadline | `504` with `details.message_id` | failed, `timeout`, retryable |
| No connection (a connection timeout included), or an unreadable answer | `503 dependency_unavailable`, `details.dependency: ai-service`, retryable | failed, retryable |
| Anything else (`400`, `401`, `413`, `422 validation_failed`, `500`) | `500 internal_error`, not retryable, logged as an error | failed, final |

### Rate limits

The site key is public, so go-api limits what one client can do (spec §9.2). The replicas share the
limits through Redis.

| Limit | Name | Counted for | Setting |
|-------|------|-------------|---------|
| 5 new sessions per minute | `session_minute` | client IP and site | `GO_API_SESSIONS_PER_MINUTE` |
| 30 new sessions per day | `session_day` | client IP and site | `GO_API_SESSIONS_PER_DAY` |
| 10 questions per minute | `message_session` | session | `GO_API_MESSAGES_PER_MINUTE` |
| 60 questions per hour | `message_ip` | client IP | `GO_API_MESSAGES_PER_HOUR` |
| 20 login attempts per minute | `login_ip` | client IP | none |
| 5 login attempts per minute | `login_account` | client IP and email | none |

- An IPv6 address counts as its /64.
- Above a limit the answer is `429 rate_limited`, `retryable: true`, with `Retry-After`. A refused
  question is not stored and does not count toward the questions of the session. A repeated question
  counts as a new one. The `GET` routes have no limit.
- **Token bucket**: "30 per day" means 30 at once and then one more every 48 minutes, so the first day
  can have more than 30. The two limits of a step are checked together: a request that one of them
  refuses takes nothing from the other.
- **Keys in Redis** are `go-api:limit:<name>:<hash>` and end by themselves when the bucket is full
  again. The hash hides IPs and emails from a reader, but it is not anonymous: an IPv4 address can be
  found by trying all of them.
- **Without Redis** (spec §9.3) requests go on. Each replica then counts in memory, with half of each
  limit (rounded down, at least 1), and starts with full buckets. A call of Redis takes at most
  250 ms and is never repeated. A login makes two calls, so a slow Redis that still answers can cost it
  up to 500 ms. After a failed call, the replica stays local for 5 s (also for the second call of that
  login), and then one request tries Redis again. The log has one line `rate_limiter_degraded` at the
  start and one `rate_limiter_recovered` at the end, and the gauge `go_api_rate_limiter_degraded` is
  `1` in between.
- In memory, a limit keeps at most 100,000 keys. When they are all in use, it refuses new clients.
- A refused session or question writes one log line, `rate limited`, with the name of the limit and,
  for a question, the `session_id`. No log line has the IP.

**Trusted proxies.** The client is the address of the connection. Behind a proxy or load balancer, set
`GO_API_TRUSTED_PROXIES` to its addresses. For a request from one of them, go-api reads
`X-Forwarded-For` from the right and takes the first address that is not a trusted proxy. The part to
the left of it can be forged and is ignored, like `Forwarded` and `X-Real-IP`. The proxy has to append
the address of its client to the header, or replace the header with it.

Limits of the rate limits in this version:

- Behind a proxy or load balancer without `GO_API_TRUSTED_PROXIES`, all visitors share one IP and its
  limits. The same is true in Compose, where every request from the host has the address of the Docker
  network.
- Visitors behind one office or mobile network share an IP too.
- The Helm chart has no Redis yet, so go-api there runs with the local limits.
- Redis has no password or TLS setting yet. It has to be a single Redis, not a cluster.

### Administrators

Create one in a workspace that exists (`make seed` prints the ID of the demo one). From the root of
the repository:

```sh
make create-admin EMAIL=admin@example.org WORKSPACE_ID=<uuid>               # an owner
make create-admin EMAIL=editor@example.org WORKSPACE_ID=<uuid> ROLE=editor
```

It runs `go-api create-admin` in the container. `--role` is `owner` (the default) or `editor`; see
"Roles" below. The password is generated and goes to stdout alone, once: a typed one would stay in
the shell history. An email that is taken, or a workspace that is unknown or deleted, is an error,
and nothing is stored.

When the password could not be printed, the administrator exists all the same, and the error gives
the `user_id`. Delete that user, then create it again:

```sh
docker compose exec -T postgres sh -c 'exec psql -U "$POSTGRES_USER" -d "$POSTGRES_DB"' <<'SQL'
DELETE FROM app.users WHERE id = '<user_id>';
SQL
```

- **Password**: the database keeps a PBKDF2-HMAC-SHA256 hash with 600,000 iterations. The stored
  text names both, so they can change later without breaking old hashes.
- **Cookie**: `admin_session`, `HttpOnly`, `Secure`, `SameSite=Lax`, without a `Domain`. It lives for
  `GO_API_ADMIN_SESSION_TTL`, and using it does not extend that. The database keeps only the SHA-256
  of its value. A login deletes the expired sessions of its user.
- **CSRF token**: every changing request sends the `csrf_token` of the login, or of
  `GET /api/v1/auth/session`, in `X-CSRF-Token`; otherwise it is `403 csrf_failed`. The token is
  derived from the cookie value (HMAC), so it stays the same for the whole session and is not
  stored.
- **`Origin`**: the login and every changing request accept no `Origin`, the host of go-api itself
  or `GO_API_ADMIN_UI_ORIGIN`. Anything else is `403 origin_not_allowed`. The host is the one of the
  `Host` header, so a proxy has to pass that on unchanged.
- **CORS**: `GO_API_ADMIN_UI_ORIGIN` is the only other origin whose pages can read the answers, and
  only those of `/api/v1/auth/` and `/api/v1/workspaces/`. Without it there are no CORS headers.
  - The admin UI can send `Content-Type`, `Idempotency-Key` and `X-CSRF-Token`, and read `Retry-After`
    and `X-Request-ID`. Its `fetch` needs `credentials: "include"`, or the browser neither stores nor
    sends the cookie.
  - The admin UI has to be on the same site as go-api, because the cookie is `SameSite=Lax`.
    `https://admin.example.org` works with `https://api.example.org`, but not with
    `https://api.example.com`. `localhost` and `127.0.0.1` are different sites too; the port does not
    matter.
  - An answered preflight (`204`) has no `X-Request-ID` and is not logged, counted or traced. One from
    another origin is a `405`, as without CORS.
  - A browser keeps the answer to a preflight for up to 10 minutes (`Access-Control-Max-Age`), so a
    changed setting can take that long to reach it.
  - CORS is not access control: the session, the CSRF token and the `Origin` check still apply.
- **Login limits**: 20 attempts per minute for a client IP (an IPv6 address counts as its /64), and 5
  per minute for an IP and email together. There is no limit for an email alone, because anybody
  could then lock an administrator out. The replicas share both; see "Rate limits" above. At most 4
  password checks run at once in a replica, and a login waits up to 2 s for its turn. Above a limit
  the answer is `429 rate_limited` with `Retry-After`.
- A wrong password, an unknown email and a disabled user get the same `401`, each after one password
  check.
- **Log lines**: `admin login` with the `outcome` (`ok`, `wrong_credentials` or `rate_limited`), and
  `admin logout`. A successful login and a logout also have the `user_id`, and a `rate_limited` login
  the `limit`: `login_ip`, `login_account` or `password_checks`. The email is never logged, also not
  for a failure: people type passwords into the email field.

Limits of the login in this version:

- The cookie is always `Secure`. Browsers accept that on `http://localhost` and `http://127.0.0.1`,
  but Safari does not.
- There is no password change or reset, and no command to disable a user.
- To try the login in Swagger UI (`api-docs`), set `GO_API_ADMIN_UI_ORIGIN=http://127.0.0.1:8091`.

#### Roles

The role belongs to the membership, so a user can have different ones in different workspaces. The
matrix of spec FR-02 is in `internal/permission`. Only uploading has a route yet.

| Operation | `owner` | `editor` |
|-----------|---------|----------|
| See documents | yes | yes |
| Upload and reindex documents | yes | yes |
| Delete documents | yes | no |
| See usage and budgets | yes | no |
| Change the budgets and limits of the sites | yes | no |
| Change the embedding profile | yes | no |
| Manage members and sites | yes | no |
| Manage webhooks | yes | no |

A route of a workspace checks the session (`401`), the CSRF token (`403 csrf_failed`), the form of
the workspace ID (`400`), the membership (`404`) and the role (`403 forbidden`), in this order and
before it reads the body. A workspace of somebody else, an unknown one and a deleted one give the
same `404`. The memberships are read from the database for every request, so a removed member loses
access at once.

#### Audit log

`app.audit_log` has one row per operation: the workspace, the user, the action, its target and the
request ID. It holds only IDs, never an email, a title or a file name.

| Action | Target | When |
|--------|--------|------|
| `document.uploaded` | `document` | Every `202` of an upload, also a deduplicated one, but not the repeated answer of an `Idempotency-Key` |
| `admin.created` | `user` | `create-admin`, in the same transaction. Without a user and a request ID |

- The table is append-only: `app_service` may only add and read rows, and triggers stop the owner of
  the table too, except with DDL.
- It has no foreign keys, so its rows outlive the users and workspaces that they name.
- No endpoint reads it yet.

### Documents

`POST /api/v1/workspaces/{workspace_id}/documents` takes `multipart/form-data`:

| Field | |
|-------|---|
| `file` | Required. One UTF-8 text file (Markdown, plain text) of at most `GO_API_UPLOAD_MAX_BYTES` |
| `title` | 1 to 200 characters, not blank. Without it, the file name without its directories, cut to 200 characters |
| `document_id` | The document that gets a new version. Without it, a new document is created |

The answer is `202` with `document_id`, `version_id`, `job_id` and `deduplicated`; the indexing runs
later. The same content again gives the same IDs with `deduplicated: true`, so repeating an upload is
safe ([details](../ai-service/README.md#uploading-documents)). A `curl` example is in the root README.

go-api refuses a form with these answers. A `422` names all broken fields in `details.fields`, never
their values.

| Problem | Answer |
|---------|--------|
| `Idempotency-Key` is empty, not a UUID or sent twice | `400 invalid_request`, `details.header` |
| Not multipart, incomplete, or not complete before the deadline | `400 invalid_request`, `details.parameter: body` |
| The file, or the body as a whole, is too large | `413 file_too_large`, `details.limit: file` and `max_bytes` |
| No file or several, an invalid `title` or `document_id`, a field that is unknown or sent twice | `422 validation_failed` |
| The temporary file cannot be written | `500 internal_error` |

Errors of `ai-service` become these answers:

| ai-service | Answer |
|------------|--------|
| `404 not_found` | `404 not_found`: the workspace has no such `document_id` |
| `413 file_too_large` | `413 file_too_large`, `details.limit: file`: its limit is lower than ours |
| `422 unsupported_file_type` | `422 unsupported_file_type` |
| `422 validation_failed` | `422 validation_failed` for `file`: it has no text |
| `429 too_many_jobs` | `429 too_many_jobs`, retryable, its `Retry-After` |
| `503`, `504`, our own deadline, no connection or an unreadable answer | `503 dependency_unavailable`, `details.dependency: ai-service`, retryable |
| Anything else | `500 internal_error`, logged as an error |

- The file is read completely before `ai-service` gets it. Up to 1 MiB of it stays in memory, and a
  larger one goes to a temporary file, which is removed at the end.
- From then on the upload goes on even when the client leaves.
- The audit row is written after `ai-service` has accepted the file. If that fails, the answer is
  `503`, `details.dependency: postgres`, retryable: a retry gets the same IDs and writes the row.
  With an `Idempotency-Key`, the stored answer and the row are one transaction.
- Each upload writes one log line (`document upload`) with its outcome, IDs, size and latency, never
  the title, the file name, the content or the key. A stored answer has `replayed: true`.

#### Idempotency

`Idempotency-Key` is optional: one UUID, in any letter case. Its scope is the workspace, so the same
key in two workspaces is two keys. Two requests are the same when the content of the file, the
effective title (the file name when no title was sent) and the `document_id` are the same. The key is
claimed after the form is checked and before the call of `ai-service`, so the errors of the form are
not stored.

| State of the key | The same request | Another request |
|------------------|------------------|-----------------|
| Unknown, or expired | Runs | Runs |
| In progress | `409 request_in_progress`, retryable, `Retry-After` from 1 to 5 | `422 idempotency_key_reuse` |
| In progress, but the lease has ended | Runs | `422 idempotency_key_reuse` |
| Completed | The stored `202`, with a new `X-Request-ID` | `422 idempotency_key_reuse` |
| Failed with `retryable: true` | Runs | `422 idempotency_key_reuse` |
| Failed with `retryable: false` | The stored error: the same status, code and details | `422 idempotency_key_reuse` |

- **Lease**: a run holds its key for `GO_API_UPLOAD_DEADLINE` + 30 s. A run that lost its key to
  another one cannot store its outcome: it answers `409` with `Retry-After: 1`, and the retry gets the
  answer of the other run.
- **Lifetime**: 24 hours after the last run started. A key whose lease is live does not expire.
- **What is stored** (`app.idempotency_keys`): the SHA-256 of the workspace ID and the key, the SHA-256
  of the request, the state, the lease and the answer (IDs, or a code with fixed details). Never the
  key, the title, the file name or the content.
- Without PostgreSQL the answer is `503`, `details.dependency: postgres`, retryable, before the call of
  `ai-service`.

Limits of the upload in this version:

- An upload that a crash or the end of `GO_API_SHUTDOWN_TIMEOUT` cuts keeps its key locked until the
  lease ends (`GO_API_UPLOAD_DEADLINE` + 30 s). If `ai-service` had accepted the file, a retry after
  that gets the same IDs with `deduplicated: true` and writes the audit row.
- Expired keys are removed only by later uploads with a key, at most 100 each time.
- There is no storage limit of a workspace (200 MB) yet.
- A PDF is `422 unsupported_file_type` until Stage 6.
- If go-api dies after `ai-service` has accepted a file and before the audit row is written, the
  upload has no row, unless it is repeated.
- A file over 1 MiB needs a writable temporary directory. The Helm chart does not give go-api one yet
  (`readOnlyRootFilesystem`).

### Limits of this version

- No human check for guests yet: only the rate limits, the session lifetime and the questions per
  session (`max_messages` in `app.sites.session_limits`, default 50; then
  `429 budget_exceeded`).
- A source always has `available: true` and no `url`: go-api cannot check the documents yet.
- A question can be retried by its key only while its session lives (24 h by default).
- A `409` of ai-service leaves the lock of the retry in place. So after a `504`, a retry that
  meets the first run in the gateway makes further retries wait until the lock ends
  (`GO_API_MESSAGE_DEADLINE` + 30 s).
- On shutdown, a question that runs longer than `GO_API_SHUTDOWN_TIMEOUT` is cut. Its retry after
  the lock gets the answer from the gateway.
- In k3s the widget and admin routes answer `503` until the Helm chart sets the database URL and
  the token.

## Settings

Settings come from environment variables only:

| Variable                      | Default                  | Meaning                                               |
|-------------------------------|--------------------------|-------------------------------------------------------|
| `GO_API_HTTP_ADDR`            | `:8090`                  | Public listen address                                 |
| `GO_API_INTERNAL_ADDR`        | `:8092`                  | Listen address of `/metrics`. Never publish it        |
| `GO_API_SHUTDOWN_TIMEOUT`     | `15s`                    | Wait for in-flight requests on shutdown (Go duration) |
| `GO_API_LOG_LEVEL`            | `info`                   | `debug`, `info`, `warn` or `error`                    |
| `GO_API_DATABASE_URL`         | unset                    | PostgreSQL connection string. Leave the password out: it comes from `PGPASSWORD` |
| `GO_API_DB_MAX_CONNS`         | `20`                     | Connection pool size, 1 to 100                        |
| `GO_API_REDIS_ADDR`           | `redis:6379`             | The Redis of the rate limits, `host:port`. The readiness check reports it too |
| `GO_API_AI_SERVICE_URL`       | `http://ai-service:8000` | Base URL of ai-service                                |
| `GO_API_AI_SERVICE_TOKEN`     | unset                    | The `AI_SERVICE_INTERNAL_API_TOKEN` of ai-service. Printable ASCII without spaces |
| `GO_API_MESSAGE_DEADLINE`     | `60s`                    | Handler deadline of a question, 5s to 5m              |
| `GO_API_DEADLINE_MARGIN`      | `2s`                     | Subtracted from the time left for ai-service; below the deadline |
| `GO_API_SESSION_TTL`          | `24h`                    | Lifetime of a guest session, 1m to 720h               |
| `GO_API_HISTORY_MAX_MESSAGES` | `6`                      | Previous messages sent to ai-service, 0 to 20         |
| `GO_API_ADMIN_SESSION_TTL`    | `8h`                     | Lifetime of an admin session, 5m to 168h. It is not extended by use |
| `GO_API_ADMIN_UI_ORIGIN`      | unset                    | The origin of the admin UI (`ADMIN_UI_ORIGIN` in `public.yaml`), for example `https://admin.example.org`. `http` or `https`, a lowercase host, no path and no `/` at the end. A port only if it is not the default one (`443`, `80`): browsers leave that out. It is also the only origin with CORS |
| `GO_API_UPLOAD_MAX_BYTES`     | `10485760`               | Largest file of an upload, 1 to 104857600             |
| `GO_API_UPLOAD_DEADLINE`      | `60s`                    | Handler deadline of an upload, reading the file included, 5s to 5m; above `GO_API_DEADLINE_MARGIN` |
| `GO_API_SESSIONS_PER_MINUTE`  | `5`                      | New sessions for an IP and site, 1 to 10000           |
| `GO_API_SESSIONS_PER_DAY`     | `30`                     | The same per day, 1 to 100000                         |
| `GO_API_MESSAGES_PER_MINUTE`  | `10`                     | Questions of a session, 1 to 10000                    |
| `GO_API_MESSAGES_PER_HOUR`    | `60`                     | Questions of an IP, 1 to 100000                       |
| `GO_API_TRUSTED_PROXIES`      | unset                    | IP addresses or CIDR ranges of the proxies in front of go-api, separated by commas. `0.0.0.0/0` and `::/0` are refused: they would trust every client |

- An invalid value stops the service at startup with an error that names the variable. The
  errors never quote the database URL, the URL of ai-service or the token.
- Without `GO_API_DATABASE_URL` or `GO_API_AI_SERVICE_TOKEN` go-api starts, and the widget routes
  answer `503 dependency_unavailable`. Without the database URL, the admin routes and
  `/health/ready` are `503` too. Of the admin routes, only the upload needs ai-service.
- `GO_API_HISTORY_MAX_MESSAGES` must not exceed `AI_SERVICE_HISTORY_MAX_MESSAGES` of ai-service
  (default 6). ai-service refuses a longer history, so every follow-up question would fail.
- In the same way, `GO_API_MESSAGE_DEADLINE` minus the margin must not exceed
  `AI_SERVICE_MAX_DEADLINE_MS` (default 60 s), or ai-service refuses every question. The same is
  true for `GO_API_UPLOAD_DEADLINE` and uploads.
- `GO_API_UPLOAD_MAX_BYTES` must not exceed `AI_SERVICE_UPLOAD_MAX_BYTES` (default 10 MiB), or
  ai-service refuses the files between the two.

## Database

The migrations of the `app` schema are in `migrations` (see the root README). go-api connects as
`app_service`. The DB tests need `GO_API_TEST_DATABASE_URL` and skip without it; `make test-db`
sets it. In the same way, the tests of the rate limits against Redis need `GO_API_TEST_REDIS_ADDR`,
and `make test-db` starts a second Redis for them.
