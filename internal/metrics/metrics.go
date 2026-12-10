/*
Copyright 2026 Qube Research & Technologies

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package metrics defines and registers the Prometheus collectors exposed by
// flux-drift-webhook.
package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Metric label names.
const (
	labelOperation     = "operation"
	labelDecision      = "decision"
	labelKind          = "kind"
	labelPreviousOwner = "previous_owner"
	labelNewOwner      = "new_owner"
)

// maxOwnershipConflictSeries caps the owner pairs tracked by
// flux_drift_webhook_ownership_conflicts_total. Both owner labels come from
// the Flux labels of the denied request, which a tenant reconciler is free to
// set to any value: uncapped, a loop of denied UPDATEs grows the registry until
// the pod is OOM-killed — and failurePolicy Ignore then fails open. Conflicts
// beyond the cap are counted under overflowOwner. A healthy cluster has none.
const (
	maxOwnershipConflictSeries = 256
	overflowOwner              = "<overflow>"
)

// Metrics holds the Prometheus collectors exposed by the webhook.
type Metrics struct {
	requestsTotal           *prometheus.CounterVec
	denialsTotal            *prometheus.CounterVec
	ownershipConflictsTotal *prometheus.CounterVec
	latencySeconds          *prometheus.HistogramVec
	configUpdatesTotal      *prometheus.CounterVec
	configSyncSuccess       prometheus.Gauge
	vwcCABundleValid        prometheus.Gauge
	ownerLookupErrorsTotal  *prometheus.CounterVec

	conflictMu     sync.Mutex
	conflictSeries map[[3]string]struct{}
}

// NewMetrics creates the webhook metrics and registers them with the
// controller-runtime Prometheus registry.
func NewMetrics() *Metrics {
	return NewMetricsWithRegistry(metrics.Registry)
}

// NewMetricsWithRegistry allows tests to use an isolated registry.
func NewMetricsWithRegistry(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		requestsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "flux_drift_webhook_requests_total",
				Help: "Total number of admission requests processed",
			},
			[]string{labelOperation, labelDecision},
		),
		denialsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "flux_drift_webhook_denials_total",
				Help: "Total number of denied admission requests",
			},
			// Bounded labels only — namespace was removed to prevent
			// unbounded cardinality that could exhaust webhook memory.
			[]string{labelOperation, labelKind},
		),
		ownershipConflictsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "flux_drift_webhook_ownership_conflicts_total",
				Help: "Total Flux ownership conflicts: a resource's Flux owner " +
					"labels flipped between two reconcilers (dual/multiple ownership)",
			},
			// Labels are the conflicting Flux owners ("<namespace>/<name>") and the
			// resource kind. The series are absent in a healthy cluster; the
			// owner pairs are capped (maxOwnershipConflictSeries) because they
			// are requester-controlled.
			[]string{labelKind, labelPreviousOwner, labelNewOwner},
		),
		latencySeconds: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name: "flux_drift_webhook_latency_seconds",
				Help: "Latency of admission request processing",
				// The tail buckets cover the degradation region an operator
				// must see: cache/API lookups carry 2s timeouts (sometimes two
				// sequential ones) and the VWC timeoutSeconds is 3 — capping
				// at 1s would collapse exactly the requests that start timing
				// out (and silently allowing under failurePolicy Ignore) into
				// +Inf.
				Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
			},
			[]string{labelOperation},
		),
		configUpdatesTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "flux_drift_webhook_config_updates_total",
				Help: "Total number of ValidatingWebhookConfiguration updates",
			},
			[]string{"status"},
		),
		configSyncSuccess: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "flux_drift_webhook_config_sync_success",
				Help: "Whether the last ValidatingWebhookConfiguration reconciliation succeeded (1) or failed (0)",
			},
		),
		vwcCABundleValid: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "flux_drift_webhook_vwc_cabundle_valid",
				Help: "Whether all ValidatingWebhookConfiguration entries currently carry a non-empty caBundle (1) or not (0)",
			},
		),
		ownerLookupErrorsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "flux_drift_webhook_owner_lookup_errors_total",
				Help: "Failed reads of the owning Kustomization/HelmRelease. " +
					"The root cause behind denied_create_inventory_unavailable " +
					"denials and lost .spec.ignore waivers (both fail closed)",
			},
			// owner_kind is bounded: Kustomization or HelmRelease.
			[]string{"owner_kind"},
		),
	}

	// Pre-initialize bounded status series so rate()/increase() alerts work on
	// the very first error instead of missing the 0 -> 1 series creation edge.
	m.configUpdatesTotal.WithLabelValues("success").Add(0)
	m.configUpdatesTotal.WithLabelValues("error").Add(0)

	reg.MustRegister(
		m.requestsTotal,
		m.denialsTotal,
		m.ownershipConflictsTotal,
		m.latencySeconds,
		m.configUpdatesTotal,
		m.configSyncSuccess,
		m.vwcCABundleValid,
		m.ownerLookupErrorsTotal,
	)

	return m
}

// RecordRequest increments the processed-requests counter for the given
// operation and admission decision. Nil-safe.
func (m *Metrics) RecordRequest(operation, decision string) {
	if m == nil || m.requestsTotal == nil {
		return
	}
	m.requestsTotal.WithLabelValues(sanitizeOperation(operation), decision).Inc()
}

// RecordDenial increments the denied-requests counter for the given operation
// and resource kind. Nil-safe.
func (m *Metrics) RecordDenial(operation, kind string) {
	if m == nil || m.denialsTotal == nil {
		return
	}
	m.denialsTotal.WithLabelValues(sanitizeOperation(operation), sanitizeKind(kind)).Inc()
}

// RecordOwnershipConflict increments the ownership-conflict counter for a
// resource kind whose Flux owner labels flipped from previousOwner to newOwner
// (both "<namespace>/<name>"). This surfaces dual/multiple ownership: two Flux
// reconcilers fighting over the same resource. Once maxOwnershipConflictSeries
// distinct conflicts are tracked, further new ones are counted with both
// owners set to overflowOwner. Nil-safe.
func (m *Metrics) RecordOwnershipConflict(kind, previousOwner, newOwner string) {
	if m == nil || m.ownershipConflictsTotal == nil {
		return
	}
	series := [3]string{sanitizeKind(kind), previousOwner, newOwner}
	m.conflictMu.Lock()
	if m.conflictSeries == nil {
		m.conflictSeries = make(map[[3]string]struct{})
	}
	if _, tracked := m.conflictSeries[series]; !tracked {
		if len(m.conflictSeries) < maxOwnershipConflictSeries {
			m.conflictSeries[series] = struct{}{}
		} else {
			series[1], series[2] = overflowOwner, overflowOwner
		}
	}
	m.conflictMu.Unlock()
	m.ownershipConflictsTotal.WithLabelValues(series[:]...).Inc()
}

// RecordOwnerLookupError increments the owner-lookup failure counter for the
// given owner kind (Kustomization or HelmRelease). Nil-safe: handler helpers
// are exercised in tests without a Metrics instance.
func (m *Metrics) RecordOwnerLookupError(ownerKind string) {
	if m == nil || m.ownerLookupErrorsTotal == nil {
		return
	}
	m.ownerLookupErrorsTotal.WithLabelValues(ownerKind).Inc()
}

// RecordConfigUpdate increments the VWC update counter for the given status
// ("success" or "error"). Nil-safe.
func (m *Metrics) RecordConfigUpdate(status string) {
	if m == nil || m.configUpdatesTotal == nil {
		return
	}
	m.configUpdatesTotal.WithLabelValues(status).Inc()
}

// SetConfigSyncSuccess sets flux_drift_webhook_config_sync_success to 1 when
// the latest VWC reconciliation succeeded, or 0 on error. Nil-safe.
func (m *Metrics) SetConfigSyncSuccess(ok bool) {
	if m == nil || m.configSyncSuccess == nil {
		return
	}
	if ok {
		m.configSyncSuccess.Set(1)
		return
	}
	m.configSyncSuccess.Set(0)
}

// SetCABundleValid sets flux_drift_webhook_vwc_cabundle_valid to 1 when every
// entry on the managed ValidatingWebhookConfiguration has a non-empty caBundle,
// or 0 otherwise. Nil-safe.
func (m *Metrics) SetCABundleValid(valid bool) {
	if m == nil || m.vwcCABundleValid == nil {
		return
	}
	if valid {
		m.vwcCABundleValid.Set(1)
		return
	}
	m.vwcCABundleValid.Set(0)
}

// StartTimer returns a running timer whose ObserveDuration records the
// admission latency for the given operation. Nil-safe: without metrics the
// timer observes nothing.
func (m *Metrics) StartTimer(operation string) *prometheus.Timer {
	if m == nil || m.latencySeconds == nil {
		return prometheus.NewTimer(nil)
	}
	return prometheus.NewTimer(m.latencySeconds.WithLabelValues(sanitizeOperation(operation)))
}

// sanitizeOperation bounds the Prometheus operation label to the four standard
// AdmissionReview operations plus UNKNOWN.
func sanitizeOperation(op string) string {
	switch op {
	case "CREATE", "UPDATE", "DELETE", "CONNECT":
		return op
	default:
		return "UNKNOWN"
	}
}

// sanitizeKind bounds the Prometheus kind label to valid Kubernetes Kind tokens
// (1..63 ASCII alphanumeric characters), preventing unbounded label cardinality
// from malformed or crafted admission requests.
func sanitizeKind(kind string) string {
	if len(kind) == 0 || len(kind) > 63 {
		return "<unknown>"
	}
	for i := 0; i < len(kind); i++ {
		c := kind[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlphaNum {
			return "<unknown>"
		}
	}
	return kind
}
