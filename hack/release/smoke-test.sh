#!/usr/bin/env bash
set -euo pipefail

# Pull the image that was just pushed, by digest, and run it once. It must
# start and report the tag and the commit it was built from: that is the last
# thing checked before the digest is signed. Only the platform of the host
# runs; the Dockerfile asserts the architecture of the other one at build time.
#
# Usage: smoke-test.sh <version> <image-digest>
#   REGISTRY, GITHUB_REPOSITORY  the pushed image (default ghcr.io, pmialon/flux-drift-webhook)
#   COMMIT                       default: the checked-out commit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=hack/release/lib.sh
source "${SCRIPT_DIR}/lib.sh"

set_version "${1:-}"
digest="${2:-}"
require_digest "the image digest" "${digest}"
require docker git

expected="flux-drift-webhook ${TAG} (${COMMIT:-$(git -C "${ROOT_DIR}" rev-parse HEAD)})"
actual="$(docker run --rm "${IMAGE}@${digest}" --version)"
[[ "${actual}" == "${expected}" ]] ||
    die "${IMAGE}@${digest} reports '${actual}', expected '${expected}'"
log "${IMAGE}@${digest} runs and reports '${actual}'"
