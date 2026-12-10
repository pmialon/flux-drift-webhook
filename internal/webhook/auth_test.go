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

func TestParseServiceAccount(t *testing.T) {
	saGroups := []string{"system:serviceaccounts", "system:serviceaccounts:flux-system", "system:authenticated"}

	tests := []struct {
		name     string
		username string
		groups   []string
		wantNS   string
		wantName string
		wantOK   bool
	}{
		{
			name:     "service account",
			username: "system:serviceaccount:flux-system:kustomize-controller",
			groups:   saGroups,
			wantNS:   "flux-system",
			wantName: "kustomize-controller",
			wantOK:   true,
		},
		{
			name:     "service account of another namespace",
			username: "system:serviceaccount:kafka:flux-reconciler",
			groups:   []string{"system:serviceaccounts", "system:serviceaccounts:kafka"},
			wantNS:   "kafka",
			wantName: "flux-reconciler",
			wantOK:   true,
		},
		{
			name:     "regular user",
			username: "admin@example.com",
			groups:   []string{"system:authenticated"},
		},
		{
			name: "empty username",
		},
		{
			name:     "extra colons in username",
			username: "system:serviceaccount:flux-system:kustomize-controller:extra",
			groups:   saGroups,
		},
		{
			name:     "prefix only",
			username: "system:serviceaccount:",
			groups:   saGroups,
		},
		{
			name:     "SA username without SA group rejects",
			username: "system:serviceaccount:flux-system:kustomize-controller",
			groups:   []string{"system:authenticated"},
		},
		{
			name:     "nil groups rejects",
			username: "system:serviceaccount:flux-system:kustomize-controller",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns, name, ok := ParseServiceAccount(authenticationv1.UserInfo{Username: tt.username, Groups: tt.groups})
			if ns != tt.wantNS || name != tt.wantName || ok != tt.wantOK {
				t.Errorf("ParseServiceAccount() = (%q, %q, %v), want (%q, %q, %v)",
					ns, name, ok, tt.wantNS, tt.wantName, tt.wantOK)
			}
		})
	}
}

func TestIsSystemController(t *testing.T) {
	kubeSystemGroups := []string{"system:serviceaccounts", "system:serviceaccounts:kube-system", "system:authenticated"}
	// Effective list = built-in defaults + one operator-configured entry,
	// proving the list is extensible without a rebuild.
	nsNames := append([]string{"custom-ns:my-operator"}, config.DefaultSystemControllerServiceAccounts()...)

	tests := []struct {
		name     string
		username string
		groups   []string
		want     bool
	}{
		{
			name:     "garbage collector",
			username: "system:serviceaccount:kube-system:generic-garbage-collector",
			groups:   kubeSystemGroups,
			want:     true,
		},
		{
			name:     "endpoint controller",
			username: "system:serviceaccount:kube-system:endpoint-controller",
			groups:   kubeSystemGroups,
			want:     true,
		},
		{
			name:     "endpointslice controller",
			username: "system:serviceaccount:kube-system:endpointslice-controller",
			groups:   kubeSystemGroups,
			want:     true,
		},
		{
			name:     "endpointslicemirroring controller",
			username: "system:serviceaccount:kube-system:endpointslicemirroring-controller",
			groups:   kubeSystemGroups,
			want:     true,
		},
		{
			name:     "operator-configured custom entry",
			username: "system:serviceaccount:custom-ns:my-operator",
			groups:   []string{"system:serviceaccounts", "system:serviceaccounts:custom-ns"},
			want:     true,
		},
		{
			name:     "known name but wrong namespace",
			username: "system:serviceaccount:flux-system:generic-garbage-collector",
			groups:   []string{"system:serviceaccounts", "system:serviceaccounts:flux-system"},
			want:     false,
		},
		{
			name:     "cert-manager not in list (covered by ownerReference instead)",
			username: "system:serviceaccount:cert-manager:cert-manager",
			groups:   []string{"system:serviceaccounts", "system:serviceaccounts:cert-manager"},
			want:     false,
		},
		{
			name:     "unknown kube-system service account",
			username: "system:serviceaccount:kube-system:daemon-set-controller",
			groups:   kubeSystemGroups,
			want:     false,
		},
		{
			name:     "SA username without SA group rejects",
			username: "system:serviceaccount:kube-system:generic-garbage-collector",
			groups:   []string{"system:authenticated"},
			want:     false,
		},
		{
			name:     "regular user",
			username: "admin@example.com",
			groups:   []string{"system:authenticated"},
			want:     false,
		},
		{
			name:     "extra colons in username",
			username: "system:serviceaccount:kube-system:generic-garbage-collector:extra",
			groups:   kubeSystemGroups,
			want:     false,
		},
		{
			name:     "flux controller is not a system controller",
			username: "system:serviceaccount:flux-system:kustomize-controller",
			groups:   []string{"system:serviceaccounts", "system:serviceaccounts:flux-system"},
			want:     false,
		},
		{
			name:     "apiserver CRD finalizer (non-SA full username)",
			username: "system:apiserver",
			groups:   []string{"system:masters", "system:authenticated"},
			want:     true,
		},
		{
			name:     "kube-controller-manager without SA credentials (non-SA full username)",
			username: "system:kube-controller-manager",
			groups:   []string{"system:authenticated"},
			want:     true,
		},
		{
			name:     "non-system username cannot match an ns:name shorthand entry",
			username: "kube-system:cronjob-controller",
			groups:   []string{"system:authenticated"},
			want:     false,
		},
		{
			name:     "system username not in the list",
			username: "system:kube-scheduler",
			groups:   []string{"system:authenticated"},
			want:     false,
		},
		// The inverse of the guard above: a real ServiceAccount whose
		// namespace:name shorthand renders a reserved full-username entry.
		// "system" is a legal, unreserved namespace name; without the
		// shorthand-side guard this principal spoofs the apiserver identity
		// and may DELETE Flux-applied resources.
		{
			name:     "SA in a namespace named system cannot spoof system:apiserver",
			username: "system:serviceaccount:system:apiserver",
			groups:   []string{"system:serviceaccounts", "system:serviceaccounts:system", "system:authenticated"},
			want:     false,
		},
		{
			name:     "SA in a namespace named system cannot spoof system:kube-controller-manager",
			username: "system:serviceaccount:system:kube-controller-manager",
			groups:   []string{"system:serviceaccounts", "system:serviceaccounts:system", "system:authenticated"},
			want:     false,
		},
		{
			name:     "namespace controller is recognised by default",
			username: "system:serviceaccount:kube-system:namespace-controller",
			groups:   kubeSystemGroups,
			want:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			userInfo := authenticationv1.UserInfo{
				Username: tt.username,
				Groups:   tt.groups,
			}
			if got := IsSystemController(userInfo, nsNames); got != tt.want {
				t.Errorf("IsSystemController() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsOwningFluxController(t *testing.T) {
	saGroups := []string{"system:serviceaccounts", "system:serviceaccounts:flux-system", "system:authenticated"}

	tests := []struct {
		name      string
		username  string
		managedBy string
		want      bool
	}{
		{"kustomize-controller owns kustomization", "system:serviceaccount:flux-system:kustomize-controller", ManagedByKustomization, true},
		{"helm-controller owns helmrelease", "system:serviceaccount:flux-system:helm-controller", ManagedByHelmRelease, true},
		{"helm-controller does not own kustomization", "system:serviceaccount:flux-system:helm-controller", ManagedByKustomization, false},
		{"kustomize-controller does not own helmrelease", "system:serviceaccount:flux-system:kustomize-controller", ManagedByHelmRelease, false},
		{"source-controller cannot bypass kustomization", "system:serviceaccount:flux-system:source-controller", ManagedByKustomization, false},
		{"notification-controller cannot bypass helmrelease", "system:serviceaccount:flux-system:notification-controller", ManagedByHelmRelease, false},
		{"wrong namespace rejected", "system:serviceaccount:other:kustomize-controller", ManagedByKustomization, false},
		{"unknown managedBy rejected", "system:serviceaccount:flux-system:kustomize-controller", "unknown", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := authenticationv1.UserInfo{Username: tt.username, Groups: saGroups}
			if got := IsOwningFluxController(u, "flux-system", tt.managedBy); got != tt.want {
				t.Errorf("IsOwningFluxController(%q, %q) = %v, want %v", tt.username, tt.managedBy, got, tt.want)
			}
		})
	}

	// The username alone is not enough: without the system:serviceaccounts
	// group the identity is not a service account at all.
	noGroup := authenticationv1.UserInfo{
		Username: "system:serviceaccount:flux-system:kustomize-controller",
		Groups:   []string{"system:authenticated"},
	}
	if IsOwningFluxController(noGroup, "flux-system", ManagedByKustomization) {
		t.Error("IsOwningFluxController() = true for a service-account username without the service-account group")
	}
}
