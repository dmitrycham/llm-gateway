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

The whole request, body included, must arrive within 15 seconds (`ReadTimeout`).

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

- The Go runtime and process metrics of the library (`go_*`, `process_*`) are there too.
- `route` is the method and the pattern, for example `GET /embed/{site_key}`, or `unmatched` when
  the router answers `404` or `405`. Site keys, IDs and unknown methods never become a label.
- `status` is the HTTP status. `499` is used only when the handler produced no response,
  because the client left or the handler aborted. A disconnect that the handler answers keeps that
  status: `504` for a question.
- Health probes are not counted.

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

### Administrators

Create one in a workspace that exists (`make seed` prints the ID of the demo one). From the root of
the repository:

```sh
make create-admin EMAIL=admin@example.org WORKSPACE_ID=<uuid>
```

It runs `go-api create-admin` in the container. The new user is `owner` of the workspace. The
password is generated and goes to stdout alone, once: a typed one would stay in the shell history.
An email that is taken, or a workspace that is unknown or deleted, is an error, and nothing is
stored.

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
- **Login limits**: 20 attempts per minute for a client IP (an IPv6 address counts as its /64), and 5
  per minute for an IP and email together. There is no limit for an email alone, because anybody
  could then lock an administrator out. At most 4 password checks run at once, and a login waits up
  to 2 s for its turn. Above a limit the answer is `429 rate_limited` with `Retry-After`.
- A wrong password, an unknown email and a disabled user get the same `401`, each after one password
  check.
- **Log lines**: `admin login` with the `outcome` (`ok`, `wrong_credentials` or `rate_limited`), and
  `admin logout`. A successful login and a logout also have the `user_id`. The email is never logged,
  also not for a failure: people type passwords into the email field.

Limits of the login in this version:

- The login limits are per replica and lost on a restart. `X-Forwarded-For` is ignored, so behind a
  proxy all clients share one IP.
- The cookie is always `Secure`. Browsers accept that on `http://localhost` and `http://127.0.0.1`,
  but Safari does not.
- There is no password change or reset, and no command to disable a user.
- There are no CORS headers, so an admin UI on another origin cannot read the answers.
- To try the login in Swagger UI (`api-docs`), set `GO_API_ADMIN_UI_ORIGIN=http://127.0.0.1:8091`.

### Limits of this version

- No rate limits by IP and no human check for guests yet: only the session lifetime and the questions per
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
| `GO_API_REDIS_ADDR`           | `redis:6379`             | Only for the readiness check                          |
| `GO_API_AI_SERVICE_URL`       | `http://ai-service:8000` | Base URL of ai-service                                |
| `GO_API_AI_SERVICE_TOKEN`     | unset                    | The `AI_SERVICE_INTERNAL_API_TOKEN` of ai-service. Printable ASCII without spaces |
| `GO_API_MESSAGE_DEADLINE`     | `60s`                    | Handler deadline of a question, 5s to 5m              |
| `GO_API_DEADLINE_MARGIN`      | `2s`                     | Subtracted from the time left for ai-service; below the deadline |
| `GO_API_SESSION_TTL`          | `24h`                    | Lifetime of a guest session, 1m to 720h               |
| `GO_API_HISTORY_MAX_MESSAGES` | `6`                      | Previous messages sent to ai-service, 0 to 20         |
| `GO_API_ADMIN_SESSION_TTL`    | `8h`                     | Lifetime of an admin session, 5m to 168h. It is not extended by use |
| `GO_API_ADMIN_UI_ORIGIN`      | unset                    | The origin of the admin UI (`ADMIN_UI_ORIGIN` in `public.yaml`), for example `https://admin.example.org`. `http` or `https`, a lowercase host, an optional port, no path and no `/` at the end |

- An invalid value stops the service at startup with an error that names the variable. The
  errors never quote the database URL, the URL of ai-service or the token.
- Without `GO_API_DATABASE_URL` or `GO_API_AI_SERVICE_TOKEN` go-api starts, and the widget routes
  answer `503 dependency_unavailable`. Without the database URL, the admin routes and
  `/health/ready` are `503` too. The admin routes do not need ai-service.
- `GO_API_HISTORY_MAX_MESSAGES` must not exceed `AI_SERVICE_HISTORY_MAX_MESSAGES` of ai-service
  (default 6). ai-service refuses a longer history, so every follow-up question would fail.
- In the same way, `GO_API_MESSAGE_DEADLINE` minus the margin must not exceed
  `AI_SERVICE_MAX_DEADLINE_MS` (default 60 s), or ai-service refuses every question.

## Database

The migrations of the `app` schema are in `migrations` (see the root README). go-api connects as
`app_service`. The DB tests need `GO_API_TEST_DATABASE_URL` and skip without it; `make test-db`
sets it.
