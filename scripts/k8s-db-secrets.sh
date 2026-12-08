#!/usr/bin/env bash
# The database role Secrets of the k3s environment, kept in git as SOPS files (ADR-018):
# deploy/k8s/secrets/llm-gateway-db-<role with - for _>.sops.yaml, one kubernetes.io/basic-auth
# Secret each, encrypted with the age key in .sops.yaml.
#
#   init          writes the file of every role that has none. The password is taken from the
#                 live Secret when the cluster has one (so a running cluster keeps working),
#                 otherwise it is random (openssl rand -hex 24: hex needs no escaping in a URL).
#   rotate <role> gives one role a new random password in its file. Then `apply` and restart
#                 the pods that use it (they read the password at start).
#   apply         decrypts every file and applies it with kubectl.
#
# A password never reaches disk or argv in plain text: it lives in a shell variable and goes
# through pipes (printf is a builtin). No here-documents: bash 3.2 (macOS) writes them to a
# temporary file. Needs sops >= 3.12 (age post-quantum keys) and, for decrypting, the age
# identity (SOPS_AGE_KEY_FILE or sops's default path); `init` and `apply` need kubectl pointing
# at the cluster. Env: NAMESPACE (llm-gateway).
set -euo pipefail

cd "$(dirname "$0")/.."
NAMESPACE="${NAMESPACE:-llm-gateway}"
SECRETS_DIR="deploy/k8s/secrets"
# The same five roles as deploy/k8s/postgres/cluster.yaml: migrator owns the database (initdb),
# the other four are managed roles.
ROLES=(migrator app_service ai_service ai_worker gateway_service)

usage() {
  echo "usage: $0 init | rotate <role> | apply" >&2
  echo "roles: ${ROLES[*]}" >&2
  exit 2
}

secret_name() { printf 'llm-gateway-db-%s' "${1//_/-}"; }
secret_file() { printf '%s/%s.sops.yaml' "$SECRETS_DIR" "$(secret_name "$1")"; }

known_role() {
  local r
  for r in "${ROLES[@]}"; do
    [[ "$r" == "$1" ]] && return 0
  done
  return 1
}

new_password() {
  local pw
  pw="$(openssl rand -hex 24)"
  [[ "$pw" =~ ^[0-9a-f]{48}$ ]] || { echo "openssl rand gave no 48 hex digits" >&2; return 1; }
  printf '%s' "$pw"
}

# live_password <role>: the password of the role's Secret in the cluster, or nothing when the
# Secret does not exist. --ignore-not-found keeps "no Secret" (exit 0, no output) apart from
# "cluster unreachable" (non-zero), which must stop init: generating new passwords for a
# running cluster would lock its services out.
live_password() {
  local b64
  # Explicit return: this runs inside $(...), where bash does not apply set -e.
  b64="$(kubectl -n "$NAMESPACE" get secret "$(secret_name "$1")" --ignore-not-found \
    -o jsonpath='{.data.password}')" || return 1
  [[ -n "$b64" ]] || return 0
  printf '%s' "$b64" | base64 -d
}

# render <role> <password>: the Secret as YAML on stdout. The label makes CloudNativePG apply a
# password change at once instead of at its next resync.
render() {
  printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: %s\n  namespace: %s\n' \
    "$(secret_name "$1")" "$NAMESPACE"
  printf '  labels:\n    cnpg.io/reload: "true"\ntype: kubernetes.io/basic-auth\n'
  printf 'stringData:\n  username: %s\n  password: "%s"\n' "$1" "$2"
}

cmd_init() {
  local role file pw source tmp
  mkdir -p "$SECRETS_DIR"
  for role in "${ROLES[@]}"; do
    file="$(secret_file "$role")"
    if [[ -e "$file" ]]; then
      echo "$role: $file exists, kept"
      continue
    fi
    pw="$(live_password "$role")" || {
      echo "$role: cannot read the live Secret (is kubectl pointing at the cluster?)" >&2
      exit 1
    }
    source="live Secret"
    if [[ -z "$pw" ]]; then
      pw="$(new_password)"
      source="new random password"
    fi
    # Written into the YAML between double quotes: anything but these characters would need
    # escaping, and the runbook only ever made hex passwords.
    if [[ ! "$pw" =~ ^[A-Za-z0-9._~-]+$ ]]; then
      echo "$role: the live password has characters this script does not quote; rotate it instead" >&2
      exit 1
    fi
    tmp="$file.tmp"
    # --filename-override: stdin has no name, and sops picks the .sops.yaml rule by file path.
    if ! render "$role" "$pw" | sops encrypt --filename-override "$file" >"$tmp"; then
      rm -f "$tmp"
      echo "$role: sops encrypt failed" >&2
      exit 1
    fi
    mv "$tmp" "$file"
    echo "$role: $file written ($source)"
  done
  pw=""
}

cmd_rotate() {
  local role="${1:-}" file pw
  [[ -n "$role" ]] || usage
  known_role "$role" || { echo "unknown role: $role" >&2; usage; }
  # CloudNativePG reconciles the passwords of managed roles from their Secrets; its docs do not
  # say it does so for the initdb owner, so a new migrator password could leave the role on the
  # old one. See the runbook for the manual way.
  if [[ "$role" == migrator ]]; then
    echo "migrator is the database owner from initdb, not a managed role: rotate it by hand (docs/runbooks/ops-local.md)" >&2
    exit 1
  fi
  file="$(secret_file "$role")"
  [[ -e "$file" ]] || { echo "$file does not exist: run init first" >&2; exit 1; }
  pw="$(new_password)"
  # sops set takes a JSON value; --value-stdin keeps it out of argv.
  printf '"%s"' "$pw" | sops set --value-stdin "$file" '["stringData"]["password"]'
  pw=""
  echo "$role: new password in $file. Next: make k8s-secrets, then restart the pods of $role."
}

cmd_apply() {
  local f n=0
  for f in "$SECRETS_DIR"/*.sops.yaml; do
    [[ -e "$f" ]] || continue
    # Server-side apply: client-side apply would copy the whole object, decrypted password
    # included, into the last-applied-configuration annotation.
    sops decrypt "$f" | kubectl apply --server-side --field-manager=sops-secrets -f -
    n=$((n + 1))
  done
  [[ "$n" -gt 0 ]] || { echo "no $SECRETS_DIR/*.sops.yaml: run init first" >&2; exit 1; }
}

case "${1:-}" in
  init) cmd_init ;;
  rotate) cmd_rotate "${2:-}" ;;
  apply) cmd_apply ;;
  *) usage ;;
esac
