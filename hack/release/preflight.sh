#!/usr/bin/env bash
set -euo pipefail

# Assert that the tree is ready to be released as <tag>: the chart and both
# overlays must already carry the version. Run it before pushing a tag; the
# release workflow runs it before it builds anything.
#
# The chart is packaged with the version of the tag, so a stale Chart.yaml
# would go unnoticed in the published chart — but an install straight from a
# clone, and `make deploy-*` through the overlays, would silently pull the
# previous image.
#
# Usage: preflight.sh <tag>

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=hack/release/lib.sh
source "${SCRIPT_DIR}/lib.sh"

set_version "${1:-}"

chart="${ROOT_DIR}/charts/flux-drift-webhook/Chart.yaml"
chart_version="$(awk '/^version:/ {print $2}' "${chart}")"
chart_app_version="$(awk '/^appVersion:/ {gsub(/"/, "", $2); print $2}' "${chart}")"
[[ "${chart_version}" == "${VERSION}" ]] ||
    die "Chart.yaml version=${chart_version} does not match ${TAG}: bump version and appVersion before tagging"
[[ "${chart_app_version}" == "${VERSION}" ]] ||
    die "Chart.yaml appVersion=${chart_app_version} does not match ${TAG}: bump version and appVersion before tagging"

for overlay in deploy/overlays/dev deploy/overlays/prod; do
    pinned="$(awk '/newTag:/ {gsub(/"/, "", $2); print $2}' "${ROOT_DIR}/${overlay}/kustomization.yaml")"
    [[ -z "${pinned}" || "${pinned}" == "${VERSION}" ]] ||
        die "${overlay} pins image tag ${pinned}, expected ${VERSION}"
done

log "${TAG}: Chart.yaml and the overlays carry ${VERSION}"
