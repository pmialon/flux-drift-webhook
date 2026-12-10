# Security Policy

## Reporting a Vulnerability

Please report security vulnerabilities **privately** — do not open a public issue.

- Preferred: open a private advisory via GitHub Security Advisories at
  <https://github.com/pmialon/flux-drift-webhook/security/advisories/new>.
- Alternatively, email the maintainer at <pmialon@gmail.com>.

Include enough detail to reproduce the issue: the affected version or image tag, the Kubernetes
version, the webhook mode (audit or enforce) and a description of the impact. We will acknowledge
your report, work on a fix and coordinate a disclosure timeline with you. Reporters who wish to be
credited will be acknowledged.

## Supported Versions

This project is pre-1.0; only the latest released version receives security fixes.

## Security model

flux-drift-webhook pins what Git declares against everyone but Flux. It is a guard on top of RBAC,
not an authorization layer: it only ever refuses requests RBAC already allowed.

### What it guarantees

In enforce mode, for as long as the API server can call the webhook, a request that does not come
from the owning Flux reconciler cannot:

- change or remove a field Flux applied (read from Flux's entry in `managedFields` of the stored
  object), or delete a Flux-applied object;
- create an object that the inventory of the Kustomization/HelmRelease named by its labels
  declares;
- switch the protection off on a Flux-applied object: add the bypass annotation or one of the
  opt-out markers Flux or Helm obey, strip or swap the Flux ownership labels, forge, grow or wipe
  Flux's `managedFields` entry;
- hand a Flux-applied object to the garbage collector by naming a new owner in
  `ownerReferences`;
- do any of the above to metadata through the `status` or `finalize` sub-resources.

The identities trusted as "Flux" are the core reconcilers in `--flux-namespace`
(`kustomize-controller`, `helm-controller`, each for the objects of its own kind) and, in
multi-tenant mode, the service account the owning Kustomization/HelmRelease names in
`.spec.serviceAccountName` (or `--default-reconciler-sa`), in the owner's namespace. A set of
control-plane identities (garbage collector, namespace, Job and Pod lifecycle controllers,
`--system-controller-sas`) may create derived objects and delete Flux-applied ones.

### What it does not guarantee

The operator-facing list is ["Known Limits" in the README](README.md#known-limits). In short:

- **Only declared fields are pinned.** A field Git is silent on belongs to whoever writes it.
- **Whoever can act as a reconciler is one.** `impersonate` or `serviceaccounts/token` on a
  reconciler service account is indistinguishable from Flux.
- **Excluded by construction:** `kube-system`, `kube-public`, `kube-node-lease`, the Flux
  namespace and the webhook's own namespace (Flux's own custom resources there included), the
  `admissionregistration.k8s.io` API group, objects without a Flux ownership label, and every
  sub-resource other than metadata changes through `status` and `finalize` (`pods/eviction`,
  `pods/binding` and `certificatesigningrequests/approval` are the ones that matter).
- **Deleting the container deletes the content:** a Namespace or CRD that is not itself in Git
  takes the Flux-applied objects it holds with it.
- **Audit mode blocks nothing.** It logs and counts what enforce mode would refuse.

### Fail-open is the default

The shipped `ValidatingWebhookConfiguration` uses `failurePolicy: Ignore` and a 3-second timeout.
Under `Ignore` the guard is **best-effort**: the API server admits the request unchecked whenever
it cannot obtain an answer — no pod available, pods unreachable from the control plane, a
`caBundle` that does not match the serving certificate, a reply slower than the timeout, a webhook
that is overloaded or out of memory. Whoever can cause one of those conditions can get a request
past the webhook, and a request crafted to be slow to evaluate is one way to try. Work per request
is bounded for that reason, and the `FluxDriftWebhookDown` and `FluxDriftWebhookFailOpen` alerts
exist to make the window visible; neither closes it.

Where the guard must hold, run with `failurePolicy: Fail` (chart: `webhook.failurePolicy=Fail`;
Kustomize: `--failure-policy=Fail` together with the same value in the manifest). The cost is
availability: while the webhook cannot be called, every write to an object carrying a Flux
ownership label is refused — Flux's own reconciliations included — outside the excluded
namespaces. The webhook and Flux themselves stay repairable, because their namespaces and the
`admissionregistration.k8s.io` group are never intercepted; anything else the repair depends on —
cert-manager in its own namespace, for instance — is exempt only if that namespace is added to the
exclusions (`webhook.extraExcludedNamespaces`, `--extra-excluded-namespaces`).
`FluxDriftWebhookFailClosed` reports that state.

### Orphan adoption

When every Kustomization/HelmRelease named by an object's ownership labels is proven absent (the
read answered NotFound; an owner that cannot be read proves nothing), any identity the webhook
recognises as a Flux reconciler may relabel the object to an owner of its own, if RBAC lets it
patch the object. Without this, objects left behind by an owner deleted without pruning, or
renamed, could never be taken over.

The consequence for platform guard-rails: objects that a platform Kustomization applies into a
tenant namespace (NetworkPolicy, ResourceQuota, RoleBinding, …) and that the tenant has RBAC on
are protected by the webhook only while that Kustomization exists. If it is deleted without
pruning, or between the two halves of a rename, the tenant's reconciler service account can adopt
them and then change or delete them as their owner; the platform's replacement Kustomization is
then refused (`denied_wrong_flux_controller`, counted in
`flux_drift_webhook_ownership_conflicts_total`) until an administrator steps in. Absence is read
from the webhook's informer cache, so a Kustomization created a moment ago can read as absent until
the cache has it. Guard-rails that must hold against the tenant should not be writable by the
tenant in RBAC.

### The webhook's own surface

- The admission endpoint is unauthenticated TLS: any workload that can reach the pods on the
  webhook port can submit AdmissionReviews and read the verdicts. The shipped NetworkPolicy leaves
  that port open, because what the API server looks like to a NetworkPolicy depends on the platform
  and the CNI; restrict it with `networkPolicy.webhookFrom` (chart) or an overlay (Kustomize).
  The chart only accepts a `ClusterIP` Service.
- The service account can read Namespaces, Kustomizations and HelmReleases cluster-wide, write
  Events, and create, list, watch and patch its own `ValidatingWebhookConfiguration`, by name, and
  no other.
- `pprof` is off unless `--enable-pprof` is set; it is then served on the metrics port.

## Verifying release artefacts

All release artefacts are built on GitHub-hosted runners from tagged commits and signed with
[cosign](https://github.com/sigstore/cosign) using a keyless GitHub OIDC identity. Each signature
is issued to the release workflow running on the tag of the version it signs:

```
https://github.com/pmialon/flux-drift-webhook/.github/workflows/release.yaml@refs/tags/v<version>
```

Verify against that exact identity rather than a `@refs/tags/v.*` pattern: a pattern also accepts
an older, validly signed artefact re-published under a newer version.

The release workflow runs the checks below itself — on the image and chart digests before it gives
them the `<version>` tags, and again on what it published. The same script verifies a released
version from a clone of the repository:

```sh
hack/release/verify-release.sh <version>
```

It needs `cosign` v3 or later (releases are signed, and verified by the workflow, with cosign v3;
older clients are not tested against its signature format), `crane`,
[`slsa-verifier`](https://github.com/slsa-framework/slsa-verifier), `curl` and `sha256sum`. Name
one or more of `image`, `provenance`, `chart`, `assets`, `tags` after the version to run only those
checks. The commands it runs are the ones below.

> **Status.** The pipeline that pushes by digest, verifies and only then tags is new, and no
> release has gone through it yet: it was rehearsed against a local registry, where nothing is
> signed, so the script has only been shown to *refuse* unsigned artefacts. Its first run against
> real signatures will be the next release. Releases up to 0.4.4 were signed by the previous
> pipeline under the same identity; the script has a branch for their install manifest (image by
> tag alone) that was checked by reading only.

### Container image (cosign)

```sh
IMAGE=ghcr.io/pmialon/flux-drift-webhook
DIGEST=$(crane digest "${IMAGE}:<version>")
cosign verify \
  --certificate-identity "https://github.com/pmialon/flux-drift-webhook/.github/workflows/release.yaml@refs/tags/v<version>" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  "${IMAGE}@${DIGEST}"
```

Deploy the digest that was verified, not the tag. For releases after 0.4.4 the install manifest
attached to the release (`flux-drift-webhook.deployment.yaml`) references the image as
`<version>@sha256:…`; with the Helm chart, set `image.digest`.

### SLSA Build Level 3 provenance

Verify the container image's SLSA provenance attestation with
[`slsa-verifier`](https://github.com/slsa-framework/slsa-verifier):

```sh
slsa-verifier verify-image \
  "${IMAGE}@${DIGEST}" \
  --source-uri github.com/pmialon/flux-drift-webhook \
  --source-tag "v<version>"
```

### Image SBOM

The image index carries one SPDX SBOM per platform, generated by BuildKit at build time. It is part
of the index, so the signature on the digest verified above covers it:

```sh
docker buildx imagetools inspect "${IMAGE}@${DIGEST}" \
  --format '{{ json (index .SBOM "linux/amd64").SPDX }}'
```

The `flux-drift-webhook_<version>_sbom.spdx.json` asset of the GitHub release describes the source
archive, not the image.

### OCI Helm chart (cosign)

```sh
CHART=ghcr.io/pmialon/charts/flux-drift-webhook
CHART_DIGEST=$(crane digest "${CHART}:<version>")
cosign verify \
  --certificate-identity "https://github.com/pmialon/flux-drift-webhook/.github/workflows/release.yaml@refs/tags/v<version>" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  "${CHART}@${CHART_DIGEST}"
```

Then install the digest that was verified:
`helm install flux-drift-webhook "oci://${CHART}@${CHART_DIGEST}" …`.

Having Flux check the signature itself (an `OCIRepository` with `.spec.verify`, referenced by the
`HelmRelease`) is not documented here: whether source-controller accepts the signatures cosign v3
writes was not validated.

### Release checksums bundle (cosign)

Download `flux-drift-webhook_<version>_checksums.txt`, its `.bundle` file, and the artefact(s) from
the GitHub release, then verify the signature before checking SHA-256 sums:

```sh
cosign verify-blob \
  --bundle "flux-drift-webhook_<version>_checksums.txt.bundle" \
  --certificate-identity "https://github.com/pmialon/flux-drift-webhook/.github/workflows/release.yaml@refs/tags/v<version>" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  "flux-drift-webhook_<version>_checksums.txt"

sha256sum --ignore-missing -c "flux-drift-webhook_<version>_checksums.txt"
```

### Rebuilding the image

For releases after 0.4.4, every timestamp in the image comes from the tagged commit, so each
platform image can be rebuilt bit for bit. Check out the tag, start a throw-away registry and a
builder that can reach it, and build with the release script (`crane` and `jq` are needed for the
comparison):

```sh
git checkout v<version>
docker run -d --rm --name rebuild-registry -p 127.0.0.1:5000:5000 registry:2
docker buildx create --name rebuild --driver-opt network=host --use
REBUILT=$(REGISTRY=localhost:5000 hack/release/build-image.sh v<version>)

hack/release/image-platforms.sh "localhost:5000/pmialon/flux-drift-webhook@${REBUILT}"
hack/release/image-platforms.sh "ghcr.io/pmialon/flux-drift-webhook:<version>"
```

Both listings must show the same digest for `linux/amd64` and for `linux/arm64`. The digest of the
multi-arch index is expected to differ: the SBOM and provenance attestations it lists record when
the build ran. This was checked with repeated builds on one machine and one BuildKit version
(v0.35.1); another BuildKit release may produce different layers, and the BuildKit and SBOM scanner
images the build pulls are not pinned.
