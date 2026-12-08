# ADR-018: TLS on the Ingress with cert-manager, Secrets in git with SOPS and age

- Status: Accepted
- Date: 2026-12-08

## Context

ADR-012 puts two things into the Phase 2 scope that the first k3s task left out: an Ingress
with TLS, and Secrets encrypted with SOPS. Until now Traefik served the API over plain HTTP,
and the five database role Secrets were made by a `kubectl create secret` loop in the runbook
with random passwords. They existed only in the cluster: a rebuilt machine got new passwords,
and nothing in git said which Secrets the deployment needs or what shape they have.

The local machine is reached as `k3s.orb.local`, a name no public CA will sign, so the
certificate must come from a CA of our own. In Phase 3 the same chart runs on EC2 behind a
public name, where an ACME issuer (Let's Encrypt) is the normal choice. API keys from
`gateway issue-key` are not part of this: they are rows in the database, not Secrets.

## Decision

**TLS.** cert-manager (pinned in the runbook) runs in the cluster. A self-signed
`ClusterIssuer` signs one CA certificate, and a CA `ClusterIssuer` (`llm-gateway-local-ca`)
signs the Ingress certificate (`deploy/k8s/cert-manager/local-ca.yaml`). The chart's Ingress
has a `tls` block for its host and the annotation `cert-manager.io/cluster-issuer`, so
cert-manager's ingress-shim creates and renews the certificate. It also asks for the
`server auth` extended key usage (`cert-manager.io/usages`): ingress-shim leaves it out by
default, and Apple's verifier rejects a server certificate without it. Both are values:
`ingress.tls.enabled`, `ingress.tls.clusterIssuer`, `ingress.tls.secretName`. Phase 3 only
names another issuer. TLS ends at Traefik; traffic to the pods stays plain HTTP inside the
cluster. Traefik redirects HTTP to HTTPS on its `web` entry point, set cluster-wide with a k3s
`HelmChartConfig` (`deploy/k8s/traefik/helmchartconfig.yaml`). The CA key exists only as a
Secret in the `cert-manager` namespace; the runbook exports its `ca.crt` to the Mac, and
clients trust that file (`curl --cacert`).

**Secrets.** Every Secret the deployment needs from outside is a file in `deploy/k8s/secrets`,
encrypted with SOPS for an age key. `.sops.yaml` encrypts only `data` and `stringData`, so the
kind, name, namespace and labels stay readable in review. The age identity stays on the
operator's Mac. `scripts/k8s-db-secrets.sh` creates the files (`init`), gives one role a new
password (`rotate`), and applies them (`apply`, `make k8s-secrets`):
`sops decrypt <file> | kubectl apply --server-side -f -`; `diff` shows the changes first,
with values masked. Plain text never reaches disk or argv. `init` refuses to invent a password
while the database exists, so a wrong kube context cannot replace live passwords. `make check-sops`, run in CI, fails on an unencrypted value in that directory and on a
Secret anywhere else under `deploy/k8s`. The role Secrets carry `cnpg.io/reload: "true"`, so
CloudNativePG applies a changed password at once.

## Consequences

Trade-off: certificates and secrets declared in git and repeatable across rebuilds, in
exchange for one more operator in the cluster and one more key to keep safe.

Positive:

- The certificate is issued and renewed by cert-manager, the same way as in Phase 3.
- A rebuilt machine gets the same database passwords from git; a password change is a
  reviewed commit.
- Nothing new runs in the cluster for secrets, and the cluster never holds the age key.

Negative:

- The age identity is a single point of loss. Without it the files cannot be decrypted. The
  runbook covers the backup, and recovery from the live Secrets with a new key.
- The CA is made in the cluster, so a rebuilt machine has a new CA, and the CA certificate is
  renewed after a year. Each time, clients must export and trust it again. The CA keeps its
  key across renewals (`rotationPolicy: Never`), so the Ingress certificate stays valid
  against both.
- `apply` is a manual step: a changed file does nothing until someone runs it, and the pods
  that use the password must be restarted. There is no drift detection between git and the
  cluster.
- The encrypted files are in a public repository. Their safety rests on the age key, and the
  hybrid post-quantum recipient guards against decryption later.

## Alternatives considered

- **mkcert on the Mac (rejected).** Simpler, and the Mac trusts it at once. But the certificate
  is a file created by hand and loaded as a Secret, with no renewal. Phase 3 would need a
  different mechanism anyway, while with cert-manager only the issuer changes.
- **Traefik's default self-signed certificate (rejected).** Nothing to install, but there is
  nothing to trust either: clients would need `-k`, which hides real certificate errors.
- **Sealed Secrets (rejected).** The encryption key lives in the cluster, so a rebuilt machine
  cannot decrypt the files in git unless the controller key is backed up separately.
- **sops-secrets-operator or Flux with SOPS (rejected for now).** Decrypt in the cluster and
  remove the manual apply, but the age identity must then live in the cluster as a Secret, and
  Flux brings GitOps, which is a decision of its own. Worth revisiting with Phase 3.
- **helm-secrets plugin (rejected).** Ties the Secrets to Helm releases. The database Secrets
  must exist before the CNPG cluster, which is deployed outside the chart (ADR-014).
