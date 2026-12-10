#!/usr/bin/env bash
set -euo pipefail

# Verify a release with the commands SECURITY.md documents. The release
# workflow runs this script as its gate (on the digests, before any tag
# exists) and again on what it published; anyone can run it on a released
# version:
#
#   hack/release/verify-release.sh 0.4.4
#
# Every signature must have been issued to the release workflow running on
# the tag of THAT version — not merely on some release tag: otherwise an older,
# validly signed artefact re-published under a newer version would still pass.
#
# Usage: verify-release.sh <version> [check...]
#   image       cosign signature of the container image
#   provenance  SLSA provenance of the container image (slsa-verifier)
#   chart       cosign signature of the Helm chart
#   assets      signed checksums of the GitHub release assets, and the install
#               manifest deploys the verified image
#   tags        the <version> tags resolve to the verified digests
# Without a check, all of them run. A check never skips itself: a missing tool
# is an error.
#
#   IMAGE_DIGEST, CHART_DIGEST   verify these digests rather than the ones the
#                                <version> tags resolve to
#   ASSETS_DIR                   release assets already downloaded (default:
#                                fetch them from the GitHub release)
#   REGISTRY, GITHUB_REPOSITORY  default ghcr.io, pmialon/flux-drift-webhook
#
# Needs cosign v3 or later, crane, slsa-verifier, curl and sha256sum.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/release/lib.sh
source "${SCRIPT_DIR}/lib.sh"

set_version "${1:-}"
shift
checks=("$@")
[[ ${#checks[@]} -gt 0 ]] || checks=(image provenance chart assets tags)

identity="https://github.com/${GITHUB_REPOSITORY}/.github/workflows/release.yaml@refs/tags/${TAG}"
issuer="https://token.actions.githubusercontent.com"
image_digest="${IMAGE_DIGEST:-}"
chart_digest="${CHART_DIGEST:-}"

work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

resolve_image() {
    if [[ -z "${image_digest}" ]]; then
        require crane
        image_digest="$(crane digest "${IMAGE}:${VERSION}")"
    fi
    require_digest "the image digest" "${image_digest}"
}

resolve_chart() {
    if [[ -z "${chart_digest}" ]]; then
        require crane
        chart_digest="$(crane digest "${CHART}:${VERSION}")"
    fi
    require_digest "the chart digest" "${chart_digest}"
}

verify_signature() {
    require cosign
    cosign verify \
        --certificate-identity "${identity}" \
        --certificate-oidc-issuer "${issuer}" \
        "$1" >/dev/null
}

check_image() {
    resolve_image
    verify_signature "${IMAGE}@${image_digest}"
    log "image signature verified: ${IMAGE}@${image_digest}"
}

check_provenance() {
    resolve_image
    require slsa-verifier
    slsa-verifier verify-image "${IMAGE}@${image_digest}" \
        --source-uri "github.com/${GITHUB_REPOSITORY}" \
        --source-tag "${TAG}" >&2
    log "image provenance verified: built from github.com/${GITHUB_REPOSITORY} at ${TAG}"
}

check_chart() {
    resolve_chart
    verify_signature "${CHART}@${chart_digest}"
    log "chart signature verified: ${CHART}@${chart_digest}"
}

download() {
    require curl
    curl -fsSL --retry 3 -o "$2/$1" \
        "https://github.com/${GITHUB_REPOSITORY}/releases/download/${TAG}/$1"
}

check_assets() {
    local dir="${ASSETS_DIR:-}"
    local checksums="flux-drift-webhook_${VERSION}_checksums.txt"
    local manifest="flux-drift-webhook.deployment.yaml"
    local name reference pinned
    resolve_image
    require cosign sha256sum

    if [[ -z "${dir}" ]]; then
        dir="${work}/assets"
        mkdir -p "${dir}"
        download "${checksums}" "${dir}"
        download "${checksums}.bundle" "${dir}"
    fi
    cosign verify-blob \
        --bundle "${dir}/${checksums}.bundle" \
        --certificate-identity "${identity}" \
        --certificate-oidc-issuer "${issuer}" \
        "${dir}/${checksums}" >&2

    # The names come from the checksums file, so they are only used once its
    # signature has been verified.
    if [[ -z "${ASSETS_DIR:-}" ]]; then
        while read -r _ name; do
            [[ "${name}" =~ ^[A-Za-z0-9._-]+$ ]] || die "unexpected asset name '${name}' in ${checksums}"
            download "${name}" "${dir}"
        done <"${dir}/${checksums}"
    fi
    # Strict: every asset the checksums list must be there and match.
    (cd "${dir}" && sha256sum -c "${checksums}") >&2
    grep -q "  ${manifest}\$" "${dir}/${checksums}" || die "${checksums} does not cover ${manifest}"

    reference="$(sed -n 's/^[[:space:]]*\(- \)\{0,1\}image:[[:space:]]*//p' "${dir}/${manifest}" | sort -u)"
    case "${reference}" in
    "${IMAGE}:${VERSION}@"*)
        pinned="${reference##*@}"
        ;;
    "${IMAGE}:${VERSION}")
        # Releases up to 0.4.4 reference the tag alone.
        require crane
        pinned="$(crane digest "${reference}")"
        ;;
    *)
        die "${manifest} deploys '${reference}', which is not ${IMAGE}:${VERSION}"
        ;;
    esac
    [[ "${pinned}" == "${image_digest}" ]] ||
        die "${manifest} deploys ${pinned}, the verified image is ${image_digest}"
    log "release assets verified: signed checksums match, ${manifest} deploys ${image_digest}"
}

check_tags() {
    local repository expected current
    resolve_image
    resolve_chart
    require crane
    for repository in "${IMAGE}" "${CHART}"; do
        expected="${image_digest}"
        [[ "${repository}" == "${IMAGE}" ]] || expected="${chart_digest}"
        current="$(crane digest "${repository}:${VERSION}")"
        [[ "${current}" == "${expected}" ]] ||
            die "${repository}:${VERSION} resolves to ${current}, expected ${expected}"
    done
    log "tags verified: ${IMAGE}:${VERSION} and ${CHART}:${VERSION} resolve to the verified digests"
}

for check in "${checks[@]}"; do
    case "${check}" in
    image | provenance | chart | assets | tags) ;;
    *) die "unknown check '${check}' (expected image, provenance, chart, assets or tags)" ;;
    esac
done

log "verifying ${TAG} against ${identity}"
for check in "${checks[@]}"; do
    "check_${check}"
done
log "${TAG}: ${checks[*]} verified"
