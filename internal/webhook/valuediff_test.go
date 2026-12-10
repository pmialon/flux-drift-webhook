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
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// declaredFieldUpdate is an UPDATE by a human of an object on which Flux
// declares .spec.field and nothing else. The values are JSON, so that the
// table below controls the exact type the decoder hands to the diff.
func declaredFieldUpdate(oldField, newField string, oldOther, newOther int) admission.Request {
	const object = `{"apiVersion":"example.com/v1","kind":"Widget","metadata":{"name":"test-pod","namespace":"default",` +
		`"labels":{"kustomize.toolkit.fluxcd.io/name":"my-app","kustomize.toolkit.fluxcd.io/namespace":"flux-system"},` +
		`"managedFields":[{"manager":"kustomize-controller","operation":"Apply","fieldsV1":{"f:spec":{"f:field":{}}}}]},` +
		`"spec":{"field":%s,"other":%d}}`
	req := createAdmissionRequest(admissionv1.Update,
		runtime.RawExtension{Raw: fmt.Appendf(nil, object, newField, newOther)}, "default", "test-pod")
	req.OldObject = runtime.RawExtension{Raw: fmt.Appendf(nil, object, oldField, oldOther)}
	req.UserInfo = adminUser()
	return req
}

// nested wraps leaf in more levels than the value comparison walks.
func nested(open, leaf, closing string) string {
	const depth = 120
	return strings.Repeat(open, depth) + leaf + strings.Repeat(closing, depth)
}

func TestHandle_AnyValueChangeOnADeclaredFieldIsDrift(t *testing.T) {
	// The diff is schema-blind and compares decoded JSON. Each row is a way of
	// changing what a field holds that a comparison written with one value
	// shape in mind lets through.
	tests := []struct {
		name     string
		old, new string
	}{
		{"boolean flipped", `false`, `true`},
		{"null replaced by a value", `null`, `"x"`},
		{"value replaced by null", `"x"`, `null`},
		{"nested key changed", `{"a":{"b":1}}`, `{"a":{"b":2}}`},
		{"list element appended", `["a"]`, `["a","b"]`},
		{"list element removed", `["a","b"]`, `["a"]`},
		{"list reordered", `["a","b"]`, `["b","a"]`},
		{"list nested in a list element", `[{"name":"app","args":["--safe"]}]`, `[{"name":"app","args":["--unsafe"]}]`},
		{"key added inside a list element", `[{"name":"app"}]`, `[{"name":"app","privileged":true}]`},
		{"key removed inside a list element", `[{"name":"app","privileged":false}]`, `[{"name":"app"}]`},
		{"object replaced by a string", `{"a":1}`, `"a"`},
		{"string replaced by an object", `"a"`, `{"a":1}`},
		{"list replaced by a string", `["a"]`, `"a"`},
		{"number replaced by its string", `8080`, `"8080"`},
		{"string replaced by its number", `"8080"`, `8080`},
		{"fraction replaced by its string", `1.5`, `"1.5"`},
		{"boolean replaced by its string", `true`, `"true"`},
		{"object in a list replaced by a string", `[{"a":1}]`, `["a"]`},
		{"list in a list replaced by a string", `[["a"]]`, `["a"]`},
		// Past the depth the comparison is willing to walk, values are taken
		// as different rather than as equal.
		{"lists nested beyond the comparison depth", nested(`[`, `"a"`, `]`), nested(`[`, `"b"`, `]`)},
		{"objects nested beyond the comparison depth", `[` + nested(`{"k":`, `"a"`, `}`) + `]`, `[` + nested(`{"k":`, `"b"`, `}`) + `]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := declaredFieldUpdate(tt.old, tt.new, 1, 1)

			if got := recordedDecision(t, newTestHandler(), req); got != ReasonDeniedUpdateFluxManaged {
				t.Errorf("decision = %q, want %q", got, ReasonDeniedUpdateFluxManaged)
			}
		})
	}
}

func TestHandle_SameValueOnADeclaredFieldIsNotDrift(t *testing.T) {
	// The counterpart: an UPDATE of an undeclared field must not be refused
	// because a declared one, left as it was, compares unequal to itself.
	tests := []struct {
		name     string
		old, new string
	}{
		{"null", `null`, `null`},
		{"boolean", `true`, `true`},
		{"integer", `8080`, `8080`},
		{"fraction", `1.5`, `1.5`},
		{"string", `"x"`, `"x"`},
		{"object, keys in another order", `{"a":1,"b":[1,2]}`, `{"b":[1,2],"a":1}`},
		{"list of objects", `[{"name":"app","args":["--safe"],"ports":[{"p":80}]}]`, `[{"args":["--safe"],"ports":[{"p":80}],"name":"app"}]`},
		{"empty list", `[]`, `[]`},
		{"empty object", `{}`, `{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := declaredFieldUpdate(tt.old, tt.new, 1, 2)

			if got := recordedDecision(t, newTestHandler(), req); got != ReasonAllowedNoFieldConflict {
				t.Errorf("decision = %q, want %q", got, ReasonAllowedNoFieldConflict)
			}
		})
	}
}

func TestComputeFieldDiff_StopsDescendingAtTheDocumentedDepth(t *testing.T) {
	// Past 50 levels the diff no longer descends: it reports the ancestor at
	// that depth as modified, so an object built to exhaust the walk costs a
	// bounded amount of work and its deep drift is still caught.
	deep := func(leaf string) *unstructured.Unstructured {
		var value interface{} = leaf
		for range 60 {
			value = map[string]interface{}{"k": value}
		}
		return &unstructured.Unstructured{Object: value.(map[string]interface{})}
	}

	var lengths []int
	ComputeFieldDiff(deep("a"), deep("b")).Iterate(func(p fieldpath.Path) { lengths = append(lengths, len(p)) })

	if len(lengths) != 1 || lengths[0] != 50 {
		t.Errorf("modified path lengths = %v, want a single path of 50 elements", lengths)
	}
}

func TestComputeFieldDiff_ValuesTheDecoderNeverProduces(t *testing.T) {
	// Callers building objects by hand may hold Go types the JSON decoder never
	// yields, some of them not comparable with ==. They are compared by value.
	object := func(value interface{}) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"field": value}}}
	}
	tests := []struct {
		name         string
		old, new     interface{}
		wantModified bool
	}{
		{"equal int32", int32(1), int32(1), false},
		{"different int32", int32(1), int32(2), true},
		{"equal string slices", []string{"a"}, []string{"a"}, false},
		{"different string slices", []string{"a"}, []string{"b"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := !ComputeFieldDiff(object(tt.old), object(tt.new)).Empty(); got != tt.wantModified {
				t.Errorf("modified = %v, want %v", got, tt.wantModified)
			}
		})
	}
}

func TestChildPath_SiblingsDoNotShareStorage(t *testing.T) {
	// A prefix with spare capacity: appending in place would hand both
	// siblings the same backing array, the second overwriting the first.
	root := "spec"
	prefix := make(fieldpath.Path, 1, 8)
	prefix[0] = fieldpath.PathElement{FieldName: &root}

	first, second := childPath(prefix, "replicas"), childPath(prefix, "template")
	if got := *first[1].FieldName; got != "replicas" {
		t.Errorf("first sibling reads %q after the second was built", got)
	}
	if got := *second[1].FieldName; got != "template" {
		t.Errorf("second sibling reads %q", got)
	}
	if len(prefix) != 1 {
		t.Errorf("prefix grew to %d elements", len(prefix))
	}
}
