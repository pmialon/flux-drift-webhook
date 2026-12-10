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

	authenticationv1 "k8s.io/api/authentication/v1"

	"github.com/pmialon/flux-drift-webhook/internal/config"
)

// The label keys, annotations and usernames below are written by Flux, by
// operators in Git and by the control plane, never by this code base. They are
// spelled out here instead of being taken from internal/config: a constant
// that drifts from what those parties write disarms the webhook without
// failing a single test built on that same constant.

func TestHandle_ReadsTheNamesFluxAndOperatorsWrite(t *testing.T) {
	kustomization := map[string]string{
		"kustomize.toolkit.fluxcd.io/name": "apps", "kustomize.toolkit.fluxcd.io/namespace": "tenant-a",
	}
	helmRelease := map[string]string{
		"helm.toolkit.fluxcd.io/name": "podinfo", "helm.toolkit.fluxcd.io/namespace": "tenant-a",
	}
	// Accepted in the namespace the labels name, and in that one only.
	tenantReconciler := saUser("system:serviceaccount:tenant-a:flux-reconciler")
	tests := []struct {
		name        string
		labels      map[string]string
		annotations map[string]string
		user        authenticationv1.UserInfo
		want        string
	}{
		{"Kustomization labels", kustomization, nil, adminUser(), ReasonDeniedUpdateFluxManaged},
		{"Kustomization labels, reconciler of their namespace", kustomization, nil, tenantReconciler, ReasonAllowedOwningFluxController},
		{"HelmRelease labels", helmRelease, nil, adminUser(), ReasonDeniedUpdateFluxManaged},
		{"HelmRelease labels, reconciler of their namespace", helmRelease, nil, tenantReconciler, ReasonAllowedOwningFluxController},
		{"bypass annotation", kustomization, map[string]string{"fluxcd.io/drift-prevention-bypass": "disabled"},
			adminUser(), ReasonAllowedBypassAnnotation},
		{"Flux reconcile annotation", kustomization, map[string]string{"kustomize.toolkit.fluxcd.io/reconcile": "disabled"},
			adminUser(), ReasonAllowedReconcileDisabled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldRaw := buildTestJSON(tt.labels, tt.annotations, fluxKustomizeManagedFields(), map[string]interface{}{"template": "a"})
			newRaw := buildTestJSON(tt.labels, tt.annotations, fluxKustomizeManagedFields(), map[string]interface{}{"template": "b"})

			if got := recordedDecision(t, newTestHandler(), podUpdate(oldRaw, newRaw, tt.user)); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandle_BuiltInControlPlaneIdentities(t *testing.T) {
	// The identities the README lists as free to delete Flux-applied objects.
	// Each is needed — without it a cascade, a Job cleanup or a CRD removal
	// hangs — and each is an identity drift prevention does not apply to, so
	// the built-in list holds these and nothing more.
	serviceAccount := func(name string) authenticationv1.UserInfo {
		return authenticationv1.UserInfo{
			Username: "system:serviceaccount:kube-system:" + name, Groups: serviceAccountGroups("kube-system"),
		}
	}
	component := func(username string) authenticationv1.UserInfo {
		return authenticationv1.UserInfo{Username: username, Groups: []string{"system:authenticated"}}
	}
	documented := []authenticationv1.UserInfo{
		serviceAccount("generic-garbage-collector"),
		serviceAccount("namespace-controller"),
		serviceAccount("endpoint-controller"),
		serviceAccount("endpointslice-controller"),
		serviceAccount("endpointslicemirroring-controller"),
		serviceAccount("ttl-after-finished-controller"),
		serviceAccount("cronjob-controller"),
		serviceAccount("pod-garbage-collector"),
		serviceAccount("node-controller"),
		component("system:apiserver"),
		component("system:kube-controller-manager"),
	}
	applied := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), nil)

	for _, user := range documented {
		t.Run(user.Username, func(t *testing.T) {
			if got := recordedDecision(t, newTestHandlerWithSystemSAs(), podDelete(applied, user)); got != ReasonAllowedSystemController {
				t.Errorf("decision = %q, want %q", got, ReasonAllowedSystemController)
			}
		})
	}
	if builtIn := config.DefaultSystemControllerServiceAccounts(); len(builtIn) != len(documented) {
		t.Errorf("built-in list holds %d identities, %d are documented: %v", len(builtIn), len(documented), builtIn)
	}
}
