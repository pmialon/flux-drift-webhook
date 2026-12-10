#!/usr/bin/env bash
set -euo pipefail

# Install the release tools that neither the runner image nor a pinned action
# provides. Every download is checksum-pinned, and release.yaml and
# release-dry-run.yaml both install from here, so a pull request that bumps a
# pin is rehearsed with it before a tag uses it.
#
# cosign and syft are not here: they come with their SHA-pinned actions, which
# Dependabot bumps. Dependabot does not see the pins below — bump the version
# and the sha256 together, from:
#   crane          checksums.txt of the go-containerregistry release
#   goreleaser     checksums.txt of the goreleaser release
#   slsa-verifier  SHA256SUM.md at the root of slsa-framework/slsa-verifier
#
# Usage: install-tools.sh <crane|goreleaser|slsa-verifier>...
#   RELEASE_TOOLS_DIR  install directory (default ~/.local/bin); appended to
#                      GITHUB_PATH when running in GitHub Actions

CRANE_VERSION="v0.22.1"
CRANE_SHA256="0ab7a1d6932a213aed964ce97666c3077fe691c8606413674a8b3e0b9ec4cda0" # go-containerregistry_Linux_x86_64.tar.gz
GORELEASER_VERSION="v2.20.3"
GORELEASER_SHA256="a36d5d7d07a5e538e052cef2a9f93f1cd4af493cf5a3712b9177c1ebe360f0e7" # goreleaser_Linux_x86_64.tar.gz
SLSA_VERIFIER_VERSION="v2.7.1"
SLSA_VERIFIER_SHA256="946dbec729094195e88ef78e1734324a27869f03e2c6bd2f61cbc06bd5350339" # slsa-verifier-linux-amd64

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/release/lib.sh
source "${SCRIPT_DIR}/lib.sh"

[[ $# -gt 0 ]] || die "usage: install-tools.sh <crane|goreleaser|slsa-verifier>..."
[[ "$(uname -s)/$(uname -m)" == "Linux/x86_64" ]] ||
    die "the pinned checksums are for linux/amd64 only; install the tools from their upstream releases"
require curl sha256sum tar install

bin_dir="${RELEASE_TOOLS_DIR:-${HOME}/.local/bin}"
mkdir -p "${bin_dir}"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

# fetch <url> <sha256> <file> downloads a file and fails unless it matches the pin.
fetch() {
    curl -fsSL --retry 3 -o "${work}/$3" "$1"
    echo "$2  ${work}/$3" | sha256sum -c - >&2
}

for tool in "$@"; do
    case "${tool}" in
    crane)
        fetch "https://github.com/google/go-containerregistry/releases/download/${CRANE_VERSION}/go-containerregistry_Linux_x86_64.tar.gz" \
            "${CRANE_SHA256}" crane.tar.gz
        tar -xzf "${work}/crane.tar.gz" -C "${work}" crane
        ;;
    goreleaser)
        fetch "https://github.com/goreleaser/goreleaser/releases/download/${GORELEASER_VERSION}/goreleaser_Linux_x86_64.tar.gz" \
            "${GORELEASER_SHA256}" goreleaser.tar.gz
        tar -xzf "${work}/goreleaser.tar.gz" -C "${work}" goreleaser
        ;;
    slsa-verifier)
        fetch "https://github.com/slsa-framework/slsa-verifier/releases/download/${SLSA_VERIFIER_VERSION}/slsa-verifier-linux-amd64" \
            "${SLSA_VERIFIER_SHA256}" slsa-verifier
        ;;
    *)
        die "unknown tool '${tool}' (expected crane, goreleaser or slsa-verifier)"
        ;;
    esac
    install -m 0755 "${work}/${tool}" "${bin_dir}/${tool}"
    log "installed ${tool} in ${bin_dir}"
done

if [[ -n "${GITHUB_PATH:-}" ]]; then
    echo "${bin_dir}" >>"${GITHUB_PATH}"
fi
