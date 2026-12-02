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
	"reflect"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

const (
	// FluxKustomizeManager is the SSA field manager used by kustomize-controller.
	FluxKustomizeManager = "kustomize-controller"
	// FluxHelmManager is the field manager used by helm-controller.
	FluxHelmManager = "helm-controller"

	maxDiffDepth         = 50
	maxValueCompareDepth = 100
)

var fluxManagerPrefixes = []string{
	FluxKustomizeManager + "/",
	FluxHelmManager + "/",
}

// FluxManagedFields returns the union of fields managed by a Flux controller
// across the given managedFields entries: Server-Side Apply entries for
// kustomize-controller and helm-controller, plus Update entries for
// helm-controller (covering non-SSA Helm 3 client-side upgrades).
func FluxManagedFields(managedFields []metav1.ManagedFieldsEntry) (*fieldpath.Set, error) {
	result := fieldpath.NewSet()

	for _, mf := range managedFields {
		if !isFluxManagedEntry(mf) {
			continue
		}
		if mf.FieldsV1 == nil {
			continue
		}

		fields := &fieldpath.Set{}
		if err := fields.FromJSON(strings.NewReader(mf.FieldsV1.GetRawString())); err != nil {
			return nil, err
		}

		result = result.Union(fields)
	}

	return result, nil
}

// HasFluxApplyManager reports whether any managedFields entry records a
// Flux-managed ownership entry (SSA Apply under kustomize-controller or
// helm-controller, or Update under helm-controller).
func HasFluxApplyManager(managedFields []metav1.ManagedFieldsEntry) bool {
	for _, mf := range managedFields {
		if isFluxManagedEntry(mf) {
			return true
		}
	}
	return false
}

// CheckFluxManagedFieldsTampering detects whether a non-Flux UPDATE introduced
// a new Flux field manager entry or expanded an existing Flux field manager's
// FieldsV1 set compared to oldMF (for example via
// kubectl apply --server-side --field-manager=kustomize-controller).
//
// If a Flux manager entry present in newMF did not exist in oldMF, its manager
// name is returned in spoofedManager. If an existing Flux manager entry gained
// field ownership in newMF, those added paths are returned in added. Malformed
// FieldsV1 returns a non-nil error so callers fail closed.
func CheckFluxManagedFieldsTampering(
	oldMF, newMF []metav1.ManagedFieldsEntry,
) (added *fieldpath.Set, spoofedManager string, err error) {
	oldByManager := make(map[string]*fieldpath.Set)
	for _, mf := range oldMF {
		if !isFluxManagedEntry(mf) {
			continue
		}
		fields := fieldpath.NewSet()
		if mf.FieldsV1 != nil {
			if err := fields.FromJSON(strings.NewReader(mf.FieldsV1.GetRawString())); err != nil {
				return nil, "", err
			}
		}
		if prev, exists := oldByManager[mf.Manager]; exists {
			oldByManager[mf.Manager] = prev.Union(fields)
		} else {
			oldByManager[mf.Manager] = fields
		}
	}

	added = fieldpath.NewSet()
	for _, mf := range newMF {
		if !isFluxManagedEntry(mf) {
			continue
		}
		newFields := fieldpath.NewSet()
		if mf.FieldsV1 != nil {
			if err := newFields.FromJSON(strings.NewReader(mf.FieldsV1.GetRawString())); err != nil {
				return nil, "", err
			}
		}
		oldFields, exists := oldByManager[mf.Manager]
		if !exists {
			return nil, mf.Manager, nil
		}
		if diff := newFields.Difference(oldFields); !diff.Empty() {
			added = added.Union(diff)
		}
	}

	return added, "", nil
}

// isFluxManagedEntry reports whether mf represents Flux-owned fields:
// kustomize-controller always uses SSA (Operation: Apply), while
// helm-controller may record either Apply (SSA) or Update (classic Helm 3
// client-side install/upgrade).
func isFluxManagedEntry(mf metav1.ManagedFieldsEntry) bool {
	if mf.Operation == metav1.ManagedFieldsOperationApply && isFluxFieldManager(mf.Manager) {
		return true
	}
	return mf.Operation == metav1.ManagedFieldsOperationUpdate && isHelmFieldManager(mf.Manager)
}

func isHelmFieldManager(manager string) bool {
	return manager == FluxHelmManager || strings.HasPrefix(manager, fluxManagerPrefixes[1])
}

// isFluxFieldManager matches exact name or name with version suffix
// (e.g. "kustomize-controller/v2.0.0").
func isFluxFieldManager(manager string) bool {
	return manager == FluxKustomizeManager ||
		manager == FluxHelmManager ||
		strings.HasPrefix(manager, fluxManagerPrefixes[0]) ||
		strings.HasPrefix(manager, fluxManagerPrefixes[1])
}

// ComputeFieldDiff returns the set of field paths whose values differ between
// oldObj and newObj (added, removed, or changed). A nil operand yields an empty
// set. Recursion is bounded by maxDiffDepth (failing closed by recording the
// ancestor path if subtrees at maxDiffDepth differ).
func ComputeFieldDiff(oldObj, newObj *unstructured.Unstructured) *fieldpath.Set {
	if oldObj == nil || newObj == nil {
		return fieldpath.NewSet()
	}

	set := fieldpath.NewSet()
	diffMaps(oldObj.Object, newObj.Object, fieldpath.Path{}, set, 0)
	return set
}

func diffMaps(oldMap, newMap map[string]interface{}, prefix fieldpath.Path, set *fieldpath.Set, depth int) {
	if depth >= maxDiffDepth {
		// Fail closed: if subtrees at or beyond maxDiffDepth differ, mark the
		// ancestor path as modified instead of silently ignoring deep drift.
		if !reflect.DeepEqual(oldMap, newMap) {
			set.Insert(prefix)
		}
		return
	}

	for key, newVal := range newMap {
		oldVal, exists := oldMap[key]
		if !exists {
			fieldName := key
			set.Insert(copyAppend(prefix, fieldpath.PathElement{FieldName: &fieldName}))
			continue
		}

		diffValues(oldVal, newVal, prefix, key, set, depth+1)
	}

	for key := range oldMap {
		if _, exists := newMap[key]; !exists {
			fieldName := key
			set.Insert(copyAppend(prefix, fieldpath.PathElement{FieldName: &fieldName}))
		}
	}
}

func diffValues(oldVal, newVal interface{}, prefix fieldpath.Path, key string, set *fieldpath.Set, depth int) {
	switch oldTyped := oldVal.(type) {
	case map[string]interface{}:
		if newTyped, ok := newVal.(map[string]interface{}); ok {
			fieldName := key
			diffMaps(oldTyped, newTyped, copyAppend(prefix, fieldpath.PathElement{FieldName: &fieldName}), set, depth)
			return
		}
	case []interface{}:
		if newTyped, ok := newVal.([]interface{}); ok {
			if !slicesEqualBounded(oldTyped, newTyped, 0) {
				fieldName := key
				set.Insert(copyAppend(prefix, fieldpath.PathElement{FieldName: &fieldName}))
			}
			return
		}
	default:
		if scalarsEqual(oldVal, newVal) {
			return
		}
	}

	fieldName := key
	set.Insert(copyAppend(prefix, fieldpath.PathElement{FieldName: &fieldName}))
}

func slicesEqualBounded(a, b []interface{}, depth int) bool {
	if depth >= maxValueCompareDepth {
		return false
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !valuesEqualBounded(a[i], b[i], depth+1) {
			return false
		}
	}
	return true
}

func valuesEqualBounded(a, b interface{}, depth int) bool {
	if depth >= maxValueCompareDepth {
		return false
	}
	switch aTyped := a.(type) {
	case map[string]interface{}:
		bTyped, ok := b.(map[string]interface{})
		if !ok || len(aTyped) != len(bTyped) {
			return false
		}
		for k, v := range aTyped {
			bv, exists := bTyped[k]
			if !exists || !valuesEqualBounded(v, bv, depth+1) {
				return false
			}
		}
		return true
	case []interface{}:
		bTyped, ok := b.([]interface{})
		if !ok {
			return false
		}
		return slicesEqualBounded(aTyped, bTyped, depth+1)
	default:
		return scalarsEqual(a, b)
	}
}

// scalarsEqual compares non-container JSON/unstructured scalar values without
// panicking if a caller passes an uncomparable Go type.
func scalarsEqual(a, b interface{}) bool {
	if a == nil || b == nil {
		return a == b
	}
	switch av := a.(type) {
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case int64:
		bv, ok := b.(int64)
		return ok && av == bv
	case float64:
		bv, ok := b.(float64)
		return ok && av == bv
	case int:
		bv, ok := b.(int)
		return ok && av == bv
	default:
		return reflect.DeepEqual(a, b)
	}
}

// copyAppend appends an element to a path without mutating the original slice.
// This prevents slice aliasing bugs when the same prefix is reused across
// sibling keys in a map iteration.
func copyAppend(prefix fieldpath.Path, elem fieldpath.PathElement) fieldpath.Path {
	result := make(fieldpath.Path, len(prefix)+1)
	copy(result, prefix)
	result[len(prefix)] = elem
	return result
}

// HasFluxManagedFieldConflict reports whether any modified field overlaps with
// a Flux-managed field.
func HasFluxManagedFieldConflict(modifiedFields, fluxManagedFields *fieldpath.Set) bool {
	return !GetConflictingFields(modifiedFields, fluxManagedFields).Empty()
}

// GetConflictingFields returns the fields where the modified set and the
// Flux-managed set overlap, including hierarchical overlap: a modified path
// that is an ancestor or a descendant of a Flux-managed path conflicts.
//
// The hierarchy matters because the schema-blind value diff records a keyed
// list edit as the whole list path (it cannot know the list keys), while Flux's
// SSA fieldsV1 records members INSIDE the list (k:{...} entries). An exact
// intersection never connects the two, silently allowing e.g. a container
// image edit on a Flux-managed Deployment. The trade-off is conservative:
// any change inside a keyed list that Flux partially owns counts as a
// conflict, even for entries Flux does not declare.
//
// A nil operand yields an empty set.
func GetConflictingFields(modifiedFields, fluxManagedFields *fieldpath.Set) *fieldpath.Set {
	if modifiedFields == nil || fluxManagedFields == nil {
		return fieldpath.NewSet()
	}
	// Flux members at or below a modified path (modified ".containers" vs
	// Flux `containers[name="app"].image`).
	fluxUnderModified := fluxManagedFields.Difference(fluxManagedFields.RecursiveDifference(modifiedFields))
	// Modified members at or below a Flux-owned path (Flux owning a subtree
	// root while the request edits a leaf inside it).
	modifiedUnderFlux := modifiedFields.Difference(modifiedFields.RecursiveDifference(fluxManagedFields))
	return fluxUnderModified.Union(modifiedUnderFlux)
}

// WaiveIgnoredConflicts removes from the conflict set every path at or below a
// path in ignoreSet (the owning Kustomization's .spec.ignore / DriftIgnoreRules):
// a field Flux has agreed to leave alone must not block a manual edit. A nil
// ignoreSet leaves the conflict unchanged. Note the asymmetry: an ignored leaf
// does not waive a broader conflict on one of its ancestors, because
// RecursiveDifference only removes descendants of ignored paths — matching the
// conservative stance of GetConflictingFields.
func WaiveIgnoredConflicts(conflict, ignoreSet *fieldpath.Set) *fieldpath.Set {
	if conflict == nil {
		return fieldpath.NewSet()
	}
	if ignoreSet == nil {
		return conflict
	}
	return conflict.RecursiveDifference(ignoreSet)
}
