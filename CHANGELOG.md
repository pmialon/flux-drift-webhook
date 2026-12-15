# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[SemVer](https://semver.org/) (0.x: minor versions may carry breaking changes —
read the **Breaking / upgrade notes** before widening a version range).

## [Unreleased]

## [0.5.2] - 2026-12-15

Maintenance release: toolchain and dependency refresh clearing the CVEs
surfaced by the weekly `govulncheck` scan (closes #68). No change to the
webhook's behaviour, the chart templates or the manifests besides the version.

### Security

- Go 1.27.5 (`golang:1.27.5-alpine` build image): `GO-2026-7037`,
  `GO-2026-7038`, `GO-2026-7039`, `GO-2026-7049` (`net/http`,
  `mime/multipart`, `encoding/json`), and the standard-library side of
  `GO-2026-7051` and `GO-2026-7052`.
- `golang.org/x/net` v0.64.0: `GO-2026-7051` (IDNA processing, reachable from
  the VWC controller's API client) and `GO-2026-7052` (HTTP/2).

## [0.5.1] - 2026-12-10

No change to the webhook, the chart templates or the manifests besides the
version.

### Changed

- Dependabot no longer runs its `helm` updater: it only covered the chart's
  `helm test` image and failed on it (it queries `docker.io` for a fully
  qualified image, which its proxy refuses). The image is bumped by hand
  (`DEVELOPMENT.md`, "Pins Dependabot does not bump").
- `SECURITY.md`, `DEVELOPMENT.md` and `AGENTS.md` no longer announce a first
  run of the release pipeline: 0.5.0 went through it, and every workflow has
  run on GitHub-hosted runners at least once.

## [0.5.0] - 2026-12-10

### Breaking / upgrade notes

- A non-Flux `UPDATE` that names a new owner in `.metadata.ownerReferences` of a
  Flux-applied object is now denied (`denied_owner_reference_added`, a new
  decision reason). **Check before upgrading an enforcing deployment:** an
  operator that adopts objects you keep in Git — Cluster API setting the
  `Cluster` as owner of infrastructure objects is the usual case — will be
  refused until the owning Kustomization/HelmRelease lists
  `/metadata/ownerReferences` in its ignore rules, or the operator's service
  account is added to `--system-controller-sas`. Run the new version in audit
  mode first and look for the reason in
  `flux_drift_webhook_requests_total`.
- The webhook rule now also selects the `status` and `finalize` sub-resources
  (`resources: ["*", "*/status", "*/finalize"]`) and each webhook entry carries
  a second `matchCondition`, `subresource-changes-metadata`. A non-Flux `UPDATE`
  through either sub-resource that changes metadata of a Flux-applied object is
  now evaluated like the same change on the resource itself, and denied when
  that change would be (see Security). **Upgrade the manifests or chart together
  with the image**, as for any change to the rules: the controller and the
  deployed manifest must apply identical `rules` and `matchConditions`, and
  while an old controller still holds the lease it re-applies the old ones. A
  controller that writes Flux-declared labels, annotations or finalizers through
  a status patch will be refused; audit mode shows it under the usual reasons.
- A non-Flux `UPDATE` adding one of Flux's own opt-out markers to a Flux-applied
  object is now denied (`denied_bypass_annotation_added`) in every form Flux
  obeys, not only the exact-case `reconcile: disabled` annotation: the same key
  as a **label**, any **casing** of the value, and the
  `kustomize.toolkit.fluxcd.io/ssa: ignore`,
  `kustomize.toolkit.fluxcd.io/prune: disabled` and
  `helm.toolkit.fluxcd.io/driftDetection: disabled` markers. Apply the bypass
  annotation via Git before setting any of them by hand.
- **Helm 4: pass `--force-conflicts` to `helm upgrade`** for this release (it
  changes the webhook `rules`), and whenever an upgrade changes
  `webhook.failurePolicy`, `webhook.timeoutSeconds`,
  `webhook.extraExcludedNamespaces`, `service.port`, `service.name` or
  `config.fluxNamespace`. Helm 4 applies server-side and stops on the fields
  the running controller owns; without the flag the release is left `failed`
  with the Deployment already updated. Helm 3 and Flux's helm-controller are
  not affected. See "Upgrading" in the chart README.
- **The chart refuses values it used to accept:** `service.type` other than
  `ClusterIP`; `prometheusRule.enabled=true` with `podMonitor.enabled=false`
  and no `prometheusRule.job`; a `podDisruptionBudget` that leaves no pod
  evictable at the effective minimum replica count, percentages and
  `maxUnavailable: 0` included; a `minAvailable`/`maxUnavailable` string that
  is neither a count nor a percentage. Render your values with the new chart
  before upgrading.
- **RBAC is narrower.** The ClusterRole no longer grants `get`/`update` on
  ValidatingWebhookConfigurations, and `list`/`watch`/`create` are scoped by
  `resourceNames` to the managed one, like `patch`: a compromised webhook pod
  can neither read the other admission configurations of the cluster nor
  register a webhook of its own. Kustomize users who pin an older image
  against these manifests need v0.4.1 or later: earlier images list every
  ValidatingWebhookConfiguration, which is now Forbidden, and their cache
  never syncs.
- **The serving certificate is re-issued once on upgrade.** It is now signed
  by a CA the manifests create (`<name>-ca`, `<name>-ca-issuer`) instead of
  the self-signed issuer (see Fixed). cert-manager re-issues it without a
  manual step; with cainjector older than cert-manager 1.19 that one re-issue
  swaps the trust anchor a last time, and admission calls fail open until the
  pods pick the new certificate up. `certManager.issuer.create=false` and
  BYO-TLS installs are not affected.
- The install manifest attached to a GitHub release
  (`flux-drift-webhook.deployment.yaml`) now references the image as
  `ghcr.io/pmialon/flux-drift-webhook:<version>@sha256:…` instead of the tag
  alone. It resolves to the same image; tooling that reads the `image:` field
  of that asset and expects a bare tag has to accept the digest.
- **A Flux reconciler may now adopt an object whose owner no longer exists**
  (`allowed_owning_flux_controller` where `denied_wrong_flux_controller` was
  returned). Objects left behind by a Kustomization or HelmRelease deleted
  without pruning, or renamed, were refused to every later owner for good.
  **Read before upgrading a multi-tenant cluster:** this holds for tenant
  reconcilers too, so objects a platform Kustomization applies into a tenant
  namespace are adoptable by that tenant — RBAC permitting — for as long as
  the platform Kustomization does not exist. `SECURITY.md` ("Orphan
  adoption") states the boundary; an owner that exists, or cannot be read,
  keeps the deny and the conflict metric.
- An owner whose drift-ignore rules exceed 64 KiB of JSON waives nothing
  (fail closed): edits it used to waive are denied
  (`denied_update_flux_managed_fields`).
- `make deploy-dev` and `make deploy-prod` now honour `IMG` (see Fixed),
  including an `IMG` exported in the environment for another purpose.

### Security

- **A ValidatingWebhookConfiguration that was absent when the controller
  started was never created**: the controller only reacted to watch events
  and to its own resync, which follows a first reconciliation. The webhook
  then ran ready and intercepted nothing. The leader now reconciles once when
  it starts.
- **An object installed by Helm without server-side apply lost its protection
  after eleven writes under distinct field-manager names** (through `status`
  they did not even reach the webhook): the API server folds the oldest
  `Update` entries into `ancient-changes`, helm-controller's included. The
  folded entry now stands for the Helm install, unless the HelmRelease
  inventory was read and does not list the object.
- **`helm.sh/resource-policy: keep` can no longer be added by hand** to a
  Flux-applied object (`denied_bypass_annotation_added`): Helm reads it on the
  live object and then leaves the object behind on upgrade, rollback and
  uninstall.
- Denial messages and their log lines name at most 20 field paths, then a
  count: the request decides how many there are.
- **Deletion by proxy through the garbage collector.** `patch` rights on a
  Flux-applied object were enough to delete it: add an `ownerReference` to an
  owner that does not exist and the garbage collector removes the object within
  seconds, under an identity the DELETE check allows. See the upgrade note
  above for the new guard and its two waivers.
- **Metadata written through the `status` sub-resource was never checked.** The
  API server stores the labels, annotations, ownerReferences and finalizers sent
  to `<resource>/status` on the parent object of a built-in kind (and those sent
  to `namespaces/finalize`), while the webhook neither selected sub-resources
  nor evaluated them. `kubectl patch --subresource=status` was therefore enough
  to add the bypass annotation, strip the Flux ownership labels or add an
  `ownerReference` on a Flux-applied Deployment, Service, Namespace, … for anyone
  holding `patch` on `<resource>/status` — which a wildcard RBAC rule grants.
  Those requests are now evaluated like any other `UPDATE`; ordinary status
  writes are filtered out by the API server and never reach the webhook.
- **Flux opt-out markers escaped the two-step-bypass guard.** Flux reads its
  markers from labels and annotations alike and compares values
  case-insensitively; the guard only watched one exact annotation. A marker in
  any other form froze the object against every later change from Git — or, with
  `prune: disabled`, kept it alive after Git dropped it — without touching a
  Flux-managed field. The exact-case annotation remains the only form honoured
  as a bypass (`allowed_reconcile_disabled`), so a marker planted earlier does
  not become one.
- **Unbounded metric cardinality.** Both owner labels of
  `flux_drift_webhook_ownership_conflicts_total` come from the denied request,
  so a tenant reconciler flipping the Flux labels to ever-new owners could grow
  the registry until the pod was OOM-killed — at which point
  `failurePolicy: Ignore` fails open. At most 256 owner pairs are now tracked;
  later ones are counted under `previous_owner="<overflow>"`,
  `new_owner="<overflow>"`.
- **A tenant could run the webhook out of memory through its own
  Kustomizations.** The cache held `.spec.ignore` and `.status.inventory` as
  decoded objects, many times the size of their JSON: a few dozen owners with
  long ignore lists were enough to OOM-kill every replica during cache sync,
  after which `failurePolicy: Ignore` fails open. Both are now cached as text,
  and an oversized ignore list is not cached at all (see the upgrade notes).
  Measured on
  the cache transform's output, not on a running pod: 191 MiB → 0.1 MiB for
  60 owners × 8000 rules, 88 MiB → 9.6 MiB for 2000 owners × 100 inventory
  entries. The number of owners a tenant creates is still unbounded (README,
  "Resource Sizing").
- **A release could be public before it was signed.** The image was pushed as
  `X.Y.Z` and `latest` first; signing, provenance, the chart and the GitHub
  release came afterwards, so a failure in between left a pullable,
  half-attested version, and a re-run re-pointed its tag. The release workflow
  now pushes the image and the chart by digest, signs them, verifies the
  signatures and the SLSA provenance with the documented commands, and only
  then adds the version tags and publishes the GitHub release. A version tag is
  never moved. `SECURITY.md` documents verification against the exact identity
  of the version's tag, and `hack/release/verify-release.sh <version>` runs it.
  Not yet exercised by a real release: rehearsed against a local registry,
  without signing.
- **Release tooling ran with more than it needed.** QEMU emulation — a
  privileged container from an unpinned image — is gone from the release: the
  Dockerfile cross-compiles and now asserts the architecture of the binary it
  built. The Go cache written by unprivileged CI jobs is no longer restored by
  the release workflow, and the signing identity is held by a job that runs no
  code from the repository.
- `SECURITY.md` gains a security model: what the webhook guarantees, what it
  does not, why `failurePolicy: Ignore` is best-effort and what `Fail` costs.

### Fixed

- **Flux-applied bare Pods could not be removed with their node.**
  `kube-system:pod-garbage-collector` and `kube-system:node-controller` join
  the default lifecycle identities.
- **An ownerReference whose API version alone is rewritten is the same
  owner** (Cluster API rewrites them after a CRD version bump); the guard
  compares the API group.
- **A HelmRelease applied by a Kustomization never reconciled in enforce
  mode.** helm-controller records the finalizer it puts on every HelmRelease
  as an `Update` entry under its own field manager, which the webhook read as
  a Helm install — hence as a spoofed Flux manager on an object helm-controller
  does not own (`denied_managed_fields_tampered`). Such an entry now counts as
  what Flux applied only on objects carrying the HelmRelease labels, entries
  written through a sub-resource never do, and a core Flux controller writing
  under its own field manager is not spoofing it. The same entry forged by
  anyone else is still refused.
- **Finalizers are compared per entry.** With one finalizer declared in Git,
  no controller could add or remove its own next to it (the list was diffed as
  a whole).
- **A finalizer declared in Git could never be removed**, leaving the object
  `Terminating` for good once Flux pruned it. An UPDATE that only lifts
  finalizers from an object already being deleted is now allowed
  (`allowed_deletion_in_progress`).
- **Requests that took longer than the API server waits were admitted**
  (`failurePolicy: Ignore`): the field diff was quadratic in the number of
  changed keys of one map (seconds for 100 000 keys), and a selector regex in
  an owner's ignore rules could take seconds and a hundred megabytes to
  compile. The diff is now linear and selector regexes are bounded by a
  per-request budget (the regex cache is gone); over budget, the ignore rules
  waive nothing. Finalizer lists and owner references are compared in linear
  time too.
- **Controllers could not write their own labels or annotations on objects
  installed by Helm without server-side apply.** A classic Helm install is
  recorded as an `Update` entry that owns each map it created as a whole
  (`f:annotations: {".": {}, …}`), and the field check read that as ownership
  of every key in the map. In enforce mode the volume binder could not
  announce the provisioner on a `PersistentVolumeClaim` (the claim stayed
  `Pending`), and — once metadata sent through `status` is evaluated — the
  deployment controller could not record `deployment.kubernetes.io/revision`
  (the rollout never progressed). Ownership is now per key, as it already was
  for server-side-applied objects: a key Flux never wrote belongs to whoever
  writes it, while the keys Helm wrote, the map itself and every field Helm
  owns as a whole stay protected. This **allows** requests that were denied
  (`denied_update_flux_managed_fields` → `allowed_no_field_conflict`) on
  HelmRelease-owned objects whose release was installed client-side.
- The documented way to abandon a resource — declaring
  `kustomize.toolkit.fluxcd.io/reconcile: disabled` in Git — could not work:
  kustomize-controller stops applying an object as soon as its desired state
  carries that marker, so the annotation never reached the cluster and nothing
  was waived. `README.md` and `AGENTS.md` now describe the flow that does
  (bypass annotation plus `prune: disabled`, both applied by Flux).
- `denied_parse_error` was described as unreachable through the handler and
  only tested at function level. It is reachable (a number beyond float64
  range passes the metadata decode and fails the full-object decode) and the
  decision-label contract test now drives it through `Handle`.
- **Each renewal of the serving certificate changed the trust anchor.** Issued
  by a self-signed issuer, the certificate was its own CA: cainjector before
  cert-manager 1.19 swapped the new one into `caBundle` at once, while the
  pods kept serving the previous certificate until the kubelet refreshed the
  Secret volume, and admission calls failed open in between. `deploy/base` and
  the chart now issue it from a 10-year CA (ECDSA P-256), which renewals leave
  untouched. With `certManager.issuer.kind=ClusterIssuer`, the kind applies to
  the bootstrap issuer only.
- **`FluxDriftWebhookConfigUpdateFailing` and
  `FluxDriftWebhookCABundleMissing` fired for ever on every non-leader
  replica**: the gauges they read are set on the leader only. They now
  aggregate with `max`, and the error clause needs errors that keep recurring
  (`increase[5m] > 0` held for 10m).
- Chart: a release installed in `kube-system`, `kube-public` or
  `kube-node-lease` listed that namespace twice in the VWC
  `namespaceSelector`, which differed from what the controller applies
  (endless SSA churn; a failed upgrade with Helm 4). The list now follows
  `config.BuildExcludedNamespaces`.
- Chart: the `helm test` Pod carried the selector label of the webhook pods,
  making it a Service endpoint, a NetworkPolicy subject and a
  PodDisruptionBudget member.
- Requests from service accounts deep-copied the owning Kustomization or
  HelmRelease out of the cache — about 40 000 allocations and 7 MB per read
  of an owner with a 20 000-entry inventory. Owners are read without the
  copy, and a service account outside the owner's namespace is answered
  without reading it.
- An owner kind the API server does not serve (no helm-controller, say) cost a
  discovery round-trip on every request naming it. The answer is remembered
  for 30 s per kind.
- `make deploy-dev` and `make deploy-prod` ignored `IMG`: they always applied
  the image pinned in the overlay, so the README's build-then-deploy sequence
  never ran the image just built. An `IMG` given on the command line or in the
  environment now replaces it; the manifests are rendered from a temporary
  copy and `kustomization.yaml` is not modified. Without `IMG` nothing
  changes.
- CI `run:` steps had no `pipefail` (GitHub's default shell), so the
  `manifests` job passed when `kustomize build` failed. `ci.yaml` now sets
  `defaults.run.shell: bash`.
- `hack/test-helm-chart.sh` failed at random (`printf | grep -q` under
  `pipefail`), and with it `make verify`.
- e2e assertions that could not fail. An allowed request proved nothing about
  which decision allowed it, or whether the webhook saw it at all
  (`failurePolicy: Ignore` lets an unanswered request through): every allow is
  now tied to the decision counter it must increment, read from all pods. A
  refusal was matched against the whole of kubectl's output, where the warnings
  attached to every denial contain `bypass` and `via Git`: only the webhook's
  message is searched now, for a fragment that names the decision. Concretely,
  `T7` passed with the bypass annotation ignored (its fixture had no Flux
  field manager), `E3`, `H3` and `E16` passed when the owner inventory was
  unreadable, and `T1`–`T3`, `T8` and `E11` named a decision their request
  never reaches — they now assert that it does not reach the webhook.
- `make test-e2e` no longer uses or changes the caller's kubeconfig: the kind
  cluster gets a private one, a cluster of the same name that already exists
  is neither reused nor deleted, and the suites refuse a non-kind context
  unless `E2E_ALLOW_NON_KIND=true`. A missing `helm` or `curl` now stops the
  run instead of skipping the Helm phase, T10's proof and T12 under a final
  `PASSED`. On failure, diagnostics are saved under `output/e2e-artifacts/`
  before the cluster is deleted, and the CI job uploads them.
- Documentation: the tables, counts and repository trees of `AGENTS.md`,
  `README.md`, `DEVELOPMENT.md`, `CONTRIBUTING.md` and the chart README follow
  the tree again (27 decision reasons, 9 alerts, 7 workflows, the e2e test
  ids), and the chart README documents what `helm uninstall` leaves behind.

### Changed

- Internal simplification of the admission handler, the VWC controller and the
  `config` package, with no change to admission decisions, messages, metrics,
  flags or the applied `ValidatingWebhookConfiguration`. Test-only and dead code
  is gone (`IsFluxController`, `HasFluxManagedFieldConflict`, `parseIgnoreRules`,
  `config.FluxServiceAccounts`, `config.ExcludedNamespaces`,
  `config.DefaultMetricsPort`/`DefaultHealthPort`); what distinguishes a
  Kustomization owner from a HelmRelease owner is stated in one table
  (`fluxOwnerKinds`); the excluded-namespace list has a single builder
  (`config.BuildExcludedNamespaces`); an `UPDATE` parses the Flux `managedFields`
  of both objects once instead of three times (`CompareFluxManagedFields`).
- Handler log lines no longer repeat the `user`, `namespace` and `operation`
  keys already bound on the request logger; each line carries the same keys and
  values as before. One message changed: an `UPDATE` whose new object carries
  malformed Flux `FieldsV1` is logged as `failed to extract Flux managed fields`
  (formerly `failed to validate Flux managed fields on update`); the decision,
  `denied_managed_fields_error`, is unchanged.
- `flux_drift_webhook_owner_lookup_errors_total` no longer counts lookups that
  are not made any more (service account outside the owner's namespace); the
  remembered "kind not served" answer still counts.
- Platform images are reproducible: every timestamp comes from the tagged
  commit, so rebuilding a tag yields the same `linux/amd64` and `linux/arm64`
  digests (`SECURITY.md`, "Rebuilding the image"). The digest of the multi-arch
  index still differs between builds.
- `.github/workflows/release-dry-run.yaml` rehearses the release path — same
  scripts, throw-away registry — on pull requests that touch it.
- The weekly scan covers the highest stable release by its own tag as well as
  `latest`, and runs `govulncheck` on the released source as well as `main`. A
  scanner that could not run opens "CVE scan could not run" instead of a
  findings issue, and a new result is added as a comment to an issue that is
  already open.
- Dependabot waits 7 days before proposing a new upstream version and now
  covers the chart's `helm test` image.
- CI: new `workflow-lint` (actionlint, zizmor), `shell-lint` (shellcheck) and
  `docker-lint` (hadolint) jobs; a coverage floor (`make coverage-check`,
  89%); a Trivy scan of the image built in the pull request; `golangci-lint`
  now covers the `integration` build tag; kubeconform, kustomize and
  shellcheck are installed from sha256-pinned archives; the `build` job no
  longer sets up QEMU.
- New workflows: CodeQL (Go), OpenSSF Scorecard, dependency review (needs the
  repository's dependency graph enabled). Scorecard and the release pipeline
  past its rehearsal have not run on GitHub-hosted runners yet.
- `make verify` also runs `lint-workflows`, `lint-shell`, `lint-docker`,
  `verify-deps` and `coverage-check` (zizmor, shellcheck and hadolint are
  skipped with a message when not installed); `make ci` also runs
  `vulncheck`.
- `hack/test-helm-chart.sh` is rewritten: 26 renders with assertions scoped
  to objects, parity of chart blocks with `deploy/base`, 27 refused sets of
  values; it runs with Helm 3 and 4, with or without `kubeconform`.
- `internal/metrics/alerts_test.go` checks every identifier of an alert
  expression (registered metric, listed external metric or PromQL
  vocabulary), that the leader-only gauges are read through `max`, and the
  rules of the rendered chart as well as those of `deploy/base`.

### Added

- Alerts `FluxDriftWebhookFailOpen` (warning) and `FluxDriftWebhookFailClosed`
  (critical), on kube-apiserver's own count of webhook calls it could not
  make. They need kube-apiserver scraped by the same Prometheus and read
  ALPHA counters; where those are not exposed they stay silent.
- PodDisruptionBudget `unhealthyPodEvictionPolicy: AlwaysAllow` (base and
  chart): pods that are not Ready no longer block node drains.
- Chart values `networkPolicy.webhookFrom` (ingress peers allowed on the
  webhook port; a commented example in `deploy/base`) and
  `prometheusRule.job` (the scrape job `FluxDriftWebhookDown` watches).
- The namespaced Role grants `get` on the backing Service, by name (base and
  chart). Nothing reads it yet: it is there for a check the controller is to
  make before recreating a deleted `ValidatingWebhookConfiguration`.
- `cmd/webhook/parity_test.go`: the `ValidatingWebhookConfiguration` of
  `deploy/` and of 21 sets of chart values must equal what the controller
  applies with the flags of the rendered Deployment.
- Enforce-mode e2e tests `E19`–`E22`: `managedFields` tampering on UPDATE
  (forged manager, grown entry, wipe); an ownership conflict between two
  Kustomizations and its `flux_drift_webhook_ownership_conflicts_total`
  series; a server-side dry-run refused without counting as a denial; the
  bypass annotation refused through `services/status`.
- `e2e/test-helm.sh` (`C1`–`C9`), run by `make test-e2e`: the chart-installed
  webhook must refuse a request, and a `helm upgrade` changing
  `webhook.timeoutSeconds` must converge on both webhook entries, survive a
  controller resync and leave Helm and the controller co-managing the
  `ValidatingWebhookConfiguration`.
- Audit test `T13b`: after an out-of-band delete, the recreated
  `ValidatingWebhookConfiguration` gets its `caBundle` back and the webhook
  answers again.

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

[Unreleased]: https://github.com/pmialon/flux-drift-webhook/compare/v0.5.2...HEAD
[0.5.2]: https://github.com/pmialon/flux-drift-webhook/compare/v0.5.1...v0.5.2
[0.5.1]: https://github.com/pmialon/flux-drift-webhook/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/pmialon/flux-drift-webhook/compare/v0.4.4...v0.5.0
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
