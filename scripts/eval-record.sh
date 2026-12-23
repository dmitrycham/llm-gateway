#!/usr/bin/env bash
# Records the embeddings of the evaluation set (data/evaluations) with the model of the running
# Compose stack, and prints Recall@5 from them. Needs LLM_PROVIDER=ollama and a running Ollama.
# Run after `docker compose up -d --build`.
#
# Env: OLLAMA_URL (default http://127.0.0.1:11434), Ollama as this machine reaches it.
set -euo pipefail

cd "$(dirname "$0")/.."

ollama_url="${OLLAMA_URL:-http://127.0.0.1:11434}"

# For the digest of the model: the gateway only knows its name.
if ! tags="$(curl -fsS "$ollama_url/api/tags")"; then
  echo "eval-record: Ollama does not answer at $ollama_url (start it, or set OLLAMA_URL)" >&2
  exit 1
fi

# In a one-off container of ai-service, because the gateway's internal port is not published.
# The container also has the gateway's token already, so this script never sees it.
# tools/ is not in the image, so it is mounted. Its PyYAML comes with uvicorn[standard].
# --user: the new files belong to the caller, and not to the user of the image.
printf '%s' "$tags" | docker compose run --rm --no-deps -T \
  --user "$(id -u):$(id -g)" \
  -e PYTHONDONTWRITEBYTECODE=1 \
  -e OTEL_SDK_DISABLED=true \
  -v "$PWD/services/ai-service/tools:/evals/tools:ro" \
  -v "$PWD/data/evaluations:/evals/data" \
  -w /evals \
  ai-service python -m tools.evals record --data /evals/data

# With the code of the working tree: if the image has other code, the texts differ, and this
# fails and says what to do.
make eval-retrieval
