#!/usr/bin/env bash
set -euo pipefail

# Installs pinned, checksum-verified builds of the command-line tools the CI
# gates run, so that no gate depends on what the runner image ships: a missing
# tool must not turn a job into a no-op, and a version the image moved to must
# not change what a job accepts. The pins live here, in one place.
#
# usage: hack/ci-install-tools.sh <bin-dir> <tool>...
#        tools: kubeconform kustomize shellcheck
#
# In a GitHub Actions job, <bin-dir> is also put first on the PATH of the steps
# that follow, ahead of whatever the runner image ships.
#
# Only linux/amd64 builds are pinned (the CI runners). To bump a tool, change
# its version and the sha256 of its release archive.

KUBECONFORM_VERSION="v0.8.0"
KUBECONFORM_SHA256="9bc2bffbf71f261128533edaf912153948b7ff238f9a531ae6d34466ec287883"
KUSTOMIZE_VERSION="v5.8.3"
KUSTOMIZE_SHA256="cb9e31198d3f63b44848bd0afc4c8efc56e6cfef9c93a4a39a211940e6decd61"
SHELLCHECK_VERSION="v0.11.0"
SHELLCHECK_SHA256="8c3be12b05d5c177a04c29e3c78ce89ac86f1595681cab149b65b97c4e227198"

if [[ $# -lt 2 ]]; then
    echo "usage: $0 <bin-dir> <tool>..." >&2
    exit 2
fi

platform="$(uname -s)/$(uname -m)"
if [[ "${platform}" != "Linux/x86_64" ]]; then
    echo "ERROR: only linux/amd64 builds are pinned here (this host is ${platform}); install the tools with your package manager" >&2
    exit 1
fi

bin_dir="$1"
shift
mkdir -p "${bin_dir}"

work_dir="$(mktemp -d)"
trap 'rm -rf "${work_dir}"' EXIT

for tool in "$@"; do
    # url: the release archive; member: path of the executable inside it.
    case "${tool}" in
        kubeconform)
            version="${KUBECONFORM_VERSION}"
            sha256="${KUBECONFORM_SHA256}"
            url="https://github.com/yannh/kubeconform/releases/download/${version}/kubeconform-linux-amd64.tar.gz"
            member="kubeconform"
            ;;
        kustomize)
            version="${KUSTOMIZE_VERSION}"
            sha256="${KUSTOMIZE_SHA256}"
            url="https://github.com/kubernetes-sigs/kustomize/releases/download/kustomize%2F${version}/kustomize_${version}_linux_amd64.tar.gz"
            member="kustomize"
            ;;
        shellcheck)
            version="${SHELLCHECK_VERSION}"
            sha256="${SHELLCHECK_SHA256}"
            url="https://github.com/koalaman/shellcheck/releases/download/${version}/shellcheck-${version}.linux.x86_64.tar.xz"
            member="shellcheck-${version}/shellcheck"
            ;;
        *)
            echo "ERROR: no pin for '${tool}' (known: kubeconform kustomize shellcheck)" >&2
            exit 2
            ;;
    esac

    archive="${work_dir}/${tool}.archive"
    curl -sSLf --retry 3 -o "${archive}" "${url}"
    if ! echo "${sha256}  ${archive}" | sha256sum -c - >/dev/null 2>&1; then
        echo "ERROR: sha256 mismatch for ${tool} ${version} (${url})" >&2
        exit 1
    fi
    tar -xf "${archive}" -C "${work_dir}" "${member}"
    install -m 0755 "${work_dir}/${member}" "${bin_dir}/${tool}"
    echo "installed ${tool} ${version} in ${bin_dir}"
done

if [[ -n "${GITHUB_PATH:-}" ]]; then
    (cd "${bin_dir}" && pwd) >> "${GITHUB_PATH}"
fi
