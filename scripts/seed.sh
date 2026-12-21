#!/usr/bin/env bash
# Creates the demo workspace and its site (site_key `demo`) in the running Compose stack, and
# prints their IDs. A second run creates nothing and prints the same IDs. Run after
# `docker compose up -d`.
set -euo pipefail

cd "$(dirname "$0")/.."

# Runs as the superuser of the postgres container. Single quotes on purpose: $POSTGRES_*
# expand inside the container, not here.
# shellcheck disable=SC2016
docker compose exec -T postgres \
  sh -c 'exec psql -v ON_ERROR_STOP=1 -qAt -U "$POSTGRES_USER" -d "$POSTGRES_DB"' <<'SQL'
BEGIN;
WITH workspace AS (
  INSERT INTO app.workspaces (id, name)
  SELECT uuidv7(), 'Demo workspace'
  WHERE NOT EXISTS (SELECT FROM app.sites WHERE site_key = 'demo')
  RETURNING id
)
INSERT INTO app.sites (id, workspace_id, site_key, session_limits)
SELECT uuidv7(), id, 'demo', '{"max_messages": 50}' FROM workspace;
SELECT format('workspace_id=%s site_id=%s site_key=%s', workspace_id, id, site_key)
FROM app.sites WHERE site_key = 'demo';
COMMIT;
SQL
