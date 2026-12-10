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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/pmialon/flux-drift-webhook/internal/config"
	"github.com/pmialon/flux-drift-webhook/internal/metrics"
)

const (
	injectCAAnnotation = "cert-manager.io/inject-ca-from"
	deployedInjectCA   = "flux-system/flux-drift-webhook"
)

func vwcScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := admissionregistrationv1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	return scheme
}

// deployedReconciler is the reconciler as deploy/base runs it: every flag at
// its default but --cert-manager-inject-ca-from. The knobs with a documented
// zero value (failure policy, timeout, service port) are left unset.
func deployedReconciler(c client.Client, reg *prometheus.Registry) *WebhookConfigReconciler {
	return &WebhookConfigReconciler{
		Client:                  c,
		Metrics:                 metrics.NewMetricsWithRegistry(reg),
		WebhookName:             config.WebhookName,
		WebhookNamespace:        config.FluxNamespaceDefault,
		FluxNamespace:           config.FluxNamespaceDefault,
		WebhookService:          "flux-drift-webhook",
		WebhookPath:             config.WebhookPath,
		CertManagerInjectCAFrom: deployedInjectCA,
		ResyncInterval:          time.Hour,
	}
}

func storedVWC(t *testing.T, c client.Client) *admissionregistrationv1.ValidatingWebhookConfiguration {
	t.Helper()
	vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: config.WebhookName}, vwc); err != nil {
		t.Fatalf("Get ValidatingWebhookConfiguration: %v", err)
	}
	return vwc
}

func TestReconcile_AppliesWhatDeployBaseShips(t *testing.T) {
	// deploy/base carries the ValidatingWebhookConfiguration the controller
	// applies, and the two are server-side appliers of that one object. Where
	// they differ, each run of one overwrites the other — and `rules` being an
	// atomic list, a GitOps applier would strip the webhook of its rules until
	// the next resync. Both are edited by hand; this is what keeps them equal.
	manifest, err := os.ReadFile(filepath.Join("..", "..", "deploy", "base", "flux-drift-webhook-validatingwebhookconfiguration.yaml"))
	if err != nil {
		t.Fatalf("read the deployed manifest: %v", err)
	}
	var shipped admissionregistrationv1.ValidatingWebhookConfiguration
	if err := yaml.Unmarshal(manifest, &shipped); err != nil {
		t.Fatalf("parse the deployed manifest: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(vwcScheme(t)).Build()

	if _, err := deployedReconciler(c, prometheus.NewRegistry()).Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	applied := storedVWC(t, c)
	if applied.Name != shipped.Name || applied.Annotations[injectCAAnnotation] != shipped.Annotations[injectCAAnnotation] {
		t.Errorf("applied %q with %s=%q, deploy/base ships %q with %q", applied.Name, injectCAAnnotation,
			applied.Annotations[injectCAAnnotation], shipped.Name, shipped.Annotations[injectCAAnnotation])
	}
	if !apiequality.Semantic.DeepEqual(applied.Webhooks, shipped.Webhooks) {
		got, _ := json.MarshalIndent(applied.Webhooks, "", "  ")
		want, _ := json.MarshalIndent(shipped.Webhooks, "", "  ")
		t.Errorf("the controller applies\n%s\nwhile deploy/base ships\n%s", got, want)
	}
}

func TestReconcile_TakesOverFieldsAnotherApplierSetDifferently(t *testing.T) {
	// A GitOps tool reconciling a manifest that disagrees with the flags holds
	// failurePolicy: Fail. The controller must not stop on the conflict — a
	// configuration it cannot apply is one it no longer repairs — and it applies
	// under the name every release has used: under another one, the fields of
	// the previous release stay owned by a manager that never comes back to
	// change or drop them.
	c := fake.NewClientBuilder().WithScheme(vwcScheme(t)).WithReturnManagedFields().Build()
	fail, none := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNone
	theirs := &admissionregistrationv1.ValidatingWebhookConfiguration{
		TypeMeta:   metav1.TypeMeta{APIVersion: "admissionregistration.k8s.io/v1", Kind: "ValidatingWebhookConfiguration"},
		ObjectMeta: metav1.ObjectMeta{Name: config.WebhookName},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name: "kustomize." + config.WebhookName, FailurePolicy: &fail, SideEffects: &none, AdmissionReviewVersions: []string{"v1"},
		}},
	}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(theirs)
	if err != nil {
		t.Fatalf("ToUnstructured: %v", err)
	}
	applyConfig := client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: content})
	if err := c.Apply(context.Background(), applyConfig, client.FieldOwner("kustomize-controller")); err != nil {
		t.Fatalf("apply as the other manager: %v", err)
	}

	if _, err := deployedReconciler(c, prometheus.NewRegistry()).Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	applied := storedVWC(t, c)
	for _, entry := range applied.Webhooks {
		if entry.FailurePolicy == nil || *entry.FailurePolicy != admissionregistrationv1.Ignore {
			t.Errorf("entry %s: failurePolicy = %v, want Ignore", entry.Name, entry.FailurePolicy)
		}
	}
	managers := map[string]metav1.ManagedFieldsOperationType{}
	for _, entry := range applied.ManagedFields {
		managers[entry.Manager] = entry.Operation
	}
	if managers["flux-drift-webhook"] != metav1.ManagedFieldsOperationApply {
		t.Errorf("field managers = %v, want flux-drift-webhook holding an Apply entry", managers)
	}
}

// faultyClient is a fake client on which one call of the next reconciliation
// can be made to fail.
type faultyClient struct {
	client.WithWatch
	gets      int
	failGet   int // the n-th Get from now fails; 0: none
	failApply bool
}

func newFaultyClient(t *testing.T) *faultyClient {
	t.Helper()
	f := &faultyClient{}
	f.WithWatch = fake.NewClientBuilder().WithScheme(vwcScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if f.gets++; f.gets == f.failGet {
				return errors.New("etcdserver: request timed out")
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			if f.failApply {
				return errors.New("apply forbidden")
			}
			return c.Apply(ctx, obj, opts...)
		},
	}).Build()
	return f
}

// failing arms the next reconciliation: its n-th Get fails (1 is the read
// before the apply, 2 the read after it), or its apply does.
func (f *faultyClient) failing(get int, apply bool) {
	f.gets, f.failGet, f.failApply = 0, get, apply
}

func sample(t *testing.T, reg *prometheus.Registry, family, labelValue string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != family {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelValue == "" || (len(m.GetLabel()) == 1 && m.GetLabel()[0].GetValue() == labelValue) {
				return m.GetCounter().GetValue() + m.GetGauge().GetValue()
			}
		}
	}
	t.Fatalf("no sample for %s %q", family, labelValue)
	return 0
}

func TestReconcile_OutcomeMetricsFollowEveryRun(t *testing.T) {
	// These series feed the shipped alerts. Each of them has to move in both
	// directions as the outcome changes: a gauge that a failure leaves where it
	// was reports a healthy controller for as long as the pod lives.
	type outcome struct{ success, failed, synced, caBundles float64 }
	c := newFaultyClient(t)
	reg := prometheus.NewRegistry()
	r := deployedReconciler(c, reg)
	injectCABundles := func() {
		vwc := storedVWC(t, c)
		for i := range vwc.Webhooks {
			vwc.Webhooks[i].ClientConfig.CABundle = []byte("pem")
		}
		if err := c.Update(context.Background(), vwc); err != nil {
			t.Fatalf("inject caBundles: %v", err)
		}
	}

	steps := []struct {
		name      string
		before    func()
		failGet   int
		failApply bool
		wantErr   bool
		want      outcome
	}{
		{name: "created from scratch, no caBundle yet", want: outcome{success: 1, synced: 1}},
		{name: "caBundles injected", before: injectCABundles, want: outcome{success: 2, synced: 1, caBundles: 1}},
		{name: "configuration cannot be read", failGet: 1, wantErr: true, want: outcome{success: 2, failed: 1, caBundles: 1}},
		{name: "recovered", want: outcome{success: 3, failed: 1, synced: 1, caBundles: 1}},
		{name: "apply refused", failApply: true, wantErr: true, want: outcome{success: 3, failed: 2, caBundles: 1}},
		{name: "recovered again", want: outcome{success: 4, failed: 2, synced: 1, caBundles: 1}},
		// Applied, but what the API server now holds is unknown: the caBundle
		// gauge must not keep vouching for it.
		{name: "applied configuration cannot be read back", failGet: 2, want: outcome{success: 5, failed: 2, synced: 1}},
	}
	for _, step := range steps {
		if step.before != nil {
			step.before()
		}
		c.failing(step.failGet, step.failApply)

		_, err := r.Reconcile(context.Background(), ctrl.Request{})

		if (err != nil) != step.wantErr {
			t.Fatalf("%s: Reconcile() error = %v, want an error: %v", step.name, err, step.wantErr)
		}
		got := outcome{
			success:   sample(t, reg, "flux_drift_webhook_config_updates_total", "success"),
			failed:    sample(t, reg, "flux_drift_webhook_config_updates_total", "error"),
			synced:    sample(t, reg, "flux_drift_webhook_config_sync_success", ""),
			caBundles: sample(t, reg, "flux_drift_webhook_vwc_cabundle_valid", ""),
		}
		if got != step.want {
			t.Errorf("%s: metrics = %+v, want %+v", step.name, got, step.want)
		}
	}
}

// emittedEvent is what the reconciler hands to the event recorder.
type emittedEvent struct {
	regarding                 runtime.Object
	eventType, reason, action string
}

type eventLog struct{ events []emittedEvent }

func (l *eventLog) Eventf(regarding, _ runtime.Object, eventType, reason, action, _ string, _ ...interface{}) {
	l.events = append(l.events, emittedEvent{regarding, eventType, reason, action})
}

func TestReconcile_EventsCanBeRecordedAgainstTheConfiguration(t *testing.T) {
	// events.k8s.io rejects an Event without an action, and the recorder builds
	// the reference an Event is listed under from the kind and name of the
	// object it is given. Missing either, every Event is dropped and
	// `kubectl describe` on the configuration shows nothing — while a recorder
	// faked in a test accepts them all.
	c := newFaultyClient(t)
	log := &eventLog{}
	r := deployedReconciler(c, prometheus.NewRegistry())
	r.EventRecorder = log

	c.failing(0, false)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	c.failing(0, true)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err == nil {
		t.Fatal("Reconcile() succeeded although the apply failed")
	}

	type outcome struct{ eventType, reason string }
	want := []outcome{
		{corev1.EventTypeWarning, "ConfigRecreated"},
		{corev1.EventTypeNormal, "ConfigUpdated"},
		{corev1.EventTypeWarning, "ConfigUpdateFailed"},
	}
	if len(log.events) != len(want) {
		t.Fatalf("%d events emitted, want %d: %+v", len(log.events), len(want), log.events)
	}
	wantKind := schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "ValidatingWebhookConfiguration"}
	for i, ev := range log.events {
		if got := (outcome{ev.eventType, ev.reason}); got != want[i] {
			t.Errorf("event %d = %+v, want %+v", i, got, want[i])
		}
		if ev.action == "" {
			t.Errorf("event %s carries no action", ev.reason)
		}
		object, err := meta.Accessor(ev.regarding)
		if err != nil {
			t.Fatalf("event %s: regarding object: %v", ev.reason, err)
		}
		if kind := ev.regarding.GetObjectKind().GroupVersionKind(); kind != wantKind || object.GetName() != config.WebhookName {
			t.Errorf("event %s regards %v %q, want %v %q", ev.reason, kind, object.GetName(), wantKind, config.WebhookName)
		}
	}
}
