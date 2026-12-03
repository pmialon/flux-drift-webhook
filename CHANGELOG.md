# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[SemVer](https://semver.org/) (0.x: minor versions may carry breaking changes —
read the **Breaking / upgrade notes** before widening a version range).

## [Unreleased]

Nothing yet.

## [0.4.4] - 2026-12-03

Comprehensive test coverage expansion across Go packages, PrometheusRule
alerts, and Helm chart guards, plus full documentation audit and completion.

### Added

- `internal/config/config_test.go` covering slice-clone immutability on all
  config accessors and `BuildExcludedNamespaces` ordering/deduplication
  (100% package coverage).
- `internal/metrics/alerts_test.go` (`TestPrometheusRuleAlertContract`)
  verifying all 7 shipped `PrometheusRule` alerts against registered
  collectors, valid metadata/PromQL delimiters, and 1:1 parity with the
  Helm chart template.
- `hack/test-helm-chart.sh` (wired into `make verify-manifests` and the CI
  `helm` job) exercising 12 positive `kubeconform` renders and 13 negative
  JSON-schema and template fail-guard assertions.
- Unit tests in `cmd/webhook/main_test.go` (`parseOptionsFrom`,
  `formatVersion`, `registerReadinessGates`, `warmInformerCaches`, 100%
  `validateOptions` branches), `internal/metrics/metrics_test.go` (100%
  coverage, `-count=2` safe), and `internal/controller/webhook_config_test.go`
  (`SetupWithManager`, `Apply` error handling, annotated `ConfigRecreated`,
  helper edge cases).

### Fixed

- Documentation accuracy and completeness across `README.md`, `CLAUDE.md`,
  `DEVELOPMENT.md`, `CONTRIBUTING.md`, and `charts/flux-drift-webhook/README.md`
  (including the `FluxDriftWebhookHighLatency` threshold description `2s`,
  broken Markdown anchors, full Helm values reference, validation guards
  section, and 5-tier testing overview).

## [0.4.3] - 2026-12-03

Supply-chain CI/release hardening, graceful shutdown draining, dedicated
webhook namespace support, optional NetworkPolicy egress, stricter linters,
and full documentation sync.

### Added

- `--version` CLI flag and `VERSION`/`COMMIT` build-time `-ldflags` injection
  (logged at startup and verified in `Dockerfile` and `Makefile`).
- `.dockerignore` excluding non-build assets from Docker contexts.
- Graceful `SIGTERM` draining: `--shutdown-delay` (`SHUTDOWN_DELAY` / Helm
  `config.shutdownDelay`, default `3s`), a `shutting-down` `/readyz` gate
  flipped unready immediately on signal while in-flight admission calls drain,
  and `terminationGracePeriodSeconds: 30` in `deploy/base` and the Helm chart.
- `--webhook-namespace` (`WEBHOOK_NAMESPACE`, defaults to `--flux-namespace`)
  decoupling the webhook Service and leader-election Lease from the Flux
  controller namespace, with full dedicated-namespace support in the Helm
  chart (`--set config.fluxNamespace=flux-system`) and SSA-aligned VWC
  exclusions.
- Optional Egress policy support in the Helm chart
  (`networkPolicy.egress.enabled` and `networkPolicy.egress.rules`).
- Weekly `go-vulncheck` job in `.github/workflows/scan.yaml` alongside the
  Trivy image CVE scan, plus `govulncheck` and `helm lint` gates in
  `.github/workflows/release.yaml`.
- Cosign verification instructions for container images, SLSA Build Level 3
  provenance, OCI Helm charts, and release checksums bundles in `SECURITY.md`.

### Changed

- Hardened GitHub Actions workflows (`ci.yaml`, `release.yaml`, `scan.yaml`):
  PR concurrency cancellation, explicit `timeout-minutes` on every job,
  `persist-credentials: false` on all checkouts, SHA-256 checksum verification
  for `kustomize`, expanded Helm `kubeconform` matrix (dev/prod, BYO-TLS,
  dedicated namespace, egress), GHA BuildKit cache, `Chart.yaml` `appVersion`
  release check, `docker/metadata-action` `flavor: latest=auto` (prereleases
  never overwrite `:latest`), and pinned GoReleaser `v2.20.3`.
- Switched `.github/dependabot.yaml` to weekly cadence across `gomod`,
  `github-actions`, and `docker`, and added `golang.org/x/*` to the `gomod`
  allowlist.
- Tightened cosign OIDC `--certificate-identity-regexp` to `@refs/tags/v.*$`
  in `.goreleaser.yaml` and `SECURITY.md`.
- Hardened the Helm `test-connection` pod with
  `automountServiceAccountToken: false`, `imagePullSecrets`, and minimal
  resource requests/limits.
- Enabled `goheader`, lowered `gocyclo` to `25`, removed the `comments`
  exclusion preset in `.golangci.yml`, and documented exported identifiers and
  packages.
- Synchronised `README.md`, `CLAUDE.md`, `CONTRIBUTING.md`, `DEVELOPMENT.md`,
  and `charts/flux-drift-webhook/README.md` with all v0.4.x features and flags.

## [0.4.2] - 2026-12-02

HelmRelease drift-ignore support, dry-run handling, hot-path accuracy and
performance improvements, Helm chart validation guards, and test/e2e suite
hardening.

### Added

- Support for `HelmRelease.spec.driftDetection.ignore` rules alongside
  `Kustomization.spec.ignore` (retaining `.spec.driftDetection` in
  `StripOwnerForCache`).
- Support for `helm-controller` `Operation: Update` `managedFields` entries
  so classic Helm 3 client-side upgrades are protected in addition to SSA.
- Dry-run awareness (`req.DryRun`): dry-run requests log `"dryRun": true`,
  never increment `denials_total` or `ownership_conflicts_total`, and can
  optionally be allowed with warnings via `--allow-dry-run` (`ALLOW_DRY_RUN`
  / Helm `config.allowDryRun`, default `false`).
- Real admission envtest integration suite
  (`TestIntegration_AdmissionWebhook_EndToEnd`) exercising live TLS
  `AdmissionReview`s, Flux CRDs, `StripOwnerForCache`, and CEL
  `matchConditions`.
- Four new native Go fuzz targets (`Fuzz_IgnoreRules`,
  `Fuzz_GetConflictingFields`, `Fuzz_StripOwnerForCache`, `Fuzz_Handle`) and
  expanded enforce-mode E2E tests (`E14`–`E16`, `H5`) plus live Helm chart
  install and `helm test` verification in `e2e/run-e2e.sh`.
- Optional `podDisruptionBudget.maxUnavailable` support in the Helm chart.

### Fixed

- `ComputeFieldDiff` now fails closed when subtrees differ at `maxDiffDepth`,
  avoids allocating paths for unchanged leaf fields, guards scalar equality
  against uncomparable types, and preserves exact `int64 > 2^53` values via
  `sigs.k8s.io/json.UnmarshalCaseSensitivePreserveInts`.
- `parseOwnerIgnoreRules` and selector evaluation now fail closed on mistyped
  fields instead of degrading to match-all waivers, and cache compiled
  anchored regexes in a bounded `sync.Map`.
- `StripOwnerForCache` constructs a clean metadata map (dropping large
  annotations such as `last-applied-configuration` and `managedFields`)
  without mutating the caller's map in place.
- Hardened Helm `values.schema.json` and templates (`ClusterIssuer`, `Ed25519`
  key size omission, RSA key size floor `>= 2048`, PDB drain-deadlock guard,
  `namespaceLabelValue` / HPA / ServiceAccount render guards, optional
  `podMonitor.interval`).
- Fixed `Makefile` (`clean` permissions on envtest bins, offline
  `verify-manifests` with `kubeconform` + `helm lint`, strict `verify-docker`,
  staged-aware `verify-dirty`, `-race` on `test-integration`), `metrics_test`
  `-count=2` compatibility, `handler_test` error-reason assertions, and E2E
  ephemeral port-forwarding and failure diagnostics.

## [0.4.1] - 2026-12-02

VWC lifecycle, alerting, and Helm networking/service fixes.

### Added

- `--webhook-service-name` (`WEBHOOK_SERVICE_NAME`), `--webhook-service-port`
  (`WEBHOOK_SERVICE_PORT`), and `--cert-manager-inject-ca-from`
  (`CERT_MANAGER_INJECT_CA_FROM`) flags wired from the Helm chart and base
  manifests so custom Service names/ports stay aligned under SSA and
  recreated VWCs self-heal `caBundle` automatically via `cert-manager`.
- New Prometheus gauges `flux_drift_webhook_config_sync_success` and
  `flux_drift_webhook_vwc_cabundle_valid`, plus pre-initialized
  `flux_drift_webhook_config_updates_total{status="success"|"error"}`.
- New `PrometheusRule` alerts `FluxDriftWebhookCABundleMissing` (critical),
  `FluxDriftWebhookOwnerLookupErrors` (warning), and
  `FluxDriftWebhookHighLatency` (warning).
- Shared `config.BuildExcludedNamespaces` helper wired into both the VWC
  reconciler and the admission handler so `--extra-excluded-namespaces` and
  custom `--flux-namespace` values apply consistently in-handler.

### Fixed

- Split `NetworkPolicy` ingress rules for the `metrics` (`8080`) and `health`
  (`8081`) ports in the Helm chart and Kustomize base so setting
  `networkPolicy.metricsFrom` never blocks kubelet probes.
- Removed `*.md` from `charts/flux-drift-webhook/.helmignore` so `README.md`
  is preserved in packaged OCI charts (`helm show readme`).
- Propagate non-`NotFound` errors during VWC `Get`, replace blind `Update`
  event suppression with a semantic `vwcNeedsReconcile` predicate that
  ignores `caBundle`-only mutations while reconciling rule/policy drift
  immediately, bound controller failure backoff to 2m, scope the VWC
  informer by `metadata.name`, and validate positive duration flags at
  startup.
- Fixed `FluxDriftWebhookConfigUpdateFailing` and
  `FluxDriftWebhookOwnershipConflict` PromQL expressions so first-error and
  new-series transitions alert reliably.

## [0.4.0] - 2026-12-02

Security and admission-engine hardening release.

### Breaking / upgrade notes

- `/debug/pprof/*` endpoints are now **disabled by default** on the metrics
  port (`:8080`). Pass `--enable-pprof=true` (env `ENABLE_PPROF=true` or
  Helm `config.enablePprof: true`) only when profiling is actively needed.
- Core Flux controller bypass in the Flux namespace is now restricted to the
  controller matching the resource owner (`kustomize-controller` for
  Kustomization-managed objects, `helm-controller` for HelmRelease-managed
  objects). Non-reconciling Flux controllers (`source-controller`,
  `notification-controller`, `image-reflector-controller`,
  `image-automation-controller`) no longer bypass drift prevention.

### Added

- `--enable-pprof` (`ENABLE_PPROF`, default `false`) and Helm
  `config.enablePprof` to opt in to `/debug/pprof/*` handlers.
- `--default-reconciler-sa` (`DEFAULT_RECONCILER_SA`, default
  `flux-reconciler`) and Helm `config.defaultReconcilerSa` so strict
  multi-tenant clusters can customize or disable (`""`) the fallback
  reconciler service account allow-list.
- `IsOwningFluxController`, `GetAllFluxManagementInfos`,
  `HasFluxApplyManager`, and `CheckFluxManagedFieldsTampering` guards.
- Explicit TLS 1.2+ minimum version and modern AEAD ECDHE cipher suites on
  the webhook server listener.
- Prometheus label sanitization for `operation` and `kind` to bound metric
  cardinality on malformed admission requests.
- `kube-system:namespace-controller` in the default system-controller
  allow-list to prevent informer-lag false denials during namespace teardown.

### Fixed

- Pre-request (`oldObject`) Flux labels are now evaluated first on `UPDATE`,
  and non-Flux ownership label modifications are denied before `.spec.ignore`
  evaluation; root `""` ignore pointers can no longer waive wiping
  `managedFields` on untouched fields.
- Non-Flux `CREATE` and `UPDATE` requests spoofing or expanding a Flux SSA
  `fieldManager` (`kustomize-controller*` / `helm-controller*`) are denied
  with `denied_managed_fields_tampered`.
- Cluster-scoped `Namespace` `CREATE` requests now compute the correct
  `_<name>__Namespace` inventory ID and evaluate `--namespace-label` directly
  from the request payload instead of querying the cache for a not-yet-created
  namespace.
- Initial Flux adoption of unlabelled resources is allowed without recording
  a spurious ownership conflict, and deliberate cross-controller hand-offs
  carrying `fluxcd.io/drift-prevention-bypass: disabled` or
  `kustomize.toolkit.fluxcd.io/reconcile: disabled` on the old object are
  honoured.
- Defensive slice cloning in `internal/config` getters prevents mutation of
  shared package slices; empty Flux label values no longer mask secondary
  ownership labels.

## [0.3.3] - 2026-12-02

Maintenance release: dependency and toolchain refresh clearing the Go stdlib
CVE (`GO-2026-6859`) surfaced by `govulncheck`.

### Changed

- Go 1.27.4, controller-runtime v0.25.3, `k8s.io/*` v0.37.3,
  `fluxcd/pkg/runtime` v0.124.0, `golang.org/x/net` v0.63.0 (closes #52,
  #53, #54, #55).
- CI: GitHub Actions (`actions/setup-go` v7.1.0, `sigstore/cosign-installer`
  v4.1.4, `anchore/sbom-action` v0.24.4) and Docker base image bumps
  (`golang:1.27.4-alpine`, `gcr.io/distroless/static:nonroot`).

## [0.3.2] - 2026-11-06

Maintenance release: dependency and toolchain refresh clearing the Go stdlib
and `golang.org/x/net` CVEs surfaced by `govulncheck` and the weekly Trivy
image scan (#45).

### Changed

- Go 1.27.3, `k8s.io/*` v0.37.2, `fluxcd/pkg/runtime` v0.122.0,
  `prometheus/client_golang` v1.25.0, `spf13/pflag` v1.1.0, `golang.org/x/net`
  v0.62.0 (closes #45, #46, #47, #48, #49, #50).
- CI: `golangci-lint` v2.15.0, `govulncheck` v1.9.0, `kustomize` fallback
  v5.8.3; GitHub Actions (`actions/upload-artifact` v7.0.2, `helm/kind-action`
  v1.15.2, `docker/login-action` v4.8.0, `sigstore/cosign-installer` v4.1.3,
  `anchore/sbom-action` v0.24.3, `goreleaser/goreleaser-action` v7.3.0) and
  Docker base image bumps (`tonistiigi/xx:1.10.0`, `golang:1.27.3-alpine`,
  `gcr.io/distroless/static:nonroot`).
- e2e vendored manifests: cert-manager v1.21.3, prometheus-operator v0.95.1,
  Flux v2.10.0, podinfo 6.17.0; single-platform `ctr images import` fallback
  for `podinfo` side-loading on Docker Engine with the containerd image store.

## [0.3.1] - 2026-10-05

Maintenance release: dependency and toolchain refresh.

### Upgrade notes

- The events recorder now uses the `events.k8s.io/v1` API
  (`fluxcd/pkg/runtime` v0.114.0). The shipped ClusterRole (base and chart)
  grants `create`/`patch` on `events` in `events.k8s.io` as well as the core
  group; if you maintain your own RBAC, add that grant or the VWC controller's
  Events are denied.

### Changed

- Go 1.27.1, controller-runtime v0.25.2, `k8s.io/*` v0.37.1,
  `fluxcd/pkg/runtime` v0.114.0 (#43, closes #39).
- CI: envtest assets 1.37.0 (matrix 1.30.3/1.37.0), golangci-lint v2.14.0,
  kubeconform v0.8.0; GitHub Actions and Docker base image bumps.
- e2e vendored manifests: cert-manager v1.21.2, prometheus-operator v0.94.1,
  Flux v2.9.6, podinfo 6.15.0.

## [0.3.0] - 2026-08-26

The full remediation of the 2026-07-31 external review: all 41 findings
addressed (admission-logic hardening, VWC lifecycle, CI/supply chain,
observability, chart, tests, docs).

### Breaking / upgrade notes

- The Helm chart now **refuses to render** when the release namespace differs
  from `config.fluxNamespace` (default `flux-system`). Installs outside the
  Flux namespace were silently broken (the webhook would deny the Flux
  controllers themselves in enforce mode); set `config.fluxNamespace`
  explicitly only if Flux itself runs in that namespace.
- `values.schema.json` now rejects unknown keys at the root and under
  `config`. Typoed values that were silently ignored (e.g. `config.audit_only`)
  now fail `helm install`. Fix the key names.
- The multi-tenant fallback identity (`flux-reconciler`) is only accepted in
  the **owning** Kustomization/HelmRelease's namespace. Setups relying on a
  reconciler SA in any other namespace were relying on a spoofable check.
- The release workflow's `workflow_dispatch` dry-run trigger was removed (it
  never worked).
- The unreachable decision reasons `denied_diff_error` and
  `denied_internal_error` were removed; `denied_metadata_error` is new (and,
  unlike before, honours `--audit-only`).

### Added

- The deployed manifests ship the real (static) VWC rules and matchConditions;
  the controller applies the safety-critical fields (`failurePolicy`,
  `timeoutSeconds`, namespaceSelector) and recreates a deleted VWC fail-open,
  with a `ConfigRecreated` Warning Event (needs the new `create` RBAC verb,
  granted by base and chart).
- Alerts: a `PrometheusRule` (base + chart, `prometheusRule.enabled`) covering
  the fail-open window, VWC re-apply failures, deny spikes and ownership
  conflicts; the NetworkPolicy now admits the metrics/health ports
  (`networkPolicy.metricsFrom` restricts peers).
- Chart knobs: `webhook.failurePolicy` / `webhook.timeoutSeconds` /
  `webhook.extraExcludedNamespaces` (driven through new binary flags so both
  VWC writers stay identical), `priorityClassName`,
  `topologySpreadConstraints`, `certManager.certificate.duration`/`renewBefore`.
- Cache diet for large estates: owners cached with only the three read fields,
  Namespaces watched metadata-only, managedFields stripped everywhere; a
  "Resource Sizing" README section documents scaling the memory limit.
- New metric `flux_drift_webhook_owner_lookup_errors_total{owner_kind}`;
  latency buckets extended to 10s to cover the timeout region.
- CI: the kind e2e suite runs on every PR; releases are gated on tests; a
  weekly Trivy scan re-examines the published image; `govulncheck` runs per
  PR; the envtest suite is matrixed over Kubernetes 1.30 (the floor) and 1.36.
- e2e: the HelmRelease half (H1–H4, T6h) and a VWC auto-repair test (T13).

### Fixed

- `rules: []` in the shipped manifests let a GitOps applier wipe the
  controller-applied VWC rules on every reconciliation (protection silently
  OFF up to ~50% of the time).
- A deleted VWC was recreated with apiserver defaults (`failurePolicy: Fail`,
  no namespaceSelector, no caBundle): a cluster-wide fail-closed trap.
- A SA named `apiserver` in a namespace named `system` could spoof
  `system:apiserver` and delete Flux-applied resources.
- RBAC least privilege: VWC writes scoped to the managed object, leases moved
  to a namespaced Role (previously: write access to **every** VWC and lease in
  the cluster).
- `helm test` could never pass (runAsNonRoot with a root busybox image).
- `make deploy-dev`/`deploy-prod` deployed a floating `:latest`; both overlays
  now pin the released tag.
- Metadata-extraction failures hard-denied even in audit mode and were
  invisible in metrics.
- A leftover `--discovery-interval` silently overrode an explicit
  `--vwc-resync-interval`.
- `--system-controller-sas` accepted silently-inert entries; now validated at
  startup.
- Docs: chart README floor/runtime defaults, NOTES.txt discovery wording,
  metrics port-forward command, emergency-disable runbook.

## [0.2.0] - 2026-07-23

### Breaking / upgrade notes

- **Kubernetes floor raised to 1.30** (CEL `matchConditions` GA); the chart
  declares `kubeVersion: ">=1.30.0-0"`.
- `--discovery-interval` is deprecated (alias of `--vwc-resync-interval`):
  per-GroupVersion discovery was replaced by a single wildcard rule + CEL
  matchConditions, covering CRDs the moment they are installed.
- The prod overlay switched from audit-only to **enforce**.

### Added

- Enforce-mode e2e suite (E1–E13) proving the webhook blocks, on a vendored,
  offline-capable kind stack (cert-manager, Flux, podinfo).
- `.spec.ignore` (Flux DriftIgnoreRules) waiver, owner-inventory CREATE veto,
  multi-tenant identity via the owner's `.spec.serviceAccountName`,
  namespace-teardown cascade bypass, readiness gated on informer cache sync.
- Ownership-conflict metric (`flux_drift_webhook_ownership_conflicts_total`).

## [0.1.0] - 2026-07-23

Initial release: field-level drift prevention for FluxCD-managed resources
(SSA managedFields-based), audit and enforce modes, Kustomize manifests and
Helm chart, cosign-signed multi-arch images with SBOM and SLSA provenance.

[Unreleased]: https://github.com/pmialon/flux-drift-webhook/compare/v0.4.4...HEAD
[0.4.4]: https://github.com/pmialon/flux-drift-webhook/compare/v0.4.3...v0.4.4
[0.4.3]: https://github.com/pmialon/flux-drift-webhook/compare/v0.4.2...v0.4.3
[0.4.2]: https://github.com/pmialon/flux-drift-webhook/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/pmialon/flux-drift-webhook/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/pmialon/flux-drift-webhook/compare/v0.3.3...v0.4.0
[0.3.3]: https://github.com/pmialon/flux-drift-webhook/compare/v0.3.2...v0.3.3
[0.3.2]: https://github.com/pmialon/flux-drift-webhook/compare/v0.3.1...v0.3.2
[0.3.1]: https://github.com/pmialon/flux-drift-webhook/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/pmialon/flux-drift-webhook/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/pmialon/flux-drift-webhook/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/pmialon/flux-drift-webhook/releases/tag/v0.1.0
