# llm-gateway

AI Gateway in Go with an OpenAI-compatible API, plus an asynchronous RAG service
and an LLM evaluation suite. The RAG widget is the gateway's first client.

> Work in progress.

## Layout

| Path                   | What                                         |
|------------------------|----------------------------------------------|
| `api/openapi`          | OpenAPI contracts (public, internal, gateway) |
| `services/go-api`      | Public Go API                                |
| `services/gateway`     | Go AI Gateway (model calls, routing, budgets) |
| `services/ai-service`  | Python RAG service and worker                |
| `web`                  | Widget and web client                        |
| `infra`                | Compose, observability config                |
| `deploy`               | Helm chart, CloudNativePG manifests, migrations image |
| `data/evaluations`     | Evaluation set: documents, questions, recorded embeddings, graded answers; [results](docs/rag-evaluation.md) |
| `scripts`              | Helper scripts                               |
| `docs/decisions`       | Architecture Decision Records                |

## Development

Requirements: Go, golangci-lint v2, Python 3.13+, uv, Node.js with npm (for `npx`),
[oasdiff](https://github.com/oasdiff/oasdiff) 1.41+ (`brew install oasdiff`).

```sh
make lint     # golangci-lint + ruff + mypy + Redocly (OpenAPI)
make lint-api # Redocly lint of api/openapi contracts
make fmt      # format Go and Python code
make test-go
make test-py
```

### Contracts and generated code (ADR-005)

The YAML files in `api/openapi` are the source of truth. Change the contract first.

```sh
make generate           # regenerate Go code (go-api internal/aiclient) from the contracts
make check-generated    # fail if generated code is missing or stale (needs a clean tree)
make check-drift        # FastAPI schema vs internal-ai.yaml
make check-compat       # breaking changes vs BASE (default origin/main)
make check-compat-test  # tests of the breaking-change script
```

- `api/openapi/internal-ai.pending.txt` lists operations FastAPI does not implement yet;
  the drift check skips them. Delete a line in the PR that implements the operation.
- A breaking change needs a new path version. Before the first `v*` release tag, a PR
  labelled `contract-breaking-ok` may break a contract; CI ignores the label once a
  release tag exists.

## CI

| Workflow          | When                       | What                                                    |
|-------------------|----------------------------|---------------------------------------------------------|
| `ci.yaml`         | PR, push to `main`         | lint, tests, generated code, drift, contract-compat, Helm lint |
| `smoke.yml`       | PR, push to `main`         | Compose stack smoke test, then `make e2e` (Playwright)  |
| `release.yaml`    | push to `main`, `v*` tags  | build images, Trivy, push to GHCR                       |
| `image-scan.yaml` | PR, daily, manual          | build images without push, same Trivy gate as `release` |

- Required checks on `main` (strict, branch must be up to date): every `ci.yaml` job,
  `Compose smoke test`, and `image-scan (go-api)`, `image-scan (gateway)`, `image-scan (ai-service)`.
- The Trivy gate (version, severities, fixable only) is defined once in
  `.github/actions/trivy-gate` and used by both `release.yaml` and `image-scan.yaml`.
- Images: `ghcr.io/dmitrycham/llm-gateway-<service>`. `main` publishes `sha-<short>` and
  `main`; a `v1.2.3` tag publishes `1.2.3`. Each image is built once, scanned by Trivy
  (fails on fixable HIGH/CRITICAL), and only that scanned image is pushed. Reports go to
  Security → Code scanning and to the run's artifacts.

## Local stack

Requirements: Docker with Compose v2 (OrbStack or Docker Desktop on macOS).

```sh
cp .env.example .env          # then change the passwords
docker compose up --build -d
make smoke                    # scripts/smoke-test.sh
```

| Service      | Host address                        | Notes                                    |
|--------------|-------------------------------------|------------------------------------------|
| `go-api`     | `http://127.0.0.1:8090/health/ready` | Public API: guest sessions, questions, administrator login, document upload |
| `postgres`   | `127.0.0.1:5432`                    | PostgreSQL 18 + pgvector                 |
| `gateway`    | `http://127.0.0.1:8080`             | OpenAI-compatible API; needs an API key  |
| `ai-service` | not published                       | Internal API (`internal-ai.yaml`): document uploads and answers with citations |
| `ai-worker`  | not published                       | Indexes documents; no HTTP listener      |
| `redis`      | not published                       | Rate limits and cache                    |
| `api-docs`   | `http://127.0.0.1:8091`             | Swagger UI, `docs` profile only          |

- `make dev-key` issues a gateway API key for local clients
  (`Authorization: Bearer <key>`). The key is printed once; only its hash is stored.
  `PII_MODE=off|redact|block` sets the application's personal-data policy for cloud
  models (default `redact`, see "Personal data" below). `LOCAL_ONLY=true` and
  `ALLOWED_PROVIDERS=ollama,anthropic` set its data policy (default: cloud allowed, every
  provider; see "Routing, fallback and data policies" below).
- `make key-list` lists the gateway API keys with their IDs, quotas, last use and status
  (`WORKSPACE_ID=<uuid>` for one workspace). `make key-revoke KEY_ID=<uuid>` revokes a key for
  good: new requests with it get `401`, running ones end normally, and other keys still work.
  `make key-quota KEY_ID=<uuid> PER_MINUTE=<n>|default` sets its request quota (see "Request
  quota" below). `KEY_ID` is the ID from the list, never the key itself.
- `make seed` creates the demo workspace and its site (`site_key` `demo`) and prints their IDs.
  A second run creates nothing and prints the same IDs.
- `make create-admin EMAIL=<email> WORKSPACE_ID=<uuid>` creates an administrator as the owner of a
  workspace, for example the one that `make seed` prints; with `ROLE=editor`, as an editor. The
  generated password is printed once; only its hash is stored. Login, cookie, roles and limits:
  [administrators](services/go-api/README.md#administrators).
- `make test-db` runs the DB tests of the gateway, `go-api` and `ai-service` against the
  running stack. It rolls the `app`, `gateway` and `ai` migrations down and up first, so it
  **deletes all `app.*`, `gateway.*` and `ai.*` rows**, including the demo site, the
  administrators and issued dev keys.
- `migrate` runs once before the services start. It applies the `app`, `ai` and
  `gateway` migrations in that order as the `migrator` role, the owner of every object.
  Migrations live in `services/<service>/migrations` as
  `NNNNNN_<name>.up.sql` / `.down.sql` (golang-migrate). Schema-qualify every name.
- Ollama is optional and runs on the host (Docker on a Mac has no Metal GPU). Containers
  reach it at `http://host.docker.internal:11434`.
- Models: the gateway maps public model aliases to providers through an embedded catalog
  (`services/gateway/internal/catalog/*.json`). `LLM_PROVIDER` picks it:
  - `ollama` (default): `default-chat` is `qwen3.5:4b`; pull it once with
    `ollama pull qwen3.5:4b`;
  - `mock`: deterministic fake answers for tests and CI, with the extra aliases
    `mock-broken-stream`, `mock-error`, `mock-cloud` (the echo model marked as a cloud
    model, for the personal-data policy), `mock-fallback` (always unavailable before the
    first chunk, so its fallback `mock-cloud` answers) and the rule `mock-auto` (local
    `default-chat`, cloud `mock-cloud`). The gateway logs a warning while it is active.
    To test retries, a last user message (embeddings: a first text) such as
    `mock:fault 429,500,ok` fails per attempt: attempt n uses step n, and the last step
    repeats. Steps: `ok` (the normal answer), `429` (with `Retry-After: 1`), `500`, `529`,
    `timeout` (waits until the attempt or request ends) and `slow` (1s per chunk). An empty
    or unknown step list is a `502 provider_error`, never retried.

  `GATEWAY_MODEL_CATALOG` points to a custom catalog file instead. With
  `GATEWAY_ANTHROPIC_API_KEY` set, either catalog also gets the `claude` alias and the rule
  `auto` (see "Claude API" and "Routing, fallback and data policies" below).
- Indexing: `POST /internal/v1/workspaces/{workspace_id}/documents` on `ai-service` stores a
  text file in the `documents` volume and queues a job. `ai-worker` takes jobs from the queue in
  PostgreSQL, reads the files from the volume, and embeds the chunks through the gateway.
  `LLM_PROVIDER` also picks its embedding profile; with `ollama`, pull the model once with
  `ollama pull nomic-embed-text`. `make smoke` uploads and indexes a document when the provider
  is `mock`. Details: [uploads](services/ai-service/README.md#uploading-documents),
  [indexing](services/ai-service/README.md#indexing-pipeline).
- Answers: `POST /internal/v1/chat/generate` on `ai-service` searches the indexed chunks of the
  workspace, asks the model through the gateway and returns the answer with citations. The same
  idempotency key gets the stored answer. It needs the embedding model and the chat model
  (`GATEWAY_GENERATE_MODEL`). With the `mock` provider, `make smoke` asks a question about its
  document. Details: [answers](services/ai-service/README.md#answering-questions).
- Ask a question through `go-api`, as the widget does: create a guest session, ask, read the
  history. The answer comes from the documents of the site's workspace, so an administrator uploads
  one there first. To ask in a browser instead, open `http://127.0.0.1:8090/embed/demo` after the
  upload.

  ```sh
  API=http://127.0.0.1:8090/api/v1
  WORKSPACE=$(make -s seed | sed -n 's/^workspace_id=\([^ ]*\).*/\1/p')

  # Upload a document. These variables hold secrets: do not print them.
  EMAIL=admin@example.org
  PASSWORD=$(make -s create-admin EMAIL="$EMAIL" WORKSPACE_ID="$WORKSPACE")
  LOGIN=$(curl -sS -i "$API/auth/login" -H 'Content-Type: application/json' \
    -d @- <<<"{\"email\":\"$EMAIL\",\"password\":\"$PASSWORD\"}")
  COOKIE=$(sed -n 's/^[Ss]et-[Cc]ookie: \(admin_session=[^;]*\);.*/\1/p' <<<"$LOGIN")
  CSRF=$(sed -n 's/.*"csrf_token":"\([^"]*\)".*/\1/p' <<<"$LOGIN")
  curl -sS "$API/workspaces/$WORKSPACE/documents" \
    -H "Cookie: $COOKIE" -H "X-CSRF-Token: $CSRF" -F file=@returns.md

  # Ask, once the document is indexed (a few seconds).
  SESSION=$(curl -sS -X POST "$API/sites/demo/sessions")   # holds the token: do not print it
  ID=$(sed -n 's/.*"session_id":"\([^"]*\)".*/\1/p' <<<"$SESSION")
  TOKEN=$(sed -n 's/.*"session_token":"\([^"]*\)".*/\1/p' <<<"$SESSION")
  curl -sS "$API/sessions/$ID/messages" \
    -H "Authorization: Bearer $TOKEN" -H "Idempotency-Key: $(uuidgen)" \
    -H 'Content-Type: application/json' -d '{"message":"What are the return conditions?"}'
  curl -sS "$API/sessions/$ID/messages" -H "Authorization: Bearer $TOKEN"
  ```

  A retry with the same `Idempotency-Key` and body gets the stored answer. Errors, limits and
  settings: [go-api](services/go-api/README.md).
- New sessions and questions have rate limits by IP and session. To change them, set
  `GO_API_SESSIONS_PER_MINUTE`, `GO_API_SESSIONS_PER_DAY`, `GO_API_MESSAGES_PER_MINUTE` or
  `GO_API_MESSAGES_PER_HOUR` in `.env`, and `GO_API_TRUSTED_PROXIES` when go-api is behind a proxy.
  Details: [rate limits](services/go-api/README.md#rate-limits).
- `/internal/v1/*` of `ai-service` needs `Authorization: Bearer <AI_SERVICE_INTERNAL_API_TOKEN>`.
  Compose does not start without this variable: an `.env` from before it needs the line from
  `.env.example`. It is not `GATEWAY_SERVICE_TOKEN`, so a caller of `ai-service` cannot reach the
  gateway with it.
- Chat: `POST /v1/chat/completions` on the gateway, plain or streaming (SSE). Any OpenAI
  client works with base URL `http://127.0.0.1:8080/v1` and a dev key:

  ```sh
  KEY=$(make -s dev-key)
  curl -sS http://127.0.0.1:8080/v1/chat/completions \
    -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
    -d '{"model":"default-chat","messages":[{"role":"user","content":"Name three primes."}]}'
  ```

  `X-Request-Deadline-Ms` sets a time budget; without it, or above the maximum, the
  gateway uses `GATEWAY_MAX_DEADLINE` (a Go duration, default `60s`). Compose does not
  pass it, so the default applies there; raising it also means raising the gateway's
  `stop_grace_period`, or shutdown cuts off in-flight calls. On shutdown, readiness fails
  first and the public listener stays open for `GATEWAY_SHUTDOWN_DELAY` (default `5s`,
  Compose `0s`), so Kubernetes can stop routing to the pod; every reply to a request
  received from then on carries `Connection: close`. The pause counts toward the grace
  period: with the defaults, the shutdown takes up to 77s on Kubernetes (pause 5s, drain
  65s, internal listener 2s, trace flush 5s), so set `terminationGracePeriodSeconds` to at
  least 80, and more if you raise either setting. The Helm chart computes it from the same
  values (`deploy/k8s/llm-gateway/templates/_helpers.tpl`). `Idempotency-Key` is
  rejected with `400 unsupported_parameter` until idempotent replay is built (ADR-009).

  Retries and circuit breaker (spec §4.3, §6.2): only the gateway retries, on all three
  provider routes (public chat, internal chat, embeddings); a retry always uses the same
  model, and the next model of the alias takes over only when its retries end (see
  "Routing, fallback and data policies" below). A retryable failure (`429`, `5xx`, `529`,
  a connection failure, a timeout) gets another attempt; any other `4xx`, a cancelled call
  and anything after the first streamed chunk do not.
  The wait before attempt n+1 is full jitter, random in `[0, min(max delay, base · 2^(n-1)))`,
  or the provider's `Retry-After` when that is longer. One attempt may take up to
  `GATEWAY_ATTEMPT_TIMEOUT`; for a stream, this bounds only the wait for the first chunk.
  The cap also applies to local models: a plain Ollama answer that needs more than 25s is
  now cut and retried, so raise it for a slow model. No attempt starts with less than
  `GATEWAY_MIN_ATTEMPT_TIME` of the budget left; the client then gets the last error.
  Every attempt has its own usage row and audit event (`attempt` 1, 2, 3, same
  `request_id`), so an attempt that may have been billed can be paid twice. A breaker per
  provider and provider model opens after `GATEWAY_BREAKER_FAILURES` consecutive failures
  (`5xx`, `529`, timeouts, connection failures); while open, calls fail at once with
  `503 provider_unavailable`, `retryable: true` and `Retry-After`, without a provider call
  or a usage row. `retryable` is `false` when an earlier attempt of the same request may
  have reached the provider, as for any `503` (gateway.yaml ServiceUnavailable). After
  `GATEWAY_BREAKER_OPEN_DURATION` one probe call goes through; its
  success closes the breaker. Each replica keeps its own breakers. Metrics:
  `gateway_circuit_breaker_state{provider,model}` (0 closed, 1 half-open, 2 open) and
  `gateway_circuit_breaker_rejections_total{provider,model}`. Settings (Go durations):

  - `GATEWAY_RETRY_MAX_ATTEMPTS`: attempts per request, the first included (default `3`,
    range `1..10`; `1` disables retries).
  - `GATEWAY_RETRY_BASE_DELAY`: backoff cap before the second attempt (default `500ms`).
  - `GATEWAY_RETRY_MAX_DELAY`: backoff cap (default `8s`, at least the base delay).
  - `GATEWAY_ATTEMPT_TIMEOUT`: one attempt; a stream until its first chunk (default `25s`).
  - `GATEWAY_MIN_ATTEMPT_TIME`: least time left for a new attempt (default `5s`).
  - `GATEWAY_BREAKER_FAILURES`: consecutive failures that open a breaker (default `5`; `0`
    disables the breakers).
  - `GATEWAY_BREAKER_OPEN_DURATION`: time an open breaker refuses calls (default `30s`).
- Routing, fallback and data policies (ADR-003, spec §6.1, §6.5): an alias names a route, not
  one model. A catalog entry may name a `fallback`, another model entry that takes over when
  it fails; a rule in `rules` picks its `local` or its `cloud` model by the request's length:

  ```json
  {
    "models": [
      {"alias": "default-chat", "provider": "ollama", "provider_model": "qwen3.5:4b",
       "capabilities": ["temperature"], "fallback": "claude"},
      {"alias": "claude", "provider": "anthropic", "provider_model": "claude-opus-5-5",
       "capabilities": ["stop"], "locality": "cloud", "default_max_output_tokens": 16000}
    ],
    "rules": [{"alias": "auto", "local": "default-chat", "cloud": "claude"}]
  }
  ```

  An entry may also set `default_temperature` (0 to 2) and `default_presence_penalty` (-2 to
  2). The gateway sends them when the request leaves the field out; a value of the request
  always wins, also 0. The entry must list the field (`temperature`, `presence_penalty`) in
  its `capabilities`, or the gateway does not start. A default belongs to one entry, so a
  fallback model does not inherit it. The embedded Ollama `default-chat` sets both to 0, so
  the same request gets nearly the same answer each time; a client that wants variety sends
  its own `temperature`.

  Only one level counts: a fallback's own `fallback` is ignored, so two entries may name each
  other. A rule's `local` must be a local entry and its `cloud` a cloud one; aliases are
  unique across models and rules. The embedded catalogs have no fallback to a cloud model:
  that is opt-in through `GATEWAY_MODEL_CATALOG`. With `GATEWAY_ANTHROPIC_API_KEY` set, the
  gateway adds the rule `auto` (local `default-chat`, cloud `claude`) when the catalog has a
  local `default-chat` and no `auto`. So the routing modes of spec §6.5 are aliases:
  `default-chat` (local), `claude` (cloud) and `auto` (rule). Changing providers is a config
  change only: the catalog and the env vars below.
  - Rule: a request whose message text (Unicode code points of every message's content and
    name) is longer than `GATEWAY_ROUTING_THRESHOLD_CHARS` (default `12000`, range
    `1..100000000`) goes to the cloud model first, any other to the local one first; the
    other one is the fallback.
  - Fallback happens only before the first chunk, and only within the time left. A fast
    retryable failure (`429`, `5xx`, `529`, connection refused) is retried on the first model
    as above; when its retries end with a retryable error, the next model takes over at once,
    without a backoff wait. An attempt that hits `GATEWAY_ATTEMPT_TIMEOUT` goes to the next
    model at once, without retries on the slow one. An open breaker sends the request to the
    next model at once. There is no fallback after a final provider error (any other `4xx`),
    a cancel, with less than `GATEWAY_MIN_ATTEMPT_TIME` left, after the first streamed chunk,
    or for embeddings. Attempt numbers run on across models (1, 2, 3 on the first model, 4 on
    the next one, same `request_id`); each model gets up to `GATEWAY_RETRY_MAX_ATTEMPTS`.
  - When the data policy or the request's parameters exclude the first model (a
    `temperature` that it does not support, for example), its fallback serves the request.
    The reply's `model` is still the alias the client sent; usage rows and audit events name
    the provider, model and locality that made each attempt, and the audit `model_alias` is
    the alias asked for.
  - Application data policy (`gateway.applications`): `data_policy` `local_only` never calls a
    cloud model, not even as a fallback, so a failing local model returns its error;
    `cloud_allowed` (the default) allows both. `allowed_providers` limits the providers by
    name (`anthropic`, `ollama`, `openai`, `mock`; NULL, the default, allows every one). An
    alias with no allowed model left is `404 model_not_found`, as an unknown alias. Set them
    with `make dev-key LOCAL_ONLY=true ALLOWED_PROVIDERS=ollama`. The audit column
    `local_only` records the policy in force.
  - Internal calls (`condense`, `generate`) have no application: one policy applies to every
    workspace. `GATEWAY_INTERNAL_LOCAL_ONLY` (`true`/`false`, default `false`) and
    `GATEWAY_INTERNAL_ALLOWED_PROVIDERS` (a comma-separated list, default every provider). A
    configured model that this policy leaves without a model, for a short or a long
    request, stops the gateway at startup. Embeddings never fall back, so the allowed list
    must also contain the embedder's `LLM_PROVIDER`, or the gateway does not start: Claude
    for internal chat with Ollama embeddings needs
    `GATEWAY_INTERNAL_ALLOWED_PROVIDERS=anthropic,ollama`.
- Budgets and prices (spec §6.3, §6.4, ADR-003): every usage row has a cost
  (`estimated_cost_usd`) and the price it used (`price_id`) from `gateway.model_prices`. A
  price belongs to a provider and its own model name; the provider's `*` row prices every
  other model of the provider (`ollama` and `mock` cost `0`). Input, output, cache write and
  cache read tokens each have their own price. A model without a price row gets NULL for
  both. A price change is a new row with a later `valid_from` in a new migration, never an
  update, so old rows keep the price they were charged (see
  `services/gateway/migrations/000008_create_model_prices.up.sql`).
  - Scopes: `workspace` (monthly, UTC; public chat and internal `condense`/`generate`),
    `indexing` (monthly, for `embed_document`) and `site` (daily, UTC; internal chat calls
    with `X-Site-ID`). A call with a site must fit both its workspace's and its site's budget:
    one transaction reserves the same amount in both, or in neither, and both settle together.
    The workspace is checked first, so `details.scope` is `workspace` when both are exhausted.
  - Only cloud models reserve. Before each attempt on a cloud model, the gateway reserves its
    worst case in the workspace's current period, atomically: input estimate (UTF-8 bytes of
    the messages plus a small overhead, which over-reserves about 3-4 times) at the highest
    of the input and cache prices, plus the max output tokens (the request's, else the
    catalog's `default_max_output_tokens`, which every cloud entry must set and the gateway
    then sends to the model as its limit). A reservation that does not fit the USD or the
    token limit refuses the attempt: like an open breaker, the next model of the alias takes
    over (the local model of `auto`, or a catalog `fallback`), and with none left the reply
    is `402 budget_exceeded` (`details.scope`), before any byte of a stream. No provider is
    called and no usage row is written; the public route writes a blocked audit event. Local
    models and embeddings (the embedder is local) never reserve and never count.
  - Settlement, in the transaction of the attempt's usage row: the reservation is released,
    and its cost goes to `spent`: the reported usage; the reserved amount when the outcome is
    unknown (a timeout, a reset, a cancel, a broken stream, also one that only produced
    thinking, or a success without reported usage); nothing when the provider answered with
    an HTTP error, refused the call before any work, or never got it. A model without a
    price is limited by tokens only; a period without a token limit refuses it.
  - A reservation lives for `GATEWAY_MAX_DEADLINE` + 60s. The reaper settles one that a
    killed request left: it charges the reserved amount and writes a usage row with
    `outcome` `unknown` and `error_code` `reservation_expired`. When the commit reply of
    a reservation is lost, the gateway tries to release it at once, without a charge. If
    that release fails, or the commit takes effect only after it, the reaper settles the
    reservation as above.
  - Limits: `make budget-set SCOPE=workspace SCOPE_ID=<workspace uuid> USD=25 TOKENS=off`
    applies to the current period at once. A limit left out keeps the value in force (the
    stored one, else the current period's, else the default below), so `TOKENS=5000000`
    alone adds a token limit and keeps the USD limit; `USD=off` removes one. At least one
    limit stays set. `make budget-show SCOPE=workspace SCOPE_ID=<uuid>` prints the
    limits, the current period, and what is reserved and spent. `SCOPE=site` takes the
    site's UUID as `SCOPE_ID`, and its limits are daily. A workspace or site without limits
    of its own gets the defaults when its period starts:
    - `GATEWAY_BUDGET_WORKSPACE_USD` (default `10`), `GATEWAY_BUDGET_WORKSPACE_TOKENS`
      (default `off`): a decimal (up to 11 integer and 9 fraction digits) or a token count,
      or `off`. Both `off` with a cloud model in the catalog stops the gateway at startup.
    - `GATEWAY_BUDGET_INDEXING_USD` (default `5`), `GATEWAY_BUDGET_INDEXING_TOKENS`
      (default `off`).
    - `GATEWAY_BUDGET_SITE_USD` (default `1`), `GATEWAY_BUDGET_SITE_TOKENS` (default `off`):
      per day. Both `off` with a cloud model in the catalog stops the gateway at startup too.
    - `GATEWAY_BUDGET_REAPER_INTERVAL`: how often expired reservations are settled (a Go
      duration, default `30s`).
- Request quota: every API key may send a number of requests per minute to
  `POST /v1/chat/completions`. It is a token bucket, counted in PostgreSQL, so it is exact
  across replicas: with `60`, 60 requests at once, then one more per second. Above it, the reply
  is `429 rate_limited` with `Retry-After`, before the body is read: no provider is called, and
  no usage row or budget reservation is written.
  - The default is `GATEWAY_KEY_REQUESTS_PER_MINUTE` (`60`; from `1` to `100000`, it cannot be
    turned off). Compose does not pass it, so the default applies there. A key gets its own value
    with `make key-quota KEY_ID=<uuid> PER_MINUTE=<n>`, and the default again with
    `PER_MINUTE=default`. A change applies to the next request, but a used-up bucket still has to
    refill, at the new speed.
  - A request that is invalid counts too; a refused one does not. A `404`, a `405` and a `401`
    take nothing. Internal calls (`/internal/v1/*`) have no quota.
  - `last_used_at` of a key (`LAST_USED` in `make key-list`) is the time of its last chat request
    that the quota let through.
  - Every revocation and quota change adds a row to the append-only table `gateway.key_events`.
    It does not name the operator: the gateway does not know who runs the command.
- Internal listener (`:8081`, private network only — never published in Compose or the
  Ingress; the public `:8080` answers `404` for `/internal/*`):
  - `/internal/health/live`, `/internal/health/ready`, and `/metrics` require no token.
  - `/internal/v1/*` requires `Authorization: Bearer <GATEWAY_SERVICE_TOKEN>` (constant-time
    check; missing or wrong token → `401 unauthenticated`).
  - `POST /internal/v1/embeddings` serves `embed_query` and `embed_document` for `ai-service`
    and the indexing worker (ADR-003). Required headers: `X-Workspace-ID`, `X-Request-ID`,
    `X-Request-Deadline-Ms` (`0` returns `504 timeout` immediately without a provider call).
    No fallback to another embedding model (`503 provider_unavailable` on outage).
  - `POST /internal/v1/chat/completions` serves `condense` and `generate` for `ai-service`
    (ADR-003), without streaming. It needs the same three headers. The gateway picks the model
    by operation; the caller cannot. The optional `X-Site-ID` (a UUID) names the site of the
    visitor's session: the call also reserves in the site's daily budget, and its usage rows
    carry the `site_id`. Without it only the workspace budget applies. The gateway trusts the
    caller and does not check that the site belongs to the workspace.
  - Idempotency on that route: `X-Idempotency-Key-Hash` and `X-Idempotency-Request-Hash` are
    accepted only with `generate` and only together (`400 invalid_request` otherwise). With
    them the gateway stores the outcome in `gateway.generation_requests` (ADR-009), and a retry
    with the same key and request hash gets:

    | Record | `generate` | `GET /internal/v1/generations/lookup` |
    | --- | --- | --- |
    | completed | `200`, stored result, `replayed: true` | the same |
    | final failure (`provider_error`) | the stored `502` | the same |
    | still running | `409 request_in_progress` + `Retry-After` (1-5 s) | the same |
    | none, retryable failure, ended lease | runs the call | `404 not_found` |
    | another request hash | `422 idempotency_key_reuse` | the same |

    - The lookup needs the same three headers and both hash headers. A replay and a lookup call
      no provider, reserve no budget and write no usage or audit row, so they also work with an
      exhausted budget or an open circuit breaker.
    - A running call holds a lease: the time left until its deadline plus 30 s. After that a
      retry takes the record over, and the late result of the old call is dropped. Records live
      24 hours; an expired one counts as absent, and a cleanup deletes it (every 10 minutes).
    - A keyed call goes on when its client disconnects, until the request deadline, and its
      result is stored for the retry. Without the headers the provider call is cancelled.
    - A keyed call stores the result first (one transaction with the usage row, the audit event
      and the budget settlement) and replies second. If that write fails, the paid answer is
      still returned, with an error in the log, and a retry after the lease pays again.
    - This is not "paid at most once": a crash between the provider's answer and the commit
      loses the answer, and two calls can run at once after a lease has ended. `condense` and
      embeddings are never stored.
  - Gateway env vars for the internal listener:
    - `GATEWAY_SERVICE_TOKEN`: static bearer token for `/internal/v1/*` (required in Compose;
      in k3s, mounted from Secret `llm-gateway-service-token`, key `token`).
    - `GATEWAY_EMBEDDING_MODEL`: provider model name (default `nomic-embed-text` for `ollama`,
      `embed` for `mock`).
    - `GATEWAY_EMBEDDING_DIMENSIONS`: expected vector dimension (default `768`, range `1..16000`).
    - `GATEWAY_EMBEDDING_MAX_BATCH_SIZE`: maximum texts per request (default `64`; above it
      returns `422 validation_failed`).
    - `GATEWAY_CONDENSE_MODEL`, `GATEWAY_GENERATE_MODEL`: the model of each chat operation, as a
      catalog alias, not a provider model name (default `default-chat`). It may be a rule alias
      such as `auto`, which picks the model per request. An alias that is not in the catalog
      stops the gateway at startup, so with a custom `GATEWAY_MODEL_CATALOG` that has no
      `default-chat`, set both.
- Personal data (ADR-016): when any model a request may use (after the data policy and the
  parameter checks) has `"locality": "cloud"`, the application's `pii_mode` applies to the
  message text, also when the first model is local: the policy runs once, before the first
  attempt, and every attempt, retry or fallback, local or cloud, sends the same text.
  `redact` replaces email addresses, phone numbers, card numbers and IBANs with
  placeholders such as `[EMAIL_1]`; `block` refuses the request with `400 pii_detected`;
  `off` sends the text unchanged. A request that can only reach local models is never
  checked. Usage rows keep only the counts by type, in
  `gateway.llm_usage_events.pii_redactions`. With `LLM_PROVIDER=mock`:

  ```sh
  KEY=$(make -s dev-key NAME=pii)
  curl -sS http://127.0.0.1:8080/v1/chat/completions \
    -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
    -d '{"model":"mock-cloud","messages":[{"role":"user","content":"Mail jane@example.com"}]}'
  ```

  The echoed answer contains `[EMAIL_1]` instead of the address.

  Internal chat calls (`condense`, `generate`) have no application, so they always use `redact`
  when a cloud model may serve them. Contact details in the source documents are replaced
  too: a cloud answer may say `[PHONE_1]`, and a query condensed by a cloud model may hold a
  placeholder.
- `docker compose down` keeps the data. `docker compose down -v` is **destructive**: it
  deletes the database volume and the `documents` volume with the source files. Roles and
  their passwords are created only on the first start of an empty database volume.
- The `events` profile is reserved for Stage 7.

### Claude API

The gateway calls the Claude API through the official Go SDK
(`services/gateway/internal/provider/anthropic`, provider name `anthropic`). It serves the
public `/v1/chat/completions` (plain and streaming) and the internal chat route. The gateway
retries a failed attempt and falls back to the next model of the alias (see "Retries and
circuit breaker" and "Routing, fallback and data policies" above); the SDK's own retries are
off.

| Variable                     | Default                     | Meaning                                                                 |
|------------------------------|-----------------------------|-------------------------------------------------------------------------|
| `GATEWAY_ANTHROPIC_API_KEY`  | empty                       | Turns Claude on. A secret: only in `.env` (Compose) or a Secret (k3s).  |
| `GATEWAY_ANTHROPIC_BASE_URL` | `https://api.anthropic.com` | Absolute http(s) URL; another value is logged as a warning at startup. A real key (starts with `sk-ant-`) goes only to an `https://` URL or a loopback host (`localhost`, `127.0.0.0/8`, `::1`); `http://` to another host stops the gateway at startup. Placeholder keys (the mock's, `ollama`) may use `http://` to any host. |
| `GATEWAY_ANTHROPIC_MODEL`    | empty (`claude-opus-5-5`)   | Replaces the model of the embedded `claude` entry only.                 |

- With the key set, the embedded entry
  (`services/gateway/internal/catalog/anthropic.json`) adds the alias `claude`:
  Claude Opus 5.5, effort `medium`, `default_max_output_tokens` 16000, `locality: cloud`.
  `default-chat` and `LLM_PROVIDER` do not change. With it comes the rule `auto` (local
  `default-chat`, cloud `claude`), unless the catalog has no local `default-chat` or already
  has an `auto`. To send the RAG answers to Claude, set `GATEWAY_GENERATE_MODEL=claude`; to
  send only long ones, `GATEWAY_GENERATE_MODEL=auto`. Without the key, `claude` and `auto`
  are unknown models and the gateway behaves as before.
- A custom catalog (`GATEWAY_MODEL_CATALOG`) may hold its own `anthropic` entries; then
  `claude` and `auto` are not added (the catalog defines its own rules), and
  `GATEWAY_ANTHROPIC_MODEL` does not apply. Rules for `anthropic` entries, checked at
  startup:
  - `default_max_output_tokens` is required (at least 1). The Claude API requires
    `max_tokens`; this is sent when the client sets none. Other entries may set it (at least
    1); their adapters ignore it for now.
  - `capabilities` may hold only `stop`. The Claude API rejects `temperature`, `top_p`, the
    penalties and `seed`, and has no message `name`.
  - `reasoning_effort` is one of `low`, `medium`, `high`, `xhigh`, `max` (Claude's `effort`);
    `none` and `minimal` are errors.
  - `locality` must be `cloud`, written out: an empty locality means local, and a local entry
    would skip the personal-data policy (ADR-016).
  - An `anthropic` entry without `GATEWAY_ANTHROPIC_API_KEY` stops the gateway at startup with
    an error that names the variable and the aliases. A custom catalog with its own `claude`
    alias but no `anthropic` entry, plus the key, is a duplicate-alias error.
- Requests: `system` and `developer` messages become the top-level system prompt, joined with
  a blank line, in order. A request with `temperature`, `top_p`, the penalties, `seed` or a
  message `name` gets `400 unsupported_parameter` before any call. A request whose last
  message is `assistant` (prefill), or that has no `user` or `assistant` message, is refused
  by the Claude API with `400`, which the gateway returns as `502 provider_error`.
- Responses: thinking is never returned; its tokens count in `completion_tokens`. Stop
  reasons: `end_turn` and `stop_sequence` → `stop`; `max_tokens` and
  `model_context_window_exceeded` → `length`; `refusal` → `content_filter`. Anything else
  (`tool_use`, `pause_turn`, an unknown reason, a tool block) is a `provider_error`.
- `claude` is a cloud model, so its requests are redacted by the application's `pii_mode`
  (ADR-016), and always on the internal route.
- The key goes only into the SDK's `Authorization` header. It never appears in a log line, an
  error message or body, or a metric label. The SDK reads no `ANTHROPIC_*` environment
  variable (the client is built without environment defaults).

Errors (both routes; the provider's status is never passed through):

| Claude API                                      | Gateway reply                                                  |
|-------------------------------------------------|----------------------------------------------------------------|
| `429 rate_limit_error`                          | `429 rate_limited`, `Retry-After` from the provider; `retryable: false` after an earlier attempt that may have been sent |
| `500` and other `5xx`                           | `503 provider_unavailable`, `retryable: false`                 |
| `529 overloaded_error`                          | `503 provider_unavailable`, `retryable: true` (refused before any work, not billed) |
| `401`, `403`                                    | `502 provider_error` (the gateway's credentials were rejected) |
| `400`, `404`, `413`, other `4xx`                | `502 provider_error`                                           |
| error event or cut before the first chunk       | as its type (`overloaded_error`: `503`, `retryable: true`); a cut: `502 provider_error` |
| error event or cut after the first chunk        | the stream ends without `finish_reason` and `[DONE]`           |
| deadline                                        | `504 timeout`                                                  |
| connection failure                              | `503 provider_unavailable`, `retryable` only when it never connected |

Tokens: every usage row (`gateway.llm_usage_events`, migration `000006`) stores
`input_tokens`, `output_tokens`, `cache_write_tokens`, `cache_read_tokens` and
`usage_source` (`provider`, `estimated` for the mock, `unknown`), for every provider and for
embeddings. `input_tokens` excludes the cache tokens; zeros with `unknown` mean "not
reported", as on every failed attempt. The public `prompt_tokens` is the whole input,
`input + cache_write + cache_read`, as OpenAI counts cached tokens inside `prompt_tokens`. The
internal route returns the four counts apart. The gateway sends no `cache_control` yet, so the
cache counts are normally zero.

Mock Claude server (`services/gateway/internal/provider/anthropic/anthropictest`, binary
`cmd/mockclaude`, Compose profile `mock-claude`): the text of the last user message picks the
scenario. Plain text gets `Mock answer: <text>` with usage 11 / 5 / 7 / 13 (input, cache
write, cache read, output); `mock:<name>` gives a fault, such as `mock:status-429`,
`mock:status-500`, `mock:status-529`, `mock:status-401`, `mock:status-400`,
`mock:cut-before-first`, `mock:cut-after-first`, `mock:error-before-first`,
`mock:error-after-first`, `mock:error-invalid-json-before-first`,
`mock:error-invalid-json-after-first`, `mock:no-stop`, `mock:stop-sequence`, `mock:max-tokens`,
`mock:context-window`, `mock:refusal`, `mock:pause-turn`, `mock:tool-use` and `mock:slow`. It is
for tests only and never in the gateway image or the Helm chart.

```sh
COMPOSE_PROFILES=mock-claude GATEWAY_ANTHROPIC_API_KEY=mock-key-not-secret \
  GATEWAY_ANTHROPIC_BASE_URL=http://mock-claude:8080 LLM_PROVIDER=mock docker compose up --build -d
SMOKE_CLAUDE=mock COMPOSE_PROFILES=mock-claude make smoke
```

On k3s, `gateway.anthropic.apiKeySecret` names a Secret with the key under `api-key`, and
`gateway.anthropic.baseURL` sets the base URL; both are empty (Claude off) by default.

### Manual smoke test of the Claude adapter

Run by hand, never in CI. Two variants; the first one is free.

**Local Ollama (the default way).** Ollama serves the Anthropic Messages API on
`/v1/messages` and accepts any non-empty key, so the `claude` alias goes through the real
Claude adapter to `qwen3.5:4b`. It needs an Ollama version with that endpoint. Check the
version, then the endpoint:

```sh
ollama --version
curl -sS http://127.0.0.1:11434/v1/messages -H 'Content-Type: application/json' \
  -H 'x-api-key: ollama' -H 'anthropic-version: 2023-06-01' \
  -d '{"model":"qwen3.5:4b","max_tokens":4096,"messages":[{"role":"user","content":"Say hi"}]}'
```

A JSON message with `"type":"message"` means it works; a `404` means Ollama is too old. Put
these lines into `.env`:

```sh
GATEWAY_ANTHROPIC_API_KEY=ollama
GATEWAY_ANTHROPIC_BASE_URL=http://host.docker.internal:11434
GATEWAY_ANTHROPIC_MODEL=qwen3.5:4b
```

Start the stack and make a plain and a streaming call:

```sh
docker compose up --build -d
KEY=$(make -s dev-key NAME=claude-smoke)
curl -sS http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"claude","max_tokens":4096,"messages":[{"role":"user","content":"Name three primes."}]}'
curl -sSN http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"claude","max_tokens":4096,"stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"Name three primes."}]}'
```

The first call loads the model and can take a minute. `qwen3.5:4b` thinks first, so keep
`max_tokens` high: with a small one it spends everything on thinking and answers with empty
content and `finish_reason: length`. Then check the usage rows: `provider` `anthropic`,
`model` `qwen3.5:4b`, input and output tokens from Ollama, cache tokens `0`, `usage_source`
`provider`:

```sh
docker compose exec postgres psql -U postgres -d llm_gateway -c \
  "SELECT provider, model, outcome, input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, usage_source FROM gateway.llm_usage_events WHERE provider = 'anthropic' ORDER BY created_at DESC LIMIT 2"
```

The `claude` entry is `cloud`, so the text is redacted even though it stays on this machine.
Ollama reports no cache tokens, maps only some stop reasons and treats effort names its own
way, so the mock remains the test of those parts. Then run the adapter's live test (one plain
and one streaming call, `GATEWAY_ANTHROPIC_LIVE_KEY` defaults to `ollama`):

```sh
cd services/gateway
GATEWAY_ANTHROPIC_LIVE_URL=http://127.0.0.1:11434 GATEWAY_ANTHROPIC_LIVE_MODEL=qwen3.5:4b \
  go test ./internal/provider/anthropic -run Live -count=1 -v
```

**Real Claude API (optional, costs money).** Put only `GATEWAY_ANTHROPIC_API_KEY=<your key>`
into `.env` (never on a command line or in a commit), leave the base URL and the model unset,
recreate the gateway (`docker compose up -d gateway`), and make the same calls and checks
without `max_tokens`. Non-zero cache tokens appear only once prompt caching exists. For the
live test (in `services/gateway`; the model defaults to the embedded `claude` entry's), read
the key without echoing it, so it stays out of the shell history:

```sh
read -rs GATEWAY_ANTHROPIC_LIVE_KEY && export GATEWAY_ANTHROPIC_LIVE_KEY
GATEWAY_ANTHROPIC_LIVE_URL=https://api.anthropic.com go test ./internal/provider/anthropic -run Live -count=1 -v
unset GATEWAY_ANTHROPIC_LIVE_KEY
```

### API docs (Swagger UI, dev only)

```sh
docker compose --profile docs up --build -d
```

Open `http://127.0.0.1:8091` (`API_DOCS_HOST_PORT`). It renders
`api/openapi/public.yaml` as committed, mounted read-only, so edits show on reload.
The only server in the contract is `http://go-api:8090`, so "Try it out" sends requests
to the same origin under `/go-api/`, and nginx passes them on to go-api. go-api needs no
CORS for this. The base `docker compose up` does not start `api-docs`, and the release
workflow does not build it.

### E2E tests

Playwright lives in `web/` (tests in `web/e2e`). It runs against the running stack:

```sh
LLM_PROVIDER=mock docker compose up --build -d
make e2e   # npm ci + headless Chromium + playwright test; E2E_BASE_URL overrides http://127.0.0.1:8090
```

`make e2e` downloads the headless Chromium on the first run. The widget tests
(`web/e2e/widget.spec.ts`) open `/embed/{site_key}` in it. They need the Compose stack on the
same machine with `LLM_PROVIDER=mock`, because they upload a document and create a site through
`docker compose exec`; they delete both afterwards. With another provider they are skipped (they
fail in CI). Two tests need no browser: go-api `/health/live` and the OpenAI SDK test below.

`web/e2e/admin.spec.ts` checks the CORS headers of go-api in the browser. From a page on the origin of
the admin UI it logs in, reads the session, sends an upload form without a file and logs out. From a
page on another origin, the browser gives the script no answer. The test serves both pages itself. It
creates a workspace and an administrator through `docker compose exec` and deletes both afterwards. It
works with every provider, but the stack has to know the origin of the page:

```sh
GO_API_ADMIN_UI_ORIGIN=http://localhost:8099 LLM_PROVIDER=mock docker compose up --build -d
```

Without the setting the test is skipped (it fails in CI). The host is `localhost` and not `127.0.0.1`,
because the page and go-api have to be the same site; the test calls go-api through `localhost` too.

#### OpenAI SDK contract test

`web/e2e/openai-sdk.spec.ts` calls the gateway through the official OpenAI Node SDK (pinned
in `web/package.json`): a plain request, a stream that ends normally, a stream that the
provider breaks and an invalid key. On the broken stream, `finalChatCompletion()` of the
`chat.completions.stream()` helper rejects with "missing finish_reason". A raw
`create({ stream: true })` loop just ends without an error, so such clients must check
`finish_reason` themselves.
CI runs the test in `make e2e` on the mock provider. A second group runs the same contract
for the `claude` alias through the real Claude adapter against the mock Claude API (see
"Claude API"): a plain request and a stream with `include_usage` (`prompt_tokens` 23 with the
cache tokens), a stream cut after the first chunk, a cut and an overloaded error before it
(`502`, and `503` with `retryable: true`), and a `429` with `Retry-After: 7`. Env:

| Variable           | Default                    | Meaning                                                        |
|--------------------|----------------------------|----------------------------------------------------------------|
| `GATEWAY_API_KEY`  | none                       | dev key; without it the test is skipped (fails in CI)          |
| `GATEWAY_BASE_URL` | `http://127.0.0.1:8080/v1` | the gateway's OpenAI base URL                                  |
| `GATEWAY_PROVIDER` | `mock`                     | the stack's `LLM_PROVIDER`; set `ollama` for the default stack |
| `GATEWAY_CLAUDE`   | none                       | `mock` runs the `claude` group; unset skips it (fails in CI)   |

Against the mock provider and the mock Claude API, as in CI:

```sh
COMPOSE_PROFILES=mock-claude GATEWAY_ANTHROPIC_API_KEY=mock-key-not-secret \
  GATEWAY_ANTHROPIC_BASE_URL=http://mock-claude:8080 LLM_PROVIDER=mock docker compose up --build -d
GATEWAY_API_KEY=$(make -s dev-key NAME=sdk) GATEWAY_CLAUDE=mock make sdk-test
```

Against local Ollama (`ollama serve` with `qwen3.5:4b` pulled; `LLM_PROVIDER` unset or
`ollama`). The broken-stream case needs the mock, so it is skipped:

```sh
docker compose up --build -d
GATEWAY_API_KEY=$(make -s dev-key NAME=sdk) GATEWAY_PROVIDER=ollama make sdk-test
```

### Observability (ADR-011)

```sh
make up-obs        # stack + otel-collector, tempo, prometheus, grafana, with trace export on
make trace-check   # a traced request and a traced upload, both found in Tempo (see below)
```

Grafana: `http://127.0.0.1:3000` (`GRAFANA_HOST_PORT`), anonymous read-only; open
Explore → Tempo and search a trace ID. Tempo, Prometheus and the Collector have no host
ports, and traces and metrics are lost when their container stops.

Metrics: each HTTP service has a Prometheus `/metrics` endpoint, without a token, on a port that
is not published. Prometheus scrapes all three every 15s.

| Service      | Listener                                    | Metrics                                    |
|--------------|---------------------------------------------|--------------------------------------------|
| `gateway`    | internal `:8081`, never the public `:8080`  | `gateway_*`: requests, provider attempts, time to first chunk, circuit breakers |
| `go-api`     | internal `:8092`, never the public `:8090`  | `go_api_http_*`: requests by route and status, duration, in flight; `go_api_rate_limiter_degraded`: `1` while Redis does not answer |
| `ai-service` | `:8000`, which is internal as a whole       | `ai_service_http_*`: the same              |

In Grafana, open Dashboards → **Gateway**, or Explore → Prometheus and query a metric such as
`gateway_upstream_attempts_total` or `go_api_http_requests_total`. go-api and ai-service have no
dashboard yet. The raw output, also without the profile:

```sh
docker compose exec gateway wget -q -O - http://127.0.0.1:8081/metrics
docker compose exec go-api wget -q -O - http://127.0.0.1:8092/metrics
docker compose exec ai-service python -c \
  "import urllib.request; print(urllib.request.urlopen('http://127.0.0.1:8000/metrics').read().decode())"
```

In go-api and ai-service, `route` is the method and the pattern of a registered route, or
`unmatched` for a `404` or `405` of the router. The status `499` is used only when the
handler produced no response. A disconnect that the handler answers keeps that status: `504` in
go-api for a question, and in ai-service usually `200`, or `400` while the body is being read.
Health probes and `/metrics` itself are not counted.

`make up-obs` runs
`OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318 docker compose --profile observability up --build -d`.
A profile cannot set the apps' environment, so `docker compose --profile observability up`
alone starts an empty Tempo. To use plain `docker compose up --build` instead, put both
lines in `.env`:

```sh
COMPOSE_PROFILES=observability
OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318
```

Tracing modes (standard OpenTelemetry variables, same in Go and Python):

| Setting                                  | Effect                                                     |
|------------------------------------------|------------------------------------------------------------|
| `OTEL_EXPORTER_OTLP_ENDPOINT` empty      | nothing recorded or exported; trace IDs still in logs and `traceparent` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` set        | spans recorded and exported over OTLP/HTTP                 |
| `OTEL_SDK_DISABLED=true`                 | tracing off, even with an endpoint; `traceparent` passes through |

- Each service logs `trace export on`, `trace export off` or `tracing disabled` at start.
  The endpoint is never logged, and export errors have URLs replaced by `[redacted-url]`:
  an endpoint can carry credentials in its path or query.
- `traceparent` is W3C Trace Context only (no baggage). go-api is the public entry
  point: it starts a new trace and links the client's one. ai-service and the gateway's
  `:8081` join the caller's trace.
- ai-worker joins the trace of the upload through the job row, which stores `traceparent` and
  the request ID. Each attempt of a job is one span `index job`, also after a retry or a restart
  of the worker.
- `make trace-check` finds two traces in Tempo: a readiness request with spans of ai-service and
  the gateway, and the upload of a small document with spans of ai-service, ai-worker and the
  gateway. It works without Ollama, because a failed attempt is traced too. It deletes the
  document at the end.
- Health probes are traced only when the request carries `traceparent`; `/live` never.
- Every span carries `request_id`; go-api log lines carry `trace_id`.

## Kubernetes (Phase 2)

The `ops-local` environment (ADR-012): k3s on an OrbStack Linux machine, PostgreSQL under
CloudNativePG (ADR-014), and the app chart. The runbook
[`docs/runbooks/ops-local.md`](docs/runbooks/ops-local.md) builds it from scratch.

- `deploy/k8s/postgres`: the image catalog (PostgreSQL 18 + pgvector) and the `Cluster`,
  applied with `kubectl`, outside the chart, so `helm uninstall` never touches the data.
- `deploy/k8s/llm-gateway`: gateway, go-api, ai-service, ai-worker, and a migrations Job that
  runs before every install and upgrade (image `deploy/migrations/Dockerfile`).
- `deploy/k8s/secrets`: the database role Secrets, encrypted with SOPS for the age key in
  `.sops.yaml` (ADR-018). `scripts/k8s-db-secrets.sh` creates and rotates them,
  `make k8s-secrets` decrypts and applies them, and `make check-sops` (CI) fails on any
  unencrypted value.
- `deploy/k8s/cert-manager` and `deploy/k8s/traefik`: a local CA issues the Ingress
  certificate, and Traefik redirects HTTP to HTTPS. The API is served at
  `https://k3s.orb.local`; clients trust the CA the runbook exports.
- `make k8s-images` builds the images on the Mac (arm64; the GHCR images are amd64 only) and
  imports them into k3s. `make lint-helm` lints and renders the chart.
- `scripts/k8s-rollout-check.sh` restarts the gateway under streaming load over HTTPS and fails
  on any failed request.

## License

[MIT](LICENSE)
