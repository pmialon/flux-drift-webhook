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

package metrics

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

var defaultMetricsOnce = sync.OnceValue(NewMetrics)

func TestNewMetricsDefaultRegistry(t *testing.T) {
	m := defaultMetricsOnce()
	if m == nil || m.requestsTotal == nil || m.ownerLookupErrorsTotal == nil {
		t.Fatal("NewMetrics() returned incomplete Metrics instance")
	}
}

func TestNewMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetricsWithRegistry(reg)

	if m.requestsTotal == nil {
		t.Error("requestsTotal should not be nil")
	}
	if m.denialsTotal == nil {
		t.Error("denialsTotal should not be nil")
	}
	if m.ownershipConflictsTotal == nil {
		t.Error("ownershipConflictsTotal should not be nil")
	}
	if m.latencySeconds == nil {
		t.Error("latencySeconds should not be nil")
	}
	if m.configUpdatesTotal == nil {
		t.Error("configUpdatesTotal should not be nil")
	}
	if m.configSyncSuccess == nil {
		t.Error("configSyncSuccess should not be nil")
	}
	if m.vwcCABundleValid == nil {
		t.Error("vwcCABundleValid should not be nil")
	}
	if m.ownerLookupErrorsTotal == nil {
		t.Error("ownerLookupErrorsTotal should not be nil")
	}

	// Verify pre-initialized collectors gather cleanly (and are safe under -count=2).
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	if len(families) == 0 {
		t.Error("expected pre-initialized metric families in registry")
	}
}

func TestRecordRequest(t *testing.T) {
	reg := prometheus.NewRegistry()
	counter := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "test_requests_total",
			Help: "Test counter",
		},
		[]string{"operation", "decision"},
	)
	reg.MustRegister(counter)

	m := &Metrics{requestsTotal: counter}

	m.RecordRequest("UPDATE", "allowed_owning_flux_controller")
	m.RecordRequest("UPDATE", "allowed_owning_flux_controller")
	m.RecordRequest("DELETE", "denied_delete_flux_managed")

	expected := float64(2)
	actual := testutil.ToFloat64(counter.WithLabelValues("UPDATE", "allowed_owning_flux_controller"))
	if actual != expected {
		t.Errorf("expected %v, got %v", expected, actual)
	}
}

func TestRecordOwnershipConflict(t *testing.T) {
	reg := prometheus.NewRegistry()
	counter := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "test_ownership_conflicts_total",
			Help: "Test counter",
		},
		[]string{"kind", "previous_owner", "new_owner"},
	)
	reg.MustRegister(counter)

	m := &Metrics{ownershipConflictsTotal: counter}

	m.RecordOwnershipConflict("RoleBinding", "flux-system/qdcore-apps", "flux-system/argo-rbac")
	m.RecordOwnershipConflict("RoleBinding", "flux-system/qdcore-apps", "flux-system/argo-rbac")
	m.RecordOwnershipConflict("Role", "flux-system/qdcore-apps", "flux-system/argo-rbac")

	if got := testutil.ToFloat64(
		counter.WithLabelValues("RoleBinding", "flux-system/qdcore-apps", "flux-system/argo-rbac"),
	); got != 2 {
		t.Errorf("expected 2 RoleBinding conflicts, got %v", got)
	}
}

func TestRecordOwnershipConflict_SeriesAreCapped(t *testing.T) {
	// previous_owner/new_owner are requester-controlled: a tenant reconciler
	// flipping the Flux labels to ever-new owners must not grow the registry
	// without bound.
	reg := prometheus.NewRegistry()
	m := NewMetricsWithRegistry(reg)

	const extra = 50
	for i := range maxOwnershipConflictSeries + extra {
		m.RecordOwnershipConflict("ConfigMap", "tenant-a/app", fmt.Sprintf("tenant-a/squat-%d", i))
	}

	if got := testutil.CollectAndCount(m.ownershipConflictsTotal); got != maxOwnershipConflictSeries+1 {
		t.Errorf("series = %d, want the %d tracked pairs plus one overflow series", got, maxOwnershipConflictSeries)
	}
	overflow := m.ownershipConflictsTotal.WithLabelValues("ConfigMap", overflowOwner, overflowOwner)
	if got := testutil.ToFloat64(overflow); got != extra {
		t.Errorf("overflow series = %v, want %d", got, extra)
	}

	// A pair tracked before the cap keeps its own series afterwards.
	m.RecordOwnershipConflict("ConfigMap", "tenant-a/app", "tenant-a/squat-0")
	tracked := m.ownershipConflictsTotal.WithLabelValues("ConfigMap", "tenant-a/app", "tenant-a/squat-0")
	if got := testutil.ToFloat64(tracked); got != 2 {
		t.Errorf("tracked series = %v, want 2", got)
	}
	if got := testutil.ToFloat64(overflow); got != extra {
		t.Errorf("overflow series moved to %v on a tracked pair", got)
	}
}

func TestTimerObserveDuration(t *testing.T) {
	reg := prometheus.NewRegistry()
	histogram := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "test_latency_seconds",
			Help:    "Test histogram",
			Buckets: []float64{0.001, 0.01, 0.1, 1},
		},
		[]string{"operation"},
	)
	reg.MustRegister(histogram)

	m := &Metrics{latencySeconds: histogram}

	timer := m.StartTimer("UPDATE")
	timer.ObserveDuration()

	count := testutil.CollectAndCount(histogram)
	if count == 0 {
		t.Error("expected histogram to have observations")
	}
}

func TestSanitizeLabels(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetricsWithRegistry(reg)

	m.RecordRequest("ARBITRARY_OP", "allowed_not_managed")
	if got := testutil.ToFloat64(m.requestsTotal.WithLabelValues("UNKNOWN", "allowed_not_managed")); got != 1 {
		t.Errorf("sanitized operation count = %v, want 1", got)
	}

	m.RecordDenial("UPDATE", "bad/kind;inject")
	if got := testutil.ToFloat64(m.denialsTotal.WithLabelValues("UPDATE", "<unknown>")); got != 1 {
		t.Errorf("sanitized kind count = %v, want 1", got)
	}
	m.RecordDenial("CREATE", "")
	if got := testutil.ToFloat64(m.denialsTotal.WithLabelValues("CREATE", "<unknown>")); got != 1 {
		t.Errorf("empty kind count = %v, want 1", got)
	}
	m.RecordDenial("DELETE", strings.Repeat("A", 64))
	if got := testutil.ToFloat64(m.denialsTotal.WithLabelValues("DELETE", "<unknown>")); got != 1 {
		t.Errorf("oversized kind count = %v, want 1", got)
	}
	m.RecordDenial("CONNECT", "HorizontalPodAutoscalerV2")
	if got := testutil.ToFloat64(m.denialsTotal.WithLabelValues("CONNECT", "HorizontalPodAutoscalerV2")); got != 1 {
		t.Errorf("valid kind count = %v, want 1", got)
	}

	m.RecordOwnerLookupError("Kustomization")
	m.RecordOwnerLookupError("HelmRelease")
	if got := testutil.ToFloat64(m.ownerLookupErrorsTotal.WithLabelValues("Kustomization")); got != 1 {
		t.Errorf("Kustomization owner lookup error count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.ownerLookupErrorsTotal.WithLabelValues("HelmRelease")); got != 1 {
		t.Errorf("HelmRelease owner lookup error count = %v, want 1", got)
	}

	// Nil receivers must not panic.
	var nilMetrics *Metrics
	nilMetrics.RecordRequest("UPDATE", "allowed_not_managed")
	nilMetrics.RecordDenial("UPDATE", "Pod")
	nilMetrics.RecordOwnershipConflict("Pod", "a/b", "c/d")
	nilMetrics.RecordOwnerLookupError("Kustomization")
	nilMetrics.RecordConfigUpdate("success")
	nilMetrics.SetConfigSyncSuccess(true)
	nilMetrics.SetCABundleValid(true)
	nilMetrics.StartTimer("UPDATE").ObserveDuration()
}

func TestConfigHealthMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetricsWithRegistry(reg)

	// config_updates_total{status="success"|"error"} must be pre-initialized to 0.
	if got := testutil.ToFloat64(m.configUpdatesTotal.WithLabelValues("success")); got != 0 {
		t.Errorf("initial success count = %v, want 0", got)
	}
	if got := testutil.ToFloat64(m.configUpdatesTotal.WithLabelValues("error")); got != 0 {
		t.Errorf("initial error count = %v, want 0", got)
	}

	m.RecordConfigUpdate("success")
	m.RecordConfigUpdate("error")
	if got := testutil.ToFloat64(m.configUpdatesTotal.WithLabelValues("success")); got != 1 {
		t.Errorf("recorded success count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.configUpdatesTotal.WithLabelValues("error")); got != 1 {
		t.Errorf("recorded error count = %v, want 1", got)
	}

	m.SetConfigSyncSuccess(true)
	if got := testutil.ToFloat64(m.configSyncSuccess); got != 1 {
		t.Errorf("configSyncSuccess = %v, want 1", got)
	}
	m.SetConfigSyncSuccess(false)
	if got := testutil.ToFloat64(m.configSyncSuccess); got != 0 {
		t.Errorf("configSyncSuccess = %v, want 0", got)
	}

	m.SetCABundleValid(true)
	if got := testutil.ToFloat64(m.vwcCABundleValid); got != 1 {
		t.Errorf("vwcCABundleValid = %v, want 1", got)
	}
	m.SetCABundleValid(false)
	if got := testutil.ToFloat64(m.vwcCABundleValid); got != 0 {
		t.Errorf("vwcCABundleValid = %v, want 0", got)
	}
}
