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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// These tests read the registry the way a scrape does and spell out the
// numbers and label values the README documents: alerts and dashboards are
// written against those, not against this package's constants.

// series is one scraped series: a counter's value or, for a histogram, the
// sum of its observations and its bucket bounds.
type series struct {
	labels map[string]string
	value  float64
	sum    float64
	bounds []float64
}

func scrape(t *testing.T, reg *prometheus.Registry, family string) []series {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var out []series
	for _, mf := range families {
		if mf.GetName() != family {
			continue
		}
		for _, m := range mf.GetMetric() {
			s := series{labels: map[string]string{}, value: m.GetCounter().GetValue(), sum: m.GetHistogram().GetSampleSum()}
			for _, pair := range m.GetLabel() {
				s.labels[pair.GetName()] = pair.GetValue()
			}
			for _, bucket := range m.GetHistogram().GetBucket() {
				s.bounds = append(s.bounds, bucket.GetUpperBound())
			}
			out = append(out, s)
		}
	}
	return out
}

func TestOwnershipConflictSeriesStopAtTheDocumentedCap(t *testing.T) {
	const pairs, tracked = 300, 256
	reg := prometheus.NewRegistry()
	m := NewMetricsWithRegistry(reg)

	for i := range pairs {
		m.RecordOwnershipConflict("ConfigMap", fmt.Sprintf("tenant-%d/app", i), "flux-system/app")
	}

	conflicts := scrape(t, reg, "flux_drift_webhook_ownership_conflicts_total")
	if len(conflicts) != tracked+1 {
		t.Fatalf("%d series for %d owner pairs, want %d tracked and one for the rest", len(conflicts), pairs, tracked)
	}
	var overflow float64
	for _, s := range conflicts {
		if s.labels["previous_owner"] == "<overflow>" && s.labels["new_owner"] == "<overflow>" {
			overflow = s.value
		}
	}
	if overflow != pairs-tracked {
		t.Errorf("<overflow> series = %v, want the %d conflicts past the cap", overflow, pairs-tracked)
	}
}

func TestLabelValuesTakenFromTheRequestAreBounded(t *testing.T) {
	// Operation and kind are copied from the AdmissionReview. Whoever reaches
	// the webhook port can post one, with any string in them: each new value
	// must not become a new series held in memory for the life of the pod.
	reg := prometheus.NewRegistry()
	m := NewMetricsWithRegistry(reg)

	for i := range 50 {
		operation, kind := fmt.Sprintf("OPERATION-%d", i), fmt.Sprintf("Kind/%d", i)
		m.RecordRequest(operation, "allowed_not_managed")
		m.RecordDenial(operation, kind)
		m.RecordOwnershipConflict(kind, "tenant-a/app", "tenant-b/app")
		m.StartTimer(operation).ObserveDuration()
	}

	for _, family := range []string{
		"flux_drift_webhook_requests_total",
		"flux_drift_webhook_denials_total",
		"flux_drift_webhook_ownership_conflicts_total",
		"flux_drift_webhook_latency_seconds",
	} {
		if got := len(scrape(t, reg, family)); got != 1 {
			t.Errorf("%s: %d series after 50 made-up operations and kinds, want 1", family, got)
		}
	}
}

func TestConfigUpdateOutcomesAreExposedBeforeTheFirstUpdate(t *testing.T) {
	// rate() and increase() need two samples of a series. One that first shows
	// up at 1 hides exactly the event the alert is for: the first failure.
	reg := prometheus.NewRegistry()
	NewMetricsWithRegistry(reg)

	exposed := map[string]float64{}
	for _, s := range scrape(t, reg, "flux_drift_webhook_config_updates_total") {
		exposed[s.labels["status"]] = s.value
	}

	for _, status := range []string{"success", "error"} {
		if value, ok := exposed[status]; !ok || value != 0 {
			t.Errorf("status=%q: exposed=%v value=%v, want a series at 0", status, ok, value)
		}
	}
}

func TestLatencyHistogramIsInSecondsAndResolvesTheTimeoutRegion(t *testing.T) {
	const pause = 2 * time.Millisecond
	reg := prometheus.NewRegistry()
	m := NewMetricsWithRegistry(reg)

	start := time.Now()
	timer := m.StartTimer("UPDATE")
	time.Sleep(pause)
	timer.ObserveDuration()
	elapsed := time.Since(start)

	latency := scrape(t, reg, "flux_drift_webhook_latency_seconds")
	if len(latency) != 1 {
		t.Fatalf("%d latency series, want 1", len(latency))
	}
	if sum := latency[0].sum; sum < pause.Seconds() || sum > elapsed.Seconds() {
		t.Errorf("observed %v for a request that took between %v and %v: not in seconds", sum, pause, elapsed)
	}

	// The API server gives up on the webhook after 3s by default, and
	// failurePolicy: Ignore then admits the request unevaluated. Requests on
	// their way there must be told apart from those already past it.
	var approaching, past bool
	for _, bound := range latency[0].bounds {
		approaching = approaching || (bound > 1 && bound < 3)
		past = past || bound >= 3
	}
	if !approaching || !past {
		t.Errorf("buckets resolve neither side of the 3s timeout (between 1s and 3s: %v, at 3s or more: %v)", approaching, past)
	}
}
