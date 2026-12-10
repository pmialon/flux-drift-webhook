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

package webhook

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// handlerWithNamespaces returns a handler whose cache holds the given
// namespaces, keyed by name, with their labels.
func handlerWithNamespaces(t *testing.T, namespaces map[string]map[string]string) *DriftPreventionHandler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	builder := fake.NewClientBuilder().WithScheme(scheme)
	for name, labels := range namespaces {
		builder = builder.WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}})
	}
	handler := newTestHandler()
	handler.Client = builder.Build()
	return handler
}

// namespaceCreate is the CREATE of a core Namespace: the API server sets the
// request namespace to the name of the namespace being created.
func namespaceCreate(name string, raw []byte) admission.Request {
	req := createAdmissionRequest(admissionv1.Create, runtime.RawExtension{Raw: raw}, name, name)
	req.Kind = metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"}
	req.UserInfo = adminUser()
	return req
}

func TestHandle_NamespaceLabelFilter(t *testing.T) {
	// --namespace-label narrows the webhook to opted-in namespaces. What it
	// cannot determine it must not exclude: a namespace the cache cannot serve
	// stays in scope.
	applied := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), nil)
	namespaces := map[string]map[string]string{
		"opted-in":    {"drift-prevention": "enabled"},
		"other-value": {"drift-prevention": "audit"},
		"unlabelled":  {"team": "a"},
	}
	tests := []struct {
		name       string
		labelValue string
		namespace  string
		want       string
	}{
		{name: "label present", namespace: "opted-in", want: ReasonDeniedDeleteFluxManaged},
		{name: "label present, any value accepted", namespace: "other-value", want: ReasonDeniedDeleteFluxManaged},
		{name: "label absent", namespace: "unlabelled", want: ReasonAllowedNamespaceFilter},
		{name: "required value matches", labelValue: "enabled", namespace: "opted-in", want: ReasonDeniedDeleteFluxManaged},
		{name: "required value differs", labelValue: "enabled", namespace: "other-value", want: ReasonAllowedNamespaceFilter},
		{name: "namespace unknown to the cache", namespace: "not-cached", want: ReasonDeniedDeleteFluxManaged},
		{name: "cluster-scoped object", namespace: "", want: ReasonDeniedDeleteFluxManaged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := handlerWithNamespaces(t, namespaces)
			handler.NamespaceLabel = "drift-prevention"
			handler.NamespaceLabelValue = tt.labelValue
			req := podDelete(applied, adminUser())
			req.Namespace = tt.namespace

			if got := recordedDecision(t, handler, req); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_NamespaceCreateScope(t *testing.T) {
	// A Namespace being created is not in the cache yet: its scope is read from
	// the request, the way the VWC namespaceSelector reads it.
	namespaceJSON := func(name string, labels map[string]string) []byte {
		return patched(t, buildTestJSON(labels, nil, nil, nil), func(obj map[string]interface{}) {
			obj["kind"] = "Namespace"
			meta := obj["metadata"].(map[string]interface{})
			meta["name"] = name
			delete(meta, "namespace")
			delete(obj, "spec")
		})
	}
	optedIn := merged(fluxKustomizeLabels, map[string]string{"drift-prevention": "enabled"})

	tests := []struct {
		name           string
		namespaceLabel string
		req            admission.Request
		want           string
	}{
		{
			name: "excluded namespace",
			req:  namespaceCreate("kube-system", namespaceJSON("kube-system", fluxKustomizeLabels)),
			want: ReasonAllowedNamespaceFilter,
		},
		{
			name: "any other namespace is evaluated",
			req:  namespaceCreate("tenant-a", namespaceJSON("tenant-a", fluxKustomizeLabels)),
			want: ReasonDeniedCreateInventoryUnavail,
		},
		{
			name: "label filter, label on the new namespace", namespaceLabel: "drift-prevention",
			req:  namespaceCreate("tenant-a", namespaceJSON("tenant-a", optedIn)),
			want: ReasonDeniedCreateInventoryUnavail,
		},
		{
			name: "label filter, label missing", namespaceLabel: "drift-prevention",
			req:  namespaceCreate("tenant-a", namespaceJSON("tenant-a", fluxKustomizeLabels)),
			want: ReasonAllowedNamespaceFilter,
		},
		{
			// Unreadable labels are not missing labels.
			name: "label filter, labels undecodable", namespaceLabel: "drift-prevention",
			req:  namespaceCreate("tenant-a", []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"tenant-a","labels":["a"]}}`)),
			want: ReasonDeniedMetadataError,
		},
		{
			// Azure Service Operator, among others, defines a namespaced kind
			// called Namespace. Only the core one names a namespace.
			name: "namespaced custom kind called Namespace",
			req: func() admission.Request {
				req := podCreate(buildTestJSON(fluxKustomizeLabels, nil, nil, nil), adminUser())
				req.Kind = metav1.GroupVersionKind{Group: "servicebus.azure.com", Version: "v1", Kind: "Namespace"}
				req.Name = "kube-system"
				return req
			}(),
			want: ReasonDeniedCreateInventoryUnavail,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestHandler()
			handler.NamespaceLabel = tt.namespaceLabel

			if got := recordedDecision(t, handler, tt.req); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

// failingCache gives handler a cache whose every read fails. It returns the
// kinds read, in order, and those read without a deadline inside the handler's
// fetch timeout.
func failingCache(handler *DriftPreventionHandler) (lookups, unbounded *[]string) {
	lookups, unbounded = new([]string), new([]string)
	handler.Client = fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			kind := obj.GetObjectKind().GroupVersionKind().Kind
			*lookups = append(*lookups, kind)
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > handler.NamespaceFetchTimeout {
				*unbounded = append(*unbounded, kind)
			}
			return errors.New("cache unavailable")
		},
	}).Build()
	return lookups, unbounded
}

func TestHandle_CacheLookupsCarryTheFetchTimeout(t *testing.T) {
	// A lookup still pending when the API server stops waiting for the webhook
	// becomes an unevaluated admission (failurePolicy: Ignore). Every read must
	// be bounded by --namespace-fetch-timeout, whichever check performs it.
	applied := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), nil)
	tests := []struct {
		name           string
		namespaceLabel string
		req            admission.Request
		wantLookups    []string
	}{
		{
			name: "namespace label filter, then owner inventory", namespaceLabel: "drift-prevention",
			req:         podCreate(buildTestJSON(fluxKustomizeLabels, nil, nil, nil), adminUser()),
			wantLookups: []string{"Namespace", "Kustomization"},
		},
		{
			name:        "namespace teardown",
			req:         podDelete(applied, adminUser()),
			wantLookups: []string{"Namespace"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestHandler()
			handler.NamespaceLabel = tt.namespaceLabel
			handler.NamespaceFetchTimeout = 150 * time.Millisecond
			lookups, unbounded := failingCache(handler)

			handler.Handle(context.Background(), tt.req)

			if !slices.Equal(*lookups, tt.wantLookups) {
				t.Fatalf("lookups = %v, want %v", *lookups, tt.wantLookups)
			}
			if len(*unbounded) != 0 {
				t.Errorf("lookups without a deadline within %s: %v", handler.NamespaceFetchTimeout, *unbounded)
			}
		})
	}
}

func TestHandle_UpdateReadsTheOwnerOnlyToWaiveARefusal(t *testing.T) {
	// UPDATEs of Flux-applied objects are the bulk of what the webhook sees:
	// every controller writing a field Flux does not declare. Those are decided
	// from the request alone. The owner's ignore rules are read once there is a
	// refusal for them to waive.
	flux := entries(fieldsOf("kustomize-controller", opApply, templateField))
	tests := []struct {
		name        string
		req         admission.Request
		wantLookups []string
	}{
		{"field Flux does not declare", podUpdate(podWith(flux, "a", "x"), podWith(flux, "a", "y"), adminUser()), nil},
		{"field Flux declares", podUpdate(podWith(flux, "a", "x"), podWith(flux, "b", "x"), adminUser()), []string{"Kustomization"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestHandler()
			lookups, _ := failingCache(handler)

			handler.Handle(context.Background(), tt.req)

			if !slices.Equal(*lookups, tt.wantLookups) {
				t.Errorf("lookups = %v, want %v", *lookups, tt.wantLookups)
			}
		})
	}
}
