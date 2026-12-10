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
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/pmialon/flux-drift-webhook/internal/config"
)

// The tests in this file pin the limits the design accepts (AGENTS.md "Known
// Limits (by design)", README "Known Limits"): requests the webhook lets
// through on purpose. They exist so that closing one of them is a decision
// taken with its trade-off in view, not the side effect of a refactoring.

func TestLimit_CreateNamingAnOwnerThatDoesNotDeclareIt(t *testing.T) {
	// The CREATE veto is a squat guard: it knows the ids Flux declared, not who
	// may carry Flux labels. An id the named owner does not list is a derived
	// object, whoever creates it — and without a Flux fieldManager it is not
	// protected afterwards either.
	handler := newHandlerWithOwnerInventory(t, "default_another-pod__Pod")
	raw := buildTestJSON(fluxKustomizeLabels, nil, nil, map[string]interface{}{"template": "a"})

	create := createAdmissionRequest(admissionv1.Create, runtime.RawExtension{Raw: raw}, "default", "test-pod")
	create.UserInfo = adminUser()
	if got := recordedDecision(t, handler, create); got != ReasonAllowedNotInOwnerInventory {
		t.Errorf("CREATE decision = %q, want %q", got, ReasonAllowedNotInOwnerInventory)
	}

	edited := buildTestJSON(fluxKustomizeLabels, nil, nil, map[string]interface{}{"template": "b"})
	if got := recordedDecision(t, handler, podUpdate(raw, edited, adminUser())); got != ReasonAllowedNoFluxManagedFields {
		t.Errorf("later UPDATE decision = %q, want %q", got, ReasonAllowedNoFluxManagedFields)
	}

	del := createAdmissionRequest(admissionv1.Delete, runtime.RawExtension{}, "default", "test-pod")
	del.OldObject = runtime.RawExtension{Raw: raw}
	del.UserInfo = adminUser()
	if got := recordedDecision(t, handler, del); got != ReasonAllowedNoFluxManagedFields {
		t.Errorf("later DELETE decision = %q, want %q", got, ReasonAllowedNoFluxManagedFields)
	}
}

func TestLimit_CreateWithForgedOwnerReferenceWhenInventoryUnreadable(t *testing.T) {
	// The API server does not validate ownerReferences on CREATE, and with no
	// inventory to consult the controller reference is all there is to tell a
	// derived object from a squat. Refusing it would block every operator
	// child (EndpointSlice, CertificateRequest, …) whenever the cache lags.
	ghostOwner := map[string]string{
		config.KustomizeLabelName:      "not-in-cache",
		config.KustomizeLabelNamespace: "flux-system",
	}
	tests := []struct {
		name    string
		handler *DriftPreventionHandler
		labels  map[string]string
	}{
		{"no cache client", newTestHandler(), fluxKustomizeLabels},
		{"owner not found", newHandlerWithOwnerInventory(t, "default_test-pod__Pod"), ghostOwner},
		{"owner not reconciled yet (empty inventory)", newHandlerWithOwnerInventory(t), fluxKustomizeLabels},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := createAdmissionRequest(admissionv1.Create,
				createTestObjectWithOwner(tt.labels, controllerOwnerRef()), "default", "test-pod")
			req.UserInfo = adminUser()

			if got := recordedDecision(t, tt.handler, req); got != ReasonAllowedOwnedResource {
				t.Errorf("decision = %q, want %q", got, ReasonAllowedOwnedResource)
			}
		})
	}
}

func TestLimit_UpdateOfFieldsGitDoesNotDeclare(t *testing.T) {
	// Protection is per field, read from Flux's managedFields: the property
	// that lets an autoscaler own .spec.replicas lets anyone with patch rights
	// write whatever Git is silent on.
	podSpec := func(obj map[string]interface{}) map[string]interface{} {
		template := obj["spec"].(map[string]interface{})["template"].(map[string]interface{})
		return template["spec"].(map[string]interface{})
	}
	tests := []struct {
		name   string
		mutate func(obj map[string]interface{})
	}{
		{"initContainers added", func(obj map[string]interface{}) {
			podSpec(obj)["initContainers"] = []interface{}{map[string]interface{}{"name": "init", "image": "busybox"}}
		}},
		{"serviceAccountName set", func(obj map[string]interface{}) { podSpec(obj)["serviceAccountName"] = "privileged" }},
		{"hostNetwork set", func(obj map[string]interface{}) { podSpec(obj)["hostNetwork"] = true }},
		{"rollout paused", func(obj map[string]interface{}) { obj["spec"].(map[string]interface{})["paused"] = true }},
		{"finalizer added", func(obj map[string]interface{}) {
			obj["metadata"].(map[string]interface{})["finalizers"] = []interface{}{"example.com/hold"}
		}},
	}
	oldRaw := deploymentJSON(fluxKustomizeLabels, realisticDeploymentManagedFields(), "nginx:1.0", 1)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := deploymentUpdateRequest(oldRaw, patched(t, oldRaw, tt.mutate))

			if got := recordedDecision(t, newTestHandler(), req); got != ReasonAllowedNoFieldConflict {
				t.Errorf("decision = %q, want %q", got, ReasonAllowedNoFieldConflict)
			}
		})
	}

	t.Run("declared in Git, the same field is pinned", func(t *testing.T) {
		declared := fluxManagedFieldsRaw(`{"f:spec":{"f:template":{"f:spec":{"f:serviceAccountName":{}}}}}`)
		withAccount := func(name string) []byte {
			return patched(t, deploymentJSON(fluxKustomizeLabels, declared, "nginx:1.0", 1),
				func(obj map[string]interface{}) { podSpec(obj)["serviceAccountName"] = name })
		}
		req := deploymentUpdateRequest(withAccount("app"), withAccount("privileged"))

		if got := recordedDecision(t, newTestHandler(), req); got != ReasonDeniedUpdateFluxManaged {
			t.Errorf("decision = %q, want %q", got, ReasonDeniedUpdateFluxManaged)
		}
	})
}

func TestLimit_UndeclaredTTLOnFinishedJob(t *testing.T) {
	// Lifecycle controllers must stay able to delete: a TTL Git does not
	// declare is a field like any other, and the Job it expires is then
	// removed by the TTL-after-finished controller.
	finished := patched(t,
		buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), map[string]interface{}{"template": "same"}),
		func(obj map[string]interface{}) {
			obj["apiVersion"], obj["kind"] = "batch/v1", "Job"
			obj["status"] = map[string]interface{}{"succeeded": int64(1)}
		})
	expiring := patched(t, finished, func(obj map[string]interface{}) {
		obj["spec"].(map[string]interface{})["ttlSecondsAfterFinished"] = int64(0)
	})
	jobKind := metav1.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}

	update := podUpdate(finished, expiring, adminUser())
	update.Kind = jobKind
	if got := recordedDecision(t, newTestHandler(), update); got != ReasonAllowedNoFieldConflict {
		t.Errorf("UPDATE decision = %q, want %q", got, ReasonAllowedNoFieldConflict)
	}

	del := createAdmissionRequest(admissionv1.Delete, runtime.RawExtension{}, "default", "test-pod")
	del.Kind = jobKind
	del.OldObject = runtime.RawExtension{Raw: expiring}
	del.UserInfo = ttlControllerUserInfo
	if got := recordedDecision(t, newTestHandlerWithSystemSAs(), del); got != ReasonAllowedSystemController {
		t.Errorf("DELETE decision = %q, want %q", got, ReasonAllowedSystemController)
	}
}

func TestLimit_RootIgnorePointerWaivesNothing(t *testing.T) {
	// Flux reads the "" pointer as "ignore the whole object". The webhook does
	// not follow: the field set cannot hold the root path, so the rule waives
	// neither an edit to a declared field nor — the documented guarantee — a
	// wipe of managedFields, which would disarm the field check for good.
	handler := newHandlerWithOwnerIgnore(t, ignoreEntry(nil, ""))
	applied := deploymentJSON(fluxKustomizeLabels, realisticDeploymentManagedFields(), "nginx:1.0", 1)
	tests := []struct {
		name   string
		newRaw []byte
		want   string
	}{
		{"managedFields wiped", deploymentJSON(fluxKustomizeLabels, nil, "nginx:1.0", 1), ReasonDeniedManagedFieldsTampered},
		{"managedFields wiped alongside an undeclared edit", deploymentJSON(fluxKustomizeLabels, nil, "nginx:1.0", 2), ReasonDeniedManagedFieldsTampered},
		{"declared field edited", deploymentJSON(fluxKustomizeLabels, realisticDeploymentManagedFields(), "nginx:2.0", 1), ReasonDeniedUpdateFluxManaged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recordedDecision(t, handler, deploymentUpdateRequest(applied, tt.newRaw)); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLimit_OwnerReferenceChangesThatNameNoNewOwner(t *testing.T) {
	// Only a reference to an owner the object did not have hands it to the
	// garbage collector. Dropping references, reordering them or flipping their
	// flags changes who is waited for, not who can get the object deleted.
	yes, no := true, false
	a := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "a", UID: "uid-a", Controller: &no, BlockOwnerDeletion: &no}
	b := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "b", UID: "uid-b"}
	flagged := func(controller, block *bool) metav1.OwnerReference {
		ref := a
		ref.Controller, ref.BlockOwnerDeletion = controller, block
		return ref
	}
	tests := []struct {
		name     string
		old, new []metav1.OwnerReference
	}{
		{"last reference removed", []metav1.OwnerReference{a}, nil},
		{"one of two removed", []metav1.OwnerReference{a, b}, []metav1.OwnerReference{b}},
		{"reordered", []metav1.OwnerReference{a, b}, []metav1.OwnerReference{b, a}},
		{"controller set", []metav1.OwnerReference{a}, []metav1.OwnerReference{flagged(&yes, &no)}},
		{"blockOwnerDeletion set", []metav1.OwnerReference{a}, []metav1.OwnerReference{flagged(&no, &yes)}},
		{"both flags dropped", []metav1.OwnerReference{a}, []metav1.OwnerReference{flagged(nil, nil)}},
	}
	plain := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := podUpdate(withOwnerRefs(t, plain, tt.old...), withOwnerRefs(t, plain, tt.new...), adminUser())

			if got := recordedDecision(t, newTestHandler(), req); got != ReasonAllowedNoFieldConflict {
				t.Errorf("decision = %q, want %q", got, ReasonAllowedNoFieldConflict)
			}
		})
	}
}
