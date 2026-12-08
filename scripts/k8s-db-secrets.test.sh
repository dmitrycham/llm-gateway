#!/usr/bin/env bash
# Tests for scripts/k8s-db-secrets.sh without a cluster, sops or an age key. The script cds to
# its own parent directory, so each case runs a copy at <case>/scripts/k8s-db-secrets.sh and
# the script writes to <case>/deploy/k8s/secrets.
#
# sops, kubectl and openssl are stubs; base64 is the real one behind a wrapper that only logs
# its arguments. Each stub logs its argv to $STUB_DIR/calls, so a test can check that no
# password ever reaches argv. PATH is the stubs plus /usr/bin:/bin only, so a real sops or
# kubectl (often in /usr/local/bin or /opt/homebrew/bin) can never run; on macOS that also runs
# the script under /bin/bash 3.2, as it runs there.
#
# - openssl: prints $STUB_PW (STUB_OPENSSL=bad: a value that is not 48 hex digits).
# - kubectl config current-context prints fake-context (STUB_CONTEXT=fail: exit 1).
# - kubectl get namespace prints namespace/<ns> (STUB_NS=missing: NotFound, exit 1).
# - kubectl get clusters.postgresql.cnpg.io (mode in STUB_CNPG): absent (default) prints
#   nothing, exists prints the Cluster's name, fail exits 1.
# - kubectl get secret (mode in STUB_KUBECTL): none prints nothing (no Secret), live prints the
#   base64 of fake-live-<secret name> for every role, live-some only for migrator and
#   gateway-service, quote a password with a double quote, fail exits 1.
# - kubectl apply saves its stdin to $STUB_DIR/apply.<n>; kubectl diff saves it to
#   $STUB_DIR/diff.<n> and exits with the n-th word of STUB_DIFF (0 when there is none),
#   printing a fake diff on exit 1.
# - sops encrypt saves its stdin to $STUB_DIR/encrypt.<basename of --filename-override> and
#   prints a fake ciphertext (STUB_SOPS=fail-encrypt: exit 1). sops set saves its stdin to
#   $STUB_DIR/set.stdin. sops decrypt <file> prints a fake Secret named after the file,
#   password included (STUB_SOPS=fail-decrypt: exit 1).
# All values are fakes.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/k8s-db-secrets.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/k8s-db-secrets-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT

REAL_BASE64="$(command -v base64)"
export REAL_BASE64
# Nothing may come from the caller's environment.
unset NAMESPACE CLUSTER SOPS_AGE_KEY_FILE SOPS_AGE_KEY STUB_KUBECTL STUB_SOPS STUB_OPENSSL STUB_DIR \
  STUB_CONTEXT STUB_NS STUB_CNPG STUB_DIFF
# The fake password openssl "generates", and the decrypted one sops "returns" on apply.
STUB_PW="0123456789abcdef0123456789abcdef0123456789abcdef"
DECRYPTED_PW="fake-decrypted-password-0000"
export STUB_PW DECRYPTED_PW
ROLES=(migrator app_service ai_service ai_worker gateway_service)
S="deploy/k8s/secrets"

secret_name() { printf 'llm-gateway-db-%s' "$(printf '%s' "$1" | tr _ -)"; }
secret_file() { printf '%s/%s.sops.yaml' "$S" "$(secret_name "$1")"; }
live_pw() { printf 'fake-live-%s' "$(secret_name "$1")"; }

mkdir -p "$work/bin"

cat >"$work/bin/openssl" <<'SH'
#!/bin/sh
echo "openssl $*" >>"$STUB_DIR/calls"
[ "$*" = "rand -hex 24" ] || { echo "stub openssl: unexpected arguments: $*" >&2; exit 3; }
case "${STUB_OPENSSL:-ok}" in
  ok) printf '%s\n' "$STUB_PW" ;;
  bad) printf 'not-hex-fake\n' ;;
esac
SH

cat >"$work/bin/base64" <<'SH'
#!/bin/sh
echo "base64 $*" >>"$STUB_DIR/calls"
exec "$REAL_BASE64" "$@"
SH

cat >"$work/bin/kubectl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
echo "kubectl $*" >>"$STUB_DIR/calls"
# next_n <prefix>: the first free $STUB_DIR/<prefix>.<n>.
next_n() {
  local n=1
  while [[ -e "$STUB_DIR/$1.$n" ]]; do n=$((n + 1)); done
  echo "$n"
}
case "$*" in
  "config current-context")
    case "${STUB_CONTEXT:-ok}" in
      ok) echo fake-context ;;
      fail) echo 'error: current-context is not set (fake)' >&2; exit 1 ;;
    esac
    exit 0 ;;
  "get namespace "*" -o name")
    case "${STUB_NS:-ok}" in
      ok) echo "namespace/$3" ;;
      missing) echo "Error from server (NotFound): namespaces \"$3\" not found (fake)" >&2; exit 1 ;;
    esac
    exit 0 ;;
  *" get clusters.postgresql.cnpg.io "*)
    # -n <namespace> get clusters.postgresql.cnpg.io <name> --ignore-not-found -o name
    case "${STUB_CNPG:-absent}" in
      absent) ;;
      exists) echo "cluster.postgresql.cnpg.io/$5" ;;
      fail) echo 'error: the server has no resource type clusters (fake)' >&2; exit 1 ;;
    esac
    exit 0 ;;
  *" get secret "*)
    # -n <namespace> get secret <name> ...
    name="${5:-}"
    pw="fake-live-$name"
    case "${STUB_KUBECTL:-none}" in
      none) exit 0 ;;
      fail) echo 'error: the server could not be reached (fake)' >&2; exit 1 ;;
      live) ;;
      live-some)
        case "$name" in
          *-migrator | *-gateway-service) ;;
          *) exit 0 ;;
        esac ;;
      quote) pw='fake"quoted' ;;
    esac
    printf '%s' "$pw" | "$REAL_BASE64" | tr -d '\n'
    exit 0 ;;
  "apply --server-side --field-manager=sops-secrets -f -")
    cat >"$STUB_DIR/apply.$(next_n apply)"
    exit 0 ;;
  "diff --server-side --field-manager=sops-secrets -f -")
    n="$(next_n diff)"
    cat >"$STUB_DIR/diff.$n"
    read -r -a codes <<<"${STUB_DIFF:-}"
    code="${codes[$((n - 1))]:-0}"
    [[ "$code" != 1 ]] || echo "fake diff output $n: password *** (before) *** (after)"
    exit "$code" ;;
esac
echo "stub kubectl: unexpected call: $*" >&2
exit 3
SH

cat >"$work/bin/sops" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
echo "sops $*" >>"$STUB_DIR/calls"
case "${1:-}" in
  encrypt)
    [[ "${2:-}" == --filename-override && -n "${3:-}" ]] || { echo "stub sops: want --filename-override" >&2; exit 3; }
    cat >"$STUB_DIR/encrypt.$(basename "$3")"
    [[ "${STUB_SOPS:-ok}" != fail-encrypt ]] || { echo "stub sops: fake encrypt failure" >&2; exit 1; }
    printf 'fake: ciphertext\n'
    exit 0 ;;
  set)
    cat >"$STUB_DIR/set.stdin"
    exit 0 ;;
  decrypt)
    [[ "${STUB_SOPS:-ok}" != fail-decrypt ]] || { echo "stub sops: fake decrypt failure" >&2; exit 1; }
    name="$(basename "$2" .sops.yaml)"
    printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: %s\nstringData:\n  password: "%s"\n' "$name" "$DECRYPTED_PW"
    exit 0 ;;
esac
echo "stub sops: unexpected call: $*" >&2
exit 3
SH

chmod +x "$work/bin/"*

failures=0
out="" rc=0 dir=""
problems=()

# new_case <name>: a fresh tree with a copy of the script; sets dir.
new_case() {
  dir="$work/case-$1"
  mkdir -p "$dir/scripts"
  cp "$script" "$dir/scripts/k8s-db-secrets.sh"
  : >"$dir/calls"
}

# run [env...] -- [args...]: runs the copy in $dir with the stubs; sets out and rc.
run() {
  local envs=()
  while (($#)) && [[ "$1" != -- ]]; do
    envs+=("$1")
    shift
  done
  [[ "${1:-}" == -- ]] && shift
  rc=0
  out="$(env PATH="$work/bin:/usr/bin:/bin" STUB_DIR="$dir" ${envs[@]+"${envs[@]}"} \
    "$dir/scripts/k8s-db-secrets.sh" "$@" </dev/null 2>&1)" || rc=$?
}

check() {
  local what="$1"
  shift
  "$@" || problems+=("$what")
}
has() { [[ "$out" == *"$1"* ]]; }
lacks() { [[ "$out" != *"$1"* ]]; }
called() { grep -qF -- "$1" "$dir/calls"; }
not_called() { ! called "$1"; }
rc_is() { [[ $rc -eq $1 ]]; }
rc_fail() { [[ $rc -ne 0 ]]; }
# No file at all in the secrets directory (no Secret, no leftover .tmp).
no_files() { [[ ! -d "$dir/$S" || -z "$(ls -A "$dir/$S")" ]]; }
# Neither fake password, nor the live ones, nor their base64, in any argv.
no_pw_in_argv() {
  local p role
  for p in "$STUB_PW" "$DECRYPTED_PW" fake-live 'fake"quoted' "$(printf '%s' "$STUB_PW" | base64)"; do
    if called "$p"; then
      echo "password '$p' in argv: $(grep -F -- "$p" "$dir/calls")" >&2
      return 1
    fi
  done
  for role in "${ROLES[@]}"; do
    p="$(printf '%s' "$(live_pw "$role")" | base64 | tr -d '\n')"
    ! called "$p" || return 1
  done
}

# encrypted_fields <role>: the YAML sops encrypt got for the role, as
# "kind|type|name|namespace|cnpg.io/reload|username|password".
encrypted_fields() {
  local f
  f="$dir/encrypt.$(basename "$(secret_file "$1")")"
  [[ -f "$f" ]] || { echo "no encrypt input for $1"; return 0; }
  ruby -ryaml -e '
    d = YAML.safe_load(STDIN.read)
    m = d["metadata"] || {}
    puts [d["kind"], d["type"], m["name"], m["namespace"], (m["labels"] || {})["cnpg.io/reload"],
          d.dig("stringData", "username"), d.dig("stringData", "password")].map(&:to_s).join("|")
  ' <"$f"
}

# encrypted_as <role> <namespace> <password>: sops encrypt got the role's Secret with that
# namespace and password, for that file.
encrypted_as() {
  local got want
  got="$(encrypted_fields "$1")"
  want="Secret|kubernetes.io/basic-auth|$(secret_name "$1")|$2|true|$1|$3"
  if [[ "$got" != "$want" ]]; then
    echo "$1: sops encrypt got '$got', want '$want'" >&2
    return 1
  fi
  called "sops encrypt --filename-override $(secret_file "$1")"
}

# piped_exactly <apply|diff> <role>: one kubectl apply (or diff) got exactly what sops decrypt
# printed for the role on stdin.
piped_exactly() {
  local f
  printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: %s\nstringData:\n  password: "%s"\n' \
    "$(secret_name "$2")" "$DECRYPTED_PW" >"$dir/want.$1"
  for f in "$dir/$1".*; do
    [[ "$f" != "$dir/want.$1" && -e "$f" ]] && cmp -s "$dir/want.$1" "$f" && return 0
  done
  return 1
}

# The first kubectl calls of init, in this order, before any Secret is read.
INIT_LOOKUPS="kubectl config current-context
kubectl get namespace llm-gateway -o name
kubectl -n llm-gateway get clusters.postgresql.cnpg.io llm-gateway-db --ignore-not-found -o name"
calls_start_with() { [[ "$(head -n "$(printf '%s\n' "$1" | wc -l)" "$dir/calls")" == "$1" ]]; }
# only_files <role...>: the secrets directory holds exactly these roles' files (no .tmp).
only_files() {
  local f got="" want="" r
  for f in "$dir/$S"/* "$dir/$S"/.[!.]*; do
    [[ -e "$f" ]] && got="$got $(basename "$f")"
  done
  for r in "$@"; do want="$want $(basename "$(secret_file "$r")")"; done
  [[ "$got" == "$want" ]] || { echo "files:$got, want:$want" >&2; return 1; }
}

# written <role>: the role's file holds what sops encrypt printed.
written() { [[ "$(cat "$dir/$(secret_file "$1")" 2>/dev/null)" == "fake: ciphertext" ]]; }

finish() { # name
  if ((${#problems[@]} > 0)); then
    echo "FAIL  $1: $(IFS=';'; echo "${problems[*]}") (exit $rc)"
    while IFS= read -r line; do printf '      %s\n' "$line"; done <<<"$out"
    failures=$((failures + 1))
  else
    echo "ok    $1"
  fi
  problems=()
}

# 1. init with no live Secrets: five files with new random passwords.
new_case init-new
run STUB_KUBECTL=none -- init
check "want exit 0" rc_is 0
for role in "${ROLES[@]}"; do
  check "$role: not encrypted as wanted" encrypted_as "$role" llm-gateway "$STUB_PW"
  check "$role: file not written" written "$role"
  check "$role: output lacks the new-password line" has "$role: $(secret_file "$role") written (new random password)"
  check "$role: kubectl not asked with --ignore-not-found" \
    called "kubectl -n llm-gateway get secret $(secret_name "$role") --ignore-not-found -o jsonpath={.data.password}"
done
# Exactly the five files: no other name, no leftover .tmp.
files_are_the_five() {
  local f got=""
  for f in "$dir/$S"/* "$dir/$S"/.[!.]*; do
    [[ -e "$f" ]] && got="$got $(basename "$f")"
  done
  [[ "$got" == " llm-gateway-db-ai-service.sops.yaml llm-gateway-db-ai-worker.sops.yaml llm-gateway-db-app-service.sops.yaml llm-gateway-db-gateway-service.sops.yaml llm-gateway-db-migrator.sops.yaml" ]]
}
check "files other than the five" files_are_the_five
check "context, namespace and Cluster not looked up first" calls_start_with "$INIT_LOOKUPS"
check "output lacks the context line" has "kube context: fake-context, namespace: llm-gateway"
check "password in argv" no_pw_in_argv
finish "init without live Secrets or Cluster writes five files with new passwords"

# Added: NAMESPACE reaches both kubectl and the Secret.
new_case init-namespace
run STUB_KUBECTL=none NAMESPACE=fake-ns CLUSTER=fake-cluster -- init
check "want exit 0" rc_is 0
check "gateway_service: not encrypted in fake-ns" encrypted_as gateway_service fake-ns "$STUB_PW"
check "kubectl not asked in fake-ns" called "kubectl -n fake-ns get secret llm-gateway-db-gateway-service "
check "namespace fake-ns not looked up" called "kubectl get namespace fake-ns -o name"
check "Cluster fake-cluster not looked up in fake-ns" \
  called "kubectl -n fake-ns get clusters.postgresql.cnpg.io fake-cluster --ignore-not-found -o name"
check "kubectl asked in the default namespace" not_called "kubectl -n llm-gateway "
check "default namespace looked up" not_called "get namespace llm-gateway "
check "default Cluster looked up" not_called "clusters.postgresql.cnpg.io llm-gateway-db "
check "output lacks the context line" has "kube context: fake-context, namespace: fake-ns"
finish "init with NAMESPACE and CLUSTER"

# 2. init with live Secrets: their passwords are kept (the Cluster exists, as it would).
new_case init-live
run STUB_KUBECTL=live STUB_CNPG=exists -- init
check "want exit 0" rc_is 0
for role in "${ROLES[@]}"; do
  check "$role: not encrypted with the live password" encrypted_as "$role" llm-gateway "$(live_pw "$role")"
  check "$role: output lacks the live-Secret line" has "$role: $(secret_file "$role") written (live Secret)"
  check "$role: kubectl not asked with --ignore-not-found" \
    called "kubectl -n llm-gateway get secret $(secret_name "$role") --ignore-not-found -o jsonpath={.data.password}"
done
check "openssl called with live Secrets" not_called "openssl "
check "password in argv" no_pw_in_argv
finish "init with live Secrets and the Cluster keeps their passwords"

# Added: some roles live, some not; each gets its own source.
new_case init-live-some
run STUB_KUBECTL=live-some -- init
check "want exit 0" rc_is 0
check "migrator: not the live password" encrypted_as migrator llm-gateway "$(live_pw migrator)"
check "gateway_service: not the live password" encrypted_as gateway_service llm-gateway "$(live_pw gateway_service)"
check "app_service: not a new password" encrypted_as app_service llm-gateway "$STUB_PW"
check "ai_worker: not a new password" encrypted_as ai_worker llm-gateway "$STUB_PW"
check "output lacks app_service new password" has "app_service: $(secret_file app_service) written (new random password)"
check "output lacks migrator live Secret" has "migrator: $(secret_file migrator) written (live Secret)"
check "password in argv" no_pw_in_argv
finish "init with some live Secrets and no Cluster"

# The Cluster exists but a role has no Secret: a new password would not match the role. Roles
# go in ROLES order, so migrator (live) is written first, then init stops at app_service.
new_case init-cluster-missing-secret
run STUB_KUBECTL=live-some STUB_CNPG=exists -- init
check "want exit 1" rc_is 1
check "output lacks the missing-Secret error" \
  has "app_service: the database cluster llm-gateway-db exists but has no Secret llm-gateway-db-app-service"
check "migrator: not written from its live Secret" encrypted_as migrator llm-gateway "$(live_pw migrator)"
check "migrator: file not written" written migrator
check "files other than migrator's" only_files migrator
check "app_service: sops called" not_called "--filename-override $(secret_file app_service)"
check "openssl called" not_called "openssl "
check "roles after app_service looked up" not_called "get secret llm-gateway-db-ai-service "
check "password in argv" no_pw_in_argv
finish "init stops at the first role without a Secret while the Cluster exists"

new_case init-cluster-no-secrets
run STUB_KUBECTL=none STUB_CNPG=exists CLUSTER=fake-cluster -- init
check "want exit 1" rc_is 1
check "output lacks the missing-Secret error" \
  has "migrator: the database cluster fake-cluster exists but has no Secret llm-gateway-db-migrator"
check "a file was written" no_files
check "sops called" not_called "sops "
check "openssl called" not_called "openssl "
finish "init with the Cluster and no Secrets writes nothing"

# Added: roles whose file exists need no live Secret.
new_case init-cluster-existing-files
mkdir -p "$dir/$S"
for role in app_service ai_service ai_worker; do
  echo "fake: existing" >"$dir/$(secret_file "$role")"
done
run STUB_KUBECTL=live-some STUB_CNPG=exists -- init
check "want exit 0" rc_is 0
check "migrator: not the live password" encrypted_as migrator llm-gateway "$(live_pw migrator)"
check "gateway_service: not the live password" encrypted_as gateway_service llm-gateway "$(live_pw gateway_service)"
check "output has the missing-Secret error" lacks "has no Secret"
check "openssl called" not_called "openssl "
finish "init with the Cluster: existing files cover roles without a Secret"

# The context, namespace and Cluster lookups stop init before anything is read or written.
for c in "context STUB_CONTEXT=fail|kubectl has no current context" \
  "namespace STUB_NS=missing|namespace llm-gateway not found in this context" \
  "cluster STUB_CNPG=fail|cannot look up the CNPG Cluster llm-gateway-db"; do
  what="${c%% *}" rest="${c#* }"
  new_case "init-$what-fails"
  run STUB_KUBECTL=live "${rest%%|*}" -- init
  check "want exit 1" rc_is 1
  check "output lacks '${rest#*|}'" has "${rest#*|}"
  check "a file was written" no_files
  check "sops called" not_called "sops "
  check "openssl called" not_called "openssl "
  check "a Secret was read" not_called "get secret "
  [[ "$what" != context ]] || check "kubectl called after the context" [ "$(wc -l <"$dir/calls" | tr -d ' ')" -eq 1 ]
  [[ "$what" != namespace ]] || check "Cluster looked up" not_called "clusters.postgresql.cnpg.io"
  finish "init stops when the $what lookup fails"
done

# 3. init keeps existing files and does not ask sops or the cluster about them.
new_case init-existing
mkdir -p "$dir/$S"
for role in migrator ai_worker; do
  echo "fake: existing" >"$dir/$(secret_file "$role")"
done
run STUB_KUBECTL=none -- init
check "want exit 0" rc_is 0
for role in migrator ai_worker; do
  check "$role: output lacks 'exists, kept'" has "$role: $(secret_file "$role") exists, kept"
  check "$role: file changed" [ "$(cat "$dir/$(secret_file "$role")")" = "fake: existing" ]
  check "$role: sops called" not_called "--filename-override $(secret_file "$role")"
  check "$role: kubectl called" not_called "get secret $(secret_name "$role") "
done
for role in app_service ai_service gateway_service; do
  check "$role: not written" written "$role"
done
finish "init keeps existing files"

# 4. init when the cluster cannot be read: stop before writing anything.
new_case init-kubectl-fails
run STUB_KUBECTL=fail -- init
check "want a failing exit" rc_fail
check "output lacks 'cannot read the live Secret'" has "cannot read the live Secret"
check "a file was written" no_files
check "sops called" not_called "sops "
check "openssl called (a new password for a running cluster)" not_called "openssl "
finish "init stops when kubectl fails"

# 5. init when sops encrypt fails: no file and no .tmp.
new_case init-sops-fails
run STUB_KUBECTL=none STUB_SOPS=fail-encrypt -- init
check "want a failing exit" rc_fail
check "output lacks 'sops encrypt failed'" has "sops encrypt failed"
check "a file was left" no_files
check "password in argv" no_pw_in_argv
finish "init stops when sops encrypt fails"

# 6. init refuses a live password it cannot quote.
new_case init-live-quote
run STUB_KUBECTL=quote -- init
check "want a failing exit" rc_fail
check "output lacks the quoting error" has "characters this script does not quote"
check "a file was written" no_files
check "sops called" not_called "sops "
check "password in argv" no_pw_in_argv
finish "init refuses a live password with a quote"

# 7. openssl gives something that is not 48 hex digits.
new_case init-bad-openssl
run STUB_KUBECTL=none STUB_OPENSSL=bad -- init
check "want a failing exit" rc_fail
check "output lacks the openssl error" has "openssl rand gave no 48 hex digits"
check "a file was written" no_files
check "sops called" not_called "sops "
finish "init fails on a bad random password"

# 8-9. rotate, the initdb owner migrator included: the new password goes to sops set on
#      stdin, as a JSON string.
for role in gateway_service migrator; do
  new_case "rotate-$role"
  mkdir -p "$dir/$S"
  echo "fake: existing" >"$dir/$(secret_file "$role")"
  run -- rotate "$role"
  check "want exit 0" rc_is 0
  check "sops set not called as wanted" \
    called "sops set --value-stdin $(secret_file "$role") [\"stringData\"][\"password\"]"
  check "sops called more than once" [ "$(grep -c '^sops ' "$dir/calls")" -eq 1 ]
  printf '"%s"' "$STUB_PW" >"$dir/want.stdin"
  check "sops set stdin is not exactly the JSON string" cmp -s "$dir/want.stdin" "$dir/set.stdin"
  check "output lacks the next steps" has "$role: new password in $(secret_file "$role")"
  check "kubectl called" not_called "kubectl "
  check "password in argv" no_pw_in_argv
  finish "rotate $role"
done

# 10. rotate with an unknown role or none: usage.
for c in "unknown fake_role" "none"; do
  new_case "rotate-${c%% *}"
  if [[ "$c" == none ]]; then run -- rotate; else run -- rotate "${c#* }"; fi
  check "want exit 2" rc_is 2
  check "output lacks the usage" has "usage: "
  check "output lacks the roles" has "roles: migrator app_service ai_service ai_worker gateway_service"
  [[ "$c" == none ]] || check "output lacks 'unknown role'" has "unknown role: fake_role"
  check "sops called" not_called "sops "
  finish "rotate: ${c%% *} role"
done

# 11. rotate before init.
new_case rotate-no-file
run -- rotate app_service
check "want a failing exit" rc_fail
check "output lacks 'run init first'" has "run init first"
check "sops called" not_called "sops "
check "openssl called" not_called "openssl "
finish "rotate without the file"

# diff_case <name>: a case with files for app_service and gateway_service (in that glob order)
# and a leftover .tmp that must be ignored.
diff_case() {
  new_case "$1"
  mkdir -p "$dir/$S"
  for role in app_service gateway_service; do
    echo "fake: encrypted" >"$dir/$(secret_file "$role")"
  done
  echo "fake: leftover" >"$dir/$(secret_file ai_worker).tmp"
}
F1="$(secret_file app_service)"
F2="$(secret_file gateway_service)"

# 12. diff: each file decrypted, then piped into a server-side kubectl diff.
diff_case diff-no-change
run STUB_DIFF="0 0" -- diff
check "want exit 0" rc_is 0
check "output lacks the context line" has "kube context: fake-context, namespace: llm-gateway"
check "context not shown first" calls_start_with "kubectl config current-context"
for role in app_service gateway_service; do
  check "$role: not decrypted" called "sops decrypt $(secret_file "$role")"
  check "$role: decrypted YAML not on kubectl diff stdin" piped_exactly diff "$role"
  check "$role: output lacks 'no change'" has "$(secret_file "$role"): no change"
done
check "kubectl diff calls" [ "$(grep -c '^kubectl diff --server-side --field-manager=sops-secrets -f -$' "$dir/calls")" -eq 2 ]
check "leftover .tmp decrypted" not_called ".tmp"
check "applied" not_called "kubectl apply"
check "password in argv" no_pw_in_argv
finish "diff without changes"

diff_case diff-changes
run STUB_DIFF="1 0" -- diff
check "want exit 1" rc_is 1
check "output lacks kubectl's diff" has "fake diff output 1"
check "output lacks 'changes above' for the first file" has "$F1: changes above"
check "second file not diffed after a change" has "$F2: no change"
check "decrypted YAML not on kubectl diff stdin" piped_exactly diff gateway_service
check "password in argv" no_pw_in_argv
finish "diff with changes exits 1 after every file"

# Added: a change in the last file too.
diff_case diff-changes-last
run STUB_DIFF="0 1" -- diff
check "want exit 1" rc_is 1
check "output lacks 'no change' for the first file" has "$F1: no change"
check "output lacks 'changes above' for the last file" has "$F2: changes above"
finish "diff with a change in the last file"

diff_case diff-kubectl-fails
run STUB_DIFF="2 0" -- diff
check "want exit 1" rc_is 1
check "output lacks 'kubectl diff failed'" has "$F1: kubectl diff failed"
check "went on after the failure" not_called "sops decrypt $F2"
check "output says no change" lacks "no change"
finish "diff stops when kubectl diff fails"

diff_case diff-decrypt-fails
run STUB_SOPS=fail-decrypt -- diff
check "want exit 1" rc_is 1
check "output lacks 'sops decrypt failed'" has "$F1: sops decrypt failed"
check "kubectl diff called" not_called "kubectl diff"
check "went on after the failure" not_called "sops decrypt $F2"
finish "diff stops when sops decrypt fails"

new_case diff-none
run -- diff
check "want exit 1" rc_is 1
check "output lacks 'run init first'" has "run init first"
check "kubectl diff called" not_called "kubectl diff"
finish "diff without files"

# The context check runs before diff and apply touch a file.
for cmd in diff apply; do
  diff_case "$cmd-context-fails"
  run STUB_CONTEXT=fail -- "$cmd"
  check "want exit 1" rc_is 1
  check "output lacks 'kubectl has no current context'" has "kubectl has no current context"
  check "sops called" not_called "sops "
  check "kubectl called after the context" [ "$(wc -l <"$dir/calls" | tr -d ' ')" -eq 1 ]
  finish "$cmd stops without a kube context"
done

# 13. apply: each file decrypted and piped into a server-side kubectl apply.
new_case apply
mkdir -p "$dir/$S"
for role in app_service gateway_service; do
  echo "fake: encrypted" >"$dir/$(secret_file "$role")"
done
# Not applied: not a .sops.yaml file.
echo "fake: leftover" >"$dir/$(secret_file ai_worker).tmp"
run -- apply
check "want exit 0" rc_is 0
check "output lacks the context line" has "kube context: fake-context, namespace: llm-gateway"
check "context not shown first" calls_start_with "kubectl config current-context"
for role in app_service gateway_service; do
  check "$role: not decrypted" called "sops decrypt $(secret_file "$role")"
done
check "leftover .tmp decrypted" not_called ".tmp"
check "kubectl apply calls" \
  [ "$(grep -c '^kubectl apply --server-side --field-manager=sops-secrets -f -$' "$dir/calls")" -eq 2 ]
check "other kubectl calls" [ "$(grep -c '^kubectl ' "$dir/calls")" -eq 3 ]
for role in app_service gateway_service; do
  check "$role: decrypted YAML not on kubectl stdin" piped_exactly apply "$role"
done
check "password in argv" no_pw_in_argv
finish "apply pipes each decrypted file into kubectl apply"

new_case apply-none
run -- apply
check "want a failing exit" rc_fail
check "output lacks 'run init first'" has "run init first"
check "kubectl apply called" not_called "kubectl apply"
finish "apply without files"

new_case apply-decrypt-fails
mkdir -p "$dir/$S"
echo "fake: encrypted" >"$dir/$(secret_file app_service)"
run STUB_SOPS=fail-decrypt -- apply
check "want a failing exit" rc_fail
check "output lacks the sops error" has "fake decrypt failure"
finish "apply fails when sops decrypt fails"

# 14. No command or an unknown one: usage, which lists every command.
for c in "" "fake-command"; do
  new_case "usage-${c:-none}"
  if [[ -z "$c" ]]; then run --; else run -- "$c"; fi
  check "want exit 2" rc_is 2
  check "output lacks the usage" has "usage: "
  check "usage lacks the commands" has "init | rotate <role> | diff | apply"
  check "a tool was called" [ ! -s "$dir/calls" ]
  finish "usage: ${c:-no command}"
done

if ((failures > 0)); then
  echo "$failures failed"
  exit 1
fi
echo "all passed"
