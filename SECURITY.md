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

## Verifying release artefacts

All release artefacts are built on GitHub-hosted runners from tagged commits and signed with
[cosign](https://github.com/sigstore/cosign) using keyless GitHub OIDC identities scoped strictly to
release tags (`@refs/tags/v.*$`).

### Container image (cosign)

```sh
cosign verify \
  --certificate-identity-regexp "^https://github.com/pmialon/flux-drift-webhook/.github/workflows/release.yaml@refs/tags/v.*$" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  ghcr.io/pmialon/flux-drift-webhook:<version>
```

### SLSA Build Level 3 provenance

Verify the container image's SLSA provenance attestation with
[`slsa-verifier`](https://github.com/slsa-framework/slsa-verifier):

```sh
DIGEST=$(crane digest ghcr.io/pmialon/flux-drift-webhook:<version>)
slsa-verifier verify-image \
  "ghcr.io/pmialon/flux-drift-webhook@${DIGEST}" \
  --source-uri github.com/pmialon/flux-drift-webhook \
  --source-tag "v<version>"
```

### OCI Helm chart (cosign)

```sh
cosign verify \
  --certificate-identity-regexp "^https://github.com/pmialon/flux-drift-webhook/.github/workflows/release.yaml@refs/tags/v.*$" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  ghcr.io/pmialon/charts/flux-drift-webhook:<version>
```

### Release checksums bundle (cosign)

Download `flux-drift-webhook_<version>_checksums.txt`, its `.bundle` file, and the artefact(s) from
the GitHub release, then verify the signature before checking SHA-256 sums:

```sh
cosign verify-blob \
  --bundle "flux-drift-webhook_<version>_checksums.txt.bundle" \
  --certificate-identity-regexp "^https://github.com/pmialon/flux-drift-webhook/.github/workflows/release.yaml@refs/tags/v.*$" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  "flux-drift-webhook_<version>_checksums.txt"

sha256sum --ignore-missing -c "flux-drift-webhook_<version>_checksums.txt"
```
