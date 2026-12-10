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
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/pmialon/flux-drift-webhook/internal/config"
)

const ownerLookupErrorsMetric = "flux_drift_webhook_owner_lookup_errors_total"

// myApp is the Kustomization fluxKustomizeLabels names, holding content.
func myApp(content map[string]interface{}) *unstructured.Unstructured {
	return fluxOwner(kustomizationV1, "flux-system", "my-app", content)
}

// labelledObject is a bare object carrying labels, named as given; namespace
// is empty for a cluster-scoped object.
func labelledObject(t *testing.T, labels map[string]string, namespace, name string) []byte {
	t.Helper()
	return patched(t, buildTestJSON(labels, nil, nil, nil), func(obj map[string]interface{}) {
		meta := obj["metadata"].(map[string]interface{})
		meta["name"] = name
		if namespace == "" {
			delete(meta, "namespace")
			return
		}
		meta["namespace"] = namespace
	})
}

func TestHandle_CreateVetoMatchesInventoryIDsAsFluxWritesThem(t *testing.T) {
	// The squat veto compares against ids kustomize-controller and
	// helm-controller serialise with cli-utils. An id built any other way never
	// matches, and the declared object is then free to squat.
	create := func(kind metav1.GroupVersionKind, namespace, name string) admission.Request {
		req := podCreate(labelledObject(t, fluxKustomizeLabels, namespace, name), adminUser())
		req.Kind, req.Namespace, req.Name = kind, namespace, name
		return req
	}
	generated := func(req admission.Request) admission.Request {
		// With generateName the request carries no name; the object does by the
		// time validating admission runs.
		req.Name = ""
		return req
	}
	var (
		pod         = metav1.GroupVersionKind{Version: "v1", Kind: "Pod"}
		deployment  = metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
		crd         = metav1.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}
		clusterRole = metav1.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"}
		// Kinds that share a name with a built-in one and none of its rules.
		openshiftBinding = metav1.GroupVersionKind{Group: "authorization.openshift.io", Version: "v1", Kind: "RoleBinding"}
		azureNamespace   = metav1.GroupVersionKind{Group: "servicebus.azure.com", Version: "v1", Kind: "Namespace"}
	)
	tests := []struct {
		name     string
		req      admission.Request
		declared string
		want     string
	}{
		{"core kind", create(pod, "default", "test-pod"), "default_test-pod__Pod", ReasonDeniedCreateFluxLabels},
		{"grouped kind", create(deployment, "default", "web"), "default_web_apps_Deployment", ReasonDeniedCreateFluxLabels},
		{"cluster-scoped kind", create(crd, "", "widgets.example.com"),
			"_widgets.example.com_apiextensions.k8s.io_CustomResourceDefinition", ReasonDeniedCreateFluxLabels},
		{"RBAC name with colons", create(clusterRole, "", "system:tenant-reader"),
			"_system__tenant-reader_rbac.authorization.k8s.io_ClusterRole", ReasonDeniedCreateFluxLabels},
		{"colons outside the RBAC group are kept", create(openshiftBinding, "default", "system:deployers"),
			"default_system:deployers_authorization.openshift.io_RoleBinding", ReasonDeniedCreateFluxLabels},
		{"core Namespace has no namespace", namespaceCreate("tenant-a", labelledObject(t, fluxKustomizeLabels, "", "tenant-a")),
			"_tenant-a__Namespace", ReasonDeniedCreateFluxLabels},
		{"namespaced custom kind called Namespace keeps its own", create(azureNamespace, "default", "orders"),
			"default_orders_servicebus.azure.com_Namespace", ReasonDeniedCreateFluxLabels},
		{"name taken from the object", generated(create(pod, "default", "test-pod")),
			"default_test-pod__Pod", ReasonDeniedCreateFluxLabels},

		{"another namespace", create(pod, "default", "test-pod"), "other_test-pod__Pod", ReasonAllowedNotInOwnerInventory},
		{"another group", create(deployment, "default", "web"), "default_web_extensions_Deployment", ReasonAllowedNotInOwnerInventory},
		{"another kind", create(pod, "default", "test-pod"), "default_test-pod__ConfigMap", ReasonAllowedNotInOwnerInventory},
		{"another name", create(pod, "default", "test-pod"), "default_test-pod-2__Pod", ReasonAllowedNotInOwnerInventory},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := handlerWithOwners(t, myApp(inventoryOf(inventoryEntry(tt.declared))))

			if got := recordedDecision(t, handler, tt.req); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_NoAnnotationWaivesTheCreateVeto(t *testing.T) {
	// A waiver counts when it was on the object before the request: that is
	// what shows it came through Git. An object being created has no "before",
	// and whoever creates it writes its annotations.
	handler := handlerWithOwners(t, myApp(inventoryOf(inventoryEntry("default_test-pod__Pod"))))
	tests := []struct {
		name        string
		annotations map[string]string
	}{
		{"bypass annotation", bypassAnnotations},
		{"reconcile: disabled", reconcileDisabledAnnotations},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := podCreate(buildTestJSON(fluxKustomizeLabels, tt.annotations, nil, nil), adminUser())

			if got := recordedDecision(t, handler, req); got != ReasonDeniedCreateFluxLabels {
				t.Errorf("decision = %q, want %q", got, ReasonDeniedCreateFluxLabels)
			}
		})
	}
}

func TestHandle_CreateVetoSkipsUnreadableInventoryEntries(t *testing.T) {
	// One entry the webhook cannot read must not hide the ones after it.
	handler := handlerWithOwners(t, myApp(inventoryOf(
		"not-an-object",
		map[string]interface{}{"v": "v1"},
		map[string]interface{}{"id": int64(7)},
		inventoryEntry("default_test-pod__Pod"),
	)))
	req := podCreate(buildTestJSON(fluxKustomizeLabels, nil, nil, nil), adminUser())

	if got := recordedDecision(t, handler, req); got != ReasonDeniedCreateFluxLabels {
		t.Errorf("decision = %q, want %q", got, ReasonDeniedCreateFluxLabels)
	}
}

func TestHandle_CreateAllowReasonNamesTheStrongestEvidence(t *testing.T) {
	// A derived object can be cleared by several signals at once. The decision
	// label is what an operator reads to tell them apart, so the most specific
	// one is reported — and none of them outranks the inventory veto.
	declaring := myApp(inventoryOf(inventoryEntry("default_test-pod__Pod")))
	silent := myApp(inventoryOf(inventoryEntry("default_another-pod__Pod")))
	unreconciled := myApp(nil)
	tests := []struct {
		name   string
		owner  *unstructured.Unstructured
		owners []metav1.OwnerReference
		user   authenticationv1.UserInfo
		want   string
	}{
		{"not declared, controller ownerReference", silent, controllerOwnerRef(), adminUser(), ReasonAllowedOwnedResource},
		{"not declared, control-plane controller", silent, nil, endpointControllerUserInfo, ReasonAllowedSystemController},
		{"not declared, both", silent, controllerOwnerRef(), endpointControllerUserInfo, ReasonAllowedOwnedResource},
		{"not declared, nothing else", silent, nil, adminUser(), ReasonAllowedNotInOwnerInventory},
		{"not declared, ownerReference that is not a controller", silent, nonControllerOwnerRef(), adminUser(), ReasonAllowedNotInOwnerInventory},

		{"declared, controller ownerReference", declaring, controllerOwnerRef(), adminUser(), ReasonDeniedCreateFluxLabels},
		{"declared, control-plane controller", declaring, nil, endpointControllerUserInfo, ReasonDeniedCreateFluxLabels},

		{"inventory empty, controller ownerReference", unreconciled, controllerOwnerRef(), adminUser(), ReasonAllowedOwnedResource},
		{"inventory empty, control-plane controller", unreconciled, nil, endpointControllerUserInfo, ReasonAllowedSystemController},
		{"inventory empty, ownerReference that is not a controller", unreconciled, nonControllerOwnerRef(), adminUser(), ReasonDeniedCreateInventoryUnavail},
		{"inventory empty, nothing else", unreconciled, nil, adminUser(), ReasonDeniedCreateInventoryUnavail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := podCreate(createTestObjectWithOwner(fluxKustomizeLabels, tt.owners).Raw, tt.user)

			if got := recordedDecision(t, handlerWithOwners(t, tt.owner), req); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_OwnerLookupFailuresAreCounted(t *testing.T) {
	// flux_drift_webhook_owner_lookup_errors_total is how an enforce rollout
	// tells cache or RBAC trouble from a squat: it counts reads that failed,
	// and nothing else.
	nameOnly := map[string]string{config.KustomizeLabelName: "my-app"}
	tests := []struct {
		name      string
		handler   *DriftPreventionHandler
		labels    map[string]string
		wantKind  string
		wantCount float64
	}{
		{"Kustomization missing from the cache", handlerWithOwners(t), fluxKustomizeLabels, "Kustomization", 1},
		{"HelmRelease missing from the cache", handlerWithOwners(t), fluxHelmLabels, "HelmRelease", 1},
		{"owner read", handlerWithOwners(t, myApp(nil)), fluxKustomizeLabels, "Kustomization", 0},
		{"labels naming no owner namespace: nothing to read", handlerWithOwners(t), nameOnly, "Kustomization", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := instrumented(tt.handler)

			tt.handler.Handle(context.Background(), podCreate(buildTestJSON(tt.labels, nil, nil, nil), adminUser()))

			if got := seriesCount(t, reg, ownerLookupErrorsMetric, map[string]string{"owner_kind": tt.wantKind}); got != tt.wantCount {
				t.Errorf("%s{owner_kind=%q} = %v, want %v", ownerLookupErrorsMetric, tt.wantKind, got, tt.wantCount)
			}
			if tt.wantCount == 0 && seriesTotal(t, reg, ownerLookupErrorsMetric) != 0 {
				t.Errorf("unexpected %s series", ownerLookupErrorsMetric)
			}
		})
	}
}

func TestHandle_OwnersAreReadAtTheVersionsFluxServes(t *testing.T) {
	// The owner is fetched by a hard-coded group/version/kind. Stored under any
	// other version it is simply not found, and every decision that depends on
	// it silently falls back: no veto, no waiver, no tenant service account.
	tests := []struct {
		name   string
		owner  *unstructured.Unstructured
		labels map[string]string
	}{
		{"Kustomization v1", fluxOwner(kustomizationV1, "flux-system", "my-app",
			inventoryOf(inventoryEntry("default_test-pod__Pod"))), fluxKustomizeLabels},
		{"HelmRelease v2", fluxOwner(helmReleaseV2, "flux-system", "my-release",
			inventoryOf(inventoryEntry("default_test-pod__Pod"))), fluxHelmLabels},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := podCreate(buildTestJSON(tt.labels, nil, nil, nil), adminUser())

			if got := recordedDecision(t, handlerWithOwners(t, tt.owner), req); got != ReasonDeniedCreateFluxLabels {
				t.Errorf("decision = %q, want %q", got, ReasonDeniedCreateFluxLabels)
			}
		})
	}
}
