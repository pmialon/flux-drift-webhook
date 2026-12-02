#!/usr/bin/env bash
set -euo pipefail

# E2E tests for flux-drift-webhook using kind
# Deploys the webhook to a kind cluster and runs admission test assertions

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-flux-drift-webhook-e2e}"
# Optional node image override (e.g. a kindest/node for the 1.30 floor). Unset
# uses kind's default, which is itself pinned per kind release.
KIND_NODE_IMAGE="${KIND_NODE_IMAGE:-}"
WEBHOOK_IMAGE="${WEBHOOK_IMAGE:-flux-drift-webhook:e2e}"
TIMEOUT="${TIMEOUT:-120s}"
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

log() {
    echo "[$(date +'%Y-%m-%d %H:%M:%S')] $*"
}

cleanup() {
    local rc=$?
    if [[ "${rc}" -ne 0 ]]; then
        log "=== E2E FAILED (exit ${rc}) — dumping diagnostics ==="
        kubectl get pods,events -n flux-system --sort-by='.lastTimestamp' 2>/dev/null | tail -n 60 || true
        kubectl logs -n flux-system -l app.kubernetes.io/name=flux-drift-webhook --tail=80 2>/dev/null || true
        kubectl get validatingwebhookconfiguration -o yaml 2>/dev/null || true
    fi
    log "Cleaning up..."
    kind delete cluster --name "${KIND_CLUSTER_NAME}" 2>/dev/null || true
}

trap cleanup EXIT

# Create kind cluster
log "Creating kind cluster..."
kind create cluster --name "${KIND_CLUSTER_NAME}" --wait "${TIMEOUT}" \
    ${KIND_NODE_IMAGE:+--image "${KIND_NODE_IMAGE}"}

# Build and load image
log "Building webhook image..."
docker build -t "${WEBHOOK_IMAGE}" "${ROOT_DIR}"
kind load docker-image "${WEBHOOK_IMAGE}" --name "${KIND_CLUSTER_NAME}"

# Side-load podinfo so its pods actually run without the cluster reaching a
# registry. Non-fatal: the enforce tests act on the Deployment object at
# admission time and do not need the pods to be up.
PODINFO_IMAGE="${PODINFO_IMAGE:-ghcr.io/stefanprodan/podinfo:6.17.0}"
log "Side-loading ${PODINFO_IMAGE}..."
if docker pull -q "${PODINFO_IMAGE}" >/dev/null 2>&1 \
    && { kind load docker-image "${PODINFO_IMAGE}" --name "${KIND_CLUSTER_NAME}" 2>/dev/null \
         || (docker save --platform "linux/$(go env GOARCH)" "${PODINFO_IMAGE}" \
             | docker exec -i "${KIND_CLUSTER_NAME}-control-plane" \
                 ctr --namespace=k8s.io images import --digests - >/dev/null 2>&1); }; then
    :
else
    log "WARNING: could not side-load ${PODINFO_IMAGE}; its pods will not start, which the tests do not require"
fi

# Install cert-manager (from a local manifest, so no cluster internet access is needed)
log "Installing cert-manager..."
if [[ ! -f "${CERT_MANAGER_MANIFEST}" ]]; then
    log "ERROR: cert-manager manifest not found at ${CERT_MANAGER_MANIFEST}"
    log "It is committed under e2e/; restore it with 'make e2e-vendor'"
    exit 1
fi
kubectl apply -f "${CERT_MANAGER_MANIFEST}"
kubectl wait --for=condition=Available deployment/cert-manager-webhook -n cert-manager --timeout="${TIMEOUT}"

# Install the PodMonitor CRD (deploy/base ships a PodMonitor; without the CRD the
# overlay apply fails with "no matches for kind PodMonitor").
log "Installing the PodMonitor CRD..."
if [[ ! -f "${PODMONITOR_CRD}" ]]; then
    log "ERROR: PodMonitor CRD not found at ${PODMONITOR_CRD}"
    log "It is committed under e2e/; restore it with 'make e2e-vendor'"
    exit 1
fi
# --server-side: the CRD exceeds the annotation size limit of client-side apply.
kubectl apply --server-side -f "${PODMONITOR_CRD}"
kubectl wait --for=condition=Established crd/podmonitors.monitoring.coreos.com --timeout="${TIMEOUT}"

# Install the PrometheusRule CRD (deploy/base ships a PrometheusRule).
log "Installing the PrometheusRule CRD..."
if [[ ! -f "${PROMETHEUSRULE_CRD}" ]]; then
    log "ERROR: PrometheusRule CRD not found at ${PROMETHEUSRULE_CRD}"
    log "It is committed under e2e/; restore it with 'make e2e-vendor'"
    exit 1
fi
kubectl apply --server-side -f "${PROMETHEUSRULE_CRD}"
kubectl wait --for=condition=Established crd/prometheusrules.monitoring.coreos.com --timeout="${TIMEOUT}"

# Install Flux.
log "Installing Flux..."
if [[ ! -f "${FLUX_INSTALL}" ]]; then
    log "ERROR: Flux install manifest not found at ${FLUX_INSTALL}"
    log "It is committed under e2e/; restore it with 'make e2e-vendor'"
    exit 1
fi
kubectl apply --server-side -f "${FLUX_INSTALL}"
for crd in kustomizations.kustomize.toolkit.fluxcd.io helmreleases.helm.toolkit.fluxcd.io; do
    kubectl wait --for=condition=Established "crd/${crd}" --timeout="${TIMEOUT}"
done
kubectl wait --for=condition=Available deployment/kustomize-controller -n flux-system --timeout="${TIMEOUT}"

# Create flux-system namespace
log "Ensuring the flux-system namespace exists..."
kubectl create namespace flux-system 2>/dev/null || true

# Deploy webhook
log "Deploying webhook..."
cd "${ROOT_DIR}"
# Rewrite the image line whole: the base manifest carries a registry prefix
# (ghcr.io/pmialon/...), so substituting only the tag would leave the pod
# pulling from the registry instead of using the image kind just loaded.
kustomize build deploy/overlays/dev \
    | sed -E "s|^([[:space:]]*image: ).*flux-drift-webhook:.*|\1${WEBHOOK_IMAGE}|" \
    | kubectl apply -f -

# Wait for webhook to be ready
log "Waiting for webhook to be ready..."
kubectl wait --for=condition=Available deployment/flux-drift-webhook -n flux-system --timeout="${TIMEOUT}"

# Run admission test assertions against the deployed webhook (audit-only)
log "Running webhook integration tests (audit mode)..."
bash "${SCRIPT_DIR}/test-webhook.sh"

# Switch to enforce mode and check that the requests that should be refused
# actually are. Audit mode never rejects anything, so this is the only phase
# that proves the webhook blocks rather than merely warns.
log "Switching the webhook to enforce mode..."
kustomize build deploy/overlays/prod \
    | sed -E "s|^([[:space:]]*image: ).*flux-drift-webhook:.*|\1${WEBHOOK_IMAGE}|" \
    | kubectl apply -f -
kubectl rollout status deployment/flux-drift-webhook -n flux-system --timeout="${TIMEOUT}"

log "Running enforce-mode tests..."
bash "${SCRIPT_DIR}/test-enforce.sh"

# Verify Helm chart installation and `helm test` against the live cluster.
if command -v helm >/dev/null 2>&1; then
    log "Testing Helm chart installation and helm test..."
    kustomize build deploy/overlays/prod | kubectl delete --ignore-not-found -f -
    WEBHOOK_REPO="${WEBHOOK_IMAGE%:*}"
    WEBHOOK_TAG="${WEBHOOK_IMAGE##*:}"
    # Side-load the helm-test busybox image when reachable (non-fatal).
    TEST_BUSYBOX_IMAGE="${TEST_BUSYBOX_IMAGE:-docker.io/library/busybox:1.38.0}"
    if docker pull -q "${TEST_BUSYBOX_IMAGE}" >/dev/null 2>&1; then
        kind load docker-image "${TEST_BUSYBOX_IMAGE}" --name "${KIND_CLUSTER_NAME}" 2>/dev/null || true
    fi
    helm upgrade --install flux-drift-webhook "${ROOT_DIR}/charts/flux-drift-webhook" \
        -n flux-system \
        --wait --timeout="${TIMEOUT}" \
        --set "image.repository=${WEBHOOK_REPO}" \
        --set "image.tag=${WEBHOOK_TAG}" \
        --set "image.pullPolicy=Never"
    helm test flux-drift-webhook -n flux-system --timeout="${TIMEOUT}"
    log "Helm chart install and helm test PASSED!"
else
    log "WARNING: helm not installed; skipping Helm chart smoke test"
fi

log "All E2E tests PASSED!"
