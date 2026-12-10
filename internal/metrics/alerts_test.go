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
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/util/yaml"
)

type prometheusRuleDoc struct {
	Spec struct {
		Groups []struct {
			Name  string           `json:"name"`
			Rules []alertRuleEntry `json:"rules"`
		} `json:"groups"`
	} `json:"spec"`
}

type alertRuleEntry struct {
	Alert       string            `json:"alert"`
	Expr        string            `json:"expr"`
	For         string            `json:"for"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
}

var metricRefRegexp = regexp.MustCompile(`flux_drift_webhook_[a-z0-9_]+`)

// externalMetrics are the metrics the shipped alerts read that this webhook
// does not export. The list is explicit so that a misspelt name fails the
// contract instead of yielding an alert that can never fire.
var externalMetrics = map[string]bool{
	// Prometheus' own scrape health.
	"up": true,
	// kube-apiserver, k8s.io/apiserver/pkg/admission/metrics.
	"apiserver_admission_webhook_fail_open_count": true,
	"apiserver_admission_webhook_rejection_count": true,
}

// leaderOnlyGauges are set by the VWC controller, which runs on the leader
// only: every other replica exports the initial 0 for as long as it lives. A
// per-series comparison therefore fires forever on a healthy install, so an
// alert may only read them through max.
var leaderOnlyGauges = []string{
	"flux_drift_webhook_config_sync_success",
	"flux_drift_webhook_vwc_cabundle_valid",
}

// promQLWords are the functions, aggregations and operators the shipped
// expressions use. Outside a string, a selector or a grouping clause, any other
// identifier is read as a metric name.
var promQLWords = map[string]bool{
	"max": true, "sum": true, "rate": true, "increase": true, "histogram_quantile": true,
	"vector": true, "or": true, "unless": true, "offset": true,
}

var (
	stringLiteralRegexp = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	selectorRegexp      = regexp.MustCompile(`\{[^}]*\}|\[[^\]]*\]`)
	groupingRegexp      = regexp.MustCompile(`\b(by|without|on|ignoring)\s*\([^)]*\)`)
	// A number is matched together with its unit, so that the "m" of "15m" is
	// not taken for an identifier.
	tokenRegexp = regexp.MustCompile(`[0-9][0-9a-zA-Z_.]*|[a-zA-Z_:][a-zA-Z0-9_:]*`)
)

// metricNames returns the metric names a PromQL expression reads: what is left
// once strings, label matchers, range selectors, grouping clauses, numbers and
// the PromQL vocabulary are set aside. Strings go first, since a regex matcher
// may hold any of the delimiters the other patterns key on.
func metricNames(expr string) []string {
	for _, re := range []*regexp.Regexp{stringLiteralRegexp, selectorRegexp, groupingRegexp} {
		expr = re.ReplaceAllString(expr, " ")
	}
	var names []string
	for _, tok := range tokenRegexp.FindAllString(expr, -1) {
		if (tok[0] >= '0' && tok[0] <= '9') || promQLWords[tok] {
			continue
		}
		names = append(names, tok)
	}
	return names
}

func loadPrometheusRules(t *testing.T, data []byte) []alertRuleEntry {
	t.Helper()
	var doc prometheusRuleDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("failed to parse PrometheusRule YAML: %v", err)
	}
	if len(doc.Spec.Groups) != 1 {
		t.Fatalf("expected 1 rule group, got %d", len(doc.Spec.Groups))
	}
	return doc.Spec.Groups[0].Rules
}

func registeredMetricFamilies(t *testing.T) map[string]bool {
	t.Helper()
	reg := prometheus.NewRegistry()
	m := NewMetricsWithRegistry(reg)
	// Prime each vector collector so all 8 metric families appear in Gather().
	m.RecordRequest("UPDATE", "allowed_not_managed")
	m.RecordDenial("UPDATE", "ConfigMap")
	m.RecordOwnershipConflict("ConfigMap", "flux-system/a", "flux-system/b")
	m.RecordOwnerLookupError("Kustomization")
	m.RecordConfigUpdate("success")
	m.SetConfigSyncSuccess(true)
	m.SetCABundleValid(true)
	m.StartTimer("UPDATE").ObserveDuration()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	names := make(map[string]bool, len(families))
	for _, f := range families {
		names[f.GetName()] = true
	}
	return names
}

func normalizeMetricName(name string) string {
	for _, suffix := range []string{"_bucket", "_sum", "_count"} {
		if strings.HasSuffix(name, suffix) {
			return strings.TrimSuffix(name, suffix)
		}
	}
	return name
}

func delimitersBalanced(expr string) bool {
	var stack []rune
	pairs := map[rune]rune{')': '(', '}': '{', ']': '['}
	for _, r := range expr {
		switch r {
		case '(', '{', '[':
			stack = append(stack, r)
		case ')', '}', ']':
			if len(stack) == 0 || stack[len(stack)-1] != pairs[r] {
				return false
			}
			stack = stack[:len(stack)-1]
		}
	}
	return len(stack) == 0
}

func normalizeExpr(expr string) string {
	return strings.Join(strings.Fields(expr), " ")
}

// TestPrometheusRuleAlertContract ensures every shipped PrometheusRule alert in
// deploy/base reads only metrics that exist (registered here, or allow-listed
// in externalMetrics), reads the leader-only gauges through max, carries valid
// metadata and balanced PromQL syntax, and stays 1:1 aligned with the Helm
// chart template.
func TestPrometheusRuleAlertContract(t *testing.T) {
	basePath := filepath.Join("..", "..", "deploy", "base", "flux-drift-webhook-prometheusrule.yaml")
	raw, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatalf("read %s: %v", basePath, err)
	}
	rules := loadPrometheusRules(t, raw)

	wantAlerts := []string{
		"FluxDriftWebhookDown",
		"FluxDriftWebhookFailOpen",
		"FluxDriftWebhookFailClosed",
		"FluxDriftWebhookConfigUpdateFailing",
		"FluxDriftWebhookCABundleMissing",
		"FluxDriftWebhookDenySpike",
		"FluxDriftWebhookOwnershipConflict",
		"FluxDriftWebhookOwnerLookupErrors",
		"FluxDriftWebhookHighLatency",
	}
	if len(rules) != len(wantAlerts) {
		t.Fatalf("got %d alert rules, want %d", len(rules), len(wantAlerts))
	}

	knownMetrics := registeredMetricFamilies(t)
	for i, rule := range rules {
		if rule.Alert != wantAlerts[i] {
			t.Errorf("rule[%d].alert = %q, want %q", i, rule.Alert, wantAlerts[i])
		}
		assertValidAlertRule(t, rule, knownMetrics)
	}

	t.Run("matches Helm chart template", func(t *testing.T) {
		helmBin, err := exec.LookPath("helm")
		if err != nil {
			t.Skip("helm binary not in PATH; skipping chart PrometheusRule parity check")
		}
		chartDir := filepath.Join("..", "..", "charts", "flux-drift-webhook")
		// #nosec G204 -- helmBin comes from LookPath and arguments are fixed repository paths.
		out, err := exec.Command(helmBin, "template", "flux-drift-webhook", chartDir,
			"-n", "flux-system", "-s", "templates/prometheusrule.yaml").CombinedOutput()
		if err != nil {
			t.Fatalf("helm template failed: %v\n%s", err, out)
		}
		chartRules := loadPrometheusRules(t, out)
		if len(chartRules) != len(rules) {
			t.Fatalf("chart rendered %d alert rules, base has %d", len(chartRules), len(rules))
		}
		for i := range rules {
			assertValidAlertRule(t, chartRules[i], knownMetrics)
			if chartRules[i].Alert != rules[i].Alert {
				t.Errorf("rule[%d] alert mismatch: chart=%q base=%q", i, chartRules[i].Alert, rules[i].Alert)
			}
			if chartRules[i].Labels["severity"] != rules[i].Labels["severity"] {
				t.Errorf("alert %s severity mismatch: chart=%q base=%q",
					rules[i].Alert, chartRules[i].Labels["severity"], rules[i].Labels["severity"])
			}
			if chartRules[i].For != rules[i].For {
				t.Errorf("alert %s for mismatch: chart=%q base=%q", rules[i].Alert, chartRules[i].For, rules[i].For)
			}
			if normalizeExpr(chartRules[i].Expr) != normalizeExpr(rules[i].Expr) {
				t.Errorf("alert %s expr mismatch:\nchart: %s\nbase:  %s",
					rules[i].Alert, normalizeExpr(chartRules[i].Expr), normalizeExpr(rules[i].Expr))
			}
		}
	})
}

func assertValidAlertRule(t *testing.T, rule alertRuleEntry, knownMetrics map[string]bool) {
	t.Helper()
	if strings.TrimSpace(rule.Expr) == "" {
		t.Errorf("alert %s has empty expr", rule.Alert)
	}
	if !delimitersBalanced(rule.Expr) {
		t.Errorf("alert %s has unbalanced delimiters in expr: %s", rule.Alert, rule.Expr)
	}
	if rule.For != "" {
		if _, err := time.ParseDuration(rule.For); err != nil {
			t.Errorf("alert %s has invalid for duration %q: %v", rule.Alert, rule.For, err)
		}
	}
	sev := rule.Labels["severity"]
	if !slices.Contains([]string{"critical", "warning"}, sev) {
		t.Errorf("alert %s has unexpected severity %q", rule.Alert, sev)
	}
	if strings.TrimSpace(rule.Annotations["summary"]) == "" {
		t.Errorf("alert %s missing summary annotation", rule.Alert)
	}
	if strings.TrimSpace(rule.Annotations["description"]) == "" {
		t.Errorf("alert %s missing description annotation", rule.Alert)
	}
	for _, name := range metricNames(rule.Expr) {
		if !externalMetrics[name] && !knownMetrics[normalizeMetricName(name)] {
			t.Errorf("alert %s reads %q: not a metric this webhook registers, not in externalMetrics, not in promQLWords", rule.Alert, name)
		}
	}
	for _, ref := range metricRefRegexp.FindAllString(rule.Annotations["description"], -1) {
		baseName := normalizeMetricName(ref)
		if !knownMetrics[baseName] {
			t.Errorf("alert %s references unregistered metric %q (normalized %q)", rule.Alert, ref, baseName)
		}
	}
	for _, gauge := range leaderOnlyGauges {
		uses := regexp.MustCompile(`\b` + gauge + `\b`)
		underMax := regexp.MustCompile(`\bmax(\s+(by|without)\s*\([^)]*\))?\s*\(\s*` + gauge + `(\{[^}]*\})?\s*\)`)
		if len(uses.FindAllString(rule.Expr, -1)) != len(underMax.FindAllString(rule.Expr, -1)) {
			t.Errorf("alert %s reads %s outside max(...): the gauge is 0 on every replica but the leader, so the alert fires on a healthy install: %s",
				rule.Alert, gauge, normalizeExpr(rule.Expr))
		}
	}
}
