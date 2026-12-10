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
	"maps"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/pmialon/flux-drift-webhook/internal/metrics"
)

// The API versions Flux serves its owners at, spelled out rather than taken
// from the handler: a wrong version there reads nothing from a real cluster,
// and a fixture built from the same constant would never notice.
var (
	kustomizationV1 = schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"}
	helmReleaseV2   = schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}
)

// fluxOwner builds an owning Kustomization or HelmRelease out of content
// (its spec and status).
func fluxOwner(gvk schema.GroupVersionKind, namespace, name string, content map[string]interface{}) *unstructured.Unstructured {
	owner := &unstructured.Unstructured{Object: maps.Clone(content)}
	if owner.Object == nil {
		owner.Object = map[string]interface{}{}
	}
	owner.SetGroupVersionKind(gvk)
	owner.SetNamespace(namespace)
	owner.SetName(name)
	return owner
}

// handlerWithOwners returns a handler whose cache holds owners and nothing
// else, and which recognises the built-in control-plane identities.
func handlerWithOwners(t *testing.T, owners ...*unstructured.Unstructured) *DriftPreventionHandler {
	t.Helper()
	scheme := runtime.NewScheme()
	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, owner := range owners {
		gvk := owner.GroupVersionKind()
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
		builder = builder.WithObjects(owner)
	}
	handler := newTestHandlerWithSystemSAs()
	handler.Client = builder.Build()
	return handler
}

// inventoryOf is the status of an owner whose inventory holds entries.
func inventoryOf(entries ...interface{}) map[string]interface{} {
	return map[string]interface{}{
		"status": map[string]interface{}{"inventory": map[string]interface{}{"entries": entries}},
	}
}

// inventoryEntry is an inventory entry the way Flux writes it.
func inventoryEntry(id string) map[string]interface{} {
	return map[string]interface{}{"id": id, "v": "v1"}
}

// podCreate is a CREATE of the test Pod by user.
func podCreate(raw []byte, user authenticationv1.UserInfo) admission.Request {
	req := createAdmissionRequest(admissionv1.Create, runtime.RawExtension{Raw: raw}, "default", "test-pod")
	req.UserInfo = user
	return req
}

// instrumented gives handler a registry of its own and returns it, for the
// tests that read more than the decision label.
func instrumented(handler *DriftPreventionHandler) *prometheus.Registry {
	reg := prometheus.NewRegistry()
	handler.Metrics = metrics.NewMetricsWithRegistry(reg)
	return reg
}

// seriesCount returns how often the series of family carrying exactly the
// given labels was incremented (counter) or observed (histogram); 0 when
// there is no such series.
func seriesCount(t *testing.T, reg *prometheus.Registry, family string, labels map[string]string) float64 {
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
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			if len(got) != len(labels) {
				continue
			}
			match := true
			for k, v := range labels {
				match = match && got[k] == v
			}
			if !match {
				continue
			}
			if h := m.GetHistogram(); h != nil {
				return float64(h.GetSampleCount())
			}
			return m.GetCounter().GetValue()
		}
	}
	return 0
}

// seriesTotal returns the number of series family currently exposes.
func seriesTotal(t *testing.T, reg *prometheus.Registry, family string) int {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() == family {
			return len(mf.GetMetric())
		}
	}
	return 0
}
