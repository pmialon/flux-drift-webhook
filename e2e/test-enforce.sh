#!/usr/bin/env bash
# Enforce-mode tests for flux-drift-webhook.
#
# test-webhook.sh runs the webhook in audit-only mode, where every decision is
# reported as a warning and nothing is ever refused. This script is the other
# half: it runs against a webhook with --audit-only=false and asserts that the
# API server actually REJECTS the requests that should be blocked.
#
# It also needs real Flux CRDs. Several decision paths are driven by the owning
# Kustomization's .status.inventory, and on a cluster without Flux they can only
# ever fail closed on an unreadable owner — which proves nothing about the
# inventory logic itself.
#
# Fixtures use suspended Kustomizations with a hand-written .status.inventory.
# The webhook only ever reads that field, so how it got there is irrelevant, and
# suspending keeps kustomize-controller from reconciling it away. That avoids
# needing a Git or OCI source, keeping the suite offline.
#
# Every assertion names the decision it expects, not just the outcome: a refusal
# must carry that decision's message (assert_denied), an allow must show up in
# that decision's counter (assert_allowed, read from every pod's /metrics). See
# lib.sh for why the outcome alone is not enough.
#
# Prerequisites:
#   - kubectl pointing at a kind cluster (E2E_ALLOW_NON_KIND=true for any other)
#   - curl and kustomize on the host
#   - Webhook deployed in flux-system with --audit-only=false and without
#     --allow-dry-run: the probe run before the first test and E21 are
#     server-side dry-runs that must be refused
#   - Flux CRDs installed (kustomizations.kustomize.toolkit.fluxcd.io)
#
# Usage: bash e2e/test-enforce.sh
set -euo pipefail

# ---------------------------------------------------------------------------
# Configuration
# ---------------------------------------------------------------------------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source-path=SCRIPTDIR source=lib.sh
source "${SCRIPT_DIR}/lib.sh"

TEST_NS="drift-enforce-test"
OWNER_NAME="e2e-app"
OTHER_OWNER_NAME="e2e-other"
HELM_OWNER_NAME="e2e-helm-app"
DENIALS_METRIC="flux_drift_webhook_denials_total"
CONFLICTS_METRIC="flux_drift_webhook_ownership_conflicts_total"

cleanup() {
    kubectl delete namespace "${TEST_NS}" --wait=false >/dev/null 2>&1 || true
    kubectl delete namespace "${TEST_NS}-squat" --wait=false >/dev/null 2>&1 || true
    kubectl delete kustomization "${OWNER_NAME}" -n "${WEBHOOK_NS}" --wait=false >/dev/null 2>&1 || true
    kubectl delete helmrelease "${HELM_OWNER_NAME}" -n "${WEBHOOK_NS}" --wait=false >/dev/null 2>&1 || true
    cleanup_common
}

# set_owner_ignore replaces .spec.ignore on the owning Kustomization ("null"
# removes it) and gives the webhook's cache a moment to see the change.
set_owner_ignore() {
    kubectl patch kustomization "${OWNER_NAME}" -n "${WEBHOOK_NS}" --type=merge \
        -p "{\"spec\":{\"ignore\":$1}}" >/dev/null
    sleep 3
}

# ---------------------------------------------------------------------------
# Setup
# ---------------------------------------------------------------------------
# Until the context is pinned the trap must not touch the cluster: a refusal
# to run against it would otherwise end with cleanup() deleting things on it.
trap cleanup_common EXIT
require_tools kubectl kustomize curl
pin_kube_context
trap cleanup EXIT

log "=========================================="
log "flux-drift-webhook enforce-mode tests"
log "=========================================="

if ! kubectl get crd kustomizations.kustomize.toolkit.fluxcd.io >/dev/null 2>&1; then
    log "ERROR: Flux CRDs not found — install Flux first (e2e/run-e2e.sh does this)"
    exit 1
fi

AUDIT_ARG=$(kubectl get deploy flux-drift-webhook -n "${WEBHOOK_NS}" \
    -o jsonpath='{.spec.template.spec.containers[0].args}' 2>/dev/null | grep -o "audit-only=true" || true)
if [[ -n "${AUDIT_ARG}" ]]; then
    log "ERROR: the webhook is running with --audit-only=true; these tests need enforce mode"
    exit 1
fi

# The Deployment spec saying "enforce" is not enough. `kubectl rollout status`
# returns once the new ReplicaSet is available, but pods from the old one can
# still be terminating and still be in the Service endpoints — and an audit-mode
# pod allows everything, so a request served by one looks exactly like a webhook
# that fails to block. Wait until every live pod runs the enforce config.
log "Waiting for every webhook pod to serve the enforce config..."
ENFORCING="no"
for _ in $(seq 1 60); do
    PODS=$(kubectl get pods -n "${WEBHOOK_NS}" -l "${WEBHOOK_SELECTOR}" \
        -o jsonpath='{range .items[*]}{.spec.containers[0].args}{"|"}{range .status.conditions[?(@.type=="Ready")]}{.status}{end}{"\n"}{end}' 2>/dev/null || true)
    TOTAL_PODS=$(echo "${PODS}" | grep -c . || true)
    STALE=$(echo "${PODS}" | grep -c "audit-only=true" || true)
    NOT_READY=$(echo "${PODS}" | grep -cv "|True$" || true)
    if [[ "${TOTAL_PODS}" -gt 0 && "${STALE}" -eq 0 && "${NOT_READY}" -eq 0 ]]; then
        ENFORCING="yes"
        break
    fi
    sleep 2
done
if [[ "${ENFORCING}" != "yes" ]]; then
    log "ERROR: webhook pods did not converge on the enforce config"
    kubectl get pods -n "${WEBHOOK_NS}" -l "${WEBHOOK_SELECTOR}"
    exit 1
fi

kubectl delete namespace "${TEST_NS}" --wait=true >/dev/null 2>&1 || true
kubectl create namespace "${TEST_NS}" >/dev/null

# Pod readiness is not the API server being able to call the webhook.
if ! wait_until_enforcing "${TEST_NS}"; then
    log "ERROR: the webhook does not refuse anything in ${TEST_NS}"
    log "    last attempt: rc=${KUBECTL_RC} stderr=${KUBECTL_STDERR}"
    exit 1
fi

FLUX_LABELS='
    kustomize.toolkit.fluxcd.io/name: '"${OWNER_NAME}"'
    kustomize.toolkit.fluxcd.io/namespace: '"${WEBHOOK_NS}"

# The owning Kustomization. Suspended so kustomize-controller leaves the status
# we write alone; it has no source, so it could not reconcile anyway.
MANIFEST=$(manifest owner <<YAML
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: ${OWNER_NAME}
  namespace: ${WEBHOOK_NS}
spec:
  interval: 1h
  suspend: true
  path: ./
  prune: true
  sourceRef:
    kind: GitRepository
    name: does-not-exist
YAML
)
kubectl apply -f "${MANIFEST}" >/dev/null

# .status.inventory declares one ConfigMap and one cluster-scoped Namespace as Flux-managed.
# The id format is <namespace>_<name>_<group>_<kind>; cluster-scoped kinds (incl. Namespace)
# have an empty namespace segment, hence "_<name>__Namespace".
kubectl patch kustomization "${OWNER_NAME}" -n "${WEBHOOK_NS}" \
    --subresource=status --type=merge \
    -p "{\"status\":{\"inventory\":{\"entries\":[{\"id\":\"${TEST_NS}_managed-cm__ConfigMap\",\"v\":\"v1\"},{\"id\":\"_${TEST_NS}-squat__Namespace\",\"v\":\"v1\"}]}}}" >/dev/null

log "Owner Kustomization ${WEBHOOK_NS}/${OWNER_NAME} ready, inventory declares ${TEST_NS}/managed-cm"

# The protected object, applied exactly as Flux applies it: server-side, with the
# kustomize-controller field manager, AS the kustomize-controller service
# account. The identity matters as much as the field manager — its id is in the
# inventory, so any other actor creating it is refused (that is E3).
FLUX_SA="--as=system:serviceaccount:flux-system:kustomize-controller"
MANIFEST=$(manifest managed <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: managed-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
data:
  managed: "from-git"
YAML
)
if ! kubectl apply --server-side --field-manager=kustomize-controller ${FLUX_SA} -f "${MANIFEST}" >/dev/null 2>"${TMPDIR_TEST}/setup.err"; then
    log "ERROR: could not create the Flux-applied fixture"
    log "    $(cat "${TMPDIR_TEST}/setup.err")"
    exit 1
fi
log "Flux-applied ConfigMap ${TEST_NS}/managed-cm created (as kustomize-controller)"

# ---------------------------------------------------------------------------
# E1: UPDATE of a Flux-managed field is refused
# ---------------------------------------------------------------------------
log ""
log "--- E1: UPDATE a Flux-managed field (denied_update_flux_managed_fields) ---"
MANIFEST=$(manifest e1 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: managed-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
data:
  managed: "hand-edited"
YAML
)
run_kubectl apply -f "${MANIFEST}"
assert_denied "E1: manual edit of a Flux-owned field is blocked" "cannot modify Flux-managed fields"

# ---------------------------------------------------------------------------
# E2: DELETE of a Flux-applied resource is refused
# ---------------------------------------------------------------------------
log ""
log "--- E2: DELETE a Flux-applied resource (denied_delete_flux_managed) ---"
run_kubectl delete configmap managed-cm -n "${TEST_NS}"
assert_denied "E2: manual delete of a Flux-applied resource is blocked" "cannot delete Flux-managed resource"

# ---------------------------------------------------------------------------
# E3: CREATE squatting on an id declared in the inventory is refused
#
# Only reachable with a readable owner: without Flux the owner lookup fails and
# the request is refused as denied_create_inventory_unavailable instead, which
# says nothing about the inventory veto. Both messages mention the "Flux
# inventory", hence the longer fragment.
# ---------------------------------------------------------------------------
log ""
log "--- E3: CREATE an id declared in the owner inventory (denied_create_flux_labels) ---"
kubectl delete configmap managed-cm -n "${TEST_NS}" ${FLUX_SA} >/dev/null
MANIFEST=$(manifest e3 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: managed-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
data:
  squatted: "yes"
YAML
)
run_kubectl apply -f "${MANIFEST}"
assert_denied "E3: squatting an inventory-declared id is blocked" "declared in the Flux inventory"

# ---------------------------------------------------------------------------
# E4: CREATE of an id absent from the inventory is allowed
#
# The derived-object case: an operator generates a child that inherits its
# parent's Flux labels. Before Flux was installed this could only fail closed.
# ---------------------------------------------------------------------------
log ""
log "--- E4: CREATE an id absent from the inventory (allowed_not_in_owner_inventory) ---"
MANIFEST=$(manifest e4 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: derived-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
data:
  derived: "yes"
YAML
)
watch_decision CREATE allowed_not_in_owner_inventory
run_kubectl apply -f "${MANIFEST}"
assert_allowed "E4: an object outside the inventory is allowed (derived resource)"

# ---------------------------------------------------------------------------
# E5: the owning Flux controller is not blocked
#
# managed-cm is gone since E3, so this is Flux creating an inventory-declared
# id — the one request E3 shows nobody else may make.
# ---------------------------------------------------------------------------
log ""
log "--- E5: the owning Flux controller may still reconcile (allowed_owning_flux_controller) ---"
MANIFEST=$(manifest e5 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: managed-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
data:
  managed: "reconciled-by-flux"
YAML
)
watch_decision CREATE allowed_owning_flux_controller
run_kubectl apply --server-side --force-conflicts --field-manager=kustomize-controller \
    ${FLUX_SA} -f "${MANIFEST}"
assert_allowed "E5: kustomize-controller reconciles its own resource"

# ---------------------------------------------------------------------------
# E6: the bypass annotation, applied via Flux, releases the object
#
# Same edit as E1, on the same object: the annotation is the only difference.
# ---------------------------------------------------------------------------
log ""
log "--- E6: bypass annotation applied by Flux (allowed_bypass_annotation) ---"
MANIFEST=$(manifest e6-setup <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: managed-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
  annotations:
    fluxcd.io/drift-prevention-bypass: disabled
data:
  managed: "reconciled-by-flux"
YAML
)
kubectl apply --server-side --force-conflicts --field-manager=kustomize-controller \
    ${FLUX_SA} -f "${MANIFEST}" >/dev/null

MANIFEST=$(manifest e6 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: managed-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
  annotations:
    fluxcd.io/drift-prevention-bypass: disabled
data:
  managed: "hand-edited-with-bypass"
YAML
)
watch_decision UPDATE allowed_bypass_annotation
run_kubectl apply -f "${MANIFEST}"
assert_allowed "E6: a bypass annotation applied via Flux lets a manual edit through"

# ---------------------------------------------------------------------------
# E7: a non-Flux actor cannot introduce the bypass annotation itself
# ---------------------------------------------------------------------------
log ""
log "--- E7: introducing the bypass annotation by hand (denied_bypass_annotation_added) ---"
MANIFEST=$(manifest e7-setup <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: guarded-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
data:
  managed: "from-git"
YAML
)
kubectl apply --server-side --field-manager=kustomize-controller \
    ${FLUX_SA} -f "${MANIFEST}" >/dev/null

MANIFEST=$(manifest e7 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: guarded-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
  annotations:
    fluxcd.io/drift-prevention-bypass: disabled
data:
  managed: "from-git"
YAML
)
run_kubectl apply -f "${MANIFEST}"
assert_denied "E7: adding the bypass annotation by hand is blocked" \
    "fluxcd.io/drift-prevention-bypass must not be added by hand"

# ---------------------------------------------------------------------------
# E8: fields the owner excludes via .spec.ignore are waived
#
# The rule is removed again afterwards: left on the shared owner it would waive
# every later /data edit, whatever that later test means to exercise.
# ---------------------------------------------------------------------------
log ""
log "--- E8: .spec.ignore waiver (allowed_drift_ignored_field) ---"
set_owner_ignore '[{"paths":["/data"]}]'
MANIFEST=$(manifest e8 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: guarded-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
data:
  managed: "edited-but-ignored"
YAML
)
watch_decision UPDATE allowed_drift_ignored_field
run_kubectl apply -f "${MANIFEST}"
assert_allowed "E8: an edit to a path the owner ignores is allowed"
set_owner_ignore null

# ---------------------------------------------------------------------------
# podinfo: a real workload rather than a ConfigMap
#
# podinfo ships a Deployment with no .spec.replicas plus an HPA, which is
# exactly the shape the README prescribes for the field-level case: Flux owns
# .spec.template, an autoscaler owns .spec.replicas. Applied as
# kustomize-controller via SSA, which is how Flux itself applies.
# ---------------------------------------------------------------------------
log ""
log "--- Deploying podinfo as Flux ---"
if ! kustomize build "${SCRIPT_DIR}/podinfo-flux" \
    | kubectl apply --server-side --field-manager=kustomize-controller ${FLUX_SA} -f - \
      >/dev/null 2>"${TMPDIR_TEST}/podinfo.err"; then
    log "ERROR: could not deploy podinfo as kustomize-controller"
    log "    $(cat "${TMPDIR_TEST}/podinfo.err")"
    exit 1
fi
log "podinfo Deployment/Service/HPA applied (fieldManager kustomize-controller)"

# ---------------------------------------------------------------------------
# E9: the canonical drift — changing the image of a Flux-managed Deployment
# ---------------------------------------------------------------------------
log ""
log "--- E9: kubectl set image on a Flux-managed Deployment (denied_update_flux_managed_fields) ---"
run_kubectl set image deployment/podinfo -n "${TEST_NS}" podinfod=ghcr.io/stefanprodan/podinfo:6.0.0
assert_denied "E9: changing a Flux-managed container image is blocked" "cannot modify Flux-managed fields"

# ---------------------------------------------------------------------------
# E10: the headline field-level case. Flux never declared .spec.replicas, so it
# does not own it and an autoscaler may write it. This is the README's central
# promise and nothing exercised it end to end before.
# ---------------------------------------------------------------------------
log ""
log "--- E10: writing .spec.replicas, which Flux does not own (allowed_no_field_conflict) ---"
watch_decision UPDATE allowed_no_field_conflict
run_kubectl patch deployment podinfo -n "${TEST_NS}" --type=merge -p '{"spec":{"replicas":3}}'
assert_allowed "E10: an autoscaler-style replicas update is allowed"

# ---------------------------------------------------------------------------
# E11: the same change through the scale sub-resource, which is what an HPA
# actually uses. The webhook rule selects "*", "*/status" and "*/finalize":
# scale is not among them, so the API server never calls the webhook — the
# handler's allowed_subresource is the decision it would have recorded.
# ---------------------------------------------------------------------------
log ""
log "--- E11: scale sub-resource, the path a real HPA uses (not intercepted) ---"
watch_decision UPDATE allowed_subresource
run_kubectl scale deployment/podinfo -n "${TEST_NS}" --replicas=2
assert_not_intercepted "E11: scaling via the scale sub-resource does not reach the webhook"

# ---------------------------------------------------------------------------
# E12/E13: ownership is per key, not per map. Both patches write into
# .spec.template.metadata.annotations, and only one is refused — the difference
# is whether Flux declared that particular key. Getting this wrong in either
# direction is a real failure mode: too coarse and every sidecar annotation is
# blocked, too fine and drift on a Flux-declared value slips through.
# ---------------------------------------------------------------------------
log ""
log "--- E12: adding an annotation key Flux never declared (allowed_no_field_conflict) ---"
watch_decision UPDATE allowed_no_field_conflict
run_kubectl patch deployment podinfo -n "${TEST_NS}" --type=merge \
    -p '{"spec":{"template":{"metadata":{"annotations":{"hand-edited":"true"}}}}}'
assert_allowed "E12: a new annotation key Flux does not own is allowed"

log ""
log "--- E13: changing an annotation key Flux DID declare (denied_update_flux_managed_fields) ---"
# podinfo declares prometheus.io/port: "9797" in .spec.template.metadata.annotations.
run_kubectl patch deployment podinfo -n "${TEST_NS}" --type=merge \
    -p '{"spec":{"template":{"metadata":{"annotations":{"prometheus.io/port":"1234"}}}}}'
assert_denied "E13: changing a Flux-declared annotation is blocked" "cannot modify Flux-managed fields"


# ===========================================================================
# H1-H4: the HelmRelease/helm-controller half of E1-E4
#
# Every fixture above uses Kustomization labels and the kustomize-controller
# identity. The helm paths hardcode the owner GVK (helm.toolkit.fluxcd.io/v2)
# and match the helm-controller field manager by name — neither of which ever
# met a REAL HelmRelease CRD or apiserver-written managedFields before this
# block. A wrong hardcoded API version would disable the entire helm side
# silently.
# ===========================================================================
log ""
log "=== HelmRelease half (helm-controller identity, helm labels) ==="

if ! kubectl get crd helmreleases.helm.toolkit.fluxcd.io >/dev/null 2>&1; then
    log "ERROR: HelmRelease CRD not found — install Flux first (e2e/run-e2e.sh does this)"
    exit 1
fi

HELM_LABELS='
    helm.toolkit.fluxcd.io/name: '"${HELM_OWNER_NAME}"'
    helm.toolkit.fluxcd.io/namespace: '"${WEBHOOK_NS}"

# The owning HelmRelease: suspended, sourceless — same offline pattern as the
# Kustomization fixture. Only .status.inventory is ever read by the webhook.
MANIFEST=$(manifest helm-owner <<YAML
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: ${HELM_OWNER_NAME}
  namespace: ${WEBHOOK_NS}
spec:
  interval: 1h
  suspend: true
  driftDetection:
    mode: enabled
    ignore:
      - paths:
          - /data/ignored
  chart:
    spec:
      chart: does-not-exist
      sourceRef:
        kind: HelmRepository
        name: does-not-exist
YAML
)
kubectl apply -f "${MANIFEST}" >/dev/null
kubectl patch helmrelease "${HELM_OWNER_NAME}" -n "${WEBHOOK_NS}" \
    --subresource=status --type=merge \
    -p "{\"status\":{\"inventory\":{\"entries\":[{\"id\":\"${TEST_NS}_helm-managed-cm__ConfigMap\",\"v\":\"v1\"}]}}}" >/dev/null
log "Owner HelmRelease ${WEBHOOK_NS}/${HELM_OWNER_NAME} ready, inventory declares ${TEST_NS}/helm-managed-cm"

HELM_SA="--as=system:serviceaccount:flux-system:helm-controller"
MANIFEST=$(manifest helm-managed <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: helm-managed-cm
  namespace: ${TEST_NS}
  labels:${HELM_LABELS}
data:
  managed: "from-chart"
  ignored: "from-chart"
YAML
)
if ! kubectl apply --server-side --field-manager=helm-controller ${HELM_SA} -f "${MANIFEST}" >/dev/null 2>"${TMPDIR_TEST}/helm-setup.err"; then
    log "ERROR: could not create the helm-applied fixture"
    log "    $(cat "${TMPDIR_TEST}/helm-setup.err")"
    exit 1
fi
log "helm-applied ConfigMap ${TEST_NS}/helm-managed-cm created (as helm-controller)"

log ""
log "--- H1: UPDATE a helm-managed field (denied_update_flux_managed_fields) ---"
MANIFEST=$(manifest h1 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: helm-managed-cm
  namespace: ${TEST_NS}
  labels:${HELM_LABELS}
data:
  managed: "hand-edited"
YAML
)
run_kubectl apply -f "${MANIFEST}"
assert_denied "H1: manual edit of a helm-owned field is blocked" "cannot modify Flux-managed fields"

log ""
log "--- H2: DELETE a helm-applied resource (denied_delete_flux_managed) ---"
run_kubectl delete configmap helm-managed-cm -n "${TEST_NS}"
assert_denied "H2: manual delete of a helm-applied resource is blocked" "cannot delete Flux-managed resource"

log ""
log "--- H3: CREATE an id declared in the HelmRelease inventory (denied_create_flux_labels) ---"
kubectl delete configmap helm-managed-cm -n "${TEST_NS}" ${HELM_SA} >/dev/null
MANIFEST=$(manifest h3 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: helm-managed-cm
  namespace: ${TEST_NS}
  labels:${HELM_LABELS}
data:
  squatted: "yes"
YAML
)
run_kubectl apply -f "${MANIFEST}"
assert_denied "H3: squatting a HelmRelease-inventory id is blocked" "declared in the Flux inventory"

log ""
log "--- H4: CREATE an id absent from the HelmRelease inventory (allowed_not_in_owner_inventory) ---"
MANIFEST=$(manifest h4 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: helm-derived-cm
  namespace: ${TEST_NS}
  labels:${HELM_LABELS}
data:
  derived: "yes"
YAML
)
watch_decision CREATE allowed_not_in_owner_inventory
run_kubectl apply -f "${MANIFEST}"
assert_allowed "H4: an object outside the HelmRelease inventory is allowed (derived resource)"

log ""
log "--- H5: HelmRelease .spec.driftDetection.ignore waives /data/ignored (allowed_drift_ignored_field) ---"
# Re-create helm-managed-cm as helm-controller (deleted in H3) and verify the ignored key can be edited.
MANIFEST=$(manifest h5-setup <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: helm-managed-cm
  namespace: ${TEST_NS}
  labels:${HELM_LABELS}
data:
  managed: "from-chart"
  ignored: "from-chart"
YAML
)
kubectl apply --server-side --field-manager=helm-controller ${HELM_SA} -f "${MANIFEST}" >/dev/null
watch_decision UPDATE allowed_drift_ignored_field
run_kubectl patch configmap helm-managed-cm -n "${TEST_NS}" --type=merge \
    -p '{"data":{"ignored":"hand-edited"}}'
assert_allowed "H5: HelmRelease.spec.driftDetection.ignore waives edit to /data/ignored"

log ""
log "--- E14: reconcile: disabled introduced by hand is blocked; already present, it waives ---"
MANIFEST=$(manifest e14-setup <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: reconcile-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
    tier: from-git
data:
  key: "from-git"
YAML
)
kubectl apply --server-side --field-manager=kustomize-controller ${FLUX_SA} -f "${MANIFEST}" >/dev/null
run_kubectl annotate configmap reconcile-cm -n "${TEST_NS}" kustomize.toolkit.fluxcd.io/reconcile=disabled
assert_denied "E14a: human introducing reconcile:disabled is blocked" \
    "kustomize.toolkit.fluxcd.io/reconcile must not be added by hand"

# The edit targets a label Flux declared: without the annotation it is refused
# like E1, so the annotation is what lets it through.
kubectl annotate configmap reconcile-cm -n "${TEST_NS}" kustomize.toolkit.fluxcd.io/reconcile=disabled ${FLUX_SA} >/dev/null
watch_decision UPDATE allowed_reconcile_disabled
run_kubectl label configmap reconcile-cm -n "${TEST_NS}" tier=hand-edited --overwrite
assert_allowed "E14b: reconcile:disabled already on the object allows a manual edit"

log ""
log "--- E15: non-Flux SSA fieldManager spoofing on CREATE is blocked (denied_managed_fields_tampered) ---"
MANIFEST=$(manifest e15 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: spoofed-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
data:
  key: "spoofed"
YAML
)
run_kubectl apply --server-side --field-manager=kustomize-controller -f "${MANIFEST}"
assert_denied "E15: non-Flux CREATE spoofing kustomize-controller fieldManager is blocked" \
    "cannot spoof Flux SSA fieldManager on resource creation"

log ""
log "--- E16: cluster-scoped Namespace squat declared in inventory is blocked (denied_create_flux_labels) ---"
MANIFEST=$(manifest e16 <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: ${TEST_NS}-squat
  labels:${FLUX_LABELS}
YAML
)
run_kubectl apply -f "${MANIFEST}"
assert_denied "E16: squatting a Flux-inventory cluster-scoped Namespace is blocked" "declared in the Flux inventory"

# ---------------------------------------------------------------------------
# E17: Flux's own opt-out markers cannot be added by hand, in any form Flux reads
# ---------------------------------------------------------------------------
log ""
log "--- E17: Flux opt-out markers added by hand (denied_bypass_annotation_added) ---"
MANIFEST=$(manifest e17-setup <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: marker-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
data:
  key: "from-git"
YAML
)
kubectl apply --server-side --field-manager=kustomize-controller ${FLUX_SA} -f "${MANIFEST}" >/dev/null
# Flux matches its markers on labels as well as annotations and compares the
# value case-insensitively. None of these writes touches a Flux-managed field.
run_kubectl label configmap marker-cm -n "${TEST_NS}" kustomize.toolkit.fluxcd.io/reconcile=Disabled
assert_denied "E17a: the reconcile marker as a label, in another casing, is blocked" \
    "kustomize.toolkit.fluxcd.io/reconcile must not be added by hand"
run_kubectl annotate configmap marker-cm -n "${TEST_NS}" kustomize.toolkit.fluxcd.io/ssa=Ignore
assert_denied "E17b: ssa: Ignore is blocked" \
    "kustomize.toolkit.fluxcd.io/ssa must not be added by hand"
run_kubectl annotate configmap marker-cm -n "${TEST_NS}" kustomize.toolkit.fluxcd.io/prune=disabled
assert_denied "E17c: prune: disabled is blocked" \
    "kustomize.toolkit.fluxcd.io/prune must not be added by hand"
run_kubectl annotate configmap helm-managed-cm -n "${TEST_NS}" helm.toolkit.fluxcd.io/driftDetection=disabled
assert_denied "E17d: driftDetection: disabled on a helm-applied object is blocked" \
    "helm.toolkit.fluxcd.io/driftDetection must not be added by hand"
# Helm reads this one on the live object and then leaves it behind on upgrade,
# rollback and uninstall.
run_kubectl annotate configmap helm-managed-cm -n "${TEST_NS}" helm.sh/resource-policy=Keep
assert_denied "E17e: Helm's resource-policy: keep on a helm-applied object is blocked" \
    "helm.sh/resource-policy must not be added by hand"

# ---------------------------------------------------------------------------
# E18: naming a new owner would hand the object to the garbage collector
# ---------------------------------------------------------------------------
log ""
log "--- E18: ownerReference added by hand (denied_owner_reference_added) ---"
# The owner does not exist: the garbage collector deletes such a dependent within
# seconds, under an identity the DELETE check lets through.
run_kubectl patch configmap marker-cm -n "${TEST_NS}" --type=merge \
    -p '{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"ConfigMap","name":"does-not-exist","uid":"00000000-0000-0000-0000-000000000000"}]}}'
assert_denied "E18a: adding an ownerReference to a Flux-applied object is blocked" \
    "cannot add an ownerReference to a Flux-managed resource"

# The owning Kustomization can waive it, with that exact pointer. The owner named
# here exists, so the garbage collector leaves the object alone.
set_owner_ignore '[{"paths":["/metadata/ownerReferences"]}]'
kubectl create configmap marker-owner -n "${TEST_NS}" >/dev/null
OWNER_UID=$(kubectl get configmap marker-owner -n "${TEST_NS}" -o jsonpath='{.metadata.uid}')
watch_decision UPDATE allowed_drift_ignored_field
run_kubectl patch configmap marker-cm -n "${TEST_NS}" --type=merge \
    -p "{\"metadata\":{\"ownerReferences\":[{\"apiVersion\":\"v1\",\"kind\":\"ConfigMap\",\"name\":\"marker-owner\",\"uid\":\"${OWNER_UID}\"}]}}"
assert_allowed "E18b: /metadata/ownerReferences in the owner's .spec.ignore waives it"
set_owner_ignore null

# ---------------------------------------------------------------------------
# E19: Flux's managedFields entry is what the field check reads, so it cannot
# be forged, grown or dropped by anyone else. None of the three requests below
# changes a value Flux manages — the field check alone lets all of them through.
# ---------------------------------------------------------------------------
log ""
log "--- E19: managedFields tampering on UPDATE (denied_managed_fields_tampered) ---"
MANIFEST=$(manifest e19-setup <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: protected-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
    tier: from-git
data:
  key: "from-git"
YAML
)
kubectl apply --server-side --field-manager=kustomize-controller ${FLUX_SA} -f "${MANIFEST}" >/dev/null

# derived-cm (E4) carries Flux labels but no Flux field manager. Applying it
# under Flux's manager name would make it look Flux-applied after the fact.
MANIFEST=$(manifest e19a <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: derived-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
data:
  derived: "yes"
YAML
)
run_kubectl apply --server-side --force-conflicts --field-manager=kustomize-controller -f "${MANIFEST}"
assert_denied "E19a: forging a Flux fieldManager onto an existing object is blocked" \
    'cannot spoof Flux SSA fieldManager "kustomize-controller"'

# Same manager name on an object Flux did apply, declaring one more key: Flux's
# entry would grow to cover a field Git never declared.
MANIFEST=$(manifest e19b <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: protected-cm
  namespace: ${TEST_NS}
  labels:${FLUX_LABELS}
    tier: from-git
data:
  key: "from-git"
  smuggled: "by-hand"
YAML
)
run_kubectl apply --server-side --force-conflicts --field-manager=kustomize-controller -f "${MANIFEST}"
assert_denied "E19b: growing Flux's field ownership by hand is blocked" \
    "cannot expand Flux SSA field ownership"

# A list holding one empty entry is how the API server is asked to drop every
# managedFields entry. With Flux's entry gone the object would count as never
# applied by Flux, and every later edit or delete would be allowed.
run_kubectl patch configmap protected-cm -n "${TEST_NS}" --type=merge \
    -p '{"metadata":{"managedFields":[{}]}}'
assert_denied "E19c: wiping managedFields is blocked" "cannot release Flux field ownership"

# ---------------------------------------------------------------------------
# E20: two Flux owners fighting over one object
#
# kustomize-controller re-applies protected-cm with labels naming another
# Kustomization — what happens when two Kustomizations declare the same object.
# The request comes from a Flux identity, so only the ownership check stands in
# the way; the refusal must also be counted, with both owners named.
# ---------------------------------------------------------------------------
log ""
log "--- E20: Flux owner labels flipped by another reconciler (denied_wrong_flux_controller) ---"
MANIFEST=$(manifest e20 <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: protected-cm
  namespace: ${TEST_NS}
  labels:
    kustomize.toolkit.fluxcd.io/name: ${OTHER_OWNER_NAME}
    kustomize.toolkit.fluxcd.io/namespace: ${WEBHOOK_NS}
    tier: from-git
data:
  key: "from-git"
YAML
)
CONFLICT_PAIR=(
    'kind="ConfigMap"'
    "previous_owner=\"${WEBHOOK_NS}/${OWNER_NAME}\""
    "new_owner=\"${WEBHOOK_NS}/${OTHER_OWNER_NAME}\""
)
snapshot_metrics e20-before
run_kubectl apply --server-side --force-conflicts --field-manager=kustomize-controller \
    ${FLUX_SA} -f "${MANIFEST}"
assert_denied "E20a: a second Flux owner taking over the object is blocked" "Flux controller mismatch"
snapshot_metrics e20-after
CONFLICTS=$(($(counter e20-after "${CONFLICTS_METRIC}" "${CONFLICT_PAIR[@]}") - $(counter e20-before "${CONFLICTS_METRIC}" "${CONFLICT_PAIR[@]}")))
if [[ "${CONFLICTS}" -eq 1 ]]; then
    pass "E20b: the conflict is counted once, naming ${OWNER_NAME} and ${OTHER_OWNER_NAME}"
else
    fail "E20b: ownership_conflicts_total for ${OWNER_NAME} -> ${OTHER_OWNER_NAME} moved by ${CONFLICTS}, expected 1"
fi

# ---------------------------------------------------------------------------
# E21: a server-side dry-run is refused like the real request, but is not a
# denial as far as the alert counters are concerned (`kubectl diff` on a
# drifted object must not page anyone).
#
# The real request that follows is the control: it shows the denial counter
# does move for this very edit, so "did not move" above is not an accident of
# reading the wrong series.
# ---------------------------------------------------------------------------
log ""
log "--- E21: server-side dry-run of a refused edit (denied_update_flux_managed_fields) ---"
DENIED_UPDATE=('operation="UPDATE"' 'decision="denied_update_flux_managed_fields"')
DENIED_CONFIGMAP=('operation="UPDATE"' 'kind="ConfigMap"')
snapshot_metrics e21-before
run_kubectl label configmap protected-cm -n "${TEST_NS}" tier=hand-edited --overwrite --dry-run=server
assert_denied "E21a: a server-side dry-run of a Flux-managed edit is refused" "cannot modify Flux-managed fields"
snapshot_metrics e21-dry-run
run_kubectl label configmap protected-cm -n "${TEST_NS}" tier=hand-edited --overwrite
assert_denied "E21 control: the same edit without dry-run is refused" "cannot modify Flux-managed fields"
snapshot_metrics e21-real

DRY_RUN_REQUESTS=$(($(counter e21-dry-run "${REQUESTS_METRIC}" "${DENIED_UPDATE[@]}") - $(counter e21-before "${REQUESTS_METRIC}" "${DENIED_UPDATE[@]}")))
DRY_RUN_DENIALS=$(($(counter e21-dry-run "${DENIALS_METRIC}" "${DENIED_CONFIGMAP[@]}") - $(counter e21-before "${DENIALS_METRIC}" "${DENIED_CONFIGMAP[@]}")))
REAL_DENIALS=$(($(counter e21-real "${DENIALS_METRIC}" "${DENIED_CONFIGMAP[@]}") - $(counter e21-dry-run "${DENIALS_METRIC}" "${DENIED_CONFIGMAP[@]}")))
if [[ "${DRY_RUN_REQUESTS}" -eq 1 && "${DRY_RUN_DENIALS}" -eq 0 && "${REAL_DENIALS}" -eq 1 ]]; then
    pass "E21b: the dry-run is counted as a request, not as a denial"
else
    fail "E21b: dry-run moved requests_total by ${DRY_RUN_REQUESTS} (want 1) and denials_total by ${DRY_RUN_DENIALS} (want 0); the real request moved denials_total by ${REAL_DENIALS} (want 1)"
fi

# ---------------------------------------------------------------------------
# E22: the status sub-resource is not a way around the checks above
#
# For built-in kinds the API server persists metadata sent to /status, so
# `kubectl patch --subresource=status` is a way to add the bypass annotation
# without a request on the object itself. Which metadata survives such a write
# depends on the kind (a Deployment's labels do not); a Service keeps all of it.
# ---------------------------------------------------------------------------
log ""
log "--- E22: metadata written through the status sub-resource (denied_bypass_annotation_added) ---"
run_kubectl patch service podinfo -n "${TEST_NS}" --subresource=status --type=merge \
    -p '{"metadata":{"annotations":{"fluxcd.io/drift-prevention-bypass":"disabled"}}}'
assert_denied "E22a: adding the bypass annotation through the status sub-resource is blocked" \
    "fluxcd.io/drift-prevention-bypass must not be added by hand"

BYPASS=$(kubectl get service podinfo -n "${TEST_NS}" \
    -o jsonpath='{.metadata.annotations.fluxcd\.io/drift-prevention-bypass}')
if [[ -z "${BYPASS}" ]]; then
    pass "E22b: the object carries no bypass annotation afterwards"
else
    fail "E22b: the bypass annotation is on the object (value '${BYPASS}')"
fi

# A status write that leaves the metadata alone is what every controller does
# all day; it must keep working.
run_kubectl patch service podinfo -n "${TEST_NS}" --subresource=status --type=merge \
    -p '{"status":{"conditions":[{"type":"E2E","status":"True","reason":"StatusOnly","message":"","lastTransitionTime":"2026-01-01T00:00:00Z"}]}}'
STATUS_CONDITION=$(kubectl get service podinfo -n "${TEST_NS}" \
    -o jsonpath='{.status.conditions[?(@.type=="E2E")].reason}')
if [[ "${KUBECTL_RC}" -eq 0 && "${STATUS_CONDITION}" == "StatusOnly" ]]; then
    pass "E22c: a status-only write through the same sub-resource still succeeds"
else
    fail "E22c: status-only write failed (rc=${KUBECTL_RC}, condition='${STATUS_CONDITION}')"
    log "    stderr: ${KUBECTL_STDERR}"
fi

# ---------------------------------------------------------------------------
# Summary
# ---------------------------------------------------------------------------
log ""
log "=========================================="
log "Enforce Results: ${PASS} passed, ${FAIL} failed, ${TOTAL} total"
log "=========================================="

if [[ "${FAIL}" -gt 0 ]]; then
    log "SOME ENFORCE TESTS FAILED"
    exit 1
fi

log "ALL ENFORCE TESTS PASSED"
