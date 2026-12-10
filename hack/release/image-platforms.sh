#!/usr/bin/env bash
set -euo pipefail

# Print "<os>/<arch> <digest>" for every platform image of a multi-arch index.
#
# These are the digests to compare when rebuilding a release: built from the
# same commit with build-image.sh, each platform image is identical bit for
# bit. The digest of the index is not — its SBOM and provenance attestations
# record when the build ran.
#
# Usage: image-platforms.sh <image reference>

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/release/lib.sh
source "${SCRIPT_DIR}/lib.sh"

reference="${1:-}"
[[ -n "${reference}" ]] || die "usage: image-platforms.sh <image reference>"
require crane jq

crane manifest "${reference}" |
    jq -er '[.manifests[]? | select(.platform.os != "unknown")
        | "\(.platform.os)/\(.platform.architecture) \(.digest)"] | sort | .[]' ||
    die "${reference} is not a multi-arch image index"
