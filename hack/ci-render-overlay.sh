#!/usr/bin/env bash
set -euo pipefail

# Prints the manifests of a deploy overlay, optionally with the webhook image
# replaced. The overlays pin the published image so that a deploy is
# reproducible; deploying an image built locally therefore needs an override.
# `kustomize edit set image` rewrites kustomization.yaml, so it runs on a
# throw-away copy of deploy/ and the working tree is never touched.
#
# usage: hack/ci-render-overlay.sh <dev|prod> [image]

# Name of the image in deploy/base, the one the overlays' `images:` entry matches.
IMAGE_NAME="ghcr.io/pmialon/flux-drift-webhook"

if [[ $# -lt 1 || $# -gt 2 ]]; then
    echo "usage: $0 <dev|prod> [image]" >&2
    exit 2
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
overlay="deploy/overlays/$1"
image="${2:-}"

if [[ ! -f "${repo_root}/${overlay}/kustomization.yaml" ]]; then
    echo "ERROR: no overlay at ${overlay}" >&2
    exit 2
fi

if [[ -z "${image}" ]]; then
    exec kustomize build "${repo_root}/${overlay}"
fi

# kustomize replaces only the parts it is given: a reference without tag or
# digest would keep the tag the overlay pins. Make the implied :latest explicit.
case "${image##*/}" in
    *:* | *@*) ;;
    *) image="${image}:latest" ;;
esac

work_dir="$(mktemp -d)"
trap 'rm -rf "${work_dir}"' EXIT
cp -R "${repo_root}/deploy" "${work_dir}/deploy"

(cd "${work_dir}/${overlay}" && kustomize edit set image "${IMAGE_NAME}=${image}")
rendered="$(kustomize build "${work_dir}/${overlay}")"

# Fail rather than print manifests that still carry the pinned image: that is
# what happens, silently, once IMAGE_NAME no longer matches the base.
if ! grep -qF -- "image: ${image}" <<<"${rendered}"; then
    echo "ERROR: ${overlay} does not render image ${image}; is ${IMAGE_NAME} still the image name in deploy/base?" >&2
    exit 1
fi

printf '%s\n' "${rendered}"
