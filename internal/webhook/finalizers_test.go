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
	"maps"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/pmialon/flux-drift-webhook/internal/config"
)

// Finalizers are the one piece of metadata every controller of an object's
// life cycle writes: the tests below are what those controllers must be able
// to do on a Flux-applied object, and what nobody else may.

const (
	gitFinalizer        = "git.example/declared"
	controllerFinalizer = "controller.example/cleanup"
	fluxFinalizer       = "finalizers.fluxcd.io"
)

// appliedWithFinalizer is what the API server records when kustomize-controller
// applies an object whose manifest lists gitFinalizer.
const appliedWithFinalizer = `{
	"f:metadata":{
		"f:finalizers":{"v:\"git.example/declared\"":{}},
		"f:labels":{"f:kustomize.toolkit.fluxcd.io/name":{},"f:kustomize.toolkit.fluxcd.io/namespace":{}}
	},
	"f:spec":{"f:template":{}}
}`

// appliedWithoutFinalizer is the same entry once the finalizer is no longer
// Flux's: the API server moves ownership to whoever removed it.
const appliedWithoutFinalizer = `{
	"f:metadata":{"f:labels":{"f:kustomize.toolkit.fluxcd.io/name":{},"f:kustomize.toolkit.fluxcd.io/namespace":{}}},
	"f:spec":{"f:template":{}}
}`

func kustomizeApply(fieldsV1 string) metav1.ManagedFieldsEntry {
	return metav1.ManagedFieldsEntry{
		Manager:   "kustomize-controller",
		Operation: metav1.ManagedFieldsOperationApply,
		FieldsV1:  metav1.NewFieldsV1(fieldsV1),
	}
}

// fixture is the test Pod with the metadata a life cycle involves.
type fixture struct {
	labels        map[string]string
	annotations   map[string]string
	finalizers    []string
	deleting      bool
	managedFields []metav1.ManagedFieldsEntry
	spec          map[string]interface{}
}

func (f fixture) raw(t *testing.T) []byte {
	t.Helper()
	var obj map[string]interface{}
	if err := json.Unmarshal(buildTestJSON(f.labels, f.annotations, f.managedFields, f.spec), &obj); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	meta := obj["metadata"].(map[string]interface{})
	if f.finalizers != nil {
		meta["finalizers"] = f.finalizers
	}
	if f.deleting {
		meta["deletionTimestamp"] = "2026-01-01T00:00:00Z"
	}
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return out
}

func serviceAccount(namespace, name string) authenticationv1.UserInfo {
	return authenticationv1.UserInfo{
		Username: "system:serviceaccount:" + namespace + ":" + name,
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"},
	}
}

func podDelete(raw []byte, user authenticationv1.UserInfo) admission.Request {
	req := createAdmissionRequest(admissionv1.Delete, runtime.RawExtension{}, "default", "test-pod")
	req.OldObject = runtime.RawExtension{Raw: raw}
	req.UserInfo = user
	return req
}

func TestComputeFieldDiff_Finalizers(t *testing.T) {
	object := func(finalizers interface{}) *unstructured.Unstructured {
		meta := map[string]interface{}{"name": "x"}
		if finalizers != nil {
			meta["finalizers"] = finalizers
		}
		return &unstructured.Unstructured{Object: map[string]interface{}{"metadata": meta}}
	}
	list := func(names ...interface{}) []interface{} { return names }

	tests := []struct {
		name     string
		old, new interface{}
		want     string // fieldsV1 JSON of the expected diff
	}{
		{"added next to another", list("a"), list("a", "b"), `{"f:metadata":{"f:finalizers":{"v:\"b\"":{}}}}`},
		{"first one added", nil, list("a"), `{"f:metadata":{"f:finalizers":{"v:\"a\"":{}}}}`},
		{"one removed", list("a", "b"), list("a"), `{"f:metadata":{"f:finalizers":{"v:\"b\"":{}}}}`},
		{"last one removed", list("a"), nil, `{"f:metadata":{"f:finalizers":{"v:\"a\"":{}}}}`},
		{"replaced", list("a"), list("b"), `{"f:metadata":{"f:finalizers":{"v:\"a\"":{},"v:\"b\"":{}}}}`},
		{"several at once", list("a", "b", "c"), list("d", "b"),
			`{"f:metadata":{"f:finalizers":{"v:\"a\"":{},"v:\"c\"":{},"v:\"d\"":{}}}}`},
		{"reordered", list("a", "b"), list("b", "a"), `{}`},
		{"repeated", list("a"), list("a", "a"), `{}`},
		{"unchanged", list("a"), list("a"), `{}`},
		// Not a set of names: recorded as a whole, like any other list.
		{"not strings", list("a"), list("a", int64(1)), `{"f:metadata":{"f:finalizers":{}}}`},
		{"not a list", list("a"), "a", `{"f:metadata":{"f:finalizers":{}}}`},
		{"was not a list", map[string]interface{}{"a": "b"}, list("a"), `{"f:metadata":{"f:finalizers":{}}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ComputeFieldDiff(object(tt.old), object(tt.new))
			if want := setFromFieldsV1(t, tt.want); !got.Equals(want) {
				t.Errorf("ComputeFieldDiff() = %s, want %s", got, want)
			}
		})
	}

	t.Run("other changes are kept", func(t *testing.T) {
		oldObj, newObj := object(list("a")), object(list("a", "b"))
		newObj.Object["metadata"].(map[string]interface{})["name"] = "y"
		want := setFromFieldsV1(t, `{"f:metadata":{"f:name":{},"f:finalizers":{"v:\"b\"":{}}}}`)
		if got := ComputeFieldDiff(oldObj, newObj); !got.Equals(want) {
			t.Errorf("ComputeFieldDiff() = %s, want %s", got, want)
		}
	})
}

func TestHandle_Finalizers(t *testing.T) {
	// Git declares one finalizer; a controller manages another next to it.
	applied := []metav1.ManagedFieldsEntry{kustomizeApply(appliedWithFinalizer)}
	released := []metav1.ManagedFieldsEntry{kustomizeApply(appliedWithoutFinalizer)}
	object := func(managedFields []metav1.ManagedFieldsEntry, finalizers ...string) fixture {
		return fixture{labels: fluxKustomizeLabels, managedFields: managedFields, finalizers: finalizers}
	}
	controller := serviceAccount("controller-system", "controller")

	tests := []struct {
		name     string
		old, new fixture
		user     authenticationv1.UserInfo
		want     string
	}{
		{
			name: "a controller adds its own next to the one Git declares",
			old:  object(applied, gitFinalizer),
			new:  object(applied, gitFinalizer, controllerFinalizer),
			user: controller, want: ReasonAllowedNoFieldConflict,
		},
		{
			name: "a controller removes its own",
			old:  object(applied, gitFinalizer, controllerFinalizer),
			new:  object(applied, gitFinalizer),
			user: controller, want: ReasonAllowedNoFieldConflict,
		},
		{
			name: "the list is reordered",
			old:  object(applied, gitFinalizer, controllerFinalizer),
			new:  object(applied, controllerFinalizer, gitFinalizer),
			user: controller, want: ReasonAllowedNoFieldConflict,
		},
		{
			name: "the one Git declares is removed",
			old:  object(applied, gitFinalizer, controllerFinalizer),
			new:  object(released, controllerFinalizer),
			user: adminUser(), want: ReasonDeniedUpdateFluxManaged,
		},
		{
			name: "the one Git declares is replaced",
			old:  object(applied, gitFinalizer),
			new:  object(released, controllerFinalizer),
			user: adminUser(), want: ReasonDeniedUpdateFluxManaged,
		},
		{
			name: "every finalizer is removed",
			old:  object(applied, gitFinalizer, controllerFinalizer),
			new:  object(released),
			user: adminUser(), want: ReasonDeniedUpdateFluxManaged,
		},
		{
			// Ownership released with the value left in place: the field check
			// would be blind to the next request.
			name: "ownership of the one Git declares is released without removing it",
			old:  object(applied, gitFinalizer),
			new:  object(released, gitFinalizer),
			user: adminUser(), want: ReasonDeniedManagedFieldsTampered,
		},
	}
	for _, tt := range tests {
		// The cloud provider's service controller adds and removes its
		// finalizer through `status`: the verdict must not depend on the door.
		for _, sub := range []string{"", "status"} {
			t.Run(tt.name+"/subresource="+sub, func(t *testing.T) {
				req := podUpdate(tt.old.raw(t), tt.new.raw(t), tt.user)
				req.SubResource = sub
				if got := recordedDecision(t, newTestHandler(), req); got != tt.want {
					t.Errorf("decision = %q, want %q", got, tt.want)
				}
			})
		}
	}

	t.Run("Helm client-side object", func(t *testing.T) {
		// An Update entry records the list it created next to its entries.
		installed := []metav1.ManagedFieldsEntry{{
			Manager:   "helm-controller",
			Operation: metav1.ManagedFieldsOperationUpdate,
			FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:finalizers":{".":{},"v:\"git.example/declared\"":{}},` +
				`"f:labels":{".":{},"f:helm.toolkit.fluxcd.io/name":{},"f:helm.toolkit.fluxcd.io/namespace":{}}}}`),
		}}
		old := fixture{labels: fluxHelmLabels, managedFields: installed, finalizers: []string{gitFinalizer}}
		added := old
		added.finalizers = []string{gitFinalizer, controllerFinalizer}
		if got := recordedDecision(t, newTestHandler(), podUpdate(old.raw(t), added.raw(t), controller)); got != ReasonAllowedNoFieldConflict {
			t.Errorf("controller adding its own: decision = %q, want %q", got, ReasonAllowedNoFieldConflict)
		}
		swapped := old
		swapped.finalizers = []string{controllerFinalizer}
		if got := recordedDecision(t, newTestHandler(), podUpdate(old.raw(t), swapped.raw(t), adminUser())); got != ReasonDeniedUpdateFluxManaged {
			t.Errorf("declared one replaced: decision = %q, want %q", got, ReasonDeniedUpdateFluxManaged)
		}
	})

	t.Run("a list Flux owns as a whole stays closed", func(t *testing.T) {
		// Nothing recorded beneath the list: no entry can be told from Flux's.
		whole := []metav1.ManagedFieldsEntry{kustomizeApply(`{"f:metadata":{"f:finalizers":{}},"f:spec":{"f:template":{}}}`)}
		old := object(whole, gitFinalizer)
		added := object(whole, gitFinalizer, controllerFinalizer)
		if got := recordedDecision(t, newTestHandler(), podUpdate(old.raw(t), added.raw(t), controller)); got != ReasonDeniedUpdateFluxManaged {
			t.Errorf("decision = %q, want %q", got, ReasonDeniedUpdateFluxManaged)
		}
	})
}

func TestHandle_FinalizersOfAnObjectBeingDeleted(t *testing.T) {
	applied := []metav1.ManagedFieldsEntry{kustomizeApply(appliedWithFinalizer)}
	released := []metav1.ManagedFieldsEntry{kustomizeApply(appliedWithoutFinalizer)}
	template := func(image string) map[string]interface{} {
		return map[string]interface{}{"template": map[string]interface{}{"image": image}}
	}
	// Flux pruned the object: it waits for the finalizer Git declared.
	old := fixture{
		labels: fluxKustomizeLabels, managedFields: applied, deleting: true,
		finalizers: []string{gitFinalizer, controllerFinalizer}, spec: template("a"),
	}
	with := func(change func(*fixture)) fixture {
		f := old
		change(&f)
		return f
	}
	controller := serviceAccount("kube-system", "pvc-protection-controller")

	tests := []struct {
		name     string
		old, new fixture
		user     authenticationv1.UserInfo
		want     string
	}{
		{
			name: "its controller lifts the finalizer Git declares",
			old:  old,
			new:  with(func(f *fixture) { f.finalizers, f.managedFields = []string{controllerFinalizer}, released }),
			user: controller, want: ReasonAllowedDeletionInProgress,
		},
		{
			name: "an admin unblocks a stuck deletion",
			old:  old,
			new:  with(func(f *fixture) { f.finalizers, f.managedFields = nil, released }),
			user: adminUser(), want: ReasonAllowedDeletionInProgress,
		},
		{
			name: "a finalizer Git does not declare needs no waiver",
			old:  old,
			new:  with(func(f *fixture) { f.finalizers = []string{gitFinalizer} }),
			user: controller, want: ReasonAllowedNoFieldConflict,
		},
		{
			name: "nothing else Flux applied may change with it",
			old:  old,
			new: with(func(f *fixture) {
				f.finalizers, f.managedFields, f.spec = []string{controllerFinalizer}, released, template("b")
			}),
			user: adminUser(), want: ReasonDeniedUpdateFluxManaged,
		},
		{
			name: "nor may other ownership be released with it",
			old:  old,
			new: with(func(f *fixture) {
				f.finalizers = []string{controllerFinalizer}
				f.managedFields = []metav1.ManagedFieldsEntry{kustomizeApply(`{"f:metadata":{"f:labels":{` +
					`"f:kustomize.toolkit.fluxcd.io/name":{},"f:kustomize.toolkit.fluxcd.io/namespace":{}}}}`)}
			}),
			user: adminUser(), want: ReasonDeniedManagedFieldsTampered,
		},
		{
			name: "nor the bypass annotation be added",
			old:  old,
			new: with(func(f *fixture) {
				f.finalizers, f.managedFields = []string{controllerFinalizer}, released
				f.annotations = map[string]string{"fluxcd.io/drift-prevention-bypass": "disabled"}
			}),
			user: adminUser(), want: ReasonDeniedBypassAnnotationAdded,
		},
		{
			name: "an object that is not being deleted keeps the finalizer Git declares",
			old:  with(func(f *fixture) { f.deleting = false }),
			new: with(func(f *fixture) {
				f.deleting, f.finalizers, f.managedFields = false, []string{controllerFinalizer}, released
			}),
			user: controller, want: ReasonDeniedUpdateFluxManaged,
		},
	}
	for _, tt := range tests {
		for _, sub := range []string{"", "status"} {
			t.Run(tt.name+"/subresource="+sub, func(t *testing.T) {
				req := podUpdate(tt.old.raw(t), tt.new.raw(t), tt.user)
				req.SubResource = sub
				if got := recordedDecision(t, newTestHandler(), req); got != tt.want {
					t.Errorf("decision = %q, want %q", got, tt.want)
				}
			})
		}
	}

	t.Run("the namespace controller empties the finalizers of a Namespace spec", func(t *testing.T) {
		// A manifest exported from a cluster declares spec.finalizers.
		const labels = `"f:metadata":{"f:labels":{"f:kustomize.toolkit.fluxcd.io/name":{},"f:kustomize.toolkit.fluxcd.io/namespace":{}}}`
		declared := []metav1.ManagedFieldsEntry{kustomizeApply(`{` + labels + `,"f:spec":{"f:finalizers":{}}}`)}
		emptied := []metav1.ManagedFieldsEntry{kustomizeApply(`{` + labels + `}`)}
		spec := func(finalizers ...interface{}) map[string]interface{} {
			return map[string]interface{}{"finalizers": finalizers}
		}
		namespaceController := serviceAccount("kube-system", "namespace-controller")

		for _, deleting := range []bool{true, false} {
			oldNS := fixture{labels: fluxKustomizeLabels, managedFields: declared, deleting: deleting, spec: spec("kubernetes")}
			newNS := fixture{labels: fluxKustomizeLabels, managedFields: emptied, deleting: deleting, spec: spec()}
			req := podUpdate(oldNS.raw(t), newNS.raw(t), namespaceController)
			req.SubResource = "finalize"

			want := ReasonDeniedUpdateFluxManaged
			if deleting {
				want = ReasonAllowedDeletionInProgress
			}
			if got := recordedDecision(t, newTestHandlerWithSystemSAs(), req); got != want {
				t.Errorf("deleting=%v: decision = %q, want %q", deleting, got, want)
			}
		}
	})
}

// helm-controller keeps its own books on every HelmRelease, under the field
// manager it installs releases with: a finalizer on the resource, the status
// through the sub-resource.
func TestHandle_HelmControllerOnAHelmReleaseItDoesNotOwn(t *testing.T) {
	applied := kustomizeApply(appliedWithoutFinalizer)
	helmFinalizer := metav1.ManagedFieldsEntry{
		Manager:   "helm-controller",
		Operation: metav1.ManagedFieldsOperationUpdate,
		FieldsV1:  metav1.NewFieldsV1(`{"f:metadata":{"f:finalizers":{".":{},"v:\"finalizers.fluxcd.io\"":{}}}}`),
	}
	helmStatus := metav1.ManagedFieldsEntry{
		Manager:     "helm-controller",
		Operation:   metav1.ManagedFieldsOperationUpdate,
		Subresource: "status",
		FieldsV1:    metav1.NewFieldsV1(`{"f:status":{".":{},"f:observedGeneration":{}}}`),
	}
	entries := func(e ...metav1.ManagedFieldsEntry) []metav1.ManagedFieldsEntry { return e }
	template := func(image string) map[string]interface{} {
		return map[string]interface{}{"template": map[string]interface{}{"image": image}}
	}

	// The HelmRelease a Kustomization applied, before and after helm-controller
	// picked it up.
	fresh := fixture{labels: fluxKustomizeLabels, managedFields: entries(applied), spec: template("a")}
	adopted := fixture{
		labels: fluxKustomizeLabels, managedFields: entries(applied, helmFinalizer),
		finalizers: []string{fluxFinalizer}, spec: template("a"),
	}
	with := func(base fixture, change func(*fixture)) fixture {
		change(&base)
		return base
	}

	tests := []struct {
		name     string
		old, new fixture
		sub      string
		user     authenticationv1.UserInfo
		want     string
	}{
		{
			name: "helm-controller adds its finalizer",
			old:  fresh, new: adopted,
			user: helmControllerUserInfo, want: ReasonAllowedNoFieldConflict,
		},
		{
			name: "helm-controller writes the status",
			old:  adopted,
			new:  with(adopted, func(f *fixture) { f.managedFields = entries(applied, helmFinalizer, helmStatus) }),
			sub:  "status",
			user: helmControllerUserInfo, want: ReasonAllowedNoFieldConflict,
		},
		{
			name: "helm-controller removes its finalizer once the release is uninstalled",
			old:  with(adopted, func(f *fixture) { f.deleting = true }),
			new: with(adopted, func(f *fixture) {
				f.deleting, f.finalizers, f.managedFields = true, nil, entries(applied)
			}),
			user: helmControllerUserInfo, want: ReasonAllowedNoFieldConflict,
		},
		{
			name: "helm-controller is not the owner: what the Kustomization applied stays closed to it",
			old:  adopted,
			new:  with(adopted, func(f *fixture) { f.spec = template("b") }),
			user: helmControllerUserInfo, want: ReasonDeniedUpdateFluxManaged,
		},
		{
			name: "anyone else writing under helm-controller's name is spoofing it",
			old:  fresh, new: adopted,
			user: adminUser(), want: ReasonDeniedManagedFieldsTampered,
		},
		{
			name: "a namesake service account elsewhere too",
			old:  fresh, new: adopted,
			user: serviceAccount("tenant-a", "helm-controller"), want: ReasonDeniedManagedFieldsTampered,
		},
		{
			name: "kustomize-controller's name excuses nothing on helm-controller's entry",
			old:  fresh, new: adopted,
			user: serviceAccount("flux-system", "source-controller"), want: ReasonDeniedManagedFieldsTampered,
		},
		{
			name: "anyone else extending helm-controller's entry is spoofing it",
			old:  adopted,
			new: with(adopted, func(f *fixture) {
				grown := helmFinalizer
				grown.FieldsV1 = metav1.NewFieldsV1(`{"f:metadata":{"f:finalizers":{".":{},"v:\"finalizers.fluxcd.io\"":{}},"f:annotations":{"f:x":{}}}}`)
				f.managedFields, f.annotations = entries(applied, grown), map[string]string{"x": "y"}
			}),
			user: adminUser(), want: ReasonDeniedManagedFieldsTampered,
		},
		{
			// Git does not declare it: like any undeclared field, it belongs
			// to whoever writes it, and helm-controller puts it back.
			name: "the finalizer itself is not pinned",
			old:  adopted,
			new:  with(adopted, func(f *fixture) { f.finalizers, f.managedFields = nil, entries(applied) }),
			user: adminUser(), want: ReasonAllowedNoFieldConflict,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := podUpdate(tt.old.raw(t), tt.new.raw(t), tt.user)
			req.SubResource = tt.sub
			if got := recordedDecision(t, newTestHandler(), req); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("a HelmRelease carrying Flux labels by inheritance stays its creator's", func(t *testing.T) {
		// Generated by an operator from a Flux-applied parent: no Flux apply,
		// only helm-controller's finalizer.
		inherited := fixture{
			labels: fluxKustomizeLabels, managedFields: entries(helmFinalizer),
			finalizers: []string{fluxFinalizer}, spec: template("a"),
		}
		operator := serviceAccount("operator-system", "operator")
		edited := with(inherited, func(f *fixture) { f.spec = template("b") })
		if got := recordedDecision(t, newTestHandler(), podUpdate(inherited.raw(t), edited.raw(t), operator)); got != ReasonAllowedNoFluxManagedFields {
			t.Errorf("update: decision = %q, want %q", got, ReasonAllowedNoFluxManagedFields)
		}
		if got := recordedDecision(t, newTestHandler(), podDelete(inherited.raw(t), operator)); got != ReasonAllowedNoFluxManagedFields {
			t.Errorf("delete: decision = %q, want %q", got, ReasonAllowedNoFluxManagedFields)
		}
	})

	t.Run("nobody else creates an object under helm-controller's name, whatever its labels", func(t *testing.T) {
		// The entry would not count on this object; it would on the next one
		// to carry HelmRelease labels.
		for name, labels := range map[string]map[string]string{
			"kustomize labels": fluxKustomizeLabels,
			"helm labels":      fluxHelmLabels,
		} {
			planted := fixture{labels: labels, managedFields: entries(helmFinalizer), finalizers: []string{fluxFinalizer}}
			req := createAdmissionRequest(admissionv1.Create, runtime.RawExtension{Raw: planted.raw(t)}, "default", "test-pod")
			req.UserInfo = adminUser()
			if got := recordedDecision(t, newTestHandler(), req); got != ReasonDeniedManagedFieldsTampered {
				t.Errorf("%s: decision = %q, want %q", name, got, ReasonDeniedManagedFieldsTampered)
			}
		}
	})

	t.Run("on an object of a Helm release the same entry is what Helm installed", func(t *testing.T) {
		for name, labels := range map[string]map[string]string{
			"helm labels": fluxHelmLabels,
			"both labels": merged(fluxKustomizeLabels, fluxHelmLabels),
		} {
			installed := fixture{
				labels: labels, managedFields: entries(helmFinalizer), finalizers: []string{fluxFinalizer},
			}
			stripped := with(installed, func(f *fixture) { f.finalizers, f.managedFields = nil, nil })
			if got := recordedDecision(t, newTestHandler(), podUpdate(installed.raw(t), stripped.raw(t), adminUser())); got != ReasonDeniedUpdateFluxManaged {
				t.Errorf("%s, update: decision = %q, want %q", name, got, ReasonDeniedUpdateFluxManaged)
			}
			if got := recordedDecision(t, newTestHandler(), podDelete(installed.raw(t), adminUser())); got != ReasonDeniedDeleteFluxManaged {
				t.Errorf("%s, delete: decision = %q, want %q", name, got, ReasonDeniedDeleteFluxManaged)
			}

			// The labels the object had decide: a request dropping them does
			// not turn what Helm installed into bookkeeping.
			unlabelled := with(installed, func(f *fixture) {
				f.labels = maps.Clone(labels)
				delete(f.labels, config.HelmLabelName)
				delete(f.labels, config.HelmLabelNamespace)
			})
			if got := recordedDecision(t, newTestHandler(), podUpdate(installed.raw(t), unlabelled.raw(t), adminUser())); got != ReasonDeniedUpdateFluxManaged {
				t.Errorf("%s, labels dropped: decision = %q, want %q", name, got, ReasonDeniedUpdateFluxManaged)
			}
		}
	})
}

// A bare Pod that Flux applied goes with its node: the controllers that remove
// the Pods of a gone or tainted node are among the default lifecycle identities.
func TestHandle_PodLifecycleControllersDeleteFluxAppliedPods(t *testing.T) {
	pod := fixture{labels: fluxKustomizeLabels, managedFields: []metav1.ManagedFieldsEntry{kustomizeApply(appliedWithoutFinalizer)}}
	for _, name := range []string{"pod-garbage-collector", "node-controller"} {
		req := podDelete(pod.raw(t), serviceAccount("kube-system", name))
		if got := recordedDecision(t, newTestHandlerWithSystemSAs(), req); got != ReasonAllowedSystemController {
			t.Errorf("%s: decision = %q, want %q", name, got, ReasonAllowedSystemController)
		}
		// The name alone is not the identity.
		req = podDelete(pod.raw(t), serviceAccount("default", name))
		if got := recordedDecision(t, newTestHandlerWithSystemSAs(), req); got != ReasonDeniedDeleteFluxManaged {
			t.Errorf("default:%s: decision = %q, want %q", name, got, ReasonDeniedDeleteFluxManaged)
		}
	}
}
