#!/usr/bin/env bash
# Tests for scripts/check-sops.rb. Each case builds a fixture tree (deploy/k8s/...) in a temp
# directory and passes it as ROOT; nothing is written to the repository. Every value below is
# a fake: the ENC[...] strings only have the shape sops writes, nothing is really encrypted.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/check-sops.rb"
repo="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/check-sops-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT

failures=0
out="" rc=0 root=""
problems=()

# The shape of a sops value; base64 with + / = as in real output.
enc() { printf 'ENC[AES256_GCM,data:%s,iv:ZmFrZS1pdi1mYWtlLWl2+/=,tag:ZmFrZS10YWc=,type:%s]' "$1" "${2:-str}"; }
ENC_USER="$(enc ZmFrZS11c2Vy)"
ENC_PASS="$(enc ZmFrZS1wYXNz)"
ENC_MAC="$(enc ZmFrZS1tYWMtZmFrZS1tYWM=)"
AGE_RECIPIENT="age1fakefakefakefakefakefakefakefakefakefakefakefakefakefake"

# The sops metadata block, as sops writes it (lastmodified a quoted timestamp string).
# sops_meta [recipient-lines] [mac]
sops_meta() {
  local age="${1-    - recipient: $AGE_RECIPIENT
      enc: |
        -----BEGIN AGE ENCRYPTED FILE-----
        ZmFrZS1hZ2UtaGVhZGVyLWZha2U=
        -----END AGE ENCRYPTED FILE-----}" mac="${2-$ENC_MAC}"
  printf 'sops:\n'
  if [[ -n "$age" ]]; then
    printf '  age:\n%s\n' "$age"
  fi
  printf '  encrypted_regex: ^(data|stringData)$\n'
  printf '  lastmodified: "2026-01-01T00:00:00Z"\n'
  printf '  mac: %s\n' "$mac"
  printf '  version: 3.13.3\n'
}

secret_head() { # name
  printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: %s\n  namespace: llm-gateway\n' "$1"
  printf '  labels:\n    cnpg.io/reload: "true"\ntype: kubernetes.io/basic-auth\n'
}

# A well-formed encrypted Secret file.
good_secret() { # name
  secret_head "$1"
  printf 'stringData:\n  username: %s\n  password: %s\n' "$ENC_USER" "$ENC_PASS"
  sops_meta
}

# new_case <name>: a fresh, empty fixture tree in $root.
new_case() {
  root="$work/$1"
  mkdir -p "$root/deploy/k8s/secrets"
}

# put <relative path>: writes stdin to $root/<path>.
put() {
  mkdir -p "$(dirname "$root/$1")"
  cat >"$root/$1"
}

run() { # [root]
  rc=0
  out="$("$script" "$@" 2>&1)" || rc=$?
}

check() {
  local what="$1"
  shift
  "$@" || problems+=("$what")
}
has() { [[ "$out" == *"$1"* ]]; }
lacks() { [[ "$out" != *"$1"* ]]; }
rc_is() { [[ $rc -eq $1 ]]; }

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

# expect_ok <name>: runs on $root and wants exit 0 with the ok line.
expect_ok() {
  run "$root"
  check "want exit 0" rc_is 0
  check "output lacks 'check-sops: ok'" has "check-sops: ok"
  finish "$1"
}

# expect_fail <name> <message...>: runs on $root and wants exit 1 with every message.
expect_fail() {
  local name="$1" m
  shift
  run "$root"
  check "want exit 1" rc_is 1
  check "output has 'check-sops: ok'" lacks "check-sops: ok"
  for m in "$@"; do
    check "output lacks '$m'" has "$m"
  done
  if [[ -n "$extra" ]]; then
    "$extra"
    extra=""
  fi
  finish "$name"
}

# A function that expect_fail runs for more checks on the next case only.
extra=""

S="deploy/k8s/secrets"

# 1. The repository itself, with the default ROOT.
run
check "want exit 0" rc_is 0
check "output lacks 'check-sops: ok'" has "check-sops: ok"
finish "repository passes (default ROOT)"

# Added: the repository passes when named explicitly too.
run "$repo"
check "want exit 0" rc_is 0
check "output lacks 'check-sops: ok'" has "check-sops: ok"
finish "repository passes (explicit ROOT)"

# 2. Well-formed SOPS files pass.
new_case good
good_secret fake-a | put "$S/fake-a.sops.yaml"
good_secret fake-b | put "$S/fake-b.sops.yaml"
expect_ok "well-formed sops files"

# Added: data (nested and in lists) with every leaf encrypted, and an empty data value.
new_case good-nested
{
  secret_head fake-nested
  printf 'data:\n  outer:\n    inner: %s\n  list:\n    - %s\n    - %s\n' "$ENC_USER" "$ENC_PASS" "$(enc ZmFrZQ== int)"
  printf 'stringData:\n  password: %s\n' "$ENC_PASS"
  sops_meta
} | put "$S/fake-nested.sops.yaml"
expect_ok "encrypted nested data and lists"

# Added: an unquoted timestamp (a YAML timestamp, not a string) still loads.
new_case good-unquoted-time
good_secret fake | sed 's/lastmodified: "\(.*\)"/lastmodified: \1/' | put "$S/fake.sops.yaml"
expect_ok "unquoted lastmodified timestamp"

# Added: an empty encrypted value (sops writes data: with no characters for "").
new_case good-empty-value
{
  secret_head fake
  printf 'stringData:\n  username: %s\n  password: %s\n' "$ENC_USER" "ENC[AES256_GCM,data:,iv:ZmFrZQ==,tag:ZmFrZQ==,type:str]"
  sops_meta
} | put "$S/fake.sops.yaml"
expect_ok "encrypted empty value"

# 3. A plaintext stringData value.
new_case plain-stringdata
{
  secret_head fake
  printf 'stringData:\n  username: %s\n  password: fake-plaintext-password\n' "$ENC_USER"
  sops_meta
} | put "$S/fake.sops.yaml"
expect_fail "plaintext stringData value" "$S/fake.sops.yaml: stringData.password is not encrypted"

# 4. A plaintext nested data value.
new_case plain-nested
{
  secret_head fake
  printf 'data:\n  outer:\n    ok: %s\n    inner: ZmFrZS1wbGFpbg==\n' "$ENC_USER"
  sops_meta
} | put "$S/fake.sops.yaml"
expect_fail "plaintext nested data value" "$S/fake.sops.yaml: data.outer.inner is not encrypted"

# Added: a plaintext value in a list, a non-string value and a value that only looks
# half-encrypted (no iv/tag).
new_case plain-list
{
  secret_head fake
  printf 'data:\n  list:\n    - %s\n    - fake-plain\n  number: 42\n  half: ENC[AES256_GCM,data:ZmFrZQ==]\n' "$ENC_USER"
  sops_meta
} | put "$S/fake.sops.yaml"
expect_fail "plaintext list item, number and half-encrypted value" \
  "data.list[1] is not encrypted" "data.number is not encrypted" "data.half is not encrypted"

# Added: one plaintext file among good ones is still caught, and named.
new_case one-bad-of-many
good_secret fake-a | put "$S/fake-a.sops.yaml"
{
  secret_head fake-b
  printf 'stringData:\n  password: fake-plaintext\n'
  sops_meta
} | put "$S/fake-b.sops.yaml"
good_secret fake-c | put "$S/fake-c.sops.yaml"
only_b_named() {
  check "output names fake-a" lacks "fake-a.sops.yaml"
  check "output names fake-c" lacks "fake-c.sops.yaml"
}
extra=only_b_named
expect_fail "one plaintext file among encrypted ones, and only it is named" \
  "$S/fake-b.sops.yaml: stringData.password is not encrypted"

# 5. No sops metadata.
new_case no-meta
{
  secret_head fake
  printf 'stringData:\n  password: %s\n' "$ENC_PASS"
} | put "$S/fake.sops.yaml"
expect_fail "missing sops metadata" "$S/fake.sops.yaml: no sops metadata with an encrypted mac" \
  "$S/fake.sops.yaml: no age recipient"

# 6. Missing or empty age recipients.
new_case no-age
{
  secret_head fake
  printf 'stringData:\n  password: %s\n' "$ENC_PASS"
  sops_meta ""
} | put "$S/fake.sops.yaml"
expect_fail "no age key in sops metadata" "$S/fake.sops.yaml: no age recipient"

new_case empty-age
{
  secret_head fake
  printf 'stringData:\n  password: %s\n' "$ENC_PASS"
  printf 'sops:\n  age: []\n  lastmodified: "2026-01-01T00:00:00Z"\n  mac: %s\n' "$ENC_MAC"
} | put "$S/fake.sops.yaml"
expect_fail "empty age recipient list" "$S/fake.sops.yaml: no age recipient"

# Added: an empty recipient and a recipient that is not an age key.
new_case blank-recipient
{
  secret_head fake
  printf 'stringData:\n  password: %s\n' "$ENC_PASS"
  sops_meta '    - recipient: ""'
} | put "$S/fake.sops.yaml"
expect_fail "empty age recipient" "$S/fake.sops.yaml: no age recipient"

new_case non-age-recipient
{
  secret_head fake
  printf 'stringData:\n  password: %s\n' "$ENC_PASS"
  sops_meta "    - recipient: $AGE_RECIPIENT
    - recipient: ssh-ed25519 AAAAfakefakefake"
} | put "$S/fake.sops.yaml"
expect_fail "one recipient is not an age key" "$S/fake.sops.yaml: no age recipient"

# 7. A MAC that is not encrypted (or missing).
new_case plain-mac
{
  secret_head fake
  printf 'stringData:\n  password: %s\n' "$ENC_PASS"
  sops_meta "    - recipient: $AGE_RECIPIENT" "FAKEPLAINMAC0123456789"
} | put "$S/fake.sops.yaml"
expect_fail "mac not encrypted" "$S/fake.sops.yaml: no sops metadata with an encrypted mac"

# 8. No data or stringData.
new_case no-payload
{
  secret_head fake
  sops_meta
} | put "$S/fake.sops.yaml"
expect_fail "no data or stringData" "$S/fake.sops.yaml: no data or stringData"

# 9. A file in the secrets directory that is not <name>.sops.yaml.
new_case wrong-name
good_secret fake | put "$S/fake.yaml"
echo "fake notes" | put "$S/README.md"
expect_fail "non-sops.yaml files in the secrets directory" \
  "$S/fake.yaml: only <name>.sops.yaml files belong in $S" "$S/README.md: only <name>.sops.yaml files belong"

# Added: a directory, even one named like a SOPS file, does not belong there either.
new_case dir-in-secrets
mkdir -p "$root/$S/nested.sops.yaml"
good_secret fake | put "$S/fake.sops.yaml"
expect_fail "a directory in the secrets directory" "$S/nested.sops.yaml: only <name>.sops.yaml files belong"

# 10. Two YAML documents in one secrets file (the second could be plaintext).
new_case two-docs
{
  good_secret fake-a
  printf -- '---\n'
  good_secret fake-b
} | put "$S/fake.sops.yaml"
expect_fail "two documents in a secrets file" "$S/fake.sops.yaml: one document expected, got 2"

# Added: an empty file holds no document at all.
new_case empty-file
: | put "$S/fake.sops.yaml"
expect_fail "empty secrets file" "$S/fake.sops.yaml: one document expected, got 0"

# Added: a document that is not a mapping.
new_case not-mapping
printf -- '- fake\n- list\n' | put "$S/fake.sops.yaml"
expect_fail "secrets file that is not a mapping" "$S/fake.sops.yaml: not a mapping"

# 11. A Secret anywhere else under deploy/k8s fails, encrypted or not.
new_case secret-elsewhere
good_secret fake-ok | put "$S/fake-ok.sops.yaml"
good_secret fake-enc | put "deploy/k8s/postgres/fake-enc.yaml"
{
  printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: fake-cm\n---\n'
  secret_head fake-plain
  printf 'stringData:\n  password: fake-plaintext\n'
} | put "deploy/k8s/other/nested/fake-plain.yml"
expect_fail "Secrets outside the secrets directory" \
  "deploy/k8s/postgres/fake-enc.yaml: Secret fake-enc outside $S" \
  "deploy/k8s/other/nested/fake-plain.yml: Secret fake-plain outside $S"

# Added: other kinds elsewhere are fine.
new_case other-kinds
good_secret fake | put "$S/fake.sops.yaml"
printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: fake\ndata:\n  key: fake-plain\n' |
  put "deploy/k8s/other/configmap.yaml"
expect_ok "non-Secret manifests elsewhere"

# 12. Invalid YAML, in the secrets directory and elsewhere.
new_case invalid-yaml
printf 'apiVersion: v1\nkind: Secret\nstringData: [unclosed\n' | put "$S/fake.sops.yaml"
printf 'kind: ConfigMap\n  bad: : indent\n' | put "deploy/k8s/other/broken.yaml"
no_backtrace() { check "output has a Ruby backtrace" lacks ".rb:"; }
extra=no_backtrace
expect_fail "invalid YAML is reported per file, not as a crash" \
  "check-sops: $S/fake.sops.yaml: " "check-sops: deploy/k8s/other/broken.yaml: "

# 13. Helm templates are not parsed (Go templates), but a `kind: Secret` line in one fails.
TPL="deploy/k8s/llm-gateway/templates"
# A non-Secret Go template, which is no valid YAML, passes.
go_template() {
  printf '{{- if .Values.fake }}\napiVersion: v1\nkind: ConfigMap\nmetadata:\n'
  printf '  name: {{ include "fake.fullname" . }}\ndata:\n  key: {{ .Values.fake | quote }}\n{{- end }}\n'
}

new_case helm-template-ok
good_secret fake | put "$S/fake.sops.yaml"
go_template | put "$TPL/configmap.yaml"
# Added: a kind that only starts with Secret is not a Secret.
printf 'apiVersion: secrets-store.csi.x-k8s.io/v1\nkind: SecretProviderClass\nmetadata:\n  name: {{ .Release.Name }}\n' |
  put "$TPL/provider.yaml"
expect_ok "non-Secret Go templates pass"

for c in "go|{{- if .Values.fake }}\napiVersion: v1\nkind: Secret\nmetadata:\n  name: {{ .Release.Name }}\nstringData:\n  password: {{ .Values.fake | quote }}\n{{- end }}\n" \
  "plain|apiVersion: v1\nkind: Secret\nmetadata:\n  name: fake\nstringData:\n  password: fake-plaintext\n" \
  "double-quoted|apiVersion: v1\nkind: \"Secret\"\nmetadata:\n  name: fake\n" \
  "single-quoted-commented|apiVersion: v1\nkind: 'Secret'  # fake comment\nmetadata:\n  name: fake\n" \
  "indented-list-item|apiVersion: v1\nkind: List\nitems:\n  - apiVersion: v1\n    kind: Secret\n    metadata:\n      name: fake\n"; do
  name="${c%%|*}"
  new_case "helm-template-$name"
  good_secret fake | put "$S/fake.sops.yaml"
  go_template | put "$TPL/configmap.yaml"
  # shellcheck disable=SC2059 # the fixture is the format: it holds only \n escapes.
  printf "${c#*|}" | put "$TPL/secret.yml"
  only_secret_named() { check "output names the good template" lacks "configmap.yaml"; }
  extra=only_secret_named
  expect_fail "a Secret in a helm template fails: $name" "$TPL/secret.yml: a Secret in a Helm template"
done

# The real chart passes on its own (its templates hold no Secret).
new_case real-chart
cp -R "$repo/deploy/k8s/llm-gateway" "$root/deploy/k8s/llm-gateway"
expect_ok "the real chart passes"

# 14. A duplicate key: the loader keeps the last value, so a plain value followed by an
#     encrypted one would pass the other checks.
new_case dup-secrets
{
  secret_head fake
  printf 'stringData:\n  password: fake-plaintext\n  password: %s\n' "$ENC_PASS"
  sops_meta
} | put "$S/fake.sops.yaml"
expect_fail "duplicate key in a secrets file" "$S/fake.sops.yaml: duplicate key stringData.password"

new_case dup-elsewhere
good_secret fake | put "$S/fake.sops.yaml"
printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: fake\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: fake-a\n  name: fake-b\n' |
  put "deploy/k8s/other/configmaps.yaml"
expect_fail "duplicate key in the second document of a manifest" \
  "deploy/k8s/other/configmaps.yaml: duplicate key metadata.name"

# Added: a duplicate top-level key, and one inside a list item of the sops metadata.
new_case dup-top-level
{
  good_secret fake
  printf 'stringData:\n  password: %s\n' "$ENC_PASS"
} | put "$S/fake.sops.yaml"
expect_fail "duplicate top-level key" "$S/fake.sops.yaml: duplicate key stringData"

new_case dup-in-list
good_secret fake | sed "s/^    - recipient: .*/&\\
      recipient: $AGE_RECIPIENT/" | put "$S/fake.sops.yaml"
if [[ "$(grep -c 'recipient:' "$root/$S/fake.sops.yaml")" -ne 2 ]]; then
  echo "FAIL  fixture: dup-in-list has no duplicate recipient"
  failures=$((failures + 1))
fi
expect_fail "duplicate key in a list item" "$S/fake.sops.yaml: duplicate key" "recipient"

# Added: the same key in two different mappings is no duplicate.
new_case same-key-different-maps
{
  secret_head fake
  printf 'stringData:\n  name: %s\n' "$ENC_USER"
  sops_meta
} | put "$S/fake.sops.yaml"
expect_ok "the same key in different mappings"

# 15. JSON manifests under deploy/k8s are read too (kubectl -o json writes them).
new_case json-secret
good_secret fake | put "$S/fake.sops.yaml"
printf '{\n    "apiVersion": "v1",\n    "kind": "Secret",\n    "metadata": {\n        "name": "fake-json"\n    },\n    "data": {\n        "password": "ZmFrZQ=="\n    }\n}\n' |
  put "deploy/k8s/other/secret.json"
expect_fail "a JSON Secret outside the secrets directory" \
  "deploy/k8s/other/secret.json: Secret fake-json outside $S"

new_case json-other
good_secret fake | put "$S/fake.sops.yaml"
printf '{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "fake"}, "data": {"key": "fake"}}\n' |
  put "deploy/k8s/other/configmap.json"
# Added: tab-indented JSON is valid JSON, and must not trip the YAML parser.
printf '{\n\t"apiVersion": "v1",\n\t"kind": "ConfigMap",\n\t"metadata": {\n\t\t"name": "fake-tabs"\n\t}\n}\n' |
  put "deploy/k8s/other/tabs.json"
expect_ok "JSON non-Secret manifests pass"

new_case json-invalid
good_secret fake | put "$S/fake.sops.yaml"
printf '{"apiVersion": "v1", "kind": "Secret",\n' | put "deploy/k8s/other/broken.json"
extra=no_backtrace
expect_fail "invalid JSON is reported, not a crash" "check-sops: deploy/k8s/other/broken.json: "

# Added: duplicate keys in JSON.
new_case json-dup
good_secret fake | put "$S/fake.sops.yaml"
printf '{"apiVersion": "v1", "kind": "ConfigMap", "kind": "Secret", "metadata": {"name": "fake"}}\n' |
  put "deploy/k8s/other/dup.json"
expect_fail "duplicate key in JSON" "deploy/k8s/other/dup.json: duplicate key kind"

# Added: a JSON file in the secrets directory is not a SOPS file.
new_case json-in-secrets
good_secret fake | put "$S/fake.sops.yaml"
printf '{"kind": "ConfigMap"}\n' | put "$S/fake.json"
expect_fail "a JSON file in the secrets directory" "$S/fake.json: only <name>.sops.yaml files belong"

# 16. A Secret at any depth of a document counts, not only at the top level.
new_case list-yaml
good_secret fake | put "$S/fake.sops.yaml"
printf 'apiVersion: v1\nkind: List\nitems:\n  - apiVersion: v1\n    kind: ConfigMap\n    metadata:\n      name: fake-cm\n  - apiVersion: v1\n    kind: Secret\n    metadata:\n      name: fake-listed\n    data:\n      password: ZmFrZQ==\n' |
  put "deploy/k8s/other/list.yaml"
only_listed_secret() { check "output names the ConfigMap" lacks "fake-cm"; }
extra=only_listed_secret
expect_fail "a Secret in a YAML List" "deploy/k8s/other/list.yaml: Secret fake-listed outside $S"

# The shape of `kubectl get secrets -o json`.
new_case list-json
good_secret fake | put "$S/fake.sops.yaml"
printf '{\n    "apiVersion": "v1",\n    "items": [\n        {\n            "apiVersion": "v1",\n            "data": {\n                "password": "ZmFrZQ=="\n            },\n            "kind": "Secret",\n            "metadata": {\n                "name": "fake-json-listed",\n                "namespace": "llm-gateway"\n            },\n            "type": "Opaque"\n        }\n    ],\n    "kind": "List",\n    "metadata": {\n        "resourceVersion": ""\n    }\n}\n' |
  put "deploy/k8s/other/secrets.json"
expect_fail "a Secret in a JSON List (kubectl get secrets -o json)" \
  "deploy/k8s/other/secrets.json: Secret fake-json-listed outside $S"

new_case list-two
good_secret fake | put "$S/fake.sops.yaml"
printf 'apiVersion: v1\nkind: List\nitems:\n  - apiVersion: v1\n    kind: Secret\n    metadata:\n      name: fake-one\n  - apiVersion: v1\n    kind: Secret\n    metadata:\n      name: fake-two\n' |
  put "deploy/k8s/other/list.yaml"
expect_fail "a List with two Secrets reports both" \
  "deploy/k8s/other/list.yaml: Secret fake-one outside $S" "deploy/k8s/other/list.yaml: Secret fake-two outside $S"

new_case list-no-secret
good_secret fake | put "$S/fake.sops.yaml"
printf 'apiVersion: v1\nkind: List\nitems:\n  - apiVersion: v1\n    kind: ConfigMap\n    metadata:\n      name: fake-a\n    data:\n      kind: Secretish\n  - apiVersion: v1\n    kind: Service\n    metadata:\n      name: fake-b\n' |
  put "deploy/k8s/other/list.yaml"
printf '{"apiVersion": "v1", "kind": "List", "items": [{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "fake-c"}}]}\n' |
  put "deploy/k8s/other/list.json"
expect_ok "Lists without a Secret pass"

new_case nested-deeper
good_secret fake | put "$S/fake.sops.yaml"
printf 'apiVersion: fake.example.test/v1\nkind: Wrapper\nmetadata:\n  name: fake-wrapper\nspec:\n  template:\n    resources:\n      - manifest:\n          apiVersion: v1\n          kind: Secret\n          metadata:\n            name: fake-nested\n          stringData:\n            password: fake-plaintext\n' |
  put "deploy/k8s/other/wrapper.yaml"
expect_fail "a Secret nested deep in a wrapper" "deploy/k8s/other/wrapper.yaml: Secret fake-nested outside $S"

# Added: no secrets directory and no manifests at all is not an error.
new_case empty-tree
rmdir "$root/$S"
expect_ok "tree without a secrets directory"

if ((failures > 0)); then
  echo "$failures failed"
  exit 1
fi
echo "all passed"
