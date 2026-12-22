# Runbook: local ops stack (k3s on an OrbStack machine)

Phase 2 environment `ops-local` (ADR-012): a Linux machine on the Mac, k3s installed by hand,
PostgreSQL under CloudNativePG (ADR-014) and the app chart in `deploy/k8s/llm-gateway`. The
machine can be deleted and rebuilt from this page. Commands run on the Mac unless a step says
otherwise; repository paths are relative to the repository root.

| Component | Version | Where it is pinned |
|---|---|---|
| Ubuntu | 24.04 (noble) | step 1 |
| k3s | v1.36.7+k3s1 (Kubernetes 1.36, containerd 2.3) | step 2 |
| CloudNativePG chart / operator | 0.29.2 / 1.30.2 | step 4 |
| cert-manager | v1.21.3 | step 5 |
| Traefik | 3.7.19 (k3s's bundled chart 40.1.8) | k3s (step 2); checked in step 8 |
| sops / age | 3.13.3 / 1.4.0 (sops >= 3.12 for post-quantum age keys) | step 0 (Homebrew) |
| PostgreSQL / pgvector | 18.7 / 0.8.7 | `deploy/k8s/postgres/image-catalog.yaml` |
| Helm | v4.3.3 | CI (`HELM_VERSION`); any v4 works locally |

k3s 1.36 rather than the k3s stable channel (1.37): CloudNativePG 1.30 supports Kubernetes
1.34–1.36 and only tests 1.37. The pgvector image volume needs Kubernetes >= 1.35 and
containerd >= 2.1; this k3s has both. cert-manager 1.21 is the release that supports
Kubernetes 1.36 (1.20 stops at 1.35).

Not here yet (later LGW-21 tasks): a PostgreSQL replica and backups, S3
storage, Kafka, in-cluster observability, k6 limits. Until backups exist, deleting the
machine or the cluster loses the data.

## 0. On the Mac

OrbStack, `kubectl` and an SSH key (`~/.ssh/id_ed25519.pub`) are assumed. Install Helm, and
sops and age for the Secrets (ADR-018):

```sh
brew install helm
```

```sh
brew install sops age
```

**The age key.** The Secrets in `deploy/k8s/secrets` are encrypted for the age public key in
`.sops.yaml`; its identity (the private key) decrypts them and lives only on the Mac, at the
path sops reads by default. The key outlives the machine: a rebuild reuses it. Restoring it
from the backup means putting the file back at that path with mode 600. A new key is made
with these two commands; age 1.4 makes a hybrid post-quantum key (`age1pq1…`, ADR-018). An
older age makes a classic key without a warning, and `brew install` does not upgrade an age
that is already installed, so check the prefix below.

```sh
mkdir -p -m 700 "$HOME/Library/Application Support/sops/age"
```

```sh
(umask 077 && age-keygen -o "$HOME/Library/Application Support/sops/age/keys.txt")
```

The public key for `.sops.yaml` (safe to share; it can only encrypt). It must start with
`age1pq1`; a plain `age1` key means an age before 1.4: run `brew upgrade age`, delete the file
and make the key again.

```sh
age-keygen -y "$HOME/Library/Application Support/sops/age/keys.txt"
```

Back the identity up now, for example as a secure note in a password manager: without it the
files in git cannot be decrypted (step 9, "Lost age key"). Never commit it or paste it into a
chat or ticket.

## 1. Create the machine

```sh
orb create ubuntu:noble k3s
```

The machine is reachable from the Mac as `k3s.orb.local`. Until `ops` can log in, administer
it through OrbStack (`ssh k3s@orb`, or `orb -m k3s <command>`); OrbStack's own login does not
go through the machine's `sshd`.

Packages:

```sh
orb -m k3s sudo apt-get update
```

```sh
orb -m k3s sudo apt-get -y upgrade
```

```sh
orb -m k3s sudo apt-get -y install openssh-server ufw curl
```

**Admin user `ops`, SSH key only.** `ops` has no password, so it cannot use `sudo` in general;
it may run one command as root, the image import of `make k8s-images`. That is still
root-equivalent: an import can replace any image in k3s, including those of privileged system
pods. `ops` holds the cluster-admin kubeconfig anyway, so treat its SSH key as a root key.

```sh
orb -m k3s sudo adduser --disabled-password --gecos '' ops
```

```sh
orb -m k3s sudo install -d -m 700 -o ops -g ops /home/ops/.ssh
```

```sh
orb -m k3s sudo install -m 600 -o ops -g ops /dev/stdin /home/ops/.ssh/authorized_keys < ~/.ssh/id_ed25519.pub
```

The sudoers rule is checked before it goes into `/etc/sudoers.d`: a broken file there breaks
`sudo` for everyone.

```sh
echo 'ops ALL=(root) NOPASSWD: /usr/local/bin/k3s ctr images import -' | orb -m k3s tee /tmp/ops-k3s-import
```

```sh
orb -m k3s sudo visudo -cf /tmp/ops-k3s-import
```

```sh
orb -m k3s sudo install -m 0440 -o root -g root /tmp/ops-k3s-import /etc/sudoers.d/ops-k3s-import
```

**sshd**: keys only, no root, only `ops`.

```sh
printf 'PasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin no\nAllowUsers ops\n' | orb -m k3s sudo tee /etc/ssh/sshd_config.d/10-hardening.conf
```

Ubuntu 24.04 starts sshd on the first connection (`ssh.socket`), and only the started service
creates `/run/sshd`. Without it, `sshd -t` fails with "Missing privilege separation
directory" before it reads the config. `/run` is a tmpfs, so this lasts until the next boot.

```sh
orb -m k3s sudo install -d -m 0755 /run/sshd
```

```sh
orb -m k3s sudo sshd -t
```

```sh
orb -m k3s sudo systemctl restart ssh
```

```sh
ssh ops@k3s.orb.local true
```

**Firewall.** Deny inbound by default. Allow SSH, the API server, HTTP/HTTPS for Traefik, and
the k3s pod and service networks (k3s docs, "UFW").

```sh
orb -m k3s sudo ufw default deny incoming
```

```sh
orb -m k3s sudo ufw allow OpenSSH
```

```sh
orb -m k3s sudo ufw allow 6443/tcp
```

```sh
orb -m k3s sudo ufw allow 80,443/tcp
```

```sh
orb -m k3s sudo ufw allow from 10.42.0.0/16
```

```sh
orb -m k3s sudo ufw allow from 10.43.0.0/16
```

```sh
orb -m k3s sudo ufw --force enable
```

**journald**: cap the journal, so k3s and container logs cannot fill the disk.

```sh
orb -m k3s sudo install -d /etc/systemd/journald.conf.d
```

```sh
printf '[Journal]\nSystemMaxUse=500M\n' | orb -m k3s sudo tee /etc/systemd/journald.conf.d/size.conf
```

```sh
orb -m k3s sudo systemctl restart systemd-journald
```

## 2. Install k3s

Download the install script, read it, then run it with the pinned version. `--tls-san` adds
`k3s.orb.local` to the API server certificate; step 3 connects through an SSH tunnel to
`127.0.0.1`, which the certificate names already, so the flag only matters for clients that
reach the API by name.

```sh
orb -m k3s curl -sfL -o /tmp/k3s-install.sh https://get.k3s.io
```

```sh
orb -m k3s less /tmp/k3s-install.sh
```

```sh
orb -m k3s sudo env INSTALL_K3S_VERSION=v1.36.7+k3s1 sh /tmp/k3s-install.sh server --tls-san k3s.orb.local
```

Check the service, its log and the versions (`VERSION` v1.36.7+k3s1, `CONTAINER-RUNTIME`
containerd 2.3):

```sh
orb -m k3s systemctl status k3s --no-pager
```

```sh
orb -m k3s sudo journalctl -u k3s -n 50 --no-pager
```

```sh
orb -m k3s sudo k3s kubectl get nodes -o wide
```

## 3. kubectl on the Mac

`kubectl` and `helm` reach the API server through an SSH tunnel from the Mac's loopback. Not
directly: macOS Local Network privacy blocks non-Apple binaries (Homebrew `kubectl`, `helm`)
from the OrbStack network, and the error is a misleading `connect: no route to host`; under
tmux the permission prompt never appears. Loopback is not covered by that check, and `ssh`
and `curl` are Apple binaries, so the tunnel and the HTTP steps need nothing else. Port 16443
on the Mac, so it cannot clash with another local cluster on 6443.

The kubeconfig holds the cluster admin credentials: it is created mode 600 (umask 077), and
stays out of the repo. k3s writes it for `127.0.0.1:6443`; only the port changes.

```sh
mkdir -p -m 700 ~/.kube
```

```sh
(umask 077 && orb -m k3s sudo cat /etc/rancher/k3s/k3s.yaml | sed 's/127.0.0.1:6443/127.0.0.1:16443/' > ~/.kube/llm-gateway-k3s.yaml)
```

The tunnel runs in the background. After a Mac sleep or a machine restart `kubectl` fails
with `connection refused`: run it again.

```sh
ssh -f -N -o ExitOnForwardFailure=yes -L 16443:127.0.0.1:6443 ops@k3s.orb.local
```

Every later step expects this in the shell:

```sh
export KUBECONFIG=~/.kube/llm-gateway-k3s.yaml
```

```sh
kubectl get nodes
```

## 4. PostgreSQL (CloudNativePG)

Operator:

```sh
helm repo add cnpg https://cloudnative-pg.github.io/charts
```

```sh
helm upgrade --install cnpg cnpg/cloudnative-pg --version 0.29.2 --namespace cnpg-system --create-namespace --wait
```

Namespace and the five role Secrets. They are SOPS files in `deploy/k8s/secrets`, one per
role (ADR-018). The Cluster reads them for the roles, and the pods for `PGPASSWORD`.

```sh
kubectl create namespace llm-gateway
```

Only when `deploy/k8s/secrets` has no files yet (or after a lost key, step 9): `init` writes
one file per role. It takes the password of the live Secret if the cluster has one, otherwise
a random hex one (no escaping needed in a URL). It refuses to make one while the database
`Cluster` exists, and it fails if the namespace is missing: both mean kubectl points at the
wrong place or a Secret was lost. Plain text goes through pipes only; the files hold
ciphertext. Commit them.

```sh
scripts/k8s-db-secrets.sh init
```

Both commands print the kube context first: check that it is the k3s machine. On a cluster
that already has the Secrets, look before the first apply. `diff` shows what would change,
with Secret values masked: a changed password shows as `***` before/after, and there must be
none (only the new label and field managers).

```sh
scripts/k8s-db-secrets.sh diff
```

Decrypt and apply them. Each file goes from `sops decrypt` straight into
`kubectl apply --server-side` (no `last-applied-configuration` copy of the password):

```sh
make k8s-secrets
```

Image catalog and cluster:

```sh
kubectl apply -f deploy/k8s/postgres/image-catalog.yaml
```

```sh
kubectl apply -f deploy/k8s/postgres/cluster.yaml
```

```sh
kubectl -n llm-gateway wait cluster/llm-gateway-db --for=condition=Ready --timeout=10m
```

The `Database` resource in the same file creates the extensions once the instance runs:

```sh
kubectl -n llm-gateway wait database/llm-gateway-db-llm-gateway --for=jsonpath='{.status.applied}'=true --timeout=5m
```

The service roles are created after the cluster is Ready, and the first migrations grant to
them, so check them before the first deploy. The first line must list `ai_service`,
`ai_worker`, `app_service` and `gateway_service`; the second must be empty. A role under
`cannotReconcile` usually means its Secret is missing or misnamed
(`llm-gateway-db-<role with - for _>`).

```sh
kubectl -n llm-gateway get cluster llm-gateway-db -o jsonpath='{.status.managedRolesStatus.byStatus.reconciled}{"\n"}{.status.managedRolesStatus.cannotReconcile}{"\n"}'
```

Check the extensions (`vector`, `citext`), the roles and their `db_connect` membership:

```sh
kubectl -n llm-gateway exec llm-gateway-db-1 -c postgres -- psql -d llm_gateway -c '\dx'
```

```sh
kubectl -n llm-gateway exec llm-gateway-db-1 -c postgres -- psql -d llm_gateway -c '\du'
```

## 5. TLS (cert-manager and the local CA)

cert-manager signs the Ingress certificate with a CA made in the cluster (ADR-018,
`deploy/k8s/cert-manager/local-ca.yaml`). The chart asks for the certificate through its
Ingress annotation, so this step comes before the deploy.

```sh
helm upgrade --install cert-manager oci://quay.io/jetstack/charts/cert-manager --version v1.21.3 --namespace cert-manager --create-namespace --set crds.enabled=true --wait
```

```sh
kubectl apply -f deploy/k8s/cert-manager/local-ca.yaml
```

```sh
kubectl -n cert-manager wait certificate/llm-gateway-local-ca --for=condition=Ready --timeout=2m
```

```sh
kubectl wait clusterissuer/llm-gateway-local-ca --for=condition=Ready --timeout=2m
```

Export the CA certificate to the Mac; clients trust this file (`curl --cacert`). It is public,
the CA key stays in the cluster. Repeat after a machine rebuild and after the CA's yearly
renewal: both make a new CA.

```sh
mkdir -p -m 700 ~/.config/llm-gateway
```

```sh
kubectl -n cert-manager get secret llm-gateway-local-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > ~/.config/llm-gateway/k3s-ca.crt
```

The redirect from HTTP to HTTPS comes in step 6, once the Ingress has its certificate: before
that, HTTPS serves Traefik's default certificate, and a redirect would break every client.

## 6. Deploy the application

Build the four images on the Mac (arm64, like the machine) and import them into k3s. The
target prints the tag to deploy: the commit, plus `-dirty-<UTC time>` when the tree has
uncommitted or untracked changes, so every build of changed code gets a new tag.

```sh
make k8s-images
```

Install or upgrade. The migrations Job runs first (Helm hook); `--wait` returns when every pod
is ready. Replace `<tag>`, brackets included, with the tag the last line of
`make k8s-images` printed (zsh reads a literal `<tag>` as a file redirect); `--set-string`
keeps an all-digit commit hash a string.

```sh
helm upgrade --install llm-gateway deploy/k8s/llm-gateway -n llm-gateway --set-string image.tag=<tag> --wait --timeout 10m
```

```sh
kubectl -n llm-gateway get pods
```

The Ingress certificate (`llm-gateway-tls`) is issued once the chart has created the Ingress:

```sh
kubectl -n llm-gateway wait certificate/llm-gateway-tls --for=condition=Ready --timeout=2m
```

Now redirect HTTP to HTTPS. k3s merges the HelmChartConfig into its bundled Traefik chart and
upgrades Traefik. The values follow Traefik chart >= 39; k3s v1.36.7 bundles 40.1.8. After a
k3s upgrade, check the chart version against the comment in the file.

```sh
kubectl apply -f deploy/k8s/traefik/helmchartconfig.yaml
```

```sh
kubectl -n kube-system get helmchart traefik -o jsonpath='{.spec.chart}{"\n"}'
```

**Smoke**, through Traefik at `https://k3s.orb.local`, trusting only the exported CA (no `-k`).
First the redirect: it must print a `301` or `308` to `https://k3s.orb.local/health/live`.

```sh
curl -s -o /dev/null -w '%{http_code} %{redirect_url}\n' http://k3s.orb.local/health/live
```

```sh
curl -fsS --cacert ~/.config/llm-gateway/k3s-ca.crt https://k3s.orb.local/health/live
```

```sh
curl -s -o /dev/null -w '%{http_code}\n' --cacert ~/.config/llm-gateway/k3s-ca.crt -X POST https://k3s.orb.local/v1/chat/completions
```

The second must print `401`. Issue a key (printed once, kept only in this shell):

```sh
export GATEWAY_API_KEY="$(kubectl -n llm-gateway exec deploy/llm-gateway-gateway -- gateway issue-key --name ops)"
```

```sh
curl -sS -N --cacert ~/.config/llm-gateway/k3s-ca.crt https://k3s.orb.local/v1/chat/completions -H @<(printf 'Authorization: Bearer %s' "$GATEWAY_API_KEY") -H 'Content-Type: application/json' -d '{"model":"default-chat","stream":true,"messages":[{"role":"user","content":"Name three primes."}]}'
```

The key goes to curl as a header file, not in argv. The stream ends with `data: [DONE]`.

## 7. Rolling restart under load

Streams completions from 8 workers while every gateway pod is replaced, and fails on any
failed request (`scripts/k8s-rollout-check.sh` lists its settings). Uses `GATEWAY_API_KEY`
from step 6, and HTTPS with the CA exported in step 5.

The script sends about 200 requests per minute with this one key, and the default quota is 60,
so without a higher one it fails with `429`. Raise the quota of the key first. Step 6 prints its
`key_id` next to the key; `gateway key list` shows it later.

```sh
kubectl -n llm-gateway exec deploy/llm-gateway-gateway -- gateway key list
```

```sh
kubectl -n llm-gateway exec deploy/llm-gateway-gateway -- gateway key quota --key-id <key_id> --per-minute 10000
```

```sh
scripts/k8s-rollout-check.sh
```

Why it holds: the gateway fails readiness on SIGTERM, keeps serving for
`GATEWAY_SHUTDOWN_DELAY` (5s) while Traefik drops the endpoint, then drains in-flight
streams. `terminationGracePeriodSeconds` is computed by the chart from the same values
(80s with the defaults, `_helpers.tpl`), and the rollout adds a new pod before it stops an old
one (`maxUnavailable: 0`).

When requests fail, the report lists the grouped reasons (without the per-request
`request_id`), then 5 failed requests in full (`FAIL_DETAILS`; ordered by second, then by
worker): when each failed (seconds since the start; the rollout's start and end are printed the
same way), the HTTP version, the response headers and the first 1000 bytes of the body.
`FAIL_LOG=<file>` keeps every failed request in full. A reply from the gateway carries
`X-Request-ID`, and its error body has the same `request_id`. If those are missing, something
other than the gateway answered.

## 8. SSE through the Ingress

The gateway flushes every SSE event and sends `X-Accel-Buffering: no`. This step checks that
the events also reach the client one by one through Traefik. With the mock provider, each
word of the prompt comes back as one chunk, 20ms apart (`gateway.mockChunkDelay`).
`scripts/k8s-sse-check.sh` stamps each chunk's arrival time. It fails if the chunks span less
than half the expected time (the response was held back) or if the median gap between chunks
is under half the delay (sent in bursts). It runs over HTTP/2 and HTTP/1.1. Uses
`GATEWAY_API_KEY` from step 6.

```sh
scripts/k8s-sse-check.sh
```

A stream close to `GATEWAY_MAX_DEADLINE` (60s): 2500 words take about 55s (the chunks come about
22ms apart, not 20ms: the mock's sleep plus the work per chunk), so a proxy timeout
on the response would cut it off before `[DONE]`.

```sh
PROMPT_WORDS=2500 scripts/k8s-sse-check.sh
```

Baseline without the Ingress: forward a local port to the gateway Service in a second pane
(export `KUBECONFIG` there too), then run the check against it from the pane with the key
(HTTP/1.1 only: the gateway serves no cleartext HTTP/2). `--address 127.0.0.1` makes kubectl
listen on the IPv4 address the check uses (without it, one run listened on `[::1]` only).

```sh
kubectl -n llm-gateway port-forward --address 127.0.0.1 svc/llm-gateway-gateway 18180:http
```

```sh
BASE_URL=http://127.0.0.1:18180 scripts/k8s-sse-check.sh
```

Traefik's image and arguments: k3s's chart sets the entry point timeouts there, if it changes
them from Traefik's defaults.

```sh
kubectl -n kube-system get deploy traefik -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}{.spec.template.spec.containers[0].args}{"\n"}'
```

Result (LGW-51, 2026-12-09, Traefik 3.7.19): through the Ingress, HTTP/2 and HTTP/1.1 both gave
102 chunks over 2.2s (2.02s expected) with a median gap of 22ms, the same as the baseline
through the port-forward: nothing buffers. A 2700-word stream took 59.2s on both versions and
ended with `[DONE]`. k3s passes no `respondingTimeouts`, so Traefik's defaults apply:
`readTimeout` 60s (reading the request only), `writeTimeout` 0 (none), `idleTimeout` 180s.
To raise `GATEWAY_MAX_DEADLINE` above 60s: raise it, redeploy, then run the long check with a
stream close to the new deadline, and keep the new value only if it passes (a stream longer than
the deadline is cut off by the gateway itself, so it cannot be checked before).

## 9. Operations

Logs:

```sh
kubectl -n llm-gateway logs deploy/llm-gateway-gateway --since=10m
```

```sh
kubectl -n llm-gateway logs deploy/llm-gateway-ai-worker --since=10m
```

The indexing worker has no HTTP endpoint. Its pod is ready while its reaper reaches the
database; a database outage makes it not ready but does not restart it.

It indexes nothing in k3s yet: the pods have no shared document storage (ADR-015), so the chart
leaves `AI_SERVICE_DOCUMENTS_DIR` unset, and the worker claims no jobs and only runs the reaper
("no job handler" in its log). Indexing runs in Compose.

The migrations Job is deleted when it succeeds; after a failure it stays for its log:

```sh
kubectl -n llm-gateway logs job/llm-gateway-migrations
```

```sh
orb -m k3s sudo journalctl -u k3s --since '10 min ago' --no-pager
```

Upgrade: build with `make k8s-images` and run the `helm upgrade` of step 6 with the new tag.
Migrations run before the new pods start.

Rollback:

```sh
helm -n llm-gateway history llm-gateway
```

```sh
helm -n llm-gateway rollback llm-gateway <revision> --wait
```

A rollback does not run the migrations Job and does not undo migrations: the previous
version runs on the newer schema. So every migration must keep the previous release working
(expand first, contract in a later release).

**Changing the certificate's usages.** ingress-shim sets the Certificate's `usages` from the
Ingress annotation `cert-manager.io/usages` only when it creates the Certificate, and
cert-manager does not reissue a certificate just because a usage is missing. After changing
that annotation on a running release (as LGW-50 did, adding `server auth` for Apple's
verifier), delete both; ingress-shim recreates the Certificate and a new certificate is issued
within seconds (Traefik serves its default certificate meanwhile):

```sh
kubectl -n llm-gateway delete certificate llm-gateway-tls
```

```sh
kubectl -n llm-gateway delete secret llm-gateway-tls
```

**Rotate a role's password.** `rotate` writes a new random password into the role's file
(`sops set`, the value through stdin). `make k8s-secrets` applies it, and CloudNativePG changes
the role at once (`cnpg.io/reload` label; for managed roles and the `initdb` owner alike).
Open connections stay up, but new ones fail until the pods that use the role restart and read
the new password. For the gateway that means `503 dependency_unavailable` (retryable) on every
request whose key lookup needs a new connection: LGW-51 saw 3 of 59 in the 5 seconds between
`make k8s-secrets` and the restart. So restart right after applying. In k3s three roles are in
use so far: `gateway_service` (the gateway), `ai_worker` (the indexing worker) and `migrator`
(the migrations Job, which reads it at the next `helm upgrade`). For `ai_worker`, restart
`deployment/llm-gateway-ai-worker` instead: until then the worker cannot open connections and
turns not ready.

```sh
scripts/k8s-db-secrets.sh rotate gateway_service
```

```sh
make k8s-secrets
```

```sh
kubectl -n llm-gateway rollout restart deployment/llm-gateway-gateway
```

Commit the changed file.

**After a change of the service token** (Secret `llm-gateway-service-token`), restart both
Deployments that read it at their start: the gateway, which checks it, and the indexing worker,
which sends it. Between the two restarts the gateway answers the worker with `401`; the job
queue tries such jobs again later (`embedding_rejected`).

```sh
kubectl -n llm-gateway rollout restart deployment/llm-gateway-gateway deployment/llm-gateway-ai-worker
```

**Lost age key.** The files in git cannot be decrypted without it, but the cluster still
holds the plain Secrets. Make a new key (step 0), put its public key into `.sops.yaml`, delete
the old files, and run `scripts/k8s-db-secrets.sh init`: it encrypts the live passwords for
the new key. Commit. If the cluster is gone as well, `init` makes new passwords; the database
is new anyway. If the key **leaked** rather than got lost, do the same and then rotate every
password: the old files stay readable with the old key in git history.

## 10. Teardown

The application only; the database and its Secrets stay:

```sh
helm -n llm-gateway uninstall llm-gateway
```

The database, with its volume (**deletes the data**):

```sh
kubectl delete -f deploy/k8s/postgres/cluster.yaml
```

The tunnel of step 3:

```sh
pkill -f 'L 16443:127.0.0.1:6443'
```

Everything, including k3s:

```sh
orb delete k3s
```

## Limits

- One node: a machine or Mac failure takes everything down (ADR-012).
- Do not `kubectl drain` the node: the gateway's PodDisruptionBudget (`minAvailable: 1`) keeps
  the last gateway pod, and its replacement cannot schedule on a cordoned node, so the drain
  never finishes. A k3s upgrade on one node restarts in place without a drain.
- One PostgreSQL instance and no backups yet: losing the volume loses the data.
- No indexing: the pods have no shared document storage yet (ADR-015).
- OrbStack machines share OrbStack's Linux kernel; the kernel itself is not administered here.
- TLS ends at Traefik; traffic from Traefik to the pods is plain HTTP inside the cluster.
- `make k8s-secrets` is manual: a changed file does nothing until it runs, and nothing
  reports drift between git and the cluster (ADR-018).
