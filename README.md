# flux-drift-webhook

[![CI](https://github.com/pmialon/flux-drift-webhook/actions/workflows/ci.yaml/badge.svg)](https://github.com/pmialon/flux-drift-webhook/actions/workflows/ci.yaml)
[![Go Report Card](https://goreportcard.com/badge/github.com/pmialon/flux-drift-webhook)](https://goreportcard.com/report/github.com/pmialon/flux-drift-webhook)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)
[![release](https://img.shields.io/github/v/release/pmialon/flux-drift-webhook)](https://github.com/pmialon/flux-drift-webhook/releases)

A Kubernetes Validating Admission Webhook that prevents manual drift on FluxCD-managed resources using Server-Side Apply (SSA) for field-level protection.

Inspired by [Google Config Sync's drift prevention](https://cloud.google.com/anthos-config-management/docs/how-to/preventing-local-modifications).

## Features

### Core Capabilities

- **Automatic Protection** — Detects Flux-managed resources via labels and prevents unauthorised modifications
- **Field-Level Protection** — Uses Server-Side Apply (SSA) `managedFields` to allow controllers like HPA/VPA/KEDA to modify fields they own
- **Whole-API Coverage** — A single wildcard rule (`apiGroups`/`apiVersions`/`resources` = `*`, Scope `*`) covers every kind the cluster serves, including CRDs installed later, with the API-group exclusions carried by CEL `matchConditions`. Cluster-scoped Flux-managed objects (Namespaces, CRDs, ClusterRoles) are protected too; delete a Flux-managed namespace by removing it from Git
- **Audit Mode** — Log-only mode for testing before enforcement; would-be denials are still counted in the metrics, so problems are observable from day one
- **Ownership Conflict Detection** — Surfaces resources declared by two different Kustomizations/HelmReleases under the same name and namespace — a common source of incidents at GitOps scale, where the two reconcilers silently overwrite each other. Every ownership flip is counted in `flux_drift_webhook_ownership_conflicts_total{kind, previous_owner, new_owner}`, naming both culprits. In audit mode nothing is blocked, so the misconfiguration becomes visible without disrupting either reconciler
- **Inheritance-Aware** — Ignores derived objects (e.g. `Endpoints`/`EndpointSlice`/`CertificateRequest`) that merely inherit a parent's Flux labels, so control-plane controllers and the garbage collector are never blocked
- **Bypass Mechanisms** — Annotation-based bypass for emergencies and exceptions

### Protection Rules

| Operation | Resource State | Result |
|-----------|---------------|---------|
| **DELETE** | Flux-applied (Flux SSA fieldManager) | ❌ DENY (unless Flux controller, bypass/`reconcile: disabled` annotation, recognised control-plane controller — GC, Job TTL/CronJob, CRD cleanup — or the parent namespace is terminating). Labels inherited only (no Flux fieldManager) → ✅ ALLOW |
| **UPDATE** | Flux-managed | 🔍 Field-level check against the **old** object (SSA, hierarchy-aware, anti-tampering) |
| **CREATE** | With Flux labels | Owner **inventory is authoritative**: id declared → ❌ DENY for non-Flux actors; id absent → ✅ ALLOW (derived). Unreadable inventory → `ownerReference`/system-controller heuristics, else ❌ fail-closed |

All scopes are covered (`Scope: "*"`): cluster-scoped Flux-managed objects (Namespaces, CRDs, ClusterRoles) are protected too.

### Field-Level Protection (SSA)

The webhook uses Server-Side Apply metadata to determine field ownership:

```yaml
# Example: HPA can update .spec.replicas, Flux manages .spec.template
Flux manages:     spec.template, metadata.labels
HPA manages:      spec.replicas

→ HPA updates spec.replicas        ✅ ALLOWED
→ User updates spec.template       ❌ DENIED
```

Four properties make the check robust against real drift:

- The protected set is read from the **old** object's `managedFields` — the API
  server transfers field ownership to the requester *before* validating
  admission runs, so the new object no longer attributes drifted fields to Flux.
- The overlap test is **hierarchy-aware**: editing an entry inside a keyed list
  Flux owns (e.g. `kubectl set image` touching `containers[name="app"]`) is a
  conflict even though the value diff records the list path as a whole.
  Conservatively, any change inside a keyed list Flux partially owns is denied
  (the bypass annotation is the escape hatch).
- Releasing Flux field ownership **without a value change** (wiping
  `metadata.managedFields`, or server-side-applying a reduced config under the
  `kustomize-`/`helm-controller` manager name) is denied
  (`denied_managed_fields_tampered`), as it would disarm the check for every
  later request. Stripping the Flux labels together with the drift in a single
  request is likewise caught — the management gate also evaluates the old
  object's labels.
- Fields the owning Kustomization (`.spec.ignore`, Flux v2.9 DriftIgnoreRules)
  or HelmRelease (`.spec.driftDetection.ignore`) excludes from drift detection
  are **waived** (`allowed_drift_ignored_field`): Flux neither corrects nor
  reapplies them, so a manual edit is allowed. See
  [2c. Ignored Fields](#2c-ignored-fields-specignore--helmreleasespecdriftdetectionignore).

## Architecture

```mermaid
graph TB
    A[API Server<br/>objectSelector pre-filter: Flux labels] -->|Admission Request| B[flux-drift-webhook]
    B --> C{Flux-managed?<br/>old or new labels}
    C -->|No| ALLOW[✅ Allow]
    C -->|Yes| E{Owning Flux<br/>reconciler?}
    E -->|Yes| ALLOW
    E -->|No| F{Bypass or reconcile:disabled<br/>annotation on old object?}
    F -->|Yes| ALLOW
    F -->|No| OP{Operation}
    OP -->|DELETE| G{Being deleted, ns terminating,<br/>system controller,<br/>or no Flux fieldManager?}
    G -->|Yes| ALLOW
    G -->|No| DENY[❌ Deny]
    OP -->|CREATE| H{Declared in<br/>owner inventory?}
    H -->|Yes| DENY
    H -->|Absent: derived| ALLOW
    H -->|Unreadable, no heuristic| DENY
    OP -->|UPDATE| J{Flux-owned field changed,<br/>managedFields tampered,<br/>or bypass introduced?}
    J -->|No| ALLOW
    J -->|Yes| DENY

    K[VWC Controller] -->|Re-apply on a timer| M[VWC: 1 wildcard rule, Scope *<br/>2 entries kustomize/helm<br/>CEL matchConditions exclude<br/>admissionregistration.k8s.io]
```

### Components

- **Webhook Handler** — Processes admission requests and enforces protection rules
- **VWC Controller** — Owns the ValidatingWebhookConfiguration and re-applies it on a timer: two webhook entries (`kustomize.`/`helm.` prefixed), each carrying one wildcard rule, CEL `matchConditions` for the excluded API groups, and an `objectSelector` requiring the corresponding Flux ownership label (`Exists`) — unlabelled objects never round-trip the webhook
- **Metrics Exporter** — Exposes Prometheus metrics for observability

## Prerequisites

- Kubernetes 1.30+ (the webhook rules rely on CEL `matchConditions`, GA since 1.30)
- FluxCD installed in cluster (any version supporting SSA)
- cert-manager for TLS certificate management
- Kustomize 5.4+ for deployment
- Go 1.27.4+ to build from source

### Key Dependencies

| Dependency | Version |
|------------|---------|
| `sigs.k8s.io/controller-runtime` | `v0.25.3` |
| `k8s.io/{api,apimachinery,client-go}` | `v0.37.3` |
| `sigs.k8s.io/structured-merge-diff/v6` | `v6.4.2` |
| `github.com/fluxcd/pkg/runtime` | `v0.124.0` |
| `github.com/spf13/pflag` | `v1.1.0` |

## Quick Start

### Installation

1. **Clone the repository**

```bash
git clone https://github.com/pmialon/flux-drift-webhook.git
cd flux-drift-webhook
```

2. **Build the Docker image**

```bash
make docker-build IMG=<your-registry>/flux-drift-webhook:latest
make docker-push IMG=<your-registry>/flux-drift-webhook:latest
```

3. **Deploy to Kubernetes**

```bash
# Dev environment (audit-only mode)
make deploy-dev

# Production environment (enforce mode — the base default; the overlay adds no
# --audit-only flag, so denials are enforced rather than merely logged)
make deploy-prod
```

### Deploy via Helm (alternative)

A Helm chart is published as an OCI artefact as an alternative to the Kustomize manifests above
(pick one — both render the same resources). Install it into the Flux namespace:

```bash
helm install flux-drift-webhook \
  oci://ghcr.io/pmialon/charts/flux-drift-webhook \
  --version <x.y.z> \
  --namespace flux-system --create-namespace

# Audit-only mode
helm install flux-drift-webhook oci://… -n flux-system --set config.auditOnly=true
```

The chart lives in [`charts/flux-drift-webhook/`](charts/flux-drift-webhook) — see its
[README](charts/flux-drift-webhook/README.md) for the full values reference. It requires cert-manager
(or a bring-your-own CA). By default it installs in `flux-system`; to deploy in a dedicated namespace,
explicitly set `config.fluxNamespace` (e.g. `-n flux-drift-webhook-system --set config.fluxNamespace=flux-system`).

### Verification

```bash
# Check webhook is running
kubectl get pods -n flux-system -l app.kubernetes.io/name=flux-drift-webhook

# View logs
kubectl logs -n flux-system -l app.kubernetes.io/name=flux-drift-webhook

# Check metrics (the Service only exposes the webhook port 443, so target the
# Deployment's pods directly — the PodMonitor scrapes the pod port too)
kubectl port-forward -n flux-system deploy/flux-drift-webhook 8080:8080
curl http://localhost:8080/metrics
```

## Configuration

### CLI Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--version` | `false` | Print build version and commit SHA and exit |
| `--webhook-port` | `9443` | Webhook server port |
| `--metrics-bind-addr` | `:8080` | Metrics endpoint address (also serves pprof when `--enable-pprof=true`) |
| `--health-probe-bind-addr` | `:8081` | Health probe address |
| `--cert-dir` | `/certs` | TLS certificates directory |
| `--audit-only` | `false` | Audit-only mode (log without blocking) |
| `--log-level` | `info` | Log verbosity level (`trace`, `debug`, `info`, `error`) |
| `--log-encoding` | `json` | Log encoding format (`json`, `console`) |
| `--flux-namespace` | `flux-system` | Namespace hosting Flux controllers (env: `FLUX_NAMESPACE`) |
| `--webhook-namespace` | *(`--flux-namespace`)* | Namespace hosting the webhook Service and leader-election Lease (env: `WEBHOOK_NAMESPACE`) |
| `--webhook-name` | `flux-drift-webhook.fluxcd.io` | ValidatingWebhookConfiguration name (env: `WEBHOOK_NAME`) |
| `--vwc-resync-interval` | `5m` | Interval between ValidatingWebhookConfiguration re-applies (env: `VWC_RESYNC_INTERVAL`) |
| `--discovery-interval` | `5m` | **Deprecated** alias for `--vwc-resync-interval` (env: `DISCOVERY_INTERVAL`) |
| `--failure-policy` | `Ignore` | VWC `failurePolicy` (`Ignore` or `Fail`; env: `FAILURE_POLICY`) |
| `--webhook-timeout` | `3` | VWC `timeoutSeconds` (1–30) |
| `--extra-excluded-namespaces` | *(empty)* | CSV of extra namespaces excluded from interception (env: `EXTRA_EXCLUDED_NAMESPACES`) |
| `--namespace-label` | *(empty)* | Optional: namespace label key to filter webhook scope |
| `--namespace-label-value` | *(empty)* | Optional: required namespace label value (needs `--namespace-label`) |
| `--namespace-fetch-timeout` | `2s` | Timeout for namespace label lookups |
| `--system-controller-sas` | *(empty)* | Extra control-plane identities (CSV of `namespace:name` SA shorthands or full `system:` usernames) allowed to CREATE Flux-labelled derived resources and DELETE Flux-applied resources; merged with built-in defaults (env: `SYSTEM_CONTROLLER_SAS`) |
| `--enable-pprof` | `false` | Expose `/debug/pprof/*` handlers on the metrics server port (disabled by default; env: `ENABLE_PPROF`) |
| `--default-reconciler-sa` | `flux-reconciler` | CSV of fallback reconciler SA names accepted in the owning namespace when `.spec.serviceAccountName` is unset or the owner is unreadable; set to `""` to disable fallback (env: `DEFAULT_RECONCILER_SA`) |
| `--webhook-service-name` | `flux-drift-webhook` | Name of the backing Kubernetes Service referenced in the VWC (env: `WEBHOOK_SERVICE_NAME`) |
| `--webhook-service-port` | `443` | Port of the backing Kubernetes Service referenced in the VWC (1–65535; env: `WEBHOOK_SERVICE_PORT`) |
| `--cert-manager-inject-ca-from` | *(empty)* | Optional `cert-manager.io/inject-ca-from` annotation (`<ns>/<cert>`) applied to the VWC so recreated VWCs self-heal `caBundle` (env: `CERT_MANAGER_INJECT_CA_FROM`) |
| `--allow-dry-run` | `false` | Allow server-side dry-run requests (`kubectl diff` / `flux diff`) with warnings instead of denying (env: `ALLOW_DRY_RUN`) |
| `--shutdown-delay` | `3s` | Grace period after SIGTERM while `/readyz` reports unready so endpoints drain before stopping the manager (env: `SHUTDOWN_DELAY`) |
| `--enable-leader-election` | `false` | Enable leader election (the deploy overlays set this `true`) |
| `--leader-election-lease-duration` | `35s` | Interval non-leader candidates wait before force-acquiring leadership |
| `--leader-election-renew-deadline` | `30s` | Duration the leader retries refreshing leadership before giving up |
| `--leader-election-retry-period` | `5s` | Duration clients wait between leader-election attempts |
| `--leader-election-release-on-cancel` | `true` | Whether the leader steps down voluntarily on shutdown |
| `--kube-api-qps` | `50` | Maximum queries-per-second of requests to the Kubernetes API |
| `--kube-api-burst` | `300` | Maximum burst queries-per-second of requests to the Kubernetes API |

The manager is built on [`github.com/fluxcd/pkg/runtime`](https://github.com/fluxcd/pkg/runtime)
option structs (logger, leader election, pprof, probes, events) with `spf13/pflag`. Leader
election is opt-in (only the leader updates the VWC); pprof is disabled by default
(`--enable-pprof=true` exposes it on the metrics port); Kubernetes Events are emitted on the VWC controller.

### Environment Variables

Override defaults via environment variables (CLI flags take precedence):

- `FLUX_NAMESPACE` — Override Flux namespace
- `WEBHOOK_NAMESPACE` — Override the webhook Service / leader-election Lease namespace (defaults to `FLUX_NAMESPACE`)
- `WEBHOOK_NAME` — Override ValidatingWebhookConfiguration name
- `WEBHOOK_SERVICE_NAME` / `WEBHOOK_SERVICE_PORT` — Override the VWC backing Service name / port
- `CERT_MANAGER_INJECT_CA_FROM` — Set `cert-manager.io/inject-ca-from` (`<ns>/<cert>`) on the VWC
- `VWC_RESYNC_INTERVAL` — Override the ValidatingWebhookConfiguration resync interval (`DISCOVERY_INTERVAL` is the deprecated alias)
- `FAILURE_POLICY` / `EXTRA_EXCLUDED_NAMESPACES` — Override VWC `failurePolicy` and extra excluded namespaces
- `SYSTEM_CONTROLLER_SAS` — Extra control-plane identities (CSV of `namespace:name` or full `system:` usernames) allowed to CREATE derived resources and DELETE Flux-applied ones
- `ENABLE_PPROF` — Set to `true` to expose `/debug/pprof/*` on the metrics port (default `false`)
- `DEFAULT_RECONCILER_SA` — Override or disable (`""`) the multi-tenant fallback reconciler SA list (default `flux-reconciler`)
- `ALLOW_DRY_RUN` — Set to `true` to allow server-side dry-run requests with warnings (default `false`)
- `SHUTDOWN_DELAY` — Grace period after SIGTERM while `/readyz` reports unready (default `3s`)

### Bypass Mechanisms

#### 1. The Owning Flux Controller (Automatic)

Requests from the matching core Flux reconciler in the Flux namespace are allowed:
- `kustomize-controller` (for Kustomization-owned resources)
- `helm-controller` (for HelmRelease-owned resources)

Non-reconciling Flux controllers (`source-controller`, `notification-controller`,
`image-reflector-controller`, `image-automation-controller`) do not bypass drift
prevention on managed workloads.

Ownership is checked, not just identity: a Flux controller acting on a resource
whose labels name a *different* owner is denied (`denied_wrong_flux_controller`),
unless the existing resource carries `fluxcd.io/drift-prevention-bypass: disabled`
or (for Kustomization-owned resources) `kustomize.toolkit.fluxcd.io/reconcile: disabled`
to enable a deliberate hand-off — see [Ownership Conflict Detection](#core-capabilities).
Initial adoption of an unlabelled resource by Flux is allowed without recording a
conflict.

In **multi-tenant** setups Flux reconciles via an impersonated per-tenant service
account. The webhook resolves the legitimate identity dynamically: it reads
`.spec.serviceAccountName` from the owning Kustomization/HelmRelease and accepts
`system:serviceaccount:<owner-ns>:<that-sa>`. If the owner cannot be read or sets
no service account, it falls back to `--default-reconciler-sa` (default
`flux-reconciler`; set to `""` to disable fallback completely) — accepted **only
in the owner's namespace** (the namespace carried by the object's Flux labels), so
a look-alike service account in any other namespace does not qualify.

#### 2. Bypass Annotation

Add the annotation **via Git** to resources that need manual intervention — Flux
applies it on the next reconcile, after which manual changes are allowed. A
non-Flux UPDATE that introduces the annotation directly on a Flux-applied
object is denied (`denied_bypass_annotation_added`): otherwise adding it would
never conflict with the Flux field set, and the *next* request would be waved
through (two-step bypass).

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: my-app
  annotations:
    fluxcd.io/drift-prevention-bypass: disabled
  labels:
    kustomize.toolkit.fluxcd.io/name: my-app
    kustomize.toolkit.fluxcd.io/namespace: flux-system
```

#### 2b. Reconcile Disabled (abandonment)

`kustomize.toolkit.fluxcd.io/reconcile: disabled` on the existing object is
honoured as a bypass (`allowed_reconcile_disabled`): kustomize-controller skips
such objects entirely, so drift prevention on them would be incoherent. To
un-manage a resource without deleting it, apply that annotation (plus
`kustomize.toolkit.fluxcd.io/prune: disabled` if you will remove it from Git)
**via Git**, wait for Flux to reconcile, then manage it freely. Introducing the
annotation directly is denied like the bypass annotation; HelmRelease-owned
objects are unaffected (helm-controller has no per-object equivalent).

#### 2c. Ignored Fields (`.spec.ignore` & `HelmRelease.spec.driftDetection.ignore`)

When the owning **Kustomization** excludes fields from drift detection with
`.spec.ignore` (Flux v2.9 [DriftIgnoreRules](https://fluxcd.io/flux/components/kustomize/kustomizations/#drift-detection))
or the owning **HelmRelease** excludes fields with `.spec.driftDetection.ignore`,
the webhook waives an UPDATE whose conflicting fields are all covered
(`allowed_drift_ignored_field`) — Flux would not correct those fields, so blocking
a manual edit would be incoherent (the same rationale as `reconcile: disabled`).

```yaml
# Kustomization owning the Deployment (or HelmRelease under spec.driftDetection.ignore)
spec:
  ignore:
    - paths: ["/spec/replicas"]        # let an HPA/operator own replicas
      target:                          # optional; omit to match all owned objects
        kind: Deployment
        labelSelector: "app=web"
```

Each rule's `paths` are RFC 6901 JSON pointers; the optional `target` Selector
(`group`/`version`/`kind`/`name`/`namespace` as anchored regexes, plus
`labelSelector`/`annotationSelector`) is matched against the object, mirroring
Flux's own selector semantics. The owning Kustomization or HelmRelease is read
from the cache only when an edit would otherwise be denied — **no new RBAC**
(the existing get/list/watch on `kustomizations` and `helmreleases` suffices).
Fail-closed: an unreadable owner or a malformed matching rule waives nothing.

**Limitation:** the value diff is schema-blind and records a keyed-list/array edit
as the whole list path, so an ignore pointer that descends into an array index or
keyed-list member (e.g. `/spec/template/spec/containers/0/image`) does **not**
waive — use a pointer at or above the list path (`/spec/template/spec/containers`).

#### 3. Resource Being Deleted

Resources with their own `deletionTimestamp` are allowed (already in deletion
process — `allowed_deletion_in_progress`).

A DELETE is also allowed when the resource's **parent namespace is terminating**
(`allowed_namespace_terminating`). During namespace teardown the kube
`namespace-controller` issues a direct DELETE on every finalizer-free child, so
the child never gets its own `deletionTimestamp`; blocking these cannot prevent
drift (the namespace is already gone) and would only wedge the namespace in
`Terminating`. The signal is the parent namespace's `deletionTimestamp`, which a
single manual child DELETE cannot fabricate — live-namespace protection is
unchanged. Fail-closed if the namespace cannot be read.

#### 4. Derived / Inherited-Label Resources

The webhook treats a resource as Flux-managed only when Flux actually applied it,
proven by a Flux `fieldManager` in `.metadata.managedFields` — **not** by the mere
presence of a Flux label, which Kubernetes copies onto derived child objects.

- **DELETE / UPDATE**: a resource carrying Flux labels but no Flux `fieldManager`
  (e.g. an `Endpoints`/`EndpointSlice` that inherited its parent `Service`'s labels)
  is allowed (`allowed_no_flux_managed_fields`).
- **CREATE**: `managedFields` are not yet populated. The owning
  Kustomization/HelmRelease `.status.inventory` is consulted **first** and is
  authoritative when readable: an id (`<namespace>_<name>_<group>_<kind>`) that
  **is** declared in it is denied for every non-Flux actor — **regardless of any
  `ownerReference` or requester identity**, since the API server does not
  validate `ownerReferences` on CREATE and a forged controller reference must
  not enable squatting. An id that is **absent** identifies a derived object
  (e.g. an operator-generated `VMServiceScrape` from a Flux-applied
  `ServiceMonitor`) and is allowed (`allowed_not_in_owner_inventory`). Two
  heuristics cover the cases the inventory cannot:
  - a **controller `ownerReference`** (`allowed_owned_resource`) — covers
    `EndpointSlice`→`Service`, `CertificateRequest`→`Certificate`, and any operator's
    owned children, including cert-manager (outside `kube-system`);
  - a **recognised control-plane controller** (`allowed_system_controller`) — covers
    classic `Endpoints`, which carry no `ownerReference`. Configurable via
    `--system-controller-sas` / `SYSTEM_CONTROLLER_SAS` (CSV of `namespace:name`
    SA shorthands or full `system:` usernames — the defaults include
    `system:apiserver` for CRD-finalizer cleanup and `system:kube-controller-manager`
    for KCM without `--use-service-account-credentials`).

  When the inventory cannot be read and neither heuristic matches, the CREATE
  fails closed with the distinct reason `denied_create_inventory_unavailable`,
  so owner/cache trouble is distinguishable from genuine squats.

```yaml
# An EndpointSlice created by the endpointslice-controller inherits the Service's
# Flux label and is owned by the Service — it is NOT directly Flux-managed:
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata:
  name: my-app-xyz
  labels:
    kustomize.toolkit.fluxcd.io/name: my-app          # inherited from the Service
    endpointslice.kubernetes.io/managed-by: endpointslice-controller.k8s.io
  ownerReferences:
    - apiVersion: v1
      kind: Service
      name: my-app
      controller: true                                 # → allowed_owned_resource
```

#### 5. Sub-resources

Requests for a sub-resource (`status`, `scale`, …) are allowed
(`allowed_subresource`) — they do not carry the parent object needed for drift
evaluation.

#### 6. Excluded API groups

Requests targeting `admissionregistration.k8s.io` are always allowed
(`allowed_excluded_group`). The webhook must never guard its own configuration:
a `ValidatingWebhookConfiguration` deployed *by Flux* carries Flux labels and a
Flux `fieldManager`, so guarding it would deny every write to it — including the
one needed to repair it.

## Protection Scope and Limits

Namespaces excluded from interception — nothing in them is ever drift-protected:

- `kube-system`, `kube-public`, `kube-node-lease` — mutating control-plane objects mid-request
  is a cluster-stability risk, and their controllers legitimately rewrite Flux-labelled
  derivatives (Endpoints, EndpointSlices).
- **The webhook's own namespace and the Flux namespace** (`flux-system` by default; both
  namespaces when deployed into a dedicated namespace with `--webhook-namespace`) — self-deadlock
  avoidance: the webhook, its certificates and its configuration must stay repairable even when the
  webhook misbehaves. Consequence worth knowing: **Flux's own custom resources (Kustomizations,
  HelmReleases, GitRepositories…) in the Flux namespace are NOT drift-protected** — `kubectl edit`
  of a Kustomization path, `flux suspend`, or deleting a source remains possible.
  Compensating controls: Flux's own drift correction re-applies what Git declares, RBAC on the
  Flux CRs, and API audit logging. The chart can *extend* the exclusions
  (`webhook.extraExcludedNamespaces`) but not shrink the built-ins.
- The `admissionregistration.k8s.io` API group is never guarded (in the CEL matchConditions
  *and* independently in the handler), so the webhook cannot lock itself out of its own
  configuration.

Also out of scope: sub-resources (`status`, `scale` — an autoscaler writing through the scale
sub-resource is always allowed) and anything without a Flux ownership label (the API server
does not even forward it).

## Rolling Out Enforcement

Audit first, enforce once the audit stream is clean:

1. **Deploy audit-only** (`deploy/overlays/dev`, or `config.auditOnly=true`): every would-deny
   is logged and counted, nothing is blocked.
2. **Soak** for at least one full reconciliation cycle of every Kustomization/HelmRelease
   (typically a few days), watching denied decisions:
   ```promql
   sum by (decision) (rate(flux_drift_webhook_requests_total{decision=~"denied_.*"}[1h]))
   ```
3. **Triage each `denied_*` reason** before flipping:
   - `denied_update_flux_managed_fields` / `denied_delete_flux_managed` — genuine drift, or an
     automation (HPA on a Flux-declared `.spec.replicas`?) fighting Flux. Fix the manifest
     (stop declaring the field) or add the field to `Kustomization.spec.ignore` /
     `HelmRelease.spec.driftDetection.ignore`.
   - `denied_wrong_flux_controller` — two reconcilers own the same object; give it one owner
     (see `flux_drift_webhook_ownership_conflicts_total` for the pair).
   - `denied_create_inventory_unavailable` — the webhook cannot read the owning
     Kustomization/HelmRelease: RBAC, cache sync, or genuinely missing owner. Check
     `flux_drift_webhook_owner_lookup_errors_total`. Enforcing with these present will break
     legitimate derived-object creation.
   - `denied_bypass_annotation_added` — someone attempting a manual bypass; expected to stay.
4. **Flip to enforce** (`deploy/overlays/prod`, or `config.auditOnly=false`) and keep the
   shipped PrometheusRule alerts active — `FluxDriftWebhookDown` is your fail-open signal.

The full decision-reason reference lives in [AGENTS.md](AGENTS.md) (Prometheus Metrics
section); the machine-readable list is `webhook.AllDecisionReasons`.

## Monitoring

### Prometheus Metrics

The webhook exposes metrics on `:8080/metrics`:

| Metric | Type | Description |
|--------|------|-------------|
| `flux_drift_webhook_requests_total` | Counter | Total admission requests by operation and decision |
| `flux_drift_webhook_denials_total` | Counter | Total denied requests by operation and kind |
| `flux_drift_webhook_ownership_conflicts_total` | Counter | Dual/multiple ownership conflicts by kind and the conflicting Flux owners (`previous_owner`/`new_owner`) |
| `flux_drift_webhook_latency_seconds` | Histogram | Request processing latency |
| `flux_drift_webhook_config_updates_total` | Counter | ValidatingWebhookConfiguration updates (`status="success"|"error"`, pre-initialized) |
| `flux_drift_webhook_config_sync_success` | Gauge | Whether the last VWC reconciliation succeeded (`1`) or failed (`0`) |
| `flux_drift_webhook_vwc_cabundle_valid` | Gauge | Whether every VWC entry currently carries a non-empty `caBundle` (`1`) or not (`0`) |
| `flux_drift_webhook_owner_lookup_errors_total` | Counter | Failed reads of the owning Kustomization/HelmRelease (the root cause behind fail-closed CREATE denials and lost drift-ignore waivers) |

### Example Prometheus Queries

```promql
# Request rate by decision
rate(flux_drift_webhook_requests_total[5m])

# Denial rate
rate(flux_drift_webhook_denials_total[5m])

# Dual/multiple ownership: which Flux owners are fighting, by resource kind
sum by (kind, previous_owner, new_owner) (
  increase(flux_drift_webhook_ownership_conflicts_total[1h])
)

# P95 latency
histogram_quantile(0.95, rate(flux_drift_webhook_latency_seconds_bucket[5m]))
```

### Shipped Alerts (PrometheusRule)

The webhook's designed failure mode is **silence**: `failurePolicy: Ignore` means an outage
simply stops denying, with no user-visible symptom. `deploy/base` therefore ships a
`PrometheusRule` (and the chart renders one when `prometheusRule.enabled=true`, the default)
alongside the PodMonitor:

| Alert | Severity | Fires when |
|-------|----------|-----------|
| `FluxDriftWebhookDown` | critical | No healthy scrape target for 15m — pods gone, PodMonitor deleted or scrape blocked. This is the fail-open window. |
| `FluxDriftWebhookCABundleMissing` | critical | `flux_drift_webhook_vwc_cabundle_valid == 0` for 5m — API server TLS calls fail open under `failurePolicy: Ignore` |
| `FluxDriftWebhookConfigUpdateFailing` | critical | The ValidatingWebhookConfiguration re-apply has been failing for 10m (protection may be disarmed) |
| `FluxDriftWebhookOwnerLookupErrors` | warning | Sustained failures reading owning Kustomization/HelmRelease objects (`owner_lookup_errors_total`) |
| `FluxDriftWebhookHighLatency` | warning | P99 admission latency exceeds 2s for 5m (approaching the 3s VWC fail-open timeout) |
| `FluxDriftWebhookDenySpike` | warning | Sustained denial rate above 1 req/s for 10m (something is fighting drift prevention) |
| `FluxDriftWebhookOwnershipConflict` | warning | Two Flux reconcilers are flipping ownership of the same resource |

Both manifests require the Prometheus Operator CRDs (PodMonitor, PrometheusRule). The
NetworkPolicy shipped in the base and the chart allows ingress to the metrics port so the
scrape actually works; the chart can restrict the allowed peers via `networkPolicy.metricsFrom`
and optionally enforce `networkPolicy.egress`.

### Health Endpoints

- `/healthz` — Liveness probe
- `/readyz` — Readiness probe. Green only once **both** the TLS listener is serving (`webhook-server`) and the informer caches have completed their initial sync (`cache-sync`), and flips unready immediately on `SIGTERM` (`shutting-down`) for `--shutdown-delay` (default `3s`) so endpoints drain before the TLS listener stops.

### Resource Sizing

The webhook's informer caches are cluster-wide, so memory grows with the GitOps estate — every
Namespace, every Kustomization/HelmRelease (whose `.status.inventory` enumerates each object Flux
manages). To keep that footprint bounded, the cache stores only what the handler reads:
Kustomizations/HelmReleases are stripped to `.spec.serviceAccountName`, `.spec.ignore`,
`.spec.driftDetection` and `.status.inventory` (dropping large annotations like
`last-applied-configuration`); Namespaces are watched metadata-only; `managedFields` never enter
the cache.

The shipped defaults (`requests.memory: 64Mi`, `limits.memory: 128Mi`, `GOMEMLIMIT=100MiB`) are
sized for clusters up to a few thousand namespaces and a few hundred Kustomizations with
moderate inventories. On larger estates — very large inventories are the dominant term — raise
`resources.limits.memory` **and** `runtime.gomemlimit` together (keep GOMEMLIMIT ~25Mi below the
limit; see the comment in the chart's `values.yaml`), and watch the pods' RSS after rollout. An
OOM-killed webhook fails open silently (`failurePolicy: Ignore`), which is exactly what the
`FluxDriftWebhookDown` alert exists to catch.

## Development

### Project Structure

```
flux-drift-webhook/
├── cmd/webhook/              # Main entry point & CLI/drain/readiness tests
├── internal/
│   ├── config/              # Shared constants, identities & namespace exclusions
│   ├── controller/          # VWC controller + envtest VWC & live TLS admission suites
│   ├── metrics/             # Prometheus collectors & PrometheusRule alert contract tests
│   └── webhook/             # Core webhook logic
│       ├── handler.go       # Admission handler
│       ├── fields.go        # SSA field protection & value diff
│       ├── ignore.go        # Kustomization .spec.ignore & HelmRelease .spec.driftDetection.ignore
│       ├── cache.go         # Cache diet (StripOwnerForCache, metadata-only Namespaces)
│       ├── reasons.go       # Decision-label contract constants
│       ├── auth.go          # Flux & system-controller identity matching
│       ├── labels.go        # Label & bypass detection
│       └── fuzz_test.go     # 8 native Go fuzz targets
├── charts/flux-drift-webhook/ # Official OCI Helm chart + JSON schema
├── deploy/
│   ├── base/                # Kustomize base
│   └── overlays/            # Environment overlays
│       ├── dev/             # Audit-only mode
│       └── prod/            # Enforce mode (no --audit-only patch)
├── hack/
│   ├── boilerplate.go.txt   # Apache-2.0 header template (enforced by goheader)
│   └── test-helm-chart.sh   # Positive + negative Helm chart & schema test suite
├── e2e/                     # E2E suites (audit, enforce, live Helm install) & vendored manifests
└── .dockerignore
```

### Building from Source

```bash
# Install dependencies
go mod download

# Build binary
make build

# Run tests
make test

# Run linter
make lint

# Verify everything (fmt, vet, tidy, generate, lint, structure, build, test,
# kubeconform manifests, and a clean-tree check)
make verify

# Full local CI (verify + docker build + envtest integration + fuzz smoke test + kind e2e)
make ci
```

### Running Tests

The suite has five tiers:

1. **CGO-free stdlib unit tests & alert contract** (`make test`) — run on any host; covers all
   packages (`cmd/webhook`, `internal/config`, `internal/controller`, `internal/metrics`,
   `internal/webhook`), exercises the fuzz seed corpora, verifies the 26-reason decision-label
   contract (`TestDecisionLabelContract`), and validates the 7 shipped `PrometheusRule` alerts
   against registered collectors and Helm chart parity (`TestPrometheusRuleAlertContract`).
   `make test-race` adds the race detector (requires CGO).
2. **Manifest & Helm positive/negative verification** (`make verify-manifests` /
   `./hack/test-helm-chart.sh`) — validates Kustomize overlays with `kubeconform` plus 12 positive
   Helm renders (default, dev/prod, BYO-TLS, ClusterIssuer, Ed25519/RSA, dedicated namespace,
   egress, PDB, `test-connection`) and 13 negative JSON-schema/render-guard failure assertions.
3. **Native Go fuzz targets** (`make fuzz-smoketest`) — smoke run over all 8 fuzz targets in
   `internal/webhook/fuzz_test.go`.
4. **Envtest integration suite** (`make test-integration`) — Go tests behind the
   `//go:build integration` tag running against a real kube-apiserver (matrixed on Kubernetes
   1.30.3 and 1.37.0 in CI), covering VWC SSA/CEL and live TLS `AdmissionReview` end-to-end flows.
5. **Kind E2E suite** (`make test-e2e`) — spins up a kind cluster with vendored cert-manager,
   Prometheus Operator CRDs, Flux, and podinfo; runs the audit suite, the enforce suite
   (`E1`–`E16`, `H1`–`H5`), and a live `helm upgrade --install` + `helm test`.

```bash
# Unit tests (CGO-free; runs the fuzz seed corpora and alert contract)
make test-unit

# Unit tests with the race detector (requires CGO)
make test-race

# Manifests + Helm chart positive/negative test suite
make verify-manifests

# Integration tests (envtest — real apiserver via setup-envtest)
make test-integration

# Fuzz smoke test (all 8 targets)
make fuzz-smoketest

# E2E tests (requires kind)
make test-e2e

# Coverage report
make coverage
```

> **Note:** the envtest kube-apiserver/etcd assets are fetched from an external GitHub index (not
> the module proxy), so `make test-integration` needs network access or pre-seeded assets.
> GitHub-hosted CI runners have that access, so it runs as an automatic gate.

### Local Development

```bash
# Run webhook locally (requires kubeconfig)
go run ./cmd/webhook --audit-only=true --log-encoding=console

# Build and load into kind cluster
kind create cluster --name webhook-dev
make docker-build IMG=flux-drift-webhook:dev
kind load docker-image flux-drift-webhook:dev --name webhook-dev
make deploy-dev
```

### CI Pipeline

The GitHub Actions CI workflow (`.github/workflows/ci.yaml`) runs the following gates on every pull
request and push to `main`:

- `lint` — `golangci-lint` (including `gosec`, `goheader`, `revive`, `gocyclo`)
- `test` — `go vet`, unit tests with `-race` + coverage, and `govulncheck`
- `verify-codegen` — confirms `go fmt`/`go vet`/`go mod tidy`/`go generate` leave the tree clean
- `fuzz` — smoke run of all 8 native Go fuzz targets
- `integration` — envtest integration suite (matrixed on Kubernetes 1.30.3 and 1.37.0)
- `manifests` — `kubeconform` validation of the Kustomize overlays
- `helm` — `helm lint` plus `helm template | kubeconform` (default, dev/prod, BYO-TLS, dedicated namespace)
- `e2e` — kind cluster end-to-end suite (audit + enforce + live Helm install and `helm test`)
- `build` — multi-arch container image build (no push)

Weekly post-release scans run via `.github/workflows/scan.yaml` (Trivy on the published `:latest`
image and `govulncheck` on `main`). Releases are cut by `.github/workflows/release.yaml` on `v*`
tags: gated by tests + `govulncheck` + `helm lint`, publishing a cosign-signed multi-arch image to
`ghcr.io/pmialon/flux-drift-webhook` (with SBOM and SLSA Build Level 3 provenance), a cosign-signed
OCI Helm chart, and a GitHub release with signed checksums (see [`SECURITY.md`](SECURITY.md)).

## Troubleshooting

<details>
<summary>Webhook denies legitimate controller updates (HPA, VPA, KEDA)</summary>

**Cause**: The controller's `managedFields` may not be correctly registered.

**Solution**:
1. Check if the controller uses Server-Side Apply (SSA)
2. Verify `managedFields` in the resource:
   ```bash
   kubectl get deployment <name> -n <namespace> -o yaml | grep -A 20 managedFields
   ```
3. If the controller does **not** use SSA, the webhook cannot attribute its change
   and will deny it. Exclude the field via the owning Kustomization's
   `.spec.ignore` or HelmRelease's `.spec.driftDetection.ignore` (see
   [2c](#2c-ignored-fields-specignore--helmreleasespecdriftdetectionignore)), or use the bypass
   annotation. Allowlisting such controllers on UPDATE is a
   [future improvement](#future-improvements).
</details>

<details>
<summary>ValidatingWebhookConfiguration rules are empty</summary>

**Cause**: the VWC controller has not applied yet, or the apply failed. The rules
are static (one wildcard rule per entry), so an empty rule list means the apply
never landed rather than a discovery problem.

**Solution**:
1. Check webhook logs:
   ```bash
   kubectl logs -n flux-system -l app.kubernetes.io/name=flux-drift-webhook
   ```
2. Check `flux_drift_webhook_config_updates_total{status="error"}`
3. Verify RBAC permissions on `validatingwebhookconfigurations`
4. Manually trigger reconciliation by restarting the pod
</details>

<details>
<summary>Webhook denies all requests with timeout</summary>

**Cause**: Certificate issues or webhook service unreachable.

**Solution**:
1. Check cert-manager Certificate status:
   ```bash
   kubectl get certificate -n flux-system flux-drift-webhook
   ```
2. Verify webhook Service and Endpoints:
   ```bash
   kubectl get svc,endpoints -n flux-system flux-drift-webhook
   ```
3. Check webhook pod status and logs
</details>

<details>
<summary>How to temporarily disable the webhook</summary>

**Solution** — two procedures that actually hold:

```bash
# Preferred: switch to audit mode — denials stop, observability continues.
# (Kustomize: apply the dev overlay; Helm: --set config.auditOnly=true.)
kubectl -n flux-system patch deployment flux-drift-webhook --type=json   -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--audit-only=true"}]'

# Or: scale to zero. This works as-is even with the HPA enabled — Kubernetes
# HPAs treat replicas=0 as "implicitly disabled for maintenance" and stop
# adjusting the target until you scale it back up. With the pods gone,
# failurePolicy Ignore fails open.
kubectl scale deployment flux-drift-webhook -n flux-system --replicas=0
```

Do **not** `kubectl delete validatingwebhookconfiguration` to disable it: the
controller watches Delete events on its own VWC and recreates it within
seconds (fail-open until the manifest's cert-manager annotation is reapplied,
with a `ConfigRecreated` Warning Event) — deleting disables nothing and only
costs you the caBundle.
</details>

## Changelog

See [CHANGELOG.md](CHANGELOG.md) — breaking changes and upgrade notes are called out per release.

## Roadmap

### Shipped (v0.2.0 – v0.4.x)

- [x] Core drift prevention logic (Kustomization + HelmRelease, SSA & classic Helm 3 updates)
- [x] Field-level protection using SSA `managedFields`, hierarchy-aware, `int64`-exact
- [x] Whole-API coverage via a wildcard rule + CEL `matchConditions`
- [x] CREATE protection driven by the owner `.status.inventory` (squat veto)
- [x] Multi-tenant identity resolution via the owner's `.spec.serviceAccountName`
- [x] Waiver for fields excluded via `Kustomization.spec.ignore` and `HelmRelease.spec.driftDetection.ignore`
- [x] `managedFields` tampering, spoofed Flux `fieldManager`, and two-step bypass guards
- [x] Server-side dry-run awareness (`--allow-dry-run`, zero false alert counters)
- [x] Control-plane allowlist for derived-resource CREATE and lifecycle DELETE (`--system-controller-sas`)
- [x] Namespace-teardown cascade handling
- [x] Readiness gated on TLS listener, informer cache sync, and graceful `SIGTERM` drain (`--shutdown-delay`)
- [x] Dedicated-namespace webhook deployment (`--webhook-namespace`)
- [x] Prometheus metrics & 7 shipped `PrometheusRule` alerts, including CA-bundle and ownership-conflict detection
- [x] Audit mode, bypass annotation, and `reconcile: disabled`
- [x] Signed multi-arch images, SLSA Level 3 provenance, signed OCI Helm chart, and weekly CVE scans

### Future Improvements

Planned enhancements:

- **Allowlisting non-SSA controllers on UPDATE** — the existing
  `--system-controller-sas` allowlist covers CREATE of derived resources and
  lifecycle DELETE only. A controller that mutates a Flux-owned field *without*
  using Server-Side Apply is still denied, because there is no `managedFields`
  entry to attribute the change to. Today the answer is `.spec.ignore` /
  `HelmRelease.spec.driftDetection.ignore` on the owning Flux resource, or the
  bypass annotation.
- **Per-resource field exclusion** — `.spec.ignore` and
  `HelmRelease.spec.driftDetection.ignore` already exclude fields at the owner
  level; an annotation on an individual resource would allow fine-grained
  exceptions without editing the owning Kustomization or HelmRelease.
- **Ignore pointers inside keyed lists** — the value diff is schema-blind and
  collapses a keyed-list edit to the list path, so an ignore pointer such as
  `/spec/template/spec/containers/0/image` does not waive. Making the diff
  schema-aware would lift that restriction.
- **Webhook configuration policies** — declarative configuration via CRDs.

## Contributing

Contributions are welcome! Please read the following before contributing:

1. **Code Style** — Follow conventions in [AGENTS.md](AGENTS.md)
2. **Testing** — All new features must include unit tests
3. **Documentation** — Update README and relevant docs
4. **Commit Messages** — Use [Conventional Commits](https://www.conventionalcommits.org/) (`type(scope): subject`)

### Development Workflow

```bash
# Create feature branch
git checkout -b feat/my-feature

# Make changes and test
make verify
make test

# Commit with a signed-off semantic message (see CONTRIBUTING.md)
git commit -s -m "feat(handler): add support for custom annotations"

# Push and open a pull request
git push origin feat/my-feature
```

## Documentation

- [DEVELOPMENT.md](DEVELOPMENT.md) — Local build, test and deploy workflow
- [CONTRIBUTING.md](CONTRIBUTING.md) — Contribution guidelines, DCO sign-off and commit conventions
- [AGENTS.md](AGENTS.md) — AI assistant guidance, architecture, configuration and conventions (`CLAUDE.md` symlinks here)

## Related Projects

- [FluxCD](https://fluxcd.io/) — GitOps toolkit for Kubernetes
- [Google Config Sync](https://cloud.google.com/anthos-config-management/docs/config-sync-overview) — Inspiration for drift prevention
- [Kyverno](https://kyverno.io/) — Policy engine for Kubernetes
- [OPA Gatekeeper](https://open-policy-agent.github.io/gatekeeper/) — Policy controller

## License

Apache License 2.0 - see [LICENSE](LICENSE) for details.

## Support

- **Issues** — Report bugs or request features via [GitHub Issues](https://github.com/pmialon/flux-drift-webhook/issues)
- **Discussions** — Ask questions via [GitHub Discussions](https://github.com/pmialon/flux-drift-webhook/discussions)
- **Security** — Report vulnerabilities privately per [SECURITY.md](SECURITY.md)

<hr>

**Made with ❤️ for the FluxCD community**
