#!/usr/bin/env bash
# Helpers shared by the e2e scripts. Sourced by run-e2e.sh, test-webhook.sh,
# test-enforce.sh and test-helm.sh; not meant to be executed.
#
# The assertion helpers exist because "kubectl succeeded" and "kubectl failed"
# say very little on their own. A request the webhook never saw succeeds exactly
# like one it allowed (failurePolicy is Ignore), and one it allowed for the wrong
# reason succeeds like one it allowed for the right one. So every assertion pins
# the decision as well as the outcome: a refusal by the message the webhook
# returned, an allow by the decision counter it incremented.

WEBHOOK_NS="flux-system"
WEBHOOK_SELECTOR="app.kubernetes.io/name=flux-drift-webhook"
VWC_NAME="${VWC_NAME:-flux-drift-webhook.fluxcd.io}"
METRICS_PORT=8080
# The warning an audit-only webhook attaches to a request it would have refused.
AUDIT_MARKER="AUDIT MODE: This operation would be BLOCKED"
REQUESTS_METRIC="flux_drift_webhook_requests_total"
# Where the handler declares the values of that metric's decision label.
REASONS_FILE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/internal/webhook/reasons.go"

TMPDIR_TEST=$(mktemp -d)

PASS=0
FAIL=0
TOTAL=0

KUBECTL_RC=0
KUBECTL_STDERR=""
FORWARD_PORT=""
WATCH_OP=""
WATCH_DECISION=""
WATCHED=""
DECISION_DELTA=0

log()  { echo "[$(date +'%H:%M:%S')] $*"; }
pass() { ((PASS++)) || true; ((TOTAL++)) || true; log "  PASS: $1"; }
fail() { ((FAIL++)) || true; ((TOTAL++)) || true; log "  FAIL: $1"; }

# require_tools stops the run when a tool is missing. A missing tool must never
# degrade into a skipped check: the summary would still read "all passed".
require_tools() {
    local tool
    local -a missing=()
    for tool in "$@"; do
        if ! command -v "${tool}" >/dev/null 2>&1; then
            missing+=("${tool}")
        fi
    done
    if [[ "${#missing[@]}" -gt 0 ]]; then
        log "ERROR: required tool(s) not found: ${missing[*]}"
        exit 1
    fi
}

# pin_kube_context makes the rest of the script immune to the ambient
# kubeconfig. These suites impersonate Flux, rewrite RBAC and delete the
# webhook configuration, so they refuse to start on anything but a kind cluster
# unless E2E_ALLOW_NON_KIND=true says the target is deliberate. The current
# context is then copied to a private kubeconfig: a `kubectl config
# use-context` in another terminal half-way through cannot redirect the
# remaining commands to another cluster.
pin_kube_context() {
    local context
    if ! context=$(kubectl config current-context 2>/dev/null); then
        log "ERROR: kubectl has no current context"
        exit 1
    fi
    if [[ "${context}" != kind-* && "${E2E_ALLOW_NON_KIND:-}" != "true" ]]; then
        log "ERROR: the current kubectl context is '${context}', which is not a kind cluster"
        log "       Set E2E_ALLOW_NON_KIND=true to run against it on purpose."
        exit 1
    fi
    kubectl config view --minify --flatten > "${TMPDIR_TEST}/kubeconfig"
    export KUBECONFIG="${TMPDIR_TEST}/kubeconfig"
    log "Target cluster: context ${context}"
}

# cleanup_common is the part of every EXIT trap that does not depend on the
# suite. It runs last: the private kubeconfig lives in the directory it removes.
cleanup_common() {
    local pidfile
    for pidfile in "${TMPDIR_TEST}"/forward-*.pid; do
        if [[ -e "${pidfile}" ]]; then
            kill "$(<"${pidfile}")" 2>/dev/null || true
        fi
    done
    wait 2>/dev/null || true
    rm -rf "${TMPDIR_TEST}"
}

# manifest writes stdin to a file named after its argument and prints the path.
manifest() {
    # Separate statements: `local a=$1 b=${a}` expands every argument before the
    # builtin runs, so ${a} would still be unbound (fatal under set -u).
    local name="$1"
    local file="${TMPDIR_TEST}/${name}.yaml"
    cat > "${file}"
    echo "${file}"
}

# run_kubectl runs kubectl without tripping set -e and sets KUBECTL_RC and
# KUBECTL_STDERR.
run_kubectl() {
    KUBECTL_RC=0
    kubectl "$@" >"${TMPDIR_TEST}/stdout" 2>"${TMPDIR_TEST}/stderr" || KUBECTL_RC=$?
    KUBECTL_STDERR=$(<"${TMPDIR_TEST}/stderr")
}

# webhook_pod_names prints the webhook pod names, one per line.
webhook_pod_names() {
    kubectl get pods -n "${WEBHOOK_NS}" -l "${WEBHOOK_SELECTOR}" \
        -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null
}

# running_webhook_pods prints the webhook pods whose counters are worth
# reading: running, and not on their way out.
running_webhook_pods() {
    kubectl get pods -n "${WEBHOOK_NS}" -l "${WEBHOOK_SELECTOR}" \
        --field-selector=status.phase=Running \
        -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.metadata.deletionTimestamp}{"\n"}{end}' \
        | awk 'NF == 1 {print $1}'
}

# forward POD PORT sets FORWARD_PORT to a local port forwarded to PORT of POD.
#
# A port-forward rather than an in-cluster curl pod: the image is distroless (no
# shell to exec into), the cluster is expected to work without internet access,
# and it goes through the kubelet, which no NetworkPolicy stands in the way of.
# kubectl picks the local port, so two runs on one host cannot collide.
#
# A forward is kept open and reused by later calls: every assertion on a
# decision reads each pod's metrics twice, and starting `kubectl port-forward`
# costs far more than the read itself.
forward() {
    local pod="$1" port="$2"
    local state="${TMPDIR_TEST}/forward-${pod}-${port}"
    if [[ -s "${state}.port" ]] && kill -0 "$(<"${state}.pid")" 2>/dev/null; then
        FORWARD_PORT=$(<"${state}.port")
        return 0
    fi
    forward_stop "${pod}" "${port}"
    kubectl port-forward -n "${WEBHOOK_NS}" "pod/${pod}" ":${port}" >"${state}.log" 2>&1 &
    echo "$!" > "${state}.pid"
    local _
    for _ in $(seq 1 100); do
        FORWARD_PORT=$(awk -F'[: ]' '/^Forwarding from 127\.0\.0\.1:/ {print $4; exit}' "${state}.log")
        if [[ -n "${FORWARD_PORT}" ]]; then
            echo "${FORWARD_PORT}" > "${state}.port"
            return 0
        fi
        if ! kill -0 "$(<"${state}.pid")" 2>/dev/null; then
            break
        fi
        sleep 0.1
    done
    forward_stop "${pod}" "${port}"
    return 1
}

# forward_stop POD PORT closes the forward opened by `forward POD PORT`, if any.
forward_stop() {
    local state="${TMPDIR_TEST}/forward-$1-$2" pid
    if [[ -s "${state}.pid" ]]; then
        pid=$(<"${state}.pid")
        kill "${pid}" 2>/dev/null || true
        wait "${pid}" 2>/dev/null || true
    fi
    rm -f "${state}.pid" "${state}.port"
    FORWARD_PORT=""
}

# snapshot_metrics NAME saves the /metrics page of every running webhook pod,
# concatenated, as snapshot NAME. Any replica may have served a given request,
# so a counter only means something summed over all of them. A pod that cannot
# be read ends the run: counting it as zero would turn "this counter did not
# move" into a check that always passes.
snapshot_metrics() {
    local out="${TMPDIR_TEST}/metrics-$1" pods pod page _
    pods=$(running_webhook_pods)
    if [[ -z "${pods}" ]]; then
        log "ERROR: no running webhook pod to read metrics from"
        exit 1
    fi
    : > "${out}"
    for pod in ${pods}; do
        page=""
        for _ in 1 2 3; do
            if forward "${pod}" "${METRICS_PORT}"; then
                page=$(curl -fsS -m 5 "http://127.0.0.1:${FORWARD_PORT}/metrics" 2>/dev/null || true)
            fi
            if grep -q '^flux_drift_webhook_' <<<"${page}"; then
                break
            fi
            # Whatever went wrong, do not reuse that forward for the next attempt.
            page=""
            forward_stop "${pod}" "${METRICS_PORT}"
            sleep 1
        done
        if [[ -z "${page}" ]]; then
            log "ERROR: could not read the metrics of pod ${pod}"
            exit 1
        fi
        printf '%s\n' "${page}" >> "${out}"
    done
}

# counter NAME METRIC [MATCHER...] prints the sum, over the pods of snapshot
# NAME, of the METRIC series carrying every MATCHER (a literal label pair such
# as decision="allowed_not_managed").
counter() {
    local file="${TMPDIR_TEST}/metrics-$1" metric="$2" series matcher
    shift 2
    series=$(grep -E "^${metric}(\{| )" "${file}" || true)
    for matcher in "$@"; do
        series=$(grep -F -- "${matcher}" <<<"${series}" || true)
    done
    awk '{sum += $NF} END {printf "%d\n", sum}' <<<"${series}"
}

# watch_decision OPERATION DECISION is called right before the request under
# test; the assertion that follows it then knows how many requests the webhook
# recorded under that decision in between.
watch_decision() {
    # A series the handler never writes does not move, which is exactly what
    # assert_not_intercepted wants to see: a misspelt or renamed decision would
    # make it pass forever.
    if [[ ! "$1" =~ ^(CREATE|UPDATE|DELETE)$ ]] || ! grep -qF "\"$2\"" "${REASONS_FILE}"; then
        log "ERROR: watch_decision $1 $2: unknown operation, or decision not in ${REASONS_FILE}"
        exit 1
    fi
    WATCH_OP="$1"
    WATCH_DECISION="$2"
    snapshot_metrics before
}

# measure_decision sets DECISION_DELTA and consumes the watch, so an assertion
# that forgot its watch_decision stops the run instead of reusing a stale one.
measure_decision() {
    if [[ -z "${WATCH_DECISION}" ]]; then
        log "ERROR: assertion on a decision without a watch_decision before the request"
        exit 1
    fi
    local -a matchers=("operation=\"${WATCH_OP}\"" "decision=\"${WATCH_DECISION}\"")
    local before after
    snapshot_metrics after
    before=$(counter before "${REQUESTS_METRIC}" "${matchers[@]}")
    after=$(counter after "${REQUESTS_METRIC}" "${matchers[@]}")
    DECISION_DELTA=$((after - before))
    WATCHED="${WATCH_OP} ${WATCH_DECISION}"
    WATCH_OP=""
    WATCH_DECISION=""
}

# assert_denied NAME FRAGMENT requires the request to have been refused by the
# webhook, with a message containing FRAGMENT. Only the text after "denied the
# request:" is searched. kubectl's stderr holds more than that: the warnings
# attached to every denial (which name the bypass annotation and Git) and, for
# `kubectl apply`, the patch that was sent — a fragment found there proves
# nothing about why the request was refused.
assert_denied() {
    local name="$1" expected="$2" message
    if [[ "${KUBECTL_RC}" -eq 0 ]]; then
        fail "${name} — request was ALLOWED, expected a denial"
        return
    fi
    message=$(sed -n 's/.*denied the request: //p' <<<"${KUBECTL_STDERR}")
    if [[ -z "${message}" ]]; then
        fail "${name} — failed, but not by the admission webhook"
        log "    stderr: ${KUBECTL_STDERR}"
        return
    fi
    if [[ "${message}" != *"${expected}"* ]]; then
        fail "${name} — denied, but not with '${expected}'"
        log "    message: ${message}"
        return
    fi
    pass "${name}"
}

# assert_allowed NAME requires the request to have succeeded AND the webhook to
# have recorded it under the watched decision. Without the second half an allow
# cannot fail for the right reason: the request passes just the same when a
# different check lets it through, or when it never reaches the webhook.
assert_allowed() {
    local name="$1"
    measure_decision
    if [[ "${KUBECTL_RC}" -ne 0 ]]; then
        fail "${name} — request was REJECTED, expected it to be allowed"
        log "    stderr: ${KUBECTL_STDERR}"
        return
    fi
    if [[ "${DECISION_DELTA}" -lt 1 ]]; then
        fail "${name} — allowed, but the webhook recorded no ${WATCHED}"
        return
    fi
    pass "${name}"
}

# assert_not_intercepted NAME requires the request to have succeeded WITHOUT
# reaching the webhook: the watched decision is the one the handler would have
# recorded had the API server forwarded the request, and it must not have moved.
assert_not_intercepted() {
    local name="$1"
    measure_decision
    if [[ "${KUBECTL_RC}" -ne 0 ]]; then
        fail "${name} — request was REJECTED, expected it to be allowed"
        log "    stderr: ${KUBECTL_STDERR}"
        return
    fi
    if [[ "${DECISION_DELTA}" -ne 0 ]]; then
        fail "${name} — the request reached the webhook (${WATCHED} moved by ${DECISION_DELTA})"
        return
    fi
    pass "${name}"
}

# remove_webhook_leftovers is the second half of removing an install of the
# webhook. Deleting its ValidatingWebhookConfiguration along with everything
# else is not enough: a controller that is still running takes that for an
# out-of-band delete and puts the configuration back. So wait for the pods to
# be gone, then delete whatever is there.
remove_webhook_leftovers() {
    kubectl wait --for=delete pod -n "${WEBHOOK_NS}" -l "${WEBHOOK_SELECTOR}" --timeout=120s >/dev/null
    kubectl delete validatingwebhookconfiguration "${VWC_NAME}" --ignore-not-found >/dev/null
}

# probe_webhook NAMESPACE FRAGMENT returns once the answer to a probe request
# in NAMESPACE contains FRAGMENT, or fails after a minute. The probe is a
# server-side dry-run CREATE of a ConfigMap labelled as owned by a Kustomization
# that does not exist (denied_create_inventory_unavailable).
#
# Waiting for the pods to be ready is not enough, and neither is a fixed sleep:
# with failurePolicy Ignore, a webhook the API server cannot reach yet
# (endpoints, caBundle injection) lets everything through, which looks exactly
# like a webhook that has nothing to say.
probe_webhook() {
    local namespace="$1" expected="$2" probe _
    probe=$(manifest webhook-probe <<YAML
apiVersion: v1
kind: ConfigMap
metadata:
  name: webhook-probe
  namespace: ${namespace}
  labels:
    kustomize.toolkit.fluxcd.io/name: does-not-exist
    kustomize.toolkit.fluxcd.io/namespace: ${WEBHOOK_NS}
YAML
    )
    for _ in $(seq 1 60); do
        run_kubectl create --dry-run=server -f "${probe}"
        if [[ "${KUBECTL_STDERR}" == *"${expected}"* ]]; then
            return 0
        fi
        sleep 1
    done
    return 1
}

# wait_until_enforcing NAMESPACE: the webhook refuses the probe.
wait_until_enforcing() {
    probe_webhook "$1" "denied the request: cannot verify against the Flux inventory"
}

# wait_until_flagging NAMESPACE: the webhook, in audit-only mode, lets the probe
# through with its warning.
wait_until_flagging() {
    probe_webhook "$1" "${AUDIT_MARKER}"
}
