#!/usr/bin/env bash
set -euo pipefail

# Render the install manifest attached to the GitHub release, with the image
# pinned as <image>:<version>@<digest>. The manifest is covered by the signed
# checksums, so a user can authenticate it; pinning the digest that was signed
# keeps that guarantee from ending at a registry tag someone could re-point.
# The tag stays in the reference for readability — runtimes ignore it once a
# digest is present.
#
# Writes output/flux-drift-webhook.deployment.yaml (git-ignored).
#
# Usage: render-manifest.sh <version> <image-digest>
#   REGISTRY, GITHUB_REPOSITORY  the released image (default ghcr.io, pmialon/flux-drift-webhook)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=hack/release/lib.sh
source "${SCRIPT_DIR}/lib.sh"

set_version "${1:-}"
digest="${2:-}"
require_digest "the image digest" "${digest}"
require kustomize

# The image name deploy/base references, whoever cuts the release.
base_image="ghcr.io/pmialon/flux-drift-webhook"
expected="${IMAGE}:${VERSION}@${digest}"
out_dir="${ROOT_DIR}/output"
manifest="${out_dir}/flux-drift-webhook.deployment.yaml"

# A throw-away overlay instead of `kustomize edit set image` on deploy/base:
# editing a tracked file leaves the worktree dirty, which GoReleaser refuses.
# It lives under output/ because kustomize only accepts relative resource paths.
mkdir -p "${out_dir}"
overlay="$(mktemp -d "${out_dir}/.render.XXXXXX")"
trap 'rm -rf "${overlay}"' EXIT
cat >"${overlay}/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../../deploy/base
images:
  - name: ${base_image}
    newName: ${IMAGE}
    newTag: "${VERSION}"
    digest: ${digest}
EOF
kustomize build "${overlay}" >"${manifest}"

# Fail on anything but exactly the signed reference: a base that stops naming
# ${base_image}, or a kustomize that drops the tag or the digest, would
# otherwise publish a manifest pointing somewhere else.
rendered="$(sed -n 's/^[[:space:]]*\(- \)\{0,1\}image:[[:space:]]*//p' "${manifest}" | sort -u)"
[[ "${rendered}" == "${expected}" ]] ||
    die "${manifest} references '${rendered}', expected '${expected}'"

log "rendered ${manifest} with ${expected}"
