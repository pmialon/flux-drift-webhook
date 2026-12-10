#!/usr/bin/env bash
set -euo pipefail

# Build the multi-arch image and push it BY DIGEST ONLY. No tag is created, so
# nothing can be pulled by name until promote.sh runs: a release that fails
# after this step leaves an untagged digest behind, never a half-attested
# version.
#
# Prints the digest of the image index on stdout.
#
# Usage: build-image.sh <version> [extra `docker buildx build` arguments]
#   REGISTRY, GITHUB_REPOSITORY  where to push (default ghcr.io, pmialon/flux-drift-webhook)
#   PLATFORMS                    default linux/amd64,linux/arm64
#   COMMIT, SOURCE_DATE_EPOCH    default: the checked-out commit and its date

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=hack/release/lib.sh
source "${SCRIPT_DIR}/lib.sh"

set_version "${1:-}"
shift
require docker git jq

PLATFORMS="${PLATFORMS:-linux/amd64,linux/arm64}"
COMMIT="${COMMIT:-$(git -C "${ROOT_DIR}" rev-parse HEAD)}"

# Reproducibility: every timestamp in the image comes from the commit, not from
# the clock. BuildKit reads SOURCE_DATE_EPOCH for the image config, and
# rewrite-timestamp clamps the file times inside the layers to it — without
# both, the COPY of the binary carries its build time and each rebuild of the
# same commit gets a new digest.
SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH:-$(git -C "${ROOT_DIR}" log -1 --format=%ct "${COMMIT}")}"
export SOURCE_DATE_EPOCH
created="$(date -u -d "@${SOURCE_DATE_EPOCH}" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null ||
    date -u -r "${SOURCE_DATE_EPOCH}" +%Y-%m-%dT%H:%M:%SZ)"
description="$(awk -F': ' '/^description:/ {print $2}' "${ROOT_DIR}/charts/flux-drift-webhook/Chart.yaml")"

# Unsigned BuildKit attestations, stored in the index and therefore covered by
# the signature on its digest. They record the build time, which is why the
# index digest changes between two builds of one commit while the platform
# manifests do not (image-platforms.sh prints those).
provenance="type=provenance,mode=max"
if [[ -n "${GITHUB_RUN_ID:-}" ]]; then
    provenance+=",builder-id=${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}/actions/runs/${GITHUB_RUN_ID}/attempts/${GITHUB_RUN_ATTEMPT}"
fi

metadata="$(mktemp)"
trap 'rm -f "${metadata}"' EXIT

log "building ${IMAGE} ${TAG} (${COMMIT}) for ${PLATFORMS}, SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH}"
docker buildx build \
    --file "${ROOT_DIR}/Dockerfile" \
    --platform "${PLATFORMS}" \
    --build-arg "VERSION=${TAG}" \
    --build-arg "COMMIT=${COMMIT}" \
    --label "org.opencontainers.image.title=flux-drift-webhook" \
    --label "org.opencontainers.image.description=${description}" \
    --label "org.opencontainers.image.licenses=Apache-2.0" \
    --label "org.opencontainers.image.source=https://github.com/${GITHUB_REPOSITORY}" \
    --label "org.opencontainers.image.url=https://github.com/${GITHUB_REPOSITORY}" \
    --label "org.opencontainers.image.version=${VERSION}" \
    --label "org.opencontainers.image.revision=${COMMIT}" \
    --label "org.opencontainers.image.created=${created}" \
    --attest "${provenance}" \
    --attest "type=sbom" \
    --output "type=image,name=${IMAGE},push-by-digest=true,name-canonical=true,push=true,rewrite-timestamp=true" \
    --metadata-file "${metadata}" \
    --progress plain \
    "$@" \
    "${ROOT_DIR}" >&2

digest="$(jq -r '."containerimage.digest" // empty' "${metadata}")"
require_digest "the digest reported by buildx" "${digest}"
log "pushed ${IMAGE}@${digest}"
printf '%s\n' "${digest}"
