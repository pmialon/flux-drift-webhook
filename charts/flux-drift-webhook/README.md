# flux-drift-webhook Helm chart

A Helm chart to install **flux-drift-webhook** — a validating admission webhook that prevents manual
drift on FluxCD-managed resources.

This chart is an **alternative** to the Kustomize manifests under [`deploy/`](../../deploy); pick one.
Both render the same set of resources.

## Prerequisites

- Kubernetes >= 1.30 (CEL `matchConditions` are GA from 1.30; `Chart.yaml` declares `kubeVersion: ">=1.30.0-0"`)
- [cert-manager](https://cert-manager.io) (default TLS path; or bring your own — see below)
- FluxCD installed in the target namespace (`flux-system`)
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

> The release **must** run in the Flux namespace (`flux-system` by default): `--flux-namespace`
> also selects which namespace's service accounts count as Flux controllers, so an install
> elsewhere would make the webhook deny kustomize-/helm-controller in enforce mode. The chart
> **refuses to render** when the release namespace differs from `config.fluxNamespace`
> (default `flux-system`). Custom `service.name` / `fullnameOverride` and `service.port`
> values are forwarded automatically to `--webhook-service-name` and `--webhook-service-port`.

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

Create a `HelmRelease` to deploy the webhook in the `flux-system` namespace (the chart must run there
— the controller pins the webhook Service name):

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
0.2.0 raised the Kubernetes floor to 1.30, 0.3.0 makes the chart refuse rendering outside the Flux
namespace and rejects unknown values keys — and an open-ended `>=` constraint would have Flux apply
that automatically. Widen it deliberately when you have read the release notes —
breaking changes and upgrade steps are tracked in the repository's `CHANGELOG.md`.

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
| `image.repository` | Image repository | `ghcr.io/pmialon/flux-drift-webhook` |
| `image.tag` | Image tag (defaults to chart `appVersion`) | `""` |
| `image.digest` | Pin by digest (`sha256:…`); wins over `tag` | `""` |
| `replicaCount` | Replicas (ignored when `autoscaling.enabled`) | `3` |
| `config.auditOnly` | Audit-only mode (vs enforce) | `false` |
| `config.logEncoding` | `json` or `console` | `json` |
| `config.logLevel` | `trace`/`debug`/`info`/`error` (empty = binary default) | `""` |
| `config.leaderElection.enabled` | Leader election | `true` |
| `config.kubeApiQps` / `kubeApiBurst` | Client rate limits (empty = binary defaults 50/300) | `""` |
| `resources` | Requests/limits (Burstable QoS; no CPU limit on purpose) | requests `25m` / `64Mi`, limit `128Mi` |
| `runtime.gomaxprocs` / `gomemlimit` | Go runtime tuning (couple to `resources`: GOMEMLIMIT must stay below `resources.limits.memory`) | `"1"` / `"100MiB"` |
| `autoscaling.enabled` | HPA (CPU-only) | `true` (min 3 / max 9 / 1200% of the 25m request = 300m per pod) |
| `podDisruptionBudget.enabled` | PDB `minAvailable: 1` | `true` |
| `webhook.failurePolicy` | VWC failurePolicy: `Ignore` fails open on outage, `Fail` blocks writes while down | `Ignore` |
| `webhook.timeoutSeconds` | Admission timeout (1–30s) | `3` |
| `webhook.extraExcludedNamespaces` | Extra namespaces excluded from interception (appended to the built-ins) | `[]` |
| `priorityClassName` | PriorityClass protecting the pods from eviction | `""` |
| `topologySpreadConstraints` | Spread constraints (the default anti-affinity already spreads across hosts) | `[]` |
| `certManager.certificate.duration` / `renewBefore` | Certificate lifetime knobs | cert-manager defaults |
| `networkPolicy.enabled` | Ingress-only NetworkPolicy on the webhook, metrics and health ports | `true` |
| `networkPolicy.metricsFrom` | Optional peers allowed on the metrics/health ports (empty = unrestricted) | `[]` |
| `podMonitor.enabled` | Prometheus Operator PodMonitor | `true` |
| `prometheusRule.enabled` | Alerts for the silent failure modes (fail-open outage, VWC re-apply errors, deny spikes, ownership conflicts) | `true` |
| `certManager.enabled` | Manage TLS via cert-manager (self-signed Issuer + Certificate) | `true` |
| `tls.secretName` / `tls.caBundle` | External TLS secret + CA, required when `certManager.enabled=false` | `""` |
| `service.name` | Webhook Service name — **pinned** to the controller's expectation | `flux-drift-webhook` |
| `serviceAccount.create` / `rbac.create` | Create SA / ClusterRole(+Binding) | `true` |
| `tests.enabled` | Render a `helm test` connectivity probe | `true` |

The ClusterRole rules and the ValidatingWebhookConfiguration name
(`flux-drift-webhook.fluxcd.io`) are fixed — the controller depends on them. The chart ships the
real webhook `rules` and `matchConditions` (they are static), byte-identical to what the controller
re-applies via server-side apply: both appliers converge on the same values, so a GitOps tool
force-applying the chart output cannot wipe the rules the controller owns.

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
