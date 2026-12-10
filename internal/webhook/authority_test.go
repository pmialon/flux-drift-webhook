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
	"strings"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/pmialon/flux-drift-webhook/internal/config"
)

// A request carries the object as the requester wants it. Everything that
// decides whether it may be changed — owner, hand-off annotations, teardown —
// has to be read from the state the request did not write. The tests in this
// file each submit a request that passes if the new object is trusted instead.

const conflictsMetric = "flux_drift_webhook_ownership_conflicts_total"

func TestHandle_TeardownWaiversApplyToDeleteOnly(t *testing.T) {
	// A DELETE of an object already on its way out cannot cause drift. An
	// UPDATE still rewrites it — a finalizer can keep it serving for hours —
	// and stays subject to the field check.
	fluxMF := fluxKustomizeManagedFields()
	beingDeleted := func(raw []byte) []byte {
		return patched(t, raw, func(obj map[string]interface{}) {
			meta := obj["metadata"].(map[string]interface{})
			meta["deletionTimestamp"] = "2026-01-01T00:00:00Z"
			meta["finalizers"] = []interface{}{"example.com/hold"}
		})
	}
	before := buildTestJSON(fluxKustomizeLabels, nil, fluxMF, map[string]interface{}{"template": "a"})
	after := buildTestJSON(fluxKustomizeLabels, nil, fluxMF, map[string]interface{}{"template": "b"})

	tests := []struct {
		name           string
		handler        *DriftPreventionHandler
		oldRaw, newRaw []byte
		wantDelete     string
	}{
		{"object carries a deletionTimestamp", newTestHandler(), beingDeleted(before), beingDeleted(after), ReasonAllowedDeletionInProgress},
		{"namespace is terminating", newHandlerWithNamespace(t, "default", true), before, after, ReasonAllowedNamespaceTerminating},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recordedDecision(t, tt.handler, podDelete(tt.oldRaw, adminUser())); got != tt.wantDelete {
				t.Fatalf("DELETE decision = %q, want %q (fixture is not in teardown)", got, tt.wantDelete)
			}
			if got := recordedDecision(t, tt.handler, podUpdate(tt.oldRaw, tt.newRaw, adminUser())); got != ReasonDeniedUpdateFluxManaged {
				t.Errorf("UPDATE decision = %q, want %q", got, ReasonDeniedUpdateFluxManaged)
			}
		})
	}
}

func TestHandle_UpdateJudgedAgainstPreRequestOwner(t *testing.T) {
	spec := map[string]interface{}{"template": "same"}

	t.Run("labels added by the request do not select another owner's waivers", func(t *testing.T) {
		// HelmRelease-owned object carrying the kustomize reconcile marker, which
		// means nothing to helm-controller. Adding Kustomization labels — which
		// take precedence — must not turn the marker into a waiver.
		oldRaw := buildTestJSON(fluxHelmLabels, reconcileDisabledAnnotations, helmManagedFields, spec)
		newRaw := buildTestJSON(merged(fluxHelmLabels, fluxKustomizeLabels), reconcileDisabledAnnotations, helmManagedFields, spec)

		if got := recordedDecision(t, newTestHandler(), podUpdate(oldRaw, newRaw, adminUser())); got != ReasonDeniedUpdateFluxManaged {
			t.Errorf("decision = %q, want %q", got, ReasonDeniedUpdateFluxManaged)
		}
	})

	t.Run("the refusal names the owner the object had", func(t *testing.T) {
		hijacked := map[string]string{config.KustomizeLabelName: "attacker-ks", config.KustomizeLabelNamespace: "attacker-ns"}
		oldRaw := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), spec)
		newRaw := buildTestJSON(hijacked, nil, fluxKustomizeManagedFields(), spec)

		resp := newTestHandler().Handle(context.Background(), podUpdate(oldRaw, newRaw, adminUser()))

		if resp.Allowed || !strings.Contains(resp.Result.Message, "flux-system/my-app") || strings.Contains(resp.Result.Message, "attacker") {
			t.Errorf("want a denial naming flux-system/my-app only, got allowed=%v message=%q", resp.Allowed, resp.Result.Message)
		}
	})
}

func TestHandle_ReconcilerMovingItsObjectToAnotherOwner(t *testing.T) {
	// The requester is the legitimate reconciler of the object as it stands
	// and the request hands it to another owner. Judged on the new labels it
	// would be a stranger touching an object Flux never applied — allowed —
	// rather than the dual-ownership conflict it is.
	owner := func(namespace string) map[string]string {
		return map[string]string{config.KustomizeLabelName: "app", config.KustomizeLabelNamespace: namespace}
	}
	oldRaw := buildTestJSON(owner("tenant-a"), nil, nil, nil)
	newRaw := buildTestJSON(owner("tenant-b"), nil, nil, nil)
	req := podUpdate(oldRaw, newRaw, saUser("system:serviceaccount:tenant-a:flux-reconciler"))

	if got := recordedDecision(t, newTestHandler(), req); got != ReasonDeniedWrongFluxController {
		t.Errorf("decision = %q, want %q", got, ReasonDeniedWrongFluxController)
	}
}

func TestHandle_HandOffReadsPreRequestAnnotations(t *testing.T) {
	// A Flux reconciler taking an object over from another owner is let
	// through only when the hand-off was prepared on the object beforehand
	// (via Git). The annotations arriving with the take-over prove nothing.
	otherApp := map[string]string{config.KustomizeLabelName: "other-app", config.KustomizeLabelNamespace: "flux-system"}
	tests := []struct {
		name                           string
		oldLabels, newLabels           map[string]string
		oldAnnotations, newAnnotations map[string]string
		user                           authenticationv1.UserInfo
		want                           string
	}{
		{
			name:      "bypass annotation already on the object",
			oldLabels: fluxKustomizeLabels, oldAnnotations: bypassAnnotations,
			newLabels: fluxHelmLabels, newAnnotations: bypassAnnotations,
			user: helmControllerUserInfo, want: ReasonAllowedBypassAnnotation,
		},
		{
			name:      "bypass annotation arriving with the take-over",
			oldLabels: fluxKustomizeLabels,
			newLabels: fluxHelmLabels, newAnnotations: bypassAnnotations,
			user: helmControllerUserInfo, want: ReasonDeniedWrongFluxController,
		},
		{
			name:      "reconcile disabled already on a Kustomization-owned object",
			oldLabels: fluxKustomizeLabels, oldAnnotations: reconcileDisabledAnnotations,
			newLabels: otherApp, newAnnotations: reconcileDisabledAnnotations,
			user: fluxControllerUserInfo, want: ReasonAllowedReconcileDisabled,
		},
		{
			name:      "reconcile disabled arriving with the take-over",
			oldLabels: fluxKustomizeLabels,
			newLabels: otherApp, newAnnotations: reconcileDisabledAnnotations,
			user: fluxControllerUserInfo, want: ReasonDeniedWrongFluxController,
		},
		{
			// helm-controller has no per-object opt-out: the marker is inert there.
			name:      "reconcile disabled on a HelmRelease-owned object",
			oldLabels: fluxHelmLabels, oldAnnotations: reconcileDisabledAnnotations,
			newLabels: fluxKustomizeLabels, newAnnotations: reconcileDisabledAnnotations,
			user: fluxControllerUserInfo, want: ReasonDeniedWrongFluxController,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldRaw := buildTestJSON(tt.oldLabels, tt.oldAnnotations, nil, nil)
			newRaw := buildTestJSON(tt.newLabels, tt.newAnnotations, nil, nil)

			if got := recordedDecision(t, newTestHandler(), podUpdate(oldRaw, newRaw, tt.user)); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_OwnershipConflictSeries(t *testing.T) {
	// The alert on dual ownership is only actionable if the series names both
	// reconcilers, in the right order.
	otherApp := map[string]string{config.KustomizeLabelName: "other-app", config.KustomizeLabelNamespace: "flux-system"}
	oldRaw := buildTestJSON(fluxKustomizeLabels, nil, nil, nil)
	yes := true

	tests := []struct {
		name      string
		newLabels map[string]string
		dryRun    *bool
		want      map[string]string
	}{
		{
			name: "labels flipped to another Kustomization", newLabels: otherApp,
			want: map[string]string{"kind": "Pod", "previous_owner": "flux-system/my-app", "new_owner": "flux-system/other-app"},
		},
		{
			name: "labels dropped", newLabels: map[string]string{"app": "x"},
			want: map[string]string{"kind": "Pod", "previous_owner": "flux-system/my-app", "new_owner": "<none>"},
		},
		// A `flux diff` preview is not a conflict happening in the cluster.
		{name: "dry-run", newLabels: otherApp, dryRun: &yes},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestHandler()
			reg := instrumented(handler)
			req := podUpdate(oldRaw, buildTestJSON(tt.newLabels, nil, nil, nil), fluxControllerUserInfo)
			req.DryRun = tt.dryRun

			if resp := handler.Handle(context.Background(), req); resp.Allowed {
				t.Fatal("expected the ownership flip to be denied")
			}

			if tt.want == nil {
				if n := seriesTotal(t, reg, conflictsMetric); n != 0 {
					t.Errorf("%d conflict series recorded, want none", n)
				}
				return
			}
			if got := seriesCount(t, reg, conflictsMetric, tt.want); got != 1 || seriesTotal(t, reg, conflictsMetric) != 1 {
				t.Errorf("series %v = %v among %d series, want 1 among 1", tt.want, got, seriesTotal(t, reg, conflictsMetric))
			}
		})
	}
}

func TestHandle_OwnershipLabelGuardCoversEachKey(t *testing.T) {
	// Flux declares none of these labels in the fixture's managedFields, so the
	// field check alone lets every one of these edits through: only the
	// ownership-label guard stands between `kubectl label` and a hijack.
	tests := []struct {
		name      string
		newLabels map[string]string
	}{
		{"Kustomization name changed", merged(fluxKustomizeLabels, map[string]string{config.KustomizeLabelName: "other"})},
		{"Kustomization namespace changed", merged(fluxKustomizeLabels, map[string]string{config.KustomizeLabelNamespace: "other"})},
		{"Kustomization namespace removed", map[string]string{config.KustomizeLabelName: "my-app"}},
		{"HelmRelease name added", merged(fluxKustomizeLabels, map[string]string{config.HelmLabelName: "release"})},
		{"HelmRelease namespace added", merged(fluxKustomizeLabels, map[string]string{config.HelmLabelNamespace: "other"})},
	}
	oldRaw := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := podUpdate(oldRaw, buildTestJSON(tt.newLabels, nil, fluxKustomizeManagedFields(), nil), adminUser())

			resp := newTestHandler().Handle(context.Background(), req)

			if resp.Allowed || !strings.Contains(resp.Result.Message, "ownership labels") {
				t.Errorf("want the ownership-label denial, got allowed=%v message=%q", resp.Allowed, resp.Result.Message)
			}
		})
	}

	t.Run("another label is not an ownership label", func(t *testing.T) {
		newRaw := buildTestJSON(merged(fluxKustomizeLabels, map[string]string{"team": "a"}), nil, fluxKustomizeManagedFields(), nil)

		if got := recordedDecision(t, newTestHandler(), podUpdate(oldRaw, newRaw, adminUser())); got != ReasonAllowedNoFieldConflict {
			t.Errorf("decision = %q, want %q", got, ReasonAllowedNoFieldConflict)
		}
	})
}

func TestHandle_IgnoreSelectorsMatchPreRequestObject(t *testing.T) {
	// An ignore rule scoped by selector waives the fields of the objects it
	// selects. A requester who could opt an object in by labelling or
	// annotating it in the same request would waive whatever the rule lists.
	tests := []struct {
		name   string
		target map[string]interface{}
		opted  func(meta map[string]interface{})
	}{
		{"labelSelector", map[string]interface{}{"labelSelector": "drift=tolerated"}, func(meta map[string]interface{}) {
			meta["labels"].(map[string]interface{})["drift"] = "tolerated"
		}},
		{"annotationSelector", map[string]interface{}{"annotationSelector": "drift=tolerated"}, func(meta map[string]interface{}) {
			meta["annotations"] = map[string]interface{}{"drift": "tolerated"}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newHandlerWithOwnerIgnore(t, ignoreEntry(tt.target, "/spec/replicas"))
			optIn := func(raw []byte) []byte {
				return patched(t, raw, func(obj map[string]interface{}) { tt.opted(obj["metadata"].(map[string]interface{})) })
			}
			one := deploymentJSON(fluxKustomizeLabels, fluxManagedReplicasFields(), "nginx:1.0", 1)
			five := deploymentJSON(fluxKustomizeLabels, fluxManagedReplicasFields(), "nginx:1.0", 5)

			if got := recordedDecision(t, handler, deploymentUpdateRequest(one, optIn(five))); got != ReasonDeniedUpdateFluxManaged {
				t.Errorf("opted in by the request: decision = %q, want %q", got, ReasonDeniedUpdateFluxManaged)
			}
			if got := recordedDecision(t, handler, deploymentUpdateRequest(optIn(one), optIn(five))); got != ReasonAllowedDriftIgnoredField {
				t.Errorf("selected beforehand: decision = %q, want %q", got, ReasonAllowedDriftIgnoredField)
			}
		})
	}
}

func TestHandle_DualLabelledObjectAcceptsEitherReconciler(t *testing.T) {
	// An object carrying both label sets is reconciled by both controllers;
	// each one must keep passing while the labels stay as they are.
	dual := merged(fluxKustomizeLabels, fluxHelmLabels)
	managed := append(fluxKustomizeManagedFields(), metav1.ManagedFieldsEntry{
		Manager: "helm-controller", Operation: metav1.ManagedFieldsOperationApply, FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:template":{}}}`),
	})
	oldRaw := buildTestJSON(dual, nil, managed, map[string]interface{}{"template": "a"})
	newRaw := buildTestJSON(dual, nil, managed, map[string]interface{}{"template": "b"})

	tests := []struct {
		name string
		user authenticationv1.UserInfo
		want string
	}{
		{"kustomize-controller", fluxControllerUserInfo, ReasonAllowedOwningFluxController},
		{"helm-controller", helmControllerUserInfo, ReasonAllowedOwningFluxController},
		{"anyone else", adminUser(), ReasonDeniedUpdateFluxManaged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recordedDecision(t, newTestHandler(), podUpdate(oldRaw, newRaw, tt.user)); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}
