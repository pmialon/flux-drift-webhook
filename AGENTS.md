# AGENTS.md — Guidance for AI coding assistants

This repository follows the FluxCD community's engineering conventions. If you are an AI agent
contributing here, read this file first (`CLAUDE.md` is a symbolic link to `AGENTS.md` so every
assistant shares a single source of truth).

## Golden rules

- **You (the AI) MUST NOT add `Signed-off-by:` or `Co-authored-by:` trailers.** Only a human can
  certify the [Developer Certificate of Origin](https://developercertificate.org/). The human
  author signs off (`git commit -s`); you do not.
- **Disclose AI assistance** with an `Assisted-by:` trailer instead:

  ```sh
  git commit -s -m "Short imperative subject" --trailer "Assisted-by: <agent>/<model>"
  ```
- The human author is **responsible for understanding** every line you submit. Keep changes
  minimal, reviewable and free of verbose AI boilerplate.
- **Read the [Architecture](#architecture), [Bypass Mechanisms](#bypass-mechanisms), and
  [Prometheus Metrics](#prometheus-metrics) sections below before touching `internal/webhook` or
  `internal/controller`**, and update `AGENTS.md` in the same change whenever behaviour moves.

## Conventions

- Every `.go` file carries the Apache-2.0 header from `hack/boilerplate.go.txt` (enforced by `goheader`).
- Document every exported identifier and package; follow
  [Go Code Review Comments](https://github.com/golang/go/wiki/CodeReviewComments).
- Preserve backward compatibility of public behaviour and admission decisions; add regression tests.
- `make verify` must pass and leave a **clean git tree** before you open a pull request.

See [`CONTRIBUTING.md`](CONTRIBUTING.md) for the full contribution process and
[`DEVELOPMENT.md`](DEVELOPMENT.md) for the local workflow.

## Project Overview

This repository contains **flux-drift-webhook**, a Kubernetes Validating Admission Webhook that prevents manual drift on FluxCD-managed resources. It is inspired by Google Config Sync's drift prevention feature.

The webhook protects resources cluster-wide via a static wildcard rule + CEL `matchConditions` (covering all API groups, versions, resources, and scopes, including newly installed CRDs) for objects labelled by:
- **Kustomization**: `kustomize.toolkit.fluxcd.io/name` and `kustomize.toolkit.fluxcd.io/namespace`
- **HelmRelease**: `helm.toolkit.fluxcd.io/name` and `helm.toolkit.fluxcd.io/namespace`

## Repository Structure

```
flux-drift-webhook/
├── AGENTS.md                           # Canonical AI assistant guidance, architecture & invariants
├── CLAUDE.md -> AGENTS.md              # Symlink to AGENTS.md
├── cmd/webhook/main.go                 # Entry point (fluxcd/pkg/runtime option structs + controller-runtime)
├── internal/
│   ├── config/
│   │   ├── config.go                   # Constants (labels, annotations, ports, namespace exclusions)
│   │   └── config_test.go              # Accessor clone-immutability & BuildExcludedNamespaces unit tests
│   ├── controller/
│   │   ├── webhook_config.go                       # Controller updating ValidatingWebhookConfiguration
│   │   ├── suite_test.go                           # envtest suite bootstrap (build tag: integration)
│   │   ├── webhook_config_integration_test.go      # envtest VWC SSA + CEL integration tests
│   │   └── webhook_admission_integration_test.go   # envtest live TLS AdmissionReview integration tests
│   ├── metrics/
│   │   ├── metrics.go                  # Prometheus metrics
│   │   └── alerts_test.go              # PrometheusRule metric-reference & Helm parity contract tests
│   └── webhook/
│       ├── handler.go                  # Main admission logic
│       ├── fields.go                   # SSA managedFields extraction and diff
│       ├── ignore.go                   # Kustomization .spec.ignore & HelmRelease .spec.driftDetection.ignore
│       ├── cache.go                    # Cache diet (StripOwnerForCache, metadata-only Namespaces)
│       ├── reasons.go                  # Machine-readable decision reason constants
│       ├── auth.go                     # Flux service account & system controller detection
│       ├── labels.go                   # Flux labels & bypass annotation detection
│       └── fuzz_test.go                # 8 native Go fuzz targets
├── charts/flux-drift-webhook/          # Official Helm chart (published as OCI artefact)
├── deploy/
│   ├── base/                           # Kustomize base manifests (incl. PDB, PodMonitor, PrometheusRule)
│   └── overlays/
│       ├── dev/                        # Audit-only mode
│       └── prod/                       # Enforce mode
├── hack/
│   ├── boilerplate.go.txt              # Apache-2.0 header template (enforced by goheader)
│   └── test-helm-chart.sh              # Positive + negative Helm chart & JSON schema test suite
├── e2e/
│   ├── run-e2e.sh                      # E2E test script (kind: audit, enforce, Helm install + helm test)
│   ├── test-webhook.sh                 # Integration tests against live webhook (audit mode)
│   └── test-enforce.sh                 # Enforce-mode tests (E1–E16, H1–H5)
├── .github/workflows/                  # CI, weekly CVE/govulncheck scan, and release (GitHub Actions)
├── .golangci.yml                       # golangci-lint configuration
├── .dockerignore
├── Dockerfile
├── Makefile
└── go.mod
```

## Build Commands

```bash
# Build binary
make build

# Run all tests (CGO-free, works on any host); also runs the fuzz seed corpora
make test

# Run tests with race detector (requires CGO)
make test-race

# Run unit tests only
make test-unit

# Generate the HTML coverage report (runs `make test` first)
make coverage

# Run webhook integration tests against a live cluster (audit mode)
make test-webhook

# Run enforce-mode assertions against a live cluster (needs --audit-only=false + Flux)
make test-enforce

# Install envtest binaries into ./bin and print the asset directory
make envtest

# Run the envtest integration suite (build tag `integration`; sets KUBEBUILDER_ASSETS
# via setup-envtest — the binary assets download from an external GitHub index
# over the network; works on CI runners and workstations alike).
make test-integration

# Run full E2E tests (kind cluster + deploy + integration tests)
make test-e2e

# Re-download the vendored e2e manifests at the pinned versions (they are
# committed, so this is only needed when bumping cert-manager / prometheus-operator)
make e2e-vendor

# Smoke-test every native Go fuzz target (each runs for FUZZ_TIME, default 20s)
make fuzz-smoketest

# Run linter (golangci-lint; gosec runs via the gosec linter)
make lint

# Format, vet, and tidy (tidy uses `-compat=1.27`)
make fmt
make vet
make tidy

# Build Docker image
make docker-build IMG=<registry>/flux-drift-webhook:<tag>

# Push Docker image
make docker-push IMG=<registry>/flux-drift-webhook:<tag>

# Deploy to dev (audit-only mode)
make deploy-dev

# Deploy to prod (enforce mode)
make deploy-prod

# Aggregate verification: fmt vet tidy generate lint verify-structure
# verify-build test verify-manifests verify-dirty
make verify

# Fail if fmt/vet/tidy/generate left the working tree dirty
make verify-dirty

# Full local CI pipeline (verify + verify-docker + test-integration + fuzz-smoketest + test-e2e)
make ci

# Clean build artefacts
make clean
```

## Architecture

### Protection Logic

| Operation | Flux-managed Resource | Result |
|-----------|----------------------|--------|
| DELETE | Yes (Flux SSA fieldManager present) | DENY (unless Flux controller, bypass or `reconcile: disabled` annotation, a recognised control-plane controller — GC cascade, Job TTL/CronJob cleanup, CRD-instance cleanup by `system:apiserver` — or the parent **namespace is terminating**). A resource carrying Flux labels only by **inheritance** (no Flux fieldManager) is ALLOWED. |
| UPDATE | Yes | **Field-level check** (see below) — evaluated against the **old** object (labels and managedFields), hierarchy-aware, with managedFields-tampering and bypass-introduction guards |
| CREATE | With Flux labels | The **owner inventory is authoritative** when readable: id present → DENY for every non-Flux actor; id absent → ALLOW (derived object). Fallback heuristics when unreadable: controller `ownerReference` or recognised system controller, else fail-closed (`denied_create_inventory_unavailable`) |

Applies to **all scopes** (VWC `Scope: "*"`): cluster-scoped Flux-managed objects (Namespaces, CRDs, ClusterRoles, PVs, …) are protected too.

### Label Precedence

When a resource has both Kustomization and HelmRelease labels, **Kustomization takes precedence**. In practice, a resource should be owned by exactly one Flux controller, but this deterministic ordering avoids ambiguity.

### Field-Level Protection (SSA ManagedFields)

For UPDATE operations, the webhook uses **Server-Side Apply (SSA) managedFields** to determine which fields are managed by Flux. This allows controllers like HPA, VPA, and KEDA to modify fields they own without being blocked.

**How it works:**
1. Extract Flux-managed fields from the **OLD** object's `.metadata.managedFields` (SSA `Apply` entries for `kustomize-controller`/`helm-controller`, plus `Update` entries for `helm-controller` covering classic Helm 3 upgrades). The old object is authoritative: the API server transfers field ownership to the requester **before** validating admission runs, so on the new object drifted fields are no longer attributed to Flux.
2. Compute the actual value diff between old and new objects using `sigs.k8s.io/json.UnmarshalCaseSensitivePreserveInts` (preserving exact `int64 > 2^53` values) and bounded recursion (`maxDiffDepth = 50`, failing closed on differing deep subtrees).
3. Check if modified fields overlap with Flux-managed fields — **hierarchy-aware**: a modified path that is an ancestor or descendant of a Flux-managed path conflicts. This is what connects the schema-blind diff (which records a keyed-list edit as the whole list path, e.g. `.spec.template.spec.containers`) to Flux's fieldsV1 (which records members *inside* the list, `k:{"name":...}`). Trade-off: any change inside a keyed list Flux partially owns counts as a conflict, even for entries Flux does not declare (conservative deny; the bypass annotation is the escape hatch).
4. **ALLOW** if no overlap (e.g., HPA updating `.spec.replicas` when Flux doesn't manage it)
5. **DENY** if overlap exists (user trying to modify a Flux-managed field)
6. **DENY** (`denied_managed_fields_tampered`) if a non-Flux request tampers with Flux SSA `managedFields`: spoofing a Flux `fieldManager` (`kustomize-controller*` / `helm-controller*`) on CREATE or UPDATE, expanding an existing Flux `fieldManager`'s `fieldsV1` on UPDATE, or shrinking the Flux entry between old and new without an overlapping value change (e.g. wiping `.metadata.managedFields`, which would silently disarm the field check for every later request). Even a root `""` `.spec.ignore` waiver never waives wiping `managedFields` on untouched fields.

The management gate evaluates the **old** object's labels first on UPDATE (falling back to the new labels only for initial adoption of an unlabelled object): stripping or swapping the Flux ownership labels in a non-Flux UPDATE is always denied (`denied_update_flux_managed_fields`), even when `.spec.ignore` covers broad paths such as `/metadata/labels` or `""`.

7. **WAIVE** conflicting fields excluded from drift detection by the owning Kustomization's `.spec.ignore` (Flux v2.9 DriftIgnoreRules) or the owning HelmRelease's `.spec.driftDetection.ignore`. Flux keeps managedFields ownership of a sole-owned ignored field (`driftAdopt`), so step 5 would still deny an edit to it even though Flux itself no longer corrects it. See the `allowed_drift_ignored_field` bypass (3c) below. The same ignore set is applied to the step-6 tampering check so a legitimate ignored-field edit (which transfers that field out of Flux's managedFields) is not mistaken for tampering.

**Example:**
```
Flux manages: spec.template, metadata.labels
HPA manages:  spec.replicas

→ HPA can freely update spec.replicas
→ User cannot modify spec.template
```

### Bypass Mechanisms

Checked in this order:

1. **Sub-resource requests** (any operation): requests for a sub-resource (`status`, `scale`, …) are allowed — they do not carry the parent object needed for drift evaluation and the VWC rules do not select them (`allowed_subresource`).
2. **Owning Flux controller**: Requests from the matching core Flux reconciler in `flux-system` (`kustomize-controller` for Kustomization-owned objects, `helm-controller` for HelmRelease-owned objects; non-reconciling controllers like `source-controller` or `notification-controller` do not qualify) — only if they are the controller that owns the resource (labels unchanged, or initial adoption of an unlabelled object). For dual-labelled objects (carrying both Kustomization and HelmRelease labels), either owning reconciler qualifies while labels stay intact. If a different Flux controller tries to modify the resource's ownership labels, it is denied (`denied_wrong_flux_controller`), unless the existing object carries `fluxcd.io/drift-prevention-bypass: disabled` or (for Kustomization-owned objects) `kustomize.toolkit.fluxcd.io/reconcile: disabled` to allow an intentional hand-off. In **multi-tenant mode**, Flux reconciles tenant resources by impersonating a per-tenant service account. The webhook resolves the legitimate identity dynamically: it reads `.spec.serviceAccountName` from the owning Kustomization/HelmRelease (looked up via the labels) and only accepts `system:serviceaccount:<owner-ns>:<that-sa>`. If the owner cannot be read or sets no service account, it falls back to `--default-reconciler-sa` (default `flux-reconciler`; set to `""` to disable fallback in strict multi-tenant clusters) — accepted **only in the owner's namespace** (`fluxInfo.ControllerNS`, which comes from the object's labels and is therefore known even when the owner is unreadable); a look-alike `flux-reconciler` SA in any other namespace does not qualify. Owner lookups use the controller-runtime cache (requires get/list/watch RBAC on kustomizations and helmreleases).
3. **Bypass annotation**: `fluxcd.io/drift-prevention-bypass: disabled` — must already exist on the **old** object (applied via Git/Flux). Never honoured on **CREATE** (there is no pre-request state proving Git provenance — otherwise including it in the created object would defeat the CREATE protection, inventory veto included). Adding the annotation in the same UPDATE request is blocked to prevent single-step bypass attacks, and a non-Flux UPDATE **introducing** a protection-disabling annotation (this one or `reconcile: disabled`) on a Flux-applied object is denied outright (`denied_bypass_annotation_added`). Inherited-label objects (no Flux fieldManager) are not affected by this guard.
3b. **Reconcile disabled** (Kustomization-owned, UPDATE/DELETE): `kustomize.toolkit.fluxcd.io/reconcile: disabled` on the **old** object is honoured as a bypass (`allowed_reconcile_disabled`) — kustomize-controller skips such objects entirely, so drift prevention on them would be incoherent (Flux neither corrects nor reapplies). helm-controller has no per-object equivalent, so HelmRelease-owned objects are unaffected. Same Git-only introduction rule as the bypass annotation.
3c. **Drift-ignored fields** (Kustomization `.spec.ignore` and HelmRelease `.spec.driftDetection.ignore`, UPDATE): a modified field that overlaps the Flux-managed set is waived when it is covered by the owning Kustomization's `.spec.ignore` (Flux v2.9+) or the owning HelmRelease's `.spec.driftDetection.ignore` — Flux excludes those paths from drift detection, so blocking a manual edit would be incoherent (`allowed_drift_ignored_field`). Each ignore rule's `paths` are RFC 6901 JSON pointers; its optional `target` Selector (group/version/kind/name/namespace as anchored regexes, compiled via a bounded regex cache, + `labelSelector`/`annotationSelector`) is matched against the **old** object, mirroring `fluxcd/pkg/ssa/jsondiff`. The owner is read from the controller-runtime cache **only on the would-deny path** (no extra RBAC; same get/list/watch on kustomizations/helmreleases). Fail-closed: an unreadable owner or a malformed/mistyped rule waives nothing. **Limitation:** the value diff is schema-blind and collapses a keyed-list/array edit to the list path, so ignore pointers that descend into an array index or keyed-list member (e.g. `/spec/template/spec/containers/0/image`) do **not** waive — only pointers at or above the collapsed list path do.
4. **Deletion in progress**: the object itself has a `deletionTimestamp` set (`allowed_deletion_in_progress`), **or** (DELETE only) its parent **namespace is terminating** (`allowed_namespace_terminating`). The namespace teardown case covers cascade deletes issued by the kube `namespace-controller`: finalizer-free Flux children are deleted directly and never carry their own `deletionTimestamp`, so without this the webhook would block teardown and wedge the namespace in `Terminating`. The signal is the parent namespace's `deletionTimestamp` (looked up via the controller-runtime cache, reusing `--namespace-fetch-timeout`; fail-closed if the namespace cannot be read), which a single manual child DELETE cannot fabricate, so live-namespace protection is unchanged. The cached lookup requires get/list/watch RBAC on namespaces (the informer performs a cluster-wide list+watch — `get` alone breaks the cache sync and silently disables both this bypass and the `--namespace-label` filter).
5. **No Flux-managed fields** (UPDATE and DELETE): if no Flux controller appears in `managedFields`, the resource was not applied by Flux — it carries Flux labels only by inheritance (e.g. an `Endpoints`/`EndpointSlice` that inherited its parent `Service`'s labels). The operation is allowed (`allowed_no_flux_managed_fields`).

For **CREATE**, `managedFields` are not yet populated. The owning Kustomization/HelmRelease `.status.inventory` is consulted **first** and is authoritative when readable:

6. **Owner inventory** (CREATE): the object's id (`<namespace>_<name>_<group>_<kind>`) is looked up in the owner `.status.inventory` (the owner is the one already fetched for multi-tenant SA resolution — no extra RBAC). If the id is **present**, the object is genuinely Flux-declared and only Flux may create it: **denied regardless of any `ownerReference` or requester identity** (`denied_create_flux_labels`) — the API server does not validate `ownerReferences` on CREATE, so a forged controller reference must not enable squatting. If the id is **absent**, Flux does not manage it; the labels are inherited from a parent (e.g. an operator-generated `VMServiceScrape` derived from a Flux-applied `ServiceMonitor`) — allowed (`allowed_not_in_owner_inventory`, after the heuristics below get a chance to attribute a more specific reason). Genuine Flux applies never reach this path — they arrive as the owning Flux controller and are allowed at signal 2.
7. **Controller `ownerReference`** (CREATE): if the object has a controller `ownerReference` (and its id is not vetoed by the inventory), it is a derived/owned child whose Flux labels are inherited from its parent (e.g. `EndpointSlice`→`Service`, `CertificateRequest`→`Certificate`, including operators outside `kube-system` such as cert-manager). Allowed (`allowed_owned_resource`).
8. **Recognised system controller** (CREATE and DELETE): requests from a recognised Kubernetes control-plane controller (defaults `kube-system:generic-garbage-collector`, `kube-system:endpoint-controller`, `kube-system:endpointslice-controller`, `kube-system:endpointslicemirroring-controller`, `kube-system:ttl-after-finished-controller`, `kube-system:cronjob-controller`, plus the non-SA component identities `system:apiserver` — the CRD finalizer deleting instances of a deleted CRD — and `system:kube-controller-manager` — KCM running without `--use-service-account-credentials`) are allowed (`allowed_system_controller`). On **CREATE** this covers classic `Endpoints`, which carry **no** `ownerReference`. On **DELETE** it covers legitimate lifecycle removal of Flux-applied resources — the garbage collector during cascade deletion, the TTL-after-finished/CronJob controllers cleaning up completed Jobs, and the apiserver's CRD cleanup (humans and tenants never carry these identities; full-username entries only match reserved non-SA `system:` usernames, and conversely a service account's `namespace:name` shorthand never matches a `system:`-prefixed entry — a SA named `apiserver` in a namespace named `system` would otherwise spoof `system:apiserver`). The list is extensible via `--system-controller-sas` / `SYSTEM_CONTROLLER_SAS` (CSV of `namespace:name` SA shorthands or full `system:` usernames, merged with the defaults).

When the inventory **cannot be read** (owner missing, empty inventory, cache lag) and neither heuristic matches, the CREATE fails closed with the distinct reason `denied_create_inventory_unavailable`, so enforce-mode rollouts can tell owner/cache trouble from genuine squats.

> **Design note:** treating the inherited Flux **label** as proof of management is the root cause of false positives on derived objects. The non-inheritable proof of management is the Flux SSA `fieldManager` (mirrors Google Config Sync, which keys management off a self-referential `resource-id` annotation rather than an inheritable label).

### Webhook Rules (static, CEL-filtered)

The VWC carries **one wildcard rule** per webhook entry — `apiGroups`, `apiVersions` and `resources` all `["*"]`, `Scope: "*"` — with the API-group exclusions expressed as CEL `matchConditions` (`request.resource.group != "admissionregistration.k8s.io"`, one condition per entry in `config.ExcludedGroups()`). Every kind the cluster serves is covered, including CRDs installed at any moment.

This replaced periodic `ServerGroupsAndResources()` discovery with a rule per GroupVersion. That approach left a window of up to one refresh interval before a new CRD was covered, and rewrote a rule list that grew with the cluster's API surface on every refresh. The `internal/discovery` package and the `flux_drift_webhook_discovery_errors_total` metric were removed with it; the controller now only re-applies the VWC on `--vwc-resync-interval` to re-assert ownership after an out-of-band edit.

> **The deployed manifests ship the real rules, byte-identical to the controller's apply.** The rules and `matchConditions` are static, so `deploy/base` and the chart carry the same wildcard rule + CEL conditions the controller SSA-applies — both appliers converge on identical values and co-own the fields without churn. `rules` is an **atomic** list: the earlier `rules: []` "bootstrap" meant every reconciliation by a GitOps applier (kustomize-controller applies with Force) wiped the controller-applied rules, silently disarming the webhook until the next `--vwc-resync-interval` tick.

> **From-scratch recreation and semantic update reconciliation.** `buildWebhookEntry` applies the safety-critical fields — `failurePolicy: Ignore`, `timeoutSeconds: 3`, `matchPolicy: Equivalent`, `clientConfig.service` (`name`, `namespace`, `path`, `port`) and the system-namespace `namespaceSelector` (`kube-system`/`kube-public`/`kube-node-lease` + the webhook's own namespace + extras) — so a VWC deleted out-of-band and recreated by the controller never gets the apiserver defaults (`failurePolicy: Fail`, no selector). When `--cert-manager-inject-ca-from` (`CERT_MANAGER_INJECT_CA_FROM`) is configured (set by default in `deploy/base` and the Helm chart when `certManager.enabled=true`), the controller also SSA-applies `cert-manager.io/inject-ca-from`, allowing `cert-manager-cainjector` to self-heal `caBundle` automatically after an out-of-band delete (still surfaced by a `ConfigRecreated` **Warning** Event and tracked by the `flux_drift_webhook_vwc_cabundle_valid` gauge). On Update events, the predicate `vwcNeedsReconcile` ignores metadata and `clientConfig.caBundle`-only changes (zero reconcile loop with `cainjector`) while reconciling immediately on any semantic spec/rule/selector/annotation drift. The VWC informer is field-scoped by `metadata.name` in `main.go` (outside `webhook.CacheOptions`). RBAC is least-privilege: VWC `update`/`patch` are scoped via `resourceNames` to the managed VWC, and leader-election leases live in a namespaced Role scoped to `flux-drift-webhook-leader`.

> **Kubernetes floor: 1.30.** `matchConditions` is GA from 1.30 (alpha and gated off in 1.27, beta in 1.28). On an older server the field is pruned silently, leaving the wildcard rule with no exclusion — the webhook would then receive requests for its own configuration. It would still **allow** them (see the handler guard below), so the degradation is extra traffic rather than breakage, but 1.30 is the supported floor and the chart declares `kubeVersion: ">=1.30.0-0"`.

> **The webhook cannot lock itself out.** The handler independently allows any request whose `req.Resource.Group` is in `config.ExcludedGroups()` (`allowed_excluded_group`), so the CEL exclusion is an optimisation, not a safety-critical mechanism. This matters because a VWC deployed *by Flux* carries Flux labels and a Flux `fieldManager`: without the handler guard, a pruned or mis-scoped `matchCondition` would make the webhook deny every write to its own configuration — including the repair.

`Scope: "*"` — cluster-scoped Flux-managed objects (Namespaces, CRDs, ClusterRoles, PVs, …) are protected too; with `Namespaced` scope, `kubectl delete namespace` was an unguarded mass-delete primitive. The objectSelector keeps unlabelled cluster-scoped objects out of the webhook. Semantics worth knowing: for a **Namespace** object the request namespace is the namespace's own name (so the namespaced code paths apply, and the VWC `namespaceSelector` matches the namespace's own labels — system namespaces stay exempt); for **other** cluster-scoped kinds the request namespace is empty (always in scope; the `--namespace-label` filter and the namespace-terminating bypass do not apply). The legitimate way to delete a Flux-managed namespace is removing it from Git — Flux prunes it as the owning reconciler.

The VWC carries **two webhook entries** (`kustomize.<name>` and `helm.<name>`), each with an `objectSelector` requiring the corresponding Flux ownership label (`kustomize.toolkit.fluxcd.io/name` / `helm.toolkit.fluxcd.io/name`, operator `Exists`). Two entries express the OR a single label selector cannot: the API server only forwards requests for objects carrying at least one Flux ownership label, sparing every unrelated write a webhook round-trip. The selector matches the **old or the new** object on UPDATE/DELETE, so stripping the labels in a request cannot dodge interception; the in-handler `allowed_not_managed` gate remains as defence in depth. The API server evaluates `matchConditions` **after** the rules and both selectors, so the CEL runs only for objects already carrying a Flux label. An object carrying both labels is evaluated by both entries (idempotent decision, double-counted metrics — rare edge).

### Leader Election

Leader election is **opt-in** (default off) and driven by the `fluxcd/pkg/runtime` `leaderelection.Options` via `--enable-leader-election` (with tunable lease/renew/retry durations and release-on-cancel). The `LeaderElectionID` is `flux-drift-webhook-leader`. The deploy overlays pass `--enable-leader-election=true`. All replicas serve admission requests, but only the leader updates the `ValidatingWebhookConfiguration`. This prevents conflicting SSA patches from multiple replicas.

### Manager Bootstrap

`cmd/webhook/main.go` bootstraps the controller-runtime manager from the `fluxcd/pkg/runtime` option structs (version: see the Key dependencies table), using `spf13/pflag` (not the stdlib `flag` package):

- **Logging**: `logger.NewLogger` / `logger.SetLogger` (the bespoke zap logger was removed in favour of `fluxcd/pkg/runtime/logger`)
- **Leader election**: `leaderelection.Options` (see above)
- **pprof**: opt-in via `--enable-pprof` (`ENABLE_PPROF`, default `false`); when enabled, `pprof.GetHandlers()` is registered on the metrics server port
- **TLS**: webhook server listener enforces TLS 1.2+ with modern AEAD ECDHE cipher suites (`configureWebhookTLS`)
- **Probes & graceful drain**: `probes.SetupChecks` (ping only), plus three `readyz` checks — `webhook-server` (gated on `StartedChecker()` so the pod only reports Ready once the TLS listener is serving), `cache-sync` (gated on initial informer cache sync; `cachesSynced` reports `NeedLeaderElection() == false` so it runs on every replica), and `shutting-down` (`shutdownGate`). On `SIGTERM`/`SIGINT`, `newDrainingContext` immediately flips `shutting-down` unready so Kubernetes removes the pod from Service endpoints, then waits `--shutdown-delay` (default `3s`) before cancelling the manager context so in-flight admission calls drain cleanly (paired with `terminationGracePeriodSeconds: 30` in manifests/chart)
- **Version & build metadata**: `version` and `commit` vars injected via `-ldflags` (`Dockerfile`, `Makefile`, `release.yaml`), exposed via `--version` and logged at startup
- **Namespace decoupling**: `--flux-namespace` selects which namespace's ServiceAccounts count as owning Flux controllers, while `--webhook-namespace` (defaults to `--flux-namespace`) drives `LeaderElectionNamespace` and `WebhookConfigReconciler.WebhookNamespace`; both namespaces are excluded from VWC interception and in-handler checks (`buildEffectiveExcludedNamespaces`) so the webhook can run in a dedicated namespace without self-deadlocking or churning SSA
- **Informer pre-warm**: `warmInformerCaches` registers the informers the handler reads (`webhook.CachedObjectTypes()`: Namespace as `PartialObjectMetadata`, Kustomization, HelmRelease) using the signal context before `mgr.Start`, so they are covered by the initial cache sync instead of being created lazily by the first request that needs them. A type whose CRD is absent (e.g. no helm-controller) is skipped with a warning, not fatal
- **Cache diet**: the informers are cluster-wide and grow with the GitOps estate, while the container runs under a small memory limit, so `webhook.CacheOptions()` caches only what the handler reads: every object loses `.metadata.managedFields` (the handler reads managedFields from the admission request, never the cache); Kustomizations/HelmReleases are stripped to `.spec.serviceAccountName`, `.spec.ignore`, `.spec.driftDetection` and `.status.inventory`, plus essential metadata without `annotations` or `managedFields` (`StripOwnerForCache`, non-mutating); Namespaces are watched **metadata-only** (`NamespaceMetadata`, a `PartialObjectMetadata` read — the handler needs only labels and `deletionTimestamp`). The dispatch happens in the `DefaultTransform`, **not** `cache.Options.ByObject`: ByObject keys are REST-mapped when the cache is built, which would make manager construction fail on a cluster where a CRD (HelmRelease) is absent
- **Events**: a `fluxcd/pkg/runtime/events` recorder (`events.k8s.io/v1` API since runtime v0.114.0, built with `events.WithManager`) wired into the VWC controller, which depends only on the client-go `tools/events.EventRecorder` interface (local Kubernetes Events only — no external notification-controller webhook). The ClusterRole grants `create`/`patch` on `events` in both the core and `events.k8s.io` groups

> **Design note:** the `fluxcd/pkg/runtime/client` package is intentionally **not** imported to keep the binary lean — its impersonator pulls in `kubectl`/`kustomize`. The `--kube-api-qps`/`--kube-api-burst` flags are applied directly to the rest config from `ctrl.GetConfigOrDie` instead.

## Key Configuration

| Flag | Default | Description |
|------|---------|-------------|
| `--version` | `false` | Print build version and commit SHA and exit |
| `--webhook-port` | `9443` | Webhook server port |
| `--metrics-bind-addr` | `:8080` | Metrics endpoint address |
| `--health-probe-bind-addr` | `:8081` | Health probe address |
| `--cert-dir` | `/certs` | TLS certificates directory |
| `--audit-only` | `false` | Log denials without blocking |
| `--log-level` | `info` | Log verbosity level (`trace`, `debug`, `info`, `error`) |
| `--log-encoding` | `json` | Log encoding format (`json` or `console`) |
| `--flux-namespace` | `flux-system` | Namespace where Flux controllers run (env: `FLUX_NAMESPACE`) |
| `--webhook-namespace` | *(`--flux-namespace`)* | Namespace where the webhook Service and leader-election Lease live (env: `WEBHOOK_NAMESPACE`) |
| `--webhook-name` | `flux-drift-webhook.fluxcd.io` | ValidatingWebhookConfiguration name (env: `WEBHOOK_NAME`) |
| `--vwc-resync-interval` | `5m` | Interval between ValidatingWebhookConfiguration re-applies (env: `VWC_RESYNC_INTERVAL`) |
| `--discovery-interval` | `5m` | **Deprecated** alias for `--vwc-resync-interval`, kept so existing deployments keep starting (env: `DISCOVERY_INTERVAL`) |
| `--namespace-label` | *(empty)* | Optional: namespace label key to filter webhook scope |
| `--namespace-label-value` | *(empty)* | Optional: required label value (needs `--namespace-label`) |
| `--namespace-fetch-timeout` | `2s` | Timeout for namespace label lookups |
| `--failure-policy` | `Ignore` | VWC `failurePolicy` applied by the controller (`Ignore` or `Fail`); must match the deployed manifest or the two SSA appliers churn (env: `FAILURE_POLICY`) |
| `--webhook-timeout` | `3` | VWC `timeoutSeconds` applied by the controller (1–30); must match the deployed manifest |
| `--extra-excluded-namespaces` | *(empty)* | CSV of extra namespaces appended to the VWC namespaceSelector exclusions, after the built-ins, in order (env: `EXTRA_EXCLUDED_NAMESPACES`) |
| `--system-controller-sas` | *(empty)* | Extra control-plane identities (CSV of `namespace:name` SA shorthands or full `system:` usernames) allowed to CREATE Flux-labelled derived resources and DELETE Flux-applied resources (lifecycle); merged with built-in defaults (incl. `kube-system:namespace-controller`). A namespace literally named `system` cannot be allow-listed via shorthand (reserved-prefix guard) (env: `SYSTEM_CONTROLLER_SAS`) |
| `--enable-pprof` | `false` | Expose `/debug/pprof/*` handlers on the metrics server port (env: `ENABLE_PPROF`) |
| `--default-reconciler-sa` | `flux-reconciler` | CSV of fallback reconciler SA names accepted in the owning Kustomization/HelmRelease namespace when `.spec.serviceAccountName` is unset or the owner is unreadable; set to `""` to disable fallback (env: `DEFAULT_RECONCILER_SA`) |
| `--webhook-service-name` | `flux-drift-webhook` | Name of the backing Service referenced by the VWC (env: `WEBHOOK_SERVICE_NAME`) |
| `--webhook-service-port` | `443` | Port of the backing Service referenced by the VWC (1–65535; env: `WEBHOOK_SERVICE_PORT`) |
| `--cert-manager-inject-ca-from` | *(empty)* | Optional `cert-manager.io/inject-ca-from` annotation (`<ns>/<cert>`) applied to the VWC so out-of-band deletes self-heal `caBundle` (env: `CERT_MANAGER_INJECT_CA_FROM`) |
| `--allow-dry-run` | `false` | Allow server-side dry-run requests (`kubectl diff` / `flux diff`) with warnings instead of denying; dry-run requests never increment denial or ownership-conflict alert counters regardless of this flag (env: `ALLOW_DRY_RUN`) |
| `--shutdown-delay` | `3s` | Grace period after SIGTERM while `/readyz` reports unready before stopping the manager so endpoints drain (env: `SHUTDOWN_DELAY`) |
| `--enable-leader-election` | `false` | Enable leader election (only the leader applies the VWC) |
| `--leader-election-lease-duration` | `35s` | Interval non-leader candidates wait before force-acquiring leadership |
| `--leader-election-renew-deadline` | `30s` | Duration the leader retries refreshing leadership before giving up |
| `--leader-election-retry-period` | `5s` | Duration `LeaderElector` clients wait between action retries |
| `--leader-election-release-on-cancel` | `true` | Leader steps down voluntarily on manager shutdown |
| `--kube-api-qps` | `50.0` | Maximum queries-per-second of requests sent to the Kubernetes API |
| `--kube-api-burst` | `300` | Maximum burst queries-per-second of requests sent to the Kubernetes API |

The leader-election, logging (`--log-level`/`--log-encoding`) and `--kube-api-*` flags come from the `fluxcd/pkg/runtime` option structs (`leaderelection.Options`, `logger.Options`). The `--kube-api-qps`/`--kube-api-burst` values are applied to the rest config passed to `ctrl.GetConfigOrDie`.

Flags marked with `env:` can also be set via environment variables. CLI flags take precedence.

## Prometheus Metrics

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `flux_drift_webhook_requests_total` | Counter | `operation`, `decision` | All admission requests processed |
| `flux_drift_webhook_denials_total` | Counter | `operation`, `kind` | Denied requests only |
| `flux_drift_webhook_ownership_conflicts_total` | Counter | `kind`, `previous_owner`, `new_owner` | Dual/multiple ownership: Flux owner labels flipped between two reconcilers (owners as `namespace/name`; recorded on each `denied_wrong_flux_controller`) |
| `flux_drift_webhook_latency_seconds` | Histogram | `operation` | Request processing latency (buckets reach 10s: the 1s–3s degradation region — where cache lookups time out and `failurePolicy: Ignore` silently allows — must be visible, not collapsed into `+Inf`) |
| `flux_drift_webhook_config_updates_total` | Counter | `status` | VWC update attempts (pre-initialized for `success` and `error`) |
| `flux_drift_webhook_config_sync_success` | Gauge | *(none)* | Whether the last VWC reconciliation succeeded (`1`) or failed (`0`) |
| `flux_drift_webhook_vwc_cabundle_valid` | Gauge | *(none)* | Whether all VWC entries currently carry a non-empty `caBundle` (`1`) or not (`0`) |
| `flux_drift_webhook_owner_lookup_errors_total` | Counter | `owner_kind` | Failed reads of the owning Kustomization/HelmRelease — the root cause behind `denied_create_inventory_unavailable` denials and lost `.spec.ignore` waivers |

**Decision label values** for `requests_total`:
- `allowed_not_managed` — resource has no Flux labels
- `allowed_namespace_filter` — namespace excluded by label filter
- `allowed_owning_flux_controller` — request from the owning Flux controller
- `allowed_bypass_annotation` — bypass annotation present on existing object (UPDATE/DELETE only; never honoured on CREATE)
- `allowed_reconcile_disabled` — `kustomize.toolkit.fluxcd.io/reconcile: disabled` present on the existing object (Kustomization-owned; Flux skips it, so drift prevention is waived)
- `allowed_deletion_in_progress` — resource already being deleted (object has its own `deletionTimestamp`)
- `allowed_namespace_terminating` — DELETE while the parent namespace is terminating (cascade teardown by the namespace-controller)
- `allowed_no_flux_managed_fields` — no Flux SSA managed fields found (UPDATE, and DELETE of an inherited-label resource not applied by Flux)
- `allowed_no_field_conflict` — modified fields do not overlap with Flux-managed fields
- `allowed_drift_ignored_field` — UPDATE whose conflicting fields are all covered by the owning Kustomization's `.spec.ignore` or HelmRelease's `.spec.driftDetection.ignore`; Flux excludes them from drift detection, so the edit is allowed
- `allowed_owned_resource` — CREATE of an object with a controller `ownerReference` (Flux labels inherited from its parent)
- `allowed_system_controller` — CREATE by a recognised control-plane controller (e.g. endpoint/endpointslice controllers), or DELETE of a Flux-applied resource by one (GC cascade, Job TTL/CronJob cleanup)
- `allowed_not_in_owner_inventory` — CREATE of an object whose id is absent from the owning Kustomization/HelmRelease `.status.inventory` (Flux labels inherited from a parent, e.g. an operator-derived resource)
- `allowed_subresource` — request for a sub-resource (status/scale/…); not subject to drift prevention
- `allowed_excluded_group` — request targets an API group in `config.ExcludedGroups()` (`admissionregistration.k8s.io`); never guarded, so the webhook cannot lock itself out of its own configuration
- `denied_metadata_error` — failed to extract object metadata from the request (fail-closed; routed through the normal decision machinery, so audit-only mode logs it instead of hard-denying and the metrics see it)
- `denied_parse_error` — failed to parse objects for the field check (fail-closed defence in depth: malformed payloads normally fail metadata extraction first)
- `denied_managed_fields_error` — failed to extract managed fields (fail-closed)
- `denied_managed_fields_tampered` — non-Flux request spoofing or expanding a Flux SSA `fieldManager` (CREATE/UPDATE) or releasing Flux field ownership without a value change (managedFields wipe)
- `denied_bypass_annotation_added` — non-Flux UPDATE introducing a protection-disabling annotation (drift-prevention bypass or `reconcile: disabled`) on a Flux-applied object (two-step bypass attempt; apply it via Git instead)
- `denied_create_flux_labels` — CREATE of an object whose id is declared in the owner inventory, by a non-Flux actor (squat protection; outranks ownerReference and system-controller identities)
- `denied_create_inventory_unavailable` — CREATE with Flux labels that no signal could clear: owner inventory unreadable/empty AND no controller ownerReference AND not a recognised system controller (fail-closed, distinct from squat for observability)
- `denied_delete_flux_managed` — DELETE of Flux-managed resource
- `denied_update_flux_managed_fields` — UPDATE modifying Flux-managed fields
- `denied_wrong_flux_controller` — Flux controller modifying another controller's resource
- `allowed_unknown_operation` — unknown operation type (defence-in-depth fallback)

Every reason is a constant in `internal/webhook/reasons.go`, and the exported `AllDecisionReasons` slice is the machine-readable contract: `TestDecisionLabelContract` drives `Handle` with one fixture per reason and asserts the exact label recorded, in both directions (undocumented reason in code, or documented reason with no fixture, both fail). The previously listed `denied_diff_error` and the undocumented `denied_internal_error` were unreachable dead code and were removed.

## Prerequisites

- Go 1.27.4
- Kubernetes 1.30+ (CEL `matchConditions` are GA from 1.30)
- cert-manager installed in cluster
- FluxCD installed in `flux-system` namespace
- Kustomize 5.4+

### Key dependencies

| Dependency | Version |
|------------|---------|
| `sigs.k8s.io/controller-runtime` | v0.25.3 |
| `k8s.io/{api,apimachinery,client-go}` | v0.37.3 |
| `sigs.k8s.io/structured-merge-diff/v6` | v6.4.2 |
| `github.com/spf13/pflag` | v1.1.0 |
| `github.com/fluxcd/pkg/runtime` | v0.124.0 |

For the integration suite, `setup-envtest` provides the envtest assets (`ENVTEST_K8S_VERSION` `1.37.0`, fall back to `1.36.0` if `1.37.0` is not mirrored).

## Testing Strategy

### Unit tests

| File | Coverage |
|------|----------|
| `internal/config/config_test.go` | Slice-clone immutability on all package accessors (`FluxServiceAccounts`, `FluxReconcilerServiceAccounts`, `ExcludedNamespaces`, `ExcludedGroups`, `DefaultSystemControllerServiceAccounts`) and `BuildExcludedNamespaces` ordering & deduplication |
| `internal/webhook/handler_test.go` | All decision paths: not-managed, Flux controller (own + wrong + adoption/hand-off + non-reconciling controllers), bypass annotation (valid + single-step attack + never on CREATE + introduction denied), `reconcile: disabled` (UPDATE/DELETE allow, Helm not honoured, introduction denied), deletion in progress, namespace-teardown cascade, CREATE (inventory veto incl. forged ownerReference & system-controller, not-in-inventory allow, empty/unreadable inventory fail-closed, RBAC colon ids, Namespace inventory id, owned-resource/system-controller heuristics, spoofed Flux `fieldManager` denied), DELETE deny + cluster-scoped (ClusterRole, Namespace), UPDATE protection (container-image drift denied, HPA replicas allowed, label-strip/swap denied even with `.spec.ignore`, managedFields wipe/expansion/spoof denied, `int64 > 2^53` exact diff, Helm `Operation: Update`), `DryRun` metrics suppression & `--allow-dry-run`, audit-only mode, fail-closed error paths, sub-resource & excluded-group allows, dynamic `ExcludedNamespaces`, `CachedObjectTypes`, UPDATE `.spec.ignore` & `HelmRelease.spec.driftDetection.ignore` waivers |
| `internal/webhook/fields_test.go` | SSA managedFields extraction (`Apply` + Helm `Update`), value-based field diff (`maxDiffDepth` fail-closed, exact `int64`), hierarchy-aware conflict detection, `HasFluxApplyManager`, `CheckFluxManagedFieldsTampering`, concurrent kustomize + helm managers, `WaiveIgnoredConflicts` set algebra |
| `internal/webhook/ignore_test.go` | `parseIgnoreRules` & `parseOwnerIgnoreRules` (Kustomization `.spec.ignore` & HelmRelease `.spec.driftDetection.ignore`, fail-closed on mistyped fields), RFC 6901 JSON-pointer conversion (`jsonPointerToPath`), full target-Selector matching (`ruleMatchesObject` with bounded regex cache), `ignoreSetForObject` |
| `internal/webhook/auth_test.go` | Service account identity parsing (`IsFluxController`, `IsOwningFluxController`, `IsSystemController` control-plane allow-list incl. configurable entries, non-SA full usernames `system:apiserver`/`system:kube-controller-manager`, reserved-prefix spoof guards) |
| `internal/webhook/labels_test.go` | Flux label detection (`GetFluxManagementInfo`, `GetAllFluxManagementInfos`), bypass annotation & `reconcile: disabled` checks |
| `internal/webhook/cache_test.go` | Cache diet: `StripOwnerForCache` (non-mutating, keeps `.spec.serviceAccountName`/`.spec.ignore`/`.spec.driftDetection`/`.status.inventory`, drops annotations & managedFields), `CacheOptions` behavioral (`ByObject` must stay empty), metadata-only namespace `Get` |
| `internal/webhook/contract_test.go` | The 26-reason decision-label contract (`TestDecisionLabelContract`): bidirectional fixture check against `AllDecisionReasons` |
| `internal/webhook/bench_test.go` | Hot-path benchmarks: `ComputeFieldDiff` (realistic Deployment + 1000-entry keyed list), `GetConflictingFields`, full `Handle` UPDATE |
| `internal/controller/webhook_config_test.go` | VWC reconciliation (single wildcard rule + CEL match conditions + safety-critical defaults on both entries), `ConfigUpdated`/`ConfigRecreated`/`ConfigUpdateFailed` events (plain & annotated recreation), `Get`/`Apply` error propagation, `vwcNeedsReconcile` semantic predicate, `SetupWithManager`, custom service/port/CA gauges, dedicated `WebhookNamespace` + `FluxNamespace` exclusion order |
| `internal/metrics/metrics_test.go` | `NewMetrics` & `NewMetricsWithRegistry` (`-count=2` safe), counters/gauges/timers, label cardinality sanitization (`sanitizeOperation`, `sanitizeKind`), nil-receiver safety |
| `internal/metrics/alerts_test.go` | `PrometheusRule` alert contract (`TestPrometheusRuleAlertContract`): validates all 7 alerts in `deploy/base`, verifies every referenced `flux_drift_webhook_*` metric exists in registered collectors, checks severity/annotations/durations/PromQL delimiters, and asserts 1:1 parity with the Helm chart template |
| `cmd/webhook/main_test.go` | `formatVersion`, `parseOptionsFrom` (defaults, explicit flags, env overrides, deprecated `--discovery-interval` precedence, malformed env/flag errors), 100% `validateOptions`, `registerReadinessGates`, `warmInformerCaches`, `shutdownGate`/`newDrainingContext`, `cachesSynced`, `buildEffectiveExcludedNamespaces`, `mergeSystemControllerSAs`, `configureWebhookTLS`, and `getEnv*` helpers |
| `hack/test-helm-chart.sh` | Automated Helm chart suite (wired into `make verify-manifests` and CI `helm`): `helm lint`, 12 positive `kubeconform` renders (default, dev/prod, BYO-TLS, ClusterIssuer, Ed25519/RSA, dedicated namespace, egress, PDB, `test-connection`), and 13 negative JSON-schema & template fail-guard assertions |

### Integration tests (envtest)

A `//go:build integration` suite lives in `internal/controller/{suite_test.go, webhook_config_integration_test.go, webhook_admission_integration_test.go}` and runs against a real apiserver provided by envtest (`make test-integration`). It uses Gomega (`NewWithT`) and covers both VWC SSA/CEL reconciliation and live TLS `AdmissionReview` end-to-end flows (`TestIntegration_AdmissionWebhook_EndToEnd`). It asserts:

- real SSA `managedFields` (fieldManager `flux-drift-webhook`)
- the single wildcard rule survives the apiserver round-trip with `Scope: "*"` intact
- the safety-critical fields (`failurePolicy: Ignore`, `timeoutSeconds: 3`, `matchPolicy: Equivalent`, system-namespace `namespaceSelector`) are applied — not left to apiserver defaulting — and survive the round-trip on both entries
- from-scratch recreation after an out-of-band delete: fail-open defaults on the recreated object, `ConfigRecreated` Warning emitted once, absent on the following steady-state pass
- the production cache wiring (`webhook.CacheOptions`): a real informer serves namespace reads as `PartialObjectMetadata` with `managedFields` stripped by the transform pipeline
- the `ConfigUpdated` Event is emitted
- `ForceOwnership` idempotency (repeated Applies are stable)
- CEL `matchConditions` **compile and are accepted by the apiserver** — the only place this is checked, since the apiserver compiles the expressions on write and the unit tests run against a fake client that stores any string; plus their idempotency across repeated Applies

> **Note:** `setup-envtest` fetches the kube-apiserver/etcd binary assets from an external GitHub index (not GOPROXY); GitHub-hosted runners have the network access to fetch them, so the CI job is a **required automatic gate**. Fallbacks in restricted networks: pre-seed the assets (`ENVTEST_INSTALLED_ONLY=1`) or point `--index` at a mirror.

### Enforce-mode tests (`e2e/test-enforce.sh`)

Run against a live cluster with the webhook in **enforce** mode and Flux installed (`make test-enforce`). `test-webhook.sh` only ever checks that a warning was emitted — audit mode refuses nothing — so this is the only suite that proves the webhook **blocks**. It asserts both that the API server rejects the request and that the refusal names the expected decision, so a rejection from an unrelated cause (RBAC, validation) cannot pass for a success.

Fixtures are suspended Kustomizations — and, for the H tests, a suspended HelmRelease — with a hand-written `.status.inventory`. The webhook only reads that field, so its provenance is irrelevant, and suspending stops kustomize-controller reconciling it away — which keeps the suite offline, with no Git or OCI source. Objects that Flux "applied" are created by impersonating `system:serviceaccount:flux-system:kustomize-controller` (or `helm-controller` for the H tests); the identity matters as much as the field manager, since an inventory-declared id may only be created by Flux itself (that is E3/H3).

| Test | Decision path | Assertion |
|------|--------------|-----------|
| E1 | `denied_update_flux_managed_fields` | Manual edit of a Flux-owned field is **rejected** |
| E2 | `denied_delete_flux_managed` | Manual delete of a Flux-applied resource is **rejected** |
| E3 | `denied_create_flux_labels` | CREATE of an id declared in the owner inventory is **rejected** (squat) |
| E4 | `allowed_not_in_owner_inventory` | CREATE of an id absent from the inventory is allowed (derived object) |
| E5 | `allowed_owning_flux_controller` | kustomize-controller still reconciles its own resource |
| E6 | `allowed_bypass_annotation` | A bypass annotation applied via Flux lets a manual edit through |
| E7 | `denied_bypass_annotation_added` | Adding the bypass annotation by hand is **rejected** |
| E8 | `allowed_drift_ignored_field` | An edit to a path in the owner's `.spec.ignore` is allowed |
| E9 | `denied_update_flux_managed_fields` | `kubectl set image` on a Flux-managed Deployment is **rejected** |
| E10 | `allowed_no_field_conflict` | Writing `.spec.replicas`, which Flux never declared, is allowed |
| E11 | `allowed_subresource` | The same change through the `scale` subresource is allowed |
| E12 | `allowed_no_field_conflict` | Adding an annotation key Flux never declared is allowed |
| E13 | `denied_update_flux_managed_fields` | Changing an annotation key Flux **did** declare is **rejected** |
| E14 | `denied_managed_fields_tampered` | Spoofing a Flux `fieldManager` on non-Flux UPDATE is **rejected** |
| E15 | `denied_wrong_flux_controller` | Wrong Flux reconciler flipping ownership labels is **rejected** (and increments conflict counter) |
| E16 | `denied_update_flux_managed_fields` | Server-side dry-run edit is **rejected** (default `--allow-dry-run=false`) without incrementing denial counter |
| H1 | `denied_update_flux_managed_fields` | Manual edit of a **helm**-owned field is **rejected** |
| H2 | `denied_delete_flux_managed` | Manual delete of a **helm**-applied resource is **rejected** |
| H3 | `denied_create_flux_labels` | CREATE of an id declared in the **HelmRelease** inventory is **rejected** |
| H4 | `allowed_not_in_owner_inventory` | CREATE of an id absent from the HelmRelease inventory is allowed |
| H5 | `allowed_drift_ignored_field` | Edit to a field covered by `HelmRelease.spec.driftDetection.ignore` is allowed |

H1–H4 replay E1–E4 with HelmRelease labels and the helm-controller identity/field manager against a **real** HelmRelease CRD — previously the helm paths (hardcoded owner GVK `helm.toolkit.fluxcd.io/v2`, manager-name suffix matching) were only ever validated against fake clients that store any GVK; a wrong hardcoded API version would have disabled the entire helm side silently.

E9–E13 run against **podinfo** (vendored under `e2e/podinfo`, pinned by `PODINFO_VERSION`, labelled by the `e2e/podinfo-flux` overlay). It is the right fixture for free: its Deployment declares no `.spec.replicas` — the shape the README prescribes so an autoscaler can own that field — and it ships an HPA alongside, so the headline field-level case is testable without inventing a workload. E10 is the README's central promise and nothing exercised it end to end before.

E12 and E13 are a deliberate pair: both patch `.spec.template.metadata.annotations`, and only one is refused. Ownership is per key, not per map — too coarse and every sidecar annotation is blocked, too fine and drift on a Flux-declared value slips through.

E3, E4 and E8 are only meaningful with Flux installed: on a cluster without the CRDs the owner cannot be read and every one of them collapses into `denied_create_inventory_unavailable`, which says nothing about the logic being tested.

### Fuzzing

Eight native Go fuzz targets live in `internal/webhook/fuzz_test.go`: `Fuzz_extractMetadata`, `Fuzz_ComputeFieldDiff`, `Fuzz_FluxManagedFields`, `Fuzz_jsonPointerToPath`, `Fuzz_IgnoreRules`, `Fuzz_GetConflictingFields`, `Fuzz_StripOwnerForCache`, and `Fuzz_Handle`. The seed corpora run as part of `make test`; all targets are discovered and exercised under `make fuzz-smoketest` (each runs for `FUZZ_TIME`, default 20s).

### Integration tests (`e2e/test-webhook.sh`)

Run against a live cluster with the webhook in audit-only mode (`make test-webhook`). Exercises the decision paths:

| Test | Decision Path | Assertion |
|------|--------------|-----------|
| T1 | `allowed_not_managed` (CREATE) | No audit warning |
| T2 | `allowed_not_managed` (UPDATE) | No audit warning |
| T3 | `allowed_not_managed` (DELETE) | No audit warning |
| T4 | `denied_create_inventory_unavailable` (owner absent on the e2e cluster) | Audit warning present |
| T5 | `allowed_no_flux_managed_fields` (UPDATE) | No audit warning |
| T6 | `denied_delete_flux_managed` (genuinely Flux-applied via SSA `kustomize-controller`) | Audit warning present |
| T6b | `allowed_no_flux_managed_fields` (DELETE of inherited-label resource) | No audit warning |
| T6h | `denied_delete_flux_managed` (helm-applied via SSA `helm-controller`) | Audit warning present — the only audit-suite exercise of the helm manager matching against real apiserver `managedFields` |
| T7 | `allowed_bypass_annotation` | No audit warning |
| T8 | Excluded namespace (kube-system) | No audit warning (VWC excluded) |
| T9 | `allowed_no_flux_managed_fields` (UPDATE data only) | No audit warning |
| T10 | `allowed_namespace_terminating` (cascade deletes during ns teardown) | No would-deny in webhook logs, **plus positive proof via metrics**: the `requests_total{decision="allowed_namespace_terminating",operation="DELETE"}` counter must be >0 summed across pods (allowed decisions log at V(1), suppressed at the default level, so a healthy run's log collection is legitimately empty — logs alone can never prove the cascade was observed). Needs `curl` on the host, like T12 |
| T11 | `denied_delete_flux_managed` (DELETE of a Flux-applied Namespace, Scope `*`) | Audit warning present |
| T12 | Readiness gated on informer cache sync | T12a `/readyz?verbose` reports `[+]cache-sync ok` in steady state; T12b after revoking `list/watch` on namespaces (keeping `get`), **one pod is deleted** and its replacement must stay not-Ready for `READY_GATE_SECONDS` (default 45); T12c that pod reports `[+]webhook-server ok` **and** `[-]cache-sync failed` — the exact gap the gate closes; T12d restoring the verbs lets it become Ready |
| T13 | VWC auto-repair after out-of-band delete | `kubectl delete vwc` → the controller recreates it within 60s with rules present, `failurePolicy: Ignore` on both entries and the system-namespace selector — under **real RBAC**, exercising the ClusterRole's `create` verb on VWCs. Runs last in the audit suite (the recreated VWC has no caBundle until the enforce phase reapplies the manifest) |

> T12 reads `/readyz?verbose` over a `kubectl port-forward` (the image is distroless — no shell to exec into — and the e2e cluster is assumed to have no internet, so no curl sidecar image). It needs `curl` on the *host* and skips itself with a log if absent. It temporarily revokes `list/watch` on namespaces; the original verbs are patched back both inline and from the `EXIT` trap, so an interrupted run never leaves the cluster with crippled RBAC.
>
> It deletes **one pod** rather than doing a `rollout restart`, so the replica count stays constant and the assertion never depends on the node having spare capacity for a surge pod. That mattered concretely: when pods requested 2 CPU, the surge pod stayed `Pending`, the rollout stalled for lack of capacity rather than for lack of readiness, and a `Pending` pod carries no `Ready` condition at all for T12c to probe — so the test passed while proving nothing. Requests are 25m now, but the failure mode is worth not re-introducing.

### E2E tests (`e2e/run-e2e.sh`)

Full end-to-end (`make test-e2e`): creates a kind cluster, installs cert-manager, the Prometheus Operator `PodMonitor` and `PrometheusRule` CRDs (`deploy/base` ships a PodMonitor and a PrometheusRule, so the overlay does not apply without them) and **Flux**, deploys the webhook in audit mode, runs `e2e/test-webhook.sh`, switches to the prod overlay (enforce) and runs `e2e/test-enforce.sh` (`E1`–`E16`, `H1`–`H5`), and finally runs a live `helm upgrade --install` + `helm test` against the kind cluster.

Two third-party manifests are **committed** under `e2e/` so the suite runs offline straight after a clone, with no manual setup:

- `e2e/cert-manager.yaml` (cert-manager, pinned by `CERT_MANAGER_VERSION`)
- `e2e/podmonitor-crd.yaml` and `e2e/prometheusrule-crd.yaml` (PodMonitor + PrometheusRule CRDs, pinned by `PROMETHEUS_OPERATOR_VERSION`)
- `e2e/flux-install.yaml` (Flux, pinned by `FLUX_VERSION`) — without real Kustomization/HelmRelease CRDs the owner-inventory paths can only ever fail closed on an unreadable owner
- `e2e/podinfo/` (podinfo's kustomize manifests, pinned by `PODINFO_VERSION`) — a realistic Deployment + HPA workload for the field-level tests

`make e2e-vendor` re-downloads both at the versions pinned in the Makefile — only needed when bumping one. They cost ~107 KiB compressed, which buys a `make test-e2e` that works on a fresh clone with no network access to the cluster.

**Resource requirement:** modest since the resources were right-sized — 3 replicas × 25m CPU / 64Mi. cert-manager is the heavier part of the cluster.

## CI/CD Pipeline

Three GitHub Actions workflows live in `.github/workflows/` (all checkout steps use `persist-credentials: false`, and every job declares explicit `timeout-minutes`).

**`ci.yaml`** (with PR concurrency cancellation) runs on every pull request and push to `main`:

| Job | Purpose |
|-----|---------|
| `lint` | `golangci-lint` with `.golangci.yml` (incl. `gosec`, `goheader`, `revive`, `gocyclo <= 25`) |
| `test` | `go vet`, unit tests with `-race` and coverage, `govulncheck` (symbol-level CVE scan) |
| `verify-codegen` | fails if `go fmt`/`go vet`/`go mod tidy`/`go generate` leave the tree dirty |
| `fuzz` | `make fuzz-smoketest` (all 8 native Go fuzz targets) |
| `integration` | `make test-integration` (envtest against a real apiserver), matrixed over `ENVTEST_K8S_VERSION` 1.30.3 (the declared floor) and 1.37.0 |
| `manifests` | checksum-verified `kubeconform` validation of `deploy/base` and both overlays |
| `helm` | `./hack/test-helm-chart.sh`: `helm lint`, 12 positive `kubeconform` renders (default, dev/prod, BYO-TLS, ClusterIssuer, Ed25519/RSA, dedicated namespace, egress, PDB, `test-connection`), and 13 negative JSON-schema & render-guard tests |
| `e2e` | checksum-verified `kustomize` + `make test-e2e` (kind cluster: audit suite, enforce suite `E1`–`E16`/`H1`–`H5`, plus live `helm upgrade --install` and `helm test`) |
| `build` | multi-arch container image build (`linux/amd64,linux/arm64`) with GHA BuildKit cache, no push |

**`scan.yaml`** runs weekly (cron) and on demand with two jobs: `image-cve-scan` (Trivy on the published `:latest` image for fixable HIGH/CRITICAL CVEs) and `go-vulncheck` (`govulncheck` on `main`), each opening a deduplicated issue on findings.

**`release.yaml`** runs on `v*` tags: a `test` job (`vet`, race-enabled unit tests, `govulncheck`, `helm lint -n flux-system`, and envtest integration suite) gates the `release` job — a tag on an untested commit is never signed or published. It verifies `Chart.yaml` (`version` AND `appVersion`) and overlay image pins match the tag, builds and pushes a multi-arch image to `ghcr.io/pmialon/flux-drift-webhook` (passing `VERSION`/`COMMIT` build-args, `flavor: latest=auto` so prereleases never overwrite `:latest`, SBOM, and build provenance), signs it with cosign (keyless, GitHub OIDC), generates SLSA Level 3 provenance (`slsa-github-generator` at tag ref `@v2.1.0`), creates a GitHub release via pinned GoReleaser (`v2.20.3`: source archive, SBOM, signed checksums bundle, rendered manifest), and publishes + cosign-signs the Helm chart as an OCI artefact to `oci://ghcr.io/pmialon/charts`.

Jobs are wired to the `make` targets above, so the local `make verify` / `make ci` gate mirrors CI.

## Troubleshooting

**Webhook is blocking legitimate requests:**
1. Check the denial reason in `kubectl` output (returned as admission response message)
2. Check webhook logs: `kubectl logs -n flux-system deploy/flux-drift-webhook -f`
3. Look for the `decision` label in `flux_drift_webhook_requests_total` metric
4. To identify the owning Kustomization/HelmRelease, check the resource's labels

**Emergency bypass:**
1. Add the bypass annotation via Git: `fluxcd.io/drift-prevention-bypass: disabled`
2. Wait for Flux to reconcile — the annotation will be applied to the existing object
3. Subsequent manual changes will be allowed until the annotation is removed

**Abandoning a resource (un-manage without deleting):**
1. Add `kustomize.toolkit.fluxcd.io/reconcile: disabled` (and `kustomize.toolkit.fluxcd.io/prune: disabled` if you intend to remove it from Git) via Git
2. Wait for Flux to reconcile — kustomize-controller now skips the object, and the webhook waives drift prevention (`allowed_reconcile_disabled`)
3. Optionally remove the manifest from Git: prune is skipped, the object stays and is freely manageable
4. Kustomization-owned objects only — helm-controller has no per-object equivalent

**HPA/VPA/KEDA updates blocked:**
- This means Flux manages `.spec.replicas` via SSA (it appears in managedFields)
- Fix: remove `.spec.replicas` from the Flux-managed manifest so SSA no longer claims that field
- After Flux reconciles, the HPA can update `.spec.replicas` freely

**`denied_wrong_flux_controller` errors:**
- Two Kustomisations or HelmReleases are managing the same resource with different labels
- Fix: ensure each resource is owned by exactly one Kustomisation/HelmRelease

**Certificate/TLS errors:**
- The webhook requires cert-manager; verify the Certificate and Issuer resources are healthy
- Check: `kubectl get certificate -n flux-system flux-drift-webhook`
- Check: `kubectl get issuer -n flux-system flux-drift-webhook-issuer`

**Webhook unavailable:**
- The VWC uses `failurePolicy: Ignore` — if the webhook is down, all operations are allowed
- A PodDisruptionBudget (`minAvailable: 1`) prevents all pods being evicted simultaneously
- Monitor `flux_drift_webhook_requests_total` for gaps to detect outage windows — the shipped `PrometheusRule` (base + chart) alerts on exactly this (`FluxDriftWebhookDown`), plus failing VWC re-applies, deny spikes and ownership conflicts

## Reference Documentation

- [Google Config Sync](https://cloud.google.com/anthos-config-management/docs/how-to/preventing-local-modifications) — the drift-prevention feature that inspired this webhook
- [FluxCD documentation](https://fluxcd.io/flux/) — GitOps toolkit for Kubernetes
