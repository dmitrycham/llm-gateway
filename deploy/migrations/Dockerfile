# syntax=docker/dockerfile:1
# The migrations of all three schemas in one image, for the Kubernetes migrations Job
# (deploy/k8s/llm-gateway/templates/migrations-job.yaml). Compose mounts the same directories
# into the same paths instead. Build context: the repository root (`make k8s-images`);
# Dockerfile.dockerignore next to this file keeps the context to the SQL.
FROM migrate/migrate:v4.20.1
COPY services/go-api/migrations /migrations/app
COPY services/ai-service/migrations /migrations/ai
COPY services/gateway/migrations /migrations/gateway
# The image only reads files; the Job runs it as a non-root user.
USER 10001
