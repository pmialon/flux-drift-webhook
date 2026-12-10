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
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	"sigs.k8s.io/structured-merge-diff/v6/value"
)

const (
	// FluxKustomizeManager is the SSA field manager used by kustomize-controller.
	FluxKustomizeManager = "kustomize-controller"
	// FluxHelmManager is the field manager used by helm-controller.
	FluxHelmManager = "helm-controller"

	maxDiffDepth         = 50
	maxValueCompareDepth = 100
)

// FluxManagedFields returns the union of the fields Flux applied to an object,
// as its managedFields record them (see isFluxAppliedEntry). helmRelease says
// whether the object belongs to a Helm release.
func FluxManagedFields(managedFields []metav1.ManagedFieldsEntry, helmRelease bool) (*fieldpath.Set, error) {
	result := fieldpath.NewSet()

	for _, mf := range managedFields {
		if !isFluxAppliedEntry(mf, helmRelease) {
			continue
		}
		fields, err := fieldsV1Set(mf)
		if err != nil {
			return nil, err
		}
		result = result.Union(fields)
	}

	return result, nil
}

// HasFluxManagerEntry reports whether any managedFields entry is recorded under
// the field manager of a Flux reconciler (see isFluxManagerEntry).
func HasFluxManagerEntry(managedFields []metav1.ManagedFieldsEntry) bool {
	return slices.ContainsFunc(managedFields, isFluxManagerEntry)
}

// FluxFieldChange is the Flux field ownership recorded in the managedFields of
// the old and new objects of an UPDATE.
type FluxFieldChange struct {
	// Old and New are the unions of the fields Flux applied, before and after.
	Old, New *fieldpath.Set
	// Added holds the fields an existing Flux manager entry gained on the new
	// object (for example via kubectl apply --server-side
	// --field-manager=kustomize-controller).
	Added *fieldpath.Set
	// SpoofedManager names a Flux manager entry present on the new object only.
	// New and Added stop at that entry: they must not be read when it is set.
	SpoofedManager string
}

// CompareFluxManagedFields parses the Flux manager entries of both objects
// exactly once. Malformed FieldsV1 returns a non-nil error so callers fail
// closed.
//
// Old and New hold what Flux applied (isFluxAppliedEntry, with helmRelease
// saying whether the object belongs to a Helm release). Added and
// SpoofedManager watch every entry recorded under a Flux manager name, counted
// or not: an entry that does not count today would once the object changed
// hands. ownManager is the Flux field manager the requester writes under itself
// ("" for anyone but a Flux reconciler): its entries are its own to extend.
func CompareFluxManagedFields(
	oldMF, newMF []metav1.ManagedFieldsEntry, helmRelease bool, ownManager string,
) (FluxFieldChange, error) {
	c := FluxFieldChange{Old: fieldpath.NewSet(), New: fieldpath.NewSet(), Added: fieldpath.NewSet()}
	oldByManager := make(map[string]*fieldpath.Set)
	for _, mf := range oldMF {
		if !isFluxManagerEntry(mf) {
			continue
		}
		fields, err := fieldsV1Set(mf)
		if err != nil {
			return FluxFieldChange{}, err
		}
		if isFluxAppliedEntry(mf, helmRelease) {
			c.Old = c.Old.Union(fields)
		}
		if prev, exists := oldByManager[mf.Manager]; exists {
			fields = prev.Union(fields)
		}
		oldByManager[mf.Manager] = fields
	}

	for _, mf := range newMF {
		if !isFluxManagerEntry(mf) {
			continue
		}
		newFields, err := fieldsV1Set(mf)
		if err != nil {
			return FluxFieldChange{}, err
		}
		if isFluxAppliedEntry(mf, helmRelease) {
			c.New = c.New.Union(newFields)
		}
		if ownManager != "" && isManager(mf.Manager, ownManager) {
			continue
		}
		oldFields, exists := oldByManager[mf.Manager]
		if !exists {
			c.SpoofedManager = mf.Manager
			return c, nil
		}
		c.Added = c.Added.Union(newFields.Difference(oldFields))
	}
	return c, nil
}

// fieldsV1Set parses the entry's FieldsV1 into a field set; an entry without
// FieldsV1 owns nothing.
func fieldsV1Set(mf metav1.ManagedFieldsEntry) (*fieldpath.Set, error) {
	fields := fieldpath.NewSet()
	if mf.FieldsV1 == nil {
		return fields, nil
	}
	return fields, fields.FromJSON(strings.NewReader(mf.FieldsV1.GetRawString()))
}

// isFluxManagerEntry reports whether mf is recorded under the field manager of
// a Flux reconciler, in the operation it applies objects with: server-side
// apply for both, and Update for helm-controller, which is how a Helm release
// installed without server-side apply is recorded. An entry written through a
// sub-resource is never an apply: both reconcilers apply to the resource itself.
func isFluxManagerEntry(mf metav1.ManagedFieldsEntry) bool {
	if mf.Subresource != "" {
		return false
	}
	switch mf.Operation {
	case metav1.ManagedFieldsOperationApply:
		return isFluxFieldManager(mf.Manager)
	case metav1.ManagedFieldsOperationUpdate:
		return isHelmFieldManager(mf.Manager)
	default:
		return false
	}
}

// isFluxAppliedEntry reports whether mf records what Flux applied to an object.
//
// helm-controller also writes under its field manager when it installs
// nothing: the finalizer it puts on a HelmRelease is an Update entry like the
// objects of a release installed without server-side apply. Such an entry is
// what Helm installed only on an object of a Helm release — one carrying the
// HelmRelease ownership labels (helmRelease). Counted on anything else, it
// made the HelmRelease that a Kustomization applies look tampered with as soon
// as helm-controller picked it up, and a HelmRelease carrying Flux labels by
// inheritance look applied by Flux, hence undeletable.
func isFluxAppliedEntry(mf metav1.ManagedFieldsEntry, helmRelease bool) bool {
	return isFluxManagerEntry(mf) && (mf.Operation == metav1.ManagedFieldsOperationApply || helmRelease)
}

// foldedManager is the entry into which the API server merges the oldest
// Update entries of an object once it carries more than ten of them.
const foldedManager = "ancient-changes"

func isFoldedEntry(mf metav1.ManagedFieldsEntry) bool {
	return mf.Manager == foldedManager && mf.Operation == metav1.ManagedFieldsOperationUpdate && mf.Subresource == ""
}

// helmEntryFolded reports whether managedFields look like those of a Helm
// install whose helm-controller Update entry was merged away: a folded entry,
// and nothing left under helm-controller's name. An object Helm installed
// without server-side apply has no other record that Flux applied it, and
// eleven writes under distinct field-manager names are enough to fold it.
func helmEntryFolded(managedFields []metav1.ManagedFieldsEntry) bool {
	return slices.ContainsFunc(managedFields, isFoldedEntry) &&
		!slices.ContainsFunc(managedFields, func(mf metav1.ManagedFieldsEntry) bool {
			return isFluxManagerEntry(mf) && isHelmFieldManager(mf.Manager)
		})
}

// foldedFields returns the fields recorded under the folded entry.
func foldedFields(managedFields []metav1.ManagedFieldsEntry) (*fieldpath.Set, error) {
	result := fieldpath.NewSet()
	for _, mf := range managedFields {
		if !isFoldedEntry(mf) {
			continue
		}
		fields, err := fieldsV1Set(mf)
		if err != nil {
			return nil, err
		}
		result = result.Union(fields)
	}
	return result, nil
}

// isManager matches the exact manager name or the name with a version suffix
// (e.g. "kustomize-controller/v2.0.0").
func isManager(manager, name string) bool {
	return manager == name || strings.HasPrefix(manager, name+"/")
}

func isHelmFieldManager(manager string) bool { return isManager(manager, FluxHelmManager) }

func isFluxFieldManager(manager string) bool {
	return isManager(manager, FluxKustomizeManager) || isHelmFieldManager(manager)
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
	return diffFinalizers(oldObj, newObj, set)
}

// finalizersPath is where an object lists its finalizers.
var finalizersPath = fieldpath.MakePathOrDie("metadata", "finalizers")

// diffFinalizers replaces the finalizers list, which the schema-blind diff
// records as a whole, by the entries added or removed. Unlike the keyed lists
// the diff cannot look into, this one has a schema that never varies: a set of
// names, one per controller that must act before the object goes, each owned
// by whoever wrote it (managedFields record v:"<name>" members). Recorded as a
// whole, any entry Git declares made every other controller's entry a conflict:
// a finalizer could neither be added next to it nor removed.
//
// Anything but lists of strings stays recorded as a whole. A list that only
// changes order records nothing: it is the same set.
func diffFinalizers(oldObj, newObj *unstructured.Unstructured, set *fieldpath.Set) *fieldpath.Set {
	if !set.Has(finalizersPath) {
		return set
	}
	oldNames, _, oldErr := unstructured.NestedStringSlice(oldObj.Object, "metadata", "finalizers")
	newNames, _, newErr := unstructured.NestedStringSlice(newObj.Object, "metadata", "finalizers")
	if oldErr != nil || newErr != nil {
		return set
	}

	// Membership through a map: the request decides how long both lists are.
	nameSet := func(names []string) map[string]struct{} {
		set := make(map[string]struct{}, len(names))
		for _, name := range names {
			set[name] = struct{}{}
		}
		return set
	}
	inOld, inNew := nameSet(oldNames), nameSet(newNames)
	changed := make([]string, 0, len(oldNames)+len(newNames))
	for _, name := range oldNames {
		if _, kept := inNew[name]; !kept {
			changed = append(changed, name)
		}
	}
	for _, name := range newNames {
		if _, was := inOld[name]; !was {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)

	set = set.Difference(fieldpath.NewSet(finalizersPath))
	for _, name := range slices.Compact(changed) {
		member := value.NewValueInterface(name)
		set.Insert(append(finalizersPath.Copy(), fieldpath.PathElement{Value: &member}))
	}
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

	// In key order: a fieldpath.Set keeps its members sorted, so inserting them
	// in map order costs a shift per key. A request rewriting a hundred thousand
	// keys of one map then took seconds — longer than the API server waits for
	// the webhook, which under failurePolicy Ignore admits the request.
	keys := make([]string, 0, len(newMap))
	for key := range newMap {
		keys = append(keys, key)
	}
	for key := range oldMap {
		if _, exists := newMap[key]; !exists {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)

	for _, key := range keys {
		oldVal, inOld := oldMap[key]
		newVal, inNew := newMap[key]
		if !inOld || !inNew {
			set.Insert(childPath(prefix, key))
			continue
		}
		diffValues(oldVal, newVal, prefix, key, set, depth+1)
	}
}

func diffValues(oldVal, newVal interface{}, prefix fieldpath.Path, key string, set *fieldpath.Set, depth int) {
	switch oldTyped := oldVal.(type) {
	case map[string]interface{}:
		if newTyped, ok := newVal.(map[string]interface{}); ok {
			diffMaps(oldTyped, newTyped, childPath(prefix, key), set, depth)
			return
		}
	case []interface{}:
		if newTyped, ok := newVal.([]interface{}); ok {
			if !slicesEqualBounded(oldTyped, newTyped, 0) {
				set.Insert(childPath(prefix, key))
			}
			return
		}
	default:
		if scalarsEqual(oldVal, newVal) {
			return
		}
	}

	set.Insert(childPath(prefix, key))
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
	default:
		return reflect.DeepEqual(a, b)
	}
}

// childPath returns prefix extended with the field key, without mutating the
// original slice. This prevents slice aliasing bugs when the same prefix is
// reused across sibling keys in a map iteration.
func childPath(prefix fieldpath.Path, key string) fieldpath.Path {
	result := make(fieldpath.Path, len(prefix)+1)
	copy(result, prefix)
	result[len(prefix)] = fieldpath.PathElement{FieldName: &key}
	return result
}

// GetConflictingFields returns the fields where the modified set and the
// Flux-managed set overlap, including hierarchical overlap: a modified path
// that is an ancestor of a Flux-managed path, or that lies inside a field Flux
// owns as a whole, conflicts.
//
// The hierarchy matters because the schema-blind value diff records a keyed
// list edit as the whole list path (it cannot know the list keys), while Flux's
// SSA fieldsV1 records members INSIDE the list (k:{...} entries). An exact
// intersection never connects the two, silently allowing e.g. a container
// image edit on a Flux-managed Deployment. The trade-off is conservative:
// any change inside a keyed list that Flux partially owns counts as a
// conflict, even for entries Flux does not declare.
//
// Ownership is per key, not per map. An Update entry (classic Helm install)
// records the map it created next to its keys — `f:annotations: {".": {},
// "f:meta.helm.sh/release-name": {}}` — and that "." does not make every key
// of the map Flux's: a key Flux never wrote belongs to whoever writes it, as
// it does under an Apply entry, which lists the keys alone. Only a field Flux
// owns with nothing recorded beneath it (a scalar, an atomic list or struct)
// covers what the diff finds inside it. Reading "." as the whole subtree
// refused every annotation a controller adds to a Helm-installed object: the
// volume binder's on a PersistentVolumeClaim, the deployment controller's
// revision on a Deployment.
//
// A nil operand yields an empty set.
func GetConflictingFields(modifiedFields, fluxManagedFields *fieldpath.Set) *fieldpath.Set {
	if modifiedFields == nil || fluxManagedFields == nil {
		return fieldpath.NewSet()
	}
	// Flux members at or below a modified path (modified ".containers" vs
	// Flux `containers[name="app"].image`; a modified or removed map vs the
	// keys Flux owns in it).
	fluxUnderModified := fluxManagedFields.Difference(fluxManagedFields.RecursiveDifference(modifiedFields))
	// Modified members at or below a field Flux owns as a whole.
	modifiedUnderFlux := modifiedFields.Difference(modifiedFields.RecursiveDifference(fluxManagedFields.Leaves()))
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
