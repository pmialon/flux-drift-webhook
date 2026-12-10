#!/usr/bin/env bash
set -euo pipefail

# Test suite of the flux-drift-webhook Helm chart, run by `make verify-manifests`
# and by the CI `helm` job. It needs helm (3 or 4); kubeconform validates every
# render when it is installed. Three kinds of checks:
#
#   - renders: the chart rendered with a set of values, then assertions on the
#     objects those values are about;
#   - parity: where the chart and deploy/base describe the same thing (RBAC,
#     webhook configuration, certificates, PDB, NetworkPolicy), they say it in
#     the same words;
#   - refusals: values the schema or a template guard must reject.
#
# No assertion pipes into `grep -q`: under `pipefail`, grep leaving at the first
# match kills the writer with SIGPIPE and the suite fails at random.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
CHART="${ROOT_DIR}/charts/flux-drift-webhook"

HAS_KUBECONFORM=0
if command -v kubeconform >/dev/null 2>&1; then
    HAS_KUBECONFORM=1
fi

CASE=""     # the case being checked
ARGS=()     # its helm template arguments
RENDERED="" # its render
SCOPE=""    # what has/lacks/count read: the render, or one object of it
RENDERS=0
REFUSALS=0

fail() {
    echo "FAIL [${CASE}] $*" >&2
    echo "  helm template arguments: ${ARGS[*]:-}" >&2
    exit 1
}

# manifest <kind> <name> <key> [<file>...]: from the manifests in the files, or
# on stdin, the object <kind>/<name> without comments nor blank lines; only its
# top-level <key> block, unless the key is empty.
manifest() {
    local kind="$1" name="$2" key="$3"
    shift 3
    awk -v kind="${kind}" -v name="${name}" -v key="${key}" '
        function flush() {
            if (k == kind && n == name) printf "%s", buf
            buf = ""; k = ""; n = ""; top = ""
        }
        FNR == 1 { flush() }
        /^---/ { flush(); next }
        /^[ \t]*#/ || /^[ \t]*$/ { next }
        /^[^ \t]/ { top = $1 }
        /^kind:/ { k = $2 }
        top == "metadata:" && n == "" && /^  name:/ { n = $2 }
        key == "" || top == (key ":") { buf = buf $0 "\n" }
        END { flush() }' "$@"
}

# objects: "<Kind>/<name>" of every object of the render, sorted.
objects() {
    awk '
        function flush() { if (k != "") print k "/" n; k = ""; n = ""; top = "" }
        /^---/ { flush(); next }
        /^[^ \t#]/ { top = $1 }
        /^kind:/ { k = $2 }
        top == "metadata:" && n == "" && /^  name:/ { n = $2 }
        END { flush() }' <<<"${RENDERED}" | sort
}

# render <case> [helm template arguments]: render the chart, as release
# ${RELEASE} when set. Until the next render, has/lacks/count read this one,
# comments aside.
render() {
    CASE="$1"
    shift
    ARGS=("${RELEASE:-flux-drift-webhook}" "$@")
    echo "==> ${CASE}"
    RENDERED="$(helm template "${ARGS[0]}" "${CHART}" "${ARGS[@]:1}")"
    SCOPE="$(sed '/^ *#/d' <<<"${RENDERED}")"
    RENDERS=$((RENDERS + 1))
    if [[ "${HAS_KUBECONFORM}" -eq 1 ]]; then
        kubeconform -strict -ignore-missing-schemas -summary <<<"${RENDERED}"
    fi
}

# object <kind> <name>: narrow has/lacks/count to one object of the render.
object() {
    SCOPE="$(manifest "$1" "$2" "" <<<"${RENDERED}")"
    [[ -n "${SCOPE}" ]] || fail "no $1 named $2 in the render"
}

# has <text> / lacks <text>: the text, which may span several lines, is / is
# not in the scope.
has() {
    [[ "${SCOPE}" == *"$1"* ]] || fail "missing: $1"
}

lacks() {
    [[ "${SCOPE}" != *"$1"* ]] || fail "unexpected: $1"
}

# count <n> <text>: exactly <n> lines of the scope hold the text.
count() {
    local found
    found="$(grep -cF -- "$2" <<<"${SCOPE}" || true)"
    [[ "${found}" -eq "$1" ]] || fail "expected on $1 line(s), found on ${found}: $2"
}

# holds <Kind/name>...: the render is made of these objects and no other.
holds() {
    local want got
    want="$(printf '%s\n' "$@" | sort)"
    got="$(objects)"
    [[ "${got}" == "${want}" ]] ||
        fail "unexpected set of objects (< expected, > rendered):"$'\n'"$(diff <(echo "${want}") <(echo "${got}") || true)"
}

# same_as_base <kind> <name> <key>: the top-level <key> block of the object is,
# comments aside, the same text in deploy/base and in the render.
same_as_base() {
    local base chart
    base="$(manifest "$@" "${ROOT_DIR}"/deploy/base/*.yaml)"
    chart="$(manifest "$@" <<<"${RENDERED}")"
    [[ -n "${base}" ]] || fail "deploy/base has no $1 named $2 with a '$3' block"
    [[ "${base}" == "${chart}" ]] ||
        fail "$1/$2: '$3' differs between deploy/base (<) and the chart (>):"$'\n'"$(diff <(echo "${base}") <(echo "${chart}") || true)"
}

# refuses <case> <pattern> [helm template arguments]: rendering fails, with a
# message matching the extended regular expression (case ignored).
refuses() {
    CASE="$1"
    local pattern="$2" out
    shift 2
    ARGS=(flux-drift-webhook "$@")
    echo "==> refuses: ${CASE}"
    if out="$(helm template flux-drift-webhook "${CHART}" "$@" 2>&1)"; then
        fail "rendered, where a refusal was expected"
    fi
    grep -Eiq -- "${pattern}" <<<"${out}" || fail "refused, but not for /${pattern}/:"$'\n'"${out}"
    REFUSALS=$((REFUSALS + 1))
}

# schema_refuses <values path> [helm template arguments]: values.schema.json
# rejects what the arguments put at this path. The path is all the message is
# matched on: Helm <= 3.17 prints it dotted and words the rest differently.
schema_refuses() {
    local path="$1"
    shift
    refuses "schema: ${path}" "(^|[^a-z])${path//./[./]}([^a-z]|$)" "$@"
}

echo "=== helm lint ==="
helm lint "${CHART}" -n flux-system
helm lint "${CHART}" -n flux-system -f "${CHART}/ci/dev-values.yaml"
helm lint "${CHART}" -n flux-system -f "${CHART}/ci/prod-values.yaml"

echo "=== default values ==="
render "default values" -n flux-system
holds \
    Certificate/flux-drift-webhook Certificate/flux-drift-webhook-ca \
    ClusterRole/flux-drift-webhook ClusterRoleBinding/flux-drift-webhook \
    Deployment/flux-drift-webhook HorizontalPodAutoscaler/flux-drift-webhook \
    Issuer/flux-drift-webhook-ca-issuer Issuer/flux-drift-webhook-issuer \
    NetworkPolicy/flux-drift-webhook Pod/flux-drift-webhook-test-connection \
    PodDisruptionBudget/flux-drift-webhook PodMonitor/flux-drift-webhook \
    PrometheusRule/flux-drift-webhook Role/flux-drift-webhook-leader-election \
    RoleBinding/flux-drift-webhook-leader-election Service/flux-drift-webhook \
    ServiceAccount/flux-drift-webhook \
    ValidatingWebhookConfiguration/flux-drift-webhook.fluxcd.io

# The chart and deploy/base are two packagings of one install. The alert rules
# have the same check in internal/metrics/alerts_test.go.
while read -r kind name key; do
    same_as_base "${kind}" "${name}" "${key}"
done <<'EOF'
ClusterRole flux-drift-webhook rules
ClusterRoleBinding flux-drift-webhook subjects
Role flux-drift-webhook-leader-election rules
RoleBinding flux-drift-webhook-leader-election subjects
ValidatingWebhookConfiguration flux-drift-webhook.fluxcd.io webhooks
Issuer flux-drift-webhook-issuer spec
Certificate flux-drift-webhook-ca spec
Issuer flux-drift-webhook-ca-issuer spec
Certificate flux-drift-webhook spec
PodDisruptionBudget flux-drift-webhook spec
NetworkPolicy flux-drift-webhook spec
EOF

object Deployment flux-drift-webhook
# The whole command line of a default install. A flag is added when its value
# leaves the default of the binary, and only then: what shows up here changes
# what every installed release runs.
has 'args:
            - --webhook-port=9443
            - --metrics-bind-addr=:8080
            - --health-probe-bind-addr=:8081
            - --cert-dir=/certs
            - --log-encoding=json
            - --enable-leader-election=true
            - --cert-manager-inject-ca-from=flux-system/flux-drift-webhook
          env:'
lacks 'replicas:' # the HorizontalPodAutoscaler owns the replica count
has 'runAsNonRoot: true'
has 'type: RuntimeDefault'
has 'allowPrivilegeEscalation: false'
has 'readOnlyRootFilesystem: true'
has 'drop:
              - ALL'

# Every verb on ValidatingWebhookConfigurations is scoped to the one the
# controller manages; so is the read of the Service it checks before recreating.
object ClusterRole flux-drift-webhook
count 1 'validatingwebhookconfigurations'
has 'resources: ["validatingwebhookconfigurations"]
    resourceNames: ["flux-drift-webhook.fluxcd.io"]
    verbs: ["create", "list", "watch", "patch"]'
object Role flux-drift-webhook-leader-election
has 'resources: ["leases"]
    resourceNames: ["flux-drift-webhook-leader"]
    verbs: ["get", "update"]'
has 'resources: ["services"]
    resourceNames: ["flux-drift-webhook"]
    verbs: ["get"]'

object PodDisruptionBudget flux-drift-webhook
has 'minAvailable: 1'
has 'unhealthyPodEvictionPolicy: AlwaysAllow'

# The helm test Pod must stay out of the Service, the NetworkPolicy and the
# PodDisruptionBudget, which all select on this label.
object Service flux-drift-webhook
has 'selector:
    app.kubernetes.io/name: flux-drift-webhook'
object Pod flux-drift-webhook-test-connection
lacks 'app.kubernetes.io/name:'

echo "=== values files ==="
render "ci/dev-values.yaml: audit only" -n flux-system -f "${CHART}/ci/dev-values.yaml"
has '- --audit-only=true'
render "ci/prod-values.yaml: enforce" -n flux-system -f "${CHART}/ci/prod-values.yaml"
lacks '--audit-only'

echo "=== names and namespaces ==="
RELEASE=drift render "another release name, in a namespace of its own" \
    -n webhooks --set config.fluxNamespace=flux-system
count 2 'flux-system' # Flux's namespace is named in the two exclusion lists only
object ValidatingWebhookConfiguration flux-drift-webhook.fluxcd.io
count 2 'values: ["kube-system", "kube-public", "kube-node-lease", "webhooks", "flux-system"]'
count 2 'namespace: webhooks'
has 'cert-manager.io/inject-ca-from: webhooks/drift-flux-drift-webhook'
object Deployment drift-flux-drift-webhook
has '- --webhook-namespace=webhooks'
lacks '--flux-namespace'
has '- --cert-manager-inject-ca-from=webhooks/drift-flux-drift-webhook'
has 'serviceAccountName: drift-flux-drift-webhook'
has 'secretName: drift-flux-drift-webhook-tls'
object Certificate drift-flux-drift-webhook
has 'secretName: drift-flux-drift-webhook-tls'
has '- flux-drift-webhook.webhooks.svc'
has 'issuerRef:
    name: drift-flux-drift-webhook-ca-issuer'
object Issuer drift-flux-drift-webhook-ca-issuer
has 'secretName: drift-flux-drift-webhook-ca'
object Certificate drift-flux-drift-webhook-ca
has 'secretName: drift-flux-drift-webhook-ca'
has 'issuerRef:
    name: drift-flux-drift-webhook-issuer'
object ClusterRoleBinding drift-flux-drift-webhook
has 'kind: ClusterRole
  name: drift-flux-drift-webhook
subjects:
  - kind: ServiceAccount
    name: drift-flux-drift-webhook
    namespace: webhooks'
object RoleBinding drift-flux-drift-webhook-leader-election
has 'kind: Role
  name: drift-flux-drift-webhook-leader-election
subjects:
  - kind: ServiceAccount
    name: drift-flux-drift-webhook
    namespace: webhooks'
object HorizontalPodAutoscaler drift-flux-drift-webhook
has 'kind: Deployment
    name: drift-flux-drift-webhook'
# Prometheus labels the targets of a PodMonitor job="<namespace>/<name>": that
# is the job the alerts must watch.
object PodMonitor drift-flux-drift-webhook
object PrometheusRule drift-flux-drift-webhook
has 'up{job="webhooks/drift-flux-drift-webhook"}'

render "webhook and Service renamed, another Service port" -n flux-system \
    --set config.webhookName=drift.example.io --set service.name=custom-svc --set service.port=8443
object ValidatingWebhookConfiguration drift.example.io
has 'name: kustomize.drift.example.io'
has 'name: helm.drift.example.io'
count 2 'name: custom-svc'
count 2 'port: 8443'
object Deployment flux-drift-webhook
has '- --webhook-name=drift.example.io'
has '- --webhook-service-name=custom-svc'
has '- --webhook-service-port=8443'
object ClusterRole flux-drift-webhook
has 'resourceNames: ["drift.example.io"]'
object Role flux-drift-webhook-leader-election
has 'resources: ["services"]
    resourceNames: ["custom-svc"]'
object Service custom-svc
has 'port: 8443'
object Certificate flux-drift-webhook
has '- custom-svc.flux-system.svc'
object PrometheusRule flux-drift-webhook
count 2 'name=~"(kustomize|helm)[.]drift[.]example[.]io"'
object Pod flux-drift-webhook-test-connection
has '- "custom-svc.flux-system.svc"
        - "8443"'

echo "=== ValidatingWebhookConfiguration: the manifest and the controller agree ==="
render "failure policy, timeout and extra excluded namespaces" -n flux-system \
    --set webhook.failurePolicy=Fail --set webhook.timeoutSeconds=10 \
    --set 'webhook.extraExcludedNamespaces={monitoring,flux-system}'
object ValidatingWebhookConfiguration flux-drift-webhook.fluxcd.io
count 2 'failurePolicy: Fail'
count 2 'timeoutSeconds: 10'
count 2 'values: ["kube-system", "kube-public", "kube-node-lease", "flux-system", "monitoring"]'
object Deployment flux-drift-webhook
has '- --failure-policy=Fail'
has '- --webhook-timeout=10'
has '- --extra-excluded-namespaces=monitoring,flux-system'

# The exclusion list is the one config.BuildExcludedNamespaces computes: a
# namespace is listed once, whatever the number of roles it plays.
render "release in a namespace that is excluded already" -n kube-system \
    --set config.fluxNamespace=flux-system
count 2 'values: ["kube-system", "kube-public", "kube-node-lease", "flux-system"]'

render "Flux in another namespace than the release" -n flux-system \
    --set config.fluxNamespace=gitops
count 2 'values: ["kube-system", "kube-public", "kube-node-lease", "flux-system", "gitops"]'
has '- --flux-namespace=gitops'
has '- --webhook-namespace=flux-system'

echo "=== TLS ==="
render "chart-made CA: bootstrap issuer, CA, CA issuer, serving certificate" -n flux-system \
    -s templates/certificate.yaml
holds Issuer/flux-drift-webhook-issuer Certificate/flux-drift-webhook-ca \
    Issuer/flux-drift-webhook-ca-issuer Certificate/flux-drift-webhook
object Certificate flux-drift-webhook-ca
has 'isCA: true'
has 'issuerRef:
    name: flux-drift-webhook-issuer
    kind: Issuer'
object Certificate flux-drift-webhook
lacks 'isCA'
has 'issuerRef:
    name: flux-drift-webhook-ca-issuer
    kind: Issuer'

# certManager.issuer.kind names the bootstrap issuer: the CA and its issuer stay
# in the release namespace, next to the Secret that holds the CA key.
render "chart-made CA bootstrapped by a ClusterIssuer" -n flux-system \
    --set certManager.issuer.kind=ClusterIssuer -s templates/certificate.yaml
holds ClusterIssuer/flux-drift-webhook-issuer Certificate/flux-drift-webhook-ca \
    Issuer/flux-drift-webhook-ca-issuer Certificate/flux-drift-webhook
object ClusterIssuer flux-drift-webhook-issuer
lacks 'namespace:'
object Certificate flux-drift-webhook-ca
has 'issuerRef:
    name: flux-drift-webhook-issuer
    kind: ClusterIssuer'
object Certificate flux-drift-webhook
has 'issuerRef:
    name: flux-drift-webhook-ca-issuer
    kind: Issuer'

render "issuer of the cluster: the serving certificate, signed by it" -n flux-system \
    --set certManager.issuer.create=false --set certManager.issuer.kind=ClusterIssuer \
    --set certManager.issuer.name=corp-ca -s templates/certificate.yaml
holds Certificate/flux-drift-webhook
lacks 'isCA'
has 'issuerRef:
    name: corp-ca
    kind: ClusterIssuer'

render "no cert-manager: Secret and caBundle given" -n flux-system \
    --set certManager.enabled=false --set tls.secretName=byo-webhook-tls --set tls.caBundle=dGVzdC1jYQ==
lacks 'cert-manager.io' # no Certificate, no Issuer, no injection annotation
lacks 'inject-ca-from'  # and the controller is not told to apply one
count 2 'caBundle: dGVzdC1jYQ=='
object Deployment flux-drift-webhook
has 'secretName: byo-webhook-tls'

# certManager.certificate.* describes the serving certificate; the CA keeps its
# own lifetime and key.
render "serving certificate: lifetime and RSA key" -n flux-system \
    --set certManager.certificate.duration=720h --set certManager.certificate.renewBefore=240h \
    --set certManager.certificate.privateKey.algorithm=RSA \
    --set certManager.certificate.privateKey.size=2048 -s templates/certificate.yaml
object Certificate flux-drift-webhook
has 'duration: 720h
  renewBefore: 240h'
has 'algorithm: RSA
    size: 2048'
object Certificate flux-drift-webhook-ca
has 'duration: 87600h'
lacks 'renewBefore'
has 'algorithm: ECDSA
    size: 256'

render "serving certificate: Ed25519 key, which has no size" -n flux-system \
    --set certManager.certificate.privateKey.algorithm=Ed25519 -s templates/certificate.yaml
object Certificate flux-drift-webhook
has 'algorithm: Ed25519'
lacks 'size:'

echo "=== monitoring ==="
render "alerts on a scrape job of the cluster, without the PodMonitor" -n flux-system \
    --set podMonitor.enabled=false --set prometheusRule.job=kubernetes-pods
lacks 'kind: PodMonitor'
object PrometheusRule flux-drift-webhook
has 'up{job="kubernetes-pods"}'
lacks 'flux-system/flux-drift-webhook'

echo "=== NetworkPolicy ==="
render "peers on the webhook port and on the metrics port" -n flux-system \
    --set 'networkPolicy.webhookFrom[0].ipBlock.cidr=10.0.0.0/28' \
    --set 'networkPolicy.metricsFrom[0].namespaceSelector.matchLabels.role=monitoring'
object NetworkPolicy flux-drift-webhook
has '- ports:
        - port: 9443
          protocol: TCP
      from:
        - ipBlock:
            cidr: 10.0.0.0/28'
has '- ports:
        - port: 8080
          protocol: TCP
      from:
        - namespaceSelector:
            matchLabels:
              role: monitoring'
count 2 'from:' # the health port stays open: the kubelet probes it

render "egress denied" -n flux-system --set networkPolicy.egress.enabled=true
object NetworkPolicy flux-drift-webhook
has '- Egress'
has 'egress: []'

render "egress to one port" -n flux-system --set networkPolicy.egress.enabled=true \
    --set 'networkPolicy.egress.rules[0].ports[0].port=6443' \
    --set 'networkPolicy.egress.rules[0].ports[0].protocol=TCP'
object NetworkPolicy flux-drift-webhook
has 'egress:
    - ports:
      - port: 6443
        protocol: TCP'

echo "=== PodDisruptionBudget ==="
render "maxUnavailable, fixed replica count" -n flux-system --set autoscaling.enabled=false \
    --set podDisruptionBudget.minAvailable=null --set podDisruptionBudget.maxUnavailable=1
object PodDisruptionBudget flux-drift-webhook
has 'maxUnavailable: 1'
lacks 'minAvailable'
has 'unhealthyPodEvictionPolicy: AlwaysAllow'

# Two pods out of three: the percentage is rounded up, one pod stays evictable.
render "minAvailable as a percentage" -n flux-system \
    --set-string podDisruptionBudget.minAvailable=66%
object PodDisruptionBudget flux-drift-webhook
has 'minAvailable: 66%'

echo "=== optional objects ==="
render "everything optional switched off" -n flux-system \
    --set rbac.create=false --set serviceAccount.create=false --set serviceAccount.name=given \
    --set autoscaling.enabled=false --set podDisruptionBudget.enabled=false \
    --set networkPolicy.enabled=false --set podMonitor.enabled=false \
    --set prometheusRule.enabled=false --set tests.enabled=false
holds Certificate/flux-drift-webhook Certificate/flux-drift-webhook-ca \
    Deployment/flux-drift-webhook Issuer/flux-drift-webhook-ca-issuer \
    Issuer/flux-drift-webhook-issuer Service/flux-drift-webhook \
    ValidatingWebhookConfiguration/flux-drift-webhook.fluxcd.io
object Deployment flux-drift-webhook
has 'replicas: 3'
has 'serviceAccountName: given'

echo "=== Deployment ==="
render "every config value reaches the command line" -n flux-system -f - <<'EOF'
ports:
  webhook: 10443
  metrics: 10080
  health: 10081
config:
  certDir: /tls
  auditOnly: true
  logEncoding: console
  logLevel: debug
  leaderElection:
    enabled: false
    leaseDuration: 40s
    renewDeadline: 30s
    retryPeriod: 5s
  kubeApiQps: "100"
  kubeApiBurst: "200"
  vwcResyncInterval: 1m
  discoveryInterval: 9m # deprecated alias: vwcResyncInterval wins
  namespaceLabel: drift
  namespaceLabelValue: "on"
  namespaceFetchTimeout: 1s
  systemControllerSas: ops:janitor
  enablePprof: true
  defaultReconcilerSa: ""
  allowDryRun: true
  shutdownDelay: 5s
extraArgs:
  - --extra=1
EOF
object Deployment flux-drift-webhook
# An empty defaultReconcilerSa is a value of its own: it disables the fallback.
has 'args:
            - --webhook-port=10443
            - --metrics-bind-addr=:10080
            - --health-probe-bind-addr=:10081
            - --cert-dir=/tls
            - --log-encoding=console
            - --enable-leader-election=false
            - --audit-only=true
            - --log-level=debug
            - --leader-election-lease-duration=40s
            - --leader-election-renew-deadline=30s
            - --leader-election-retry-period=5s
            - --kube-api-qps=100
            - --kube-api-burst=200
            - --vwc-resync-interval=1m
            - --namespace-label=drift
            - --namespace-label-value=on
            - --namespace-fetch-timeout=1s
            - --system-controller-sas=ops:janitor
            - --enable-pprof=true
            - --default-reconciler-sa=
            - --allow-dry-run=true
            - --shutdown-delay=5s
            - --cert-manager-inject-ca-from=flux-system/flux-drift-webhook
            - --extra=1
          env:'
has 'mountPath: /tls'
has 'containerPort: 10443'
object Service flux-drift-webhook
has 'targetPort: 10443'
object NetworkPolicy flux-drift-webhook
has 'port: 10443'
has 'port: 10080'
has 'port: 10081'

render "deprecated config.discoveryInterval, alone" -n flux-system \
    --set config.discoveryInterval=2m
has '- --vwc-resync-interval=2m'

render "image by digest, environment, scheduling" -n flux-system \
    --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
    --set runtime.gomaxprocs= --set runtime.gomemlimit= --set 'extraEnv[0].name=HTTPS_PROXY' \
    --set 'extraEnv[0].value=http://proxy:3128' --set priorityClassName=system-cluster-critical \
    --set nodeSelector.pool=infra --set 'tolerations[0].operator=Exists' --set podLabels.team=platform
object Deployment flux-drift-webhook
has 'image: ghcr.io/pmialon/flux-drift-webhook@sha256:0000000000000000000000000000000000000000000000000000000000000000'
has 'env:
            - name: HTTPS_PROXY
              value: http://proxy:3128
          ports:'
has 'priorityClassName: system-cluster-critical'
has 'nodeSelector:
        pool: infra'
has 'tolerations:
        - operator: Exists'
has 'team: platform'

render "no GOMAXPROCS, no GOMEMLIMIT, no extra variable: no env block" -n flux-system \
    --set runtime.gomaxprocs= --set runtime.gomemlimit=
object Deployment flux-drift-webhook
lacks 'env:'

echo "=== helm test Pod ==="
render "pull secrets" -n flux-system --set 'imagePullSecrets[0].name=regcred' \
    -s templates/tests/test-connection.yaml
has 'imagePullSecrets:
    - name: regcred'
has 'automountServiceAccountToken: false'
has 'runAsNonRoot: true'
has 'memory: 32Mi'

echo "=== refused values: schema ==="
refuses "schema: unknown top-level key" "additional propert.*unknownTopLevelKey" \
    -n flux-system --set unknownTopLevelKey=true
schema_refuses image.digest -n flux-system --set image.digest=sha256:not-valid-hex
schema_refuses config.shutdownDelay -n flux-system --set config.shutdownDelay=notaduration
schema_refuses config.webhookName -n flux-system --set config.webhookName=Not_A_DNS_Name
schema_refuses webhook.failurePolicy -n flux-system --set webhook.failurePolicy=Sometimes
schema_refuses webhook.timeoutSeconds -n flux-system --set webhook.timeoutSeconds=31
schema_refuses webhook.extraExcludedNamespaces -n flux-system \
    --set 'webhook.extraExcludedNamespaces={Not_A_Namespace}'
schema_refuses webhook.extraExcludedNamespaces -n flux-system \
    --set 'webhook.extraExcludedNamespaces={twice,twice}'
schema_refuses service.port -n flux-system --set service.port=70000
# The API server calls the webhook through its Service: nothing to expose.
schema_refuses service.type -n flux-system --set service.type=NodePort
schema_refuses podDisruptionBudget.minAvailable -n flux-system \
    --set-string 'podDisruptionBudget.minAvailable=50 %'
schema_refuses networkPolicy.webhookFrom -n flux-system --set networkPolicy.webhookFrom=10.0.0.0/28

echo "=== refused values: template guards ==="
refuses "release outside flux-system without config.fluxNamespace" "config\.fluxNamespace is unset" \
    -n default
refuses "namespaceLabelValue without namespaceLabel" "requires config\.namespaceLabel" \
    -n flux-system --set config.namespaceLabelValue=enabled
refuses "no cert-manager, no caBundle" "requires tls\.caBundle" \
    -n flux-system --set certManager.enabled=false
refuses "no cert-manager, no Secret" "tls\.secretName is required" \
    -n flux-system --set certManager.enabled=false --set tls.caBundle=dGVzdA==
refuses "issuer of the cluster, not named" "requires certManager\.issuer\.name" \
    -n flux-system --set certManager.issuer.create=false
refuses "RSA key under 2048 bits" "too small for RSA" \
    -n flux-system --set certManager.certificate.privateKey.algorithm=RSA \
    --set certManager.certificate.privateKey.size=1024
refuses "autoscaling: minReplicas above maxReplicas" "must not exceed autoscaling\.maxReplicas" \
    -n flux-system --set autoscaling.minReplicas=5 --set autoscaling.maxReplicas=3
refuses "RBAC for a ServiceAccount that is neither created nor named" "requires serviceAccount\.name" \
    -n flux-system --set rbac.create=true --set serviceAccount.create=false
# Without a scrape job to watch, FluxDriftWebhookDown would fire forever.
refuses "alerts without the PodMonitor nor a job" "prometheusRule\.job" \
    -n flux-system --set podMonitor.enabled=false

# A budget that leaves no pod evictable blocks every node drain.
refuses "PDB: minAvailable and maxUnavailable together" "cannot set both minAvailable and maxUnavailable" \
    -n flux-system --set podDisruptionBudget.minAvailable=1 --set podDisruptionBudget.maxUnavailable=1
refuses "PDB: neither minAvailable nor maxUnavailable" "requires either minAvailable or maxUnavailable" \
    -n flux-system --set podDisruptionBudget.minAvailable=null
refuses "PDB: minAvailable equal to the minimum replicas" "minAvailable=3 leaves no pod evictable" \
    -n flux-system --set podDisruptionBudget.minAvailable=3
refuses "PDB: a percentage that rounds up to every pod" "minAvailable=67% leaves no pod evictable" \
    -n flux-system --set-string podDisruptionBudget.minAvailable=67%
refuses "PDB: maxUnavailable of zero" "maxUnavailable=0 leaves no pod evictable" \
    -n flux-system --set podDisruptionBudget.minAvailable=null --set podDisruptionBudget.maxUnavailable=0
refuses "PDB: default budget on a single replica" "minAvailable=1 leaves no pod evictable" \
    -n flux-system --set autoscaling.enabled=false --set replicaCount=1

echo "OK: ${RENDERS} renders checked, ${REFUSALS} sets of values refused"
