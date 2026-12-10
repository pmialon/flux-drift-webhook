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
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/pmialon/flux-drift-webhook/internal/config"
)

// Flux opt-out keys beyond reconcile, as Flux spells them.
const (
	ssaKey            = "kustomize.toolkit.fluxcd.io/ssa"
	pruneKey          = "kustomize.toolkit.fluxcd.io/prune"
	driftDetectionKey = "helm.toolkit.fluxcd.io/driftDetection"
)

var helmManagedFields = []metav1.ManagedFieldsEntry{{
	Manager:   "helm-controller",
	Operation: metav1.ManagedFieldsOperationApply,
	FieldsV1:  metav1.NewFieldsV1(`{"f:spec":{"f:template":{}}}`),
}}

var kcmUserInfo = authenticationv1.UserInfo{
	Username: "system:kube-controller-manager",
	Groups:   []string{"system:authenticated"},
}

// podUpdate is an UPDATE of the test Pod from oldRaw to newRaw by user.
func podUpdate(oldRaw, newRaw []byte, user authenticationv1.UserInfo) admission.Request {
	req := createAdmissionRequest(admissionv1.Update, runtime.RawExtension{Raw: newRaw}, "default", "test-pod")
	req.OldObject = runtime.RawExtension{Raw: oldRaw}
	req.UserInfo = user
	return req
}

// withOwnerRefs returns raw with metadata.ownerReferences replaced by refs.
func withOwnerRefs(t *testing.T, raw []byte, refs ...metav1.OwnerReference) []byte {
	t.Helper()
	var obj map[string]interface{}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	obj["metadata"].(map[string]interface{})["ownerReferences"] = refs
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return out
}

func merged(base, extra map[string]string) map[string]string {
	out := maps.Clone(base)
	maps.Copy(out, extra)
	return out
}

func TestProtectionDisablingMetadataAdded(t *testing.T) {
	const reconcileKey = config.KustomizeReconcileAnnotation
	meta := func(labels, annotations map[string]string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Labels: labels, Annotations: annotations}
	}
	tests := []struct {
		name     string
		old, new metav1.ObjectMeta
		wantKey  string
	}{
		{"nothing added", meta(nil, nil), meta(nil, map[string]string{"team": "a"}), ""},
		{"bypass annotation", meta(nil, nil), meta(nil, map[string]string{config.BypassAnnotation: config.BypassValue}), config.BypassAnnotation},
		{"bypass annotation with another value", meta(nil, nil), meta(nil, map[string]string{config.BypassAnnotation: "enabled"}), ""},
		{"bypass key as a label is not the bypass", meta(nil, nil), meta(map[string]string{config.BypassAnnotation: config.BypassValue}, nil), ""},
		{"reconcile annotation", meta(nil, nil), meta(nil, map[string]string{reconcileKey: "disabled"}), reconcileKey},
		{"reconcile annotation, other casing", meta(nil, nil), meta(nil, map[string]string{reconcileKey: "DISABLED"}), reconcileKey},
		{"reconcile label", meta(nil, nil), meta(map[string]string{reconcileKey: "Disabled"}, nil), reconcileKey},
		{"ssa ignore annotation", meta(nil, nil), meta(nil, map[string]string{ssaKey: "Ignore"}), ssaKey},
		{"ssa ignore label", meta(nil, nil), meta(map[string]string{ssaKey: "ignore"}, nil), ssaKey},
		{"prune annotation", meta(nil, nil), meta(nil, map[string]string{pruneKey: "disabled"}), pruneKey},
		{"prune label", meta(nil, nil), meta(map[string]string{pruneKey: "Disabled"}, nil), pruneKey},
		{"helm driftDetection annotation", meta(nil, nil), meta(nil, map[string]string{driftDetectionKey: "disabled"}), driftDetectionKey},
		{"helm driftDetection label", meta(nil, nil), meta(map[string]string{driftDetectionKey: "Disabled"}, nil), driftDetectionKey},
		{"helm resource policy", meta(nil, nil), meta(nil, map[string]string{"helm.sh/resource-policy": " Keep "}), "helm.sh/resource-policy"},
		{"helm resource policy, another value", meta(nil, nil), meta(nil, map[string]string{"helm.sh/resource-policy": "delete"}), ""},
		{"value Flux does not read as an opt-out: ssa Merge", meta(nil, nil), meta(nil, map[string]string{ssaKey: "Merge"}), ""},
		{"value Flux does not read as an opt-out: ssa IfNotPresent", meta(nil, nil), meta(nil, map[string]string{ssaKey: "IfNotPresent"}), ""},
		{"value Flux does not read as an opt-out: reconcile enabled", meta(nil, nil), meta(nil, map[string]string{reconcileKey: "enabled"}), ""},
		{"empty value", meta(nil, nil), meta(nil, map[string]string{pruneKey: ""}), ""},
		{
			"bypass annotation already there",
			meta(nil, map[string]string{config.BypassAnnotation: config.BypassValue}),
			meta(nil, map[string]string{config.BypassAnnotation: config.BypassValue, "team": "a"}), "",
		},
		{
			"already present, unrelated key added",
			meta(nil, map[string]string{pruneKey: "disabled"}),
			meta(nil, map[string]string{pruneKey: "disabled", "team": "a"}), "",
		},
		{
			"already present as a label, repeated as an annotation",
			meta(map[string]string{pruneKey: "disabled"}, nil),
			meta(map[string]string{pruneKey: "disabled"}, map[string]string{pruneKey: "Disabled"}), "",
		},
		{
			"switched from a harmless value to the opt-out",
			meta(nil, map[string]string{ssaKey: "Merge"}),
			meta(nil, map[string]string{ssaKey: "Ignore"}), ssaKey,
		},
		{"removed", meta(nil, map[string]string{pruneKey: "disabled"}), meta(nil, nil), ""},
		{
			// Flux already skips the object; the webhook honours only the exact
			// annotation, which is what this request adds.
			"reconcile label already there, honoured annotation added",
			meta(map[string]string{reconcileKey: "Disabled"}, nil),
			meta(map[string]string{reconcileKey: "Disabled"}, map[string]string{reconcileKey: "disabled"}), reconcileKey,
		},
		{
			"reconcile annotation in another casing, rewritten to the honoured one",
			meta(nil, map[string]string{reconcileKey: "Disabled"}),
			meta(nil, map[string]string{reconcileKey: "disabled"}), reconcileKey,
		},
		{
			"honoured reconcile annotation already there, label added",
			meta(nil, map[string]string{reconcileKey: "disabled"}),
			meta(map[string]string{reconcileKey: "disabled"}, map[string]string{reconcileKey: "disabled"}), "",
		},
		{
			"one marker present does not excuse adding another",
			meta(map[string]string{reconcileKey: "Disabled"}, nil),
			meta(map[string]string{reconcileKey: "Disabled"}, map[string]string{pruneKey: "disabled"}), pruneKey,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, added := protectionDisablingMetadataAdded(tt.old, tt.new)
			if key != tt.wantKey || added != (tt.wantKey != "") {
				t.Errorf("protectionDisablingMetadataAdded() = (%q, %v), want key %q", key, added, tt.wantKey)
			}
		})
	}
}

func TestOwnerReferenceAdded(t *testing.T) {
	yes, no := true, false
	a := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "a", UID: "uid-a"}
	b := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "b", UID: "uid-b"}
	with := func(base metav1.OwnerReference, mutate func(*metav1.OwnerReference)) metav1.OwnerReference {
		mutate(&base)
		return base
	}
	tests := []struct {
		name     string
		old, new []metav1.OwnerReference
		want     bool
	}{
		{"none", nil, nil, false},
		{"first owner", nil, []metav1.OwnerReference{a}, true},
		{"unchanged", []metav1.OwnerReference{a, b}, []metav1.OwnerReference{a, b}, false},
		{"reordered", []metav1.OwnerReference{a, b}, []metav1.OwnerReference{b, a}, false},
		{"second owner", []metav1.OwnerReference{a}, []metav1.OwnerReference{a, b}, true},
		{"removed", []metav1.OwnerReference{a, b}, []metav1.OwnerReference{a}, false},
		{"all removed", []metav1.OwnerReference{a}, nil, false},
		{"replaced", []metav1.OwnerReference{a}, []metav1.OwnerReference{b}, true},
		{"uid re-pointed", []metav1.OwnerReference{a}, []metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.UID = "other" })}, true},
		{"name re-pointed", []metav1.OwnerReference{a}, []metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.Name = "other" })}, true},
		{"kind re-pointed", []metav1.OwnerReference{a}, []metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.Kind = "Secret" })}, true},
		{"group re-pointed", []metav1.OwnerReference{a}, []metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.APIVersion = "other.example/v1" })}, true},
		{"core to a named group", []metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.APIVersion = "v1" })},
			[]metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.APIVersion = "v1/v1" })}, true},
		{"version only rewritten", []metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.APIVersion = "cluster.x-k8s.io/v1beta1" })},
			[]metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.APIVersion = "cluster.x-k8s.io/v1beta2" })}, false},
		{"core version only rewritten", []metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.APIVersion = "v1" })},
			[]metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.APIVersion = "v2" })}, false},
		{
			"only controller and blockOwnerDeletion flipped",
			[]metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.Controller, r.BlockOwnerDeletion = &no, &no })},
			[]metav1.OwnerReference{with(a, func(r *metav1.OwnerReference) { r.Controller, r.BlockOwnerDeletion = &yes, &yes })},
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ownerReferenceAdded(tt.old, tt.new); got != tt.want {
				t.Errorf("ownerReferenceAdded() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHandle_UpdateAddFluxOptOutMarkerDenied(t *testing.T) {
	// Flux obeys its opt-out markers on the in-cluster object whether they sit
	// in labels or annotations and whatever their casing. A non-Flux UPDATE
	// planting one freezes the object against every later change from Git (or
	// keeps it alive once Git drops it) without touching a single Flux-managed
	// field.
	spec := map[string]interface{}{"template": "same"}
	tests := []struct {
		name           string
		ownerLabels    map[string]string
		managedFields  []metav1.ManagedFieldsEntry
		addLabels      map[string]string
		addAnnotations map[string]string
		wantKey        string
	}{
		{"reconcile annotation, other casing", fluxKustomizeLabels, fluxKustomizeManagedFields(), nil,
			map[string]string{config.KustomizeReconcileAnnotation: "Disabled"}, config.KustomizeReconcileAnnotation},
		{"reconcile label", fluxKustomizeLabels, fluxKustomizeManagedFields(),
			map[string]string{config.KustomizeReconcileAnnotation: "disabled"}, nil, config.KustomizeReconcileAnnotation},
		{"ssa ignore annotation", fluxKustomizeLabels, fluxKustomizeManagedFields(), nil,
			map[string]string{ssaKey: "Ignore"}, ssaKey},
		{"ssa ignore label", fluxKustomizeLabels, fluxKustomizeManagedFields(),
			map[string]string{ssaKey: "ignore"}, nil, ssaKey},
		{"prune annotation", fluxKustomizeLabels, fluxKustomizeManagedFields(), nil,
			map[string]string{pruneKey: "disabled"}, pruneKey},
		{"prune label", fluxKustomizeLabels, fluxKustomizeManagedFields(),
			map[string]string{pruneKey: "disabled"}, nil, pruneKey},
		{"helm driftDetection annotation", fluxHelmLabels, helmManagedFields, nil,
			map[string]string{driftDetectionKey: "disabled"}, driftDetectionKey},
		{"helm driftDetection label", fluxHelmLabels, helmManagedFields,
			map[string]string{driftDetectionKey: "Disabled"}, nil, driftDetectionKey},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldRaw := buildTestJSON(tt.ownerLabels, nil, tt.managedFields, spec)
			newRaw := buildTestJSON(merged(tt.ownerLabels, tt.addLabels), tt.addAnnotations, tt.managedFields, spec)
			req := podUpdate(oldRaw, newRaw, adminUser())

			if got := recordedDecision(t, newTestHandler(), req); got != ReasonDeniedBypassAnnotationAdded {
				t.Fatalf("decision = %q, want %q", got, ReasonDeniedBypassAnnotationAdded)
			}
			resp := newTestHandler().Handle(context.Background(), req)
			if resp.Allowed || !strings.Contains(resp.Result.Message, tt.wantKey) {
				t.Errorf("want a denial naming %q, got allowed=%v message=%q", tt.wantKey, resp.Allowed, resp.Result.Message)
			}
		})
	}
}

func TestHandle_FluxOptOutMarkerGuardScope(t *testing.T) {
	spec := map[string]interface{}{"template": "same"}
	fluxMF := fluxKustomizeManagedFields()
	reconcileLabel := map[string]string{config.KustomizeReconcileAnnotation: "Disabled"}

	tests := []struct {
		name     string
		oldRaw   []byte
		newRaw   []byte
		user     authenticationv1.UserInfo
		wantKind string
	}{
		{
			// Not every value under a Flux key is an opt-out.
			name:     "ssa Merge is not an opt-out",
			oldRaw:   buildTestJSON(fluxKustomizeLabels, nil, fluxMF, spec),
			newRaw:   buildTestJSON(fluxKustomizeLabels, map[string]string{ssaKey: "Merge"}, fluxMF, spec),
			user:     adminUser(),
			wantKind: ReasonAllowedNoFieldConflict,
		},
		{
			// A marker that predates the request is not "introduced" by it: other
			// harmless edits to the object keep working.
			name:     "marker already present, unrelated annotation added",
			oldRaw:   buildTestJSON(merged(fluxKustomizeLabels, reconcileLabel), nil, fluxMF, spec),
			newRaw:   buildTestJSON(merged(fluxKustomizeLabels, reconcileLabel), map[string]string{"team": "a"}, fluxMF, spec),
			user:     adminUser(),
			wantKind: ReasonAllowedNoFieldConflict,
		},
		{
			name:     "marker removed",
			oldRaw:   buildTestJSON(merged(fluxKustomizeLabels, reconcileLabel), nil, fluxMF, spec),
			newRaw:   buildTestJSON(fluxKustomizeLabels, nil, fluxMF, spec),
			user:     adminUser(),
			wantKind: ReasonAllowedNoFieldConflict,
		},
		{
			// The spellings the guard catches are deliberately NOT honoured as a
			// bypass: one planted before this guard existed must not turn into a
			// waiver of the field check.
			name:     "label spelling is not a waiver",
			oldRaw:   buildTestJSON(merged(fluxKustomizeLabels, reconcileLabel), nil, fluxMF, map[string]interface{}{"template": "a"}),
			newRaw:   buildTestJSON(merged(fluxKustomizeLabels, reconcileLabel), nil, fluxMF, map[string]interface{}{"template": "b"}),
			user:     adminUser(),
			wantKind: ReasonDeniedUpdateFluxManaged,
		},
		{
			// ... nor may it be upgraded into the one spelling that is honoured:
			// "the marker was already there" holds for Flux, not for the waiver.
			name:   "label spelling present, honoured annotation added",
			oldRaw: buildTestJSON(merged(fluxKustomizeLabels, reconcileLabel), nil, fluxMF, spec),
			newRaw: buildTestJSON(merged(fluxKustomizeLabels, reconcileLabel),
				map[string]string{config.KustomizeReconcileAnnotation: config.ReconcileDisabledValue}, fluxMF, spec),
			user:     adminUser(),
			wantKind: ReasonDeniedBypassAnnotationAdded,
		},
		{
			name: "annotation in another casing, rewritten to the honoured one",
			oldRaw: buildTestJSON(fluxKustomizeLabels,
				map[string]string{config.KustomizeReconcileAnnotation: "Disabled"}, fluxMF, spec),
			newRaw: buildTestJSON(fluxKustomizeLabels,
				map[string]string{config.KustomizeReconcileAnnotation: config.ReconcileDisabledValue}, fluxMF, spec),
			user:     adminUser(),
			wantKind: ReasonDeniedBypassAnnotationAdded,
		},
		{
			// Objects carrying Flux labels by inheritance are not Flux's to
			// reconcile; the marker changes nothing for them.
			name:     "inherited labels, no Flux manager",
			oldRaw:   buildTestJSON(fluxKustomizeLabels, nil, nil, spec),
			newRaw:   buildTestJSON(merged(fluxKustomizeLabels, reconcileLabel), nil, nil, spec),
			user:     adminUser(),
			wantKind: ReasonAllowedNoFluxManagedFields,
		},
		{
			name:     "owning Flux controller",
			oldRaw:   buildTestJSON(fluxKustomizeLabels, nil, fluxMF, spec),
			newRaw:   buildTestJSON(fluxKustomizeLabels, map[string]string{pruneKey: "disabled"}, fluxMF, spec),
			user:     fluxControllerUserInfo,
			wantKind: ReasonAllowedOwningFluxController,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recordedDecision(t, newTestHandler(), podUpdate(tt.oldRaw, tt.newRaw, tt.user)); got != tt.wantKind {
				t.Errorf("decision = %q, want %q", got, tt.wantKind)
			}
		})
	}
}

func TestHandle_UpdateOwnerReference(t *testing.T) {
	// The garbage collector deletes an object whose owners are all gone, and
	// its DELETE is allowed as a control-plane controller. Without a guard, an
	// UPDATE naming an owner that does not exist (or one the requester can
	// delete) is a DELETE the webhook never sees coming.
	fluxMF := fluxKustomizeManagedFields()
	dangling := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "gone", UID: "no-such-uid"}
	existing := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "parent", UID: "uid-1"}
	repointed := existing
	repointed.UID = "no-such-uid"
	blocking := existing
	block := true
	blocking.BlockOwnerDeletion = &block

	plain := buildTestJSON(fluxKustomizeLabels, nil, fluxMF, nil)
	inherited := buildTestJSON(fluxKustomizeLabels, nil, nil, nil)
	bypassed := buildTestJSON(fluxKustomizeLabels, map[string]string{config.BypassAnnotation: config.BypassValue}, fluxMF, nil)
	helmOwned := buildTestJSON(fluxHelmLabels, nil, helmManagedFields, nil)

	tests := []struct {
		name    string
		handler func(t *testing.T) *DriftPreventionHandler
		oldRaw  []byte
		newRaw  []byte
		user    authenticationv1.UserInfo
		want    string
	}{
		{
			name: "human adds a dangling owner", user: adminUser(),
			oldRaw: plain, newRaw: withOwnerRefs(t, plain, dangling),
			want: ReasonDeniedOwnerReferenceAdded,
		},
		{
			name: "human re-points an existing reference", user: adminUser(),
			oldRaw: withOwnerRefs(t, plain, existing), newRaw: withOwnerRefs(t, plain, repointed),
			want: ReasonDeniedOwnerReferenceAdded,
		},
		{
			name: "human adds a second owner", user: adminUser(),
			oldRaw: withOwnerRefs(t, plain, existing), newRaw: withOwnerRefs(t, plain, existing, dangling),
			want: ReasonDeniedOwnerReferenceAdded,
		},
		{
			name: "human removes the reference", user: adminUser(),
			oldRaw: withOwnerRefs(t, plain, existing), newRaw: plain,
			want: ReasonAllowedNoFieldConflict,
		},
		{
			name: "human only sets blockOwnerDeletion", user: adminUser(),
			oldRaw: withOwnerRefs(t, plain, existing), newRaw: withOwnerRefs(t, plain, blocking),
			want: ReasonAllowedNoFieldConflict,
		},
		{
			// Identities allowed to DELETE Flux-applied objects may adopt them.
			name: "recognised control-plane controller", user: kcmUserInfo,
			handler: func(*testing.T) *DriftPreventionHandler { return newTestHandlerWithSystemSAs() },
			oldRaw:  plain, newRaw: withOwnerRefs(t, plain, existing),
			want: ReasonAllowedNoFieldConflict,
		},
		{
			name: "same identity without the allow-list", user: kcmUserInfo,
			oldRaw: plain, newRaw: withOwnerRefs(t, plain, existing),
			want: ReasonDeniedOwnerReferenceAdded,
		},
		{
			name: "ignore rule names /metadata/ownerReferences", user: adminUser(),
			handler: func(t *testing.T) *DriftPreventionHandler {
				return newHandlerWithOwnerIgnore(t, ignoreEntry(nil, "/metadata/ownerReferences"))
			},
			oldRaw: plain, newRaw: withOwnerRefs(t, plain, existing),
			want: ReasonAllowedDriftIgnoredField,
		},
		{
			name: "HelmRelease driftDetection.ignore names /metadata/ownerReferences", user: adminUser(),
			handler: func(t *testing.T) *DriftPreventionHandler {
				return newHandlerWithHelmIgnore(t, ignoreEntry(nil, "/metadata/ownerReferences"))
			},
			oldRaw: helmOwned, newRaw: withOwnerRefs(t, helmOwned, existing),
			want: ReasonAllowedDriftIgnoredField,
		},
		{
			name: "ignore rule targets another kind", user: adminUser(),
			handler: func(t *testing.T) *DriftPreventionHandler {
				return newHandlerWithOwnerIgnore(t,
					ignoreEntry(map[string]interface{}{"kind": "Deployment"}, "/metadata/ownerReferences"))
			},
			oldRaw: plain, newRaw: withOwnerRefs(t, plain, existing),
			want: ReasonDeniedOwnerReferenceAdded,
		},
		{
			name: "root ignore pointer does not waive", user: adminUser(),
			handler: func(t *testing.T) *DriftPreventionHandler {
				return newHandlerWithOwnerIgnore(t, ignoreEntry(nil, ""))
			},
			oldRaw: plain, newRaw: withOwnerRefs(t, plain, dangling),
			want: ReasonDeniedOwnerReferenceAdded,
		},
		{
			name: "/metadata ignore pointer does not waive", user: adminUser(),
			handler: func(t *testing.T) *DriftPreventionHandler {
				return newHandlerWithOwnerIgnore(t, ignoreEntry(nil, "/metadata"))
			},
			oldRaw: plain, newRaw: withOwnerRefs(t, plain, dangling),
			want: ReasonDeniedOwnerReferenceAdded,
		},
		{
			// Directly deletable already: nothing to protect.
			name: "inherited labels, no Flux manager", user: adminUser(),
			oldRaw: inherited, newRaw: withOwnerRefs(t, inherited, dangling),
			want: ReasonAllowedNoFluxManagedFields,
		},
		{
			name: "bypass annotation already on the object", user: adminUser(),
			oldRaw: bypassed, newRaw: withOwnerRefs(t, bypassed, dangling),
			want: ReasonAllowedBypassAnnotation,
		},
		{
			name: "owning Flux controller", user: fluxControllerUserInfo,
			oldRaw: plain, newRaw: withOwnerRefs(t, plain, existing),
			want: ReasonAllowedOwningFluxController,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestHandler()
			if tt.handler != nil {
				handler = tt.handler(t)
			}
			if got := recordedDecision(t, handler, podUpdate(tt.oldRaw, tt.newRaw, tt.user)); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_UpdateOwnerReferenceAlongsideFieldConflict(t *testing.T) {
	// A request that both edits a Flux-managed field and names a new owner is
	// reported as the field conflict: fixing the ownerReference alone would not
	// make it admissible.
	fluxMF := fluxKustomizeManagedFields()
	oldRaw := buildTestJSON(fluxKustomizeLabels, nil, fluxMF, map[string]interface{}{"template": "a"})
	newRaw := withOwnerRefs(t,
		buildTestJSON(fluxKustomizeLabels, nil, fluxMF, map[string]interface{}{"template": "b"}),
		metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "gone", UID: "no-such-uid"})

	if got := recordedDecision(t, newTestHandler(), podUpdate(oldRaw, newRaw, adminUser())); got != ReasonDeniedUpdateFluxManaged {
		t.Errorf("decision = %q, want %q", got, ReasonDeniedUpdateFluxManaged)
	}
}

func TestHandle_UpdateOwnerReferenceWaivedMessage(t *testing.T) {
	handler := newHandlerWithOwnerIgnore(t, ignoreEntry(nil, "/metadata/ownerReferences"))
	plain := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), nil)
	owned := withOwnerRefs(t, plain, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "parent", UID: "uid-1"})

	resp := handler.Handle(context.Background(), podUpdate(plain, owned, adminUser()))

	if !resp.Allowed || !strings.Contains(resp.Result.Message, "excluded from drift detection") {
		t.Errorf("want the drift-ignored allow, got allowed=%v message=%q", resp.Allowed, resp.Result.Message)
	}
}

func TestHandle_UpdateOwnerReferenceDeniedMessage(t *testing.T) {
	plain := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), nil)
	owned := withOwnerRefs(t, plain, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "gone", UID: "no-such-uid"})

	resp := newTestHandler().Handle(context.Background(), podUpdate(plain, owned, adminUser()))

	if resp.Allowed {
		t.Fatal("expected a denial")
	}
	for _, want := range []string{"ownerReference", "flux-system/my-app", "/metadata/ownerReferences"} {
		if !strings.Contains(resp.Result.Message, want) {
			t.Errorf("denial message %q does not mention %q", resp.Result.Message, want)
		}
	}
}
