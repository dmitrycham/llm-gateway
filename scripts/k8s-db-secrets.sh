#!/usr/bin/env bash
# The database role Secrets of the k3s environment, kept in git as SOPS files (ADR-018):
# deploy/k8s/secrets/llm-gateway-db-<role with - for _>.sops.yaml, one kubernetes.io/basic-auth
# Secret each, encrypted with the age key in .sops.yaml.
#
#   init          writes the file of every role that has none. The password is taken from the
#                 live Secret when the cluster has one (so a running cluster keeps working),
#                 otherwise it is random (openssl rand -hex 24: hex needs no escaping in a URL).
#                 Refuses a random one while the database cluster exists (see guard_cluster).
#   rotate <role> gives one role a new random password in its file. Then `apply` and restart
#                 the pods that use it (they read the password at start).
#   diff          shows what `apply` would change (kubectl diff masks Secret values; a changed
#                 password shows as *** before/after). Run it before the first apply.
#   apply         decrypts every file and applies it with kubectl.
#
# A password never reaches disk or argv in plain text: it lives in a shell variable and goes
# through pipes (printf is a builtin). No here-documents: bash 3.2 (macOS) writes them to a
# temporary file. Needs sops >= 3.12 (age post-quantum keys) and, for decrypting, the age
# identity (SOPS_AGE_KEY_FILE or sops's default path); `init` and `apply` need kubectl pointing
# at the cluster. Env: NAMESPACE (llm-gateway), CLUSTER (llm-gateway-db).
set -euo pipefail

cd "$(dirname "$0")/.."
NAMESPACE="${NAMESPACE:-llm-gateway}"
CLUSTER="${CLUSTER:-llm-gateway-db}"
SECRETS_DIR="deploy/k8s/secrets"
# The same five roles as deploy/k8s/postgres/cluster.yaml: migrator owns the database (initdb),
# the other four are managed roles.
ROLES=(migrator app_service ai_service ai_worker gateway_service)

usage() {
  echo "usage: $0 init | rotate <role> | diff | apply" >&2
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

# show_context: which cluster kubectl talks to, so a wrong context is visible before anything
# is read or written.
show_context() {
  local ctx
  ctx="$(kubectl config current-context)" || { echo "kubectl has no current context" >&2; exit 1; }
  echo "kube context: $ctx, namespace: $NAMESPACE"
}

# guard_cluster: init must not invent passwords for a live database. A reachable but wrong
# context (another cluster, no such namespace) answers "no Secret" just like a fresh setup, and
# the random passwords would later overwrite the real Secrets on apply. So the namespace must
# exist (the runbook creates it, after the CNPG operator, before init), and while the CNPG
# Cluster exists, a missing Secret is an error rather than a reason to make a new password.
# Prints "yes" when the Cluster exists.
guard_cluster() {
  kubectl get namespace "$NAMESPACE" -o name >/dev/null || {
    echo "namespace $NAMESPACE not found in this context: create it (runbook step 4) or fix KUBECONFIG" >&2
    return 1
  }
  local found
  found="$(kubectl -n "$NAMESPACE" get clusters.postgresql.cnpg.io "$CLUSTER" --ignore-not-found -o name)" || {
    echo "cannot look up the CNPG Cluster $CLUSTER (is the CNPG operator installed?)" >&2
    return 1
  }
  [[ -n "$found" ]] && echo yes
  return 0
}

cmd_init() {
  local role file pw source tmp cluster_exists
  show_context
  # Explicit exit: a failure inside $(...) does not trigger set -e here.
  cluster_exists="$(guard_cluster)" || exit 1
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
    if [[ -z "$pw" && "$cluster_exists" == yes ]]; then
      echo "$role: the database cluster $CLUSTER exists but has no Secret $(secret_name "$role"): a new password would not match the role. Restore the Secret, or check the context." >&2
      exit 1
    fi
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
  # Every role, migrator included: CloudNativePG reloads the password of a labelled Secret for
  # managed roles and for the initdb owner alike (CNPG 1.30 docs, declarative role management
  # and the External Secrets example).
  file="$(secret_file "$role")"
  [[ -e "$file" ]] || { echo "$file does not exist: run init first" >&2; exit 1; }
  pw="$(new_password)"
  # sops set takes a JSON value; --value-stdin keeps it out of argv.
  printf '"%s"' "$pw" | sops set --value-stdin "$file" '["stringData"]["password"]'
  pw=""
  echo "$role: new password in $file. Next: make k8s-secrets, then restart the pods of $role."
}

cmd_diff() {
  local f n=0 rc plain changed=0
  show_context
  for f in "$SECRETS_DIR"/*.sops.yaml; do
    [[ -e "$f" ]] || continue
    # Decrypted into a variable (memory only) so a sops failure is told apart from kubectl
    # diff's exit 1, which means "differences found".
    plain="$(sops decrypt "$f")" || { echo "$f: sops decrypt failed" >&2; exit 1; }
    rc=0
    printf '%s\n' "$plain" | kubectl diff --server-side --field-manager=sops-secrets -f - || rc=$?
    plain=""
    case "$rc" in
      0) echo "$f: no change" ;;
      1) echo "$f: changes above"; changed=1 ;;
      *) echo "$f: kubectl diff failed" >&2; exit 1 ;;
    esac
    n=$((n + 1))
  done
  [[ "$n" -gt 0 ]] || { echo "no $SECRETS_DIR/*.sops.yaml: run init first" >&2; exit 1; }
  return "$changed"
}

cmd_apply() {
  local f n=0
  show_context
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
  diff) cmd_diff ;;
  apply) cmd_apply ;;
  *) usage ;;
esac
