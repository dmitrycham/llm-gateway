GO_MODULES := services/go-api services/gateway
PY_SERVICE := services/ai-service
GOLANGCI   := golangci-lint
UV         := uv
# Absolute path, because golangci-lint runs inside each module directory.
GOLANGCI_CONFIG := $(CURDIR)/.golangci.yml
# Pinned so local runs and CI lint the contracts with the same rules.
REDOCLY    := npx --yes @redocly/cli@2.83.0
OPENAPI    := api/openapi/internal-ai.yaml api/openapi/gateway.yaml api/openapi/public.yaml
GO_API     := services/go-api
AICLIENT   := $(GO_API)/internal/aiclient/aiclient.gen.go
# Base commit for the breaking-change check; CI passes the PR merge base explicitly.
BASE       ?= origin/main
# Local k3s VM (docs/runbooks/ops-local.md).
K8S_SSH    ?= ops@k3s.orb.local
# The tag is the commit. With uncommitted or untracked changes it gets "-dirty-<UTC time>": a
# tag reused for different code would leave `helm upgrade` with an unchanged pod spec, so pods
# would keep the old image while the migrations Job ran the new SQL. Set once per make run (:=).
ifndef K8S_TAG
K8S_TAG := $(shell sha=$$(git rev-parse --short=12 HEAD); \
	if [ -n "$$(git status --porcelain)" ]; then echo "$$sha-dirty-$$(date -u +%Y%m%d%H%M%S)"; \
	else echo "$$sha"; fi)
endif
K8S_IMAGES := gateway go-api ai-service migrations
CHART      := deploy/k8s/llm-gateway
K8S_VERSION := 1.36.7

.PHONY: help lint lint-go lint-py lint-api fmt fmt-go fmt-py test test-go test-py py-sync smoke seed \
	test-db dev-key key-list key-revoke key-quota create-admin budget-set budget-show e2e sdk-test up-obs trace-check generate check-generated check-drift check-compat check-compat-test \
	eval-check eval-record eval-retrieval eval-answers eval-grade eval-report k8s-images k8s-secrets lint-helm test-helm check-sops

help: ## Show targets
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-18s %s\n", $$1, $$2}'

lint: lint-go lint-py lint-api ## Run all linters

lint-api: ## Lint OpenAPI contracts
	$(REDOCLY) lint --config redocly.yaml $(OPENAPI)

# golangci-lint does not lint a go.work multi-module tree with ./..., so run it per module.
lint-go:
	@for m in $(GO_MODULES); do \
		echo "==> golangci-lint $$m"; \
		(cd $$m && $(GOLANGCI) run --config "$(GOLANGCI_CONFIG)" ./...) || exit 1; \
	done

lint-py: py-sync
	cd $(PY_SERVICE) && $(UV) run ruff check .
	cd $(PY_SERVICE) && $(UV) run ruff format --check .
	cd $(PY_SERVICE) && $(UV) run mypy

fmt: fmt-go fmt-py ## Format Go and Python code

fmt-go:
	@for m in $(GO_MODULES); do \
		(cd $$m && $(GOLANGCI) fmt --config "$(GOLANGCI_CONFIG)" ./...) || exit 1; \
	done

fmt-py: py-sync
	cd $(PY_SERVICE) && $(UV) run ruff check --fix .
	cd $(PY_SERVICE) && $(UV) run ruff format .

test: test-go test-py ## Run all tests

test-go: ## Run Go tests
	@for m in $(GO_MODULES); do \
		echo "==> go test $$m"; \
		(cd $$m && go test -race ./...) || exit 1; \
	done

test-py: py-sync ## Run Python tests
	cd $(PY_SERVICE) && $(UV) run pytest

py-sync:
	@cd $(PY_SERVICE) && $(UV) sync --locked --quiet

eval-check: py-sync ## Check the rules of the evaluation set (data/evaluations)
	cd $(PY_SERVICE) && $(UV) run python -m tools.evals check

eval-record: ## Record the embeddings of the evaluation set from the running Compose stack (needs LLM_PROVIDER=ollama)
	bash scripts/eval-run.sh record

eval-retrieval: py-sync ## Print Recall@5 of the evaluation set from the recorded embeddings
	cd $(PY_SERVICE) && $(UV) run python -m tools.evals retrieval

eval-answers: ## Ask the chat model of the running Compose stack all questions of the evaluation set (needs LLM_PROVIDER=ollama)
	bash scripts/eval-run.sh answers

# abspath, because the command runs in another directory.
eval-grade: py-sync ## Grade the answers of the latest run in the terminal (RUN=<path> for another run)
	@cd $(PY_SERVICE) && $(UV) run python -m tools.evals grade $(if $(RUN),--run "$(abspath $(RUN))")

eval-report: py-sync ## Write the search results and the latest graded run into docs/rag-evaluation.md
	cd $(PY_SERVICE) && $(UV) run python -m tools.evals report

smoke: ## Smoke-test the running Compose stack
	scripts/smoke-test.sh

seed: ## Create the demo workspace and site in the running Compose stack, or print their IDs
	scripts/seed.sh

# Destructive: rolls the app, gateway and ai migrations down and up, which deletes every
# app.*, gateway.* and ai.* row.
test-db: ## DB tests of go-api, gateway and ai-service against the running Compose stack (wipes app.*, gateway.* and ai.* rows)
	scripts/test-db.sh

# -T keeps stdout clean, so KEY=$$(make -s dev-key) captures the key alone.
dev-key: ## Issue a gateway API key (NAME=dev, optional WORKSPACE_ID=<uuid>, PII_MODE=off|redact|block, LOCAL_ONLY=true|false, ALLOWED_PROVIDERS=ollama,anthropic); printed once
	docker compose exec -T gateway gateway issue-key --name "$(or $(NAME),dev)" \
		$(if $(WORKSPACE_ID),--workspace-id "$(WORKSPACE_ID)") \
		$(if $(PII_MODE),--pii-mode "$(PII_MODE)") \
		$(if $(LOCAL_ONLY),--local-only=$(LOCAL_ONLY)) \
		$(if $(ALLOWED_PROVIDERS),--allowed-providers "$(ALLOWED_PROVIDERS)")

# The recipes start with @, so make does not print a key that was passed as KEY_ID by mistake.
key-list: ## List the gateway API keys with their IDs, quotas and status (optional WORKSPACE_ID=<uuid>)
	@docker compose exec -T gateway gateway key list \
		$(if $(WORKSPACE_ID),--workspace-id "$(WORKSPACE_ID)")

key-revoke: ## Revoke a gateway API key for good (KEY_ID=<uuid> from key-list)
	@docker compose exec -T gateway gateway key revoke --key-id "$(KEY_ID)"

key-quota: ## Set the requests per minute of a gateway API key (KEY_ID=<uuid> from key-list, PER_MINUTE=<n>|default)
	@docker compose exec -T gateway gateway key quota --key-id "$(KEY_ID)" --per-minute "$(PER_MINUTE)"

create-admin: ## Create an administrator of a workspace (EMAIL=<email>, WORKSPACE_ID=<uuid>, ROLE=owner|editor, default owner); the password is printed once
	docker compose exec -T go-api go-api create-admin --email "$(EMAIL)" --workspace-id "$(WORKSPACE_ID)" \
		$(if $(ROLE),--role "$(ROLE)")

budget-set: ## Set a budget: monthly, or daily for a site (SCOPE=workspace|site|indexing, SCOPE_ID=<workspace uuid, or site uuid for site>, USD=<decimal>|off, TOKENS=<n>|off); applies to the current period at once
	docker compose exec -T gateway gateway budget set --scope "$(or $(SCOPE),workspace)" --scope-id "$(SCOPE_ID)" \
		$(if $(USD),--usd "$(USD)") \
		$(if $(TOKENS),--tokens "$(TOKENS)")

budget-show: ## Show a budget: limits, current period, reserved and spent (SCOPE=workspace|site|indexing, SCOPE_ID=<workspace uuid, or site uuid for site>)
	docker compose exec -T gateway gateway budget show --scope "$(or $(SCOPE),workspace)" --scope-id "$(SCOPE_ID)"

# Installs the headless Chromium first; does nothing when it is already there. --with-deps also
# installs system packages with apt and sudo: right for the Linux runner, not for a developer's
# machine, so only when CI is set (GitHub sets it).
e2e: ## Run the Playwright tests against the running Compose stack
	cd web && npm ci --no-audit --no-fund && \
		npx playwright install $(if $(CI),--with-deps) --only-shell chromium && \
		npx playwright test

# Env: GATEWAY_API_KEY (without it the spec is skipped, and fails in CI), GATEWAY_BASE_URL,
# GATEWAY_PROVIDER (mock or ollama); README "OpenAI SDK contract test". `make e2e` runs the
# same spec with the rest.
sdk-test: ## Run only the OpenAI SDK contract test against the running Compose stack
	cd web && npm ci --no-audit --no-fund && npx playwright test e2e/openai-sdk.spec.ts

# A Compose profile cannot set the apps' environment, so the endpoint is set here; without
# it the apps do not export and Tempo stays empty (ADR-011, README "Observability").
up-obs: ## Start the stack with the observability profile and trace export on
	OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318 \
		docker compose --profile observability up --build --detach

trace-check: ## Check that one request is traced across ai-service and gateway (after up-obs)
	scripts/trace-check.sh

# Native (arm64) builds on the Mac, streamed into k3s's containerd: the GHCR release images are
# amd64 only. The VM's sudoers allows exactly this import command (runbook, step 1).
k8s-images: ## Build the images and import them into k3s on the VM (K8S_SSH=ops@k3s.orb.local)
	@for s in gateway go-api ai-service; do \
		docker build -t llm-gateway-$$s:$(K8S_TAG) services/$$s || exit 1; \
	done
	docker build -f deploy/migrations/Dockerfile -t llm-gateway-migrations:$(K8S_TAG) .
	@# bash for pipefail (make runs /bin/sh): a failed docker save must fail the target.
	bash -o pipefail -c 'docker save $(foreach i,$(K8S_IMAGES),llm-gateway-$(i):$(K8S_TAG)) | \
		ssh $(K8S_SSH) sudo -n /usr/local/bin/k3s ctr images import -'
	@echo "imported; deploy with --set-string image.tag=$(K8S_TAG)"

k8s-secrets: ## Decrypt deploy/k8s/secrets and apply them to k3s (needs sops, the age key, kubectl)
	scripts/k8s-db-secrets.sh apply

check-sops: ## Fail if a Secret under deploy/k8s is not SOPS-encrypted (needs ruby)
	scripts/check-sops.rb

# The cluster's Kubernetes version (runbook, step 2), so kubeVersion in Chart.yaml is checked
# against it rather than Helm's built-in default.
lint-helm: ## Lint and render the Helm chart (needs helm)
	helm lint --strict $(CHART) --kube-version $(K8S_VERSION) --set image.tag=lint
	helm template llm-gateway $(CHART) --kube-version $(K8S_VERSION) --set image.tag=lint >/dev/null

test-helm: ## Test the Helm chart and the k8s scripts (needs helm, ruby, perl)
	K8S_VERSION=$(K8S_VERSION) deploy/k8s/llm-gateway.test.rb
	scripts/k8s-rollout-check.test.sh
	scripts/k8s-sse-check.test.sh
	scripts/check-sops.test.sh
	scripts/k8s-db-secrets.test.sh

generate: ## Regenerate Go code from the OpenAPI contracts
	cd $(GO_API) && go generate ./...

# Needs a clean go-api tree: any modified or untracked file after `generate` fails the check.
check-generated: ## Fail if generated Go code is missing or out of date (uses git)
	@git ls-files --error-unmatch -- $(AICLIENT) >/dev/null 2>&1 || \
		{ echo "$(AICLIENT) is not committed: run make generate and commit it" >&2; exit 1; }
	$(MAKE) generate
	@if [ -n "$$(git status --porcelain -- $(GO_API))" ]; then \
		echo "Generated code is out of date: run make generate and commit the result." >&2; \
		git status --porcelain -- $(GO_API) >&2; \
		git --no-pager diff --stat -- $(GO_API) >&2; \
		exit 1; \
	fi
	cd $(GO_API) && go build ./...

check-drift: ## Compare the FastAPI schema with internal-ai.yaml (needs oasdiff)
	scripts/check-openapi-drift.sh

check-compat: ## Breaking-change check of the contracts against BASE (needs oasdiff, git)
	scripts/check-openapi-compat.sh $(BASE)

check-compat-test: ## Test the breaking-change check script (needs oasdiff, git)
	scripts/check-openapi-compat.test.sh
