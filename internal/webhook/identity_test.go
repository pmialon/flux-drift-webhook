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

	"github.com/pmialon/flux-drift-webhook/internal/config"
)

// Two families of requesters skip the checks every human request goes
// through: the reconciler that owns the object, and the control-plane
// controllers that create and delete as part of the cluster's lifecycle. Both
// are recognised by name, so each test below is a name that resembles one.

func serviceAccountGroups(namespace string) []string {
	return []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"}
}

func TestHandle_WhoIsTheOwningReconciler(t *testing.T) {
	// The object is owned by the Kustomization flux-system/my-app, which this
	// handler cannot read: the reconciler is kustomize-controller itself, or
	// the well-known impersonation account in the owner's namespace.
	oldRaw := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), map[string]interface{}{"template": "a"})
	newRaw := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), map[string]interface{}{"template": "b"})
	tests := []struct {
		name string
		user authenticationv1.UserInfo
		want string
	}{
		{"kustomize-controller", fluxControllerUserInfo, ReasonAllowedOwningFluxController},
		{"impersonation account in the owner's namespace",
			saUser("system:serviceaccount:flux-system:flux-reconciler"), ReasonAllowedOwningFluxController},

		{"kustomize-controller of another namespace",
			saUser("system:serviceaccount:tenant-a:kustomize-controller"), ReasonDeniedUpdateFluxManaged},
		{"impersonation account of another namespace",
			saUser("system:serviceaccount:tenant-a:flux-reconciler"), ReasonDeniedUpdateFluxManaged},
		{"helm-controller, which reconciles HelmReleases", helmControllerUserInfo, ReasonDeniedUpdateFluxManaged},
		{"a Flux controller that reconciles nothing in the cluster",
			saUser("system:serviceaccount:flux-system:source-controller"), ReasonDeniedUpdateFluxManaged},
		{"service-account username outside the service-accounts group",
			authenticationv1.UserInfo{Username: fluxControllerUserInfo.Username, Groups: []string{"system:authenticated"}},
			ReasonDeniedUpdateFluxManaged},
		{"user of another authenticator named like the service account",
			saUser("oidc:serviceaccount:flux-system:kustomize-controller"), ReasonDeniedUpdateFluxManaged},
		{"service-account username with one segment too many",
			saUser("system:serviceaccount:flux-system:kustomize-controller:x"), ReasonDeniedUpdateFluxManaged},
		{"user named after the controller", authenticationv1.UserInfo{Username: "kustomize-controller"}, ReasonDeniedUpdateFluxManaged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recordedDecision(t, newTestHandler(), podUpdate(oldRaw, newRaw, tt.user)); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_EachOwnerLabelSetNamesItsOwnReconciler(t *testing.T) {
	// Owned by a Kustomization in flux-system and by a HelmRelease in tenant-h.
	dual := merged(fluxKustomizeLabels, map[string]string{config.HelmLabelName: "my-release", config.HelmLabelNamespace: "tenant-h"})
	blankHelm := merged(fluxKustomizeLabels, map[string]string{config.HelmLabelName: ""})
	blankKustomize := merged(fluxHelmLabels, map[string]string{config.KustomizeLabelName: ""})

	tests := []struct {
		name   string
		labels map[string]string
		user   authenticationv1.UserInfo
		want   string
	}{
		{"tenant reconciler of the HelmRelease's namespace", dual,
			saUser("system:serviceaccount:tenant-h:flux-reconciler"), ReasonAllowedOwningFluxController},
		{"tenant reconciler of the Kustomization's namespace", dual,
			saUser("system:serviceaccount:flux-system:flux-reconciler"), ReasonAllowedOwningFluxController},
		{"tenant reconciler of neither", dual,
			saUser("system:serviceaccount:tenant-x:flux-reconciler"), ReasonDeniedUpdateFluxManaged},

		// A label left blank names no owner, and so no reconciler either.
		{"helm-controller, HelmRelease label blank", blankHelm, helmControllerUserInfo, ReasonDeniedUpdateFluxManaged},
		{"kustomize-controller, Kustomization label blank", blankKustomize, fluxControllerUserInfo, ReasonDeniedUpdateFluxManaged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldRaw := buildTestJSON(tt.labels, nil, fluxKustomizeManagedFields(), map[string]interface{}{"template": "a"})
			newRaw := buildTestJSON(tt.labels, nil, fluxKustomizeManagedFields(), map[string]interface{}{"template": "b"})

			if got := recordedDecision(t, newTestHandler(), podUpdate(oldRaw, newRaw, tt.user)); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_DualLabelledObjectIsJudgedAsKustomizationOwned(t *testing.T) {
	dual := merged(fluxKustomizeLabels, fluxHelmLabels)

	t.Run("the Kustomization's opt-out applies", func(t *testing.T) {
		raw := buildTestJSON(dual, reconcileDisabledAnnotations, fluxKustomizeManagedFields(), nil)

		if got := recordedDecision(t, newTestHandler(), podDelete(raw, adminUser())); got != ReasonAllowedReconcileDisabled {
			t.Errorf("decision = %q, want %q", got, ReasonAllowedReconcileDisabled)
		}
	})

	t.Run("the refusal names the Kustomization", func(t *testing.T) {
		raw := buildTestJSON(dual, nil, fluxKustomizeManagedFields(), nil)

		resp := newTestHandler().Handle(context.Background(), podDelete(raw, adminUser()))

		if resp.Allowed || !strings.Contains(resp.Result.Message, "flux-system/my-app") {
			t.Errorf("want a denial naming flux-system/my-app, got allowed=%v message=%q", resp.Allowed, resp.Result.Message)
		}
	})
}

func TestHandle_WaiverAnnotationsAreReadLiterally(t *testing.T) {
	// Flux reads its markers loosely (label or annotation, any casing) and the
	// guard against planting them does the same. Honouring them as a waiver is
	// the opposite decision and is kept strict: one key, one spelling, as an
	// annotation — anything else found on an object waives nothing.
	const bypass, reconcile = config.BypassAnnotation, config.KustomizeReconcileAnnotation
	tests := []struct {
		name        string
		labels      map[string]string
		annotations map[string]string
		want        string
	}{
		{"bypass: disabled", nil, map[string]string{bypass: "disabled"}, ReasonAllowedBypassAnnotation},
		{"bypass: Disabled", nil, map[string]string{bypass: "Disabled"}, ReasonDeniedUpdateFluxManaged},
		{"bypass: true", nil, map[string]string{bypass: "true"}, ReasonDeniedUpdateFluxManaged},
		{"bypass as a label", map[string]string{bypass: "disabled"}, nil, ReasonDeniedUpdateFluxManaged},
		{"reconcile: disabled", nil, map[string]string{reconcile: "disabled"}, ReasonAllowedReconcileDisabled},
		{"reconcile: Disabled", nil, map[string]string{reconcile: "Disabled"}, ReasonDeniedUpdateFluxManaged},
		{"reconcile: enabled", nil, map[string]string{reconcile: "enabled"}, ReasonDeniedUpdateFluxManaged},
		{"reconcile as a label", map[string]string{reconcile: "disabled"}, nil, ReasonDeniedUpdateFluxManaged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			labels := merged(fluxKustomizeLabels, tt.labels)
			oldRaw := buildTestJSON(labels, tt.annotations, fluxKustomizeManagedFields(), map[string]interface{}{"template": "a"})
			newRaw := buildTestJSON(labels, tt.annotations, fluxKustomizeManagedFields(), map[string]interface{}{"template": "b"})

			if got := recordedDecision(t, newTestHandler(), podUpdate(oldRaw, newRaw, adminUser())); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_WhoIsAControlPlaneController(t *testing.T) {
	// Deleting a Flux-applied object is refused to everyone but Flux and the
	// lifecycle controllers. The allow-list holds service accounts as
	// namespace:name and component identities as full system: usernames.
	applied := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), nil)
	plainUser := func(name string) authenticationv1.UserInfo {
		return authenticationv1.UserInfo{Username: name, Groups: []string{"system:authenticated"}}
	}
	serviceAccount := func(namespace, name string) authenticationv1.UserInfo {
		return authenticationv1.UserInfo{
			Username: "system:serviceaccount:" + namespace + ":" + name, Groups: serviceAccountGroups(namespace),
		}
	}
	tests := []struct {
		name    string
		entries []string // nil: the built-in list
		user    authenticationv1.UserInfo
		want    string
	}{
		{"garbage collector", nil, gcControllerUserInfo, ReasonAllowedSystemController},
		{"API server", nil, plainUser("system:apiserver"), ReasonAllowedSystemController},
		{"controller manager without per-controller credentials", nil, kcmUserInfo, ReasonAllowedSystemController},
		{"operator-listed service account", []string{"capi-system:capi-manager"},
			serviceAccount("capi-system", "capi-manager"), ReasonAllowedSystemController},

		{"service account named like the garbage collector, in a tenant namespace", nil,
			serviceAccount("tenant-a", "generic-garbage-collector"), ReasonDeniedDeleteFluxManaged},
		{"service account of kube-system that is not listed", nil,
			serviceAccount("kube-system", "deployment-controller"), ReasonDeniedDeleteFluxManaged},
		{"garbage collector username outside the service-accounts group", nil,
			plainUser(gcControllerUserInfo.Username), ReasonDeniedDeleteFluxManaged},
		{"user named like the shorthand", nil, plainUser("kube-system:generic-garbage-collector"), ReasonDeniedDeleteFluxManaged},
		{"service account apiserver of a namespace called system", nil,
			serviceAccount("system", "apiserver"), ReasonDeniedDeleteFluxManaged},
		{"another system: identity", nil, plainUser("system:kube-scheduler"), ReasonDeniedDeleteFluxManaged},
		// main refuses to start on such an entry; here it must simply never match.
		{"entry written as a full service-account username", []string{"system:serviceaccount:capi-system:capi-manager"},
			serviceAccount("capi-system", "capi-manager"), ReasonDeniedDeleteFluxManaged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestHandlerWithSystemSAs()
			if tt.entries != nil {
				handler.SystemControllerSAs = tt.entries
			}

			if got := recordedDecision(t, handler, podDelete(applied, tt.user)); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}
