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
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// Fuzz_extractMetadata feeds arbitrary bytes to the admission-object metadata
// parser. It must never panic; a parse error is an acceptable outcome.
func Fuzz_extractMetadata(f *testing.F) {
	f.Add([]byte(`{"metadata":{"name":"x","labels":{"a":"b"}}}`))
	f.Add([]byte(`{"metadata":{"deletionTimestamp":"2024-01-01T00:00:00Z"}}`))
	f.Add([]byte(`{"metadata":{}}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`null`))
	f.Add([]byte(``))

	f.Fuzz(func(_ *testing.T, raw []byte) {
		var meta metav1.ObjectMeta
		_ = extractMetadata(raw, &meta)
	})
}

// Fuzz_ComputeFieldDiff feeds two arbitrary JSON documents through the
// Server-Side Apply field diff. The bounded recursion (maxDiffDepth) must
// prevent any panic or stack overflow on deeply nested or malformed input.
func Fuzz_ComputeFieldDiff(f *testing.F) {
	f.Add([]byte(`{"spec":{"replicas":1}}`), []byte(`{"spec":{"replicas":2}}`))
	f.Add([]byte(`{"a":[1,2,3]}`), []byte(`{"a":[1,2]}`))
	f.Add([]byte(`{"x":{"y":{"z":1}}}`), []byte(`{"x":{"y":{"z":2}}}`))
	f.Add([]byte(`{}`), []byte(`{}`))

	f.Fuzz(func(_ *testing.T, oldRaw, newRaw []byte) {
		oldObj := &unstructured.Unstructured{}
		newObj := &unstructured.Unstructured{}
		if json.Unmarshal(oldRaw, &oldObj.Object) != nil {
			return
		}
		if json.Unmarshal(newRaw, &newObj.Object) != nil {
			return
		}
		_ = ComputeFieldDiff(oldObj, newObj)
	})
}

// Fuzz_FluxManagedFields feeds arbitrary FieldsV1 JSON to the managed-fields
// extractor (structured-merge-diff FromJSON). It must never panic; a parse
// error is an acceptable outcome. CompareFluxManagedFields, which the UPDATE
// path uses to parse both objects in one go, must agree with it.
func Fuzz_FluxManagedFields(f *testing.F) {
	f.Add([]byte(`{"f:spec":{"f:replicas":{}}}`))
	f.Add([]byte(`{"f:metadata":{"f:labels":{}}}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`not-json`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		entries := []metav1.ManagedFieldsEntry{
			{
				Manager:   FluxKustomizeManager,
				Operation: metav1.ManagedFieldsOperationApply,
				FieldsV1:  metav1.NewFieldsV1(string(raw)),
			},
		}
		want, wantErr := FluxManagedFields(entries, false)
		c, err := CompareFluxManagedFields(entries, entries, false, "")
		if (err != nil) != (wantErr != nil) {
			t.Fatalf("CompareFluxManagedFields error = %v, FluxManagedFields error = %v", err, wantErr)
		}
		if err == nil && (!c.Old.Equals(want) || !c.New.Equals(want) || !c.Added.Empty() || c.SpoofedManager != "") {
			t.Fatalf("CompareFluxManagedFields(e, e) = %+v, want Old = New = %v and no tampering", c, want)
		}
	})
}

// Fuzz_jsonPointerToPath feeds arbitrary strings to the RFC 6901 JSON pointer
// parser used for Kustomization .spec.ignore paths. It must never panic; a parse
// error is an acceptable outcome.
func Fuzz_jsonPointerToPath(f *testing.F) {
	f.Add("/spec/replicas")
	f.Add("/a~1b/~0c")
	f.Add("")
	f.Add("no-leading-slash")
	f.Add("/")
	f.Add("///")
	f.Add("/~")

	f.Fuzz(func(_ *testing.T, ptr string) {
		_, _ = jsonPointerToPath(ptr)
	})
}

// Fuzz_IgnoreRules exercises rule parsing and selector/pointer evaluation on
// arbitrary JSON owner payloads; malformed inputs must fail closed cleanly
// without panicking.
func Fuzz_IgnoreRules(f *testing.F) {
	f.Add([]byte(`{"spec":{"ignore":[{"paths":["/spec/replicas"],"target":{"kind":"Deployment","labelSelector":"app=web"}}]}}`), "Deployment", "web", "default")
	f.Add([]byte(`{"spec":{"driftDetection":{"ignore":[{"paths":["/spec/replicas"],"target":{"name":"web.*"}}]}}}`), "Deployment", "web", "default")
	f.Add([]byte(`{"spec":{"ignore":[{"paths":["bad"],"target":"invalid"}]}}`), "Pod", "p", "ns")

	f.Fuzz(func(_ *testing.T, ownerRaw []byte, kind, name, ns string) {
		u := &unstructured.Unstructured{}
		if json.Unmarshal(ownerRaw, &u.Object) != nil {
			return
		}
		for _, managedBy := range []string{ManagedByKustomization, ManagedByHelmRelease} {
			rules, err := parseOwnerIgnoreRules(u, managedBy)
			if err != nil {
				continue
			}
			_, _ = ignoreSetForObject(rules, schema.GroupVersionKind{Kind: kind}, name, ns, map[string]string{"app": "web"}, nil)
		}
	})
}

// Fuzz_GetConflictingFields exercises the hierarchy-aware fieldpath set
// algebra against arbitrary FieldsV1 documents.
func Fuzz_GetConflictingFields(f *testing.F) {
	f.Add([]byte(`{"f:spec":{"f:replicas":{}}}`), []byte(`{"f:spec":{"f:template":{}}}`))
	f.Add([]byte(`{"f:spec":{"f:template":{"f:spec":{"f:containers":{}}}}}`), []byte(realisticContainersFieldsV1))
	f.Add([]byte(`{}`), []byte(`{}`))

	f.Fuzz(func(_ *testing.T, modRaw, fluxRaw []byte) {
		mod := &fieldpath.Set{}
		flux := &fieldpath.Set{}
		if mod.FromJSON(bytes.NewReader(modRaw)) != nil || flux.FromJSON(bytes.NewReader(fluxRaw)) != nil {
			return
		}
		_ = GetConflictingFields(mod, flux)
		_ = WaiveIgnoredConflicts(mod, flux)
	})
}

// Fuzz_StripOwnerForCache feeds arbitrary unstructured JSON through the cache
// transform. Whatever the input, the transform must not panic nor mutate it,
// must be idempotent, and its output must hold text — never a decoded tree —
// where the owner's inventory and ignore rules are.
func Fuzz_StripOwnerForCache(f *testing.F) {
	f.Add([]byte(`{"apiVersion":"kustomize.toolkit.fluxcd.io/v1","kind":"Kustomization",` +
		`"metadata":{"name":"a","annotations":{"k":"v"},"managedFields":[]},` +
		`"spec":{"serviceAccountName":"sa","path":"./big","ignore":[{"paths":["/spec/replicas"]}]},` +
		`"status":{"inventory":{"entries":[{"id":"ns_a__ConfigMap","v":"v1"}]}}}`))
	f.Add([]byte(`{"spec":{"driftDetection":{"mode":"enabled","ignore":[{"paths":["/a"],"target":{"kind":"A"}}]}},` +
		`"status":{"inventory":{"entries":[{"id":"a\nb"},{"id":7},"x",{}]}}}`))
	f.Add([]byte(`{"spec":{"ignore":"[]","serviceAccountName":7,"driftDetection":"x"},"status":{"inventory":""}}`))
	f.Add([]byte(`{"spec":{"ignore":{},"driftDetection":{}},"status":{"inventory":{"entries":[]}}}`))
	f.Add([]byte(`{"metadata":"not-a-map"}`))
	f.Add([]byte(`{}`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		u := &unstructured.Unstructured{}
		if json.Unmarshal(raw, &u.Object) != nil {
			return
		}
		untouched := u.DeepCopy()

		out, err := StripOwnerForCache(u)
		if err != nil {
			t.Fatalf("StripOwnerForCache() error = %v", err)
		}
		if !reflect.DeepEqual(u, untouched) {
			t.Fatalf("StripOwnerForCache mutated its input %s", raw)
		}
		once := out.(*unstructured.Unstructured)
		if !ownerIsCompact(once.Object) {
			t.Fatalf("output is not compact: %#v", once.Object)
		}
		for _, path := range [][]string{ownerInventoryPath, fluxOwnerKinds[0].ignorePath, fluxOwnerKinds[1].ignorePath} {
			if v, found, _ := unstructured.NestedFieldNoCopy(once.Object, path...); found {
				if _, isText := v.(string); !isText {
					t.Fatalf("%v holds a %T after the transform, want text", path, v)
				}
			}
		}

		// The ids the handler can be asked about are found exactly when the raw
		// inventory lists them, and an inventory is readable exactly when it
		// has entries.
		if entries, _, err := unstructured.NestedSlice(u.Object, "status", "inventory", "entries"); err == nil {
			inventory, _, _ := unstructured.NestedString(once.Object, ownerInventoryPath...)
			if (len(entries) > 0) != (inventory != "") {
				t.Fatalf("%d entries compacted to inventory %q", len(entries), inventory)
			}
			for _, e := range entries {
				entry, _ := e.(map[string]any)
				id, _ := entry["id"].(string)
				if want := id != "" && !strings.Contains(id, "\n"); inventoryContains(inventory, id) != want {
					t.Fatalf("inventoryContains(%q, %q) = %v, want %v", inventory, id, !want, want)
				}
			}
		}

		snapshot := once.DeepCopy()
		twice, _ := StripOwnerForCache(once)
		if twice != out {
			t.Fatal("a compact owner must be returned as is")
		}
		if !reflect.DeepEqual(once, snapshot) {
			t.Fatal("the second pass mutated a compact owner")
		}
	})
}

// Fuzz_Handle drives the full admission handler with arbitrary UPDATE/CREATE/DELETE
// payloads and user identities; it must never panic.
func Fuzz_Handle(f *testing.F) {
	validOld := deploymentJSON(fluxKustomizeLabels, realisticDeploymentManagedFields(), "nginx:1.0", 1)
	validNew := deploymentJSON(fluxKustomizeLabels, realisticDeploymentManagedFields(), "nginx:2.0", 1)
	f.Add(uint8(0), validOld, validNew, "admin@example.com", "default", "web", "Deployment")
	f.Add(uint8(1), validOld, validNew, "system:serviceaccount:flux-system:kustomize-controller", "default", "web", "Deployment")
	f.Add(uint8(2), validOld, []byte(`{}`), "admin@example.com", "default", "web", "Deployment")

	ops := []admissionv1.Operation{admissionv1.Create, admissionv1.Update, admissionv1.Delete}
	h := newTestHandler()

	f.Fuzz(func(_ *testing.T, opIdx uint8, oldRaw, newRaw []byte, user, ns, name, kind string) {
		req := admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{
				UID:       "fuzz-uid",
				Operation: ops[int(opIdx)%len(ops)],
				Namespace: ns,
				Name:      name,
				Kind:      metav1.GroupVersionKind{Kind: kind},
				Object:    runtime.RawExtension{Raw: newRaw},
				OldObject: runtime.RawExtension{Raw: oldRaw},
				UserInfo:  authenticationv1.UserInfo{Username: user},
			},
		}
		_ = h.Handle(context.Background(), req)
	})
}
