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
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// ignoring returns a handler whose owning Kustomization carries the given
// .spec.ignore entries.
func ignoring(t *testing.T, rules ...interface{}) *DriftPreventionHandler {
	t.Helper()
	return handlerWithOwners(t, myApp(map[string]interface{}{"spec": map[string]interface{}{"ignore": rules}}))
}

// replicasScaled is a human scaling the Deployment apps/v1 default/web, whose
// replicas Flux declares: refused unless an ignore rule waives /spec/replicas
// for that very object.
func replicasScaled(t *testing.T) admission.Request {
	t.Helper()
	deployment := func(replicas int64) []byte {
		labels := merged(fluxKustomizeLabels, map[string]string{"app": "web"})
		return patched(t, deploymentJSON(labels, fluxManagedReplicasFields(), "nginx:1.0", replicas),
			func(obj map[string]interface{}) {
				obj["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{"tier": "front"}
			})
	}
	return deploymentUpdateRequest(deployment(1), deployment(5))
}

func TestHandle_IgnoreRuleTargetSelectsTheObject(t *testing.T) {
	// A target narrows a waiver to the objects it names, the way Flux's own
	// drift detection reads it: every field given must match, and the patterns
	// are anchored at both ends — "web" must not also waive "web-admin".
	type target = map[string]interface{}
	tests := []struct {
		name   string
		target target
		waived bool
	}{
		{"no target", nil, true},
		{"empty target", target{}, true},
		{"kind", target{"kind": "Deployment"}, true},
		{"kind, pattern covering only the start", target{"kind": "Deploy"}, false},
		{"kind, pattern covering only the end", target{"kind": "ployment"}, false},
		{"kind, alternation", target{"kind": "StatefulSet|Deployment"}, true},
		{"kind, alternation anchored as a whole", target{"kind": "Deploy|ment"}, false},
		{"name", target{"name": "web"}, true},
		{"name, pattern covering only the start", target{"name": "we"}, false},
		{"name, pattern covering only the end", target{"name": "eb"}, false},
		{"name, wildcard", target{"name": "w.*"}, true},
		{"namespace", target{"namespace": "default"}, true},
		{"another namespace", target{"namespace": "prod"}, false},
		{"group", target{"group": "apps"}, true},
		{"another group", target{"group": "batch"}, false},
		{"version", target{"version": "v1"}, true},
		{"another version", target{"version": "v1beta1"}, false},
		{"label selector", target{"labelSelector": "app=web"}, true},
		{"label selector not satisfied", target{"labelSelector": "app!=web"}, false},
		{"annotation selector", target{"annotationSelector": "tier=front"}, true},
		{"annotation selector not satisfied", target{"annotationSelector": "tier=back"}, false},
		{"every field", target{"group": "apps", "version": "v1", "kind": "Deployment", "name": "web", "namespace": "default",
			"labelSelector": "app=web", "annotationSelector": "tier"}, true},
		{"one field of several not matching", target{"kind": "Deployment", "name": "web", "namespace": "prod"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := ReasonDeniedUpdateFluxManaged
			if tt.waived {
				want = ReasonAllowedDriftIgnoredField
			}
			handler := ignoring(t, ignoreEntry(tt.target, "/spec/replicas"))

			if got := recordedDecision(t, handler, replicasScaled(t)); got != want {
				t.Errorf("decision = %q, want %q", got, want)
			}
		})
	}
}

func TestHandle_IgnoreRulesThatCannotBeReadWaiveNothing(t *testing.T) {
	// Each rule set ends with a rule that would waive the edit. A rule the
	// webhook cannot interpret must not be skipped to reach it: whatever was
	// meant, it was not "ignore everything else as usual" — and a selector that
	// fails to parse must never degrade into one matching every object.
	type entry = map[string]interface{}
	waiving := ignoreEntry(nil, "/spec/replicas")
	tests := []struct {
		name string
		rule interface{}
	}{
		{"entry that is not an object", "ignore-everything"},
		{"paths that is not a list", entry{"paths": "/spec/replicas"}},
		{"path that is not a string", entry{"paths": []interface{}{int64(1)}}},
		{"target that is not an object", entry{"paths": []interface{}{"/spec/paused"}, "target": "Deployment"}},
		{"name pattern that is not a string", ignoreEntry(entry{"name": int64(7)}, "/spec/paused")},
		{"name pattern that does not compile", ignoreEntry(entry{"name": "we[b"}, "/spec/paused")},
		{"label selector that is not a string", ignoreEntry(entry{"labelSelector": int64(7)}, "/spec/paused")},
		{"label selector that does not parse", ignoreEntry(entry{"labelSelector": "app in ("}, "/spec/paused")},
		{"annotation selector that is not a string", ignoreEntry(entry{"annotationSelector": true}, "/spec/paused")},
		{"annotation selector that does not parse", ignoreEntry(entry{"annotationSelector": "tier in ("}, "/spec/paused")},
		{"pointer without its leading slash", ignoreEntry(nil, "spec/paused")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := ignoring(t, tt.rule, waiving)

			if got := recordedDecision(t, handler, replicasScaled(t)); got != ReasonDeniedUpdateFluxManaged {
				t.Errorf("decision = %q, want %q", got, ReasonDeniedUpdateFluxManaged)
			}
		})
	}
}

func TestHandle_IgnoreRulesThatDoNotApplyLeaveTheOthersAlone(t *testing.T) {
	// The counterpart: a rule that does not concern this object is not
	// evaluated any further, and does not cost the object its waiver.
	type entry = map[string]interface{}
	waiving := ignoreEntry(nil, "/spec/replicas")
	tests := []struct {
		name  string
		rules []interface{}
	}{
		{"rule for another kind, with a pointer that would not parse",
			[]interface{}{ignoreEntry(entry{"kind": "Service"}, "spec/paused"), waiving}},
		{"rule listing no path", []interface{}{entry{"paths": []interface{}{}, "target": entry{"name": "we[b"}}, waiving}},
		{"rule without paths", []interface{}{entry{"target": entry{"name": "we[b"}}, waiving}},
		{"waived path listed after another one", []interface{}{ignoreEntry(nil, "/spec/paused", "/spec/replicas")}},
		{"waiving rule listed after one for another object", []interface{}{ignoreEntry(entry{"name": "api"}, "/spec/paused"), waiving}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recordedDecision(t, ignoring(t, tt.rules...), replicasScaled(t)); got != ReasonAllowedDriftIgnoredField {
				t.Errorf("decision = %q, want %q", got, ReasonAllowedDriftIgnoredField)
			}
		})
	}
}

func TestHandle_WaiverCoversOwnershipOfIgnoredFieldsOnly(t *testing.T) {
	// Editing an ignored field moves it out of the Flux managedFields entry:
	// the waiver has to cover that too, or no ignored field could be edited.
	// It covers the fields the rule names, edited or not, and none of the
	// others — dropping those from the entry is how the field check is disarmed.
	const (
		declared      = `{"f:spec":{"f:template":{},"f:other":{},"f:third":{}}}`
		keepsOther    = `{"f:spec":{"f:other":{},"f:third":{}}}`
		keepsThird    = `{"f:spec":{"f:third":{}}}`
		keepsOnlyThat = `{"f:spec":{"f:other":{}}}`
	)
	handler := ignoring(t, ignoreEntry(nil, "/spec/template", "/spec/other"))
	tests := []struct {
		name      string
		fluxAfter string
		want      string
	}{
		{"the edited field leaves the Flux entry", keepsOther, ReasonAllowedDriftIgnoredField},
		{"another ignored field leaves with it", keepsThird, ReasonAllowedDriftIgnoredField},
		{"a field no rule names leaves with it", keepsOnlyThat, ReasonDeniedManagedFieldsTampered},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldRaw := podWith(entries(fieldsOf("kustomize-controller", opApply, declared)), "a", "x")
			newRaw := podWith(entries(
				fieldsOf("kustomize-controller", opApply, tt.fluxAfter),
				fieldsOf("kubectl-edit", opUpdate, templateField)), "b", "x")

			if got := recordedDecision(t, handler, podUpdate(oldRaw, newRaw, adminUser())); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_DeletionWaiverHoldsNextToAnIgnoreRule(t *testing.T) {
	// Lifting a finalizer Git declares from an object being deleted takes it
	// out of the Flux managedFields entry, like editing an ignored field does
	// for that field. Done in one request, both releases are accounted for:
	// reading the ignore rules must not forget the deletion.
	old := fixture{
		labels: fluxKustomizeLabels, deleting: true,
		managedFields: entries(kustomizeApply(appliedWithFinalizer)),
		finalizers:    []string{gitFinalizer, controllerFinalizer},
		spec:          map[string]interface{}{"template": "a"},
	}
	edited := old
	edited.finalizers = []string{controllerFinalizer}
	edited.spec = map[string]interface{}{"template": "b"}
	edited.managedFields = entries(kustomizeApply(`{"f:metadata":{"f:labels":{` +
		`"f:kustomize.toolkit.fluxcd.io/name":{},"f:kustomize.toolkit.fluxcd.io/namespace":{}}}}`))
	req := podUpdate(old.raw(t), edited.raw(t), adminUser())

	tests := []struct {
		name    string
		handler *DriftPreventionHandler
		want    string
	}{
		{"rule naming the edited field", ignoring(t, ignoreEntry(nil, "/spec/template")), ReasonAllowedDriftIgnoredField},
		{"no rule", ignoring(t), ReasonDeniedUpdateFluxManaged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recordedDecision(t, tt.handler, req); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}
