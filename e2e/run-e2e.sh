#!/usr/bin/env bash
# End-to-end tests for flux-drift-webhook on a throw-away kind cluster.
#
# Builds the image, creates the cluster, installs cert-manager, the Prometheus
# Operator CRDs and Flux, then runs the three suites in turn: test-webhook.sh
# against the dev overlay (audit), test-enforce.sh against the prod overlay
# (enforce) and test-helm.sh against the Helm chart.
#
# The cluster gets its own kubeconfig. The caller's is left untouched: a run
# cannot switch their current context, and nothing here can land on the cluster
# that context points at.
#
# Usage: ./e2e/run-e2e.sh (or `make test-e2e`)
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
# shellcheck source-path=SCRIPTDIR source=lib.sh
source "${SCRIPT_DIR}/lib.sh"

KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-flux-drift-webhook-e2e}"
# Optional node image override (e.g. a kindest/node for the 1.30 floor). Unset
# uses kind's default, which is itself pinned per kind release.
KIND_NODE_IMAGE="${KIND_NODE_IMAGE:-}"
export WEBHOOK_IMAGE="${WEBHOOK_IMAGE:-flux-drift-webhook:e2e}"
export TIMEOUT="${TIMEOUT:-120s}"
# Third-party manifests, vendored under e2e/ and committed so this script runs
# offline straight after a clone. Bump them with `make e2e-vendor`.
CERT_MANAGER_MANIFEST="${CERT_MANAGER_MANIFEST:-${SCRIPT_DIR}/cert-manager.yaml}"
# deploy/base ships a PodMonitor and a PrometheusRule, so both Prometheus
# Operator CRDs must exist or the whole overlay fails to apply.
PODMONITOR_CRD="${PODMONITOR_CRD:-${SCRIPT_DIR}/podmonitor-crd.yaml}"
PROMETHEUSRULE_CRD="${PROMETHEUSRULE_CRD:-${SCRIPT_DIR}/prometheusrule-crd.yaml}"
# Real Flux, so the owner-inventory paths run against genuine Kustomization and
# HelmRelease CRDs instead of a cluster where they do not exist — without it the
# CREATE checks can only ever fail closed on an unreadable owner.
FLUX_INSTALL="${FLUX_INSTALL:-${SCRIPT_DIR}/flux-install.yaml}"
# Under output/, which .gitignore already covers.
ARTIFACTS_DIR="${ROOT_DIR}/output/e2e-artifacts"
# absent, then partial while kind is creating it, then ready.
CLUSTER_STATE="absent"

# collect_diagnostics saves what explains a failed run and prints the part that
# is most often the answer. The cluster is deleted right after, so whatever is
# not saved here cannot be looked up later.
collect_diagnostics() {
    # Bounded: this runs from the EXIT trap, possibly against an API server
    # that is the very thing that broke.
    local -a kc=(kubectl --request-timeout=30s)
    mkdir -p "${ARTIFACTS_DIR}"
    "${kc[@]}" get pods -A -o wide >"${ARTIFACTS_DIR}/pods.txt" 2>&1 || true
    "${kc[@]}" get events -A --sort-by=.metadata.creationTimestamp >"${ARTIFACTS_DIR}/events.txt" 2>&1 || true
    "${kc[@]}" get validatingwebhookconfiguration -o yaml --show-managed-fields \
        >"${ARTIFACTS_DIR}/validatingwebhookconfigurations.yaml" 2>&1 || true
    "${kc[@]}" describe pods -n "${WEBHOOK_NS}" -l "${WEBHOOK_SELECTOR}" \
        >"${ARTIFACTS_DIR}/webhook-pods.txt" 2>&1 || true
    "${kc[@]}" logs -n "${WEBHOOK_NS}" -l "${WEBHOOK_SELECTOR}" --all-containers --prefix --tail=-1 \
        >"${ARTIFACTS_DIR}/webhook.log" 2>&1 || true
    # Node-level logs, which also hold the logs of pods that no longer exist.
    kind export logs "${ARTIFACTS_DIR}/kind" --name "${KIND_CLUSTER_NAME}" >/dev/null 2>&1 || true

    log "--- pods in ${WEBHOOK_NS} ---"
    "${kc[@]}" get pods -n "${WEBHOOK_NS}" -o wide 2>&1 || true
    log "--- latest events in ${WEBHOOK_NS} ---"
    "${kc[@]}" get events -n "${WEBHOOK_NS}" --sort-by=.metadata.creationTimestamp 2>&1 | tail -n 30 || true
    log "--- webhook logs (last lines of each pod) ---"
    "${kc[@]}" logs -n "${WEBHOOK_NS}" -l "${WEBHOOK_SELECTOR}" --all-containers --prefix --tail=20 2>&1 || true
    log "Full diagnostics saved under ${ARTIFACTS_DIR}"
}

cleanup() {
    local rc=$?
    if [[ "${rc}" -ne 0 && "${CLUSTER_STATE}" == "ready" ]]; then
        log "=== E2E FAILED (exit ${rc}) — collecting diagnostics ==="
        collect_diagnostics
    fi
    # Only ever a cluster this run created: see the check before `kind create`.
    if [[ "${CLUSTER_STATE}" != "absent" ]]; then
        log "Deleting kind cluster ${KIND_CLUSTER_NAME}..."
        kind delete cluster --name "${KIND_CLUSTER_NAME}" >/dev/null 2>&1 || true
    fi
    cleanup_common
}

# deploy_overlay applies a kustomize overlay with the image under test.
deploy_overlay() {
    # Rewrite the image line whole: the base manifest carries a registry prefix
    # (ghcr.io/pmialon/...), so substituting only the tag would leave the pod
    # pulling from the registry instead of using the image kind just loaded.
    kustomize build "${ROOT_DIR}/deploy/overlays/$1" \
        | sed -E "s|^([[:space:]]*image: ).*flux-drift-webhook:.*|\1${WEBHOOK_IMAGE}|" \
        | kubectl apply -f -
}

# side_load pulls an image and copies it onto the node, so the cluster does not
# have to reach a registry. Returns non-zero when it could not.
side_load() {
    local image="$1"
    docker pull -q "${image}" >/dev/null 2>&1 || return 1
    kind load docker-image "${image}" --name "${KIND_CLUSTER_NAME}" >/dev/null 2>&1 && return 0
    # `kind load` fails on a multi-platform image when Docker's containerd image
    # store holds only one of its platforms; exporting that platform alone works.
    docker save --platform "linux/$(docker version --format '{{.Server.Arch}}')" "${image}" \
        | docker exec -i "${KIND_CLUSTER_NAME}-control-plane" \
            ctr --namespace=k8s.io images import --digests - >/dev/null 2>&1
}

trap cleanup EXIT

# A tool that is missing must stop the run here, not turn the phase that needs
# it into a skipped one twenty minutes in.
require_tools docker kind kubectl kustomize helm curl

for file in "${CERT_MANAGER_MANIFEST}" "${PODMONITOR_CRD}" "${PROMETHEUSRULE_CRD}" "${FLUX_INSTALL}"; do
    if [[ ! -f "${file}" ]]; then
        log "ERROR: ${file} not found"
        log "It is committed under e2e/; restore it with 'make e2e-vendor'"
        exit 1
    fi
done

# The two images side-loaded below are read from the manifests that use them,
# so a version bump there cannot leave a stale copy on the node.
PODINFO_IMAGE=$(awk '$1 == "image:" {print $2; exit}' "${SCRIPT_DIR}/podinfo/deployment.yaml")
HELM_TEST_IMAGE=$(helm template flux-drift-webhook "${ROOT_DIR}/charts/flux-drift-webhook" -n "${WEBHOOK_NS}" \
    --show-only templates/tests/test-connection.yaml | awk '$1 == "image:" {print $2}')
if [[ -z "${PODINFO_IMAGE}" || -z "${HELM_TEST_IMAGE}" ]]; then
    log "ERROR: could not read the podinfo image ('${PODINFO_IMAGE}') or the helm-test image ('${HELM_TEST_IMAGE}') from their manifests"
    exit 1
fi

# Never reuse, and never delete, a cluster this run did not create.
if grep -qxF -- "${KIND_CLUSTER_NAME}" <<<"$(kind get clusters 2>/dev/null)"; then
    log "ERROR: a kind cluster named ${KIND_CLUSTER_NAME} already exists"
    log "Delete it (kind delete cluster --name ${KIND_CLUSTER_NAME}) or set KIND_CLUSTER_NAME."
    exit 1
fi

# The Kubernetes version under test follows from the kind version, and Helm 3
# and 4 do not apply the same way: a result means little without them.
log "kind:    $(kind version)"
log "helm:    $(helm version --short)"
log "kubectl: $(kubectl version --client | sed -n 1p)"

log "Building webhook image..."
docker build -t "${WEBHOOK_IMAGE}" "${ROOT_DIR}"

log "Creating kind cluster..."
export KUBECONFIG="${TMPDIR_TEST}/kind-kubeconfig"
CLUSTER_STATE="partial"
kind create cluster --name "${KIND_CLUSTER_NAME}" --kubeconfig "${KUBECONFIG}" --wait "${TIMEOUT}" \
    ${KIND_NODE_IMAGE:+--image "${KIND_NODE_IMAGE}"}
CLUSTER_STATE="ready"
log "Cluster: Kubernetes $(kubectl get nodes -o jsonpath='{.items[0].status.nodeInfo.kubeletVersion}')"

kind load docker-image "${WEBHOOK_IMAGE}" --name "${KIND_CLUSTER_NAME}"

# Both are optional: the enforce tests act on the podinfo Deployment at
# admission time and never need its pods, and a cluster with registry access
# pulls the helm-test image itself.
for image in "${PODINFO_IMAGE}" "${HELM_TEST_IMAGE}"; do
    log "Side-loading ${image}..."
    if ! side_load "${image}"; then
        log "WARNING: could not side-load ${image}; the cluster will have to pull it"
    fi
done

# Install cert-manager (from a local manifest, so no cluster internet access is needed)
log "Installing cert-manager..."
kubectl apply -f "${CERT_MANAGER_MANIFEST}"
kubectl wait --for=condition=Available deployment/cert-manager-webhook -n cert-manager --timeout="${TIMEOUT}"

# --server-side: the CRDs exceed the annotation size limit of client-side apply.
log "Installing the PodMonitor and PrometheusRule CRDs..."
kubectl apply --server-side -f "${PODMONITOR_CRD}" -f "${PROMETHEUSRULE_CRD}"
kubectl wait --for=condition=Established --timeout="${TIMEOUT}" \
    crd/podmonitors.monitoring.coreos.com crd/prometheusrules.monitoring.coreos.com

# Only the CRDs are waited for. The suites never need a Flux controller: every
# owner is a suspended fixture with a hand-written status, and what Flux would
# do is done by impersonating its service accounts. Waiting for one would put
# the pull of seven controller images, one after the other, on this run's clock.
log "Installing Flux..."
kubectl apply --server-side -f "${FLUX_INSTALL}"
kubectl wait --for=condition=Established --timeout="${TIMEOUT}" \
    crd/kustomizations.kustomize.toolkit.fluxcd.io crd/helmreleases.helm.toolkit.fluxcd.io

log "Deploying the webhook (dev overlay, audit mode)..."
deploy_overlay dev
kubectl wait --for=condition=Available deployment/flux-drift-webhook -n "${WEBHOOK_NS}" --timeout="${TIMEOUT}"

log "Running webhook integration tests (audit mode)..."
bash "${SCRIPT_DIR}/test-webhook.sh"

# Switch to enforce mode and check that the requests that should be refused
# actually are. Audit mode never rejects anything, so this is the only phase
# that proves the webhook blocks rather than merely warns.
log "Switching the webhook to enforce mode (prod overlay)..."
deploy_overlay prod
kubectl rollout status deployment/flux-drift-webhook -n "${WEBHOOK_NS}" --timeout="${TIMEOUT}"

log "Running enforce-mode tests..."
bash "${SCRIPT_DIR}/test-enforce.sh"

log "Removing the kustomize install before the Helm chart tests..."
kustomize build "${ROOT_DIR}/deploy/overlays/prod" | kubectl delete --ignore-not-found -f -
remove_webhook_leftovers

log "Running Helm chart tests..."
bash "${SCRIPT_DIR}/test-helm.sh"

log "All E2E tests PASSED (${SECONDS}s)"
