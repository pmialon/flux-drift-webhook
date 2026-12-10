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

package config

import (
	"slices"
	"testing"
)

func TestServiceAccountAndGroupAccessors(t *testing.T) {
	tests := []struct {
		name     string
		fn       func() []string
		mustHave []string
	}{
		{
			name:     "FluxReconcilerServiceAccounts",
			fn:       FluxReconcilerServiceAccounts,
			mustHave: []string{"flux-reconciler"},
		},
		{
			name:     "ExcludedGroups",
			fn:       ExcludedGroups,
			mustHave: []string{ExcludedGroupAdmission},
		},
		{
			name:     "MetadataSubresources",
			fn:       MetadataSubresources,
			mustHave: []string{"status", "finalize"},
		},
		{
			name:     "DefaultSystemControllerServiceAccounts",
			fn:       DefaultSystemControllerServiceAccounts,
			mustHave: []string{"kube-system:generic-garbage-collector", "kube-system:namespace-controller", "system:apiserver"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.fn()
			if len(got) == 0 {
				t.Fatalf("%s() returned empty slice", tt.name)
			}
			for _, want := range tt.mustHave {
				if !slices.Contains(got, want) {
					t.Errorf("%s() = %v, missing expected entry %q", tt.name, got, want)
				}
			}

			// Mutating the returned slice must never leak back into package state.
			orig := got[0]
			got[0] = "mutated-entry"
			again := tt.fn()
			if again[0] != orig {
				t.Errorf("%s() returned aliased slice: got %q after caller mutation, want %q", tt.name, again[0], orig)
			}
		})
	}
}

func TestBuildExcludedNamespaces(t *testing.T) {
	tests := []struct {
		name             string
		webhookNamespace string
		fluxNamespace    string
		extras           []string
		want             []string
	}{
		{
			name:             "default flux-system appended after control-plane trio",
			webhookNamespace: "flux-system",
			want:             []string{"kube-system", "kube-public", "kube-node-lease", "flux-system"},
		},
		{
			name:             "webhook and flux namespace identical, listed once",
			webhookNamespace: "flux-system",
			fluxNamespace:    "flux-system",
			extras:           []string{"ci"},
			want:             []string{"kube-system", "kube-public", "kube-node-lease", "flux-system", "ci"},
		},
		{
			name:             "distinct flux namespace follows the webhook namespace, before the extras",
			webhookNamespace: "flux-drift-webhook-system",
			fluxNamespace:    "flux-system",
			extras:           []string{"ci", "flux-system"},
			want:             []string{"kube-system", "kube-public", "kube-node-lease", "flux-drift-webhook-system", "flux-system", "ci"},
		},
		{
			name:             "custom webhook namespace appended",
			webhookNamespace: "flux-drift-webhook-system",
			want:             []string{"kube-system", "kube-public", "kube-node-lease", "flux-drift-webhook-system"},
		},
		{
			name:             "control-plane webhook namespace not duplicated",
			webhookNamespace: "kube-system",
			want:             []string{"kube-system", "kube-public", "kube-node-lease"},
		},
		{
			name:             "empty webhook namespace keeps trio only",
			webhookNamespace: "",
			want:             []string{"kube-system", "kube-public", "kube-node-lease"},
		},
		{
			name:             "extras appended in order and deduplicated",
			webhookNamespace: "flux-drift-webhook-system",
			extras:           []string{"flux-system", "ci", "", "kube-public", "flux-drift-webhook-system", "ci", "preview"},
			want:             []string{"kube-system", "kube-public", "kube-node-lease", "flux-drift-webhook-system", "flux-system", "ci", "preview"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := BuildExcludedNamespaces(tt.webhookNamespace, tt.fluxNamespace, tt.extras)
			if !slices.Equal(got, tt.want) {
				t.Errorf("BuildExcludedNamespaces(%q, %q, %v) = %v, want %v",
					tt.webhookNamespace, tt.fluxNamespace, tt.extras, got, tt.want)
			}
		})
	}
}
