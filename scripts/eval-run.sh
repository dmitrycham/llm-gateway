#!/usr/bin/env bash
# Runs a command of the evaluation set (data/evaluations) against the running Compose stack:
#   record   records the embeddings of all chunks and questions, and prints Recall@5 from them
#   answers  asks the chat model all questions, and writes data/evaluations/runs/<run>.json
# Needs LLM_PROVIDER=ollama and a running Ollama. Run after `docker compose up -d --build`.
#
# Env: OLLAMA_URL (default http://127.0.0.1:11434), Ollama as this machine reaches it.
set -euo pipefail

command="${1:-}"
case "$command" in
  record | answers) ;;
  *)
    echo "usage: $0 record|answers" >&2
    exit 2
    ;;
esac

cd "$(dirname "$0")/.."

ollama_url="${OLLAMA_URL:-http://127.0.0.1:11434}"

# For the digest of the model: the gateway only knows its name.
if ! tags="$(curl -fsS --max-time 10 "$ollama_url/api/tags")"; then
  echo "eval-$command: Ollama does not answer at $ollama_url (start it, or set OLLAMA_URL)" >&2
  exit 1
fi

# In a one-off container of ai-service, because the internal ports of ai-service and the gateway
# are not published. The container also has the tokens already, so this script never sees them.
# tools/ is not in the image, so it is mounted. Its PyYAML comes with uvicorn[standard].
# --user: the new files belong to the caller, and not to the user of the image.
printf '%s' "$tags" | docker compose run --rm --no-deps -T \
  --user "$(id -u):$(id -g)" \
  -e PYTHONDONTWRITEBYTECODE=1 \
  -e OTEL_SDK_DISABLED=true \
  -v "$PWD/services/ai-service/tools:/evals/tools:ro" \
  -v "$PWD/data/evaluations:/evals/data" \
  -w /evals \
  ai-service python -m tools.evals "$command" --data /evals/data

if [ "$command" = record ]; then
  # With the code of the working tree: if the image has other code, the texts differ, and this
  # fails and says what to do.
  make eval-retrieval
fi
