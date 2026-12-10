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
├── cmd/webhook/
│   ├── main.go                         # Entry point (fluxcd/pkg/runtime option structs + controller-runtime)
│   ├── main_test.go                    # Flags, env overrides, validation, readiness gates, drain
│   ├── startup_test.go                 # Shipped args, TLS suites, readiness, every early exit of run
│   ├── zz_run_integration_test.go      # envtest: the whole program starts, applies its VWC, drains (sorts last)
│   └── parity_test.go                  # Shipped VWC (deploy/ + rendered chart) == what the controller applies
├── internal/
│   ├── config/
│   │   ├── config.go                   # Constants (labels, annotations, ports, namespace exclusions)
│   │   └── config_test.go              # Accessor clone-immutability & BuildExcludedNamespaces unit tests
│   ├── controller/
│   │   ├── webhook_config.go                       # Controller updating ValidatingWebhookConfiguration
│   │   ├── suite_test.go                           # envtest suite bootstrap (build tag: integration)
│   │   ├── webhook_config_integration_test.go      # envtest VWC SSA + CEL integration tests
│   │   ├── webhook_admission_integration_test.go   # envtest live TLS AdmissionReview integration tests
│   │   └── cache_integration_test.go               # envtest production cache wiring (metadata-only Namespaces)
│   ├── metrics/
│   │   ├── metrics.go                  # Prometheus metrics
│   │   └── alerts_test.go              # PrometheusRule metric-reference & Helm parity contract tests
│   └── webhook/
│       ├── handler.go                  # Main admission logic
│       ├── fields.go                   # SSA managedFields extraction and diff
│       ├── ignore.go                   # Kustomization .spec.ignore & HelmRelease .spec.driftDetection.ignore
│       ├── cache.go                    # Cache diet (compact owners via StripOwnerForCache, metadata-only Namespaces)
│       ├── reasons.go                  # Machine-readable decision reason constants
│       ├── auth.go                     # Flux service account & system controller detection
│       ├── labels.go                   # Flux owner kinds (labels, reconciler, GVK, ignore path), bypass annotation & opt-out marker detection
│       └── fuzz_test.go                # 8 native Go fuzz targets
├── charts/flux-drift-webhook/          # Official Helm chart (published as OCI artefact)
├── deploy/
│   ├── base/                           # Kustomize base manifests (incl. PDB, PodMonitor, PrometheusRule)
│   └── overlays/
│       ├── dev/                        # Audit-only mode
│       └── prod/                       # Enforce mode
├── hack/
│   ├── boilerplate.go.txt              # Apache-2.0 header template (enforced by goheader)
│   ├── ci-install-tools.sh             # Pinned, sha256-verified kubeconform/kustomize/shellcheck for the CI jobs
│   ├── ci-render-overlay.sh            # Renders a deploy overlay, optionally with another image (make deploy-* IMG=)
│   ├── release/                        # Release scripts shared by release.yaml and release-dry-run.yaml
│   │   ├── lib.sh                      # Registry paths, version parsing (sourced)
│   │   ├── preflight.sh                # Tag is SemVer; chart and overlays carry it
│   │   ├── build-image.sh              # Multi-arch build pushed by digest, timestamps from the commit
│   │   ├── smoke-test.sh               # Runs the pushed digest, checks version and commit
│   │   ├── push-chart.sh               # Chart packaged and pushed by digest
│   │   ├── render-manifest.sh          # Install manifest pinned as <version>@<digest>
│   │   ├── release-notes.sh            # Release notes footer (digests, verification commands)
│   │   ├── promote.sh                  # Version tags on verified digests; never moves one
│   │   ├── verify-release.sh           # The verification gate, also usable on a published release
│   │   ├── image-platforms.sh          # Per-platform digests of an index (rebuild comparison)
│   │   └── install-tools.sh            # crane, GoReleaser, slsa-verifier (version + sha256)
│   └── test-helm-chart.sh              # Helm chart suite: renders, parity with deploy/base, refused values
├── e2e/
│   ├── run-e2e.sh                      # E2E driver (kind cluster with a private kubeconfig: audit, enforce and Helm chart suites)
│   ├── lib.sh                          # Helpers sourced by the e2e scripts (context pinning, decision-pinned assertions, webhook probe)
│   ├── test-webhook.sh                 # Audit-mode tests against a live webhook (T1–T13b)
│   ├── test-enforce.sh                 # Enforce-mode tests (E1–E22, H1–H5)
│   └── test-helm.sh                    # Helm chart tests (C1–C9: install, helm test, enforcement, upgrade of a value shared with the controller)
├── .github/
│   ├── dependabot.yaml                 # Go modules, Actions, Dockerfile bases (7-day cooldown)
│   └── workflows/                      # ci, codeql, dependency-review, scorecard, scan (weekly), release, release-dry-run
├── .golangci.yml                       # golangci-lint configuration (lints the `integration` build tag too)
├── .goreleaser.yaml                    # GitHub release assets (draft; published by release.yaml)
├── .hadolint.yaml                      # hadolint configuration (make lint-docker, docker-lint job)
├── .shellcheckrc                       # shellcheck configuration (make lint-shell, shell-lint job)
├── zizmor.yml                          # zizmor configuration (make lint-zizmor, workflow-lint job)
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

# Fail if the total statement coverage of coverage.out is below COVERAGE_MIN (89)
make coverage-check

# Run the audit-mode tests against a live cluster. Refuses a kubectl context
# that is not a kind cluster unless E2E_ALLOW_NON_KIND=true; needs curl
make test-webhook

# Run the enforce-mode tests against a live cluster (same context rule; needs
# --audit-only=false, no --allow-dry-run, Flux, curl and kustomize)
make test-enforce

# Install envtest binaries into ./bin and print the asset directory
make envtest

# Run the envtest integration suite (build tag `integration`; sets KUBEBUILDER_ASSETS
# via setup-envtest — the binary assets download from an external GitHub index
# over the network; works on CI runners and workstations alike).
make test-integration

# Run full E2E tests (kind cluster + deploy + audit, enforce and Helm chart
# suites; needs docker, kind, kubectl, kustomize, helm and curl)
make test-e2e

# Re-download the vendored e2e manifests at the pinned versions (they are
# committed, so this is only needed when bumping cert-manager, the
# prometheus-operator CRDs, Flux or podinfo)
make e2e-vendor

# Smoke-test every native Go fuzz target (each runs for FUZZ_TIME, default 20s)
make fuzz-smoketest

# Run linter (golangci-lint; gosec runs via the gosec linter; the config sets
# the `integration` build tag, so the envtest suite is linted too)
make lint

# Lint the GitHub Actions workflows: actionlint (pinned in the Makefile, run with `go run`;
# it also runs shellcheck on every `run:` script when shellcheck is on the PATH) and zizmor
# (`ZIZMOR="uvx zizmor"` if it is not installed)
make lint-workflows

# shellcheck over e2e/*.sh and hack/*.sh (.shellcheckrc; hack/release/ is not in the glob)
make lint-shell

# hadolint over the Dockerfile (.hadolint.yaml)
make lint-docker

# zizmor, shellcheck and hadolint are skipped with a message when absent; with CI set they fail instead.

# govulncheck at the version pinned in the Makefile (GOVULNCHECK_VERSION; needs network)
make vulncheck

# Fail if cmd/webhook depends on kubectl, cli-runtime, kustomize or fluxcd/pkg/runtime/client
make verify-deps

# Format, vet, and tidy (tidy uses `-compat=1.27`)
make fmt
make vet
make tidy

# Build Docker image
make docker-build IMG=<registry>/flux-drift-webhook:<tag>

# Push Docker image
make docker-push IMG=<registry>/flux-drift-webhook:<tag>

# Deploy to dev (audit-only mode) / prod (enforce mode): the image pinned in the overlay,
# or IMG when it is given on the command line or in the environment
make deploy-dev
make deploy-prod IMG=<registry>/flux-drift-webhook:<tag>

# Aggregate verification: fmt vet tidy generate lint lint-workflows lint-shell lint-docker
# verify-structure verify-deps verify-build test coverage-check verify-manifests verify-dirty
make verify

# Fail if fmt/vet/tidy/generate left the working tree dirty
make verify-dirty

# Full local CI pipeline (verify + vulncheck + verify-docker + test-integration + fuzz-smoketest + test-e2e)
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

When a resource has both Kustomization and HelmRelease labels, **Kustomization takes precedence**. In practice, a resource should be owned by exactly one Flux controller, but this deterministic ordering avoids ambiguity. The order is that of `fluxOwnerKinds` in `internal/webhook/labels.go`, the one table stating what distinguishes the two owner kinds: ownership labels, core reconciler service account, owner GVK and the path of its ignore rules.

### Field-Level Protection (SSA ManagedFields)

For UPDATE operations, the webhook uses **Server-Side Apply (SSA) managedFields** to determine which fields are managed by Flux. This allows controllers like HPA, VPA, and KEDA to modify fields they own without being blocked.

**How it works:**
1. Extract Flux-managed fields from the **OLD** object's `.metadata.managedFields` (SSA `Apply` entries for `kustomize-controller`/`helm-controller`, plus `Update` entries for `helm-controller` covering classic Helm 3 upgrades — **only on objects carrying the HelmRelease ownership labels**, and never an entry written through a sub-resource). helm-controller also writes under that manager when it installs nothing: the finalizer it puts on every HelmRelease is an `Update` entry too. Counted on a HelmRelease that a Kustomization applied, it read as a spoofed Flux manager (`denied_managed_fields_tampered`) and no such HelmRelease ever reconciled in enforce mode. The tampering check (step 6) still watches every entry under a Flux manager name, whatever the labels, except those the requester writes under its own name (`ownFluxFieldManager`: the core reconciler service accounts of `--flux-namespace`). The old object is authoritative: the API server transfers field ownership to the requester **before** validating admission runs, so on the new object drifted fields are no longer attributed to Flux.
2. Compute the actual value diff between old and new objects using `sigs.k8s.io/json.UnmarshalCaseSensitivePreserveInts` (preserving exact `int64 > 2^53` values) and bounded recursion (`maxDiffDepth = 50`, failing closed on differing deep subtrees). Map keys are visited in sorted order — a `fieldpath.Set` is ordered, and inserting 100 000 changed keys in map order took seconds, longer than the API server waits (`failurePolicy: Ignore` then admits the request). **`.metadata.finalizers` is diffed per entry** (`diffFinalizers`): it is the one list whose schema never varies, a set of names each owned by whoever wrote it (`v:"<name>"` in fieldsV1), so a controller can add or remove its own finalizer next to one Git declares, and reordering records nothing.
3. Check if modified fields overlap with Flux-managed fields — **hierarchy-aware**: a modified path conflicts when it is an ancestor of a Flux-managed path, or lies inside a field Flux owns **as a whole** (nothing recorded beneath it: a scalar, an atomic list or struct). The first is what connects the schema-blind diff (which records a keyed-list edit as the whole list path, e.g. `.spec.template.spec.containers`) to Flux's fieldsV1 (which records members *inside* the list, `k:{"name":...}`). Trade-off: any change inside a keyed list Flux partially owns counts as a conflict, even for entries Flux does not declare (conservative deny; the bypass annotation is the escape hatch). **Ownership is per key, not per map**: an `Update` entry (classic Helm install, no server-side apply) records every map it created as a member of its own next to the keys — `f:annotations: {".": {}, "f:meta.helm.sh/release-name": {}}` — and that `"."` does not make the map's other keys Flux's (`fieldpath.Set.Leaves()` in `GetConflictingFields`). Reading it as the whole subtree refused every annotation a controller adds to a Helm-installed object: the volume binder's provisioner annotations on a PVC (never provisioned), the deployment controller's `deployment.kubernetes.io/revision`, sent through `deployments/status` (rollout never progresses). Hand-written fieldsV1 fixtures do not have the `"."`; the envtest suite creates the object the way Helm does.
4. **ALLOW** if no overlap (e.g., HPA updating `.spec.replicas` when Flux doesn't manage it)
5. **DENY** if overlap exists (user trying to modify a Flux-managed field)
6. **DENY** (`denied_managed_fields_tampered`) if a non-Flux request tampers with Flux SSA `managedFields`: spoofing a Flux `fieldManager` (`kustomize-controller*` / `helm-controller*`) on CREATE or UPDATE, expanding an existing Flux `fieldManager`'s `fieldsV1` on UPDATE, or shrinking the Flux entry between old and new without an overlapping value change (e.g. wiping `.metadata.managedFields`, which would silently disarm the field check for every later request). A root `""` `.spec.ignore` pointer waives nothing at all — the ignore set is a field-path set, which cannot hold the empty path — so it waives neither a value conflict nor a `managedFields` wipe.

The management gate evaluates the **old** object's labels first on UPDATE (falling back to the new labels only for initial adoption of an unlabelled object): stripping or swapping the Flux ownership labels in a non-Flux UPDATE is always denied (`denied_update_flux_managed_fields`), even when `.spec.ignore` covers broad paths such as `/metadata/labels` or `""`.

**Deletion by proxy.** A non-Flux UPDATE that names a new owner in `.metadata.ownerReferences` of a Flux-applied object is denied (`denied_owner_reference_added`). The garbage collector deletes a dependent once its owners are gone — at once when the named owner never existed — and that DELETE arrives under an identity bypass 8 lets through, so without this guard `patch` rights on an object were enough to delete it. An owner is identified by API group/`kind`/`name`/`uid`: re-pointing an existing reference counts; removing one, flipping `controller`/`blockOwnerDeletion` or rewriting only the version (Cluster API does after a CRD version bump) does not. In-tree adopters are not exempt under per-controller credentials: a StatefulSet whose `persistentVolumeClaimRetentionPolicy` is not `Retain` adds itself as owner of its PVCs, so PVCs kept in Git need `/metadata/ownerReferences` in the owner's ignore rules or `--system-controller-sas=kube-system:statefulset-controller`. Exempt: the identities allowed to delete Flux-applied objects (`IsSystemController`; `--system-controller-sas` is where to list an operator that adopts Flux-applied objects, e.g. Cluster API), and objects whose owning Kustomization/HelmRelease lists **exactly** `/metadata/ownerReferences` in its ignore rules (`allowed_drift_ignored_field` — a broader pointer such as `/metadata` or `""` says nothing about garbage collection and does not waive it). Inherited-label objects are unaffected: they are directly deletable anyway.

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

1. **Sub-resource requests**: allowed (`allowed_subresource`), with one exception — an **UPDATE** through `status` or `finalize` (`config.MetadataSubresources`) is evaluated like an UPDATE on the main resource. For built-in kinds the API server stores metadata written there on the parent (which fields survive varies by kind — a Deployment keeps its labels, a Pod its ownerReferences): `patch <resource>/status` was enough to add the bypass annotation, strip the Flux labels or name a new owner without the webhook being called. Validating admission runs after the sub-resource strategy has reset what it does not store, so the request carries the old and new parent exactly as they would be persisted and every guard below applies unchanged; a controller writing metadata Flux does not declare (the cloud provider's service controller adds its load-balancer finalizer through a status patch) gets `allowed_no_field_conflict`. Every other sub-resource stays out of scope: `scale`, `ephemeralcontainers` and `resize` keep the stored metadata (checked against a real API server), custom resources keep it on `status` too, and the rest (`eviction`, `binding`, `exec`, …) do not carry the parent object.
2. **Owning Flux controller**: Requests from the matching core Flux reconciler in `flux-system` (`kustomize-controller` for Kustomization-owned objects, `helm-controller` for HelmRelease-owned objects; non-reconciling controllers like `source-controller` or `notification-controller` do not qualify) — only if they are the controller that owns the resource (labels unchanged, or initial adoption of an unlabelled object). For dual-labelled objects (carrying both Kustomization and HelmRelease labels), either owning reconciler qualifies while labels stay intact. If a different Flux controller tries to modify the resource's ownership labels, it is denied (`denied_wrong_flux_controller`), unless the existing object carries `fluxcd.io/drift-prevention-bypass: disabled` or (for Kustomization-owned objects) `kustomize.toolkit.fluxcd.io/reconcile: disabled` to allow an intentional hand-off. A flip is also allowed when the previous owner **no longer exists** (`allowed_owning_flux_controller`, message `… the previous owner <ns>/<name> no longer exists`): an owner deleted without pruning, or renamed, leaves objects nobody can deliver a hand-off annotation for. "No longer exists" means the read of **every** owner named by the old labels answered NotFound for the object itself; an owner that could not be read (no client, kind not served, timeout, forbidden, a 404 for the resource rather than the object) proves nothing and keeps the deny. No ownership conflict is recorded for such an adoption, and the adopted object is protected again under its new owner. In **multi-tenant mode**, Flux reconciles tenant resources by impersonating a per-tenant service account. The webhook resolves the legitimate identity dynamically: it reads `.spec.serviceAccountName` from the owning Kustomization/HelmRelease (looked up via the labels) and only accepts `system:serviceaccount:<owner-ns>:<that-sa>`. If the owner cannot be read or sets no service account, it falls back to `--default-reconciler-sa` (default `flux-reconciler`; set to `""` to disable fallback in strict multi-tenant clusters) — accepted **only in the owner's namespace** (`fluxInfo.ControllerNS`, which comes from the object's labels and is therefore known even when the owner is unreadable); a look-alike `flux-reconciler` SA in any other namespace does not qualify, and a service account outside the owner's namespace is answered without reading the owner. Owner lookups use the controller-runtime cache (requires get/list/watch RBAC on kustomizations and helmreleases).
3. **Bypass annotation**: `fluxcd.io/drift-prevention-bypass: disabled` — must already exist on the **old** object (applied via Git/Flux). Never honoured on **CREATE** (there is no pre-request state proving Git provenance — otherwise including it in the created object would defeat the CREATE protection, inventory veto included). Adding the annotation in the same UPDATE request is blocked to prevent single-step bypass attacks, and a non-Flux UPDATE **introducing** protection-disabling metadata on a Flux-applied object is denied outright (`denied_bypass_annotation_added`): this annotation, or one of the opt-out markers Flux honours on the in-cluster object — `kustomize.toolkit.fluxcd.io/reconcile: disabled` and `kustomize.toolkit.fluxcd.io/ssa: ignore` (no more apply nor prune), `kustomize.toolkit.fluxcd.io/prune: disabled` (the object outlives its removal from Git), `helm.toolkit.fluxcd.io/driftDetection: disabled`, and Helm's own `helm.sh/resource-policy: keep` (read on the live object: Helm then leaves it behind on upgrade, rollback and uninstall). The markers are matched the way Flux matches them (`fluxcd/pkg/ssa` `utils.AnyInMetadata`): as a label **or** an annotation, value compared case-insensitively — none of them overlaps the Flux field set, so the field check alone lets them through. Inherited-label objects (no Flux fieldManager) are not affected by this guard.
3b. **Reconcile disabled** (Kustomization-owned, UPDATE/DELETE): the annotation `kustomize.toolkit.fluxcd.io/reconcile: disabled` on the **old** object is honoured as a bypass (`allowed_reconcile_disabled`) — kustomize-controller skips such objects entirely, so drift prevention on them would be incoherent (Flux neither corrects nor reapplies). helm-controller has no per-object equivalent, so HelmRelease-owned objects are unaffected. The waiver is deliberately narrower than the introduction guard of bypass 3: only the exact-case annotation is honoured, so a label or other-case spelling planted before that guard existed never turns into a bypass. **kustomize-controller never delivers this marker itself** — it skips the apply as soon as the desired *or* the in-cluster object carries it — so declaring it in Git on an existing object changes nothing in the cluster: it reaches an object only out-of-band, before enforcement or under the bypass annotation.
3c. **Drift-ignored fields** (Kustomization `.spec.ignore` and HelmRelease `.spec.driftDetection.ignore`, UPDATE): a modified field that overlaps the Flux-managed set is waived when it is covered by the owning Kustomization's `.spec.ignore` (Flux v2.9+) or the owning HelmRelease's `.spec.driftDetection.ignore` — Flux excludes those paths from drift detection, so blocking a manual edit would be incoherent (`allowed_drift_ignored_field`). Each ignore rule's `paths` are RFC 6901 JSON pointers; its optional `target` Selector (group/version/kind/name/namespace as anchored regexes, each request spending at most `selectorRegexBudget` of regex work, estimated from the parsed pattern before it is compiled — a pattern such as `(?:a{990}){1000}` compiles for seconds and a hundred megabytes; over budget, the rules waive nothing — + `labelSelector`/`annotationSelector`) is matched against the **old** object, mirroring `fluxcd/pkg/ssa/jsondiff`. The owner is read from the controller-runtime cache **only on the would-deny path** (no extra RBAC; same get/list/watch on kustomizations/helmreleases). Fail-closed: an unreadable owner or a malformed/mistyped rule waives nothing, and neither do the rules of an owner whose ignore list exceeds 64 KiB of JSON (`maxIgnoreRulesBytes`, measured on the Go-marshalled list): they are not cached. **Limitation:** the value diff is schema-blind and collapses a keyed-list/array edit to the list path, so ignore pointers that descend into an array index or keyed-list member (e.g. `/spec/template/spec/containers/0/image`) do **not** waive — only pointers at or above the collapsed list path do. A root `""` pointer waives nothing: the ignore set cannot hold the empty path.
4. **Deletion in progress**: the object itself has a `deletionTimestamp` set (`allowed_deletion_in_progress`) — on DELETE, and on an **UPDATE that only lifts finalizers** (`.metadata.finalizers`, and `.spec.finalizers` of a Namespace) from an object already being deleted: a finalizer Git declares could otherwise never be removed and the object stayed `Terminating` for good. Nothing else is waived on such an UPDATE (other Flux-declared fields, ownership release, bypass metadata are checked as usual), and the API server accepts no new finalizer at that point. **Or** (DELETE only) its parent **namespace is terminating** (`allowed_namespace_terminating`). The namespace teardown case covers cascade deletes issued by the kube `namespace-controller`: finalizer-free Flux children are deleted directly and never carry their own `deletionTimestamp`, so without this the webhook would block teardown and wedge the namespace in `Terminating`. The signal is the parent namespace's `deletionTimestamp` (looked up via the controller-runtime cache, reusing `--namespace-fetch-timeout`; fail-closed if the namespace cannot be read), which a single manual child DELETE cannot fabricate, so live-namespace protection is unchanged. The cached lookup requires get/list/watch RBAC on namespaces (the informer performs a cluster-wide list+watch — `get` alone breaks the cache sync and silently disables both this bypass and the `--namespace-label` filter).
5. **No Flux-managed fields** (UPDATE and DELETE): if no Flux controller appears in `managedFields`, the resource was not applied by Flux — it carries Flux labels only by inheritance (e.g. an `Endpoints`/`EndpointSlice` that inherited its parent `Service`'s labels). The operation is allowed (`allowed_no_flux_managed_fields`).

For **CREATE** there is no prior object whose `managedFields` would prove a Flux apply (the request's own entry only names the requester's field manager, which is how a spoofed Flux manager is caught). The owning Kustomization/HelmRelease `.status.inventory` is consulted **first** and is authoritative when readable:

6. **Owner inventory** (CREATE): the object's id (`<namespace>_<name>_<group>_<kind>`) is looked up in the owner `.status.inventory` (the owner is the one already fetched for multi-tenant SA resolution — no extra RBAC). If the id is **present**, the object is genuinely Flux-declared and only Flux may create it: **denied regardless of any `ownerReference` or requester identity** (`denied_create_flux_labels`) — the API server does not validate `ownerReferences` on CREATE, so a forged controller reference must not enable squatting. If the id is **absent**, Flux does not manage it; the labels are inherited from a parent (e.g. an operator-generated `VMServiceScrape` derived from a Flux-applied `ServiceMonitor`) — allowed (`allowed_not_in_owner_inventory`, after the heuristics below get a chance to attribute a more specific reason). Genuine Flux applies never reach this path — they arrive as the owning Flux controller and are allowed at signal 2.
7. **Controller `ownerReference`** (CREATE): if the object has a controller `ownerReference` (and its id is not vetoed by the inventory), it is a derived/owned child whose Flux labels are inherited from its parent (e.g. `EndpointSlice`→`Service`, `CertificateRequest`→`Certificate`, including operators outside `kube-system` such as cert-manager). Allowed (`allowed_owned_resource`).
8. **Recognised system controller** (CREATE and DELETE): requests from a recognised Kubernetes control-plane controller (defaults `kube-system:generic-garbage-collector`, `kube-system:namespace-controller`, `kube-system:endpoint-controller`, `kube-system:endpointslice-controller`, `kube-system:endpointslicemirroring-controller`, `kube-system:ttl-after-finished-controller`, `kube-system:cronjob-controller`, `kube-system:pod-garbage-collector` and `kube-system:node-controller` (Pods of a gone or tainted node — a Flux-applied bare Pod otherwise outlives its node), plus the non-SA component identities `system:apiserver` — the CRD finalizer deleting instances of a deleted CRD — and `system:kube-controller-manager` — KCM running without `--use-service-account-credentials`) are allowed (`allowed_system_controller`). On **CREATE** this covers classic `Endpoints`, which carry **no** `ownerReference`. On **DELETE** it covers legitimate lifecycle removal of Flux-applied resources — the garbage collector during cascade deletion, the TTL-after-finished/CronJob controllers cleaning up completed Jobs, and the apiserver's CRD cleanup (humans and tenants never carry these identities; full-username entries only match reserved non-SA `system:` usernames, and conversely a service account's `namespace:name` shorthand never matches a `system:`-prefixed entry — a SA named `apiserver` in a namespace named `system` would otherwise spoof `system:apiserver`). The same identities are exempt from the ownerReference guard on UPDATE (whoever may delete an object may hand it to the garbage collector). The list is extensible via `--system-controller-sas` / `SYSTEM_CONTROLLER_SAS` (CSV of `namespace:name` SA shorthands or full `system:` usernames, merged with the defaults).

When the inventory **cannot be read** (owner missing, empty inventory, cache lag) and neither heuristic matches, the CREATE fails closed with the distinct reason `denied_create_inventory_unavailable`, so enforce-mode rollouts can tell owner/cache trouble from genuine squats.

> **Design note:** treating the inherited Flux **label** as proof of management is the root cause of false positives on derived objects. The non-inheritable proof of management is the Flux SSA `fieldManager` (mirrors Google Config Sync, which keys management off a self-referential `resource-id` annotation rather than an inheritable label).

### Known Limits (by design)

`README.md` ("Known Limits") is the operator-facing list; the ones that follow from the design above, so that nobody "fixes" them by accident:

- **Only declared fields are pinned.** A field absent from Flux's `managedFields` belongs to whoever writes it (`allowed_no_field_conflict`) — the property that lets an HPA own `.spec.replicas` also lets a `patch` add `initContainers` or set `serviceAccountName` when Git is silent on them. Config Sync has the same model.
- **The CREATE veto needs Flux labels naming the declaring owner.** An unlabelled CREATE never reaches the webhook (`objectSelector`); one naming an owner whose inventory does not list the id is a derived object. Neither is protected afterwards (no Flux `fieldManager`).
- **`admissionregistration.k8s.io` is exempt as a whole**, Flux-managed policies and webhook configurations included: guarding it risks locking the webhook — or every cainjector-managed webhook — out of repair.
- **Lifecycle controllers may delete** (bypass 8). Adding an owner is guarded; an undeclared `spec.ttlSecondsAfterFinished` on a finished Job is not.
- **Sub-resources that do not carry the parent are not evaluated.** Two of them act on a Flux-applied bare Pod: `pods/eviction` deletes it without a DELETE request on `pods` (guarding it would wedge node drains), and `pods/binding` copies the Binding's annotations — the bypass annotation included — onto a Pod that is not scheduled yet. Both requests carry an Eviction or a Binding, never the Pod, and no Flux label for the `objectSelector` to match.
- **Other sub-resources that carry the parent are not evaluated either** (only `status` and `finalize` are). Two narrow cases follow: `certificatesigningrequests/approval` persists metadata, so whoever may approve a Flux-applied CSR may annotate it; and on a custom resource with top-level fields besides `spec` and `status`, a forced server-side apply through `status` takes those fields' ownership from Flux without storing a value — the CEL pre-filter only forwards sub-resource writes that change metadata — after which they are no longer pinned. Both need rights (`approval`, `patch <resource>/status`) that tenants rarely hold. Forwarding every sub-resource (`*/*`) and comparing managedFields in CEL was weighed and left out: the condition's cost grows with the object, and a matchCondition that exceeds its budget follows `failurePolicy`.
- **Ten `Update` field managers fold the oldest away.** The API server keeps ten `Update` entries per object and merges the oldest into one named `ancient-changes`. On an object Helm installed without server-side apply, helm-controller's entry is such an entry and the only record that Flux applied it; eleven writes under distinct field-manager names fold it, and through `status` they never reach the webhook. The handler therefore reads the folded entry as the Helm install (`helmEntryFolded`, `withFoldedHelmInstall`) on any object carrying the HelmRelease labels with nothing left under helm-controller's name — **unless the HelmRelease inventory was read and does not list the object**, the one proof that it carries the labels by inheritance. An inventory that cannot be read (owner gone, never reconciled, cache lag) takes no protection away, exactly as for an object whose helm-controller entry is intact. Consequences, by design: what other folded writers owned is pinned too until the next Helm upgrade writes a fresh entry; and a derived object with Helm labels, a folded entry and an unreadable owner is guarded like an install until the owner can be read. Server-side apply (`Apply` entries) is not subject to the cap.
- **Deleting the container deletes the content.** A Namespace or CRD that Flux does not manage is not protected, and its teardown removes the Flux-applied objects inside (`allowed_namespace_terminating`, `system:apiserver`). Declare the Namespace or CRD in Git to have it guarded.
- **An object whose owner is gone belongs to the next Flux reconciler that takes it** (bypass 2). Any identity the webhook recognises as a Flux reconciler — tenant reconcilers included — may relabel an object whose previous Kustomization/HelmRelease no longer exists, if RBAC lets it patch the object. Nothing reconciles an orphan, so there is no desired state left to protect; RBAC is the authority. The consequence to keep in mind: guard-rails a platform Kustomization applies into a tenant namespace (NetworkPolicy, ResourceQuota, RoleBinding) are adoptable by that tenant's reconciler for as long as the platform Kustomization does not exist — deleted without pruning, or between the two halves of a rename. Absence is read from the informer cache, so an owner created a moment ago can read as absent until the cache has it. Restricting cross-namespace adoption to the core controllers was weighed and left out: tenant-to-tenant adoption after a rename is the case the waiver exists for.
- **`failurePolicy: Ignore` makes the guard best-effort.** A webhook that is down, slower than `timeoutSeconds` or out of memory admits the request unchecked; so does a `matchCondition` that errors. `Fail` closes that at the price of refusing every write to Flux-labelled objects — Flux's own included — while the webhook cannot be called. `SECURITY.md` states the model for operators.

### Webhook Rules (static, CEL-filtered)

The VWC carries **one wildcard rule** per webhook entry — `apiGroups` and `apiVersions` `["*"]`, `resources: ["*", "*/status", "*/finalize"]`, `Scope: "*"` — with the API-group exclusions expressed as CEL `matchConditions` (`request.resource.group != "admissionregistration.k8s.io"`, one condition per entry in `config.ExcludedGroups()`). Every kind the cluster serves is covered, including CRDs installed at any moment.

`"*"` selects every resource and **no** sub-resource, hence the two named ones (`config.MetadataSubresources`, see bypass 1). A last `matchCondition`, `subresource-changes-metadata`, keeps them cheap: a sub-resource request is forwarded only when it is an UPDATE whose `labels`, `annotations`, `ownerReferences` or `finalizers` differ between `oldObject` and `object`. Status is written constantly and almost never together with metadata, so a plain status write — every controller, every autoscaler sync — never costs a round-trip. Like the group exclusion it is an optimisation: the handler evaluates whatever `status`/`finalize` UPDATE reaches it.

> **`request.subResource` is absent, not empty, on a main-resource request.** Reading it without `has()` is a CEL evaluation error, and an erroring `matchCondition` follows `failurePolicy`: under `Ignore`, every request would be admitted without the webhook being called — a silent, total disarm that no unit test can see (the fake client stores any string). The condition therefore starts with `!has(request.subResource)`, and the envtest suite installs the VWC with `failurePolicy: Fail` so that an expression that errors fails every step loudly.

This replaced periodic `ServerGroupsAndResources()` discovery with a rule per GroupVersion. That approach left a window of up to one refresh interval before a new CRD was covered, and rewrote a rule list that grew with the cluster's API surface on every refresh. The `internal/discovery` package and the `flux_drift_webhook_discovery_errors_total` metric were removed with it; the controller now only re-applies the VWC on `--vwc-resync-interval` to re-assert ownership after an out-of-band edit — and once when it starts (a channel source in `SetupWithManager`): a configuration deleted while no replica was leading raises no watch event, and the webhook would otherwise run ready and intercept nothing.

> **The deployed manifests ship the real rules, byte-identical to the controller's apply.** The rules and `matchConditions` are static, so `deploy/base` and the chart carry the same wildcard rule + CEL conditions the controller SSA-applies — both appliers converge on identical values and co-own the fields without churn (`TestShippedVWCMatchesControllerApply` in `cmd/webhook/parity_test.go` renders `deploy/` and the chart and compares each with what the controller builds from the flags the rendered Deployment passes). `rules` is an **atomic** list: the earlier `rules: []` "bootstrap" meant every reconciliation by a GitOps applier (kustomize-controller applies with Force) wiped the controller-applied rules, silently disarming the webhook until the next `--vwc-resync-interval` tick.

> **From-scratch recreation and semantic update reconciliation.** `buildWebhookEntry` applies the safety-critical fields — `failurePolicy: Ignore`, `timeoutSeconds: 3`, `matchPolicy: Equivalent`, `clientConfig.service` (`name`, `namespace`, `path`, `port`) and the system-namespace `namespaceSelector` (`kube-system`/`kube-public`/`kube-node-lease` + the webhook's own namespace + extras) — so a VWC deleted out-of-band and recreated by the controller never gets the apiserver defaults (`failurePolicy: Fail`, no selector). When `--cert-manager-inject-ca-from` (`CERT_MANAGER_INJECT_CA_FROM`) is configured (set by default in `deploy/base` and the Helm chart when `certManager.enabled=true`), the controller also SSA-applies `cert-manager.io/inject-ca-from`, allowing `cert-manager-cainjector` to self-heal `caBundle` automatically after an out-of-band delete (still surfaced by a `ConfigRecreated` **Warning** Event and tracked by the `flux_drift_webhook_vwc_cabundle_valid` gauge). On Update events, the predicate `vwcNeedsReconcile` ignores metadata and `clientConfig.caBundle`-only changes (zero reconcile loop with `cainjector`) while reconciling immediately on any semantic spec/rule/selector/annotation drift. The VWC informer is field-scoped by `metadata.name` in `main.go` (outside `webhook.CacheOptions`). RBAC is least-privilege: the ClusterRole's only rule on ValidatingWebhookConfigurations is scoped via `resourceNames` to the managed VWC for every verb it grants (`create`, `list`, `watch`, `patch`) — the informer is field-scoped on `metadata.name`, so the API server authorizes its list+watch against that name, and the controller only writes through server-side apply, authorized as a `create` or a `patch` of that name. `get` and `update` are not granted. **The field selector in `main.go` and this rule must change together**: an unscoped list is Forbidden and the cache never syncs. A namespaced Role (`flux-drift-webhook-leader-election`) holds the leader-election lease (`flux-drift-webhook-leader`) and `get` on the backing Service by name; the controller does not read the Service yet — the grant is there for a check before recreation that has not landed, and that read will have to go through the uncached API reader (no `list`/`watch` is granted, so an informer on Services could not sync).

> **Kubernetes floor: 1.30.** `matchConditions` is GA from 1.30 (alpha and gated off in 1.27, beta in 1.28). On an older server the field is pruned silently, leaving the wildcard rule with no exclusion — the webhook would then receive requests for its own configuration. It would still **allow** them (see the handler guard below), so the degradation is extra traffic rather than breakage, but 1.30 is the supported floor and the chart declares `kubeVersion: ">=1.30.0-0"`.

> **The webhook cannot lock itself out.** The handler independently allows any request whose `req.Resource.Group` is in `config.ExcludedGroups()` (`allowed_excluded_group`), so the CEL exclusion is an optimisation, not a safety-critical mechanism. This matters because a VWC deployed *by Flux* carries Flux labels and a Flux `fieldManager`: without the handler guard, a pruned or mis-scoped `matchCondition` would make the webhook deny every write to its own configuration — including the repair.

`Scope: "*"` — cluster-scoped Flux-managed objects (Namespaces, CRDs, ClusterRoles, PVs, …) are protected too; with `Namespaced` scope, `kubectl delete namespace` was an unguarded mass-delete primitive. The objectSelector keeps unlabelled cluster-scoped objects out of the webhook. Semantics worth knowing: for a **Namespace** object the request namespace is the namespace's own name (so the namespaced code paths apply, and the VWC `namespaceSelector` matches the namespace's own labels — system namespaces stay exempt); for **other** cluster-scoped kinds the request namespace is empty (always in scope; the `--namespace-label` filter and the namespace-terminating bypass do not apply). The legitimate way to delete a Flux-managed namespace is removing it from Git — Flux prunes it as the owning reconciler.

The VWC carries **two webhook entries** (`kustomize.<name>` and `helm.<name>`), each with an `objectSelector` requiring the corresponding Flux ownership label (`kustomize.toolkit.fluxcd.io/name` / `helm.toolkit.fluxcd.io/name`, operator `Exists`). Two entries express the OR a single label selector cannot: the API server only forwards requests for objects carrying at least one Flux ownership label, sparing every unrelated write a webhook round-trip. The selector matches the **old or the new** object on UPDATE/DELETE, so stripping the labels in a request cannot dodge interception; the in-handler `allowed_not_managed` gate remains as defence in depth. The API server evaluates `matchConditions` **after** the rules and both selectors, so the CEL runs only for objects already carrying a Flux label. An object carrying both labels is evaluated by both entries (idempotent decision, double-counted metrics — rare edge).

### Serving Certificate

With cert-manager, `deploy/base` and the chart (`certManager.issuer.create=true`) ship two tiers: a self-signed issuer (`<name>-issuer`) that only issues the CA Certificate `<name>-ca` (ECDSA P-256, 10 years), and the Issuer `<name>-ca-issuer` that signs the serving Certificate. cainjector copies `ca.crt` of the serving Secret into `caBundle`: issued by a self-signed issuer the serving certificate is its own `ca.crt`, so each renewal is a new trust anchor, which cainjector before cert-manager 1.19 swaps in at once while the pods still serve the previous certificate — admission calls fail TLS verification and `failurePolicy: Ignore` lets requests through unchecked until the kubelet refreshes the Secret volume (from 1.19 on cainjector keeps the previous anchor next to the new one). With a CA, renewals of the serving certificate leave `caBundle` untouched. A renewal of the CA itself (after two thirds of its 10 years) reaches `caBundle` at the next renewal of the serving certificate, and that one renewal changes the trust anchor as before. `certManager.issuer.kind` applies to the bootstrap issuer alone; the CA Certificate, its Secret and the CA Issuer always live in the release namespace. `certManager.issuer.create=false` and `certManager.enabled=false` are unchanged: no CA is rendered. Upgrading an install that used the single self-signed tier re-issues the serving certificate once. The CA key settings are not configurable.

### Helm and the Controller on One Object

A chart install leaves two field managers on the VWC: Helm's (`helm`) and the controller's server-side apply (`flux-drift-webhook`). Three behaviours follow, none of them fixed in code; `e2e/test-helm.sh` works around the first two and guards the third:

- **Uninstall.** Helm deletes the VWC before the Deployment; the leader, still running, takes that for an out-of-band delete and recreates it (`ConfigRecreated`). The release can be gone while a VWC without Helm's ownership metadata stays behind, pointing at a Service that no longer exists: it blocks nothing under `failurePolicy: Ignore`, but `helm uninstall --wait` times out on it and a later `helm install` refuses to adopt it. `kustomize build | kubectl delete -f -` has the same effect. The chart README documents the two commands to run after an uninstall. Timing-dependent: reproduced with Helm 4.3.0, not in one run with Helm 3.22.1.
- **Lease.** The leader's Role and RoleBinding are deleted while the pod is still draining, so the Lease cannot be released: it stays held for the lease duration (35s) and survives a reinstall, during which nobody applies or repairs the VWC.
- **Upgrade with Helm 4.** Helm 4 applies server-side and stops on a field the controller owns with another value (`webhook.failurePolicy`, `webhook.timeoutSeconds`, `webhook.extraExcludedNamespaces`, `service.port`, `service.name`, `config.fluxNamespace`, or a chart version shipping other rules) unless `--force-conflicts` is passed. While a pod of the previous revision holds the lease it puts the previous value back; the new one settles once a pod of the new revision leads. Helm 3 merges client-side and helm-controller forces conflicts.

### Leader Election

Leader election is **opt-in** (default off) and driven by the `fluxcd/pkg/runtime` `leaderelection.Options` via `--enable-leader-election` (with tunable lease/renew/retry durations and release-on-cancel). The `LeaderElectionID` is `flux-drift-webhook-leader`. The deploy overlays pass `--enable-leader-election=true`. All replicas serve admission requests, but only the leader updates the `ValidatingWebhookConfiguration`. This prevents conflicting SSA patches from multiple replicas.

### Manager Bootstrap

`cmd/webhook/main.go` bootstraps the controller-runtime manager from the `fluxcd/pkg/runtime` option structs (version: see the Key dependencies table), using `spf13/pflag` (not the stdlib `flag` package). `main` only maps an error to exit status 1: `run(ctx, args, stdout, stderr, restConfig)` parses and reports, `serve` validates, builds the manager and runs it until the context is cancelled — both return their error instead of exiting, so the unit tests drive every way of stopping before serving and the envtest suite starts the whole program:

- **Logging**: `logger.NewLogger` / `logger.SetLogger` (the bespoke zap logger was removed in favour of `fluxcd/pkg/runtime/logger`)
- **Leader election**: `leaderelection.Options` (see above)
- **pprof**: opt-in via `--enable-pprof` (`ENABLE_PPROF`, default `false`); when enabled, `pprof.GetHandlers()` is registered on the metrics server port
- **TLS**: webhook server listener enforces TLS 1.2+ with modern AEAD ECDHE cipher suites (`configureWebhookTLS`)
- **Probes & graceful drain**: `probes.SetupChecks` (ping only), plus three `readyz` checks — `webhook-server` (gated on `StartedChecker()` so the pod only reports Ready once the TLS listener is serving), `cache-sync` (gated on initial informer cache sync; `cachesSynced` reports `NeedLeaderElection() == false` so it runs on every replica), and `shutting-down` (`shutdownGate`). On `SIGTERM`/`SIGINT`, `newDrainingContext` immediately flips `shutting-down` unready so Kubernetes removes the pod from Service endpoints, then waits `--shutdown-delay` (default `3s`) before cancelling the manager context so in-flight admission calls drain cleanly (paired with `terminationGracePeriodSeconds: 30` in manifests/chart)
- **Version & build metadata**: `version` and `commit` vars injected via `-ldflags` (`Dockerfile`, `Makefile`, `release.yaml`), exposed via `--version` and logged at startup
- **Namespace decoupling**: `--flux-namespace` selects which namespace's ServiceAccounts count as owning Flux controllers, while `--webhook-namespace` (defaults to `--flux-namespace`) drives `LeaderElectionNamespace` and `WebhookConfigReconciler.WebhookNamespace`; both namespaces are excluded from VWC interception and in-handler checks (`config.BuildExcludedNamespaces`, the single builder shared by the handler and the VWC controller) so the webhook can run in a dedicated namespace without self-deadlocking or churning SSA
- **Informer pre-warm**: `warmInformerCaches` registers the informers the handler reads (`webhook.CachedObjectTypes()`: Namespace as `PartialObjectMetadata`, Kustomization, HelmRelease) using the signal context before `mgr.Start`, so they are covered by the initial cache sync instead of being created lazily by the first request that needs them. A type whose CRD is absent (e.g. no helm-controller) is skipped with a warning, not fatal. At request time an owner kind the API server does not serve is remembered for 30s per kind (`ownerKindUnservedTTL`) and answered "unreadable" without calling the client: each such read otherwise costs a discovery round-trip behind a client-side rate limiter that outlasts the lookup timeout, and requester-chosen labels select the kind. Only a NoMatch answer is remembered, and the pre-warm does not prime that memory
- **Cache diet**: the informers are cluster-wide and grow with the GitOps estate, while the container runs under a small memory limit, so `webhook.CacheOptions()` caches only what the handler reads: every object loses `.metadata.managedFields` (the handler reads managedFields from the admission request, never the cache); Kustomizations/HelmReleases are reduced to `.spec.serviceAccountName`, the drift-ignore rules (`.spec.ignore`, `.spec.driftDetection.ignore`) as their JSON text and `.status.inventory` as one newline-delimited string of entry ids, each at its original path, plus essential metadata without `annotations` or `managedFields` (`StripOwnerForCache` / `compactOwner`, non-mutating, idempotent). Text rather than decoded trees because both fields are tenant-writable and a decoded `map[string]any` costs many times its JSON: measured on the transform's output, 60 owners with 8000 ignore rules each retained 191 MiB, against a 128Mi limit. Ignore rules above 64 KiB per owner are replaced by a marker that waives nothing; an inventory with no entries is dropped, so "unavailable" stays distinct from "id not listed". The handler reads owners without the cache's deep copy (`client.UnsafeDisableDeepCopy`): **the object is the informer's own and must never be written to** (`TestHandle_SharedOwnerIsNeverCopiedNorMutated`, under `-race`, guards the current readers). `lookupOwner` applies the same compaction to whatever its client returns, so an uncached or fake client gives the same decisions; Namespaces are watched **metadata-only** (`NamespaceMetadata`, a `PartialObjectMetadata` read — the handler needs only labels and `deletionTimestamp`). The dispatch happens in the `DefaultTransform`, **not** `cache.Options.ByObject`: ByObject keys are REST-mapped when the cache is built, which would make manager construction fail on a cluster where a CRD (HelmRelease) is absent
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
| `--system-controller-sas` | *(empty)* | Extra control-plane identities (CSV of `namespace:name` SA shorthands or full `system:` usernames) allowed to CREATE Flux-labelled derived resources, DELETE Flux-applied resources (lifecycle) and add ownerReferences to them; merged with built-in defaults (incl. `kube-system:namespace-controller`). A namespace literally named `system` cannot be allow-listed via shorthand (reserved-prefix guard) (env: `SYSTEM_CONTROLLER_SAS`) |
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
| `flux_drift_webhook_ownership_conflicts_total` | Counter | `kind`, `previous_owner`, `new_owner` | Dual/multiple ownership: Flux owner labels flipped between two reconcilers (owners as `namespace/name`; recorded on each `denied_wrong_flux_controller`). Both owner labels are requester-controlled, so at most 256 owner pairs are tracked; later ones are counted as `<overflow>`/`<overflow>` |
| `flux_drift_webhook_latency_seconds` | Histogram | `operation` | Request processing latency (buckets reach 10s: the 1s–3s degradation region — where cache lookups time out and `failurePolicy: Ignore` silently allows — must be visible, not collapsed into `+Inf`) |
| `flux_drift_webhook_config_updates_total` | Counter | `status` | VWC update attempts (pre-initialized for `success` and `error`) |
| `flux_drift_webhook_config_sync_success` | Gauge | *(none)* | Whether the last VWC reconciliation succeeded (`1`) or failed (`0`). Set by the VWC controller only: with leader election every non-leader replica exports `0`, so read it through `max` |
| `flux_drift_webhook_vwc_cabundle_valid` | Gauge | *(none)* | Whether all VWC entries currently carry a non-empty `caBundle` (`1`) or not (`0`). Leader-only like the gauge above (read it through `max`), and refreshed on a reconcile only: `vwcNeedsReconcile` ignores `caBundle`-only updates, so it can lag by one `--vwc-resync-interval` |
| `flux_drift_webhook_owner_lookup_errors_total` | Counter | `owner_kind` | Failed reads of the owning Kustomization/HelmRelease — the root cause behind `denied_create_inventory_unavailable` denials and lost `.spec.ignore` waivers. Counts every lookup that fails, NotFound and the remembered "kind not served" answer included; a lookup that is skipped (service account outside the owner's namespace) is not counted |

**Decision label values** for `requests_total`:
- `allowed_not_managed` — resource has no Flux labels
- `allowed_namespace_filter` — namespace excluded by label filter
- `allowed_owning_flux_controller` — request from the owning Flux controller, or from a Flux reconciler adopting an object whose previous owner no longer exists
- `allowed_bypass_annotation` — bypass annotation present on existing object (UPDATE/DELETE only; never honoured on CREATE)
- `allowed_reconcile_disabled` — `kustomize.toolkit.fluxcd.io/reconcile: disabled` present on the existing object (Kustomization-owned; Flux skips it, so drift prevention is waived)
- `allowed_deletion_in_progress` — resource already being deleted (object has its own `deletionTimestamp`): its DELETE, or an UPDATE lifting finalizers Flux declared
- `allowed_namespace_terminating` — DELETE while the parent namespace is terminating (cascade teardown by the namespace-controller)
- `allowed_no_flux_managed_fields` — no Flux SSA managed fields found (UPDATE, and DELETE of an inherited-label resource not applied by Flux)
- `allowed_no_field_conflict` — modified fields do not overlap with Flux-managed fields
- `allowed_drift_ignored_field` — UPDATE whose conflicting fields are all covered by the owning Kustomization's `.spec.ignore` or HelmRelease's `.spec.driftDetection.ignore`; Flux excludes them from drift detection, so the edit is allowed. Also an added ownerReference waived by an explicit `/metadata/ownerReferences` ignore rule
- `allowed_owned_resource` — CREATE of an object with a controller `ownerReference` (Flux labels inherited from its parent)
- `allowed_system_controller` — CREATE by a recognised control-plane controller (e.g. endpoint/endpointslice controllers), or DELETE of a Flux-applied resource by one (GC cascade, Job TTL/CronJob cleanup)
- `allowed_not_in_owner_inventory` — CREATE of an object whose id is absent from the owning Kustomization/HelmRelease `.status.inventory` (Flux labels inherited from a parent, e.g. an operator-derived resource)
- `allowed_subresource` — request for a sub-resource that is not evaluated (`scale`, `eviction`, …, or anything but an UPDATE through `status`/`finalize`); an UPDATE through `status` or `finalize` gets the decision the same change would get on the main resource
- `allowed_excluded_group` — request targets an API group in `config.ExcludedGroups()` (`admissionregistration.k8s.io`); never guarded, so the webhook cannot lock itself out of its own configuration
- `denied_metadata_error` — failed to extract object metadata from the request (fail-closed; routed through the normal decision machinery, so audit-only mode logs it instead of hard-denying and the metrics see it)
- `denied_parse_error` — failed to parse objects for the field check (fail-closed; e.g. a number beyond float64 range, which the metadata-only decode never looks at)
- `denied_managed_fields_error` — failed to extract managed fields (fail-closed)
- `denied_managed_fields_tampered` — non-Flux request spoofing or expanding a Flux SSA `fieldManager` (CREATE/UPDATE) or releasing Flux field ownership without a value change (managedFields wipe)
- `denied_bypass_annotation_added` — non-Flux UPDATE introducing protection-disabling metadata on a Flux-applied object: the drift-prevention bypass annotation, or a Flux opt-out marker (`reconcile: disabled`, `ssa: ignore`, `prune: disabled`, `driftDetection: disabled`, Helm's `resource-policy: keep`) as a label or an annotation, in any casing (two-step bypass attempt)
- `denied_owner_reference_added` — non-Flux UPDATE naming a new owner in `.metadata.ownerReferences` of a Flux-applied object, which would let the garbage collector delete it (deletion by proxy); waived for recognised control-plane controllers and by an explicit `/metadata/ownerReferences` ignore rule
- `denied_create_flux_labels` — CREATE of an object whose id is declared in the owner inventory, by a non-Flux actor (squat protection; outranks ownerReference and system-controller identities)
- `denied_create_inventory_unavailable` — CREATE with Flux labels that no signal could clear: owner inventory unreadable/empty AND no controller ownerReference AND not a recognised system controller (fail-closed, distinct from squat for observability)
- `denied_delete_flux_managed` — DELETE of Flux-managed resource
- `denied_update_flux_managed_fields` — UPDATE modifying Flux-managed fields
- `denied_wrong_flux_controller` — Flux controller modifying another controller's resource while the previous owner still exists or cannot be proven absent
- `allowed_unknown_operation` — unknown operation type (defence-in-depth fallback)

Every reason is a constant in `internal/webhook/reasons.go`, and the exported `AllDecisionReasons` slice is the machine-readable contract: `TestDecisionLabelContract` drives `Handle` with one fixture per reason and asserts the exact label recorded, in both directions (undocumented reason in code, or documented reason with no fixture, both fail) — every reason, `denied_parse_error` included, is driven through `Handle`. The previously listed `denied_diff_error` and the undocumented `denied_internal_error` were unreachable dead code and were removed.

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
| `internal/config/config_test.go` | Slice-clone immutability on all package accessors (`FluxReconcilerServiceAccounts`, `ExcludedGroups`, `MetadataSubresources`, `DefaultSystemControllerServiceAccounts`) and `BuildExcludedNamespaces` ordering & deduplication (webhook namespace, Flux namespace, extras) |
| `internal/webhook/handler_test.go` | All decision paths: not-managed, Flux controller (own + wrong + adoption/hand-off + non-reconciling controllers), bypass annotation (valid + single-step attack + never on CREATE + introduction denied), `reconcile: disabled` (UPDATE/DELETE allow, Helm not honoured, introduction denied), deletion in progress, namespace-teardown cascade, CREATE (inventory veto incl. forged ownerReference & system-controller, not-in-inventory allow, empty/unreadable inventory fail-closed, RBAC colon ids, Namespace inventory id, owned-resource/system-controller heuristics, spoofed Flux `fieldManager` denied), DELETE deny + cluster-scoped (ClusterRole, Namespace), UPDATE protection (container-image drift denied, HPA replicas allowed, label-strip/swap denied even with `.spec.ignore`, root `""` pointer waiving nothing, managedFields wipe/expansion/spoof denied, `int64 > 2^53` exact diff, Helm `Operation: Update`), `DryRun` metrics suppression & `--allow-dry-run`, audit-only mode, fail-closed error paths, sub-resource & excluded-group allows, dynamic `ExcludedNamespaces`, `CachedObjectTypes`, UPDATE `.spec.ignore` & `HelmRelease.spec.driftDetection.ignore` waivers |
| `internal/webhook/fields_test.go` | SSA managedFields extraction (`Apply` + Helm `Update`), value-based field diff (`maxDiffDepth` fail-closed, exact `int64`), hierarchy-aware conflict detection (`GetConflictingFields`), `HasFluxApplyManager`, `CompareFluxManagedFields` (old/new Flux field sets, expansion, spoofed manager, malformed `FieldsV1`), concurrent kustomize + helm managers, `WaiveIgnoredConflicts` set algebra |
| `internal/webhook/ignore_test.go` | `parseOwnerIgnoreRules` (Kustomization `.spec.ignore` & HelmRelease `.spec.driftDetection.ignore`, fail-closed on mistyped fields), RFC 6901 JSON-pointer conversion (`jsonPointerToPath`), full target-Selector matching (`ruleMatchesObject`, regex budget), `ignoreSetForObject` |
| `internal/webhook/auth_test.go` | Service account identity parsing (`ParseServiceAccount`, `IsOwningFluxController`, `IsSystemController` control-plane allow-list incl. configurable entries, non-SA full usernames `system:apiserver`/`system:kube-controller-manager`, reserved-prefix spoof guards) |
| `internal/webhook/labels_test.go` | Flux label detection (`GetFluxManagementInfo`, `GetAllFluxManagementInfos`), bypass annotation & `reconcile: disabled` checks |
| `internal/webhook/cache_test.go` | Cache diet: `StripOwnerForCache` (non-mutating; compact shape — `.spec.serviceAccountName`, ignore rules as JSON text, inventory as an id string; drops annotations, managedFields and the rest of `.spec.driftDetection`), `CacheOptions` behavioral (`ByObject` must stay empty), metadata-only namespace `Get` |
| `internal/webhook/requests_test.go` | Shared request, owner and metric-reading helpers for the behaviour tests below (no test of its own) |
| `internal/webhook/authority_test.go` | Whose state decides: pre-request owner, labels and annotations; hand-off between reconcilers; ownership-conflict series; teardown waivers on DELETE only; dual-labelled objects |
| `internal/webhook/fieldmanagers_test.go` | Which managedFields entries prove a Flux apply (operation, manager name, labels, sub-resource), ordinary managedFields churn that is not tampering, the three tampering refusals |
| `internal/webhook/identity_test.go` | Who is the owning reconciler (core controller, tenant SA, fallback SA, namespace), who is a control-plane controller, waiver annotations read literally |
| `internal/webhook/inventory_test.go` | CREATE veto against inventory ids as Flux writes them, unreadable entries, allow reasons by strength of evidence, owner lookup errors counted, owner API versions |
| `internal/webhook/limits_test.go` | The documented Known Limits, pinned as behaviour so that none is "fixed" or widened by accident |
| `internal/webhook/response_test.go` | Dry-run exemption, audit-only rewriting denials only, undecodable metadata, latency observed once per evaluated request |
| `internal/webhook/scope_test.go` | Namespace label filter, Namespace CREATE scope, cache lookups bounded by the fetch timeout, owner read only to waive a refusal |
| `internal/webhook/selector_test.go` | Ignore-rule targets end to end through `Handle`: selection, unreadable rules waiving nothing, waiver limited to ignored fields, deletion waiver next to an ignore rule |
| `internal/webhook/valuediff_test.go` | Any value change on a declared field is drift, the same value is not; depth limit; values the decoder never produces |
| `internal/webhook/wire_test.go` | The literal label, annotation and identity names Flux and operators write, and the built-in control-plane identity list |
| `internal/controller/webhook_config_contract_test.go` | The controller applies what `deploy/base` ships, takes over fields another applier set differently, outcome metrics and events of every run |
| `internal/controller/setup_test.go` | The reconciliation at controller start, then which watch events start one (real manager, fake informer) |
| `internal/metrics/exposition_test.go` | Exposition contract: conflict-series cap, bounded request-derived label values, pre-initialised outcomes, histogram unit and buckets around the timeout |
| `cmd/webhook/startup_test.go` | The shipped Deployment args parse to an enforcing configuration matching the shipped VWC, TLS offers only forward-secret AEAD suites, readiness waits for server and caches, every way `run` stops before serving (version, help, unknown flag, refused value, no client configuration), the handler excludes the namespaces the VWC excludes (`newAdmissionHandler`) |
| `internal/webhook/owner_lookup_test.go` | Owner lookup: compact shape (20 000-entry inventory and over-cap rules hold no decoded tree, cap boundary, edge shapes, idempotence), same decisions on raw and cached owners, shared cached owner never copied nor mutated under concurrent `Handle` (run with `-race`), no lookup for a service account outside the owner's namespace, unserved-kind memory (one client call per window, still counted, per kind, expiry, other errors not remembered), adoption boundaries (owner gone / exists / kind not served / forbidden / timeout / resource-level 404 / no client / dry-run / tenant reconciler / dual-labelled / non-reconciler) and the adopted object being protected again |
| `internal/webhook/subresource_test.go` | Sub-resource gate: an UPDATE through `status`/`finalize` gets the main-resource verdict (bypass annotation, opt-out marker, label strip, added owner denied; status-only and undeclared-finalizer writes allowed; owning controller allowed), every other sub-resource and operation stays `allowed_subresource` |
| `internal/webhook/perkey_ownership_test.go` | Per-key ownership on the fieldsV1 a classic Helm install produces (`Update` entry with `"."` members): a key Flux never wrote is free, a key it wrote, the map itself, a struct it created and anything inside a field it owns as a whole conflict — at `GetConflictingFields` level and through `Handle`, on the main resource and through `status` |
| `internal/webhook/fold_test.go` | helm-controller's `Update` entry folded into `ancient-changes`: UPDATE and DELETE still guarded unless the HelmRelease inventory was read and does not list the object, Kustomization-owned objects unaffected, the folding write itself not tampering |
| `internal/webhook/finalizers_test.go` | Finalizers and helm-controller bookkeeping: per-entry finalizer diff, a controller's own finalizer next to a Git-declared one (resource and `status`), finalizers lifted from an object being deleted (and nothing else with them), helm-controller's finalizer/status writes on a HelmRelease a Kustomization applied, the same entry forged by anyone else, inherited-label HelmReleases staying deletable |
| `internal/webhook/robustness_test.go` | Work bounded whatever a request or an owner contains: field diff and ignore set linear in their input, selector regex cost estimate and per-request budget |
| `internal/webhook/guards_test.go` | Guards against protection being switched off or deletion being delegated: Flux opt-out markers (label/annotation, any casing, never honoured as a waiver beyond the exact annotation), added ownerReferences (system-controller exemption, exact `/metadata/ownerReferences` ignore waiver, broad pointers not waiving) |
| `internal/webhook/contract_test.go` | The 27-reason decision-label contract (`TestDecisionLabelContract`): bidirectional fixture check against `AllDecisionReasons` |
| `internal/webhook/bench_test.go` | Hot-path benchmarks: `ComputeFieldDiff` (realistic Deployment + 1000-entry keyed list), `GetConflictingFields`, full `Handle` UPDATE |
| `internal/controller/webhook_config_test.go` | VWC reconciliation (single wildcard rule + CEL match conditions + safety-critical defaults on both entries), `ConfigUpdated`/`ConfigRecreated`/`ConfigUpdateFailed` events (plain & annotated recreation), `Get`/`Apply` error propagation, `vwcNeedsReconcile` semantic predicate, `SetupWithManager`, custom service/port/CA gauges, dedicated `WebhookNamespace` + `FluxNamespace` exclusion order |
| `internal/metrics/metrics_test.go` | `NewMetrics` & `NewMetricsWithRegistry` (`-count=2` safe), counters/gauges/timers, label cardinality sanitization (`sanitizeOperation`, `sanitizeKind`), the ownership-conflict series cap, nil-receiver safety |
| `internal/metrics/alerts_test.go` | `PrometheusRule` alert contract (`TestPrometheusRuleAlertContract`): validates all 9 alerts in `deploy/base` and in the rendered chart; every identifier of an expression must be a registered `flux_drift_webhook_*` metric, a metric listed in `externalMetrics` (`up` and the two kube-apiserver admission counters) or PromQL vocabulary (`promQLWords` — a new function in an alert must be added there, or the test fails by design); the leader-only gauges (`config_sync_success`, `vwc_cabundle_valid`) may only be read through `max`; checks severity/annotations/durations/PromQL delimiters, and asserts 1:1 parity with the Helm chart template |
| `cmd/webhook/main_test.go` | `formatVersion`, `parseOptionsFrom` (defaults, explicit flags, env overrides, deprecated `--discovery-interval` precedence, malformed env/flag errors), 100% `validateOptions`, `registerReadinessGates`, `warmInformerCaches`, `shutdownGate`/`newDrainingContext`, `cachesSynced`, `mergeSystemControllerSAs`, `configureWebhookTLS`, and `getEnv*` helpers |
| `cmd/webhook/parity_test.go` | `TestShippedVWCMatchesControllerApply`: the VWC of `deploy/base`, both overlays and 21 sets of chart values (release and name overrides, dedicated and system namespaces, extra exclusions, `failurePolicy`/timeout, service name/port, BYO-TLS, every `config.*` knob) equals what the controller applies when started with the flags of the rendered Deployment. Needs `kustomize` and `helm` on the PATH; a case whose tool is missing is **skipped**, not failed |
| `internal/webhook/fuzz_test.go` | The 8 fuzz targets; their seed corpora run as unit tests (see [Fuzzing](#fuzzing)) |
| `hack/test-helm-chart.sh` | Automated Helm chart suite (wired into `make verify-manifests` and CI `helm`): `helm lint`, 26 renders each checked on the objects its values are about (and validated with `kubeconform` when it is installed), parity of the chart with `deploy/base` wherever both describe the same object (RBAC rules, webhook configuration, certificates, PDB, NetworkPolicy — compared as text, so a reformatting of one side must be mirrored), and 27 sets of values the schema or a template guard must refuse. Runs with Helm 3 or 4 |

### Integration tests (envtest)

A `//go:build integration` suite lives in `internal/controller/{suite_test.go, webhook_config_integration_test.go, webhook_admission_integration_test.go, cache_integration_test.go}` and `cmd/webhook/zz_run_integration_test.go` and runs against a real apiserver provided by envtest (`make test-integration`). It uses Gomega (`NewWithT`) and covers both VWC SSA/CEL reconciliation and live TLS `AdmissionReview` end-to-end flows (`TestIntegration_AdmissionWebhook_EndToEnd`). It asserts:

- real SSA `managedFields` (fieldManager `flux-drift-webhook`)
- the single wildcard rule survives the apiserver round-trip with `Scope: "*"` intact
- the safety-critical fields (`failurePolicy: Ignore`, `timeoutSeconds: 3`, `matchPolicy: Equivalent`, system-namespace `namespaceSelector`) are applied — not left to apiserver defaulting — and survive the round-trip on both entries
- from-scratch recreation after an out-of-band delete: fail-open defaults on the recreated object, `ConfigRecreated` Warning emitted once, absent on the following steady-state pass
- the production cache wiring (`webhook.CacheOptions`, `cache_integration_test.go`): a real informer serves namespace reads as `PartialObjectMetadata` with `managedFields` stripped by the transform pipeline
- the `ConfigUpdated` Event is emitted
- the whole program (`cmd/webhook/zz_run_integration_test.go`, `TestIntegration_RunServesUntilCancelled`): `run` with a serving certificate and free ports becomes ready, **creates the ValidatingWebhookConfiguration on a cluster that has none**, reports unready as soon as its context is cancelled and returns without an error after the shutdown delay
- `ForceOwnership` idempotency (repeated Applies are stable)
- CEL `matchConditions` **compile and are accepted by the apiserver** — the only place this is checked, since the apiserver compiles the expressions on write and the unit tests run against a fake client that stores any string; plus their idempotency across repeated Applies
- the sub-resource guard end to end (`assertMetadataSubresourcesGuarded`): a `services/status` patch adding the bypass annotation, an opt-out marker or an owner, or stripping the Flux labels, is rejected with the main-resource message; so is a `namespaces/finalize` adding the bypass annotation; a finalizer added through a status patch is evaluated and allowed; and — read from the handler's own request counter — a plain status write, a metadata-neutral `finalize` and a `scale` write never reach the webhook
- a Helm-installed Deployment whose helm-controller entry the apiserver really folded into `ancient-changes` (`assertFoldedHelmInstallStaysGuarded`: eleven status writes under distinct field managers): its image and its deletion stay refused, an annotation Helm never wrote stays writable
- objects created the way a classic Helm install creates them (`assertHelmClientSideObjectsStayWritable`: a plain CREATE under the `helm-controller` manager, which the apiserver records as an `Update` entry owning the annotations map itself): the deployment controller's revision annotation through `deployments/status` and the volume binder's provisioner annotation on a PVC are accepted, while an annotation Helm wrote stays refused through both the resource and its `status`

Not covered by envtest nor e2e: orphan adoption and the unserved-kind memory (unit tests only; the error shapes they rely on were checked once against a real cache with a throw-away probe).

> **Note:** `setup-envtest` fetches the kube-apiserver/etcd binary assets from an external GitHub index (not GOPROXY); GitHub-hosted runners have the network access to fetch them, so the CI job is a **required automatic gate**. Fallbacks in restricted networks: pre-seed the assets (`ENVTEST_INSTALLED_ONLY=1`) or point `--index` at a mirror.

### Enforce-mode tests (`e2e/test-enforce.sh`)

Run against a live cluster with the webhook in **enforce** mode and Flux installed (`make test-enforce`). Audit mode refuses nothing, so this is the only suite that proves the webhook **blocks**.

Every assertion pins the decision, not just the outcome (helpers in `e2e/lib.sh`):

- A **refusal** must come from the webhook and carry the message of the decision under test. Only the text after `denied the request:` is searched: kubectl's stderr also holds the warnings attached to every denial — which name the bypass annotation and Git — and, for `kubectl apply`, the patch that was sent, so a fragment such as `bypass` or `via Git` matches any denial at all. `Flux inventory` likewise matches both `denied_create_flux_labels` and the fail-closed `denied_create_inventory_unavailable`; E3, H3 and E16 look for `declared in the Flux inventory`.
- An **allow** must show up in the counter of the decision under test: `flux_drift_webhook_requests_total{operation,decision}` is read from every pod's `/metrics` before and after the request (`watch_decision`, `assert_allowed`) and must have moved. With `failurePolicy: Ignore`, a request the webhook never received succeeds exactly like one it allowed, and one let through by another check succeeds like one let through by the check under test.
- A request that must **not reach** the webhook (E11) is checked in reverse (`assert_not_intercepted`): the decision the handler would have recorded must not move. `watch_decision` rejects a decision that is not declared in `internal/webhook/reasons.go`, so a renamed reason cannot turn this into a check that always passes.

The suite starts only once a probe request is refused (`wait_until_enforcing`): pods being Ready does not mean the API server can call them yet. That probe and E21 are server-side dry-runs, so the webhook must run without `--allow-dry-run`.

The fragments are deliberately strict: rewording a denial message, renaming a reason or moving `reasons.go` fails the suite loudly, and the suite must follow.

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
| E11 | *(not intercepted)* | The same change through the `scale` sub-resource succeeds **without reaching the webhook**: the rule selects `*`, `*/status` and `*/finalize` only, so the `allowed_subresource` counter must not move |
| E12 | `allowed_no_field_conflict` | Adding an annotation key Flux never declared is allowed |
| E13 | `denied_update_flux_managed_fields` | Changing an annotation key Flux **did** declare is **rejected** |
| E14 | `denied_bypass_annotation_added`, `allowed_reconcile_disabled` | Adding `reconcile: disabled` by hand is **rejected** (E14a); already on the object, it lets a manual edit of a Flux-declared label through (E14b) |
| E15 | `denied_managed_fields_tampered` | A non-Flux CREATE spoofing the `kustomize-controller` field manager is **rejected** |
| E16 | `denied_create_flux_labels` | CREATE of a cluster-scoped Namespace declared in the owner inventory is **rejected** (squat) |
| E17 | `denied_bypass_annotation_added` | Adding a Flux opt-out marker by hand is **rejected** in every form Flux reads: `reconcile` as a label in another casing, `ssa: Ignore`, `prune: disabled`, helm `driftDetection: disabled`, Helm's `resource-policy: Keep` |
| E18 | `denied_owner_reference_added`, `allowed_drift_ignored_field` | Adding an `ownerReference` to a Flux-applied object is **rejected** (E18a); `/metadata/ownerReferences` in the owner's `.spec.ignore` waives it (E18b) |
| E19 | `denied_managed_fields_tampered` | Tampering with Flux's `managedFields` entry on UPDATE is **rejected** in its three forms, none of which changes a value Flux manages: a `kustomize-controller` entry forged onto an object Flux never applied (E19a), Flux's entry grown by one field through an apply under its manager name (E19b), `managedFields` wiped (E19c) |
| E20 | `denied_wrong_flux_controller` | kustomize-controller re-applying an object with labels naming another Kustomization is **rejected** (E20a), and `flux_drift_webhook_ownership_conflicts_total` rises by exactly 1 for that `previous_owner`/`new_owner` pair, summed across pods (E20b) |
| E21 | `denied_update_flux_managed_fields` | A server-side dry-run of a refused edit is **rejected** (E21a) and counted in `requests_total` but not in `denials_total` (E21b). The same edit without dry-run is the control: rejected, and `denials_total` moves by 1 |
| E22 | `denied_bypass_annotation_added` | A merge patch through `services/status` adding the bypass annotation is **rejected** with the main-resource message (E22a), the annotation is absent afterwards (E22b), and a status-only patch through the same sub-resource still succeeds (E22c) |
| H1 | `denied_update_flux_managed_fields` | Manual edit of a **helm**-owned field is **rejected** |
| H2 | `denied_delete_flux_managed` | Manual delete of a **helm**-applied resource is **rejected** |
| H3 | `denied_create_flux_labels` | CREATE of an id declared in the **HelmRelease** inventory is **rejected** |
| H4 | `allowed_not_in_owner_inventory` | CREATE of an id absent from the HelmRelease inventory is allowed |
| H5 | `allowed_drift_ignored_field` | Edit to a field covered by `HelmRelease.spec.driftDetection.ignore` is allowed |

H1–H4 replay E1–E4 with HelmRelease labels and the helm-controller identity/field manager against a **real** HelmRelease CRD — previously the helm paths (hardcoded owner GVK `helm.toolkit.fluxcd.io/v2`, manager-name suffix matching) were only ever validated against fake clients that store any GVK; a wrong hardcoded API version would have disabled the entire helm side silently.

E9–E13 run against **podinfo** (vendored under `e2e/podinfo`, pinned by `PODINFO_VERSION`, labelled by the `e2e/podinfo-flux` overlay). It is the right fixture for free: its Deployment declares no `.spec.replicas` — the shape the README prescribes so an autoscaler can own that field — and it ships an HPA alongside, so the headline field-level case is testable without inventing a workload. E10 is the README's central promise and nothing exercised it end to end before.

E12 and E13 are a deliberate pair: both patch `.spec.template.metadata.annotations`, and only one is refused. Ownership is per key, not per map — too coarse and every sidecar annotation is blocked, too fine and drift on a Flux-declared value slips through.

E6 and E14b edit a field Flux declared: without the annotation the same edit is E1. E8 and E18b remove the ignore rule they set on the shared owner again; left in place, `/data` would waive every later ConfigMap edit, whatever that test means to exercise.

E3, E4 and E8 are only meaningful with Flux installed: on a cluster without the CRDs the owner cannot be read and every one of them collapses into `denied_create_inventory_unavailable`, which says nothing about the logic being tested. E3 now fails in that case instead of passing on the wrong denial.

Known softness: E10 and E12 accept a counter delta of at least 1 (a controller write recorded under the same decision in the same window would satisfy it; exact equality would be flaky against podinfo), while E20b and E21b require exact deltas, which holds on the e2e cluster but can give a false failure on a shared one. Orphan adoption has no E-case.

### Helm chart tests (`e2e/test-helm.sh`)

Run by `make test-e2e` once the kustomize install is removed. Standalone it needs cert-manager, the PodMonitor and PrometheusRule CRDs, the `flux-system` namespace, the image already on the nodes and no other install of the webhook. It installs the chart with `config.vwcResyncInterval=15s` and uninstalls it when every test passed.

| Test | Assertion |
|------|-----------|
| C1 | `helm upgrade --install --wait` succeeds |
| C2 | `helm test` passes |
| C3 | The chart-installed webhook **refuses** a probe request — `helm test` only probes a TCP port, and with `failurePolicy: Ignore` a configuration the API server cannot use blocks nothing while looking healthy |
| C4 | The VWC's `managedFields` lists both `helm` and `flux-drift-webhook`. The controller only applies once it leads, which can take a lease duration; until then Helm is alone on the object and the upgrade below would prove nothing |
| C5 | `helm upgrade --reuse-values --set webhook.timeoutSeconds=5 --wait` succeeds. `--force-conflicts` is added when the installed Helm has the flag: Helm 4 applies server-side and stops on a field the controller owns with another value, Helm 3 merges client-side |
| C6 | Both entries converge on `timeoutSeconds: 5` under a leader started with `--webhook-timeout=5` — while a pod of the previous revision holds the lease, it puts the old value back |
| C7 | The value holds for one resync interval plus 10s |
| C8 | `managedFields` still lists both managers |
| C9 | The upgraded webhook still refuses the probe request |

The script uninstalls without `--wait` and deletes the VWC itself once the pods are gone (see [Helm and the Controller on One Object](#helm-and-the-controller-on-one-object)).

### Fuzzing

Eight native Go fuzz targets live in `internal/webhook/fuzz_test.go`: `Fuzz_extractMetadata`, `Fuzz_ComputeFieldDiff`, `Fuzz_FluxManagedFields`, `Fuzz_jsonPointerToPath`, `Fuzz_IgnoreRules`, `Fuzz_GetConflictingFields`, `Fuzz_StripOwnerForCache`, and `Fuzz_Handle`. `Fuzz_StripOwnerForCache` asserts non-mutation, idempotence, text-only inventory and rules, and id membership identical to the raw entries list. The seed corpora run as part of `make test`; all targets are discovered and exercised under `make fuzz-smoketest` (each runs for `FUZZ_TIME`, default 20s).

### Integration tests (`e2e/test-webhook.sh`)

Run against a live cluster with the webhook in audit-only mode (`make test-webhook`). Audit mode refuses nothing, so the outcome of a request says nothing here: each test checks whether kubectl received the audit warning **and** which decision the webhook recorded (`flux_drift_webhook_requests_total`, summed over every pod, before and after the request). The warning is the same for every would-be denial, and its absence is also what a request the webhook never received looks like. The suite starts only once a probe request is flagged (`wait_until_flagging`).

| Test | Decision Path | Assertion |
|------|--------------|-----------|
| T1 | *(not intercepted)* CREATE without Flux labels | Succeeds and `allowed_not_managed` does not move: the `objectSelector` keeps the request away from the webhook |
| T2 | *(not intercepted)* UPDATE without Flux labels | Same |
| T3 | *(not intercepted)* DELETE without Flux labels | Same |
| T4 | `denied_create_inventory_unavailable` (owner absent on the e2e cluster) | Audit warning present, decision counted |
| T5 | `allowed_no_flux_managed_fields` (UPDATE) | No audit warning, decision counted |
| T6 | `denied_delete_flux_managed` (genuinely Flux-applied via SSA `kustomize-controller`) | Audit warning present, decision counted |
| T6b | `allowed_no_flux_managed_fields` (DELETE of inherited-label resource) | No audit warning, decision counted |
| T6h | `denied_delete_flux_managed` (helm-applied via SSA `helm-controller`) | Audit warning present, decision counted — the only audit-suite exercise of the helm manager matching against real apiserver `managedFields` |
| T7 | `allowed_bypass_annotation` | The fixture is applied with the `kustomize-controller` field manager and carries the bypass annotation; a manual edit of a field that manager owns gets no audit warning and is counted as `allowed_bypass_annotation`. A fixture without a Flux field manager proves nothing here: it is allowed as `allowed_no_flux_managed_fields` whatever its annotations say |
| T8 | *(not intercepted)* CREATE in an excluded namespace (`kube-system`) | Succeeds and `allowed_namespace_filter` does not move (VWC `namespaceSelector`) |
| T9 | `allowed_no_flux_managed_fields` (UPDATE data only) | No audit warning, decision counted |
| T10 | `allowed_namespace_terminating` (cascade deletes during ns teardown) | No would-deny in webhook logs, **plus positive proof via metrics**: the `requests_total{decision="allowed_namespace_terminating",operation="DELETE"}` counter, summed across pods, must **rise across the teardown** — an earlier run against the same pods cannot stand in for this one (allowed decisions log at V(1), suppressed at the default level, so a healthy run's log collection is legitimately empty — logs alone can never prove the cascade was observed). Needs `curl` on the host, like T12 |
| T11 | `denied_delete_flux_managed` (DELETE of a Flux-applied Namespace, Scope `*`) | Audit warning present, decision counted |
| T12 | Readiness gated on informer cache sync | T12a `/readyz?verbose` reports `[+]cache-sync ok` in steady state; T12b after revoking `list/watch` on namespaces (keeping `get`), **one pod is deleted** and its replacement must stay not-Ready for `READY_GATE_SECONDS` (default 45); T12c that pod reports `[+]webhook-server ok` **and** `[-]cache-sync failed` — the exact gap the gate closes; T12d restoring the verbs lets it become Ready |
| T13 | VWC auto-repair after out-of-band delete | `kubectl delete vwc` → the controller recreates it within 60s with rules present, `failurePolicy: Ignore` on both entries and the system-namespace selector — under **real RBAC**, exercising the ClusterRole's name-scoped `create` verb on VWCs. **T13b**: a probe request is flagged again within 60s, which the API server can only obtain with a valid `caBundle` — the controller re-applied `cert-manager.io/inject-ca-from` and cainjector injected it (inferred from the probe; the field itself is not read). Runs last in the audit suite (for a few seconds the webhook sees nothing) |

> T12 reads `/readyz?verbose` over a `kubectl port-forward` (the image is distroless — no shell to exec into — and the e2e cluster is assumed to have no internet, so no curl sidecar image). It needs `curl` on the *host*; the suite refuses to start without it, since a skipped check would still end in `ALL TESTS PASSED`. It temporarily revokes `list/watch` on namespaces; the original verbs are patched back both inline and from the `EXIT` trap, so an interrupted run never leaves the cluster with crippled RBAC.
>
> It deletes **one pod** rather than doing a `rollout restart`, so the replica count stays constant and the assertion never depends on the node having spare capacity for a surge pod. That mattered concretely: when pods requested 2 CPU, the surge pod stayed `Pending`, the rollout stalled for lack of capacity rather than for lack of readiness, and a `Pending` pod carries no `Ready` condition at all for T12c to probe — so the test passed while proving nothing. Requests are 25m now, but the failure mode is worth not re-introducing.

### E2E tests (`e2e/run-e2e.sh`)

Full end-to-end (`make test-e2e`): builds the image, creates a kind cluster, installs cert-manager, the Prometheus Operator `PodMonitor` and `PrometheusRule` CRDs (`deploy/base` ships a PodMonitor and a PrometheusRule, so the overlay does not apply without them) and **Flux**, deploys the webhook in audit mode, runs `e2e/test-webhook.sh`, switches to the prod overlay (enforce) and runs `e2e/test-enforce.sh` (`E1`–`E22`, `H1`–`H5`), then removes the kustomize install and runs `e2e/test-helm.sh` (`C1`–`C9`) against the chart.

Needs `docker`, `kind`, `kubectl`, `kustomize`, `helm` and `curl`. A missing tool stops the run before the cluster is created: nothing is skipped, since a skipped phase would still end in `All E2E tests PASSED`.

**The run never uses the caller's kubeconfig.** The cluster gets its own (`kind create cluster --kubeconfig`, in a temporary directory), so a run cannot switch the current context, and nothing it does can land on the cluster that context points at. A kind cluster of the same name that already exists is an error — it is neither reused nor deleted (`KIND_CLUSTER_NAME` picks another name). Run on their own, the three suites refuse to start unless the current context is a `kind-*` one — they impersonate Flux, rewrite the webhook's ClusterRole and delete its VWC — unless `E2E_ALLOW_NON_KIND=true` says the target is deliberate; they then copy that context to a private kubeconfig, so a `kubectl config use-context` in another terminal cannot redirect the rest of the run. The guard goes by the context name: k3d or minikube need the override, and a non-kind context named `kind-…` would pass.

Only Flux's CRDs are waited for, not its controllers: every owner is a suspended fixture with a hand-written status, and what Flux would do is done by impersonating its service accounts. A future test that needs a running Flux controller must wait for it itself.

On failure, pods, events, the VWC with its `managedFields`, the webhook pods' descriptions and logs and the node logs (`kind export logs`) are saved under `output/e2e-artifacts/` (git-ignored) before the cluster is deleted; the webhook pods, the latest events and the last log lines are also printed. The CI `e2e` job uploads that directory as an artefact when it fails.

The run uses the default node image of the installed kind release unless `KIND_NODE_IMAGE` names another; CI does not set it, so the declared Kubernetes floor (1.30) is exercised by the envtest matrix only.

The third-party manifests are **committed** under `e2e/`, so the suite needs no manifest download after a clone and no manual setup:

- `e2e/cert-manager.yaml` (cert-manager, pinned by `CERT_MANAGER_VERSION`)
- `e2e/podmonitor-crd.yaml` and `e2e/prometheusrule-crd.yaml` (PodMonitor + PrometheusRule CRDs, pinned by `PROMETHEUS_OPERATOR_VERSION`)
- `e2e/flux-install.yaml` (Flux, pinned by `FLUX_VERSION`) — without real Kustomization/HelmRelease CRDs the owner-inventory paths can only ever fail closed on an unreadable owner
- `e2e/podinfo/` (podinfo's kustomize manifests, pinned by `PODINFO_VERSION`) — a realistic Deployment + HPA workload for the field-level tests

`make e2e-vendor` re-downloads them at the versions pinned in the Makefile — only needed when bumping one. The node still pulls images: cert-manager's three, which the run waits for, and Flux's seven, which it does not; podinfo and the `helm test` busybox image are side-loaded from the host when it can pull them.

**Resource requirement:** modest since the resources were right-sized — 3 replicas × 25m CPU / 64Mi. cert-manager is the heavier part of the cluster.

## CI/CD Pipeline

Seven GitHub Actions workflows live in `.github/workflows/` (all checkout steps use `persist-credentials: false`, every job declares explicit `timeout-minutes`, and every action is pinned by commit SHA except the SLSA generator, which must be referenced by tag).

**What has run on GitHub-hosted runners, and what has not.** Every workflow has run at least once: the `ci.yaml` jobs, CodeQL, dependency review and the release rehearsal on the pull request that introduced them, Scorecard on `main`, `scan.yaml` on demand, and all of `release.yaml` for v0.5.0. Dependency review needs the repository's dependency graph: with the graph disabled the job fails with `Forbidden`. Branch protection on `main` requires the `ci.yaml` jobs, CodeQL (`analyze`) and `dependency-review` before a merge; `release-dry-run` is path-filtered and is not required. It demands no review and does not bind administrators. A job added to `ci.yaml` gates nothing until it is added to that list.

**`ci.yaml`** (with PR concurrency cancellation) runs on every pull request and push to `main`; it sets `defaults.run.shell: bash`, i.e. `-eo pipefail` for every `run:` step (GitHub's default shell has no `pipefail`, so `kustomize build | kubeconform` used to pass when the build failed):

| Job | Purpose |
|-----|---------|
| `lint` | `golangci-lint` with `.golangci.yml` (incl. `gosec`, `goheader`, `revive`, `gocyclo <= 25`); `run.build-tags: [integration]`, so the envtest suite is linted too |
| `workflow-lint` | `make lint-actionlint` (actionlint, with a pinned `shellcheck` for the `run:` scripts) and `zizmor` (pinned `zizmor-action`, `advanced-security: false` so a finding fails the job; `zizmor.yml`) over `.github/` — the only thing that reads `release.yaml` before a tag runs it |
| `shell-lint` | `make lint-shell`: pinned `shellcheck` over `e2e/*.sh` and `hack/*.sh` (`.shellcheckrc`) |
| `docker-lint` | `hadolint` (pinned action) over the `Dockerfile` (`.hadolint.yaml`) |
| `test` | `make verify-structure verify-deps vet`, unit tests with `-race` and coverage, the coverage floor (`make coverage-check`, `COVERAGE_MIN`), `make vulncheck` (`govulncheck`, symbol-level CVE scan) |
| `verify-codegen` | fails if `go fmt`/`go vet`/`go mod tidy`/`go generate` leave the tree dirty |
| `fuzz` | `make fuzz-smoketest` (all 8 native Go fuzz targets) |
| `integration` | `make test-integration` (envtest against a real apiserver), matrixed over `ENVTEST_K8S_VERSION` 1.30.3 (the declared floor) and 1.37.0 |
| `manifests` | pinned `kustomize` + `kubeconform` validation of `deploy/base` and both overlays, then a render of both overlays with an image override (`hack/ci-render-overlay.sh`, what `make deploy-* IMG=…` applies) |
| `helm` | `./hack/test-helm-chart.sh` with a pinned `kubeconform` and the runner's `helm`: `helm lint`, 26 renders checked on their objects, parity of the chart with `deploy/base`, 27 refused sets of values |
| `e2e` | pinned `kustomize` + `make test-e2e` (kind cluster: audit suite, enforce suite `E1`–`E22`/`H1`–`H5`, Helm chart suite `C1`–`C9` — install, `helm test`, a refused request, and an upgrade of a value shared with the controller); needs the runner's `helm` and `curl`; uploads `output/e2e-artifacts` when it fails |
| `build` | multi-arch container image build (`linux/amd64,linux/arm64`) with GHA BuildKit cache, no push and no QEMU (both stages that run commands are pinned to `$BUILDPLATFORM`; `xx-go` cross-compiles); the amd64 image is then loaded and scanned with Trivy (a fixable HIGH/CRITICAL CVE fails the job, whatever the pull request changes) |

kubeconform, kustomize and shellcheck are installed by `hack/ci-install-tools.sh` from sha256-pinned release archives, ahead of whatever the runner image ships. `helm` is the runner's, unpinned: a runner image moving from Helm 3 to Helm 4 changes what the `helm` and `e2e` jobs exercise (both suites run with either). Dependabot sees neither those pins nor `GOVULNCHECK_VERSION` / `ACTIONLINT_VERSION` in the Makefile, nor the pins of `hack/release/install-tools.sh` (`DEVELOPMENT.md`, "Pins Dependabot does not bump").

**`codeql.yaml`** runs CodeQL for Go (default query suite, `build-mode: autobuild`) on every pull request, on pushes to `main` and weekly; results go to code scanning. It fails to upload if the repository has CodeQL "default setup" enabled.

**`dependency-review.yaml`** runs on pull requests and fails one that brings in a dependency version with a known vulnerability, as seen by the repository's dependency graph (which must be enabled).

**`scorecard.yaml`** runs OpenSSF Scorecard on pushes to `main` and weekly, publishes the result to api.scorecard.dev (`publish_results: true`, hence `id-token: write` on that job only) and uploads the SARIF to code scanning. The Scorecard API rejects results from a workflow with top-level `env`, `defaults` or write permissions, or with a step outside its allow-list: do not add a `run:` step to that file.

**`scan.yaml`** runs weekly (cron) and on demand, one run at a time. `released` resolves the highest stable release; `image-cve-scan` runs Trivy (fixable HIGH/CRITICAL) on that release's image tag and on `:latest`; `go-vulncheck` runs `govulncheck` on `main` and on the released tag's source, with the Go version it was built with (it installs the binary rather than calling `make vulncheck`: the exit status tells findings from a failure, and a released tag's Makefile may predate the target). The scanners hold no `issues: write`: a `report` job opens an issue — or comments on the one already open — for image findings, for Go findings, and, under a separate title (`CVE scan could not run`), for a scanner that did not complete. A failed scan is never reported as a finding, nor as a clean result.

**`release.yaml`** runs on `v*` tags. Nothing is public under the version's name before its `publish` job; every step is a script under `hack/release/`:

| Job | Purpose |
|-----|---------|
| `test` | the gate: `vet`, race-enabled unit tests, `make vulncheck`, `helm lint -n flux-system`, envtest integration suite — a tag on an untested commit is never signed or published. No Go cache: one written by unprivileged CI jobs must not be restored here |
| `preflight` | the tag is SemVer; `Chart.yaml` (`version` AND `appVersion`) and overlay image pins match it; `goreleaser check`; the version is not published yet |
| `build` | multi-arch image (cross-compiled, no QEMU; `VERSION`/`COMMIT` build-args, SBOM and build provenance, timestamps from the commit) and Helm chart pushed **by digest**; image smoke-tested |
| `sign` | cosign keyless (GitHub OIDC) on both digests — the only job holding the signing identity together with registry write access; it checks nothing out |
| `provenance` | SLSA Level 3 provenance (`slsa-github-generator` at tag ref `@v2.1.0`) |
| `verify` | `hack/release/verify-release.sh` on the two digests, without credentials: signatures against the exact identity `…/release.yaml@refs/tags/<tag>`, provenance with `slsa-verifier` — what `SECURITY.md` documents |
| `draft` | install manifest pinned as `<version>@<digest>`; GoReleaser (`v2.20.3`, installed by `hack/release/install-tools.sh`) creates a **draft** release (source archive, SBOM, signed checksums bundle, rendered manifest); the signed checksums are verified |
| `publish` | `X.Y.Z` tags added to the verified image and chart digests (`crane copy --no-clobber`: a version tag is never moved), `:latest` for the highest stable version only, draft published |
| `verify-published` | `hack/release/verify-release.sh <version>` on the public state |

A failure before `publish` leaves untagged digests and at most a draft. "Re-run failed jobs" is always safe; a full re-run is refused by `preflight` once a version tag exists. Both ghcr.io packages must be public: `verify` reads them without credentials on purpose.

**`release-dry-run.yaml`** runs on pull requests that touch the release path (the two release workflows, `.goreleaser.yaml`, `Dockerfile`, `.dockerignore`, `hack/release/`, the chart, `deploy/`) and on demand. It executes the same scripts against a `registry:2` service container: build by digest, smoke test, chart push, manifest render, GoReleaser in snapshot mode, tag promotion and its refusals, the gate refusing unsigned artefacts, and a second build asserting an identical `linux/amd64` image. It holds no signing identity and no write permission, so keyless signing, the SLSA generator, the GitHub release and ghcr.io are not rehearsed: only a real tag executes `sign`, `provenance`, `verify`, `draft`, `publish` and `verify-published`. Being path-filtered, it must not be made a required status check.

`ci.yaml` jobs are wired to the `make` targets above, so the local `make verify` / `make ci` gate mirrors CI. `make verify` skips zizmor, shellcheck and hadolint with a message when they are not installed; CI never skips them.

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
1. Add `fluxcd.io/drift-prevention-bypass: disabled` **and** `kustomize.toolkit.fluxcd.io/prune: disabled` to the manifest in Git
2. Wait for Flux to reconcile — both annotations land on the object, and the webhook now waives drift prevention on it (`allowed_bypass_annotation`)
3. Remove the manifest from Git: prune is skipped, the object stays and is freely manageable
4. Do **not** start with `kustomize.toolkit.fluxcd.io/reconcile: disabled` in Git: kustomize-controller stops applying the object the moment its desired state carries that marker, so the annotation never reaches the cluster and nothing is waived. To pause reconciliation of one object, apply the bypass annotation via Git first, then `kubectl annotate` the marker by hand
5. Kustomization-owned objects only — helm-controller has no per-object equivalent

**HPA/VPA/KEDA updates blocked:**
- This means Flux manages `.spec.replicas` via SSA (it appears in managedFields)
- Fix: remove `.spec.replicas` from the Flux-managed manifest so SSA no longer claims that field
- After Flux reconciles, the HPA can update `.spec.replicas` freely

**`denied_wrong_flux_controller` errors:**
- Two Kustomisations or HelmReleases are managing the same resource with different labels
- Fix: ensure each resource is owned by exactly one Kustomisation/HelmRelease
- If the previous owner was deleted or renamed, no action is needed: the next reconciliation adopts the object. The deny persists only while the old Kustomisation/HelmRelease still exists (delete it, or hand off with the bypass annotation) or cannot be read (check `flux_drift_webhook_owner_lookup_errors_total`)

**Certificate/TLS errors:**
- The webhook requires cert-manager; verify the Certificate and Issuer resources are healthy
- Check: `kubectl get certificate -n flux-system flux-drift-webhook flux-drift-webhook-ca`
- Check: `kubectl get issuer -n flux-system flux-drift-webhook-issuer flux-drift-webhook-ca-issuer`
- The serving certificate is signed by `flux-drift-webhook-ca-issuer`; `flux-drift-webhook-issuer` only bootstraps the CA (see [Serving Certificate](#serving-certificate))

**Webhook unavailable:**
- The VWC uses `failurePolicy: Ignore` — if the webhook is down, all operations are allowed
- A PodDisruptionBudget (`minAvailable: 1`, `unhealthyPodEvictionPolicy: AlwaysAllow`) prevents all Ready pods being evicted simultaneously, while pods that are not Ready never block a node drain
- Monitor `flux_drift_webhook_requests_total` for gaps to detect outage windows — the shipped `PrometheusRule` (base + chart, 9 alerts) covers it from both sides: `FluxDriftWebhookDown` (no scrape target) and `FluxDriftWebhookFailOpen` (the API server reports calls it could not make while the pods are up; `FluxDriftWebhookFailClosed` is its twin under `failurePolicy: Fail`), plus a missing `caBundle`, failing VWC re-applies, owner lookup errors, high latency, deny spikes and ownership conflicts. The two API-server alerts read ALPHA kube-apiserver counters and stay silent unless the same Prometheus scrapes the API server

**`helm upgrade` fails with a conflict on `flux-drift-webhook` (Helm 4), or `helm install` refuses an existing VWC after an uninstall:**
- See [Helm and the Controller on One Object](#helm-and-the-controller-on-one-object) and the chart README ("Upgrading", "Uninstall")

## Reference Documentation

- [Google Config Sync](https://cloud.google.com/anthos-config-management/docs/how-to/preventing-local-modifications) — the drift-prevention feature that inspired this webhook
- [FluxCD documentation](https://fluxcd.io/flux/) — GitOps toolkit for Kubernetes
