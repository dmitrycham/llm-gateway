#!/usr/bin/env bash
# DB tests of the gateway, go-api and ai-service against the running Compose stack. Run after
# `docker compose up -d`.
#
# 1. Rolls the app, gateway and ai migrations down to zero and up again, so both directions
#    are checked. This DELETES every app.*, gateway.* and ai.* row, including the demo site of
#    `make seed` and issued dev keys.
# 2. Runs the gateway Go tests with GATEWAY_TEST_DATABASE_URL set, so the DB tests run
#    instead of skipping. They connect as gateway_service, the role the gateway uses.
#    The append-only checks of gateway.audit_events also connect as migrator, the owner
#    (GATEWAY_TEST_MIGRATOR_DATABASE_URL and GATEWAY_TEST_MIGRATOR_PASSWORD).
# 3. Runs the go-api Go tests with GO_API_TEST_DATABASE_URL set. They connect as app_service,
#    the role go-api uses. The rate limit tests get a Redis of their own
#    (GO_API_TEST_REDIS_ADDR), because the one of the stack has no published port.
# 4. Runs the ai-service tests marked `db` with AI_SERVICE_TEST_DATABASE_URL set. They
#    connect as ai_service, the role under the RLS policies of ADR-008. Embedding profiles
#    are read-only for ai_service, so the tests create them as migrator
#    (AI_SERVICE_TEST_MIGRATOR_DATABASE_URL and AI_SERVICE_TEST_MIGRATOR_PASSWORD).
#    The queue tests claim, heartbeat and reap as ai_worker, the indexing worker's role
#    (AI_SERVICE_TEST_WORKER_DATABASE_URL and AI_SERVICE_TEST_WORKER_PASSWORD).
#    AI_SERVICE_TEST_REQUIRE_DB=1 makes a missing variable fail the tests instead of
#    skipping them, so a renamed variable cannot turn this step into a green no-op.
#
# A running ai-worker is stopped first and started again at the end: its reaper would take the
# expired jobs the queue tests set up, and its queries would fail while the tables are gone.
# A running gateway is stopped and started again in the same way: its budget reaper would
# settle the expired reservations the gateway reaper tests set up, and its generation cleanup
# would delete the expired generation records of the cleanup tests. A running go-api is stopped
# too: its queries would fail while the tables are gone.
#
# The address, database name and password come from the running stack, not from .env:
# Compose parses .env with its own rules (not shell), and shell variables override it.
set -euo pipefail

cd "$(dirname "$0")/.."

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

pg_addr="$(docker compose port postgres 5432)" ||
  fail "postgres: could not resolve the published port (is the stack up?)"
pg_db="$(docker compose exec -T postgres printenv POSTGRES_DB)" ||
  fail "postgres: could not read POSTGRES_DB"
# Stays in a variable and the environment of go test, never on a command line.
gateway_password="$(docker compose exec -T gateway printenv PGPASSWORD)" ||
  fail "gateway: could not read its database password"
# PGPASSWORD already holds the gateway_service password, so the migrator one gets its
# own variable, which the test sets on its connection config.
migrator_password="$(docker compose exec -T postgres printenv MIGRATOR_PASSWORD)" ||
  fail "postgres: could not read MIGRATOR_PASSWORD"
# From the postgres container, which created the role with it, so go-api need not run.
app_service_password="$(docker compose exec -T postgres printenv APP_SERVICE_PASSWORD)" ||
  fail "postgres: could not read APP_SERVICE_PASSWORD"
# The passwords of the ai roles come from the postgres container, which created the roles with
# them, so ai-service and ai-worker need not run.
ai_service_password="$(docker compose exec -T postgres printenv AI_SERVICE_PASSWORD)" ||
  fail "postgres: could not read AI_SERVICE_PASSWORD"
ai_worker_password="$(docker compose exec -T postgres printenv AI_WORKER_PASSWORD)" ||
  fail "postgres: could not read AI_WORKER_PASSWORD"

# The same URL as the migrate service in compose.yaml; it reads PGPASSWORD from its own
# environment. PGDATABASE is passed explicitly: a new container takes POSTGRES_DB from
# this shell, which may differ from the one the running stack was started with.
# $1: the schema (app, gateway or ai); the rest goes to migrate.
migrate_schema() {
  local schema="$1"
  shift
  docker compose run --rm --no-deps -T -e PGDATABASE="$pg_db" --entrypoint migrate migrate \
    -path "/migrations/$schema" \
    -database "postgres://migrator@postgres:5432?sslmode=disable&search_path=public&x-migrations-table=schema_migrations_$schema" \
    "$@"
}

# The services to start again at the end; one EXIT trap starts them all. It also stops the Redis
# of the go-api tests, which --rm then removes.
stopped=()
test_redis=""
clean_up() {
  local service
  [[ -z "$test_redis" ]] || docker stop "$test_redis" >/dev/null ||
    echo "could not stop the test Redis $test_redis" >&2
  # The ${…+…} form: bash 3.2 (macOS) treats an empty array as unset under set -u.
  for service in ${stopped[@]+"${stopped[@]}"}; do
    docker compose start "$service" || echo "could not start $service again" >&2
  done
}
# Set before any stop, so an interrupted stop is undone too. The exit code stays the tests'.
trap clean_up EXIT

# The gateway's password was read above, while it was still running.
for service in go-api ai-worker gateway; do
  if [[ -n "$(docker compose ps --status running --quiet "$service")" ]]; then
    echo "==> stopping $service for the tests"
    stopped+=("$service")
    docker compose stop "$service"
  fi
done

for schema in app gateway ai; do
  echo "==> $schema migrations: down -all"
  migrate_schema "$schema" down -all
  echo "==> $schema migrations: up"
  migrate_schema "$schema" up
done

echo "==> go test services/gateway (with PostgreSQL)"
(
  cd services/gateway
  GATEWAY_TEST_DATABASE_URL="postgres://gateway_service@${pg_addr}/${pg_db}?sslmode=disable&connect_timeout=3" \
    PGPASSWORD="$gateway_password" \
    GATEWAY_TEST_MIGRATOR_DATABASE_URL="postgres://migrator@${pg_addr}/${pg_db}?sslmode=disable&connect_timeout=3" \
    GATEWAY_TEST_MIGRATOR_PASSWORD="$migrator_password" \
    go test -race -count=1 ./...
)

# The image of the redis service, on a random port of 127.0.0.1.
redis_image="$(docker inspect --format '{{.Config.Image}}' "$(docker compose ps --all --quiet redis)")" ||
  fail "redis: could not read the image of the service (is the stack up?)"
test_redis="$(docker run -d --rm -p 127.0.0.1::6379 "$redis_image")" ||
  fail "redis: could not start a container for the go-api tests"
redis_addr="$(docker port "$test_redis" 6379/tcp)" ||
  fail "redis: could not resolve the port of the test container"
redis_deadline=$((SECONDS + 15))
until docker exec "$test_redis" redis-cli ping >/dev/null 2>&1; do
  ((SECONDS < redis_deadline)) || fail "redis: the test container does not answer"
  sleep 0.2
done

echo "==> go test services/go-api (with PostgreSQL and Redis)"
(
  cd services/go-api
  GO_API_TEST_DATABASE_URL="postgres://app_service@${pg_addr}/${pg_db}?sslmode=disable&connect_timeout=3" \
    PGPASSWORD="$app_service_password" \
    GO_API_TEST_REDIS_ADDR="$redis_addr" \
    go test -race -count=1 ./...
)

# --no-cov: the coverage threshold is for the whole suite, not the DB subset.
echo "==> pytest services/ai-service -m db (with PostgreSQL)"
cd services/ai-service
AI_SERVICE_TEST_DATABASE_URL="postgres://ai_service@${pg_addr}/${pg_db}?sslmode=disable&connect_timeout=3" \
  PGPASSWORD="$ai_service_password" \
  AI_SERVICE_TEST_MIGRATOR_DATABASE_URL="postgres://migrator@${pg_addr}/${pg_db}?sslmode=disable&connect_timeout=3" \
  AI_SERVICE_TEST_MIGRATOR_PASSWORD="$migrator_password" \
  AI_SERVICE_TEST_WORKER_DATABASE_URL="postgres://ai_worker@${pg_addr}/${pg_db}?sslmode=disable&connect_timeout=3" \
  AI_SERVICE_TEST_WORKER_PASSWORD="$ai_worker_password" \
  AI_SERVICE_TEST_REQUIRE_DB=1 \
  uv run --locked pytest -m db --no-cov
