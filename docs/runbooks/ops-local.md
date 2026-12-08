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
| PostgreSQL / pgvector | 18.7 / 0.8.7 | `deploy/k8s/postgres/image-catalog.yaml` |
| Helm | v4.3.3 | CI (`HELM_VERSION`); any v4 works locally |

k3s 1.36 rather than the k3s stable channel (1.37): CloudNativePG 1.30 supports Kubernetes
1.34–1.36 and only tests 1.37. The pgvector image volume needs Kubernetes >= 1.35 and
containerd >= 2.1; this k3s has both.

Not here yet (later LGW-21 tasks): TLS and SOPS, a PostgreSQL replica and backups, S3
storage, Kafka, in-cluster observability, k6 limits. Until backups exist, deleting the
machine or the cluster loses the data.

## 0. On the Mac

OrbStack, `kubectl` and an SSH key (`~/.ssh/id_ed25519.pub`) are assumed. Install Helm:

```sh
brew install helm
```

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

Namespace and the five role Secrets. Each password is random, goes to `kubectl` through a
file descriptor (not argv) and is never printed. Hex, so it needs no escaping in a URL. The
Cluster reads them for the roles, and the pods for `PGPASSWORD`.

```sh
kubectl create namespace llm-gateway
```

```sh
for role in migrator app_service ai_service ai_worker gateway_service; do kubectl -n llm-gateway create secret generic "llm-gateway-db-${role//_/-}" --type=kubernetes.io/basic-auth --from-literal=username="$role" --from-file=password=<(openssl rand -hex 24 | tr -d '\n'); done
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

## 5. Deploy the application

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

**Smoke**, through Traefik at `http://k3s.orb.local`:

```sh
curl -fsS http://k3s.orb.local/health/live
```

```sh
curl -s -o /dev/null -w '%{http_code}\n' -X POST http://k3s.orb.local/v1/chat/completions
```

The second must print `401`. Issue a key (printed once, kept only in this shell):

```sh
export GATEWAY_API_KEY="$(kubectl -n llm-gateway exec deploy/llm-gateway-gateway -- gateway issue-key --name ops)"
```

```sh
curl -sS -N http://k3s.orb.local/v1/chat/completions -H @<(printf 'Authorization: Bearer %s' "$GATEWAY_API_KEY") -H 'Content-Type: application/json' -d '{"model":"default-chat","stream":true,"messages":[{"role":"user","content":"Name three primes."}]}'
```

The key goes to curl as a header file, not in argv. The stream ends with `data: [DONE]`.

## 6. Rolling restart under load

Streams completions from 8 workers while every gateway pod is replaced, and fails on any
failed request (`scripts/k8s-rollout-check.sh` lists its settings). Uses `GATEWAY_API_KEY`
from step 5.

```sh
scripts/k8s-rollout-check.sh
```

Why it holds: the gateway fails readiness on SIGTERM, keeps serving for
`GATEWAY_SHUTDOWN_DELAY` (5s) while Traefik drops the endpoint, then drains in-flight
streams. `terminationGracePeriodSeconds` is computed by the chart from the same values
(80s with the defaults, `_helpers.tpl`), and the rollout adds a new pod before it stops an old
one (`maxUnavailable: 0`).

## 7. Operations

Logs:

```sh
kubectl -n llm-gateway logs deploy/llm-gateway-gateway --since=10m
```

The migrations Job is deleted when it succeeds; after a failure it stays for its log:

```sh
kubectl -n llm-gateway logs job/llm-gateway-migrations
```

```sh
orb -m k3s sudo journalctl -u k3s --since '10 min ago' --no-pager
```

Upgrade: build with `make k8s-images` and run the `helm upgrade` of step 5 with the new tag.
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

## 8. Teardown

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
- OrbStack machines share OrbStack's Linux kernel; the kernel itself is not administered here.
- HTTP only; the API key travels in clear text between the Mac and the machine.
