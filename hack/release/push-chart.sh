#!/usr/bin/env bash
set -euo pipefail

# Package the Helm chart and push it BY DIGEST ONLY, for the same reason as the
# image: the X.Y.Z tag that `helm install --version` and Flux resolve must not
# exist before the chart is signed and verified.
#
# `helm push` can only push a tagged reference, so the chart first goes to a
# loopback staging registry (crane's in-memory one) and is copied from there by
# digest. Credentials for the destination come from the Docker config: helm
# never talks to it, so there is no `helm registry login` and no token on a
# command line.
#
# Prints the digest of the chart on stdout.
#
# Usage: push-chart.sh <version>
#   REGISTRY, GITHUB_REPOSITORY  where to push (default ghcr.io, pmialon/flux-drift-webhook)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=hack/release/lib.sh
source "${SCRIPT_DIR}/lib.sh"

set_version "${1:-}"
require crane helm jq sha256sum

work="$(mktemp -d)"
staging_pid=""
cleanup() {
    if [[ -n "${staging_pid}" ]]; then
        kill "${staging_pid}" 2>/dev/null || true
    fi
    rm -rf "${work}"
}
trap cleanup EXIT

log "packaging chart ${VERSION}"
helm package --version "${VERSION}" --app-version "${VERSION}" --destination "${work}" \
    "${ROOT_DIR}/charts/flux-drift-webhook" >&2
package="${work}/flux-drift-webhook-${VERSION}.tgz"
[[ -f "${package}" ]] || die "helm package did not produce ${package}"

# Port 0: the kernel picks a free port, so the registry the chart is staged in
# is necessarily the process started here, never something already listening.
crane registry serve --address 127.0.0.1:0 >"${work}/staging.log" 2>&1 &
staging_pid=$!
port=""
for _ in $(seq 1 100); do
    port="$(sed -n 's/.*serving on port \([0-9][0-9]*\).*/\1/p' "${work}/staging.log" | head -n 1)"
    [[ -n "${port}" ]] && break
    kill -0 "${staging_pid}" 2>/dev/null || break
    sleep 0.1
done
[[ -n "${port}" ]] || die "the staging registry did not start: $(cat "${work}/staging.log")"
staging="127.0.0.1:${port}/staging/flux-drift-webhook"

helm push --plain-http "${package}" "oci://${staging%/*}" >&2
digest="$(crane digest "${staging}:${VERSION}")"
require_digest "the digest of the staged chart" "${digest}"

log "copying the chart to ${CHART}@${digest}"
crane copy "${staging}@${digest}" "${CHART}@${digest}" >&2

# What was pushed must be the package built above, whatever happened in
# between: the chart layer is addressed by the sha256 of the .tgz.
pushed_layer="$(crane manifest "${CHART}@${digest}" | jq -r '.layers[0].digest')"
local_layer="sha256:$(sha256sum "${package}" | awk '{print $1}')"
[[ "${pushed_layer}" == "${local_layer}" ]] ||
    die "${CHART}@${digest} carries ${pushed_layer}, the packaged chart is ${local_layer}"

log "pushed ${CHART}@${digest}"
printf '%s\n' "${digest}"
