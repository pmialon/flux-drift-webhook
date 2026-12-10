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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	opApply  = metav1.ManagedFieldsOperationApply
	opUpdate = metav1.ManagedFieldsOperationUpdate

	templateField = `{"f:spec":{"f:template":{}}}`
	otherField    = `{"f:spec":{"f:other":{}}}`
)

// fieldsOf is one managedFields entry; an empty fieldsV1 leaves the entry
// without any.
func fieldsOf(manager string, operation metav1.ManagedFieldsOperationType, fieldsV1 string) metav1.ManagedFieldsEntry {
	entry := metav1.ManagedFieldsEntry{Manager: manager, Operation: operation}
	if fieldsV1 != "" {
		entry.FieldsV1 = metav1.NewFieldsV1(fieldsV1)
	}
	return entry
}

func entries(e ...metav1.ManagedFieldsEntry) []metav1.ManagedFieldsEntry { return e }

// podWith is the test Pod with the given managedFields and spec.
func podWith(managedFields []metav1.ManagedFieldsEntry, template, other string) []byte {
	return buildTestJSON(fluxKustomizeLabels, nil, managedFields, map[string]interface{}{"template": template, "other": other})
}

func TestHandle_WhichManagedFieldsEntriesProveFluxApplied(t *testing.T) {
	// The Flux fieldManager is the proof of management: too narrow a match and
	// a Flux-applied object is taken for one that merely inherited its labels,
	// too wide and any client naming itself alike pins fields nobody declared.
	tests := []struct {
		name    string
		managed []metav1.ManagedFieldsEntry
		want    string
	}{
		{"kustomize-controller apply", entries(fieldsOf("kustomize-controller", opApply, templateField)), ReasonDeniedUpdateFluxManaged},
		{"kustomize-controller apply, versioned", entries(fieldsOf("kustomize-controller/v1.4.0", opApply, templateField)), ReasonDeniedUpdateFluxManaged},
		{"helm-controller apply", entries(fieldsOf("helm-controller", opApply, templateField)), ReasonDeniedUpdateFluxManaged},
		{"helm-controller apply, versioned", entries(fieldsOf("helm-controller/v1.2.0", opApply, templateField)), ReasonDeniedUpdateFluxManaged},
		{
			"field declared by the first of two Flux entries",
			entries(fieldsOf("kustomize-controller", opApply, templateField), fieldsOf("helm-controller", opUpdate, otherField)),
			ReasonDeniedUpdateFluxManaged,
		},
		{
			"field declared after an entry holding no fields",
			entries(fieldsOf("helm-controller", opUpdate, ""), fieldsOf("kustomize-controller", opApply, templateField)),
			ReasonDeniedUpdateFluxManaged,
		},

		// On anything but a release's object a helm-controller update is its
		// own bookkeeping (the finalizer on a HelmRelease), not an install.
		{"helm-controller update", entries(fieldsOf("helm-controller", opUpdate, templateField)), ReasonAllowedNoFluxManagedFields},
		// kustomize-controller only ever applies server-side.
		{"kustomize-controller update", entries(fieldsOf("kustomize-controller", opUpdate, templateField)), ReasonAllowedNoFluxManagedFields},
		{"kustomize-controller update, versioned", entries(fieldsOf("kustomize-controller/v1.4.0", opUpdate, templateField)), ReasonAllowedNoFluxManagedFields},
		{"another client applying", entries(fieldsOf("kubectl-client-side-apply", opApply, templateField)), ReasonAllowedNoFluxManagedFields},
		{"name extending a Flux manager", entries(fieldsOf("kustomize-controller-backup", opApply, templateField)), ReasonAllowedNoFluxManagedFields},
		{"name ending in a Flux manager", entries(fieldsOf("my-helm-controller", opApply, templateField)), ReasonAllowedNoFluxManagedFields},
		{"Flux entry holding no fields", entries(fieldsOf("kustomize-controller", opApply, "")), ReasonAllowedNoFluxManagedFields},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := podUpdate(podWith(tt.managed, "a", "x"), podWith(tt.managed, "b", "x"), adminUser())

			if got := recordedDecision(t, newTestHandler(), req); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_HelmUpdateEntryProvesAnInstallOnlyOnAReleaseObject(t *testing.T) {
	// A release installed without server-side apply is recorded as an Update
	// entry of helm-controller — and so is the finalizer helm-controller puts
	// on a HelmRelease that a Kustomization applies. The HelmRelease labels
	// tell the two apart.
	tests := []struct {
		name      string
		labels    map[string]string
		manager   string
		operation metav1.ManagedFieldsOperationType
		want      string
	}{
		{"release object", fluxHelmLabels, "helm-controller", opUpdate, ReasonDeniedUpdateFluxManaged},
		{"release object, versioned manager", fluxHelmLabels, "helm-controller/v1.2.0", opUpdate, ReasonDeniedUpdateFluxManaged},
		{"object of a Kustomization", fluxKustomizeLabels, "helm-controller", opUpdate, ReasonAllowedNoFluxManagedFields},
		{"release object, kustomize-controller update", fluxHelmLabels, "kustomize-controller", opUpdate, ReasonAllowedNoFluxManagedFields},
		{"release object, entry under no recorded operation", fluxHelmLabels, "helm-controller", "", ReasonAllowedNoFluxManagedFields},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			managed := entries(fieldsOf(tt.manager, tt.operation, templateField))
			pod := func(template string) []byte {
				return buildTestJSON(tt.labels, nil, managed, map[string]interface{}{"template": template})
			}

			if got := recordedDecision(t, newTestHandler(), podUpdate(pod("a"), pod("b"), adminUser())); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_OrdinaryManagedFieldsChurnIsNotTampering(t *testing.T) {
	// Every write moves managedFields: the API server records the requester
	// next to the Flux entries. Reading that as an attempt on Flux's ownership
	// would refuse every edit of a Flux-applied object, undeclared fields
	// included.
	flux := fieldsOf("kustomize-controller", opApply, templateField)
	helmApply := fieldsOf("helm-controller", opApply, templateField)
	helmUpdate := fieldsOf("helm-controller", opUpdate, `{"f:spec":{"f:chart":{}}}`)
	tests := []struct {
		name     string
		old, new []metav1.ManagedFieldsEntry
	}{
		{"unchanged", entries(flux), entries(flux)},
		{"requester recorded as a new manager", entries(flux), entries(flux, fieldsOf("kubectl-edit", opUpdate, otherField))},
		{
			"requester takes a field over from another client",
			entries(flux, fieldsOf("kubectl-client-side-apply", opUpdate, otherField)),
			entries(flux, fieldsOf("kubectl-edit", opUpdate, otherField)),
		},
		{"Flux entries listed in another order", entries(helmUpdate, flux), entries(flux, helmUpdate)},
		// helm-controller holds an Apply and an Update entry under one name;
		// its fields are their union, on both sides of the comparison.
		{"one Flux manager holding two entries", entries(helmApply, helmUpdate), entries(helmApply, helmUpdate)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Both owner labels, so that the helm-controller update entries count.
			pod := func(managed []metav1.ManagedFieldsEntry, other string) []byte {
				return buildTestJSON(merged(fluxKustomizeLabels, fluxHelmLabels), nil, managed,
					map[string]interface{}{"template": "a", "other": other})
			}
			req := podUpdate(pod(tt.old, "x"), pod(tt.new, "y"), adminUser())

			if got := recordedDecision(t, newTestHandler(), req); got != ReasonAllowedNoFieldConflict {
				t.Errorf("decision = %q, want %q", got, ReasonAllowedNoFieldConflict)
			}
		})
	}
}

func TestHandle_ManagedFieldsTamperingReasons(t *testing.T) {
	// The decision label separates an attack on the ownership record from
	// plain drift and from a payload the webhook could not read; alerts and
	// audit-mode triage are built on that distinction.
	flux := fieldsOf("kustomize-controller", opApply, templateField)
	unreadable := fieldsOf("kustomize-controller", opApply, `{"f:spec":"not-a-map"}`)
	inherited := buildTestJSON(fluxKustomizeLabels, nil, nil, nil)
	tests := []struct {
		name string
		req  admission.Request
		want string
	}{
		{"CREATE naming a Flux manager", podCreate(podWith(entries(flux), "a", "x"), adminUser()), ReasonDeniedManagedFieldsTampered},
		{
			"UPDATE adding a Flux manager to an object Flux never applied",
			podUpdate(podWith(nil, "a", "x"), podWith(entries(flux), "a", "x"), adminUser()),
			ReasonDeniedManagedFieldsTampered,
		},
		{
			"UPDATE adding a second Flux manager",
			podUpdate(podWith(entries(flux), "a", "x"), podWith(entries(flux, fieldsOf("helm-controller", opApply, otherField)), "a", "x"), adminUser()),
			ReasonDeniedManagedFieldsTampered,
		},
		{
			"UPDATE widening the Flux entry",
			podUpdate(podWith(entries(flux), "a", "x"),
				podWith(entries(fieldsOf("kustomize-controller", opApply, `{"f:spec":{"f:template":{},"f:other":{}}}`)), "a", "x"), adminUser()),
			ReasonDeniedManagedFieldsTampered,
		},
		{
			"UPDATE emptying the Flux entry",
			podUpdate(podWith(entries(flux), "a", "x"), podWith(entries(fieldsOf("kustomize-controller", opApply, "")), "a", "x"), adminUser()),
			ReasonDeniedManagedFieldsTampered,
		},

		{"CREATE with an unreadable Flux entry", podCreate(podWith(entries(unreadable), "a", "x"), adminUser()), ReasonDeniedManagedFieldsError},
		{
			"UPDATE making the Flux entry unreadable",
			podUpdate(podWith(entries(flux), "a", "x"), podWith(entries(unreadable), "a", "x"), adminUser()),
			ReasonDeniedManagedFieldsError,
		},
		{
			"UPDATE of an object whose Flux entry is unreadable",
			podUpdate(podWith(entries(unreadable), "a", "x"), podWith(entries(flux), "a", "x"), adminUser()),
			ReasonDeniedManagedFieldsError,
		},
		{"DELETE of an object whose Flux entry is unreadable", podDelete(podWith(entries(unreadable), "a", "x"), adminUser()), ReasonDeniedManagedFieldsError},

		// No Flux entry at all: the labels were inherited, whoever asks.
		{"DELETE of an object Flux never applied", podDelete(inherited, adminUser()), ReasonAllowedNoFluxManagedFields},
		{"DELETE of an object Flux never applied, by the garbage collector", podDelete(inherited, gcControllerUserInfo), ReasonAllowedNoFluxManagedFields},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recordedDecision(t, newTestHandlerWithSystemSAs(), tt.req); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_ExpansionRefusalListsEveryFieldClaimed(t *testing.T) {
	// Two Flux managers widened in one request: the refusal names what each of
	// them claimed, not only the last one compared.
	oldRaw := podWith(entries(
		fieldsOf("kustomize-controller", opApply, templateField),
		fieldsOf("helm-controller", opApply, otherField)), "a", "x")
	newRaw := podWith(entries(
		fieldsOf("kustomize-controller", opApply, `{"f:spec":{"f:template":{},"f:claimedByKustomize":{}}}`),
		fieldsOf("helm-controller", opApply, `{"f:spec":{"f:other":{},"f:claimedByHelm":{}}}`)), "a", "x")

	resp := newTestHandler().Handle(context.Background(), podUpdate(oldRaw, newRaw, adminUser()))

	for _, field := range []string{".spec.claimedByKustomize", ".spec.claimedByHelm"} {
		if resp.Allowed || !strings.Contains(resp.Result.Message, field) {
			t.Errorf("want a refusal naming %s, got allowed=%v message=%q", field, resp.Allowed, resp.Result.Message)
		}
	}
}
