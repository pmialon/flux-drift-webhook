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
- **Whole-API Coverage** — A single wildcard rule (`apiGroups`/`apiVersions`/`resources` = `*`, Scope `*`, plus the `status` and `finalize` sub-resources when they carry metadata changes) covers every kind the cluster serves, including CRDs installed later, with the API-group exclusions carried by CEL `matchConditions`. Cluster-scoped Flux-managed objects (Namespaces, CRDs, ClusterRoles) are protected too; delete a Flux-managed namespace by removing it from Git
- **Audit Mode** — Log-only mode for testing before enforcement; would-be denials are still counted in the metrics, so problems are observable from day one
- **Ownership Conflict Detection** — Surfaces resources declared by two different Kustomizations/HelmReleases under the same name and namespace — a common source of incidents at GitOps scale, where the two reconcilers silently overwrite each other. Every ownership flip is counted in `flux_drift_webhook_ownership_conflicts_total{kind, previous_owner, new_owner}`, naming both culprits. In audit mode nothing is blocked, so the misconfiguration becomes visible without disrupting either reconciler
- **Inheritance-Aware** — Ignores derived objects (e.g. `Endpoints`/`EndpointSlice`/`CertificateRequest`) that merely inherit a parent's Flux labels, so control-plane controllers and the garbage collector are never blocked
- **Bypass Mechanisms** — Annotation-based bypass for emergencies and exceptions

### Protection Rules

| Operation | Resource State | Result |
|-----------|---------------|---------|
| **DELETE** | Flux-applied (Flux SSA fieldManager) | ❌ DENY (unless Flux controller, bypass/`reconcile: disabled` annotation, recognised control-plane controller — GC, Job TTL/CronJob, CRD cleanup — or the parent namespace is terminating). Labels inherited only (no Flux fieldManager) → ✅ ALLOW |
| **UPDATE** | Flux-managed | 🔍 Field-level check against the **old** object (SSA, hierarchy-aware, anti-tampering). Also ❌ DENY switching protection off (bypass annotation, Flux opt-out markers) or naming a new owner in `ownerReferences` (deletion by proxy) |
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
  (the bypass annotation is the escape hatch). Maps are the opposite case:
  ownership is **per key**, so a label or annotation Flux never wrote can be
  added next to the ones it did — including on objects Helm installed without
  server-side apply, whose `managedFields` record the whole map as Helm's.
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

2. **Deploy to Kubernetes**

The overlays deploy the published image (`ghcr.io/pmialon/flux-drift-webhook`, pinned to the
release tag in `deploy/overlays/*/kustomization.yaml`); there is nothing to build:

```bash
# Dev environment (audit-only mode)
make deploy-dev

# Production environment (enforce mode — the base default; the overlay adds no
# --audit-only flag, so denials are enforced rather than merely logged)
make deploy-prod
```

3. **Or deploy an image you built**

Pass the same `IMG` to the build and to the deploy target. Without `IMG`, the deploy targets
apply the published image whatever was built locally.

```bash
make docker-build docker-push IMG=<your-registry>/flux-drift-webhook:<tag>
make deploy-prod IMG=<your-registry>/flux-drift-webhook:<tag>
```

`IMG` only changes the rendered manifests (`hack/ci-render-overlay.sh` works on a temporary copy
of `deploy/`); `kustomization.yaml` is left untouched. A reference without tag or digest is
deployed as `:latest`. An `IMG` exported in the environment counts as given.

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

With **Helm 4**, pass `--force-conflicts` to `helm upgrade` whenever the upgrade changes the
`ValidatingWebhookConfiguration`; and whatever the Helm version, `helm uninstall` can leave a
re-created `ValidatingWebhookConfiguration` behind. See "Upgrading" and "Uninstall" in the chart
README.

The chart and the image are signed. [`SECURITY.md`](SECURITY.md#verifying-release-artefacts) gives
the commands to verify them, and the chart README shows how to install both by the digest that was
verified.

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
| `--system-controller-sas` | *(empty)* | Extra control-plane identities (CSV of `namespace:name` SA shorthands or full `system:` usernames) allowed to CREATE Flux-labelled derived resources, DELETE Flux-applied resources and add ownerReferences to them; merged with built-in defaults (env: `SYSTEM_CONTROLLER_SAS`) |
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
- `SYSTEM_CONTROLLER_SAS` — Extra control-plane identities (CSV of `namespace:name` or full `system:` usernames) allowed to CREATE derived resources, DELETE Flux-applied ones and add ownerReferences to them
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
conflict. So is the adoption of an **orphan**: when every owner named by the existing
labels is proven absent (the read answered NotFound — an owner that merely cannot
be read proves nothing), a Flux reconciler may relabel the object. Objects left
behind by a Kustomization deleted without pruning, or renamed, would otherwise be
out of reach of every later owner. See [Known Limits](#known-limits) for what this
means for objects a platform team applies into tenant namespaces.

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

The same guard covers the opt-out markers **Flux itself** honours on the
in-cluster object, none of which touches a Flux-managed field:

| Marker | What Flux stops doing |
|--------|-----------------------|
| `kustomize.toolkit.fluxcd.io/reconcile: disabled` | applying and pruning the object |
| `kustomize.toolkit.fluxcd.io/ssa: ignore` | applying and pruning the object |
| `kustomize.toolkit.fluxcd.io/prune: disabled` | deleting the object once Git drops it |
| `helm.toolkit.fluxcd.io/driftDetection: disabled` | detecting and correcting drift on the object |
| `helm.sh/resource-policy: keep` | (Helm itself) deleting the object when an upgrade, rollback or uninstall drops it |

They are matched the way Flux matches them: as a label **or** an annotation,
with the value compared case-insensitively.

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

The annotation `kustomize.toolkit.fluxcd.io/reconcile: disabled` on the existing
object is honoured as a bypass (`allowed_reconcile_disabled`): kustomize-controller
skips such objects entirely, so drift prevention on them would be incoherent.
HelmRelease-owned objects are unaffected (helm-controller has no per-object
equivalent). Introducing the marker directly is denied like the bypass
annotation.

kustomize-controller never delivers this marker itself: it stops applying an
object as soon as its desired **or** in-cluster state carries it, so adding it
to a manifest in Git changes nothing on an object that already exists. To
un-manage a resource without deleting it, go through the bypass annotation
instead:

1. In Git, add `fluxcd.io/drift-prevention-bypass: disabled` and
   `kustomize.toolkit.fluxcd.io/prune: disabled` to the manifest; wait for Flux
   to apply them.
2. Remove the manifest from Git: prune is skipped, the object stays and is
   freely manageable.

To pause reconciliation of a single object, apply the bypass annotation via Git
first, then `kubectl annotate` it with `kustomize.toolkit.fluxcd.io/reconcile=disabled`.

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
Fail-closed: an unreadable owner or a malformed matching rule waives nothing, and
neither do the rules of an owner whose ignore list exceeds 64 KiB of JSON (they are
not cached). Selector regexes are bounded by a per-request work budget; over it,
the rules waive nothing either.

**Limitation:** the value diff is schema-blind and records a keyed-list/array edit
as the whole list path, so an ignore pointer that descends into an array index or
keyed-list member (e.g. `/spec/template/spec/containers/0/image`) does **not**
waive — use a pointer at or above the list path (`/spec/template/spec/containers`).
A root pointer (`""`) waives nothing.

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

Requests for a sub-resource (`scale`, `eviction`, `exec`, …) are allowed
(`allowed_subresource`): an autoscaler writing through `scale` never meets the
webhook.

Two sub-resources are the exception. For built-in kinds the API server stores
the **metadata** written through `status` and `finalize` on the parent object,
so an `UPDATE` through either is evaluated exactly like an `UPDATE` on the
resource itself — `kubectl patch --subresource=status` cannot be used to add
the bypass annotation, strip the Flux labels or name a new owner. Only requests
that change `labels`, `annotations`, `ownerReferences` or `finalizers` are
forwarded to the webhook (a CEL `matchCondition` filters the rest), so ordinary
status writes cost nothing. A controller that legitimately writes metadata this
way — the cloud provider's service controller adds its load-balancer finalizer
through a status patch — is allowed as long as Flux does not declare the field.

#### 6. Excluded API groups

Requests targeting `admissionregistration.k8s.io` are always allowed
(`allowed_excluded_group`). The webhook must never guard its own configuration:
a `ValidatingWebhookConfiguration` deployed *by Flux* carries Flux labels and a
Flux `fieldManager`, so guarding it would deny every write to it — including the
one needed to repair it.

### Owner References (Deletion by Proxy)

The garbage collector deletes an object once all its owners are gone, and its
DELETE is allowed like any other control-plane lifecycle deletion. A non-Flux
UPDATE naming a **new owner** in `.metadata.ownerReferences` of a Flux-applied
object is therefore denied (`denied_owner_reference_added`): pointing an object
at an owner that does not exist — or one the requester can delete — would
otherwise delete it with nothing more than `patch` rights. Removing a reference,
or changing only `controller`/`blockOwnerDeletion`, stays allowed.

Controllers that legitimately adopt Flux-applied objects (Cluster API setting
the `Cluster` as owner of the infrastructure objects you keep in Git, for
instance) need one of:

```yaml
# In the owning Kustomization (or HelmRelease .spec.driftDetection.ignore).
# The pointer must be exactly /metadata/ownerReferences: "" or /metadata do not
# waive this check.
spec:
  ignore:
    - paths: ["/metadata/ownerReferences"]
      target:
        group: infrastructure\.cluster\.x-k8s\.io
```

or an entry in `--system-controller-sas` (which also lets that identity delete
Flux-applied objects — appropriate for a lifecycle controller, too broad for
anything else).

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

Also out of scope: sub-resources other than metadata changes through `status`/`finalize`
(an autoscaler writing through the scale sub-resource is always allowed) and anything without
a Flux ownership label (the API server does not even forward it).

### Known Limits

Drift prevention pins what Git declares against everyone but Flux. It is not an
authorization layer, and it is worth knowing where it stops:

- **Only declared fields are pinned.** Protection is per field, read from Flux's
  `managedFields`. A field the manifest does not set belongs to whoever writes
  it — that is what lets an autoscaler own `.spec.replicas`, and it equally lets
  anyone with `patch` rights add `initContainers`, set `hostNetwork` or
  `serviceAccountName`, pause a Deployment or add a finalizer when Git is silent
  on those fields. Declare the fields you need pinned (an explicit
  `serviceAccountName`, `hostNetwork: false`, …) and leave workload hardening to
  Pod Security Admission or a policy engine.
- **Whoever can act as the reconciler is the reconciler.** In multi-tenant mode
  the owning identity is the tenant service account named by
  `.spec.serviceAccountName` (or `--default-reconciler-sa`). A principal able to
  impersonate it or mint its tokens is indistinguishable from Flux: keep
  `impersonate` and `serviceaccounts/token` out of tenant roles.
- **CREATE protection is a squat guard, not a reservation.** A CREATE is vetoed
  when it carries Flux labels and its id is in the named owner's inventory. An
  object created *without* Flux labels is never forwarded to the webhook, and one
  whose labels name an owner that does not declare it is treated as a derived
  object. Neither gains protection — both lack a Flux field manager — and Flux
  takes over the fields Git declares on its next apply, but fields written under
  another field manager can survive that apply.
- **Admission configuration is exempt.** `admissionregistration.k8s.io` is never
  guarded (see above), so Flux-managed `ValidatingAdmissionPolicy` objects, their
  bindings and webhook configurations can be changed by anyone RBAC allows; Flux
  restores them on its next reconciliation.
- **Lifecycle controllers stay able to delete.** The garbage collector and the
  namespace, TTL-after-finished and CronJob controllers must be able to delete
  Flux-applied objects, as must the Pod garbage collector and the node
  controller for the Pods of a gone or tainted node. Naming a new owner is guarded (see
  [Owner References](#owner-references-deletion-by-proxy)); setting an undeclared
  `spec.ttlSecondsAfterFinished` on a finished Job is not — declare it in Git if
  a re-run of that Job matters.
- **Sub-resources that do not carry the parent object.** Only metadata changes
  through `status` and `finalize` are evaluated. Two others act on a
  Flux-applied *bare Pod* (one declared in Git as a `Pod`, not created by a
  workload controller): `pods/eviction` deletes it without a DELETE request the
  webhook could see — blocking evictions would wedge node drains — and
  `pods/binding`, a scheduler-level right, copies the Binding's annotations
  onto a Pod that is not scheduled yet, the bypass annotation included. Do not
  grant `pods/binding` or wildcard resources (`*` covers every sub-resource) to
  principals the webhook is meant to constrain.
- **Helm installs without server-side apply and the ten-manager cap.** The API
  server keeps ten `Update` field managers per object and folds the oldest
  into `ancient-changes`; for an object Helm installed without server-side
  apply that can be helm-controller's entry. The webhook then reads the folded
  entry as the Helm install, so the object stays guarded — along with the
  fields the other folded writers owned, until the next Helm upgrade. Only a
  HelmRelease inventory that does not list the object lifts this.
- **Other sub-resources that carry the parent.** Only `status` and `finalize`
  are evaluated. `certificatesigningrequests/approval` stores metadata, so
  whoever may approve a Flux-applied CSR may annotate it. On a custom resource
  with top-level fields besides `spec` and `status`, a forced server-side
  apply through `status` takes ownership of those fields from Flux without
  changing them, after which they are no longer pinned. Keep `approval` and
  `patch <resource>/status` for the controllers that need them.
- **Deleting the container deletes the content.** A Namespace or CRD that Flux
  does not manage is not protected, and deleting it removes the Flux-applied
  objects it holds. Declare the Namespace (or CRD) in Git and it is guarded
  like any other object.
- **An orphan belongs to the next Flux reconciler that takes it.** Any identity
  the webhook recognises as a Flux reconciler — tenant reconcilers included —
  may relabel an object whose previous Kustomization/HelmRelease no longer
  exists, if RBAC lets it patch the object. Nothing reconciles an orphan, so
  there is no desired state left to protect, and RBAC is the authority. Mind
  the window when a platform Kustomization applies guard-rails (NetworkPolicy,
  ResourceQuota, RoleBinding) into a tenant namespace: while that Kustomization
  does not exist — deleted without pruning, or between the two halves of a
  rename — the tenant's reconciler can take those objects over and then edit
  or delete them, and the platform's new Kustomization is refused
  (`denied_wrong_flux_controller`, visible in
  `flux_drift_webhook_ownership_conflicts_total`) until an administrator
  intervenes. Where that matters, do not give tenants RBAC on such objects:
  the webhook is then not the only thing standing between them.
- **Fail-open by default.** With `failurePolicy: Ignore` the guard is
  best-effort: every request is admitted unchecked while the webhook is down,
  unreachable from the API server, slower than its timeout or overloaded.
  `failurePolicy: Fail` (`webhook.failurePolicy=Fail`, or `--failure-policy=Fail`
  together with the manifest) makes the guard hold, at the price of refusing
  every write to Flux-labelled objects — Flux's own reconciliations included —
  for as long as the webhook cannot be called. See
  [`SECURITY.md`](SECURITY.md#security-model), [Troubleshooting](#troubleshooting)
  and the `FluxDriftWebhookDown` / `FluxDriftWebhookFailOpen` alerts.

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
     (see `flux_drift_webhook_ownership_conflicts_total` for the pair). It clears by itself
     when the previous owner was deleted or renamed: the next reconciliation adopts the object.
   - `denied_create_inventory_unavailable` — the webhook cannot read the owning
     Kustomization/HelmRelease: RBAC, cache sync, or genuinely missing owner. Check
     `flux_drift_webhook_owner_lookup_errors_total`. Enforcing with these present will break
     legitimate derived-object creation.
   - `denied_bypass_annotation_added` — someone attempting a manual bypass (the bypass
     annotation or a Flux opt-out marker); expected to stay.
   - `denied_owner_reference_added` — a requester naming a new owner on a Flux-applied object.
     From a human it is an attempted deletion by proxy; from an operator that adopts objects
     you keep in Git (Cluster API…), allow it with a `/metadata/ownerReferences` ignore rule
     (see [Owner references](#owner-references-deletion-by-proxy)) **before** enforcing.
4. **Flip to enforce** (`deploy/overlays/prod`, or `config.auditOnly=false`) and keep the
   shipped PrometheusRule alerts active — `FluxDriftWebhookDown` and
   `FluxDriftWebhookFailOpen` are your fail-open signals.

The full decision-reason reference lives in [AGENTS.md](AGENTS.md) (Prometheus Metrics
section); the machine-readable list is `webhook.AllDecisionReasons`.

## Monitoring

### Prometheus Metrics

The webhook exposes metrics on `:8080/metrics`:

| Metric | Type | Description |
|--------|------|-------------|
| `flux_drift_webhook_requests_total` | Counter | Total admission requests by operation and decision |
| `flux_drift_webhook_denials_total` | Counter | Total denied requests by operation and kind |
| `flux_drift_webhook_ownership_conflicts_total` | Counter | Dual/multiple ownership conflicts by kind and the conflicting Flux owners (`previous_owner`/`new_owner`); at most 256 owner pairs are tracked, later ones count as `<overflow>` |
| `flux_drift_webhook_latency_seconds` | Histogram | Request processing latency |
| `flux_drift_webhook_config_updates_total` | Counter | ValidatingWebhookConfiguration updates (`status="success"|"error"`, pre-initialized) |
| `flux_drift_webhook_config_sync_success` | Gauge | Whether the last VWC reconciliation succeeded (`1`) or failed (`0`). Set on the leader only — every other replica exports `0`: query it through `max` |
| `flux_drift_webhook_vwc_cabundle_valid` | Gauge | Whether every VWC entry currently carries a non-empty `caBundle` (`1`) or not (`0`). Leader-only as well (`max`); refreshed at each VWC reconciliation, so it can lag a `caBundle` change by one `--vwc-resync-interval` |
| `flux_drift_webhook_owner_lookup_errors_total` | Counter | Failed reads of the owning Kustomization/HelmRelease, NotFound included (the root cause behind fail-closed CREATE denials and lost drift-ignore waivers) |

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
| `FluxDriftWebhookFailOpen` | warning | kube-apiserver has kept failing to call the webhook for 20m and admitted those requests unchecked (`apiserver_admission_webhook_fail_open_count`) — pods up but unreachable from the control plane, `caBundle` not matching the serving certificate, timeouts |
| `FluxDriftWebhookFailClosed` | critical | Same failed calls under `failurePolicy: Fail`: writes to Flux-labelled objects are rejected (`apiserver_admission_webhook_rejection_count{error_type="calling_webhook_error"}`) |
| `FluxDriftWebhookCABundleMissing` | critical | No replica reports a populated `caBundle` for 5m (`max(flux_drift_webhook_vwc_cabundle_valid) == 0`) — API server TLS calls fail open under `failurePolicy: Ignore` |
| `FluxDriftWebhookConfigUpdateFailing` | critical | No replica reports a successful VWC apply, or apply errors keep recurring, for 10m (protection may be disarmed) |
| `FluxDriftWebhookOwnerLookupErrors` | warning | Sustained failures reading owning Kustomization/HelmRelease objects (`owner_lookup_errors_total`) |
| `FluxDriftWebhookHighLatency` | warning | P99 admission latency exceeds 2s for 5m (approaching the 3s VWC fail-open timeout) |
| `FluxDriftWebhookDenySpike` | warning | Sustained denial rate above 1 req/s for 10m (something is fighting drift prevention) |
| `FluxDriftWebhookOwnershipConflict` | warning | Two Flux reconcilers are flipping ownership of the same resource |

`FluxDriftWebhookFailOpen` and `FluxDriftWebhookFailClosed` read kube-apiserver metrics: they
stay silent unless the same Prometheus scrapes the API server (the kube-prometheus-stack
default), and on managed control planes that do not expose those counters they are inert. The
counters are ALPHA in Kubernetes. Their label matcher assumes the default webhook name
(`kustomize.` / `helm.` + `flux-drift-webhook.fluxcd.io`) in `deploy/base`; the chart renders the
configured name. `config_sync_success` and `vwc_cabundle_valid` are set on the leader only; every
other replica exports `0`, so query them through `max` as the shipped rules do.

Both manifests require the Prometheus Operator CRDs (PodMonitor, PrometheusRule). The
NetworkPolicy shipped in the base and the chart allows ingress to the metrics port so the
scrape actually works; the chart can restrict the allowed peers via `networkPolicy.webhookFrom`
(webhook port — what the API server looks like to a NetworkPolicy depends on the platform and
the CNI, so there is no default) and `networkPolicy.metricsFrom` (metrics port), and optionally
enforce `networkPolicy.egress`. With `podMonitor.enabled=false`, set `prometheusRule.job` to the
scrape job `FluxDriftWebhookDown` must watch; the chart refuses to render otherwise.

### Health Endpoints

- `/healthz` — Liveness probe
- `/readyz` — Readiness probe. Green only once **both** the TLS listener is serving (`webhook-server`) and the informer caches have completed their initial sync (`cache-sync`), and flips unready immediately on `SIGTERM` (`shutting-down`) for `--shutdown-delay` (default `3s`) so endpoints drain before the TLS listener stops.

### Resource Sizing

The webhook's informer caches are cluster-wide, so memory grows with the GitOps estate — every
Namespace, every Kustomization/HelmRelease (whose `.status.inventory` enumerates each object Flux
manages). To keep that footprint bounded, the cache stores only what the handler reads:
Kustomizations/HelmReleases are reduced to `.spec.serviceAccountName`, their drift-ignore rules
and `.status.inventory`, the last two held as compact text rather than decoded objects (about the
size of the inventory ids; large annotations like `last-applied-configuration` are dropped);
Namespaces are watched metadata-only; `managedFields` never enter the cache. Ignore rules above
64 KiB of JSON per Kustomization/HelmRelease are not cached and waive nothing.

Nothing bounds the **number** of Kustomizations or HelmReleases a tenant creates, nor the length
of their inventories. A `count/kustomizations.kustomize.toolkit.fluxcd.io` ResourceQuota in
tenant namespaces is the usual bound (not tested with this webhook).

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
├── cmd/webhook/              # Main entry point, CLI/drain/readiness tests, shipped-VWC parity test
├── internal/
│   ├── config/              # Shared constants, identities & namespace exclusions
│   ├── controller/          # VWC controller + envtest VWC & live TLS admission suites
│   ├── metrics/             # Prometheus collectors & PrometheusRule alert contract tests
│   └── webhook/             # Core webhook logic
│       ├── handler.go       # Admission handler
│       ├── fields.go        # SSA field protection & value diff
│       ├── ignore.go        # Kustomization .spec.ignore & HelmRelease .spec.driftDetection.ignore
│       ├── cache.go         # Cache diet (compact owners, metadata-only Namespaces)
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
│   ├── ci-install-tools.sh  # Pinned, checksum-verified CI tools
│   ├── ci-render-overlay.sh # Renders an overlay, optionally with another image (make deploy-* IMG=)
│   ├── release/             # Release scripts run by release.yaml and release-dry-run.yaml
│   └── test-helm-chart.sh   # Helm chart suite: renders, parity with deploy/base, refused values
├── e2e/                     # E2E suites (audit, enforce, Helm chart) & vendored manifests
├── .github/workflows/       # ci, codeql, dependency-review, scorecard, scan, release, release-dry-run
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

# Verify everything (fmt, vet, tidy, generate, lint — Go, workflows, shell, Dockerfile —
# structure, dependency graph, build, test, coverage floor, kubeconform manifests, and a
# clean-tree check). zizmor, shellcheck and hadolint are skipped with a message when not installed.
make verify

# Full local CI (verify + govulncheck + docker build + envtest integration + fuzz smoke test + kind e2e)
make ci
```

### Running Tests

The suite has five tiers:

1. **CGO-free stdlib unit tests & alert contract** (`make test`) — run on any host; covers all
   packages (`cmd/webhook`, `internal/config`, `internal/controller`, `internal/metrics`,
   `internal/webhook`), exercises the fuzz seed corpora, verifies the 27-reason decision-label
   contract (`TestDecisionLabelContract`), validates the 9 shipped `PrometheusRule` alerts
   against registered collectors and Helm chart parity (`TestPrometheusRuleAlertContract`), and
   compares the shipped `ValidatingWebhookConfiguration` (Kustomize and chart) with what the
   controller applies (`TestShippedVWCMatchesControllerApply`; needs `kustomize` and `helm`,
   skipped without them). `make test-race` adds the race detector (requires CGO), and
   `make coverage-check` fails below the coverage floor (`COVERAGE_MIN`).
2. **Manifest & Helm positive/negative verification** (`make verify-manifests` /
   `./hack/test-helm-chart.sh`) — validates Kustomize overlays with `kubeconform`, then `helm lint`,
   26 chart renders each checked on the objects its values are about, parity of the chart with
   `deploy/base` wherever both describe the same object, and 27 sets of values the schema or a
   template guard must refuse. Runs with Helm 3 or 4.
3. **Native Go fuzz targets** (`make fuzz-smoketest`) — smoke run over all 8 fuzz targets in
   `internal/webhook/fuzz_test.go`.
4. **Envtest integration suite** (`make test-integration`) — Go tests behind the
   `//go:build integration` tag running against a real kube-apiserver (matrixed on Kubernetes
   1.30.3 and 1.37.0 in CI), covering VWC SSA/CEL and live TLS `AdmissionReview` end-to-end flows.
5. **Kind E2E suite** (`make test-e2e`) — spins up a kind cluster with vendored cert-manager,
   Prometheus Operator CRDs, Flux, and podinfo; runs the audit suite, the enforce suite
   (`E1`–`E22`, `H1`–`H5`) and the Helm chart suite (`C1`–`C9`: install, `helm test`, a refused
   request, and an upgrade changing a value Helm and the controller both apply). The cluster gets
   a private kubeconfig; yours is left untouched.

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

# E2E tests (requires docker, kind, kubectl, kustomize, helm and curl)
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
# Deploy the image just loaded. Use a tag other than `latest`: with `:latest` the
# default imagePullPolicy is Always and the image loaded into kind is never used.
# (The overlay needs cert-manager and the PodMonitor/PrometheusRule CRDs; e2e/ vendors them.)
make deploy-dev IMG=flux-drift-webhook:dev
```

### CI Pipeline

The GitHub Actions CI workflow (`.github/workflows/ci.yaml`) runs the following gates on every pull
request and push to `main`:

- `lint` — `golangci-lint` (including `gosec`, `goheader`, `revive`, `gocyclo`); the `integration` build tag is set, so the envtest suite is linted too
- `workflow-lint` — `actionlint` (with `shellcheck` on every `run:` script) and `zizmor` over `.github/`
- `shell-lint` — `shellcheck` over `e2e/*.sh` and `hack/*.sh`
- `docker-lint` — `hadolint` over the `Dockerfile`
- `test` — `go vet`, the dependency-graph check (`make verify-deps`), unit tests with `-race` + coverage, the coverage floor (`make coverage-check`) and `govulncheck`
- `verify-codegen` — confirms `go fmt`/`go vet`/`go mod tidy`/`go generate` leave the tree clean
- `fuzz` — smoke run of all 8 native Go fuzz targets
- `integration` — envtest integration suite (matrixed on Kubernetes 1.30.3 and 1.37.0)
- `manifests` — `kubeconform` validation of the Kustomize overlays, and a render of both overlays with an image override (what `make deploy-* IMG=...` applies)
- `helm` — `./hack/test-helm-chart.sh` (`helm lint`, 26 checked renders, parity with `deploy/base`, 27 refused sets of values)
- `e2e` — kind cluster end-to-end suite (audit + enforce + Helm chart: install, `helm test`, upgrade); diagnostics are uploaded when it fails
- `build` — multi-arch container image build (no push, no QEMU: the Dockerfile cross-compiles), then a Trivy scan of the amd64 image (a fixable HIGH/CRITICAL CVE fails the job)

Three more workflows run alongside: `codeql.yaml` (CodeQL for Go on pull requests, pushes to
`main` and weekly), `dependency-review.yaml` (fails a pull request that brings in a dependency
version with a known vulnerability) and `scorecard.yaml` (OpenSSF Scorecard on pushes to `main`
and weekly, published to api.scorecard.dev and to code scanning).

Weekly post-release scans run via `.github/workflows/scan.yaml`: Trivy on the image of the highest
stable release (by its version tag) and on `:latest`, `govulncheck` on `main` and on the source of
that release. A scanner that could not run is reported as such, not as a finding, and a new result
is added as a comment when the issue is already open. Releases are cut by
`.github/workflows/release.yaml` on `v*` tags: gated by tests + `govulncheck` + `helm lint`, the
multi-arch image and the OCI Helm chart are pushed by digest, cosign-signed (the image with SBOM and
SLSA Build Level 3 provenance) and verified before they receive the version tag; the GitHub release
with signed checksums is published last (see [`SECURITY.md`](SECURITY.md) and the Releasing section
of [`DEVELOPMENT.md`](DEVELOPMENT.md#releasing)). `.github/workflows/release-dry-run.yaml` rehearses
that path against a throw-away registry on pull requests that touch it.

The workflows added or rebuilt for the next release (the lint jobs, CodeQL, Scorecard, dependency
review, the image scan, the release pipeline and its dry-run) were exercised locally only; their
first run on GitHub-hosted runners is still to come.

## Troubleshooting

<details>
<summary>Webhook denies legitimate controller updates (HPA, VPA, KEDA)</summary>

**Cause**: the field the controller writes is declared in Git, so Flux owns it.
The decision depends only on Flux's entry in `managedFields` — not on who the
writer is, nor on whether it uses Server-Side Apply.

**Solution**:
1. Read the denial: it lists the conflicting paths.
2. Confirm Flux owns them (the `kustomize-controller` / `helm-controller` entry):
   ```bash
   kubectl get deployment <name> -n <namespace> --show-managed-fields -o yaml
   ```
3. Remove the field from the manifest in Git so that Flux stops claiming it — for
   an autoscaler, drop `.spec.replicas`.
4. Where that is not possible — any change inside a keyed list Flux partly owns
   (containers, env, volumes) is a conflict as a whole — exclude the path via the
   owning Kustomization's `.spec.ignore` or HelmRelease's
   `.spec.driftDetection.ignore` (see
   [2c](#2c-ignored-fields-specignore--helmreleasespecdriftdetectionignore)), or use the bypass
   annotation. Allowlisting controllers on UPDATE is a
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
<summary>Admission calls to the webhook time out or fail TLS</summary>

**Cause**: Certificate issues or webhook service unreachable. Under the default
`failurePolicy: Ignore` the API server then **allows** the request — protection
is silently off, and the symptom is a gap in `flux_drift_webhook_requests_total`
rather than an error. Under `failurePolicy: Fail` every write to a Flux-labelled
object is denied instead.

**Solution**:
1. Check cert-manager Certificate status (the serving certificate and the CA that signs it):
   ```bash
   kubectl get certificate -n flux-system flux-drift-webhook flux-drift-webhook-ca
   kubectl get issuer -n flux-system flux-drift-webhook-issuer flux-drift-webhook-ca-issuer
   ```
2. Verify webhook Service and Endpoints:
   ```bash
   kubectl get svc,endpoints -n flux-system flux-drift-webhook
   ```
3. Check webhook pod status and logs
4. If the pods are healthy and `FluxDriftWebhookFailOpen` fires, the API server cannot reach
   them: check the NetworkPolicy peers (`networkPolicy.webhookFrom`), firewalls, and that the
   `caBundle` of the ValidatingWebhookConfiguration matches the serving certificate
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
seconds, with a `ConfigRecreated` Warning Event. The recreated object is
fail-open until its `caBundle` is back: cainjector re-injects it when the
controller runs with `--cert-manager-inject-ca-from` (the default in
`deploy/base` and the chart with cert-manager); with a static `tls.caBundle`
it stays empty until the manifest is re-applied. Deleting disables nothing.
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
- [x] Prometheus metrics & shipped `PrometheusRule` alerts, including CA-bundle and ownership-conflict detection
- [x] Audit mode, bypass annotation, and `reconcile: disabled`
- [x] Signed multi-arch images, SLSA Level 3 provenance, signed OCI Helm chart, and weekly CVE scans

### Future Improvements

Planned enhancements:

- **Allowlisting controllers on UPDATE** — the existing
  `--system-controller-sas` allowlist covers CREATE of derived resources,
  lifecycle DELETE and added ownerReferences only. A controller that writes a
  field Flux declares is denied whatever its apply method: the decision depends
  on Flux's ownership of the field, not on the writer. Today the answer is to
  stop declaring the field in Git, `.spec.ignore` /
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
- [SECURITY.md](SECURITY.md) — Security model, vulnerability reporting and release verification
- [charts/flux-drift-webhook/README.md](charts/flux-drift-webhook/README.md) — Helm chart values, upgrade and uninstall notes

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
