#!/usr/bin/env bash

# Shared helpers for the release scripts. Sourced, never executed.
#
# .github/workflows/release.yaml and release-dry-run.yaml run the same scripts:
# only REGISTRY differs (ghcr.io against a loopback registry), so whatever the
# dry-run exercises on a pull request is what a tag will execute.

# Upstream coordinates. A fork releases under its own owner without editing
# anything: GitHub Actions sets GITHUB_REPOSITORY.
: "${GITHUB_REPOSITORY:=pmialon/flux-drift-webhook}"
: "${REGISTRY:=ghcr.io}"

# Registry paths are lower-case only, repository owners are not.
_owner="$(printf '%s' "${GITHUB_REPOSITORY%%/*}" | tr '[:upper:]' '[:lower:]')"
# shellcheck disable=SC2034  # read by the scripts that source this file
IMAGE="${REGISTRY}/${_owner}/flux-drift-webhook"
# shellcheck disable=SC2034
CHART="${REGISTRY}/${_owner}/charts/flux-drift-webhook"
unset _owner

# Everything a script says goes to stderr: stdout carries only the value a
# caller captures (a digest).
log() {
    printf '==> %s\n' "$*" >&2
}

die() {
    printf 'ERROR: %s\n' "$*" >&2
    exit 1
}

require() {
    local cmd
    for cmd in "$@"; do
        command -v "${cmd}" >/dev/null 2>&1 || die "${cmd} is required but was not found in PATH"
    done
}

# set_version <vX.Y.Z|X.Y.Z> sets VERSION (image and chart tag, no "v") and TAG
# (git tag). Anything that is not SemVer stops here: the workflow triggers on
# "v*", which also matches "vnext".
set_version() {
    local raw="${1:-}"
    VERSION="${raw#v}"
    if [[ ! "${VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
        die "'${raw}' is not a release version (expected vX.Y.Z or vX.Y.Z-<prerelease>)"
    fi
    # shellcheck disable=SC2034
    TAG="v${VERSION}"
}

# Stable means no prerelease suffix: only stable versions move "latest".
is_stable() {
    [[ "$1" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
}

require_digest() {
    local name="$1" value="${2:-}"
    [[ "${value}" =~ ^sha256:[0-9a-f]{64}$ ]] || die "${name} must be a sha256 digest, got '${value}'"
}
