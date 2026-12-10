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
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/pmialon/flux-drift-webhook/internal/config"
)

// patched returns raw after applying mutate to its decoded form.
func patched(t *testing.T, raw []byte, mutate func(obj map[string]interface{})) []byte {
	t.Helper()
	var obj map[string]interface{}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	mutate(obj)
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return out
}

func TestHandle_MetadataSubresourceUpdate(t *testing.T) {
	// The API server stores the metadata written through `status` (and
	// `finalize`) on the parent of a built-in kind. An UPDATE arriving that way
	// must get the verdict the same change gets on the main resource: allowing
	// it as "a sub-resource" let `patch <resource>/status` add the bypass
	// annotation, strip the Flux labels or name a new owner.
	fluxMF := fluxKustomizeManagedFields()
	spec := map[string]interface{}{"template": "same"}
	base := buildTestJSON(fluxKustomizeLabels, nil, fluxMF, spec)
	withStatus := func(raw []byte) []byte {
		return patched(t, raw, func(obj map[string]interface{}) {
			obj["status"] = map[string]interface{}{"phase": "Running"}
		})
	}
	cloudController := authenticationv1.UserInfo{
		Username: "system:serviceaccount:kube-system:cloud-controller-manager",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:kube-system", "system:authenticated"},
	}

	tests := []struct {
		name   string
		newRaw []byte
		user   authenticationv1.UserInfo
		want   string
	}{
		{
			name:   "bypass annotation added",
			newRaw: buildTestJSON(fluxKustomizeLabels, map[string]string{config.BypassAnnotation: config.BypassValue}, fluxMF, spec),
			user:   adminUser(), want: ReasonDeniedBypassAnnotationAdded,
		},
		{
			name:   "Flux opt-out marker added",
			newRaw: buildTestJSON(fluxKustomizeLabels, map[string]string{pruneKey: "disabled"}, fluxMF, spec),
			user:   adminUser(), want: ReasonDeniedBypassAnnotationAdded,
		},
		{
			name:   "Flux ownership labels stripped",
			newRaw: buildTestJSON(map[string]string{"app": "x"}, nil, fluxMF, spec),
			user:   adminUser(), want: ReasonDeniedUpdateFluxManaged,
		},
		{
			name: "owner added",
			newRaw: withOwnerRefs(t, base, metav1.OwnerReference{
				APIVersion: "v1", Kind: "ConfigMap", Name: "gone", UID: "no-such-uid",
			}),
			user: adminUser(), want: ReasonDeniedOwnerReferenceAdded,
		},
		{
			// What the sub-resource is for. The VWC pre-filter keeps these out;
			// the handler must not depend on it.
			name:   "status only",
			newRaw: withStatus(base),
			user:   adminUser(), want: ReasonAllowedNoFieldConflict,
		},
		{
			// The cloud provider's service controller adds its load-balancer
			// finalizer through a status patch.
			name: "finalizer Flux does not declare, added with the status",
			newRaw: patched(t, withStatus(base), func(obj map[string]interface{}) {
				obj["metadata"].(map[string]interface{})["finalizers"] = []interface{}{"service.kubernetes.io/load-balancer-cleanup"}
			}),
			user: cloudController, want: ReasonAllowedNoFieldConflict,
		},
		{
			name:   "owning Flux controller",
			newRaw: buildTestJSON(fluxKustomizeLabels, map[string]string{config.BypassAnnotation: config.BypassValue}, fluxMF, spec),
			user:   fluxControllerUserInfo, want: ReasonAllowedOwningFluxController,
		},
	}
	for _, sub := range config.MetadataSubresources() {
		for _, tt := range tests {
			t.Run(sub+"/"+tt.name, func(t *testing.T) {
				req := podUpdate(base, tt.newRaw, tt.user)
				req.SubResource = sub
				if got := recordedDecision(t, newTestHandler(), req); got != tt.want {
					t.Errorf("decision = %q, want %q", got, tt.want)
				}

				// Same request on the main resource: same verdict.
				req.SubResource = ""
				if got := recordedDecision(t, newTestHandler(), req); got != tt.want {
					t.Errorf("main-resource decision = %q, want %q (fixture drifted)", got, tt.want)
				}
			})
		}
	}
}

func TestHandle_OtherSubresourcesAllowed(t *testing.T) {
	// A request that would be denied on the main resource, so that an allow
	// can only come from the sub-resource gate.
	fluxMF := fluxKustomizeManagedFields()
	oldRaw := buildTestJSON(fluxKustomizeLabels, nil, fluxMF, nil)
	newRaw := buildTestJSON(fluxKustomizeLabels, map[string]string{config.BypassAnnotation: config.BypassValue}, fluxMF, nil)

	tests := []struct {
		name        string
		operation   admissionv1.Operation
		subresource string
	}{
		// The API server keeps the stored metadata on these: nothing to guard.
		{"scale", admissionv1.Update, "scale"},
		{"ephemeralcontainers", admissionv1.Update, "ephemeralcontainers"},
		{"resize", admissionv1.Update, "resize"},
		// Not the parent object: an Eviction, a Binding, a TokenRequest.
		{"eviction", admissionv1.Create, "eviction"},
		{"binding", admissionv1.Create, "binding"},
		{"token", admissionv1.Create, "token"},
		{"exec", admissionv1.Connect, "exec"},
		// Only an UPDATE carries the old and new parent to compare.
		{"status create", admissionv1.Create, "status"},
		{"status delete", admissionv1.Delete, "status"},
		{"finalize create", admissionv1.Create, "finalize"},
		// Matched exactly: neither a prefix nor another casing is `status`.
		{"status prefix", admissionv1.Update, "statuses"},
		{"status casing", admissionv1.Update, "Status"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := podUpdate(oldRaw, newRaw, adminUser())
			req.Operation = tt.operation
			req.SubResource = tt.subresource
			if got := recordedDecision(t, newTestHandler(), req); got != ReasonAllowedSubresource {
				t.Errorf("decision = %q, want %q", got, ReasonAllowedSubresource)
			}
		})
	}
}
