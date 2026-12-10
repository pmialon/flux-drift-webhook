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
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

func TestFluxManagedFields(t *testing.T) {
	tests := []struct {
		name          string
		managedFields []metav1.ManagedFieldsEntry
		helmRelease   bool
		wantEmpty     bool
		wantErr       bool
	}{
		{
			name:          "nil managed fields",
			managedFields: nil,
			wantEmpty:     true,
		},
		{
			name:          "empty managed fields",
			managedFields: []metav1.ManagedFieldsEntry{},
			wantEmpty:     true,
		},
		{
			name: "kustomize-controller managed fields",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:   "kustomize-controller",
					Operation: metav1.ManagedFieldsOperationApply,
					FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
				},
			},
			wantEmpty: false,
		},
		{
			name: "helm-controller managed fields",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:   "helm-controller",
					Operation: metav1.ManagedFieldsOperationApply,
					FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:template":{}}}`),
				},
			},
			wantEmpty: false,
		},
		{
			name: "non-Flux controller ignored",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:   "kubectl",
					Operation: metav1.ManagedFieldsOperationApply,
					FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
				},
			},
			wantEmpty: true,
		},
		{
			name: "Update operation ignored for kustomize-controller (only Apply)",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:   "kustomize-controller",
					Operation: metav1.ManagedFieldsOperationUpdate,
					FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
				},
			},
			wantEmpty: true,
		},
		{
			name: "Update operation accepted for helm-controller (Helm 3 client-side upgrade)",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:   "helm-controller",
					Operation: metav1.ManagedFieldsOperationUpdate,
					FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
				},
			},
			helmRelease: true,
			wantEmpty:   false,
		},
		{
			// The finalizer helm-controller puts on a HelmRelease that a
			// Kustomization applied: its own bookkeeping, not an install.
			name: "Update operation of helm-controller on an object of no Helm release",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:   "helm-controller",
					Operation: metav1.ManagedFieldsOperationUpdate,
					FieldsV1:  metav1.NewFieldsV1(`{"f:metadata":{"f:finalizers":{".":{},"v:\"finalizers.fluxcd.io\"":{}}}}`),
				},
			},
			wantEmpty: true,
		},
		{
			name: "Apply operation of helm-controller counts on any object",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:   "helm-controller",
					Operation: metav1.ManagedFieldsOperationApply,
					FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
				},
			},
			wantEmpty: false,
		},
		{
			// Neither reconciler applies through a sub-resource: such an entry
			// is a status write, or a forgery nothing forwarded to the webhook.
			name: "entries written through a sub-resource",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:     "kustomize-controller",
					Operation:   metav1.ManagedFieldsOperationApply,
					Subresource: "status",
					FieldsV1:    metav1.NewFieldsV1(`{"f:status":{"f:loadBalancer":{}}}`),
				},
				{
					Manager:     "helm-controller",
					Operation:   metav1.ManagedFieldsOperationUpdate,
					Subresource: "status",
					FieldsV1:    metav1.NewFieldsV1(`{"f:status":{"f:observedGeneration":{}}}`),
				},
			},
			helmRelease: true,
			wantEmpty:   true,
		},
		{
			name: "malformed FieldsV1 returns error",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:   "kustomize-controller",
					Operation: metav1.ManagedFieldsOperationApply,
					FieldsV1:  metav1.NewFieldsV1(`{"f:spec":"not-a-map"}`),
				},
			},
			wantErr: true,
		},
		{
			name: "mixed managers - only Flux extracted",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:   "kubectl",
					Operation: metav1.ManagedFieldsOperationApply,
					FieldsV1:  metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{}}}`),
				},
				{
					Manager:   "kustomize-controller",
					Operation: metav1.ManagedFieldsOperationApply,
					FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
				},
				{
					Manager:   "horizontal-pod-autoscaler",
					Operation: metav1.ManagedFieldsOperationApply,
					FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
				},
			},
			wantEmpty: false,
		},
		{
			name: "concurrent kustomize and helm managers - union of fields",
			managedFields: []metav1.ManagedFieldsEntry{
				{
					Manager:   "kustomize-controller",
					Operation: metav1.ManagedFieldsOperationApply,
					FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
				},
				{
					Manager:   "helm-controller",
					Operation: metav1.ManagedFieldsOperationApply,
					FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:template":{}}}`),
				},
			},
			wantEmpty: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FluxManagedFields(tt.managedFields, tt.helmRelease)
			if (err != nil) != tt.wantErr {
				t.Errorf("FluxManagedFields() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}
			if tt.wantEmpty && !got.Empty() {
				t.Errorf("FluxManagedFields() expected empty set, got non-empty")
			}
			if !tt.wantEmpty && got.Empty() {
				t.Errorf("FluxManagedFields() expected non-empty set, got empty")
			}
		})
	}
}

func TestIsFluxFieldManager(t *testing.T) {
	tests := []struct {
		manager string
		want    bool
	}{
		{"kustomize-controller", true},
		{"kustomize-controller/v2.0.0", true},
		{"helm-controller", true},
		{"helm-controller/v0.30.0", true},
		{"kubectl", false},
		{"kubectl-edit", false},
		{"horizontal-pod-autoscaler", false},
		{"vpa-recommender", false},
		{"", false},
		{"kustomize-controller-evil", false},
		{"helm-controller-backdoor", false},
		{"kustomize-controllers", false},
	}

	for _, tt := range tests {
		t.Run(tt.manager, func(t *testing.T) {
			if got := isFluxFieldManager(tt.manager); got != tt.want {
				t.Errorf("isFluxFieldManager(%q) = %v, want %v", tt.manager, got, tt.want)
			}
		})
	}
}

func TestComputeFieldDiff(t *testing.T) {
	makeObj := func(data map[string]interface{}) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: data}
	}

	tests := []struct {
		name         string
		old          map[string]interface{}
		new          map[string]interface{}
		wantEmpty    bool
		wantContains []string // top-level field names expected in diff
	}{
		{
			name:      "identical objects produce empty diff",
			old:       map[string]interface{}{"spec": map[string]interface{}{"replicas": float64(3)}},
			new:       map[string]interface{}{"spec": map[string]interface{}{"replicas": float64(3)}},
			wantEmpty: true,
		},
		{
			name:         "changed leaf value detected",
			old:          map[string]interface{}{"spec": map[string]interface{}{"replicas": float64(3)}},
			new:          map[string]interface{}{"spec": map[string]interface{}{"replicas": float64(5)}},
			wantEmpty:    false,
			wantContains: []string{"spec"},
		},
		{
			name:         "added field detected",
			old:          map[string]interface{}{"spec": map[string]interface{}{"replicas": float64(3)}},
			new:          map[string]interface{}{"spec": map[string]interface{}{"replicas": float64(3), "paused": true}},
			wantEmpty:    false,
			wantContains: []string{"spec"},
		},
		{
			name:         "removed field detected",
			old:          map[string]interface{}{"spec": map[string]interface{}{"replicas": float64(3), "paused": true}},
			new:          map[string]interface{}{"spec": map[string]interface{}{"replicas": float64(3)}},
			wantEmpty:    false,
			wantContains: []string{"spec"},
		},
		{
			name: "unchanged sibling not included in diff",
			old: map[string]interface{}{
				"spec":   map[string]interface{}{"replicas": float64(3)},
				"status": map[string]interface{}{"phase": "Running"},
			},
			new: map[string]interface{}{
				"spec":   map[string]interface{}{"replicas": float64(5)},
				"status": map[string]interface{}{"phase": "Running"},
			},
			wantEmpty:    false,
			wantContains: []string{"spec"},
		},
		{
			name:      "nil old object returns empty",
			old:       nil,
			new:       map[string]interface{}{"spec": map[string]interface{}{"replicas": float64(3)}},
			wantEmpty: true,
		},
		{
			name:         "array value changed",
			old:          map[string]interface{}{"spec": map[string]interface{}{"args": []interface{}{"--flag=a"}}},
			new:          map[string]interface{}{"spec": map[string]interface{}{"args": []interface{}{"--flag=b"}}},
			wantEmpty:    false,
			wantContains: []string{"spec"},
		},
		{
			name:      "array value unchanged",
			old:       map[string]interface{}{"spec": map[string]interface{}{"args": []interface{}{"--flag=a"}}},
			new:       map[string]interface{}{"spec": map[string]interface{}{"args": []interface{}{"--flag=a"}}},
			wantEmpty: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var oldObj, newObj *unstructured.Unstructured
			if tt.old != nil {
				oldObj = makeObj(tt.old)
			}
			newObj = makeObj(tt.new)

			got := ComputeFieldDiff(oldObj, newObj)

			if tt.wantEmpty && !got.Empty() {
				t.Errorf("expected empty diff, got: %s", got.String())
			}
			if !tt.wantEmpty && got.Empty() {
				t.Errorf("expected non-empty diff, got empty")
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(got.String(), want) {
					t.Errorf("diff %q does not contain expected field %q", got.String(), want)
				}
			}
		})
	}
}

func TestComputeFieldDiff_MaxDepthFailClosed(t *testing.T) {
	// Build two objects nested deeper than maxDiffDepth (50) that differ only
	// at depth 55: ComputeFieldDiff must fail closed (non-empty diff) rather
	// than silently returning empty.
	buildDeep := func(leaf string) *unstructured.Unstructured {
		curr := map[string]interface{}{"leaf": leaf}
		for i := 0; i < maxDiffDepth+5; i++ {
			curr = map[string]interface{}{"n": curr}
		}
		return &unstructured.Unstructured{Object: curr}
	}

	diff := ComputeFieldDiff(buildDeep("a"), buildDeep("b"))
	if diff.Empty() {
		t.Fatal("expected non-empty diff when objects differ beyond maxDiffDepth (fail-closed)")
	}
	sameDiff := ComputeFieldDiff(buildDeep("a"), buildDeep("a"))
	if !sameDiff.Empty() {
		t.Errorf("expected empty diff for identical deep objects, got: %s", sameDiff.String())
	}
}

func TestGetConflictingFields(t *testing.T) {
	createFieldSet := func(paths ...string) *fieldpath.Set {
		set := fieldpath.NewSet()
		for _, p := range paths {
			fieldName := p
			set.Insert(fieldpath.Path{{FieldName: &fieldName}})
		}
		return set
	}

	tests := []struct {
		name           string
		modifiedFields *fieldpath.Set
		fluxFields     *fieldpath.Set
		wantConflict   bool
	}{
		{
			name:           "nil modified fields",
			modifiedFields: nil,
			fluxFields:     createFieldSet("spec"),
			wantConflict:   false,
		},
		{
			name:           "nil flux fields",
			modifiedFields: createFieldSet("spec"),
			fluxFields:     nil,
			wantConflict:   false,
		},
		{
			name:           "no overlap",
			modifiedFields: createFieldSet("status"),
			fluxFields:     createFieldSet("spec"),
			wantConflict:   false,
		},
		{
			name:           "overlap exists",
			modifiedFields: createFieldSet("spec"),
			fluxFields:     createFieldSet("spec"),
			wantConflict:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := !GetConflictingFields(tt.modifiedFields, tt.fluxFields).Empty(); got != tt.wantConflict {
				t.Errorf("GetConflictingFields() conflict = %v, want %v", got, tt.wantConflict)
			}
		})
	}
}

// setFromFieldsV1 parses a fieldsV1 JSON document into a fieldpath.Set.
func setFromFieldsV1(t *testing.T, fieldsV1 string) *fieldpath.Set {
	t.Helper()
	s := &fieldpath.Set{}
	if err := s.FromJSON(strings.NewReader(fieldsV1)); err != nil {
		t.Fatalf("FromJSON: %v", err)
	}
	return s
}

// realisticContainersFieldsV1 is the shape the apiserver records for a
// kustomize-controller SSA apply of a Deployment: keyed-list members
// (k:{"name":...}) nested under f:containers.
const realisticContainersFieldsV1 = `{
	"f:spec":{
		"f:template":{
			"f:spec":{
				"f:containers":{
					"k:{\"name\":\"app\"}":{
						".":{},
						"f:name":{},
						"f:image":{}
					}
				}
			}
		}
	}
}`

func TestGetConflictingFields_Hierarchy(t *testing.T) {
	tests := []struct {
		name         string
		modified     string // fieldsV1 JSON
		flux         string // fieldsV1 JSON
		wantConflict bool
	}{
		{
			// The reproduced kubectl-set-image bug: the schema-blind diff
			// records the whole list path, Flux's fieldsV1 records members
			// inside the list. Exact intersection missed this entirely.
			name:         "modified list path is ancestor of Flux keyed-list member",
			modified:     `{"f:spec":{"f:template":{"f:spec":{"f:containers":{}}}}}`,
			flux:         realisticContainersFieldsV1,
			wantConflict: true,
		},
		{
			name:         "modified leaf is descendant of Flux-owned subtree root",
			modified:     `{"f:spec":{"f:template":{"f:metadata":{"f:annotations":{}}}}}`,
			flux:         `{"f:spec":{"f:template":{}}}`,
			wantConflict: true,
		},
		{
			name:         "exact member overlap",
			modified:     `{"f:spec":{"f:replicas":{}}}`,
			flux:         `{"f:spec":{"f:replicas":{}}}`,
			wantConflict: true,
		},
		{
			name:         "disjoint paths (HPA scaling a non-Flux field)",
			modified:     `{"f:spec":{"f:replicas":{}}}`,
			flux:         realisticContainersFieldsV1,
			wantConflict: false,
		},
		{
			name:         "sibling map keys do not conflict",
			modified:     `{"f:metadata":{"f:labels":{"f:team":{}}}}`,
			flux:         `{"f:metadata":{"f:labels":{"f:app":{}}}}`,
			wantConflict: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			modified := setFromFieldsV1(t, tt.modified)
			flux := setFromFieldsV1(t, tt.flux)
			got := GetConflictingFields(modified, flux)
			if got.Empty() == tt.wantConflict {
				t.Errorf("GetConflictingFields() empty=%v, wantConflict=%v (set: %s)",
					got.Empty(), tt.wantConflict, got.String())
			}
		})
	}
}

func TestWaiveIgnoredConflicts(t *testing.T) {
	tests := []struct {
		name      string
		conflict  string // fieldsV1 JSON
		ignore    string // fieldsV1 JSON
		wantEmpty bool   // remaining conflict empty (fully waived)?
	}{
		{
			name:      "exact path waived",
			conflict:  `{"f:spec":{"f:replicas":{}}}`,
			ignore:    `{"f:spec":{"f:replicas":{}}}`,
			wantEmpty: true,
		},
		{
			name:      "descendant of ignored subtree waived",
			conflict:  `{"f:metadata":{"f:annotations":{"f:foo":{}}}}`,
			ignore:    `{"f:metadata":{"f:annotations":{}}}`,
			wantEmpty: true,
		},
		{
			name:      "ancestor of ignored path NOT waived",
			conflict:  `{"f:spec":{}}`,
			ignore:    `{"f:spec":{"f:replicas":{}}}`,
			wantEmpty: false,
		},
		{
			name:      "unrelated conflict unchanged",
			conflict:  `{"f:data":{"f:key":{}}}`,
			ignore:    `{"f:spec":{"f:replicas":{}}}`,
			wantEmpty: false,
		},
		{
			name:      "empty ignore set waives nothing",
			conflict:  `{"f:spec":{"f:replicas":{}}}`,
			ignore:    `{}`,
			wantEmpty: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conflict := setFromFieldsV1(t, tt.conflict)
			ignore := setFromFieldsV1(t, tt.ignore)
			if got := WaiveIgnoredConflicts(conflict, ignore); got.Empty() != tt.wantEmpty {
				t.Errorf("WaiveIgnoredConflicts() empty=%v, want %v (remaining: %s)",
					got.Empty(), tt.wantEmpty, got.String())
			}
		})
	}

	t.Run("nil conflict yields empty", func(t *testing.T) {
		if got := WaiveIgnoredConflicts(nil, fieldpath.NewSet()); !got.Empty() {
			t.Errorf("WaiveIgnoredConflicts(nil, _) not empty: %s", got.String())
		}
	})
	t.Run("nil ignore leaves conflict unchanged", func(t *testing.T) {
		conflict := setFromFieldsV1(t, `{"f:spec":{"f:replicas":{}}}`)
		if got := WaiveIgnoredConflicts(conflict, nil); got.Empty() {
			t.Error("WaiveIgnoredConflicts(_, nil) unexpectedly empty")
		}
	})
}

func TestHasFluxManagerEntry(t *testing.T) {
	entry := func(manager string, op metav1.ManagedFieldsOperationType, subresource string) []metav1.ManagedFieldsEntry {
		return []metav1.ManagedFieldsEntry{
			{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationApply},
			{Manager: manager, Operation: op, Subresource: subresource},
		}
	}
	tests := []struct {
		name    string
		entries []metav1.ManagedFieldsEntry
		want    bool
	}{
		{"nil", nil, false},
		{"kustomize-controller Apply", entry("kustomize-controller", metav1.ManagedFieldsOperationApply, ""), true},
		{"kustomize-controller Update", entry("kustomize-controller", metav1.ManagedFieldsOperationUpdate, ""), false},
		{"helm-controller Apply", entry("helm-controller", metav1.ManagedFieldsOperationApply, ""), true},
		{"helm-controller Update", entry("helm-controller", metav1.ManagedFieldsOperationUpdate, ""), true},
		{"versioned manager name", entry("kustomize-controller/v1.10.2", metav1.ManagedFieldsOperationApply, ""), true},
		{"look-alike manager name", entry("kustomize-controller-2", metav1.ManagedFieldsOperationApply, ""), false},
		{"kustomize-controller Apply through status", entry("kustomize-controller", metav1.ManagedFieldsOperationApply, "status"), false},
		{"helm-controller Update through status", entry("helm-controller", metav1.ManagedFieldsOperationUpdate, "status"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HasFluxManagerEntry(tt.entries); got != tt.want {
				t.Errorf("HasFluxManagerEntry() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCompareFluxManagedFields(t *testing.T) {
	oldMF := []metav1.ManagedFieldsEntry{{
		Manager:   "kustomize-controller",
		Operation: metav1.ManagedFieldsOperationApply,
		FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
	}}

	t.Run("unchanged or reduced flux entry allowed by tamper check", func(t *testing.T) {
		newMF := []metav1.ManagedFieldsEntry{{
			Manager:   "kustomize-controller",
			Operation: metav1.ManagedFieldsOperationApply,
			FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
		}}
		c, err := CompareFluxManagedFields(oldMF, newMF, true, "")
		if err != nil || c.SpoofedManager != "" || !c.Added.Empty() {
			t.Fatalf("got (%v, %q, %v), want empty/no-error", c.Added, c.SpoofedManager, err)
		}
	})

	t.Run("new spoofed flux manager detected", func(t *testing.T) {
		newMF := []metav1.ManagedFieldsEntry{{
			Manager:   "helm-controller",
			Operation: metav1.ManagedFieldsOperationApply,
			FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
		}}
		c, err := CompareFluxManagedFields(oldMF, newMF, true, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if c.SpoofedManager != "helm-controller" {
			t.Errorf("SpoofedManager = %q, want helm-controller", c.SpoofedManager)
		}
	})

	t.Run("expanded fields on existing flux manager detected", func(t *testing.T) {
		newMF := []metav1.ManagedFieldsEntry{{
			Manager:   "kustomize-controller",
			Operation: metav1.ManagedFieldsOperationApply,
			FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{},"f:paused":{}}}`),
		}}
		c, err := CompareFluxManagedFields(oldMF, newMF, true, "")
		if err != nil || c.SpoofedManager != "" {
			t.Fatalf("unexpected (%q, %v)", c.SpoofedManager, err)
		}
		if c.Added.Empty() {
			t.Error("expected added fields to be non-empty")
		}
	})

	t.Run("malformed fieldsV1 returns error", func(t *testing.T) {
		badMF := []metav1.ManagedFieldsEntry{{
			Manager:   "kustomize-controller",
			Operation: metav1.ManagedFieldsOperationApply,
			FieldsV1:  metav1.NewFieldsV1(`{"f:spec":"not-a-map"}`),
		}}
		if _, err := CompareFluxManagedFields(oldMF, badMF, true, ""); err == nil {
			t.Error("expected error on malformed FieldsV1")
		}
		if _, err := CompareFluxManagedFields(badMF, oldMF, true, ""); err == nil {
			t.Error("expected error on malformed FieldsV1 in the old object")
		}
	})

	// The handler takes the protected set and the released fields from Old and
	// New: each must be exactly what FluxManagedFields returns for that object,
	// whatever mix of managers and operations the entries carry.
	t.Run("Old and New are the Flux-managed sets of each object", func(t *testing.T) {
		entry := func(manager string, op metav1.ManagedFieldsOperationType, fields string) metav1.ManagedFieldsEntry {
			return metav1.ManagedFieldsEntry{Manager: manager, Operation: op, FieldsV1: metav1.NewFieldsV1(fields)}
		}
		before := []metav1.ManagedFieldsEntry{
			entry("kustomize-controller", metav1.ManagedFieldsOperationApply, `{"f:spec":{"f:replicas":{},"f:template":{}}}`),
			entry("helm-controller", metav1.ManagedFieldsOperationUpdate, `{"f:data":{}}`),
			entry("helm-controller", metav1.ManagedFieldsOperationApply, `{"f:metadata":{"f:labels":{}}}`),
			entry("kubectl", metav1.ManagedFieldsOperationUpdate, `{"f:spec":{"f:paused":{}}}`),
			{Manager: "kustomize-controller", Operation: metav1.ManagedFieldsOperationApply},
		}
		after := []metav1.ManagedFieldsEntry{
			entry("helm-controller", metav1.ManagedFieldsOperationApply, `{"f:metadata":{"f:labels":{}}}`),
			entry("kustomize-controller", metav1.ManagedFieldsOperationApply, `{"f:spec":{"f:template":{}}}`),
			entry("kube-controller-manager", metav1.ManagedFieldsOperationUpdate, `{"f:status":{}}`),
		}
		for _, helmRelease := range []bool{true, false} {
			c, err := CompareFluxManagedFields(before, after, helmRelease, "")
			if err != nil || c.SpoofedManager != "" || !c.Added.Empty() {
				t.Fatalf("got (%v, %q, %v), want no tampering", c.Added, c.SpoofedManager, err)
			}
			for name, tc := range map[string]struct {
				got     *fieldpath.Set
				entries []metav1.ManagedFieldsEntry
			}{"Old": {c.Old, before}, "New": {c.New, after}} {
				want, err := FluxManagedFields(tc.entries, helmRelease)
				if err != nil {
					t.Fatalf("FluxManagedFields(%s) error = %v", name, err)
				}
				if !tc.got.Equals(want) {
					t.Errorf("helmRelease=%v: %s = %v, want %v", helmRelease, name, tc.got, want)
				}
			}
			if released := c.Old.Difference(c.New); released.Empty() {
				t.Error("expected spec.replicas to be released between Old and New")
			}
		}
	})
}

// Entries recorded under a Flux manager name that are not what Flux applied:
// helm-controller's own bookkeeping, and writes through a sub-resource.
func TestCompareFluxManagedFields_EntriesThatAreNotAnApply(t *testing.T) {
	oldMF := []metav1.ManagedFieldsEntry{{
		Manager:   "kustomize-controller",
		Operation: metav1.ManagedFieldsOperationApply,
		FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`),
	}}

	// What helm-controller writes on a HelmRelease that a Kustomization applied.
	helmFinalizer := metav1.ManagedFieldsEntry{
		Manager:   "helm-controller",
		Operation: metav1.ManagedFieldsOperationUpdate,
		FieldsV1:  metav1.NewFieldsV1(`{"f:metadata":{"f:finalizers":{".":{},"v:\"finalizers.fluxcd.io\"":{}}}}`),
	}

	t.Run("helm-controller Update entry on an object of no Helm release", func(t *testing.T) {
		withFinalizer := append(slices.Clone(oldMF), helmFinalizer)

		// Not what Flux applied, but still an entry under a Flux manager name:
		// forged by anyone else, it would count once the object changed hands.
		c, err := CompareFluxManagedFields(oldMF, withFinalizer, false, "")
		if err != nil || c.SpoofedManager != "helm-controller" {
			t.Fatalf("got (%q, %v), want the entry reported as spoofed", c.SpoofedManager, err)
		}

		// Written by helm-controller itself, it is no forgery, and it protects
		// nothing: Old and New are what kustomize-controller applied.
		c, err = CompareFluxManagedFields(oldMF, withFinalizer, false, "helm-controller")
		if err != nil || c.SpoofedManager != "" || !c.Added.Empty() {
			t.Fatalf("got (%v, %q, %v), want no tampering", c.Added, c.SpoofedManager, err)
		}
		applied, _ := FluxManagedFields(oldMF, false)
		if !c.Old.Equals(applied) || !c.New.Equals(applied) {
			t.Errorf("Old = %v, New = %v, want both %v", c.Old, c.New, applied)
		}

		// Another reconciler's name excuses nothing.
		c, err = CompareFluxManagedFields(oldMF, withFinalizer, false, "kustomize-controller")
		if err != nil || c.SpoofedManager != "helm-controller" {
			t.Fatalf("got (%q, %v), want the entry reported as spoofed", c.SpoofedManager, err)
		}
	})

	t.Run("an entry growing under the requester's own manager is not tampering", func(t *testing.T) {
		grown := helmFinalizer
		grown.FieldsV1 = metav1.NewFieldsV1(`{"f:metadata":{"f:finalizers":{".":{},"v:\"finalizers.fluxcd.io\"":{}},"f:annotations":{"f:x":{}}}}`)
		before := append(slices.Clone(oldMF), helmFinalizer)
		after := append(slices.Clone(oldMF), grown)

		c, err := CompareFluxManagedFields(before, after, false, "")
		if err != nil || c.Added.Empty() {
			t.Fatalf("got (%v, %v), want the growth reported", c.Added, err)
		}
		c, err = CompareFluxManagedFields(before, after, false, "helm-controller")
		if err != nil || c.SpoofedManager != "" || !c.Added.Empty() {
			t.Fatalf("got (%v, %q, %v), want no tampering", c.Added, c.SpoofedManager, err)
		}
	})

	t.Run("an entry written through a sub-resource is nobody's apply", func(t *testing.T) {
		forged := metav1.ManagedFieldsEntry{
			Manager:     "kustomize-controller/forged",
			Operation:   metav1.ManagedFieldsOperationApply,
			Subresource: "status",
			FieldsV1:    metav1.NewFieldsV1(`{"f:status":{"f:phase":{}}}`),
		}
		c, err := CompareFluxManagedFields(oldMF, append(slices.Clone(oldMF), forged), true, "")
		if err != nil || c.SpoofedManager != "" || !c.Added.Empty() || !c.New.Equals(c.Old) {
			t.Fatalf("got (%v, %q, %v), want the entry ignored", c.Added, c.SpoofedManager, err)
		}
	})
}
