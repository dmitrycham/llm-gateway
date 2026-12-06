#!/usr/bin/env bash
# Gateway DB tests against the running Compose stack. Run after `docker compose up -d`.
#
# 1. Rolls the gateway migrations down to zero and up again, so both directions are
#    checked. This DELETES every gateway.* row, including issued dev keys.
# 2. Runs the gateway Go tests with GATEWAY_TEST_DATABASE_URL set, so the DB tests run
#    instead of skipping. They connect as gateway_service, the role the gateway uses.
#    The append-only checks of gateway.audit_events also connect as migrator, the owner
#    (GATEWAY_TEST_MIGRATOR_DATABASE_URL and GATEWAY_TEST_MIGRATOR_PASSWORD).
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

# The same URL as the migrate service in compose.yaml; it reads PGPASSWORD from its own
# environment. PGDATABASE is passed explicitly: a new container takes POSTGRES_DB from
# this shell, which may differ from the one the running stack was started with.
migrate_gateway() {
  docker compose run --rm --no-deps -T -e PGDATABASE="$pg_db" --entrypoint migrate migrate \
    -path /migrations/gateway \
    -database "postgres://migrator@postgres:5432?sslmode=disable&search_path=public&x-migrations-table=schema_migrations_gateway" \
    "$@"
}

echo "==> gateway migrations: down -all"
migrate_gateway down -all
echo "==> gateway migrations: up"
migrate_gateway up

echo "==> go test services/gateway (with PostgreSQL)"
cd services/gateway
GATEWAY_TEST_DATABASE_URL="postgres://gateway_service@${pg_addr}/${pg_db}?sslmode=disable&connect_timeout=3" \
  PGPASSWORD="$gateway_password" \
  GATEWAY_TEST_MIGRATOR_DATABASE_URL="postgres://migrator@${pg_addr}/${pg_db}?sslmode=disable&connect_timeout=3" \
  GATEWAY_TEST_MIGRATOR_PASSWORD="$migrator_password" \
  go test -race -count=1 ./...
