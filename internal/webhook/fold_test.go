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

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/pmialon/flux-drift-webhook/internal/config"
)

// The API server keeps ten Update entries per object and merges the oldest
// into "ancient-changes". On an object Helm installed without server-side
// apply, helm-controller's entry is the only record that Flux applied it —
// and eleven status writes under distinct field-manager names, none of which
// reaches the webhook, fold it away.
func TestHandle_FoldedHelmInstall(t *testing.T) {
	const helmFields = `{"f:metadata":{"f:labels":{".":{},"f:helm.toolkit.fluxcd.io/name":{},"f:helm.toolkit.fluxcd.io/namespace":{}}},"f:spec":{"f:template":{}}}`
	update := func(manager, subresource, fields string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{
			Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate,
			Subresource: subresource, FieldsV1: metav1.NewFieldsV1(fields),
		}
	}
	installed := []metav1.ManagedFieldsEntry{update("helm-controller", "", helmFields)}
	folded := []metav1.ManagedFieldsEntry{
		update(foldedManager, "", helmFields),
		update("noise", "status", `{"f:status":{"f:phase":{}}}`),
	}
	template := func(image string) map[string]interface{} {
		return map[string]interface{}{"template": map[string]interface{}{"image": image}}
	}
	object := func(managedFields []metav1.ManagedFieldsEntry, image string) []byte {
		return buildTestJSON(fluxHelmLabels, nil, managedFields, template(image))
	}

	release := func(ids ...interface{}) *unstructured.Unstructured {
		return fluxOwner(helmReleaseV2, fluxHelmLabels[config.HelmLabelNamespace], fluxHelmLabels[config.HelmLabelName], inventoryOf(ids...))
	}
	declaring := release(inventoryEntry("default_test-pod__Pod"))
	notDeclaring := release(inventoryEntry("default_another-pod__Pod"))

	tests := []struct {
		name   string
		owners []*unstructured.Unstructured
		req    func() (before, after []byte)
		user   authenticationv1.UserInfo
		update string // expected decision of the UPDATE
		delete string // expected decision of a DELETE of old
	}{
		{
			name:   "declared by the HelmRelease: the folded entry stands for the install",
			owners: []*unstructured.Unstructured{declaring},
			req:    func() ([]byte, []byte) { return object(folded, "a"), object(folded, "b") },
			user:   adminUser(), update: ReasonDeniedUpdateFluxManaged, delete: ReasonDeniedDeleteFluxManaged,
		},
		{
			name:   "declared: a field outside the folded entry stays free",
			owners: []*unstructured.Unstructured{declaring},
			req: func() ([]byte, []byte) {
				return object(folded, "a"), buildTestJSON(fluxHelmLabels, map[string]string{"team": "a"}, folded, template("a"))
			},
			user: adminUser(), update: ReasonAllowedNoFieldConflict, delete: ReasonDeniedDeleteFluxManaged,
		},
		{
			name:   "declared: releasing the folded fields is tampering",
			owners: []*unstructured.Unstructured{declaring},
			req:    func() ([]byte, []byte) { return object(folded, "a"), object(nil, "a") },
			user:   adminUser(), update: ReasonDeniedManagedFieldsTampered, delete: ReasonDeniedDeleteFluxManaged,
		},
		{
			name:   "declared: lifecycle controllers still delete",
			owners: []*unstructured.Unstructured{declaring},
			req:    func() ([]byte, []byte) { return object(folded, "a"), object(folded, "a") },
			user:   gcControllerUserInfo, update: ReasonAllowedNoFieldConflict, delete: ReasonAllowedSystemController,
		},
		{
			name:   "not declared: labels inherited, many writers",
			owners: []*unstructured.Unstructured{notDeclaring},
			req:    func() ([]byte, []byte) { return object(folded, "a"), object(folded, "b") },
			user:   adminUser(), update: ReasonAllowedNoFluxManagedFields, delete: ReasonAllowedNoFluxManagedFields,
		},
		{
			// As with an intact helm-controller entry, an owner that cannot be
			// read takes no protection away.
			name: "HelmRelease unreadable: still the install",
			req:  func() ([]byte, []byte) { return object(folded, "a"), object(folded, "b") },
			user: adminUser(), update: ReasonDeniedUpdateFluxManaged, delete: ReasonDeniedDeleteFluxManaged,
		},
		{
			name:   "HelmRelease without an inventory: still the install",
			owners: []*unstructured.Unstructured{fluxOwner(helmReleaseV2, fluxHelmLabels[config.HelmLabelNamespace], fluxHelmLabels[config.HelmLabelName], nil)},
			req:    func() ([]byte, []byte) { return object(folded, "a"), object(folded, "b") },
			user:   adminUser(), update: ReasonDeniedUpdateFluxManaged, delete: ReasonDeniedDeleteFluxManaged,
		},
		{
			// The write under an eleventh field manager: Flux released nothing.
			name:   "the write that triggers the fold is not tampering",
			owners: []*unstructured.Unstructured{declaring},
			req: func() ([]byte, []byte) {
				return object(installed, "a"), buildTestJSON(fluxHelmLabels, map[string]string{"team": "a"}, folded, template("a"))
			},
			user: adminUser(), update: ReasonAllowedNoFieldConflict, delete: ReasonDeniedDeleteFluxManaged,
		},
		{
			name: "the write that triggers the fold, HelmRelease unreadable",
			req: func() ([]byte, []byte) {
				return object(installed, "a"), buildTestJSON(fluxHelmLabels, map[string]string{"team": "a"}, folded, template("a"))
			},
			user: adminUser(), update: ReasonAllowedNoFieldConflict, delete: ReasonDeniedDeleteFluxManaged,
		},
		{
			name:   "an entry of that name written through a sub-resource is not the fold",
			owners: []*unstructured.Unstructured{declaring},
			req: func() ([]byte, []byte) {
				throughStatus := []metav1.ManagedFieldsEntry{update(foldedManager, "status", helmFields)}
				return object(throughStatus, "a"), object(throughStatus, "b")
			},
			user: adminUser(), update: ReasonAllowedNoFluxManagedFields, delete: ReasonAllowedNoFluxManagedFields,
		},
		{
			name:   "a folded entry that cannot be read fails closed",
			owners: []*unstructured.Unstructured{declaring},
			req: func() ([]byte, []byte) {
				unreadable := []metav1.ManagedFieldsEntry{update(foldedManager, "", `{"f:spec":"not-a-map"}`)}
				return object(unreadable, "a"), object(unreadable, "b")
			},
			user: adminUser(), update: ReasonDeniedManagedFieldsError, delete: ReasonDeniedDeleteFluxManaged,
		},
		{
			name:   "nor does one that only the stored object carries",
			owners: []*unstructured.Unstructured{declaring},
			req: func() ([]byte, []byte) {
				unreadable := []metav1.ManagedFieldsEntry{update(foldedManager, "", `{"f:spec":"not-a-map"}`)}
				return object(unreadable, "a"), object(folded, "a")
			},
			user: adminUser(), update: ReasonDeniedManagedFieldsError, delete: ReasonDeniedDeleteFluxManaged,
		},
		{
			name:   "nor does it let a declared field change with it",
			owners: []*unstructured.Unstructured{declaring},
			req:    func() ([]byte, []byte) { return object(installed, "a"), object(folded, "b") },
			user:   adminUser(), update: ReasonDeniedUpdateFluxManaged, delete: ReasonDeniedDeleteFluxManaged,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldRaw, newRaw := tt.req()
			if got := recordedDecision(t, handlerWithOwners(t, tt.owners...), podUpdate(oldRaw, newRaw, tt.user)); got != tt.update {
				t.Errorf("update: decision = %q, want %q", got, tt.update)
			}
			if got := recordedDecision(t, handlerWithOwners(t, tt.owners...), podDelete(oldRaw, tt.user)); got != tt.delete {
				t.Errorf("delete: decision = %q, want %q", got, tt.delete)
			}
		})
	}

	t.Run("a Kustomization-owned object is not concerned", func(t *testing.T) {
		kustomization := fluxOwner(kustomizationV1, fluxKustomizeLabels[config.KustomizeLabelNamespace],
			fluxKustomizeLabels[config.KustomizeLabelName], inventoryOf(inventoryEntry("default_test-pod__Pod")))
		oldRaw := buildTestJSON(fluxKustomizeLabels, nil, folded, template("a"))
		newRaw := buildTestJSON(fluxKustomizeLabels, nil, folded, template("b"))
		if got := recordedDecision(t, handlerWithOwners(t, kustomization), podUpdate(oldRaw, newRaw, adminUser())); got != ReasonAllowedNoFluxManagedFields {
			t.Errorf("decision = %q, want %q", got, ReasonAllowedNoFluxManagedFields)
		}
	})

	t.Run("an entry left under helm-controller's name is the install, the folded one is not", func(t *testing.T) {
		// Folded entries of other writers next to a live helm-controller entry.
		others := []metav1.ManagedFieldsEntry{
			update("helm-controller", "", helmFields),
			update(foldedManager, "", `{"f:metadata":{"f:annotations":{"f:team":{}}}}`),
		}
		oldRaw := buildTestJSON(fluxHelmLabels, map[string]string{"team": "a"}, others, template("a"))
		newRaw := buildTestJSON(fluxHelmLabels, map[string]string{"team": "b"}, others, template("a"))
		if got := recordedDecision(t, handlerWithOwners(t, declaring), podUpdate(oldRaw, newRaw, adminUser())); got != ReasonAllowedNoFieldConflict {
			t.Errorf("decision = %q, want %q", got, ReasonAllowedNoFieldConflict)
		}
	})
}
