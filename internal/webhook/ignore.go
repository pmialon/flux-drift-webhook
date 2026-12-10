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
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// selectorRegexBudget bounds the regular-expression work one request can
// trigger. Ignore rules are written by whoever owns the Kustomization or
// HelmRelease — a tenant, in a multi-tenant cluster — and their selectors are
// compiled and matched while a request waits. Unbounded, one rule took the
// webhook down: a long literal under a counted repetition (a 1 KiB pattern)
// compiles to more than a hundred megabytes, the pod is OOM-killed, and under
// failurePolicy Ignore every request is admitted meanwhile. The unit is about
// one instruction of the compiled program: a name or an alternation of names
// costs a few dozen, so the budget covers hundreds of ordinary rules and keeps
// the worst case in the tens of milliseconds.
const selectorRegexBudget = 1 << 15

// ignoreRule is a parsed Flux drift-ignore entry (Kustomization .spec.ignore
// or HelmRelease .spec.driftDetection.ignore): RFC 6901 JSON pointer paths,
// optionally scoped to objects matching target (a kustomize Selector).
type ignoreRule struct {
	paths  []string
	target map[string]interface{}
}

// parseOwnerIgnoreRules extracts drift-ignore rules from the owning Flux
// resource: .spec.ignore for Kustomizations and .spec.driftDetection.ignore
// for HelmReleases. The owner is read in its compact shape, where the rules are
// JSON text (see compactOwner; applied here too, at no cost on an owner that
// came through getOwner, so that a raw owner reads the same). Fails closed on
// rules over maxIgnoreRulesBytes and on type mismatches (e.g. a non-map target
// or non-string path), so a malformed rule can never degrade into a match-all
// waiver.
func parseOwnerIgnoreRules(owner *unstructured.Unstructured, managedBy string) ([]ignoreRule, error) {
	kind, ok := ownerKind(managedBy)
	if owner == nil || !ok {
		return nil, nil
	}

	field := strings.Join(kind.ignorePath, ".")
	// A compact owner holds its rules as text, whatever they were.
	text, found, _ := unstructured.NestedString(compactOwner(owner).Object, kind.ignorePath...)
	if !found {
		return nil, nil
	}
	if text == ignoreRulesUnusable {
		return nil, fmt.Errorf("%s is larger than %d bytes of JSON", field, maxIgnoreRulesBytes)
	}
	var decoded any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		return nil, fmt.Errorf("malformed %s: %w", field, err)
	}
	entries, ok := decoded.([]any)
	if !ok {
		return nil, fmt.Errorf("malformed %s: expected a list, got %T", field, decoded)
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
		target, _, err := unstructured.NestedMap(entry, "target")
		if err != nil {
			return nil, fmt.Errorf("malformed target in ignore rule at index %d: %w", i, err)
		}
		rules = append(rules, ignoreRule{paths: paths, target: target})
	}
	return rules, nil
}

// ignoreSetForObject returns the union of JSON-pointer paths from every ignore
// rule whose target matches the object. Fails closed: an invalid pointer or
// selector in a matching rule, or selectors over selectorRegexBudget, return an
// error so the caller keeps the deny.
func ignoreSetForObject(
	rules []ignoreRule,
	gvk schema.GroupVersionKind,
	name, namespace string,
	objLabels, objAnnotations map[string]string,
) (*fieldpath.Set, error) {
	budget := selectorRegexBudget
	var paths []fieldpath.Path
	for _, rule := range rules {
		match, err := ruleMatchesObject(rule.target, gvk, name, namespace, objLabels, objAnnotations, &budget)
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
			paths = append(paths, path)
		}
	}
	// Sorted first: a fieldpath.Set keeps its members ordered, so inserting a
	// long list in the order it was written costs a shift per path.
	slices.SortFunc(paths, fieldpath.Path.Compare)
	return fieldpath.NewSet(paths...), nil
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
// contributes no waiver. regexBudget is what remains of selectorRegexBudget.
func ruleMatchesObject(
	target map[string]interface{},
	gvk schema.GroupVersionKind,
	name, namespace string,
	objLabels, objAnnotations map[string]string,
	regexBudget *int,
) (bool, error) {
	if len(target) == 0 {
		return true, nil
	}

	// Every pattern is evaluated, in a fixed order: a rule with one pattern
	// that does not match and one that is invalid must not be "no match" or
	// "error" — which waives nothing for the whole owner — at random.
	matches := true
	for _, p := range []struct{ key, value string }{
		{"group", gvk.Group}, {"version", gvk.Version}, {"kind", gvk.Kind},
		{"name", name}, {"namespace", namespace},
	} {
		pattern, _, err := unstructured.NestedString(target, p.key)
		if err != nil {
			return false, fmt.Errorf("malformed target.%s: %w", p.key, err)
		}
		ok, err := anchoredRegexMatch(pattern, p.value, regexBudget)
		if err != nil {
			return false, err
		}
		matches = matches && ok
	}
	if !matches {
		return false, nil
	}

	if ok, err := selectorMatches(target, "labelSelector", objLabels); err != nil || !ok {
		return ok, err
	}
	return selectorMatches(target, "annotationSelector", objAnnotations)
}

// anchoredRegexMatch reports whether value matches pattern as an anchored
// regex. An empty pattern matches anything. The pattern's cost is taken from
// budget before it is compiled; a pattern the budget does not cover is an error.
func anchoredRegexMatch(pattern, value string, budget *int) (bool, error) {
	if pattern == "" {
		return true, nil
	}
	anchored := "^(?:" + pattern + ")$"
	// The cost is at least proportional to the length: do not even parse a
	// pattern that cannot fit.
	if len(pattern) > *budget {
		return false, fmt.Errorf("selector regexes exceed the budget of %d", selectorRegexBudget)
	}
	// Parsing is cheap, compiling is not: the cost is read off the parsed
	// pattern first. One that does not parse is reported by Compile below.
	if tree, err := syntax.Parse(anchored, syntax.Perl); err == nil {
		if *budget -= regexCost(tree); *budget < 0 {
			return false, fmt.Errorf("selector regexes exceed the budget of %d", selectorRegexBudget)
		}
	}
	re, err := regexp.Compile(anchored)
	if err != nil {
		return false, fmt.Errorf("invalid selector regex %q: %w", pattern, err)
	}
	return re.MatchString(value), nil
}

// regexCost estimates the size of the program re compiles to, without compiling
// it: one per node, one per literal rune or class range, multiplied by the
// count of every repetition around them. It saturates instead of overflowing.
func regexCost(re *syntax.Regexp) int {
	const saturated = 1 << 30
	cost := 1
	switch re.Op {
	case syntax.OpLiteral:
		cost += len(re.Rune)
	case syntax.OpCharClass:
		cost += len(re.Rune) / 2
	}
	for _, sub := range re.Sub {
		cost = min(cost+regexCost(sub), saturated)
	}
	if re.Op == syntax.OpRepeat {
		// x{n,m} is m copies of x; x{n,} is n copies and a loop.
		count := re.Max
		if count < 0 {
			count = re.Min + 1
		}
		cost = min(cost*max(count, 1), saturated)
	}
	return cost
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
