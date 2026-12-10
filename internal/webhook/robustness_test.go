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
	"regexp/syntax"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// What a request or an owning Flux object contains must not decide how long the
// webhook computes: past timeoutSeconds the API server stops waiting and, under
// failurePolicy Ignore, admits the request.

// slowdown returns how many times longer work(largeInput) takes than work(smallInput),
// keeping the best of a few runs of each so that a busy machine does not skew
// the ratio. The bound sits far from both: quadratic work measured over 200.
func slowdown(work func(n int)) float64 {
	best := func(n int) time.Duration {
		fastest := time.Duration(1<<63 - 1)
		for range 5 {
			start := time.Now()
			work(n)
			fastest = min(fastest, time.Since(start))
		}
		return fastest
	}
	return float64(best(largeInput)) / float64(best(smallInput))
}

// For eight times the input, linear work takes about eight times longer and
// quadratic work at least sixty-four times.
const (
	smallInput        = 10_000
	largeInput        = 8 * smallInput
	maxLinearSlowdown = 60
)

func TestComputeFieldDiff_ScalesWithTheNumberOfChangedKeys(t *testing.T) {
	objects := func(n int) (*unstructured.Unstructured, *unstructured.Unstructured) {
		oldData, newData := map[string]interface{}{}, map[string]interface{}{}
		for i := range n {
			oldData[fmt.Sprintf("k%d", i)] = "a"
			newData[fmt.Sprintf("k%d", i)] = "b"
		}
		return &unstructured.Unstructured{Object: map[string]interface{}{"data": oldData}},
			&unstructured.Unstructured{Object: map[string]interface{}{"data": newData}}
	}

	oldObj, newObj := objects(1000)
	if got := ComputeFieldDiff(oldObj, newObj).Size(); got != 1000 {
		t.Fatalf("diff holds %d paths, want 1000", got)
	}

	inputs := map[int][2]*unstructured.Unstructured{}
	for _, n := range []int{smallInput, largeInput} {
		o, n2 := objects(n)
		inputs[n] = [2]*unstructured.Unstructured{o, n2}
	}
	if got := slowdown(func(n int) { ComputeFieldDiff(inputs[n][0], inputs[n][1]) }); got > maxLinearSlowdown {
		t.Errorf("diffing 8 times more changed keys took %.0f times longer: the diff is not linear", got)
	}
}

func TestIgnoreSetForObject_ScalesWithTheNumberOfPaths(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	// Written in descending order, the worst case for an ordered set.
	rules := func(n int) []ignoreRule {
		paths := make([]string, n)
		for i := range n {
			paths[i] = fmt.Sprintf("/data/k%09d", n-i)
		}
		return []ignoreRule{{paths: paths}}
	}

	set, err := ignoreSetForObject(rules(1000), gvk, "web", "default", nil, nil)
	if err != nil || set.Size() != 1000 {
		t.Fatalf("ignoreSetForObject = (%d paths, %v), want 1000 paths", set.Size(), err)
	}

	inputs := map[int][]ignoreRule{smallInput: rules(smallInput), largeInput: rules(largeInput)}
	got := slowdown(func(n int) {
		if _, err := ignoreSetForObject(inputs[n], gvk, "web", "default", nil, nil); err != nil {
			t.Fatal(err)
		}
	})
	if got > maxLinearSlowdown {
		t.Errorf("8 times more ignore paths took %.0f times longer: building the ignore set is not linear", got)
	}
}

func TestRegexCost(t *testing.T) {
	cost := func(pattern string) int {
		t.Helper()
		tree, err := syntax.Parse("^(?:"+pattern+")$", syntax.Perl)
		if err != nil {
			t.Fatalf("%q: %v", pattern, err)
		}
		return regexCost(tree)
	}

	// What people write in a target selector.
	for _, pattern := range []string{
		"podinfo", "podinfo-.*", "Deployment|StatefulSet|DaemonSet", "v1(beta[0-9]+)?",
		`(.+\.)?cluster\.x-k8s\.io`, "(frontend|backend)-[a-z0-9]{5,10}",
		`[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*`,
		"[a-z0-9-]{1,253}", strings.Repeat("some-service-name|", 100) + "last",
	} {
		if got := cost(pattern); got > selectorRegexBudget/8 {
			t.Errorf("regexCost(%q) = %d: an ordinary selector must take a small share of the budget (%d)",
				pattern, got, selectorRegexBudget)
		}
	}

	// What compiles to megabytes, or runs for milliseconds per match.
	for _, pattern := range []string{
		"(?:" + strings.Repeat("a", 990) + "){1000}",
		"(?:" + strings.Repeat("a", 200) + "){1000}",
		`(?:\pL{1000})`,
		"(?:a?){1000}(?:a{1000}){33}",
		"(?:(?:a{30}){30}){30}",
		"(?:" + strings.Repeat("a", 990) + "){999,}",
	} {
		tree, err := syntax.Parse(pattern, syntax.Perl)
		if err != nil {
			continue // refused by the parser itself: nothing to bound
		}
		if got := regexCost(tree); got <= selectorRegexBudget {
			t.Errorf("regexCost(%.40q…) = %d, want more than the budget (%d)", pattern, got, selectorRegexBudget)
		}
	}

	// Nested counts saturate instead of overflowing.
	deep := &syntax.Regexp{Op: syntax.OpLiteral, Rune: []rune("a")}
	for range 20 {
		deep = &syntax.Regexp{Op: syntax.OpRepeat, Min: 1000, Max: 1000, Sub: []*syntax.Regexp{deep}}
	}
	if got := regexCost(deep); got <= selectorRegexBudget {
		t.Errorf("regexCost(nested repeats) = %d, want a saturated positive cost", got)
	}
}

func TestIgnoreSetForObject_SelectorRegexBudget(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	named := func(pattern string) ignoreRule {
		return ignoreRule{paths: []string{"/spec/replicas"}, target: map[string]interface{}{"name": pattern}}
	}

	t.Run("one pattern that compiles to megabytes waives nothing, at once", func(t *testing.T) {
		bomb := "(?:" + strings.Repeat("a", 990) + "){1000}"
		start := time.Now()
		_, err := ignoreSetForObject([]ignoreRule{named(bomb)}, gvk, "web", "default", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "budget") {
			t.Fatalf("err = %v, want a budget error", err)
		}
		// Compiling it takes more than a second and a hundred megabytes.
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Errorf("refusing the pattern took %v: it was compiled", elapsed)
		}
	})

	t.Run("a pattern longer than the budget is not parsed", func(t *testing.T) {
		_, err := ignoreSetForObject([]ignoreRule{named(strings.Repeat("a", selectorRegexBudget+1))},
			gvk, "web", "default", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "budget") {
			t.Fatalf("err = %v, want a budget error", err)
		}
	})

	t.Run("the budget is shared by the rules of one owner", func(t *testing.T) {
		// Each pattern is far below the budget; together they are not.
		expensive := "(?:" + strings.Repeat("a", 50) + "){100}"
		rules := make([]ignoreRule, 0, 10)
		for range 10 {
			rules = append(rules, named(expensive))
		}
		if _, err := ignoreSetForObject(rules[:1], gvk, "web", "default", nil, nil); err != nil {
			t.Fatalf("one such rule must be evaluated: %v", err)
		}
		if _, err := ignoreSetForObject(rules, gvk, "web", "default", nil, nil); err == nil {
			t.Fatal("ten such rules must exceed the budget")
		}
	})

	t.Run("hundreds of ordinary rules fit", func(t *testing.T) {
		rules := make([]ignoreRule, 0, 300)
		for i := range 300 {
			rules = append(rules, ignoreRule{
				paths: []string{fmt.Sprintf("/data/key-%d", i)},
				target: map[string]interface{}{
					"group": "apps", "version": "v1", "kind": "Deployment|StatefulSet",
					"name": fmt.Sprintf("web|service-%d-.*", i), "namespace": "default",
				},
			})
		}
		set, err := ignoreSetForObject(rules, gvk, "web", "default", nil, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if set.Size() != 300 {
			t.Errorf("ignore set holds %d paths, want 300", set.Size())
		}
	})
}

func TestDescribeFields(t *testing.T) {
	paths := func(n int) *unstructured.Unstructured {
		data := map[string]interface{}{}
		for i := range n {
			data[fmt.Sprintf("k%03d", i)] = "a"
		}
		return &unstructured.Unstructured{Object: map[string]interface{}{"data": data}}
	}
	empty := &unstructured.Unstructured{Object: map[string]interface{}{}}

	if got := describeFields(ComputeFieldDiff(empty, empty)); got != "" {
		t.Errorf("describeFields(empty) = %q, want nothing", got)
	}
	set := ComputeFieldDiff(&unstructured.Unstructured{Object: map[string]interface{}{"data": map[string]interface{}{}}}, paths(2))
	if got, want := describeFields(set), ".data.k000\n.data.k001"; got != want {
		t.Errorf("describeFields() = %q, want %q", got, want)
	}
	set = ComputeFieldDiff(&unstructured.Unstructured{Object: map[string]interface{}{"data": map[string]interface{}{}}}, paths(maxDescribedFields))
	if got := describeFields(set); strings.Contains(got, "more") || strings.Count(got, "\n") != maxDescribedFields-1 {
		t.Errorf("describeFields(%d paths) = %q, want them all and no count", maxDescribedFields, got)
	}
	set = ComputeFieldDiff(&unstructured.Unstructured{Object: map[string]interface{}{"data": map[string]interface{}{}}}, paths(500))
	got := describeFields(set)
	if !strings.HasSuffix(got, "\n(and 480 more)") || strings.Count(got, "\n") != maxDescribedFields {
		t.Errorf("describeFields(500 paths) = %q, want %d paths and the count of the rest", got, maxDescribedFields)
	}
}

func TestComputeFieldDiff_ScalesWithTheNumberOfFinalizers(t *testing.T) {
	// Every finalizer swapped for another, and the same list reversed.
	objects := func(n int) [3]*unstructured.Unstructured {
		names := func(prefix string, reversed bool) []interface{} {
			out := make([]interface{}, n)
			for i := range n {
				j := i
				if reversed {
					j = n - 1 - i
				}
				out[i] = fmt.Sprintf("example.com/%s-%09d", prefix, j)
			}
			return out
		}
		object := func(finalizers []interface{}) *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]interface{}{
				"metadata": map[string]interface{}{"finalizers": finalizers},
			}}
		}
		return [3]*unstructured.Unstructured{object(names("a", false)), object(names("b", false)), object(names("a", true))}
	}

	small := objects(100)
	if got := ComputeFieldDiff(small[0], small[1]).Size(); got != 200 {
		t.Fatalf("swap: diff holds %d paths, want 200", got)
	}
	if got := ComputeFieldDiff(small[0], small[2]); !got.Empty() {
		t.Fatalf("reorder: diff = %s, want nothing", got)
	}

	inputs := map[int][3]*unstructured.Unstructured{smallInput: objects(smallInput), largeInput: objects(largeInput)}
	for other, name := range map[int]string{1: "swapping", 2: "reordering"} {
		got := slowdown(func(n int) { ComputeFieldDiff(inputs[n][0], inputs[n][other]) })
		if got > maxLinearSlowdown {
			t.Errorf("%s 8 times more finalizers took %.0f times longer: the diff is not linear", name, got)
		}
	}
}

func TestOwnerReferenceAdded_ScalesWithTheNumberOfReferences(t *testing.T) {
	refs := func(n int) [2][]metav1.OwnerReference {
		forward, backward := make([]metav1.OwnerReference, n), make([]metav1.OwnerReference, n)
		for i := range n {
			forward[i] = metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: fmt.Sprintf("owner-%d", i)}
			backward[n-1-i] = forward[i]
		}
		return [2][]metav1.OwnerReference{forward, backward}
	}
	inputs := map[int][2][]metav1.OwnerReference{smallInput: refs(smallInput), largeInput: refs(largeInput)}
	got := slowdown(func(n int) {
		if ownerReferenceAdded(inputs[n][0], inputs[n][1]) {
			t.Fatal("a reordered list names no new owner")
		}
	})
	if got > maxLinearSlowdown {
		t.Errorf("8 times more owner references took %.0f times longer: the comparison is not linear", got)
	}
}
