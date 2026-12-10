#!/usr/bin/env bash
# Integration test script for flux-drift-webhook running in audit-only mode.
#
# Audit mode refuses nothing, so the outcome of a request says nothing here.
# Each test checks what the webhook made of it instead: whether kubectl got the
# audit warning, and which decision the webhook recorded (its decision counter,
# read from every pod's /metrics). A request that must not reach the webhook at
# all is checked the same way — the decision the handler would have recorded
# must not move. See lib.sh for why the warning alone is not enough.
#
# Prerequisites:
#   - kubectl pointing at a kind cluster (E2E_ALLOW_NON_KIND=true for any other)
#   - curl on the host
#   - Webhook deployed in flux-system namespace with --audit-only=true
#   - VWC namespaceSelector excludes kube-system, kube-public, kube-node-lease, flux-system
#
# Usage: bash e2e/test-webhook.sh
set -euo pipefail

# ---------------------------------------------------------------------------
# Configuration
# ---------------------------------------------------------------------------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source-path=SCRIPTDIR source=lib.sh
source "${SCRIPT_DIR}/lib.sh"

TEST_NS="drift-webhook-test"
TEARDOWN_NS="drift-webhook-test-teardown"
CS_NS="drift-webhook-test-clusterscope"
WEBHOOK_DEPLOY="flux-drift-webhook"
WEBHOOK_CONTAINER="webhook"
HEALTH_PORT=8081

# T12 (readiness gate) settings.
WEBHOOK_CLUSTERROLE="${WEBHOOK_CLUSTERROLE:-flux-drift-webhook}"
# Restoring the revoked verbs, rather than re-applying a whole-object backup:
# `kubectl apply` of a backup taken before the patch carries a stale
# resourceVersion and is rejected as a conflict.
NS_VERBS_BACKUP="${TMPDIR_TEST}/ns-verbs.json"
NS_RULE_INDEX="${TMPDIR_TEST}/ns-rule-index"
# How long the replacement pod must stay not-Ready for the gate to be proven.
# Comfortably above a healthy startup (~10s) so the assertion is not a race.
READY_GATE_SECONDS="${READY_GATE_SECONDS:-45}"
NEW_POD=""

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# assert_success checks that the kubectl command succeeded.
assert_success() {
    local test_name="$1"
    if [[ "${KUBECTL_RC}" -ne 0 ]]; then
        fail "${test_name} — kubectl exited with ${KUBECTL_RC}"
        log "    stderr: ${KUBECTL_STDERR}"
        return 1
    fi
    return 0
}

# assert_audited requires the request to have gone through (audit mode refuses
# nothing), to carry the audit warning, and to be recorded under the watched
# decision. The warning is the same for every would-be denial; the decision is
# what tells them apart.
assert_audited() {
    local name="$1"
    measure_decision
    if [[ "${KUBECTL_RC}" -ne 0 ]]; then
        fail "${name} — kubectl exited with ${KUBECTL_RC}"
        log "    stderr: ${KUBECTL_STDERR}"
        return
    fi
    if [[ "${KUBECTL_STDERR}" != *"${AUDIT_MARKER}"* ]]; then
        fail "${name} — expected audit warning not found in stderr"
        log "    stderr: ${KUBECTL_STDERR}"
        return
    fi
    if [[ "${DECISION_DELTA}" -lt 1 ]]; then
        fail "${name} — flagged, but the webhook recorded no ${WATCHED}"
        return
    fi
    pass "${name}"
}

# assert_unflagged requires the request to have reached the webhook and been
# allowed by the watched decision, without an audit warning. "No warning" on its
# own is also what a request the webhook never received looks like.
assert_unflagged() {
    local name="$1"
    measure_decision
    if [[ "${KUBECTL_RC}" -ne 0 ]]; then
        fail "${name} — kubectl exited with ${KUBECTL_RC}"
        log "    stderr: ${KUBECTL_STDERR}"
        return
    fi
    if [[ "${KUBECTL_STDERR}" == *"${AUDIT_MARKER}"* ]]; then
        fail "${name} — unexpected audit warning in stderr"
        log "    stderr: ${KUBECTL_STDERR}"
        return
    fi
    if [[ "${DECISION_DELTA}" -lt 1 ]]; then
        fail "${name} — no audit warning, but the webhook recorded no ${WATCHED}"
        return
    fi
    pass "${name}"
}

# readyz_verbose fetches /readyz?verbose from a pod and sets READYZ_BODY /
# READYZ_CODE.
readyz_verbose() {
    local pod="$1" raw=""
    READYZ_BODY=""
    READYZ_CODE="000"
    if forward "${pod}" "${HEALTH_PORT}"; then
        raw=$(curl -s -m 5 -w '\n%{http_code}' "http://127.0.0.1:${FORWARD_PORT}/readyz?verbose" || true)
        forward_stop "${pod}" "${HEALTH_PORT}"
    fi
    if [[ -n "${raw}" ]]; then
        READYZ_CODE=${raw##*$'\n'}
        READYZ_BODY=${raw%$'\n'*}
    fi
}

# first_pod_with_ready prints the first webhook pod whose Ready condition equals
# the requested value ("True" or "False"), or nothing.
first_pod_with_ready() {
    local want="$1"
    kubectl get pods -n "${WEBHOOK_NS}" -l "${WEBHOOK_SELECTOR}" \
        -o jsonpath='{range .items[*]}{.metadata.name}{" "}{range .status.conditions[?(@.type=="Ready")]}{.status}{end}{"\n"}{end}' \
        2>/dev/null | awk -v w="${want}" '$2==w {print $1; exit}'
}

# restore_namespace_verbs puts the revoked verbs back on the ClusterRole.
restore_namespace_verbs() {
    kubectl patch clusterrole "${WEBHOOK_CLUSTERROLE}" --type=json \
        -p "[{\"op\":\"replace\",\"path\":\"/rules/$(cat "${NS_RULE_INDEX}")/verbs\",\"value\":$(cat "${NS_VERBS_BACKUP}")}]"
}

# pod_ready prints True/False/"" for a pod's Ready condition.
pod_ready() {
    kubectl get pod -n "${WEBHOOK_NS}" "$1" \
        -o jsonpath='{range .status.conditions[?(@.type=="Ready")]}{.status}{end}' 2>/dev/null
}

cleanup() {
    kubectl delete namespace "${TEST_NS}" "${TEARDOWN_NS}" "${CS_NS}" \
        --ignore-not-found --wait=false >/dev/null 2>&1 || true
    kubectl delete configmap test-excluded-ns -n kube-system --ignore-not-found >/dev/null 2>&1 || true
    # T12 temporarily revokes the webhook's namespace list/watch. Restore it here
    # too, so a failure part-way through never leaves the cluster with crippled
    # RBAC and pods that can never become Ready.
    if [[ -s "${NS_VERBS_BACKUP}" && -s "${NS_RULE_INDEX}" ]]; then
        restore_namespace_verbs >/dev/null 2>&1 || true
    fi
    cleanup_common
}

# ---------------------------------------------------------------------------
# Setup
# ---------------------------------------------------------------------------
# Until the context is pinned the trap must not touch the cluster: a refusal
# to run against it would otherwise end with cleanup() deleting things on it.
trap cleanup_common EXIT
require_tools kubectl curl
pin_kube_context
trap cleanup EXIT

log "=========================================="
log "flux-drift-webhook integration tests"
log "=========================================="

# Record start time for log filtering (RFC3339 for --since-time)
START_TIME=$(date -u +"%Y-%m-%dT%H:%M:%SZ")

# Verify webhook is running
log "Checking webhook deployment..."
if ! kubectl get deploy "${WEBHOOK_DEPLOY}" -n "${WEBHOOK_NS}" >/dev/null 2>&1; then
    log "ERROR: Webhook deployment not found in ${WEBHOOK_NS}"
    exit 1
fi
READY=$(kubectl get deploy "${WEBHOOK_DEPLOY}" -n "${WEBHOOK_NS}" -o jsonpath='{.status.readyReplicas}')
log "Webhook replicas ready: ${READY:-0}"

# Create test namespace (wait for any previous Terminating state to clear)
log "Creating test namespace ${TEST_NS}..."
for attempt in $(seq 1 10); do
    if kubectl create namespace "${TEST_NS}" >/dev/null 2>&1; then
        break
    fi
    state=$(kubectl get namespace "${TEST_NS}" -o jsonpath='{.status.phase}' 2>/dev/null || echo "none")
    if [[ "${state}" == "Active" ]]; then
        break
    fi
    log "  Namespace in '${state}' state, retrying in 3s... (${attempt}/10)"
    sleep 3
done
log "Waiting for namespace to be ready..."
kubectl wait --for=jsonpath='{.status.phase}'=Active "namespace/${TEST_NS}" --timeout=30s >/dev/null 2>&1 || true

# A webhook that is not answering yet flags nothing — which is what the first
# tests below expect of requests that must not reach it.
if ! wait_until_flagging "${TEST_NS}"; then
    log "ERROR: the webhook flags nothing in ${TEST_NS} — is it deployed with --audit-only=true?"
    log "    last attempt: rc=${KUBECTL_RC} stderr=${KUBECTL_STDERR}"
    exit 1
fi

# ---------------------------------------------------------------------------
# T1-T3: objects without Flux labels never reach the webhook
#
# Each webhook entry carries an objectSelector on a Flux ownership label, so the
# API server does not forward these requests at all. Had it done so, the handler
# would have recorded allowed_not_managed — that counter must not move.
# ---------------------------------------------------------------------------
log ""
log "--- T1: CREATE without Flux labels (not intercepted) ---"
MANIFEST=$(manifest t1 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-no-flux
  namespace: ${TEST_NS}
data:
  key: value
YAML
)
watch_decision CREATE allowed_not_managed
run_kubectl apply -f "${MANIFEST}"
assert_not_intercepted "T1: CREATE non-Flux ConfigMap — not sent to the webhook"

log ""
log "--- T2: UPDATE without Flux labels (not intercepted) ---"
MANIFEST=$(manifest t2 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-no-flux
  namespace: ${TEST_NS}
data:
  key: updated-value
YAML
)
watch_decision UPDATE allowed_not_managed
run_kubectl apply -f "${MANIFEST}"
assert_not_intercepted "T2: UPDATE non-Flux ConfigMap — not sent to the webhook"

log ""
log "--- T3: DELETE without Flux labels (not intercepted) ---"
watch_decision DELETE allowed_not_managed
run_kubectl delete configmap test-no-flux -n "${TEST_NS}"
assert_not_intercepted "T3: DELETE non-Flux ConfigMap — not sent to the webhook"

# ---------------------------------------------------------------------------
# T4: CREATE with Flux labels — denied (audit warning). The "my-app" owner
# Kustomization does not exist on the e2e cluster, so the inventory is
# unreadable and the deny carries denied_create_inventory_unavailable.
# ---------------------------------------------------------------------------
log ""
log "--- T4: CREATE with Flux labels (denied_create_inventory_unavailable) ---"
MANIFEST=$(manifest t4 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-flux-labelled
  namespace: ${TEST_NS}
  labels:
    kustomize.toolkit.fluxcd.io/name: my-app
    kustomize.toolkit.fluxcd.io/namespace: flux-system
data:
  key: value
YAML
)
watch_decision CREATE denied_create_inventory_unavailable
run_kubectl apply -f "${MANIFEST}"
assert_audited "T4: CREATE with Flux labels — audit warning present"

# ---------------------------------------------------------------------------
# T5: UPDATE Flux-labelled resource — depends on SSA managedFields
# Without SSA managedFields (no Flux controller has applied), expect:
#   allowed_no_flux_managed_fields
# ---------------------------------------------------------------------------
log ""
log "--- T5: UPDATE Flux-labelled resource (allowed_no_flux_managed_fields) ---"
MANIFEST=$(manifest t5 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-flux-labelled
  namespace: ${TEST_NS}
  labels:
    kustomize.toolkit.fluxcd.io/name: my-app
    kustomize.toolkit.fluxcd.io/namespace: flux-system
data:
  key: modified-value
YAML
)
# No Flux controller has applied this resource via SSA, so no Flux-managed
# fields exist in managedFields. The webhook should allow.
watch_decision UPDATE allowed_no_flux_managed_fields
run_kubectl apply -f "${MANIFEST}"
assert_unflagged "T5: UPDATE Flux-labelled (no SSA fields) — no audit warning"

# ---------------------------------------------------------------------------
# T6: DELETE genuinely Flux-applied resource — denied_delete_flux_managed
# A resource is "Flux-managed" only when a Flux fieldManager is present in
# .metadata.managedFields (the non-inheritable proof of management). Apply it
# via server-side apply as the kustomize-controller field manager so the
# managedFields records a Flux Apply entry, then deletion is denied.
# ---------------------------------------------------------------------------
log ""
log "--- T6: DELETE Flux-applied resource (denied_delete_flux_managed) ---"
MANIFEST=$(manifest t6 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-flux-ssa
  namespace: ${TEST_NS}
  labels:
    kustomize.toolkit.fluxcd.io/name: my-app
    kustomize.toolkit.fluxcd.io/namespace: flux-system
data:
  key: value
YAML
)
run_kubectl apply --server-side --force-conflicts --field-manager=kustomize-controller -f "${MANIFEST}"
assert_success "T6-setup-flux-ssa-apply" || true
watch_decision DELETE denied_delete_flux_managed
run_kubectl delete configmap test-flux-ssa -n "${TEST_NS}"
assert_audited "T6: DELETE Flux-applied ConfigMap — audit warning present"

# ---------------------------------------------------------------------------
# T6b: DELETE inherited-label resource — allowed_no_flux_managed_fields
# test-flux-labelled only carries Flux labels (applied client-side, no Flux
# fieldManager), like an Endpoints/EndpointSlice that inherited its parent's
# labels. Deletion must be allowed (no audit warning).
# ---------------------------------------------------------------------------
log ""
log "--- T6b: DELETE inherited-label resource (allowed_no_flux_managed_fields) ---"
watch_decision DELETE allowed_no_flux_managed_fields
run_kubectl delete configmap test-flux-labelled -n "${TEST_NS}"
assert_unflagged "T6b: DELETE label-only resource — no audit warning (not Flux-applied)"

# ---------------------------------------------------------------------------
# T6h: DELETE helm-applied resource — denied_delete_flux_managed
# The helm counterpart of T6: applied server-side as the helm-controller field
# manager with HelmRelease labels. This is the only audit-suite exercise of the
# helm manager-name matching against managedFields a real apiserver wrote.
# ---------------------------------------------------------------------------
log ""
log "--- T6h: DELETE helm-applied resource (denied_delete_flux_managed) ---"
MANIFEST=$(manifest t6h <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-helm-ssa
  namespace: ${TEST_NS}
  labels:
    helm.toolkit.fluxcd.io/name: my-release
    helm.toolkit.fluxcd.io/namespace: flux-system
data:
  key: value
YAML
)
run_kubectl apply --server-side --force-conflicts --field-manager=helm-controller -f "${MANIFEST}"
assert_success "T6h-setup-helm-ssa-apply" || true
watch_decision DELETE denied_delete_flux_managed
run_kubectl delete configmap test-helm-ssa -n "${TEST_NS}"
assert_audited "T6h: DELETE helm-applied ConfigMap — audit warning present"

# ---------------------------------------------------------------------------
# T7: Bypass annotation on existing object — allowed_bypass_annotation
# The fixture is applied the way T6's is, with a Flux field manager, and
# carries the bypass annotation from the start. The edit then changes a field
# that manager owns: without the annotation it is a would-be denial, so only
# the bypass can let it through unflagged. (A fixture with no Flux field
# manager is allowed whatever its annotations say.)
# ---------------------------------------------------------------------------
log ""
log "--- T7: Bypass annotation on existing object (allowed_bypass_annotation) ---"
MANIFEST=$(manifest t7 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-bypass
  namespace: ${TEST_NS}
  labels:
    kustomize.toolkit.fluxcd.io/name: my-app
    kustomize.toolkit.fluxcd.io/namespace: flux-system
  annotations:
    fluxcd.io/drift-prevention-bypass: disabled
data:
  key: original
YAML
)
run_kubectl apply --server-side --force-conflicts --field-manager=kustomize-controller -f "${MANIFEST}"
assert_success "T7-setup-flux-ssa-apply-with-bypass" || true

watch_decision UPDATE allowed_bypass_annotation
run_kubectl patch configmap test-bypass -n "${TEST_NS}" --type=merge -p '{"data":{"key":"modified"}}'
assert_unflagged "T7: UPDATE with bypass annotation — no audit warning"

# Cleanup T7 resource (the bypass annotation covers the DELETE too)
kubectl delete configmap test-bypass -n "${TEST_NS}" >/dev/null 2>&1 || true

# ---------------------------------------------------------------------------
# T8: Excluded namespace (kube-system) — not processed by webhook
# The VWC namespaceSelector excludes kube-system, so the webhook never
# receives the request. The handler keeps its own copy of the exclusion list
# and would record allowed_namespace_filter — that counter must not move.
# ---------------------------------------------------------------------------
log ""
log "--- T8: Excluded namespace — kube-system (not intercepted) ---"
MANIFEST=$(manifest t8 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-excluded-ns
  namespace: kube-system
  labels:
    kustomize.toolkit.fluxcd.io/name: my-app
    kustomize.toolkit.fluxcd.io/namespace: flux-system
data:
  key: value
YAML
)
watch_decision CREATE allowed_namespace_filter
run_kubectl apply -f "${MANIFEST}"
assert_not_intercepted "T8: CREATE in kube-system — not sent to the webhook (VWC excluded)"
# Cleanup
kubectl delete configmap test-excluded-ns -n kube-system >/dev/null 2>&1 || true

# ---------------------------------------------------------------------------
# T9: Update non-Flux fields (no SSA managedFields) — allowed_no_flux_managed_fields
# Create a Flux-labelled ConfigMap, then update only data (no SSA fields exist
# because the resource was created by kubectl, not by a Flux controller).
# ---------------------------------------------------------------------------
log ""
log "--- T9: UPDATE non-Flux fields, no SSA managedFields (allowed_no_flux_managed_fields) ---"
# Create first (will trigger CREATE audit)
MANIFEST=$(manifest t9-create <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-no-ssa-fields
  namespace: ${TEST_NS}
  labels:
    kustomize.toolkit.fluxcd.io/name: another-app
    kustomize.toolkit.fluxcd.io/namespace: flux-system
data:
  config: initial
YAML
)
run_kubectl apply -f "${MANIFEST}"
assert_success "T9-create" || true

# Update only the data field
MANIFEST=$(manifest t9-update <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-no-ssa-fields
  namespace: ${TEST_NS}
  labels:
    kustomize.toolkit.fluxcd.io/name: another-app
    kustomize.toolkit.fluxcd.io/namespace: flux-system
data:
  config: updated
YAML
)
watch_decision UPDATE allowed_no_flux_managed_fields
run_kubectl apply -f "${MANIFEST}"
assert_unflagged "T9: UPDATE with no SSA managedFields — no audit warning"

# Cleanup T9
kubectl delete configmap test-no-ssa-fields -n "${TEST_NS}" >/dev/null 2>&1 || true

# ---------------------------------------------------------------------------
# T10: Namespace teardown cascade delete — allowed_namespace_terminating
# Deleting a namespace makes the namespace-controller issue direct DELETEs on
# finalizer-free children, which never carry their own deletionTimestamp. The
# webhook must allow these (parent namespace terminating) instead of flagging
# denied_delete_flux_managed — under enforce mode a deny would wedge the
# namespace in Terminating. Exercises the list/watch RBAC needed by the
# cache-backed namespace lookup.
# ---------------------------------------------------------------------------
log ""
log "--- T10: namespace teardown cascade delete (allowed_namespace_terminating) ---"
kubectl delete namespace "${TEARDOWN_NS}" --wait=true >/dev/null 2>&1 || true
run_kubectl create namespace "${TEARDOWN_NS}"
assert_success "T10-create-namespace" || true
MANIFEST=$(manifest t10 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-teardown-child
  namespace: ${TEARDOWN_NS}
  labels:
    kustomize.toolkit.fluxcd.io/name: my-app
    kustomize.toolkit.fluxcd.io/namespace: flux-system
data:
  key: value
YAML
)
run_kubectl apply --server-side --force-conflicts --field-manager=kustomize-controller -f "${MANIFEST}"
assert_success "T10-setup-flux-ssa-apply" || true

# kubectl delete ns waits for finalization, so the cascade has completed on return.
watch_decision DELETE allowed_namespace_terminating
run_kubectl delete namespace "${TEARDOWN_NS}" --timeout=90s
if assert_success "T10-namespace-delete"; then
    sleep 3  # let webhook logs flush
    # Fetch logs from ALL replicas — the cascade DELETE may hit any pod.
    TEARDOWN_LOGS=$(kubectl logs -n "${WEBHOOK_NS}" \
        -l "${WEBHOOK_SELECTOR}" \
        -c "${WEBHOOK_CONTAINER}" --tail=-1 \
        --since-time="${START_TIME}" 2>/dev/null || true)
    # Only DELETEs matter here. The fixture's own CREATE is legitimately flagged
    # (denied_create_inventory_unavailable: the owning Kustomization does not
    # exist — the same behaviour T4 asserts), and matching it would fail this
    # test for the wrong reason.
    TEARDOWN_DELETES=$(grep "\"namespace\":\"${TEARDOWN_NS}\"" <<<"${TEARDOWN_LOGS}" \
        | grep "\"operation\":\"DELETE\"" || true)
    if [[ "${TEARDOWN_DELETES}" == *"would deny"* ]]; then
        fail "T10: cascade DELETE flagged as drift during namespace teardown"
        log "    logs: $(head -3 <<<"${TEARDOWN_DELETES}")"
    else
        pass "T10: namespace teardown — no would-deny for cascade deletes"
    fi

    # Positive proof that the cascade was actually OBSERVED and allowed. The
    # log grep above cannot provide it: allowed decisions log at V(1), which
    # the default log level suppresses, so in a healthy run the collection is
    # legitimately EMPTY — absence of "would deny" alone proves nothing. The
    # decision counter is the reliable evidence, measured across the teardown
    # so an earlier run against the same pods cannot stand in for this one.
    measure_decision
    if [[ "${DECISION_DELTA}" -gt 0 ]]; then
        pass "T10: cascade DELETEs counted as allowed_namespace_terminating (${DECISION_DELTA} across pods)"
    else
        fail "T10: no DELETE was counted as allowed_namespace_terminating on any pod — the cascade was never observed"
    fi
fi

# ---------------------------------------------------------------------------
# T11: DELETE a Flux-applied Namespace — denied_delete_flux_managed (audit)
# VWC rules carry Scope "*": cluster-scoped objects are selected too. A
# namespace applied by Flux (SSA fieldManager kustomize-controller) must not
# be manually deletable — the legitimate teardown path is removing it from
# Git so Flux prunes it as the owning reconciler.
# ---------------------------------------------------------------------------
log ""
log "--- T11: DELETE Flux-applied Namespace (denied_delete_flux_managed) ---"
kubectl delete namespace "${CS_NS}" --wait=true >/dev/null 2>&1 || true
MANIFEST=$(manifest t11 <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: ${CS_NS}
  labels:
    kustomize.toolkit.fluxcd.io/name: my-app
    kustomize.toolkit.fluxcd.io/namespace: flux-system
YAML
)
run_kubectl apply --server-side --force-conflicts --field-manager=kustomize-controller -f "${MANIFEST}"
assert_success "T11-setup-flux-ssa-namespace" || true
watch_decision DELETE denied_delete_flux_managed
run_kubectl delete namespace "${CS_NS}" --timeout=90s
assert_audited "T11: DELETE Flux-applied Namespace — audit warning present"

# ---------------------------------------------------------------------------
# T12: readiness is gated on the informer cache sync
#
# controller-runtime starts the webhook server BEFORE the caches, so a readiness
# check on the TLS listener alone reports Ready while every cache-backed lookup
# still fails — and those are fail-closed (namespace-terminating cascade, CREATE
# owner inventory, tenant service-account resolution). The manager therefore
# registers a second readyz check, "cache-sync".
#
# Proving the gate needs a cache that cannot sync, so this test revokes the
# webhook's list/watch on namespaces (keeping get, which is exactly the case the
# ClusterRole comment warns about: get alone breaks the informer). A restarted
# pod must then stay NOT Ready. Without the gate it would go Ready in seconds.
#
# Existing replicas keep serving throughout (minReplicas 3, PDB minAvailable 1),
# so the cluster is never left without an admission webhook.
# ---------------------------------------------------------------------------
log ""
log "--- T12: readiness gated on cache sync ---"

READY_POD=$(first_pod_with_ready "True") || true
if [[ -z "${READY_POD}" ]]; then
    fail "T12-precondition — no Ready webhook pod to probe"
else
    # T12a: in steady state both checks are registered and green.
    readyz_verbose "${READY_POD}"
    if [[ "${READYZ_CODE}" == "200" && "${READYZ_BODY}" == *"[+]cache-sync ok"* ]]; then
        pass "T12a: /readyz reports cache-sync ok in steady state"
    else
        fail "T12a: cache-sync not reported ok (HTTP ${READYZ_CODE})"
        log "    body: ${READYZ_BODY}"
    fi

    # T12b: with the namespace informer unable to list, a replacement pod must
    # not become Ready. One pod is deleted rather than doing a rollout
    # restart, so the replica count stays constant and the assertion never
    # depends on the node having room for a surge pod. That is not
    # hypothetical: when pods requested 2 CPU the surge pod stayed Pending,
    # so the rollout stalled for lack of capacity rather than lack of
    # readiness — and a Pending pod has no Ready condition for T12c to probe.
    NS_RULE_LINE=$(kubectl get clusterrole "${WEBHOOK_CLUSTERROLE}" \
        -o jsonpath='{range .rules[*]}{.resources}{"\n"}{end}' 2>/dev/null \
        | grep -n 'namespaces' | head -1 | cut -d: -f1) || true

    if [[ -z "${NS_RULE_LINE}" ]]; then
        fail "T12b-setup — could not locate the namespaces rule in ClusterRole/${WEBHOOK_CLUSTERROLE}"
    else
        NS_RULE_IDX=$((NS_RULE_LINE - 1))
        echo "${NS_RULE_IDX}" > "${NS_RULE_INDEX}"
        kubectl get clusterrole "${WEBHOOK_CLUSTERROLE}" \
            -o jsonpath="{.rules[${NS_RULE_IDX}].verbs}" > "${NS_VERBS_BACKUP}" 2>/dev/null

        BEFORE_PODS=$(webhook_pod_names)
        run_kubectl patch clusterrole "${WEBHOOK_CLUSTERROLE}" --type=json \
            -p "[{\"op\":\"replace\",\"path\":\"/rules/${NS_RULE_IDX}/verbs\",\"value\":[\"get\"]}]"

        if assert_success "T12b-revoke-namespace-list-watch"; then
            VICTIM=$(head -1 <<<"${BEFORE_PODS}")
            run_kubectl delete pod -n "${WEBHOOK_NS}" "${VICTIM}" --wait=true
            assert_success "T12b-delete-one-pod" || true

            # The replacement is whichever pod was not in the pre-delete set.
            NEW_POD=""
            for _ in $(seq 1 30); do
                NEW_POD=$(webhook_pod_names | grep -vxF "${BEFORE_PODS}" | head -1) || true
                if [[ -n "${NEW_POD}" ]]; then
                    break
                fi
                sleep 2
            done

            if [[ -z "${NEW_POD}" ]]; then
                fail "T12b — no replacement pod appeared after deleting ${VICTIM}"
            else
                log "    replacement pod: ${NEW_POD}"
                # It must come up (container running) but never report Ready.
                WENT_READY="no"
                for _ in $(seq 1 "${READY_GATE_SECONDS}"); do
                    if [[ "$(pod_ready "${NEW_POD}")" == "True" ]]; then
                        WENT_READY="yes"
                        break
                    fi
                    sleep 1
                done

                if [[ "${WENT_READY}" == "yes" ]]; then
                    fail "T12b: pod became Ready with an unsyncable cache — readiness is not gated on cache sync"
                else
                    pass "T12b: pod stays not-Ready while the namespace informer cannot sync"
                fi

                # T12c: pinpoint the cause — the TLS listener is up
                # (webhook-server ok) while cache-sync is red. That pairing is
                # the whole point; a bare "not Ready" could have any cause.
                readyz_verbose "${NEW_POD}"
                if [[ "${READYZ_BODY}" == *"[-]cache-sync failed"* &&
                    "${READYZ_BODY}" == *"[+]webhook-server ok"* ]]; then
                    pass "T12c: /readyz shows webhook-server ok but cache-sync failed"
                else
                    fail "T12c: expected webhook-server ok + cache-sync failed (HTTP ${READYZ_CODE})"
                    log "    body: ${READYZ_BODY}"
                fi
            fi
        fi

        # T12d: restoring the RBAC lets the blocked pod finish its sync.
        KUBECTL_RC=0
        KUBECTL_STDERR=$(restore_namespace_verbs 2>&1 >/dev/null) || KUBECTL_RC=$?
        assert_success "T12d-restore-clusterrole" || true
        : > "${NS_VERBS_BACKUP}"  # cleanup() no longer needs to restore

        RECOVERED="no"
        for _ in $(seq 1 120); do
            if [[ "$(pod_ready "${NEW_POD}")" == "True" ]]; then
                RECOVERED="yes"
                break
            fi
            sleep 1
        done
        if [[ "${RECOVERED}" == "yes" ]]; then
            pass "T12d: pod becomes Ready once namespace list/watch is restored"
        else
            fail "T12d: pod ${NEW_POD} did not become Ready after restoring the ClusterRole"
            kubectl get pods -n "${WEBHOOK_NS}" -l "${WEBHOOK_SELECTOR}" 2>&1 | while read -r line; do
                log "    ${line}"
            done
        fi
    fi
fi

# ---------------------------------------------------------------------------
# T13: an out-of-band VWC delete is auto-repaired with the safety defaults
#
# The controller watches Delete events on its VWC and re-applies it from
# scratch. Server-side apply of a MISSING object is authorized as a create, so
# this exercises the ClusterRole's `create` verb on
# validatingwebhookconfigurations — under real RBAC, which no other suite does
# (unit tests use an RBAC-free fake client, envtest runs as admin; a missing
# verb passed both and would only ever fail in production).
#
# The recreated object must carry failurePolicy Ignore: it starts without a
# caBundle, so anything else would fail closed cluster-wide until cert-manager
# has injected one. That injection is T13b: the controller re-applies the
# cert-manager.io/inject-ca-from annotation (--cert-manager-inject-ca-from,
# set by the overlays), and the proof that it worked is the webhook flagging a
# request again — the API server cannot call it without a valid caBundle.
#
# Runs last in the audit suite: for a few seconds the webhook sees nothing.
# ---------------------------------------------------------------------------
log ""
log "--- T13: out-of-band VWC delete is auto-repaired ---"
run_kubectl delete validatingwebhookconfiguration "${VWC_NAME}" --wait=true
if assert_success "T13-delete-vwc"; then
    RECREATED="no"
    for _ in $(seq 1 30); do
        T13_GROUPS=$(kubectl get validatingwebhookconfiguration "${VWC_NAME}" \
            -o jsonpath='{.webhooks[0].rules[0].apiGroups}' 2>/dev/null || true)
        if [[ "${T13_GROUPS}" == *"*"* ]]; then
            RECREATED="yes"
            break
        fi
        sleep 2
    done
    if [[ "${RECREATED}" == "no" ]]; then
        fail "T13: VWC was not recreated with rules within 60s of an out-of-band delete"
    else
        T13_FP=$(kubectl get validatingwebhookconfiguration "${VWC_NAME}" \
            -o jsonpath='{.webhooks[*].failurePolicy}')
        T13_NSSEL=$(kubectl get validatingwebhookconfiguration "${VWC_NAME}" \
            -o jsonpath='{.webhooks[0].namespaceSelector.matchExpressions[0].values}')
        if [[ "${T13_FP}" == "Ignore Ignore" && "${T13_NSSEL}" == *"kube-system"* ]]; then
            pass "T13: deleted VWC is recreated with fail-open safety defaults"
        else
            fail "T13: recreated VWC lacks the safety defaults (failurePolicy='${T13_FP}', nsSelector='${T13_NSSEL}')"
        fi

        if wait_until_flagging "${TEST_NS}"; then
            pass "T13b: the recreated VWC gets its caBundle back and the webhook answers again"
        else
            fail "T13b: the webhook flagged nothing within 60s of the VWC being recreated"
            log "    caBundle lengths: $(kubectl get validatingwebhookconfiguration "${VWC_NAME}" \
                -o jsonpath='{range .webhooks[*]}{.clientConfig.caBundle}{"\n"}{end}' | awk '{printf "%d ", length($0)}')"
        fi
    fi
fi

# ---------------------------------------------------------------------------
# Summary
# ---------------------------------------------------------------------------
log ""
log "=========================================="
log "Test Results: ${PASS} passed, ${FAIL} failed, ${TOTAL} total"
log "=========================================="

if [[ "${FAIL}" -gt 0 ]]; then
    log "SOME TESTS FAILED"
    exit 1
fi

log "ALL TESTS PASSED"
