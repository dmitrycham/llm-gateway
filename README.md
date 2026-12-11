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
| `data`                 | Sample documents and eval sets               |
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
| `go-api`     | `http://127.0.0.1:8090/health/live` | Public API                               |
| `postgres`   | `127.0.0.1:5432`                    | PostgreSQL 18 + pgvector                 |
| `gateway`    | `http://127.0.0.1:8080`             | OpenAI-compatible API; needs an API key  |
| `ai-service` | not published                       | Internal API (`internal-ai.yaml`)        |
| `ai-worker`  | not published                       | Indexes documents; no HTTP listener      |
| `redis`      | not published                       | Rate limits and cache                    |
| `api-docs`   | `http://127.0.0.1:8091`             | Swagger UI, `docs` profile only          |

- `make dev-key` issues a gateway API key for local clients
  (`Authorization: Bearer <key>`). The key is printed once; only its hash is stored.
  `PII_MODE=off|redact|block` sets the application's personal-data policy for cloud
  models (default `redact`, see "Personal data" below).
- `make test-db` runs the gateway DB tests against the running stack. It rolls the
  `gateway` migrations down and up first, so it **deletes all `gateway.*` rows**,
  including issued dev keys.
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
    `mock-broken-stream`, `mock-error` and `mock-cloud` (the echo model marked as a cloud
    model, for the personal-data policy). The gateway logs a warning while it is active.

  `GATEWAY_MODEL_CATALOG` points to a custom catalog file instead.
- Indexing: `ai-worker` takes jobs from the queue in PostgreSQL, reads the source files from
  the `documents` volume (`ai-service` writes them there), and embeds the chunks through the
  gateway. `LLM_PROVIDER` also picks its embedding profile; with `ollama`, pull the model once
  with `ollama pull nomic-embed-text`. `make smoke` indexes a document when the provider is
  `mock`. Details: [`services/ai-service/README.md`](services/ai-service/README.md#indexing-pipeline).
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
    by operation; the caller cannot.
  - Idempotency on that route: `X-Idempotency-Key-Hash` and `X-Idempotency-Request-Hash` are
    accepted only with `generate` and only together (`400 invalid_request` otherwise). Until
    LGW-60 they are checked but **nothing is stored or replayed**, so a retry with the same key
    makes a second model call.
  - Gateway env vars for the internal listener:
    - `GATEWAY_SERVICE_TOKEN`: static bearer token for `/internal/v1/*` (required in Compose;
      in k3s, mounted from Secret `llm-gateway-service-token`, key `token`).
    - `GATEWAY_EMBEDDING_MODEL`: provider model name (default `nomic-embed-text` for `ollama`,
      `embed` for `mock`).
    - `GATEWAY_EMBEDDING_DIMENSIONS`: expected vector dimension (default `768`, range `1..16000`).
    - `GATEWAY_EMBEDDING_MAX_BATCH_SIZE`: maximum texts per request (default `64`; above it
      returns `422 validation_failed`).
    - `GATEWAY_CONDENSE_MODEL`, `GATEWAY_GENERATE_MODEL`: the model of each chat operation, as a
      catalog alias, not a provider model name (default `default-chat`). An alias that is not in
      the catalog stops the gateway at startup, so with a custom `GATEWAY_MODEL_CATALOG` that has
      no `default-chat`, set both.
- Personal data (ADR-016): for catalog entries with `"locality": "cloud"`, the
  application's `pii_mode` applies to message text. `redact` replaces email addresses,
  phone numbers, card numbers and IBANs with placeholders such as `[EMAIL_1]` before the
  provider call; `block` refuses the request with `400 pii_detected`; `off` sends the text
  unchanged. Local models are never checked. Usage rows keep only the counts by type, in
  `gateway.llm_usage_events.pii_redactions`. With `LLM_PROVIDER=mock`:

  ```sh
  KEY=$(make -s dev-key NAME=pii)
  curl -sS http://127.0.0.1:8080/v1/chat/completions \
    -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
    -d '{"model":"mock-cloud","messages":[{"role":"user","content":"Mail jane@example.com"}]}'
  ```

  The echoed answer contains `[EMAIL_1]` instead of the address.

  Internal chat calls (`condense`, `generate`) have no application, so they always use `redact`
  for cloud models. Contact details in the source documents are replaced too: a cloud answer may
  say `[PHONE_1]`, and a query condensed by a cloud model may hold a placeholder.
- `docker compose down` keeps the data. `docker compose down -v` is **destructive**: it
  deletes the database volume and the `documents` volume with the source files. Roles and
  their passwords are created only on the first start of an empty database volume.
- The `events` profile is reserved for Stage 7.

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
make e2e   # npm ci + playwright test; E2E_BASE_URL overrides http://127.0.0.1:8090
```

So far there are only API tests (go-api `/health/live` and the OpenAI SDK test below) and
no browser; Stage 9 adds browser tests for the widget.

#### OpenAI SDK contract test

`web/e2e/openai-sdk.spec.ts` calls the gateway through the official OpenAI Node SDK (pinned
in `web/package.json`): a plain request, a stream that ends normally, a stream that the
provider breaks and an invalid key. On the broken stream, `finalChatCompletion()` of the
`chat.completions.stream()` helper rejects with "missing finish_reason". A raw
`create({ stream: true })` loop just ends without an error, so such clients must check
`finish_reason` themselves.
CI runs the test in `make e2e` on the mock provider. Env:

| Variable           | Default                    | Meaning                                                        |
|--------------------|----------------------------|----------------------------------------------------------------|
| `GATEWAY_API_KEY`  | none                       | dev key; without it the test is skipped (fails in CI)          |
| `GATEWAY_BASE_URL` | `http://127.0.0.1:8080/v1` | the gateway's OpenAI base URL                                  |
| `GATEWAY_PROVIDER` | `mock`                     | the stack's `LLM_PROVIDER`; set `ollama` for the default stack |

Against the mock provider, as in CI:

```sh
LLM_PROVIDER=mock docker compose up --build -d
GATEWAY_API_KEY=$(make -s dev-key NAME=sdk) make sdk-test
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
make trace-check   # one traced request: ai-service -> gateway, found in Tempo
```

Grafana: `http://127.0.0.1:3000` (`GRAFANA_HOST_PORT`), anonymous read-only; open
Explore → Tempo and search a trace ID. Tempo, Prometheus and the Collector have no host
ports, and traces and metrics are lost when their container stops.

Metrics: the gateway serves Prometheus `/metrics` on its internal listener `:8081` only,
never on the public `:8080`. Prometheus scrapes it every 15s. In Grafana, open
Dashboards → **Gateway** (requests, latency, provider attempts, time to first chunk), or
Explore → Prometheus and query a metric such as `gateway_upstream_attempts_total`. The raw
output, also without the profile:

```sh
docker compose exec gateway wget -q -O - http://127.0.0.1:8081/metrics
```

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
