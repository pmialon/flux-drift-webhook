# flux-drift-webhook Helm chart

A Helm chart to install **flux-drift-webhook** — a validating admission webhook that prevents manual
drift on FluxCD-managed resources.

This chart is an **alternative** to the Kustomize manifests under [`deploy/`](../../deploy); pick one.
Both render the same set of resources.

## Prerequisites

- Kubernetes >= 1.30 (CEL `matchConditions` are GA from 1.30; `Chart.yaml` declares `kubeVersion: ">=1.30.0-0"`)
- [cert-manager](https://cert-manager.io) (default TLS path; or bring your own — see below)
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
| `service.type` / `service.port` / `service.name` | Service type, port (`--webhook-service-port`), and optional name override (`--webhook-service-name`) | `ClusterIP` / `443` / `""` |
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
| `config.systemControllerSas` | Extra control-plane identities (CSV of `ns:sa` or `system:` usernames) | `""` |
| `config.defaultReconcilerSa` | Fallback reconciler SA names (CSV) in owner namespace; `""` disables fallback | `"flux-reconciler"` |
| `config.enablePprof` | Expose `/debug/pprof/*` on the metrics port | `false` |
| `config.allowDryRun` | Allow server-side dry-run requests with warnings instead of denying | `false` |
| `config.shutdownDelay` | Graceful drain delay on SIGTERM while `/readyz` is unready (`--shutdown-delay`) | `""` (`3s`) |
| `config.leaderElection.enabled` | Enable leader election (plus optional `leaseDuration`/`renewDeadline`/`retryPeriod`) | `true` |
| `config.kubeApiQps` / `config.kubeApiBurst` | Kubernetes API client rate limits (empty = binary defaults 50/300) | `""` |
| `resources` | Requests/limits (Burstable QoS; no CPU limit on purpose) | requests `25m` / `64Mi`, limit `128Mi` |
| `runtime.gomaxprocs` / `runtime.gomemlimit` | Go runtime tuning (keep `gomemlimit` below `resources.limits.memory`) | `"1"` / `"100MiB"` |
| `autoscaling.enabled` | CPU-only HPA (`minReplicas`/`maxReplicas`/`targetCPUUtilizationPercentage`/`behavior`) | `true` (3–9 / 1200%) |
| `podDisruptionBudget.enabled` | PDB (`minAvailable` or `maxUnavailable`, mutually exclusive) | `true` (`minAvailable: 1`) |
| `webhook.failurePolicy` | VWC `failurePolicy`: `Ignore` (fail-open) or `Fail` (fail-closed) | `Ignore` |
| `webhook.timeoutSeconds` | Admission timeout (1–30s) | `3` |
| `webhook.extraExcludedNamespaces` | Extra namespaces excluded from interception (appended after built-ins) | `[]` |
| `nodeSelector` / `tolerations` / `affinity` | Pod scheduling overrides (empty `affinity` renders default host anti-affinity) | `{}` / `[]` / `{}` |
| `priorityClassName` | PriorityClass protecting the pods from eviction | `""` |
| `topologySpreadConstraints` | Pod topology spread constraints | `[]` |
| `networkPolicy.enabled` | NetworkPolicy for webhook, metrics, and health ports | `true` |
| `networkPolicy.metricsFrom` | Optional ingress peers allowed on the metrics port (health port stays open to kubelet) | `[]` |
| `networkPolicy.egress.enabled` / `networkPolicy.egress.rules` | Optional Egress policy and rules (disabled by default; empty rules deny all egress when enabled) | `false` / `[]` |
| `podMonitor.enabled` | Prometheus Operator `PodMonitor` (`interval`, `path`, `additionalLabels`) | `true` |
| `prometheusRule.enabled` | Alerts for fail-open outage, missing CA bundle, VWC sync errors, owner lookup errors, high latency, deny spikes, ownership conflicts | `true` |
| `certManager.enabled` | Manage TLS via cert-manager (`issuer` + `certificate` + VWC `--cert-manager-inject-ca-from`) | `true` |
| `certManager.issuer.create` / `name` / `kind` | Create self-signed `Issuer`/`ClusterIssuer` or reference an existing one | `true` / `""` / `Issuer` |
| `certManager.certificate.secretName` / `duration` / `renewBefore` | TLS Secret name override (default `<fullname>-tls`) and certificate lifetime knobs | `""` / cert-manager defaults |
| `certManager.certificate.privateKey.algorithm` / `size` | Key algorithm (`ECDSA`/`RSA`/`Ed25519`) and size (omitted for `Ed25519`; `>= 2048` for `RSA`) | `ECDSA` / `256` |
| `tls.secretName` / `tls.caBundle` | External TLS secret + base64 CA, required when `certManager.enabled=false` | `""` |
| `serviceAccount.create` / `name` / `annotations` | Create or reuse a ServiceAccount with optional annotations | `true` / `""` / `{}` |
| `rbac.create` | Create ClusterRole(+Binding) and leader-election Role(+Binding) | `true` |
| `extraArgs` / `extraEnv` | Escape-hatch CLI args and env vars for the webhook container | `[]` |
| `tests.enabled` / `tests.image` | Render a hardened `helm test` TCP connectivity probe | `true` / `docker.io/library/busybox:1.38.0` |

## Validation & render guards

The chart enforces fail-fast checks via [`values.schema.json`](values.schema.json) (`additionalProperties: false`, Go/Prometheus duration regexes, SHA-256 digest format, port/timeout bounds) and template `fail` guards:

- Rejects installs outside `flux-system` unless `config.fluxNamespace` is explicitly set.
- Rejects `config.namespaceLabelValue` without `config.namespaceLabel`.
- Rejects `certManager.enabled=false` without both `tls.secretName` and `tls.caBundle`, `certManager.issuer.create=false` without `certManager.issuer.name`, and `RSA` key sizes `< 2048` (and omits `size` for `Ed25519`).
- Rejects `podDisruptionBudget` setting both `minAvailable` and `maxUnavailable`, or integer `minAvailable >= effectiveMinReplicas` (node-drain deadlock prevention).
- Rejects `autoscaling.minReplicas > autoscaling.maxReplicas` and `rbac.create=true` with `serviceAccount.create=false` and empty `serviceAccount.name`.

Run the full positive and negative chart verification suite from the repository root with `./hack/test-helm-chart.sh` (also executed by `make verify-manifests` and the CI `helm` job).

The ClusterRole rules are fixed (least-privilege, with VWC `update`/`patch` scoped by
`resourceNames` to the managed VWC and leader-election `leases` scoped by a namespaced Role). The
chart ships the real webhook `rules` and `matchConditions` (they are static), byte-identical to what
the controller re-applies via server-side apply: both appliers converge on identical values without
churn.

## TLS without cert-manager

```sh
helm install flux-drift-webhook oci://… -n flux-system \
  --set certManager.enabled=false \
  --set tls.secretName=my-webhook-tls \
  --set tls.caBundle=<base64-CA>
```

## Uninstall

```sh
helm uninstall flux-drift-webhook -n flux-system
```
