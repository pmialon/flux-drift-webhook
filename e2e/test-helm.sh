#!/usr/bin/env bash
# Helm chart tests against a live cluster.
#
# The chart is not the kustomize overlays rendered another way: its
# ValidatingWebhookConfiguration is applied by Helm AND by the controller, and
# the two only coexist while they write the same values. So beyond a fresh
# install this script checks that the installed chart enforces — `helm test`
# only probes a TCP port, and with failurePolicy Ignore a configuration the API
# server cannot use blocks nothing while looking healthy — and then changes one
# of the shared values through an upgrade.
#
# Prerequisites:
#   - kubectl pointing at a kind cluster (E2E_ALLOW_NON_KIND=true for any other)
#   - helm on the host
#   - cert-manager, the PodMonitor and PrometheusRule CRDs (the chart ships
#     both objects by default) and the flux-system namespace
#   - WEBHOOK_IMAGE already on the nodes (it is never pulled)
#   - no other install of the webhook: this script installs the chart itself,
#     and removes it again once every test has passed
#
# Usage: bash e2e/test-helm.sh
set -euo pipefail

# ---------------------------------------------------------------------------
# Configuration
# ---------------------------------------------------------------------------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
# shellcheck source-path=SCRIPTDIR source=lib.sh
source "${SCRIPT_DIR}/lib.sh"

RELEASE="flux-drift-webhook"
CHART="${ROOT_DIR}/charts/flux-drift-webhook"
WEBHOOK_IMAGE="${WEBHOOK_IMAGE:-flux-drift-webhook:e2e}"
TIMEOUT="${TIMEOUT:-120s}"
TEST_NS="drift-helm-test"
LEADER_LEASE="flux-drift-webhook-leader"
# The controller re-applies the configuration on every resync and the upgrade
# test has to outlast one; the default is 5m.
RESYNC_SECONDS=15
UPGRADED_TIMEOUT=5
HELM_RC=0

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# run_helm runs helm without tripping set -e and sets HELM_RC; its output is
# kept for helm_output.
run_helm() {
    HELM_RC=0
    helm "$@" >"${TMPDIR_TEST}/helm.log" 2>&1 || HELM_RC=$?
}

helm_output() {
    while IFS= read -r line; do
        log "    ${line}"
    done < "${TMPDIR_TEST}/helm.log"
}

# vwc_timeouts prints timeoutSeconds of every webhook entry, space-separated.
vwc_timeouts() {
    kubectl get validatingwebhookconfiguration "${VWC_NAME}" \
        -o jsonpath='{.webhooks[*].timeoutSeconds}' 2>/dev/null || true
}

# vwc_managers prints the field managers of the configuration, one per line.
vwc_managers() {
    kubectl get validatingwebhookconfiguration "${VWC_NAME}" --show-managed-fields \
        -o jsonpath='{range .metadata.managedFields[*]}{.manager}{"\n"}{end}' 2>/dev/null || true
}

# co_managed reports whether both Helm and the controller manage fields of the
# configuration.
co_managed() {
    local managers
    managers=$(vwc_managers)
    grep -qxF helm <<<"${managers}" && grep -qxF flux-drift-webhook <<<"${managers}"
}

# leader_args prints the arguments of the pod holding the leader lease, or
# nothing while nobody does (the holder identity is "<pod name>_<uuid>").
leader_args() {
    local holder
    holder=$(kubectl get lease "${LEADER_LEASE}" -n "${WEBHOOK_NS}" \
        -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)
    if [[ -n "${holder}" ]]; then
        kubectl get pod "${holder%%_*}" -n "${WEBHOOK_NS}" \
            -o jsonpath='{.spec.containers[0].args}' 2>/dev/null || true
    fi
}

cleanup() {
    kubectl delete namespace "${TEST_NS}" --wait=false >/dev/null 2>&1 || true
    cleanup_common
}

summary() {
    log ""
    log "=========================================="
    log "Helm Results: ${PASS} passed, ${FAIL} failed, ${TOTAL} total"
    log "=========================================="
    if [[ "${FAIL}" -gt 0 ]]; then
        log "SOME HELM TESTS FAILED — release ${RELEASE} left in place for inspection"
        exit 1
    fi
}

# ---------------------------------------------------------------------------
# Setup
# ---------------------------------------------------------------------------
# Until the context is pinned the trap must not touch the cluster: a refusal
# to run against it would otherwise end with cleanup() deleting things on it.
trap cleanup_common EXIT
require_tools kubectl helm
pin_kube_context
trap cleanup EXIT

log "=========================================="
log "flux-drift-webhook Helm chart tests"
log "=========================================="

if kubectl get deployment flux-drift-webhook -n "${WEBHOOK_NS}" >/dev/null 2>&1 ||
    kubectl get validatingwebhookconfiguration "${VWC_NAME}" >/dev/null 2>&1; then
    log "ERROR: the webhook is already installed; this script installs the chart itself"
    log "       Remove the existing install (helm uninstall, or kubectl delete -k) first."
    exit 1
fi

kubectl delete namespace "${TEST_NS}" --wait=true >/dev/null 2>&1 || true
kubectl create namespace "${TEST_NS}" >/dev/null

# ---------------------------------------------------------------------------
# C1: fresh install
# ---------------------------------------------------------------------------
log ""
log "--- C1: helm install ---"
run_helm upgrade --install "${RELEASE}" "${CHART}" -n "${WEBHOOK_NS}" \
    --wait "--timeout=${TIMEOUT}" \
    --set "image.repository=${WEBHOOK_IMAGE%:*}" \
    --set "image.tag=${WEBHOOK_IMAGE##*:}" \
    --set "image.pullPolicy=Never" \
    --set "config.vwcResyncInterval=${RESYNC_SECONDS}s"
if [[ "${HELM_RC}" -ne 0 ]]; then
    fail "C1: helm install failed"
    helm_output
    summary
fi
pass "C1: the chart installs and its pods become ready"

# ---------------------------------------------------------------------------
# C2: helm test
# ---------------------------------------------------------------------------
log ""
log "--- C2: helm test ---"
run_helm test "${RELEASE}" -n "${WEBHOOK_NS}" "--timeout=${TIMEOUT}"
if [[ "${HELM_RC}" -eq 0 ]]; then
    pass "C2: helm test passes"
else
    fail "C2: helm test failed"
    helm_output
fi

# ---------------------------------------------------------------------------
# C3: the installed chart enforces
# ---------------------------------------------------------------------------
log ""
log "--- C3: the chart-installed webhook refuses a request ---"
if wait_until_enforcing "${TEST_NS}"; then
    pass "C3: a request the webhook must refuse is refused"
else
    fail "C3: nothing was refused within 60s of the install"
    log "    last attempt: rc=${KUBECTL_RC} stderr=${KUBECTL_STDERR}"
fi

# ---------------------------------------------------------------------------
# C4: Helm and the controller both manage the configuration
#
# The controller only applies once it leads, which can take a lease duration
# after the pods are ready. The upgrade below is only the case worth testing
# once it has: before that, Helm is alone on the object and nothing can clash.
# ---------------------------------------------------------------------------
log ""
log "--- C4: the controller takes co-ownership of the installed configuration ---"
CO_MANAGED="no"
for _ in $(seq 1 60); do
    if co_managed; then
        CO_MANAGED="yes"
        break
    fi
    sleep 2
done
if [[ "${CO_MANAGED}" == "yes" ]]; then
    pass "C4: managedFields lists both helm and flux-drift-webhook"
else
    fail "C4: the controller did not apply the configuration within 120s (managers: $(vwc_managers | tr '\n' ' '))"
fi

# ---------------------------------------------------------------------------
# C5-C9: upgrade changing a value Helm and the controller both apply
#
# webhook.timeoutSeconds is written into the configuration by Helm, and passed
# to the controller as --webhook-timeout so that it applies the same number.
# Helm 4 applies server-side and stops on a field the controller owns with
# another value unless told to take it over, hence --force-conflicts (Helm 3
# merges client-side and has no such flag).
# ---------------------------------------------------------------------------
log ""
log "--- C5: helm upgrade changing webhook.timeoutSeconds ---"
UPGRADE_FLAGS=(--reuse-values --set "webhook.timeoutSeconds=${UPGRADED_TIMEOUT}" --wait "--timeout=${TIMEOUT}")
if [[ "$(helm upgrade --help 2>&1)" == *"--force-conflicts"* ]]; then
    UPGRADE_FLAGS+=(--force-conflicts)
fi
run_helm upgrade "${RELEASE}" "${CHART}" -n "${WEBHOOK_NS}" "${UPGRADE_FLAGS[@]}"
if [[ "${HELM_RC}" -ne 0 ]]; then
    fail "C5: helm upgrade failed"
    helm_output
    summary
fi
pass "C5: the upgrade is applied"

# The value is not settled when helm returns. A pod of the previous revision
# runs the old flags for as long as it lives, and while one of them leads it
# puts the old value back whenever it sees the configuration change. Only once
# a pod started with the new flag holds the lease is there a single opinion left.
log ""
log "--- C6: both entries converge on the new timeout ---"
EXPECTED="${UPGRADED_TIMEOUT} ${UPGRADED_TIMEOUT}"
CONVERGED="no"
for _ in $(seq 1 60); do
    if [[ "$(leader_args)" == *"--webhook-timeout=${UPGRADED_TIMEOUT}"* && "$(vwc_timeouts)" == "${EXPECTED}" ]]; then
        CONVERGED="yes"
        break
    fi
    sleep 2
done
if [[ "${CONVERGED}" == "yes" ]]; then
    pass "C6: timeoutSeconds is ${UPGRADED_TIMEOUT} on both entries, under a leader started with the new value"
else
    fail "C6: timeoutSeconds did not converge on ${UPGRADED_TIMEOUT}"
    log "    timeoutSeconds: '$(vwc_timeouts)'"
    log "    leader args:    '$(leader_args)'"
fi

# One resync later the controller has re-applied its own idea of the value on
# top of Helm's. If the two disagreed, this is where the configuration would go
# back to the old one.
log ""
log "--- C7: the new timeout survives a controller resync ---"
DRIFTED=""
for _ in $(seq 1 $((RESYNC_SECONDS + 10))); do
    NOW=$(vwc_timeouts)
    if [[ "${NOW}" != "${EXPECTED}" ]]; then
        DRIFTED="${NOW}"
        break
    fi
    sleep 1
done
if [[ -z "${DRIFTED}" ]]; then
    pass "C7: timeoutSeconds is still ${UPGRADED_TIMEOUT} after $((RESYNC_SECONDS + 10))s (resync every ${RESYNC_SECONDS}s)"
else
    fail "C7: timeoutSeconds went back to '${DRIFTED}'"
fi

log ""
log "--- C8: Helm and the controller both still manage the configuration ---"
if co_managed; then
    pass "C8: managedFields still lists both helm and flux-drift-webhook"
else
    fail "C8: expected the managers helm and flux-drift-webhook, got: $(vwc_managers | tr '\n' ' ')"
fi

log ""
log "--- C9: the upgraded webhook still refuses a request ---"
if wait_until_enforcing "${TEST_NS}"; then
    pass "C9: a request the webhook must refuse is refused after the upgrade"
else
    fail "C9: nothing was refused within 60s of the upgrade"
    log "    last attempt: rc=${KUBECTL_RC} stderr=${KUBECTL_STDERR}"
fi

summary

# Leave the cluster as it was found, so the script can be run again. Without
# --wait: Helm deletes the ValidatingWebhookConfiguration first, the controller
# is still running and puts it back (see remove_webhook_leftovers), and Helm
# would then wait until its timeout for an object that is not going away.
log ""
log "Uninstalling the release..."
helm uninstall "${RELEASE}" -n "${WEBHOOK_NS}" >/dev/null
remove_webhook_leftovers

log "ALL HELM TESTS PASSED"
