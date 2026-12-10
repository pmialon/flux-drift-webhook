# flux-drift-webhook Helm chart

A Helm chart to install **flux-drift-webhook** — a validating admission webhook that prevents manual
drift on FluxCD-managed resources.

This chart is an **alternative** to the Kustomize manifests under [`deploy/`](../../deploy); pick one.
Both render the same set of resources.

## Prerequisites

- Kubernetes >= 1.30 (CEL `matchConditions` are GA from 1.30; `Chart.yaml` declares `kubeVersion: ">=1.30.0-0"`)
- [cert-manager](https://cert-manager.io) (default TLS path: the chart renders its own CA; or bring your own issuer or Secret — see below)
- FluxCD installed in the cluster (`flux-system` by default)
- Prometheus Operator CRDs, if `podMonitor.enabled=true` or `prometheusRule.enabled=true` (both default)

## Install

The chart is published as an OCI artefact. Install it into the Flux namespace with the recommended
release name `flux-drift-webhook`:

```sh
helm install flux-drift-webhook \
  oci://ghcr.io/pmialon/charts/flux-drift-webhook \
  --version <x.y.z> \
  --namespace flux-system --create-namespace
```

### Verifying before installing

The chart and the image are signed with cosign (keyless) by the release workflow. `helm install`
does not check that signature, so verify the chart first and install the digest you verified
(`cosign` v3 or later and `crane`; see
[`SECURITY.md`](../../SECURITY.md#verifying-release-artefacts) for the image, its provenance and
the release assets):

```sh
CHART=ghcr.io/pmialon/charts/flux-drift-webhook
CHART_DIGEST=$(crane digest "${CHART}:<x.y.z>")
cosign verify \
  --certificate-identity "https://github.com/pmialon/flux-drift-webhook/.github/workflows/release.yaml@refs/tags/v<x.y.z>" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  "${CHART}@${CHART_DIGEST}"

helm install flux-drift-webhook "oci://${CHART}@${CHART_DIGEST}" \
  --namespace flux-system --create-namespace
```

The chart deploys the image by tag (`image.tag`, default: the chart's `appVersion`). To run exactly
the image you verified, add its digest — it wins over the tag:

```sh
  --set image.digest=sha256:<digest of ghcr.io/pmialon/flux-drift-webhook:<x.y.z>>
```

The install by digest was checked against a local registry with Helm 3.22.1 and 4.3.0; the
`cosign verify` call has not been run against a published chart yet.

### Installing in a dedicated namespace

To isolate the webhook pods, TLS secret, Service, and leader-election Lease into their own
namespace while trusting Flux controllers in `flux-system`, explicitly set `config.fluxNamespace`:

```sh
helm install flux-drift-webhook \
  oci://ghcr.io/pmialon/charts/flux-drift-webhook \
  --version <x.y.z> \
  --namespace flux-drift-webhook-system --create-namespace \
  --set config.fluxNamespace=flux-system
```

The chart passes `--webhook-namespace=flux-drift-webhook-system` to the controller while keeping
`--flux-namespace=flux-system`, and excludes both namespaces from the VWC `namespaceSelector` so
SSA stays aligned. Installing outside `flux-system` **without** explicitly setting
`config.fluxNamespace` is rejected at render time to prevent accidental wrong-namespace installs.

Audit-only (log without blocking):

```sh
helm install flux-drift-webhook oci://… -n flux-system --set config.auditOnly=true
```

## GitOps with Flux

Let Flux manage the release. Point a Flux OCI `HelmRepository` at the chart's registry and have it
check for new chart releases every ten minutes:

```sh
flux create source helm flux-drift-webhook \
  --namespace=flux-system \
  --url=oci://ghcr.io/pmialon/charts \
  --type=oci \
  --interval=10m
```

Create a `flux-drift-webhook-values.yaml` file locally (start in audit mode; wire the PodMonitor to
your Prometheus stack):

```sh
cat > flux-drift-webhook-values.yaml <<EOL
config:
  auditOnly: true
podMonitor:
  additionalLabels:
    release: kube-prometheus-stack
EOL
```

Create a `HelmRelease` to deploy the webhook in the `flux-system` namespace (or in a dedicated
namespace with `config.fluxNamespace: flux-system`):

```sh
flux create helmrelease flux-drift-webhook \
  --namespace=flux-system \
  --source=HelmRepository/flux-drift-webhook \
  --release-name=flux-drift-webhook \
  --chart=flux-drift-webhook \
  --chart-version=">=0.4.0 <0.5.0" \
  --values=flux-drift-webhook-values.yaml
```

The range is bounded on purpose. This is a 0.x chart, so a minor bump may carry a breaking change —
0.2.0 raised the Kubernetes floor to 1.30, 0.3.0 rejected unknown values keys, 0.4.0 hardened
admission security and RBAC — and an open-ended `>=` constraint would have Flux apply that
automatically. Widen it deliberately after reading `CHANGELOG.md`.

Flux upgrades the release automatically when a new chart version is published. If an upgrade fails,
Flux can [roll back](https://fluxcd.io/flux/components/helm/helmreleases/#configuring-failure-remediation)
to the previous working version.

Check the currently deployed version:

```sh
flux get helmreleases -n flux-system
```

To remove the source and release from your cluster:

```sh
flux -n flux-system delete source helm flux-drift-webhook
flux -n flux-system delete helmrelease flux-drift-webhook
```

This recipe does not verify the chart signature: Flux applies whatever the registry serves for a
matching version. An `OCIRepository` with `.spec.verify` (cosign), referenced from the
`HelmRelease` through `chartRef`, is the Flux way to check it; no manifest is given here because
it was not validated against the signatures the release workflow writes with cosign v3.

helm-controller forces conflicts when it upgrades, so the `--force-conflicts` note under
[Upgrading](#upgrading) does not apply to a release managed by Flux.

To manage the source and release **declaratively in Git** (rather than via the CLI above), commit the
generated `HelmRepository`/`HelmRelease` manifests and let Flux reconcile them — see the Flux
[multi-env example](https://github.com/fluxcd/flux2-kustomize-helm-example) with Kustomize and Helm.

## Values

| Key | Description | Default |
|-----|-------------|---------|
| `nameOverride` / `fullnameOverride` | Override chart name / full release resource name | `""` / `""` |
| `image.repository` | Image repository | `ghcr.io/pmialon/flux-drift-webhook` |
| `image.tag` | Image tag (defaults to chart `appVersion`) | `""` |
| `image.digest` | Pin by digest (`sha256:…`); wins over `tag` | `""` |
| `image.pullPolicy` | Container image pull policy | `IfNotPresent` |
| `imagePullSecrets` | Image pull secrets (applied to Deployment and `helm test` Pod) | `[]` |
| `replicaCount` | Replicas (ignored when `autoscaling.enabled=true`) | `3` |
| `podAnnotations` / `podLabels` | Extra annotations / labels added to webhook pods | `{}` / `{}` |
| `podSecurityContext` | Pod-level security context (`runAsNonRoot`, `RuntimeDefault` seccomp) | restricted |
| `securityContext` | Container-level security context (`readOnlyRootFilesystem`, drop `ALL`) | restricted |
| `livenessProbe` / `readinessProbe` | Probe `initialDelaySeconds` and `periodSeconds` | `15s`/`20s` & `5s`/`10s` |
| `terminationGracePeriodSeconds` | Pod graceful termination period (keep above `config.shutdownDelay`) | `30` |
| `service.type` / `service.port` / `service.name` | Service type (only `ClusterIP` is accepted: any other type would publish the unauthenticated admission endpoint), port (`--webhook-service-port`), and optional name override (`--webhook-service-name`) | `ClusterIP` / `443` / `""` |
| `ports.webhook` / `ports.metrics` / `ports.health` | Container ports for admission TLS, metrics, and probes | `9443` / `8080` / `8081` |
| `config.certDir` | Directory where the TLS Secret is mounted (`--cert-dir`) | `/certs` |
| `config.auditOnly` | Audit-only mode (log without blocking) | `false` |
| `config.logEncoding` | `json` or `console` | `json` |
| `config.logLevel` | `trace`/`debug`/`info`/`error` (empty = binary default) | `""` |
| `config.fluxNamespace` | Namespace where Flux controllers run; set explicitly when deploying into a dedicated namespace | `""` (`flux-system`) |
| `config.webhookName` | ValidatingWebhookConfiguration name | `""` (`flux-drift-webhook.fluxcd.io`) |
| `config.vwcResyncInterval` | VWC re-apply cadence (`--vwc-resync-interval`); `config.discoveryInterval` is the deprecated alias | `""` (`5m`) |
| `config.namespaceLabel` / `config.namespaceLabelValue` | Optional namespace label filter | `""` |
| `config.namespaceFetchTimeout` | Timeout for cached namespace lookups | `""` (`2s`) |
| `config.systemControllerSas` | Extra control-plane identities (CSV of `ns:sa` or `system:` usernames) allowed to create derived resources, delete Flux-applied ones and add ownerReferences to them | `""` |
| `config.defaultReconcilerSa` | Fallback reconciler SA names (CSV) in owner namespace; `""` disables fallback | `"flux-reconciler"` |
| `config.enablePprof` | Expose `/debug/pprof/*` on the metrics port | `false` |
| `config.allowDryRun` | Allow server-side dry-run requests with warnings instead of denying | `false` |
| `config.shutdownDelay` | Graceful drain delay on SIGTERM while `/readyz` is unready (`--shutdown-delay`) | `""` (`3s`) |
| `config.leaderElection.enabled` | Enable leader election (plus optional `leaseDuration`/`renewDeadline`/`retryPeriod`) | `true` |
| `config.kubeApiQps` / `config.kubeApiBurst` | Kubernetes API client rate limits (empty = binary defaults 50/300) | `""` |
| `resources` | Requests/limits (Burstable QoS; no CPU limit on purpose) | requests `25m` / `64Mi`, limit `128Mi` |
| `runtime.gomaxprocs` / `runtime.gomemlimit` | Go runtime tuning (keep `gomemlimit` below `resources.limits.memory`) | `"1"` / `"100MiB"` |
| `autoscaling.enabled` | CPU-only HPA (`minReplicas`/`maxReplicas`/`targetCPUUtilizationPercentage`/`behavior`) | `true` (3–9 / 1200%) |
| `podDisruptionBudget.enabled` | PDB (`minAvailable` or `maxUnavailable`, mutually exclusive, pod count or percentage); unready pods are always evictable (`unhealthyPodEvictionPolicy: AlwaysAllow`) | `true` (`minAvailable: 1`) |
| `webhook.failurePolicy` | VWC `failurePolicy`: `Ignore` (fail-open) or `Fail` (fail-closed) | `Ignore` |
| `webhook.timeoutSeconds` | Admission timeout (1–30s) | `3` |
| `webhook.extraExcludedNamespaces` | Extra namespaces excluded from interception (appended after built-ins) | `[]` |
| `nodeSelector` / `tolerations` / `affinity` | Pod scheduling overrides (empty `affinity` renders default host anti-affinity) | `{}` / `[]` / `{}` |
| `priorityClassName` | PriorityClass protecting the pods from eviction | `""` |
| `topologySpreadConstraints` | Pod topology spread constraints | `[]` |
| `networkPolicy.enabled` | NetworkPolicy for webhook, metrics, and health ports | `true` |
| `networkPolicy.webhookFrom` | Optional ingress peers allowed on the webhook port (the API server as your platform and CNI present it; empty = unrestricted). A wrong list makes every admission call fail — roll it out watching `FluxDriftWebhookFailOpen`. `helm test` probes from a Pod labelled `app.kubernetes.io/component=test`: list it too | `[]` |
| `networkPolicy.metricsFrom` | Optional ingress peers allowed on the metrics port (health port stays open to kubelet) | `[]` |
| `networkPolicy.egress.enabled` / `networkPolicy.egress.rules` | Optional Egress policy and rules (disabled by default; empty rules deny all egress when enabled) | `false` / `[]` |
| `podMonitor.enabled` | Prometheus Operator `PodMonitor` (`interval`, `path`, `additionalLabels`) | `true` |
| `prometheusRule.enabled` | Alerts (9; `additionalLabels` for the rule selector) for fail-open outage (scrape side and API-server side), fail-closed rejections, missing CA bundle, VWC sync errors, owner lookup errors, high latency, deny spikes, ownership conflicts. The two API-server alerts need kube-apiserver scraped by the same Prometheus | `true` |
| `prometheusRule.job` | Scrape job `FluxDriftWebhookDown` watches; empty = the chart's PodMonitor (`<namespace>/<fullname>`). Required when `podMonitor.enabled=false` | `""` |
| `certManager.enabled` | Manage TLS via cert-manager (`issuer` + `certificate` + VWC `--cert-manager-inject-ca-from`) | `true` |
| `certManager.issuer.create` / `name` / `kind` | `create=true`: self-signed bootstrap issuer (`name`/`kind`; name defaults to `<fullname>-issuer`) + CA Certificate `<fullname>-ca` (ECDSA P-256, 10 years) + Issuer `<fullname>-ca-issuer` signing the serving certificate. `kind` applies to the bootstrap issuer alone; the CA, its Secret and its Issuer stay in the release namespace. `create=false`: the existing issuer `name`/`kind` signs the serving certificate directly | `true` / `""` / `Issuer` |
| `certManager.certificate.secretName` / `duration` / `renewBefore` | TLS Secret name override (default `<fullname>-tls`) and certificate lifetime knobs | `""` / cert-manager defaults |
| `certManager.certificate.privateKey.algorithm` / `size` | Key algorithm (`ECDSA`/`RSA`/`Ed25519`) and size (omitted for `Ed25519`; `>= 2048` for `RSA`) | `ECDSA` / `256` |
| `tls.secretName` / `tls.caBundle` | External TLS secret + base64 CA, required when `certManager.enabled=false` | `""` |
| `serviceAccount.create` / `name` / `annotations` | Create or reuse a ServiceAccount with optional annotations | `true` / `""` / `{}` |
| `rbac.create` | Create ClusterRole(+Binding) and the namespaced Role(+Binding) (leader-election lease, `get` on the backing Service) | `true` |
| `extraArgs` / `extraEnv` | Escape-hatch CLI args and env vars for the webhook container | `[]` |
| `tests.enabled` / `tests.image` | Render a hardened `helm test` TCP connectivity probe | `true` / `docker.io/library/busybox:1.38.0` |

## Validation & render guards

The chart enforces fail-fast checks via [`values.schema.json`](values.schema.json) (`additionalProperties: false`, Go/Prometheus duration regexes, SHA-256 digest format, port/timeout bounds) and template `fail` guards:

- Rejects installs outside `flux-system` unless `config.fluxNamespace` is explicitly set.
- Rejects `config.namespaceLabelValue` without `config.namespaceLabel`.
- Rejects `certManager.enabled=false` without both `tls.secretName` and `tls.caBundle`, `certManager.issuer.create=false` without `certManager.issuer.name`, and `RSA` key sizes `< 2048` (and omits `size` for `Ed25519`).
- Rejects `podDisruptionBudget` setting both or neither of `minAvailable` and `maxUnavailable`, and any budget that leaves no pod evictable at the effective minimum replica count (`autoscaling.minReplicas`, or `replicaCount` without autoscaling) — a count or a percentage, rounded up as Kubernetes does (node-drain deadlock prevention).
- Rejects `service.type` other than `ClusterIP`.
- Rejects `prometheusRule.enabled=true` with `podMonitor.enabled=false` unless `prometheusRule.job` names the scrape job to watch.
- Rejects `autoscaling.minReplicas > autoscaling.maxReplicas` and `rbac.create=true` with `serviceAccount.create=false` and empty `serviceAccount.name`.

Run the full positive and negative chart verification suite from the repository root with `./hack/test-helm-chart.sh` (also executed by `make verify-manifests` and the CI `helm` job).

The RBAC rules are fixed (least-privilege: one ClusterRole rule on the managed VWC, scoped by
`resourceNames` for `create`/`list`/`watch`/`patch` — no `get`, no `update`; a namespaced Role for
the leader-election lease and `get` on the backing Service, which the controller does not read
yet). The chart ships the real webhook `rules` and `matchConditions` (they are static), byte-identical to what
the controller re-applies via server-side apply: both appliers converge on identical values without
churn.

## TLS without cert-manager

```sh
helm install flux-drift-webhook oci://… -n flux-system \
  --set certManager.enabled=false \
  --set tls.secretName=my-webhook-tls \
  --set tls.caBundle=<base64-CA>
```

## Serving certificate

With `certManager.enabled=true` and `certManager.issuer.create=true` (the defaults) the chart
renders a private two-tier PKI: a self-signed issuer that only issues the CA Certificate
`<fullname>-ca`, and the Issuer `<fullname>-ca-issuer` that signs the serving certificate. The API
server then trusts the CA, which renewals of the serving certificate do not change. Issued
directly by a self-signed issuer, each renewal was a new trust anchor, and cainjector before
cert-manager 1.19 swapped it into `caBundle` while the pods still served the previous certificate:
admission calls failed open in between.

Upgrading a release that used the single self-signed tier re-issues the serving certificate once,
without a manual step; with cainjector older than 1.19 that one re-issue swaps the trust anchor a
last time. The CA is renewed by cert-manager after two thirds of its 10 years; the serving
certificate picks it up at its own next renewal. The CA key settings (ECDSA P-256) are not
configurable.

The CA tier was exercised with cert-manager v1.21.3 against a test API server (migration from the
single tier, steady state, CA re-issue, a `ClusterIssuer` bootstrap), not in a full cluster; the
behaviour of older cainjector versions was measured once and not re-run.

## Upgrading

The running controller owns the `rules`, `matchConditions`, `failurePolicy`, `timeoutSeconds`,
`namespaceSelector` and `clientConfig.service` of the ValidatingWebhookConfiguration through
server-side apply (field manager `flux-drift-webhook`) and keeps applying the previous values
until the new pods take over.

**Helm 4** applies server-side too and stops on that as a field conflict
(`conflict occurred … conflicts with "flux-drift-webhook"`) whenever an upgrade changes one of
them: `webhook.failurePolicy`, `webhook.timeoutSeconds`, `webhook.extraExcludedNamespaces`,
`service.port`, `service.name`, `config.fluxNamespace`, or a chart version that ships other rules.
Pass `--force-conflicts`:

```sh
helm upgrade flux-drift-webhook oci://ghcr.io/pmialon/charts/flux-drift-webhook \
  --version <x.y.z> -n flux-system --force-conflicts
```

Without it the release is left `failed` with the Deployment already updated; running the same
upgrade again once the new pods are up succeeds. During the rollout, a pod of the previous
revision that still holds the leader lease puts the previous value back; the new one settles once
a pod of the new revision leads.

**Helm 3** merges client-side and Flux's helm-controller forces conflicts: neither needs anything.

Verified for `webhook.timeoutSeconds` with Helm 4.3.0 (the e2e suite upgrades it with
`--force-conflicts` and checks the value converges; the failure without the flag was reproduced
once by hand) and with Helm 3.22.1. For the other values the conflict follows from the controller
applying the same fields; it was not reproduced value by value.

## Uninstall

```sh
helm uninstall flux-drift-webhook -n flux-system
kubectl wait --for=delete pod -n flux-system -l app.kubernetes.io/name=flux-drift-webhook --timeout=120s
kubectl delete validatingwebhookconfiguration flux-drift-webhook.fluxcd.io --ignore-not-found
```

Helm deletes the `ValidatingWebhookConfiguration` before the Deployment. The controller is still
running at that point, takes it for an out-of-band delete and re-creates it, so the release can be
gone while a configuration without Helm's ownership metadata stays behind, pointing at a Service
that no longer exists. With `failurePolicy: Ignore` it blocks nothing, but `helm uninstall --wait`
times out on it and a later `helm install` refuses to adopt it (`exists and cannot be imported
into the current release: invalid ownership metadata`). Hence the two extra commands. With
`webhook.failurePolicy=Fail` the leftover configuration **does** block: every write to a
Flux-labelled object is refused until it is deleted, so do not skip them.

Reproduced with Helm 4.3.0; timing-dependent (it did not show in one run with Helm 3.22.1).

The leader's Lease (`flux-drift-webhook-leader`) can also outlive the release for its duration
(35s by default): its Role is deleted while the pod is still draining, so it cannot be released. A
reinstall within that window waits for it before the controller applies anything.
