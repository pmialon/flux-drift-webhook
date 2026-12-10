# Development

How to build, test and run `flux-drift-webhook` locally. The conventions here mirror the FluxCD
community's.

## Prerequisites
- **Go 1.27.4+**
- **kustomize 5.4+**, **kubectl**, and **helm** (plus **kubeconform** for offline schema checks)
- **Docker** or **Podman** (for image builds / e2e)
- **golangci-lint v2** (for `make lint`)
- Optional, for the lint targets `make verify` runs when they are installed: **shellcheck**, **hadolint**, **zizmor**. A missing one is skipped with a message; CI always runs them.
- For e2e: **kind** and **curl** (all third-party manifests — cert-manager, Prometheus Operator CRDs, Flux and podinfo — are already vendored under `e2e/`)

The manager is bootstrapped on [`fluxcd/pkg/runtime`](https://pkg.go.dev/github.com/fluxcd/pkg/runtime)
(logger, leader election, events, pprof and probes option structs) with flags bound via `pflag`.

## Common tasks
```sh
make build           # build the webhook binary into bin/
make test            # unit tests (CGO-free); also runs the native fuzz seed corpora; writes coverage.out
make test-unit       # short unit tests only (-short, CGO-free)
make test-race       # unit tests with the race detector (requires CGO)
make fuzz-smoketest  # run each native Go fuzz target for FUZZ_TIME (default 20s)
make envtest         # install the kube-apiserver/etcd binaries for the integration suite
make lint            # golangci-lint (the envtest suite included: the config sets the integration build tag)
make lint-workflows  # actionlint + zizmor over .github/
make lint-shell      # shellcheck over e2e/*.sh and hack/*.sh
make lint-docker     # hadolint over the Dockerfile
make fmt vet tidy    # format, vet, and tidy go.mod (-compat=1.27)
make coverage-check  # fail if total coverage of coverage.out is below COVERAGE_MIN
make vulncheck       # govulncheck at the pinned version
make verify          # full local gate: fmt+vet+tidy+generate+lint (Go, workflows, shell, Dockerfile)+deps+build+test+coverage floor+manifests + clean-tree check
make verify-docker   # build the image and smoke-test its --help entrypoint
make ci              # local full-gate aggregate: verify + vulncheck + verify-docker + test-integration + fuzz-smoketest + test-e2e
make deploy-dev IMG=flux-drift-webhook:dev   # deploy the image you built instead of the pinned one
```

## Tests
- Unit tests use the standard `testing` package with table-driven cases. Run a single test with:
  ```sh
  go test ./internal/webhook/ -run TestHandle_DeleteInheritedLabelAllowed -v
  ```
- Integration tests are behind a build tag (`//go:build integration`): `make test-integration`. They
  run against a **real apiserver** via `fluxcd/pkg/runtime/testenv`, so they depend on `make envtest`,
  which installs the `kube-apiserver`/`etcd` binaries through `setup-envtest` (exporting
  `KUBEBUILDER_ASSETS`, `ENVTEST_K8S_VERSION=1.37.0` with a `1.36.0` fallback).
  > **Note:** those binary assets are fetched from an external GitHub index, **not** via
  > `GOPROXY`; GitHub-hosted runners can fetch them over the network, so in CI `test-integration`
  > runs as a **required automatic gate**. Fallbacks in restricted networks: pre-seed the assets
  > (`ENVTEST_INSTALLED_ONLY=1`) or pass `--index <mirror>`.
- `cmd/webhook/parity_test.go` compares the shipped `ValidatingWebhookConfiguration` with what the
  controller applies; it renders with `kustomize` and `helm` and **skips** the cases whose tool is
  missing, so install both before trusting a green `make test` after touching the VWC, the chart
  or the flags.
- Against a live cluster: `make test-webhook` (webhook in audit-only mode) and `make test-enforce`
  (enforce mode, Flux installed). Both refuse a kubectl context that is not a kind cluster unless
  `E2E_ALLOW_NON_KIND=true`: they impersonate Flux, rewrite the webhook's ClusterRole and delete its
  ValidatingWebhookConfiguration.
- Full end-to-end on a kind cluster: `make test-e2e` (needs `docker`, `kind`, `kubectl`,
  `kustomize`, `helm` and `curl`). The cluster gets its own kubeconfig, so your current context is
  neither used nor changed; on failure, diagnostics are saved under `output/e2e-artifacts/`.

### CI gates
On top of `make verify`, the pipeline adds `govulncheck`, `fuzz-smoketest`, `verify-codegen`, the
`test-integration` envtest matrix (1.30.3 and 1.37.0), `manifests`/`helm` (`kubeconform`), multi-arch
`build` with a Trivy scan of the image, and the `e2e` kind job (audit + enforce + Helm chart suite —
the automated proof the webhook blocks). The lint jobs (`workflow-lint`, `shell-lint`,
`docker-lint`) run the tools `make verify` skips when they are not installed. CodeQL, dependency
review and OpenSSF Scorecard run as separate workflows. Releases are gated on a `test` job (`vet`,
race tests, `govulncheck`, `helm lint`, envtest) so a tag never publishes untested code. The
release path itself — the `hack/release/` scripts, GoReleaser, the chart push — is rehearsed against
a throw-away registry by `release-dry-run.yaml` on every pull request that touches it (see
[Releasing](#releasing)). Locally, `make ci` is the full-gate aggregate (`verify` + `vulncheck` +
`verify-docker` + `test-integration` + `fuzz-smoketest` + `test-e2e`).

## Helm chart
A Helm chart in [`charts/flux-drift-webhook/`](charts/flux-drift-webhook) is an alternative to the
Kustomize manifests in `deploy/`. Run the chart verification suite (`helm lint`, 26 renders each
checked on the objects its values are about and validated with `kubeconform` when it is installed,
parity of the chart with `deploy/base` wherever both describe the same object, and 27 sets of
values the schema or a template guard must refuse; Helm 3 or 4):
```sh
./hack/test-helm-chart.sh   # also run automatically by `make verify-manifests` and `make verify`
```
GitHub Actions runs it on every pull request (the `helm` job) and the release workflow publishes
the chart to `oci://ghcr.io/pmialon/charts/flux-drift-webhook` on `vX.Y.Z` tags. Keep the templates
in sync with `deploy/base` (the chart mirrors it 1:1): the suite compares the two as text, so a
reformatting of one side must be mirrored on the other.

## Running locally
The webhook needs TLS certificates and a reachable API server. The simplest path is the kind-based
flow in `e2e/run-e2e.sh`, which installs cert-manager, deploys the webhook and runs the audit,
enforce and Helm chart suites. See [`AGENTS.md`](AGENTS.md) for the architecture and configuration
flags.

## Releasing
A release is cut by pushing a `vX.Y.Z` tag; `.github/workflows/release.yaml` does the rest with the
scripts under `hack/release/`. 0.5.0 was the first release to go through this pipeline. A rehearsal on a fork works without edits (paths
and identity derive from `GITHUB_REPOSITORY`).

1. Bump `version` and `appVersion` in `charts/flux-drift-webhook/Chart.yaml` and `newTag` in both
   overlays, move the `[Unreleased]` entries of `CHANGELOG.md` under the new version, and merge.
2. Check the tree and rehearse the release path on the commit to be tagged:
   ```sh
   hack/release/preflight.sh vX.Y.Z
   gh workflow run release-dry-run.yaml --ref main
   ```
3. Tag that commit and push the tag.

Nothing is public under the version's name before the `publish` job: the image and the chart are
pushed by digest, signed, attested and verified first, and the GitHub release stays a draft.

| Job | What it does | Left behind if it fails |
|-----|--------------|-------------------------|
| `test`, `preflight` | test gate; the tag is SemVer, the chart and overlays carry it, `goreleaser check`, the version is not published yet | nothing |
| `build` | multi-arch image and chart pushed **by digest**; image smoke-tested | untagged digests |
| `sign`, `provenance` | cosign keyless signatures (image, chart) and SLSA provenance | signed, untagged digests (and their transparency-log entries) |
| `verify` | `hack/release/verify-release.sh` on both digests, without registry credentials | same |
| `draft` | install manifest pinned to the verified digest; GoReleaser creates a **draft** release; its signed checksums are verified | a draft release |
| `publish` | adds the `X.Y.Z` tags to the verified digests (`latest` for the highest stable version only), publishes the draft | possibly tags without a published release — re-run |
| `verify-published` | `hack/release/verify-release.sh X.Y.Z`, as a user would run it | a published release that needs a look |

If a run fails:

- **Re-run failed jobs** is always safe: it reuses the digests `build` produced, tagging is
  idempotent, and a version tag is never moved.
- **Re-run all jobs** builds and signs new digests. That is harmless while nothing is tagged. Once
  a version tag exists, `preflight` refuses; its error gives the commands to finish a half-done
  publication by hand (`hack/release/promote.sh apply`, `gh release edit --draft=false`,
  `hack/release/verify-release.sh`) with the two digests listed in the notes of the draft.
- A published version is never rebuilt. If it is wrong, release a new patch version.
- The digests of an abandoned run stay in the registry with their signatures; no version tag
  points at them, and nothing cleans them up.
- GoReleaser replaces any draft release named after the tag, one written by hand included.

Both ghcr.io packages must be public: `verify` reads them without credentials on purpose, so that
it checks what users will be able to check.

`release-dry-run.yaml` runs the same scripts against a registry that lives in the job. It covers
the two-platform build (without QEMU), the smoke test, the chart push, the manifest render,
GoReleaser in snapshot mode, tag promotion and its refusals, and that a second build of the commit
yields the same `linux/amd64` image. It holds no signing identity, so it does **not** cover keyless
signing, the SLSA generator, the GitHub release itself, or anything specific to ghcr.io. It is
path-filtered: do not make it a required status check.

`hack/release/install-tools.sh` supports linux/amd64 only; on another platform install `crane` and
`slsa-verifier` yourself before running `verify-release.sh`.

### Pins Dependabot does not bump
Dependabot covers Go modules, GitHub Actions and the `Dockerfile` base images, each after a 7-day
cooldown. These are bumped by hand:

| Pin | Where |
|-----|-------|
| `govulncheck` | `Makefile` (`GOVULNCHECK_VERSION`, used by `ci.yaml` and `release.yaml` through `make vulncheck`) **and** the literal in `scan.yaml` |
| `actionlint` | `Makefile` (`ACTIONLINT_VERSION`) |
| `setup-envtest`, `ENVTEST_K8S_VERSION` | `Makefile`; the `integration` matrix in `ci.yaml` |
| `golangci-lint` | `ci.yaml` (`version:` input of the action) |
| `kubeconform`, `kustomize`, `shellcheck`, with their sha256 | `hack/ci-install-tools.sh` |
| `crane`, GoReleaser, `slsa-verifier`, with their sha256 | `hack/release/install-tools.sh` |
| `registry:2.8.3@sha256:…` | `release-dry-run.yaml` (service container) |
| `busybox` (`helm test`) | `tests.image` in the chart's `values.yaml` and README: Dependabot's `helm` updater queries `docker.io` for a fully qualified image, which its proxy refuses |
| cert-manager, Prometheus Operator CRDs, Flux, podinfo | `Makefile` (`*_VERSION`), then `make e2e-vendor` |

cosign, Syft, zizmor, hadolint and Trivy follow the actions that install them, which Dependabot
bumps. Not pinned at all: the BuildKit image and the SBOM scanner image it pulls
(`moby/buildkit:buildx-stable-1`, `docker/buildkit-syft-scanner:stable-1`), and the `helm` binary
of the runner image, which the `helm`, `e2e` and release jobs use (the release also uses the
runner's `kustomize`).

## Before opening a pull request
Run `make verify` — it must pass and leave a clean git tree (no uncommitted codegen/tidy/format
changes). See [`CONTRIBUTING.md`](CONTRIBUTING.md).
