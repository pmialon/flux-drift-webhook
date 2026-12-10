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
	"encoding/json"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/cache"
)

// CacheOptions returns the manager cache configuration for the types the
// handler reads. The informers are cluster-wide and their memory footprint
// grows with the whole GitOps estate (every Namespace; every Kustomization/
// HelmRelease, whose .status.inventory enumerates every object Flux manages),
// while the deployment caps the container at a modest memory limit — so the
// cache stores only what the handler actually consumes:
//
//   - every object is cached without .metadata.managedFields (the handler
//     reads managedFields from the admission REQUEST payload, never from the
//     cache);
//   - Kustomizations and HelmReleases are reduced to the fields read —
//     .spec.serviceAccountName (multi-tenant identity), the drift-ignore rules
//     (drift waivers) and the ids of .status.inventory (CREATE veto) — the last
//     two as text rather than decoded trees (see compactOwner), dropping the
//     arbitrarily large parts (patches, postBuild substitutions, values,
//     conditions);
//   - Namespaces are watched metadata-only (see NamespaceMetadata): the
//     handler reads only labels and deletionTimestamp, so the spec/status of
//     every namespace in the cluster never enters memory.
//
// The owner stripping dispatches on GVK inside the DefaultTransform rather
// than through cache.Options.ByObject: ByObject keys are REST-mapped when the
// cache is BUILT, so an entry for an absent CRD (e.g. HelmRelease on a cluster
// without helm-controller) would make manager construction fail — while the
// informer pre-warm deliberately tolerates absent CRDs with a warning.
func CacheOptions() cache.Options {
	return cache.Options{DefaultTransform: cacheTransform}
}

var stripManagedFields = cache.TransformStripManagedFields()

// cacheTransform is the informer transform for every cached object: owning
// Kustomizations/HelmReleases are stripped to the fields the handler reads
// (StripOwnerForCache); everything else keeps its shape minus managedFields.
func cacheTransform(obj any) (any, error) {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		gvk := u.GroupVersionKind()
		if slices.ContainsFunc(fluxOwnerKinds, func(kind fluxOwnerKind) bool { return kind.gvk == gvk }) {
			return StripOwnerForCache(u)
		}
	}
	return stripManagedFields(obj)
}

const (
	kindNamespace = "Namespace"
	fieldIgnore   = "ignore"
	fieldSpec     = "spec"
)

// NamespaceMetadata returns the object the handler uses for cached Namespace
// reads: a PartialObjectMetadata, which the controller-runtime cache serves
// from a metadata-only informer (PartialObjectMetadata list+watch). The
// handler needs only labels and deletionTimestamp, and this keeps the full
// spec/status of every namespace in the cluster out of the cache.
func NamespaceMetadata() *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       kindNamespace,
		},
	}
}

// ownerCacheTypeFields and ownerCacheMetaFields are the type and metadata
// fields kept on a cached owner: what the informer machinery needs, without
// managedFields and annotations.
var ownerCacheTypeFields = []string{"apiVersion", "kind"}

var ownerCacheMetaFields = []string{"name", "namespace", "uid", "resourceVersion", "generation", "deletionTimestamp", "labels"}

var (
	ownerServiceAccountPath = []string{fieldSpec, "serviceAccountName"}
	ownerInventoryPath      = []string{"status", "inventory"}
)

const (
	// maxIgnoreRulesBytes caps the drift-ignore rules kept for one owner, as
	// JSON text. The rules are written by whoever owns the Kustomization or
	// HelmRelease and the CRDs do not bound them; a few hundred rules fit, and
	// an owner above the cap waives nothing.
	maxIgnoreRulesBytes = 64 << 10

	// ignoreRulesUnusable stands for rules over maxIgnoreRulesBytes. It is not
	// JSON, so that nothing can decode it into rules.
	ignoreRulesUnusable = "!unusable"

	// inventoryDelimiter surrounds every id of a compact inventory. An id is
	// "<namespace>_<name>_<group>_<kind>" and none of its parts can hold a
	// newline.
	inventoryDelimiter = "\n"
)

// StripOwnerForCache is the informer transform for cached Kustomizations and
// HelmReleases: it returns the compact owner (see compactOwner) without
// mutating its input, and passes through anything that is not an unstructured
// object (e.g. watch tombstones).
func StripOwnerForCache(obj any) (any, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return obj, nil
	}
	return compactOwner(u), nil
}

// compactOwner reduces a Kustomization or HelmRelease to what the handler
// reads, in the one shape its readers accept:
//
//   - apiVersion, kind and ownerCacheMetaFields;
//   - .spec.serviceAccountName, when it is a string;
//   - the drift-ignore rules (.spec.ignore, .spec.driftDetection.ignore) as
//     their JSON text, or ignoreRulesUnusable above maxIgnoreRulesBytes;
//   - .status.inventory as one string holding the entry ids, each surrounded
//     by inventoryDelimiter. An inventory without entries is dropped, which
//     keeps "nothing to check against" distinct from "id not listed".
//
// Text instead of decoded trees because both fields are written by tenants and
// cached cluster-wide under a small memory limit: a decoded map[string]any
// costs 7 to 26 times its JSON, and a few dozen owners with long ignore lists
// were enough to have every replica OOM-killed while its cache synced. The
// handler only tests membership of an id, and decodes the rules of one owner
// when a request is about to be denied.
//
// The input is never mutated. An owner that is already compact is returned as
// is, so the function is idempotent and costs a look at a handful of keys on
// an object that came out of the cache.
//
// A raw owner cannot carry a string where the CRD schema wants a list or an
// object, so a string found there is compact text.
func compactOwner(u *unstructured.Unstructured) *unstructured.Unstructured {
	if ownerIsCompact(u.Object) {
		return u
	}

	slim := map[string]any{}
	for _, key := range ownerCacheTypeFields {
		if v, found := u.Object[key]; found {
			slim[key] = v
		}
	}
	if meta, ok := u.Object["metadata"].(map[string]any); ok {
		slimMeta := make(map[string]any, len(ownerCacheMetaFields))
		for _, k := range ownerCacheMetaFields {
			if v, found := meta[k]; found {
				slimMeta[k] = v
			}
		}
		slim["metadata"] = slimMeta
	}

	// SetNestedField cannot fail below: slim holds only maps on these paths.
	if sa, found, _ := unstructured.NestedFieldNoCopy(u.Object, ownerServiceAccountPath...); found {
		if _, ok := sa.(string); ok {
			_ = unstructured.SetNestedField(slim, sa, ownerServiceAccountPath...)
		}
	}
	for _, kind := range fluxOwnerKinds {
		if rules, found, _ := unstructured.NestedFieldNoCopy(u.Object, kind.ignorePath...); found {
			if text, ok := compactIgnoreRules(rules); ok {
				_ = unstructured.SetNestedField(slim, text, kind.ignorePath...)
			}
		}
	}
	if inventory, found, _ := unstructured.NestedFieldNoCopy(u.Object, ownerInventoryPath...); found {
		if text, ok := compactInventory(inventory); ok {
			_ = unstructured.SetNestedField(slim, text, ownerInventoryPath...)
		}
	}

	return &unstructured.Unstructured{Object: slim}
}

// compactIgnoreRules returns the JSON text of an owner's drift-ignore rules, or
// false when there are none. Whatever was found is kept, a value that is not a
// list included: parseOwnerIgnoreRules refuses it, as it does the marker
// standing for rules over the cap.
func compactIgnoreRules(rules any) (string, bool) {
	switch v := rules.(type) {
	case string:
		return v, true
	case []any:
		if len(v) == 0 {
			return "", false
		}
	}
	text, err := json.Marshal(rules)
	if err != nil || len(text) > maxIgnoreRulesBytes {
		return ignoreRulesUnusable, true
	}
	return string(text), true
}

// compactInventory returns the ids of a .status.inventory as one delimited
// string, or false when it lists no entry. An entry without a usable id counts
// as an entry, as it always did: the inventory is readable, and matches no
// object.
func compactInventory(inventory any) (string, bool) {
	if text, ok := inventory.(string); ok {
		return text, true
	}
	inv, _ := inventory.(map[string]any)
	entries, _ := inv["entries"].([]any)
	if len(entries) == 0 {
		return "", false
	}

	ids := make([]string, 0, len(entries))
	size := len(inventoryDelimiter)
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		id, _ := entry["id"].(string)
		if id == "" || strings.Contains(id, inventoryDelimiter) {
			continue
		}
		ids = append(ids, id)
		size += len(id) + len(inventoryDelimiter)
	}
	var text strings.Builder
	text.Grow(size)
	text.WriteString(inventoryDelimiter)
	for _, id := range ids {
		text.WriteString(id)
		text.WriteString(inventoryDelimiter)
	}
	return text.String(), true
}

// inventoryContains reports whether a compact inventory lists id.
func inventoryContains(inventory, id string) bool {
	return !strings.Contains(id, inventoryDelimiter) &&
		strings.Contains(inventory, inventoryDelimiter+id+inventoryDelimiter)
}

// ownerIsCompact reports whether obj is exactly what compactOwner produces:
// nothing but the kept fields, with text where the raw object has trees.
func ownerIsCompact(obj map[string]any) bool {
	paths := make([][]string, 0, 2+len(fluxOwnerKinds))
	paths = append(paths, ownerServiceAccountPath, ownerInventoryPath)
	for _, kind := range fluxOwnerKinds {
		paths = append(paths, kind.ignorePath)
	}
	for key, value := range obj {
		switch {
		case slices.Contains(ownerCacheTypeFields, key):
		case key == "metadata":
			meta, ok := value.(map[string]any)
			if !ok {
				return false
			}
			for k := range meta {
				if !slices.Contains(ownerCacheMetaFields, k) {
					return false
				}
			}
		case !onlyStringsAt(value, paths, key):
			return false
		}
	}
	return true
}

// onlyStringsAt reports whether value, found at the given keys, is a string
// that one of paths ends on, or a non-empty map on the way to one and holding
// nothing else.
func onlyStringsAt(value any, paths [][]string, at ...string) bool {
	if _, ok := value.(string); ok {
		return slices.ContainsFunc(paths, func(path []string) bool { return slices.Equal(path, at) })
	}
	fields, ok := value.(map[string]any)
	onTheWay := slices.ContainsFunc(paths, func(path []string) bool {
		return len(path) > len(at) && slices.Equal(path[:len(at)], at)
	})
	if !ok || len(fields) == 0 || !onTheWay {
		return false
	}
	for key, field := range fields {
		if !onlyStringsAt(field, paths, append(slices.Clone(at), key)...) {
			return false
		}
	}
	return true
}
