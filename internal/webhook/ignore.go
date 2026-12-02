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
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

const maxCachedRegexes = 512

var (
	anchoredRegexCache     sync.Map
	anchoredRegexCacheSize atomic.Int64
)

// ignoreRule is a parsed Flux drift-ignore entry (Kustomization .spec.ignore
// or HelmRelease .spec.driftDetection.ignore): RFC 6901 JSON pointer paths,
// optionally scoped to objects matching target (a kustomize Selector).
type ignoreRule struct {
	paths  []string
	target map[string]interface{}
}

// parseIgnoreRules extracts .spec.ignore from a Kustomization. Kept as a
// convenience wrapper for unit tests; production code calls
// parseOwnerIgnoreRules so malformed entries fail closed.
func parseIgnoreRules(owner *unstructured.Unstructured) []ignoreRule {
	rules, err := parseOwnerIgnoreRules(owner, ManagedByKustomization)
	if err != nil {
		return nil
	}
	return rules
}

// parseOwnerIgnoreRules extracts drift-ignore rules from the owning Flux
// resource: .spec.ignore for Kustomizations and .spec.driftDetection.ignore
// for HelmReleases. Fails closed on type mismatches (e.g. a non-map target or
// non-string path) so a malformed rule can never degrade into a match-all
// waiver.
func parseOwnerIgnoreRules(owner *unstructured.Unstructured, managedBy string) ([]ignoreRule, error) {
	if owner == nil {
		return nil, nil
	}
	var fields []string
	switch managedBy {
	case ManagedByKustomization:
		fields = []string{"spec", fieldIgnore}
	case ManagedByHelmRelease:
		fields = []string{"spec", "driftDetection", fieldIgnore}
	default:
		return nil, nil
	}

	entries, found, err := unstructured.NestedSlice(owner.Object, fields...)
	if err != nil {
		return nil, fmt.Errorf("malformed %s: %w", strings.Join(fields, "."), err)
	}
	if !found || len(entries) == 0 {
		return nil, nil
	}

	rules := make([]ignoreRule, 0, len(entries))
	for i, e := range entries {
		entry, ok := e.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("malformed ignore rule at index %d: expected object, got %T", i, e)
		}
		paths, pathsFound, err := unstructured.NestedStringSlice(entry, "paths")
		if err != nil {
			return nil, fmt.Errorf("malformed paths in ignore rule at index %d: %w", i, err)
		}
		if !pathsFound || len(paths) == 0 {
			continue
		}
		target, targetFound, err := unstructured.NestedMap(entry, "target")
		if err != nil {
			return nil, fmt.Errorf("malformed target in ignore rule at index %d: %w", i, err)
		}
		if !targetFound {
			target = nil
		}
		rules = append(rules, ignoreRule{paths: paths, target: target})
	}
	return rules, nil
}

// ignoreSetForObject returns the union of JSON-pointer paths from every ignore
// rule whose target matches the object. Fails closed: an invalid pointer or
// selector in a matching rule returns an error so the caller keeps the deny.
func ignoreSetForObject(
	rules []ignoreRule,
	gvk schema.GroupVersionKind,
	name, namespace string,
	objLabels, objAnnotations map[string]string,
) (*fieldpath.Set, error) {
	set := fieldpath.NewSet()
	for _, rule := range rules {
		match, err := ruleMatchesObject(rule.target, gvk, name, namespace, objLabels, objAnnotations)
		if err != nil {
			return nil, err
		}
		if !match {
			continue
		}
		for _, ptr := range rule.paths {
			path, err := jsonPointerToPath(ptr)
			if err != nil {
				return nil, err
			}
			set.Insert(path)
		}
	}
	return set, nil
}

// jsonPointerToPath converts an RFC 6901 JSON pointer (e.g. "/spec/replicas")
// into a fieldpath.Path of field-name elements. The empty pointer "" addresses
// the whole document (root). Numeric segments are treated as field names, never
// list indices or keys: the value diff is schema-blind and collapses a list edit
// to the list path, so an ignore pointer that descends into a list index can
// never match a conflict and simply never waives.
func jsonPointerToPath(ptr string) (fieldpath.Path, error) {
	if ptr == "" {
		return fieldpath.Path{}, nil
	}
	if !strings.HasPrefix(ptr, "/") {
		return nil, fmt.Errorf("invalid JSON pointer %q: must start with '/'", ptr)
	}

	segments := strings.Split(ptr[1:], "/")
	path := make(fieldpath.Path, 0, len(segments))
	for _, seg := range segments {
		name := unescapeJSONPointer(seg)
		path = append(path, fieldpath.PathElement{FieldName: &name})
	}
	return path, nil
}

// unescapeJSONPointer reverses RFC 6901 escaping: ~1 -> "/" then ~0 -> "~".
// Order matters so that "~01" decodes to "~1", not "/".
func unescapeJSONPointer(seg string) string {
	seg = strings.ReplaceAll(seg, "~1", "/")
	seg = strings.ReplaceAll(seg, "~0", "~")
	return seg
}

// ruleMatchesObject reports whether an ignore rule's target selector matches the
// object under admission. A nil or empty target matches every object. The group,
// version, kind, name and namespace fields are anchored regular expressions
// (empty = match any); labelSelector and annotationSelector use Kubernetes
// selector syntax. This mirrors fluxcd/pkg/ssa/jsondiff selector semantics.
// Fails closed: an invalid regex or selector returns an error so the rule
// contributes no waiver.
func ruleMatchesObject(
	target map[string]interface{},
	gvk schema.GroupVersionKind,
	name, namespace string,
	objLabels, objAnnotations map[string]string,
) (bool, error) {
	if len(target) == 0 {
		return true, nil
	}

	patterns := map[string]string{
		"group": gvk.Group, "version": gvk.Version, "kind": gvk.Kind,
		"name": name, "namespace": namespace,
	}
	for key, value := range patterns {
		pattern, _, err := unstructured.NestedString(target, key)
		if err != nil {
			return false, fmt.Errorf("malformed target.%s: %w", key, err)
		}
		ok, err := anchoredRegexMatch(pattern, value)
		if err != nil || !ok {
			return ok, err
		}
	}

	if ok, err := selectorMatches(target, "labelSelector", objLabels); err != nil || !ok {
		return ok, err
	}
	return selectorMatches(target, "annotationSelector", objAnnotations)
}

// anchoredRegexMatch reports whether value matches pattern as an anchored regex.
// An empty pattern matches anything. Compiled regular expressions are cached in
// a bounded sync.Map to keep repeated admission checks allocation-light.
func anchoredRegexMatch(pattern, value string) (bool, error) {
	if pattern == "" {
		return true, nil
	}
	if cached, ok := anchoredRegexCache.Load(pattern); ok {
		return cached.(*regexp.Regexp).MatchString(value), nil
	}
	re, err := regexp.Compile("^(?:" + pattern + ")$")
	if err != nil {
		return false, fmt.Errorf("invalid selector regex %q: %w", pattern, err)
	}
	if anchoredRegexCacheSize.Load() < maxCachedRegexes {
		if _, loaded := anchoredRegexCache.LoadOrStore(pattern, re); !loaded {
			anchoredRegexCacheSize.Add(1)
		}
	}
	return re.MatchString(value), nil
}

// selectorMatches reports whether the object's labels or annotations satisfy the
// Kubernetes selector at target[key]. An empty selector matches anything.
func selectorMatches(target map[string]interface{}, key string, set map[string]string) (bool, error) {
	expr, _, err := unstructured.NestedString(target, key)
	if err != nil {
		return false, fmt.Errorf("malformed target.%s: %w", key, err)
	}
	if expr == "" {
		return true, nil
	}
	sel, err := labels.Parse(expr)
	if err != nil {
		return false, fmt.Errorf("invalid %s %q: %w", key, expr, err)
	}
	return sel.Matches(labels.Set(set)), nil
}
