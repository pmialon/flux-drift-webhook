#!/usr/bin/env bash
set -euo pipefail

# Automated positive & negative render/schema verification suite for the
# flux-drift-webhook Helm chart. Run via `make verify-manifests` and CI (`helm`).

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
CHART="${ROOT_DIR}/charts/flux-drift-webhook"

HAS_KUBECONFORM=0
if command -v kubeconform >/dev/null 2>&1; then
    HAS_KUBECONFORM=1
fi

render_and_validate() {
    local desc="$1"
    shift
    echo "==> [PASS CASE] ${desc}"
    local out
    out="$(helm template flux-drift-webhook "${CHART}" "$@")"
    if [[ "${HAS_KUBECONFORM}" -eq 1 ]]; then
        printf '%s\n' "${out}" | kubeconform -strict -ignore-missing-schemas -summary
    fi
    RENDERED="${out}"
}

assert_fails() {
    local desc="$1"
    local pattern="$2"
    shift 2
    echo "==> [FAIL CASE] ${desc}"
    local out
    if out="$(helm template flux-drift-webhook "${CHART}" "$@" 2>&1)"; then
        echo "ERROR: expected helm template to fail for '${desc}', but it succeeded" >&2
        exit 1
    fi
    if ! printf '%s\n' "${out}" | grep -iEq "${pattern}"; then
        echo "ERROR: failure output for '${desc}' did not match /${pattern}/:" >&2
        printf '%s\n' "${out}" >&2
        exit 1
    fi
}

echo "=== Helm lint ==="
helm lint "${CHART}" -n flux-system
helm lint "${CHART}" -n flux-system -f "${CHART}/ci/dev-values.yaml"
helm lint "${CHART}" -n flux-system -f "${CHART}/ci/prod-values.yaml"

echo "=== Positive render & kubeconform cases ==="
render_and_validate "default values (flux-system)" -n flux-system
render_and_validate "dev overlay values (audit-only)" -n flux-system -f "${CHART}/ci/dev-values.yaml"
printf '%s\n' "${RENDERED}" | grep -q -- '--audit-only=true'

render_and_validate "prod overlay values (enforce)" -n flux-system -f "${CHART}/ci/prod-values.yaml"

render_and_validate "BYO-TLS (certManager.enabled=false)" -n flux-system \
    --set certManager.enabled=false \
    --set tls.secretName=byo-webhook-tls \
    --set tls.caBundle=dGVzdC1jYQ==
printf '%s\n' "${RENDERED}" | grep -q 'caBundle: dGVzdC1jYQ=='

render_and_validate "external ClusterIssuer" -n flux-system \
    --set certManager.issuer.create=false \
    --set certManager.issuer.kind=ClusterIssuer \
    --set certManager.issuer.name=corp-ca
printf '%s\n' "${RENDERED}" | grep -q 'kind: ClusterIssuer'

render_and_validate "Ed25519 private key (size omitted)" -n flux-system \
    --set certManager.certificate.privateKey.algorithm=Ed25519
cert_yaml="$(helm template flux-drift-webhook "${CHART}" -n flux-system \
    --set certManager.certificate.privateKey.algorithm=Ed25519 \
    -s templates/certificate.yaml)"
if printf '%s\n' "${cert_yaml}" | grep -q 'size:'; then
    echo "ERROR: Ed25519 Certificate must omit privateKey.size" >&2
    exit 1
fi

render_and_validate "RSA 2048 private key" -n flux-system \
    --set certManager.certificate.privateKey.algorithm=RSA \
    --set certManager.certificate.privateKey.size=2048

render_and_validate "dedicated namespace with explicit config.fluxNamespace" \
    -n flux-drift-webhook-system \
    --set config.fluxNamespace=flux-system \
    --set config.shutdownDelay=5s
printf '%s\n' "${RENDERED}" | grep -q -- '--webhook-namespace=flux-drift-webhook-system'
printf '%s\n' "${RENDERED}" | grep -q -- '--shutdown-delay=5s'
printf '%s\n' "${RENDERED}" | grep -q 'terminationGracePeriodSeconds: 30'
printf '%s\n' "${RENDERED}" | grep -q 'values: \["kube-system", "kube-public", "kube-node-lease", "flux-drift-webhook-system", "flux-system"\]'

render_and_validate "NetworkPolicy egress enabled (empty rules)" -n flux-system \
    --set networkPolicy.egress.enabled=true
printf '%s\n' "${RENDERED}" | grep -q -- '- Egress'
printf '%s\n' "${RENDERED}" | grep -q 'egress: \[\]'

render_and_validate "NetworkPolicy egress enabled (custom rule)" -n flux-system \
    --set networkPolicy.egress.enabled=true \
    --set 'networkPolicy.egress.rules[0].ports[0].port=443' \
    --set 'networkPolicy.egress.rules[0].ports[0].protocol=TCP'
printf '%s\n' "${RENDERED}" | grep -q 'port: 443'

render_and_validate "PDB maxUnavailable with autoscaling disabled" -n flux-system \
    --set autoscaling.enabled=false \
    --set podDisruptionBudget.minAvailable=null \
    --set podDisruptionBudget.maxUnavailable=1
printf '%s\n' "${RENDERED}" | grep -q 'maxUnavailable: 1'

render_and_validate "test-connection pod with imagePullSecrets" -n flux-system \
    --set 'imagePullSecrets[0].name=regcred' \
    -s templates/tests/test-connection.yaml
printf '%s\n' "${RENDERED}" | grep -q 'name: regcred'
printf '%s\n' "${RENDERED}" | grep -q 'automountServiceAccountToken: false'
printf '%s\n' "${RENDERED}" | grep -q 'memory: 32Mi'

echo "=== Negative schema & render guard cases ==="
assert_fails "unknown top-level values key" "additional ?properties" \
    -n flux-system --set unknownTopLevelKey=true

assert_fails "malformed image digest" "pattern" \
    -n flux-system --set image.digest=sha256:not-valid-hex

assert_fails "malformed shutdownDelay duration" "pattern" \
    -n flux-system --set config.shutdownDelay=notaduration

assert_fails "release outside flux-system without config.fluxNamespace" "config\.fluxNamespace is unset" \
    -n default

assert_fails "namespaceLabelValue without namespaceLabel" "requires config\.namespaceLabel" \
    -n flux-system --set config.namespaceLabelValue=enabled

assert_fails "certManager.enabled=false without tls.caBundle" "requires tls\.caBundle" \
    -n flux-system --set certManager.enabled=false

assert_fails "certManager.enabled=false without tls.secretName" "tls\.secretName is required" \
    -n flux-system --set certManager.enabled=false --set tls.caBundle=dGVzdA==

assert_fails "certManager.issuer.create=false without issuer name" "requires certManager\.issuer\.name" \
    -n flux-system --set certManager.issuer.create=false

assert_fails "RSA privateKey size below 2048" "too small for RSA" \
    -n flux-system --set certManager.certificate.privateKey.algorithm=RSA --set certManager.certificate.privateKey.size=1024

assert_fails "PDB sets both minAvailable and maxUnavailable" "cannot set both minAvailable and maxUnavailable" \
    -n flux-system --set podDisruptionBudget.minAvailable=1 --set podDisruptionBudget.maxUnavailable=1

assert_fails "PDB minAvailable deadlocks node drains" "strictly less than effective minimum replicas" \
    -n flux-system --set podDisruptionBudget.minAvailable=3

assert_fails "HPA minReplicas exceeds maxReplicas" "must not exceed autoscaling\.maxReplicas" \
    -n flux-system --set autoscaling.minReplicas=5 --set autoscaling.maxReplicas=3

assert_fails "rbac.create=true with serviceAccount.create=false and empty name" "requires serviceAccount\.name" \
    -n flux-system --set rbac.create=true --set serviceAccount.create=false

echo "ALL HELM CHART POSITIVE & NEGATIVE TESTS PASSED"
