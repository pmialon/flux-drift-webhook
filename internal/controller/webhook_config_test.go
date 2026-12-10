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

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/pmialon/flux-drift-webhook/internal/config"
	"github.com/pmialon/flux-drift-webhook/internal/metrics"
)

func TestReconcile_Success(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = admissionregistrationv1.AddToScheme(scheme)

	existingVWC := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-webhook",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(existingVWC).
		Build()

	m := metrics.NewMetricsWithRegistry(prometheus.NewRegistry())
	webhookPath := "/validate"

	r := &WebhookConfigReconciler{
		Client:           fakeClient,
		Metrics:          m,
		WebhookName:      "test-webhook",
		WebhookNamespace: "flux-system",
		WebhookService:   "flux-drift-webhook",
		WebhookPath:      webhookPath,
		ResyncInterval:   5 * time.Minute,
	}

	result, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "test-webhook"},
	})
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if result.RequeueAfter != 5*time.Minute {
		t.Errorf("expected RequeueAfter=5m, got %v", result.RequeueAfter)
	}

	var vwc admissionregistrationv1.ValidatingWebhookConfiguration
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: "test-webhook"}, &vwc); err != nil {
		t.Fatalf("failed to get VWC: %v", err)
	}

	if len(vwc.Webhooks) != 2 {
		t.Fatalf("expected 2 webhook entries (kustomize + helm), got %d", len(vwc.Webhooks))
	}

	wantSelectors := map[string]string{
		"kustomize.test-webhook": "kustomize.toolkit.fluxcd.io/name",
		"helm.test-webhook":      "helm.toolkit.fluxcd.io/name",
	}
	for _, wh := range vwc.Webhooks {
		labelKey, known := wantSelectors[wh.Name]
		if !known {
			t.Errorf("unexpected webhook entry name %q", wh.Name)
			continue
		}
		assertWebhookEntry(t, wh, labelKey)
	}
}

func assertWebhookEntry(t *testing.T, wh admissionregistrationv1.ValidatingWebhook, labelKey string) {
	t.Helper()
	// One wildcard rule replaces what used to be a rule per discovered
	// GroupVersion, with the exclusions carried by CEL matchConditions.
	if len(wh.Rules) != 1 {
		t.Errorf("entry %s: expected the single wildcard rule, got %d", wh.Name, len(wh.Rules))
	} else if wh.Rules[0].APIGroups[0] != "*" {
		t.Errorf("entry %s: rule APIGroups = %v, want [*]", wh.Name, wh.Rules[0].APIGroups)
	}
	if want := len(config.ExcludedGroups()) + 1; len(wh.MatchConditions) != want {
		t.Errorf("entry %s: expected %d match conditions (excluded groups + sub-resource filter), got %d",
			wh.Name, want, len(wh.MatchConditions))
	}
	// The safety-critical fields must be part of the apply: a VWC recreated
	// from scratch after an out-of-band delete would otherwise get the
	// apiserver defaults (failurePolicy Fail, timeout 10s, no
	// namespaceSelector) and, with no caBundle, fail closed cluster-wide.
	if wh.FailurePolicy == nil || *wh.FailurePolicy != admissionregistrationv1.Ignore {
		t.Errorf("entry %s: FailurePolicy = %v, want Ignore", wh.Name, wh.FailurePolicy)
	}
	if wh.TimeoutSeconds == nil || *wh.TimeoutSeconds != 3 {
		t.Errorf("entry %s: TimeoutSeconds = %v, want 3", wh.Name, wh.TimeoutSeconds)
	}
	if wh.MatchPolicy == nil || *wh.MatchPolicy != admissionregistrationv1.Equivalent {
		t.Errorf("entry %s: MatchPolicy = %v, want Equivalent", wh.Name, wh.MatchPolicy)
	}
	if wh.NamespaceSelector == nil || len(wh.NamespaceSelector.MatchExpressions) != 1 {
		t.Errorf("entry %s: expected a namespaceSelector with 1 matchExpression", wh.Name)
	} else {
		nsExpr := wh.NamespaceSelector.MatchExpressions[0]
		if nsExpr.Key != "kubernetes.io/metadata.name" || nsExpr.Operator != metav1.LabelSelectorOpNotIn {
			t.Errorf("entry %s: namespaceSelector = %s %s, want NotIn on kubernetes.io/metadata.name",
				wh.Name, nsExpr.Key, nsExpr.Operator)
		}
		// Order matters: the values list is atomic under SSA, so it must
		// mirror the deployed manifests exactly or the two appliers churn.
		wantNS := []string{"kube-system", "kube-public", "kube-node-lease", "flux-system"}
		if len(nsExpr.Values) != len(wantNS) {
			t.Errorf("entry %s: namespaceSelector values = %v, want %v", wh.Name, nsExpr.Values, wantNS)
		} else {
			for i, ns := range wantNS {
				if nsExpr.Values[i] != ns {
					t.Errorf("entry %s: namespaceSelector values[%d] = %q, want %q", wh.Name, i, nsExpr.Values[i], ns)
				}
			}
		}
	}
	if wh.ObjectSelector == nil || len(wh.ObjectSelector.MatchExpressions) != 1 {
		t.Errorf("entry %s: expected an objectSelector with 1 matchExpression", wh.Name)
		return
	}
	expr := wh.ObjectSelector.MatchExpressions[0]
	if expr.Key != labelKey || expr.Operator != metav1.LabelSelectorOpExists {
		t.Errorf("entry %s: expected Exists selector on %s, got %s %s", wh.Name, labelKey, expr.Key, expr.Operator)
	}
}

func TestReconcile_EmitsConfigUpdatedEvent(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = admissionregistrationv1.AddToScheme(scheme)

	existingVWC := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "test-webhook"},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(existingVWC).
		Build()

	m := metrics.NewMetricsWithRegistry(prometheus.NewRegistry())
	recorder := events.NewFakeRecorder(10)

	r := &WebhookConfigReconciler{
		Client:           fakeClient,
		Metrics:          m,
		EventRecorder:    recorder,
		WebhookName:      "test-webhook",
		WebhookNamespace: "flux-system",
		WebhookService:   "flux-drift-webhook",
		WebhookPath:      "/validate",
		ResyncInterval:   5 * time.Minute,
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "test-webhook"},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	select {
	case ev := <-recorder.Events:
		if !strings.Contains(ev, "Normal ConfigUpdated") {
			t.Errorf("expected a Normal ConfigUpdated event, got %q", ev)
		}
	default:
		t.Error("expected a ConfigUpdated event to be emitted, got none")
	}

	// Steady state must not warn: the VWC existed before the apply.
	select {
	case ev := <-recorder.Events:
		t.Errorf("expected no further event when the VWC already exists, got %q", ev)
	default:
	}
}

// A VWC deleted out-of-band is recreated by the reconciler, but without the
// cert-manager caBundle annotation (manifest-only) admission calls fail TLS.
// That window is fail-open only because the apply carries failurePolicy Ignore,
// and it must be observable: the reconciler emits a Warning event.
func TestReconcile_RecreationEmitsWarning(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = admissionregistrationv1.AddToScheme(scheme)

	// No pre-existing VWC: this reconcile recreates it from scratch.
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	m := metrics.NewMetricsWithRegistry(prometheus.NewRegistry())
	recorder := events.NewFakeRecorder(10)

	r := &WebhookConfigReconciler{
		Client:           fakeClient,
		Metrics:          m,
		EventRecorder:    recorder,
		WebhookName:      "test-webhook",
		WebhookNamespace: "flux-system",
		WebhookService:   "flux-drift-webhook",
		WebhookPath:      "/validate",
		ResyncInterval:   5 * time.Minute,
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "test-webhook"},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	select {
	case ev := <-recorder.Events:
		if !strings.Contains(ev, "Warning ConfigRecreated") {
			t.Errorf("expected a Warning ConfigRecreated event first, got %q", ev)
		}
	default:
		t.Fatal("expected a ConfigRecreated event on from-scratch recreation, got none")
	}

	// The recreated object must carry the fail-open safety defaults.
	var vwc admissionregistrationv1.ValidatingWebhookConfiguration
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: "test-webhook"}, &vwc); err != nil {
		t.Fatalf("failed to get recreated VWC: %v", err)
	}
	for _, wh := range vwc.Webhooks {
		if wh.FailurePolicy == nil || *wh.FailurePolicy != admissionregistrationv1.Ignore {
			t.Errorf("recreated entry %s: FailurePolicy = %v, want Ignore (fail-open without a caBundle)",
				wh.Name, wh.FailurePolicy)
		}
		if wh.NamespaceSelector == nil {
			t.Errorf("recreated entry %s: no namespaceSelector — system namespaces would be intercepted", wh.Name)
		}
	}
}

// The webhook's own namespace joins the exclusion list exactly once, appended
// after the control-plane trio, then the operator extras in their given order —
// matching the deployed manifests exactly (the list is atomic under SSA).
func TestExcludedNamespaces(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		fluxNS    string
		extras    []string
		want      []string
	}{
		{"flux-system appended", "flux-system", "", nil,
			[]string{"kube-system", "kube-public", "kube-node-lease", "flux-system"}},
		{"custom namespace appended", "webhook-system", "", nil,
			[]string{"kube-system", "kube-public", "kube-node-lease", "webhook-system"}},
		{"dedicated webhook namespace excludes distinct flux namespace", "webhook-system", "flux-system", []string{"ci"},
			[]string{"kube-system", "kube-public", "kube-node-lease", "webhook-system", "flux-system", "ci"}},
		{"same webhook and flux namespace not duplicated", "flux-system", "flux-system", []string{"ci"},
			[]string{"kube-system", "kube-public", "kube-node-lease", "flux-system", "ci"}},
		{"control-plane namespace not duplicated", "kube-system", "", nil,
			[]string{"kube-system", "kube-public", "kube-node-lease"}},
		{"empty namespace ignored", "", "", nil,
			[]string{"kube-system", "kube-public", "kube-node-lease"}},
		{"extras appended in order after the built-ins", "flux-system", "", []string{"ci", "preview"},
			[]string{"kube-system", "kube-public", "kube-node-lease", "flux-system", "ci", "preview"}},
		{"extras deduplicated against built-ins and themselves", "flux-system", "", []string{"flux-system", "ci", "", "ci"},
			[]string{"kube-system", "kube-public", "kube-node-lease", "flux-system", "ci"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &WebhookConfigReconciler{
				WebhookNamespace:        tt.namespace,
				FluxNamespace:           tt.fluxNS,
				ExtraExcludedNamespaces: tt.extras,
			}
			got := r.buildWebhookEntry("kustomize.test", config.KustomizeLabelName, nil).
				NamespaceSelector.MatchExpressions[0].Values
			if !slices.Equal(got, tt.want) {
				t.Errorf("namespaceSelector values = %v, want %v", got, tt.want)
			}
		})
	}
}

// The failurePolicy/timeoutSeconds knobs flow into both entries; empty/zero
// fall back to the safe defaults (Ignore, 3) so a zero-value reconciler — the
// pre-knob configuration — behaves identically.
func TestBuildWebhookEntry_Knobs(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		r := &WebhookConfigReconciler{WebhookNamespace: "flux-system"}
		entry := r.buildWebhookEntry("kustomize.test", "kustomize.toolkit.fluxcd.io/name", wildcardRules())
		if entry.FailurePolicy == nil || *entry.FailurePolicy != admissionregistrationv1.Ignore {
			t.Errorf("default FailurePolicy = %v, want Ignore", entry.FailurePolicy)
		}
		if entry.TimeoutSeconds == nil || *entry.TimeoutSeconds != 3 {
			t.Errorf("default TimeoutSeconds = %v, want 3", entry.TimeoutSeconds)
		}
	})
	t.Run("overrides", func(t *testing.T) {
		r := &WebhookConfigReconciler{
			WebhookNamespace:        "flux-system",
			FailurePolicy:           admissionregistrationv1.Fail,
			TimeoutSeconds:          10,
			ExtraExcludedNamespaces: []string{"ci"},
		}
		entry := r.buildWebhookEntry("helm.test", "helm.toolkit.fluxcd.io/name", wildcardRules())
		if entry.FailurePolicy == nil || *entry.FailurePolicy != admissionregistrationv1.Fail {
			t.Errorf("FailurePolicy = %v, want Fail", entry.FailurePolicy)
		}
		if entry.TimeoutSeconds == nil || *entry.TimeoutSeconds != 10 {
			t.Errorf("TimeoutSeconds = %v, want 10", entry.TimeoutSeconds)
		}
		values := entry.NamespaceSelector.MatchExpressions[0].Values
		if values[len(values)-1] != "ci" {
			t.Errorf("namespaceSelector values = %v, want the extra namespace appended last", values)
		}
	})
}

func TestWildcardRules(t *testing.T) {
	rules := wildcardRules()

	if len(rules) != 1 {
		t.Fatalf("wildcardRules() returned %d rules, want exactly 1", len(rules))
	}
	rule := rules[0]

	for _, tc := range []struct {
		field string
		got   []string
	}{
		{"APIGroups", rule.APIGroups},
		{"APIVersions", rule.APIVersions},
	} {
		if len(tc.got) != 1 || tc.got[0] != "*" {
			t.Errorf("%s = %v, want [*]", tc.field, tc.got)
		}
	}

	// "*" selects every resource but no sub-resource. The two through which
	// the API server stores metadata on the parent must be named, or a
	// `patch <resource>/status` rewrites labels, annotations and
	// ownerReferences without the webhook ever being called.
	if want := []string{"*", "*/status", "*/finalize"}; !slices.Equal(rule.Resources, want) {
		t.Errorf("Resources = %v, want %v", rule.Resources, want)
	}

	// Cluster-scoped Flux-managed objects must stay covered; Namespaced scope
	// would make `kubectl delete namespace` an unguarded mass-delete primitive.
	if rule.Scope == nil || *rule.Scope != admissionregistrationv1.AllScopes {
		t.Errorf("Scope = %v, want %q", rule.Scope, admissionregistrationv1.AllScopes)
	}

	wantOps := []admissionregistrationv1.OperationType{
		admissionregistrationv1.Create,
		admissionregistrationv1.Update,
		admissionregistrationv1.Delete,
	}
	if len(rule.Operations) != len(wantOps) {
		t.Fatalf("Operations = %v, want %v", rule.Operations, wantOps)
	}
	for i, op := range wantOps {
		if rule.Operations[i] != op {
			t.Errorf("Operations[%d] = %v, want %v", i, rule.Operations[i], op)
		}
	}
}

func TestMatchConditions(t *testing.T) {
	t.Run("one condition per excluded group, then the sub-resource filter", func(t *testing.T) {
		r := &WebhookConfigReconciler{}
		excluded := config.ExcludedGroups()

		got := matchConditions()
		if len(got) != len(excluded)+1 {
			t.Fatalf("matchConditions() returned %d conditions, want %d (one per excluded group + the sub-resource filter)",
				len(got), len(excluded)+1)
		}
		if last := got[len(got)-1]; last.Expression != subresourceMetadataExpression {
			t.Errorf("last condition = %q, want the sub-resource filter", last.Expression)
		}
		for i, group := range excluded {
			wantExpr := `request.resource.group != "` + group + `"`
			if got[i].Expression != wantExpr {
				t.Errorf("condition %d expression = %q, want %q", i, got[i].Expression, wantExpr)
			}
			if !strings.Contains(got[i].Name, group) {
				t.Errorf("condition %d name = %q, want it to mention %q", i, got[i].Name, group)
			}
		}

		// Both webhook entries must carry them, or the unguarded one reopens the
		// self-interception hole the exclusion exists to close.
		for _, entry := range []admissionregistrationv1.ValidatingWebhook{
			r.buildWebhookEntry("kustomize.test", "kustomize.toolkit.fluxcd.io/name", wildcardRules()),
			r.buildWebhookEntry("helm.test", "helm.toolkit.fluxcd.io/name", wildcardRules()),
		} {
			if len(entry.MatchConditions) != len(got) {
				t.Errorf("entry %q carries %d match conditions, want %d",
					entry.Name, len(entry.MatchConditions), len(got))
			}
		}
	})

	t.Run("names are unique", func(t *testing.T) {
		// The API server rejects a webhook whose match conditions share a name.
		seen := map[string]bool{}
		for _, c := range matchConditions() {
			if seen[c.Name] {
				t.Errorf("duplicate match condition name %q", c.Name)
			}
			seen[c.Name] = true
		}
	})

	t.Run("admissionregistration is excluded", func(t *testing.T) {
		var found bool
		for _, c := range matchConditions() {
			if strings.Contains(c.Expression, config.ExcludedGroupAdmission) {
				found = true
			}
		}
		if !found {
			t.Errorf("no match condition excludes %q — the webhook could intercept writes to its own configuration",
				config.ExcludedGroupAdmission)
		}
	})
}

func TestVWCNeedsReconcile(t *testing.T) {
	r := &WebhookConfigReconciler{
		WebhookName:      "test-webhook",
		WebhookNamespace: "flux-system",
		WebhookService:   "flux-drift-webhook",
		WebhookPath:      "/validate",
	}
	base := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-webhook",
			ResourceVersion: "1",
			Annotations:     map[string]string{certManagerInjectCAAnnotation: "flux-system/flux-drift-webhook"},
		},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			r.buildWebhookEntry("kustomize.test-webhook", config.KustomizeLabelName, wildcardRules()),
			r.buildWebhookEntry("helm.test-webhook", config.HelmLabelName, wildcardRules()),
		},
	}

	t.Run("ignores caBundle-only update from cainjector", func(t *testing.T) {
		updated := base.DeepCopy()
		updated.ResourceVersion = "2"
		updated.Webhooks[0].ClientConfig.CABundle = []byte("cert-pem")
		updated.Webhooks[1].ClientConfig.CABundle = []byte("cert-pem")
		if vwcNeedsReconcile(base, updated, "test-webhook", "flux-system/flux-drift-webhook") {
			t.Error("expected false for caBundle-only update (would loop with cainjector)")
		}
	})

	t.Run("reconciles when rules are tampered", func(t *testing.T) {
		updated := base.DeepCopy()
		updated.Webhooks[0].Rules = nil
		if !vwcNeedsReconcile(base, updated, "test-webhook", "flux-system/flux-drift-webhook") {
			t.Error("expected true when rules are modified")
		}
	})

	t.Run("reconciles when failurePolicy is altered", func(t *testing.T) {
		updated := base.DeepCopy()
		failPolicy := admissionregistrationv1.Fail
		updated.Webhooks[0].FailurePolicy = &failPolicy
		if !vwcNeedsReconcile(base, updated, "test-webhook", "flux-system/flux-drift-webhook") {
			t.Error("expected true when failurePolicy is modified")
		}
	})

	t.Run("reconciles when managed cert-manager annotation is removed", func(t *testing.T) {
		updated := base.DeepCopy()
		updated.Annotations = nil
		if !vwcNeedsReconcile(base, updated, "test-webhook", "flux-system/flux-drift-webhook") {
			t.Error("expected true when managed cert-manager.io/inject-ca-from annotation is stripped")
		}
	})

	t.Run("ignores unrelated VWC", func(t *testing.T) {
		other := base.DeepCopy()
		other.Name = "other-webhook"
		other.Webhooks = nil
		if vwcNeedsReconcile(base, other, "test-webhook", "") {
			t.Error("expected false for unrelated VWC name")
		}
	})
}

func TestReconcile_GetErrorPropagated(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = admissionregistrationv1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
				return errors.New("forbidden")
			},
		}).
		Build()

	reg := prometheus.NewRegistry()
	m := metrics.NewMetricsWithRegistry(reg)
	recorder := events.NewFakeRecorder(10)

	r := &WebhookConfigReconciler{
		Client:           fakeClient,
		Metrics:          m,
		EventRecorder:    recorder,
		WebhookName:      "test-webhook",
		WebhookNamespace: "flux-system",
		WebhookService:   "flux-drift-webhook",
		WebhookPath:      "/validate",
		ResyncInterval:   5 * time.Minute,
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "test-webhook"},
	}); err == nil {
		t.Fatal("expected Reconcile() to propagate non-NotFound Get error")
	}

	select {
	case ev := <-recorder.Events:
		if !strings.Contains(ev, "Warning ConfigUpdateFailed") {
			t.Errorf("expected ConfigUpdateFailed event, got %q", ev)
		}
	default:
		t.Error("expected ConfigUpdateFailed event on Get error")
	}

	if got := gaugeValue(t, reg, "flux_drift_webhook_config_sync_success"); got != 0 {
		t.Errorf("config_sync_success = %v, want 0", got)
	}
}

func TestReconcile_CustomServicePortCertManagerAndCABundleGauge(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = admissionregistrationv1.AddToScheme(scheme)

	existing := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "test-webhook"},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()

	reg := prometheus.NewRegistry()
	m := metrics.NewMetricsWithRegistry(reg)

	r := &WebhookConfigReconciler{
		Client:                  fakeClient,
		Metrics:                 m,
		WebhookName:             "test-webhook",
		WebhookNamespace:        "flux-system",
		WebhookService:          "custom-svc",
		WebhookServicePort:      8443,
		WebhookPath:             "/validate",
		CertManagerInjectCAFrom: "flux-system/custom-cert",
		ResyncInterval:          5 * time.Minute,
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "test-webhook"},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	var vwc admissionregistrationv1.ValidatingWebhookConfiguration
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: "test-webhook"}, &vwc); err != nil {
		t.Fatalf("Get VWC: %v", err)
	}
	if vwc.Annotations[certManagerInjectCAAnnotation] != "flux-system/custom-cert" {
		t.Errorf("inject-ca-from annotation = %q, want flux-system/custom-cert", vwc.Annotations[certManagerInjectCAAnnotation])
	}
	for _, wh := range vwc.Webhooks {
		if wh.ClientConfig.Service == nil || wh.ClientConfig.Service.Name != "custom-svc" {
			t.Errorf("entry %s service = %+v, want custom-svc", wh.Name, wh.ClientConfig.Service)
		}
		if wh.ClientConfig.Service.Port == nil || *wh.ClientConfig.Service.Port != 8443 {
			t.Errorf("entry %s service port = %v, want 8443", wh.Name, wh.ClientConfig.Service.Port)
		}
	}
	if got := gaugeValue(t, reg, "flux_drift_webhook_config_sync_success"); got != 1 {
		t.Errorf("config_sync_success = %v, want 1", got)
	}
	// No caBundle on the fake VWC yet -> gauge is 0.
	if got := gaugeValue(t, reg, "flux_drift_webhook_vwc_cabundle_valid"); got != 0 {
		t.Errorf("vwc_cabundle_valid = %v, want 0 before caBundle injection", got)
	}

	// Simulate cainjector populating caBundle on both entries.
	for i := range vwc.Webhooks {
		vwc.Webhooks[i].ClientConfig.CABundle = []byte("fake-ca-bundle")
	}
	if err := fakeClient.Update(context.Background(), &vwc); err != nil {
		t.Fatalf("Update VWC with caBundle: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "test-webhook"},
	}); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	if got := gaugeValue(t, reg, "flux_drift_webhook_vwc_cabundle_valid"); got != 1 {
		t.Errorf("vwc_cabundle_valid = %v, want 1 after caBundle injection", got)
	}
}

func gaugeValue(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() == name && len(mf.GetMetric()) > 0 {
			return mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("gauge %q not found in registry (collected %d metrics)", name, testutil.CollectAndCount(reg))
	return 0
}

func TestSetupWithManagerAndEdgeHelpers(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = admissionregistrationv1.AddToScheme(scheme)

	mgr, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:6443"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             crconfig.Controller{SkipNameValidation: new(true)},
	})
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	r := &WebhookConfigReconciler{
		Client:           mgr.GetClient(),
		WebhookName:      "test-webhook",
		WebhookNamespace: "flux-system",
		WebhookService:   "flux-drift-webhook",
		WebhookPath:      "/validate",
		ResyncInterval:   5 * time.Minute,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager() error = %v", err)
	}

	// Edge cases of helper functions.
	if vwcNeedsReconcile(nil, nil, "test-webhook", "") {
		t.Error("vwcNeedsReconcile(nil, nil) = true, want false")
	}
	nonVWC := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "test-webhook"}}
	if vwcNeedsReconcile(nonVWC, nonVWC, "test-webhook", "") {
		t.Error("vwcNeedsReconcile(ConfigMap) = true, want false")
	}
	if got := stripCABundles(nil); got != nil {
		t.Errorf("stripCABundles(nil) = %v, want nil", got)
	}
	if allCABundlesPresent(nil) {
		t.Error("allCABundlesPresent(nil) = true, want false")
	}
	partial := []admissionregistrationv1.ValidatingWebhook{
		{ClientConfig: admissionregistrationv1.WebhookClientConfig{CABundle: []byte("pem")}},
		{ClientConfig: admissionregistrationv1.WebhookClientConfig{}},
	}
	if allCABundlesPresent(partial) {
		t.Error("allCABundlesPresent(partial) = true, want false when one entry is empty")
	}
}

func TestReconcile_ApplyErrorAndAnnotatedRecreation(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = admissionregistrationv1.AddToScheme(scheme)

	t.Run("Apply failure emits ConfigUpdateFailed and sets sync gauge 0", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Apply: func(_ context.Context, _ client.WithWatch, _ runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
					return errors.New("apply forbidden")
				},
			}).
			Build()
		reg := prometheus.NewRegistry()
		recorder := events.NewFakeRecorder(10)
		r := &WebhookConfigReconciler{
			Client:           fakeClient,
			Metrics:          metrics.NewMetricsWithRegistry(reg),
			EventRecorder:    recorder,
			WebhookName:      "test-webhook",
			WebhookNamespace: "flux-system",
			WebhookService:   "flux-drift-webhook",
			WebhookPath:      "/validate",
			ResyncInterval:   5 * time.Minute,
		}
		if _, err := r.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "test-webhook"},
		}); err == nil {
			t.Fatal("expected Reconcile() to fail when Apply returns an error")
		}
		if got := gaugeValue(t, reg, "flux_drift_webhook_config_sync_success"); got != 0 {
			t.Errorf("config_sync_success = %v, want 0", got)
		}
		select {
		case ev := <-recorder.Events:
			if !strings.Contains(ev, "Warning ConfigUpdateFailed") {
				t.Errorf("expected Warning ConfigUpdateFailed, got %q", ev)
			}
		default:
			t.Error("expected ConfigUpdateFailed event")
		}
	})

	t.Run("from-scratch recreation with CertManagerInjectCAFrom emits annotated ConfigRecreated", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		reg := prometheus.NewRegistry()
		recorder := events.NewFakeRecorder(10)
		r := &WebhookConfigReconciler{
			Client:                  fakeClient,
			Metrics:                 metrics.NewMetricsWithRegistry(reg),
			EventRecorder:           recorder,
			WebhookName:             "test-webhook",
			WebhookNamespace:        "flux-system",
			WebhookService:          "flux-drift-webhook",
			WebhookPath:             "/validate",
			CertManagerInjectCAFrom: "flux-system/flux-drift-webhook",
			ResyncInterval:          5 * time.Minute,
		}
		if _, err := r.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "test-webhook"},
		}); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		select {
		case ev := <-recorder.Events:
			if !strings.Contains(ev, "Warning ConfigRecreated") || !strings.Contains(ev, "cert-manager.io/inject-ca-from=flux-system/flux-drift-webhook") {
				t.Errorf("expected annotated ConfigRecreated event, got %q", ev)
			}
		default:
			t.Fatal("expected ConfigRecreated event on annotated recreation")
		}
	})
}
