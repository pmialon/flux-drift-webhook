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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// handedOverInformer passes on the event handler the controller registers, so
// that the test delivers the watch events itself.
type handedOverInformer struct {
	*controllertest.FakeInformer
	handler chan toolscache.ResourceEventHandler
}

func (i *handedOverInformer) AddEventHandlerWithOptions(
	handler toolscache.ResourceEventHandler, options toolscache.HandlerOptions,
) (toolscache.ResourceEventHandlerRegistration, error) {
	registration, err := i.FakeInformer.AddEventHandlerWithOptions(handler, options)
	i.handler <- handler
	return registration, err
}

// reconciliations reports each completed reconciliation: ConfigUpdated is the
// last thing a successful one emits.
type reconciliations chan struct{}

func (r reconciliations) Eventf(_, _ runtime.Object, _, reason, _, _ string, _ ...interface{}) {
	if reason == "ConfigUpdated" {
		r <- struct{}{}
	}
}

// enqueued returns how many reconcile requests the controller has queued so
// far. The work queue counts them as they are added, which makes "this event
// starts no reconciliation" something to read rather than to wait for.
func enqueued(t *testing.T) float64 {
	t.Helper()
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var total float64
	for _, mf := range families {
		if mf.GetName() != "workqueue_adds_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, label := range m.GetLabel() {
				if label.GetName() == "name" && label.GetValue() == "webhook-config" {
					total += m.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

func TestSetupWithManager_WhichEventsStartAReconciliation(t *testing.T) {
	scheme := vwcScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	completed := make(reconciliations, 16)
	r := deployedReconciler(c, prometheus.NewRegistry())
	r.EventRecorder = completed
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	// Without that event the waits below would each run into their timeout:
	// say so at once.
	select {
	case <-completed:
	default:
		t.Fatal("Reconcile() emitted no ConfigUpdated event: nothing tells this test when a reconciliation is over")
	}
	managed := storedVWC(t, c)

	informer := &handedOverInformer{
		FakeInformer: controllertest.NewFakeInformer(controllertest.Synced),
		handler:      make(chan toolscache.ResourceEventHandler, 1),
	}
	watched := schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "ValidatingWebhookConfiguration"}
	skipNameValidation, classicQueue := true, false
	mgr, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:6443"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		// The classic queue counts a request the moment it is added; the
		// priority queue buffers additions and counts them later.
		Controller: crconfig.Controller{SkipNameValidation: &skipNameValidation, UsePriorityQueue: &classicQueue},
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return &informertest.FakeInformers{
				Scheme:         scheme,
				InformersByGVK: map[schema.GroupVersionKind]toolscache.SharedIndexInformer{watched: informer},
			}, nil
		},
		NewClient: func(*rest.Config, client.Options) (client.Client, error) { return c, nil },
	})
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("manager stopped with %v", err)
		}
	}()
	var deliver toolscache.ResourceEventHandler
	select {
	case deliver = <-informer.handler:
	case <-time.After(30 * time.Second):
		t.Fatal("the controller never registered for ValidatingWebhookConfiguration events")
	}

	// Before any event: a configuration deleted while nobody was watching
	// raises none, so the controller applies once on its own when it starts.
	select {
	case <-completed:
	case <-time.After(30 * time.Second):
		t.Fatal("the controller did not reconcile when it started")
	}

	edited := func(edit func(*admissionregistrationv1.ValidatingWebhookConfiguration)) *admissionregistrationv1.ValidatingWebhookConfiguration {
		vwc := managed.DeepCopy()
		edit(vwc)
		return vwc
	}
	another := edited(func(vwc *admissionregistrationv1.ValidatingWebhookConfiguration) { vwc.Name = "another-webhook" })
	withCABundle := edited(func(vwc *admissionregistrationv1.ValidatingWebhookConfiguration) {
		for i := range vwc.Webhooks {
			vwc.Webhooks[i].ClientConfig.CABundle = []byte("pem")
		}
	})
	failingClosed := edited(func(vwc *admissionregistrationv1.ValidatingWebhookConfiguration) {
		fail := admissionregistrationv1.Fail
		vwc.Webhooks[0].FailurePolicy = &fail
	})
	withoutInjection := edited(func(vwc *admissionregistrationv1.ValidatingWebhookConfiguration) {
		delete(vwc.Annotations, injectCAAnnotation)
	})
	anotherEdited := another.DeepCopy()
	anotherEdited.Webhooks = nil

	// The configuration is one object among all those of the cluster, and
	// cainjector rewrites its caBundle whenever the certificate rotates: the
	// controller must repair every change made to it, and wake up for nothing
	// else — a reconciliation writes the object, and so triggers the next event.
	events := []struct {
		name        string
		deliver     func()
		wantRequest bool
	}{
		{"created", func() { deliver.OnAdd(managed, false) }, true},
		{"deleted", func() { deliver.OnDelete(managed) }, true},
		{"webhook entry edited", func() { deliver.OnUpdate(managed, failingClosed) }, true},
		{"inject-ca-from annotation removed", func() { deliver.OnUpdate(managed, withoutInjection) }, true},
		{"caBundle injected", func() { deliver.OnUpdate(managed, withCABundle) }, false},
		{"another configuration created", func() { deliver.OnAdd(another, false) }, false},
		{"another configuration edited", func() { deliver.OnUpdate(another, anotherEdited) }, false},
		{"another configuration deleted", func() { deliver.OnDelete(another) }, false},
	}
	for _, event := range events {
		before := enqueued(t)

		event.deliver()

		requests := enqueued(t) - before
		if want := map[bool]float64{true: 1, false: 0}[event.wantRequest]; requests != want {
			t.Errorf("%s: %v reconcile request(s) queued, want %v", event.name, requests, want)
		}
		// Let the reconciliation finish: a request for a key still queued is
		// merged with it, and would not be counted.
		for ; requests > 0; requests-- {
			select {
			case <-completed:
			case <-time.After(30 * time.Second):
				t.Fatalf("%s: the queued reconciliation never completed", event.name)
			}
		}
	}
}
