#!/usr/bin/env bash
set -euo pipefail

# Write the footer of the GitHub release notes: what was published, by digest,
# and how to verify it. GoReleaser appends it with --release-footer.
#
# It is generated here rather than templated in .goreleaser.yaml because
# GoReleaser does not render release.footer in --snapshot mode: a mistake in
# the template would only show on a real tag, whereas the dry-run executes this
# script and keeps its output for review.
#
# Writes output/release-footer.md (git-ignored).
#
# Usage: release-notes.sh <version>
#   IMAGE_DIGEST, CHART_DIGEST   the digests that were signed and verified
#   REGISTRY, GITHUB_REPOSITORY  default ghcr.io, pmialon/flux-drift-webhook

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=hack/release/lib.sh
source "${SCRIPT_DIR}/lib.sh"

set_version "${1:-}"
require_digest IMAGE_DIGEST "${IMAGE_DIGEST:-}"
require_digest CHART_DIGEST "${CHART_DIGEST:-}"

footer="${ROOT_DIR}/output/release-footer.md"
mkdir -p "${ROOT_DIR}/output"
cat >"${footer}" <<EOF
## Container image

- \`${IMAGE}:${VERSION}@${IMAGE_DIGEST}\`

Supported architectures: \`linux/amd64\`, \`linux/arm64\`.

## Helm chart

- \`oci://${CHART}\` version \`${VERSION}\` (\`${CHART_DIGEST}\`)

## Verification

The image and the chart are signed with cosign (keyless, GitHub OIDC); the image carries an SBOM and
SLSA Build Level 3 provenance. The release workflow verified both digests above, and the signed
checksums of the assets below, before it created the \`${VERSION}\` tags. To repeat that verification
from a clone of the repository (cosign v3 or later, crane, slsa-verifier):

\`\`\`
hack/release/verify-release.sh ${VERSION}
\`\`\`

Or, for the image alone:

\`\`\`
cosign verify \\
  --certificate-identity "https://github.com/${GITHUB_REPOSITORY}/.github/workflows/release.yaml@refs/tags/${TAG}" \\
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \\
  ${IMAGE}@${IMAGE_DIGEST}
\`\`\`
EOF

log "wrote ${footer}"
