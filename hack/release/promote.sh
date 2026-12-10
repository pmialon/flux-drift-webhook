#!/usr/bin/env bash
set -euo pipefail

# Give the signed and verified digests their public names. This is the only
# script that creates a tag, and it never moves a version tag: a published
# X.Y.Z is immutable — consumers pull it with IfNotPresent and pin it in Git,
# so re-pointing it would silently change what runs.
#
# Usage: promote.sh <command> <version>
#   unpublished  fail if <version> is already tagged. Run before building: a
#                rebuild has a different digest and could never be promoted.
#   check        fail if <version> is tagged with something else than
#                IMAGE_DIGEST / CHART_DIGEST. Run before drafting the release.
#   apply        tag IMAGE_DIGEST and CHART_DIGEST as <version>; a stable
#                version that is the highest one published also gets "latest".
#                Running it again with the same digests changes nothing.
#
#   REGISTRY, GITHUB_REPOSITORY  the registry paths (default ghcr.io, pmialon/flux-drift-webhook)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/release/lib.sh
source "${SCRIPT_DIR}/lib.sh"

action="${1:-}"
set_version "${2:-}"
require crane

recover="A published tag is never moved. If an earlier attempt of the release workflow stopped
half-way through its 'publish' job, use \"Re-run failed jobs\" on it: that promotes the digests
the attempt verified. If a full re-run has replaced that attempt since, finish by hand with the
two digests listed in the notes of the draft release:
  IMAGE_DIGEST=sha256:... CHART_DIGEST=sha256:... hack/release/promote.sh apply ${VERSION}
  gh release edit v${VERSION} --draft=false
  hack/release/verify-release.sh ${VERSION}
Otherwise release a new patch version."

# tag_digest <repository> prints the digest <version> points at, nothing when
# it cannot be read. "Absent" and "unreadable" are deliberately not told apart
# here: `unpublished` and `check` only exist to stop early, and `apply` creates
# the tag with --no-clobber, which makes that distinction itself.
tag_digest() {
    crane digest "$1:${VERSION}" 2>/dev/null || true
}

# assert_free <repository> [digest] fails if <version> exists and is not <digest>.
assert_free() {
    local repository="$1" digest="${2:-}" current
    current="$(tag_digest "${repository}")"
    if [[ -n "${current}" && "${current}" != "${digest}" ]]; then
        die "${repository}:${VERSION} is already published as ${current}${digest:+; this run built ${digest}}.
${recover}"
    fi
}

# promote <repository> <digest> adds the <version> tag unless it already exists.
promote() {
    local repository="$1" digest="$2"
    if [[ "$(tag_digest "${repository}")" == "${digest}" ]]; then
        log "${repository}:${VERSION} already points at ${digest}"
        return 0
    fi
    assert_free "${repository}" "${digest}"
    # The tag looked absent, but a failed read looks the same. --no-clobber
    # looks it up again and refuses to write when it exists; it takes 404 and
    # 403 for absent and stops on any other failure.
    crane copy --no-clobber "${repository}@${digest}" "${repository}:${VERSION}" >&2 ||
        die "could not tag ${repository}:${VERSION}; nothing was overwritten.
${recover}"
    [[ "$(tag_digest "${repository}")" == "${digest}" ]] ||
        die "${repository}:${VERSION} does not resolve to ${digest} after tagging"
    log "tagged ${repository}:${VERSION} -> ${digest}"
}

case "${action}" in
unpublished)
    assert_free "${IMAGE}"
    assert_free "${CHART}"
    log "${VERSION} is not published yet"
    ;;
check)
    require_digest IMAGE_DIGEST "${IMAGE_DIGEST:-}"
    require_digest CHART_DIGEST "${CHART_DIGEST:-}"
    assert_free "${IMAGE}" "${IMAGE_DIGEST}"
    assert_free "${CHART}" "${CHART_DIGEST}"
    log "${VERSION} can be promoted"
    ;;
apply)
    require_digest IMAGE_DIGEST "${IMAGE_DIGEST:-}"
    require_digest CHART_DIGEST "${CHART_DIGEST:-}"
    promote "${IMAGE}" "${IMAGE_DIGEST}"
    promote "${CHART}" "${CHART_DIGEST}"

    # "latest" is the one tag that moves, and only forward: re-running the
    # publish job of an older release, or patching an older minor, must not
    # take it back. The version tag exists by now, so the listing cannot come
    # back empty.
    if is_stable "${VERSION}"; then
        highest="$(crane ls "${IMAGE}" | grep -E '^[0-9]+\.[0-9]+\.[0-9]+$' |
            sort -t. -k1,1n -k2,2n -k3,3n | tail -n 1)" || die "could not list the tags of ${IMAGE}"
        if [[ "${highest}" == "${VERSION}" ]]; then
            crane tag "${IMAGE}@${IMAGE_DIGEST}" latest >&2
            log "tagged ${IMAGE}:latest -> ${IMAGE_DIGEST}"
        else
            log "${IMAGE}:latest left alone: the highest stable version is ${highest}, not ${VERSION}"
        fi
    else
        log "${VERSION} is a prerelease: ${IMAGE}:latest left alone"
    fi
    ;;
*)
    die "usage: promote.sh <unpublished|check|apply> <version>"
    ;;
esac
