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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// helmClientSideFieldsV1 is what the API server records for a Deployment that
// Helm created without server-side apply (an Update entry, abridged): every
// map and pointer struct the request created is a member itself (".") next to
// its keys, and defaulted fields are attributed to the creator.
const helmClientSideFieldsV1 = `{
	"f:metadata":{
		"f:annotations":{".":{},"f:meta.helm.sh/release-name":{},"f:meta.helm.sh/release-namespace":{}},
		"f:labels":{".":{},"f:app.kubernetes.io/managed-by":{},"f:helm.toolkit.fluxcd.io/name":{},"f:helm.toolkit.fluxcd.io/namespace":{}}
	},
	"f:spec":{
		"f:replicas":{},
		"f:selector":{},
		"f:strategy":{"f:rollingUpdate":{".":{},"f:maxSurge":{},"f:maxUnavailable":{}},"f:type":{}},
		"f:template":{
			"f:metadata":{"f:labels":{".":{},"f:app":{}}},
			"f:spec":{
				"f:containers":{"k:{\"name\":\"app\"}":{".":{},"f:image":{},"f:name":{},"f:resources":{}}},
				"f:securityContext":{}
			}
		}
	}
}`

func TestGetConflictingFields_PerKeyOwnership(t *testing.T) {
	flux := setFromFieldsV1(t, helmClientSideFieldsV1)
	tests := []struct {
		name     string
		modified string // fieldsV1 JSON
		want     string // fieldsV1 JSON of the expected conflict; "" for none
	}{
		{
			name:     "annotation Flux never wrote, in the map Flux created",
			modified: `{"f:metadata":{"f:annotations":{"f:deployment.kubernetes.io/revision":{}}}}`,
		},
		{
			name:     "label Flux never wrote",
			modified: `{"f:metadata":{"f:labels":{"f:team":{}}}}`,
		},
		{
			name:     "pod template label Flux never wrote",
			modified: `{"f:spec":{"f:template":{"f:metadata":{"f:labels":{"f:version":{}}}}}}`,
		},
		{
			name:     "field Flux never wrote, beside the ones it did",
			modified: `{"f:spec":{"f:template":{"f:spec":{"f:serviceAccountName":{}}}}}`,
		},
		{
			name:     "annotation Flux wrote",
			modified: `{"f:metadata":{"f:annotations":{"f:meta.helm.sh/release-name":{}}}}`,
			want:     `{"f:metadata":{"f:annotations":{"f:meta.helm.sh/release-name":{}}}}`,
		},
		{
			name:     "only the key Flux wrote conflicts when both kinds are edited",
			modified: `{"f:metadata":{"f:annotations":{"f:meta.helm.sh/release-name":{},"f:deployment.kubernetes.io/revision":{}}}}`,
			want:     `{"f:metadata":{"f:annotations":{"f:meta.helm.sh/release-name":{}}}}`,
		},
		{
			// The diff records a removed or retyped map as the map path: Flux's
			// keys go with it.
			name:     "the whole map",
			modified: `{"f:metadata":{"f:annotations":{}}}`,
			want: `{"f:metadata":{"f:annotations":{".":{},` +
				`"f:meta.helm.sh/release-name":{},"f:meta.helm.sh/release-namespace":{}}}}`,
		},
		{
			name:     "field of a struct Flux created",
			modified: `{"f:spec":{"f:strategy":{"f:rollingUpdate":{"f:maxSurge":{}}}}}`,
			want:     `{"f:spec":{"f:strategy":{"f:rollingUpdate":{"f:maxSurge":{}}}}}`,
		},
		{
			// Nothing is recorded beneath an atomic field: owning it is owning
			// whatever the diff finds inside.
			name:     "inside a field Flux owns as a whole",
			modified: `{"f:spec":{"f:selector":{"f:matchLabels":{"f:app":{}}}}}`,
			want:     `{"f:spec":{"f:selector":{"f:matchLabels":{"f:app":{}}}}}`,
		},
		{
			name:     "inside an empty struct Flux owns as a whole",
			modified: `{"f:spec":{"f:template":{"f:spec":{"f:securityContext":{"f:runAsUser":{}}}}}}`,
			want:     `{"f:spec":{"f:template":{"f:spec":{"f:securityContext":{"f:runAsUser":{}}}}}}`,
		},
		{
			name:     "keyed list Flux owns members of",
			modified: `{"f:spec":{"f:template":{"f:spec":{"f:containers":{}}}}}`,
			want: `{"f:spec":{"f:template":{"f:spec":{"f:containers":{"k:{\"name\":\"app\"}":` +
				`{".":{},"f:image":{},"f:name":{},"f:resources":{}}}}}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GetConflictingFields(setFromFieldsV1(t, tt.modified), flux)
			want := setFromFieldsV1(t, "{}")
			if tt.want != "" {
				want = setFromFieldsV1(t, tt.want)
			}
			if !got.Equals(want) {
				t.Errorf("GetConflictingFields() = %s, want %s", got, want)
			}
		})
	}
}

func TestHandle_HelmClientSideObject(t *testing.T) {
	// The annotations a controller adds to an object Helm installed without
	// server-side apply: refusing them stalls the object (a claim is never
	// provisioned, a rollout never progresses) while protecting nothing Git
	// declares.
	helmLabels := merged(fluxHelmLabels, map[string]string{"app.kubernetes.io/managed-by": "Helm"})
	helmAnnotations := map[string]string{
		"meta.helm.sh/release-name":      "my-release",
		"meta.helm.sh/release-namespace": "default",
	}
	managedFields := []metav1.ManagedFieldsEntry{{
		Manager:   "helm-controller",
		Operation: metav1.ManagedFieldsOperationUpdate,
		FieldsV1:  metav1.NewFieldsV1(helmClientSideFieldsV1),
	}}
	spec := map[string]interface{}{"replicas": int64(1)}
	base := buildTestJSON(helmLabels, helmAnnotations, managedFields, spec)
	deploymentController := authenticationv1.UserInfo{
		Username: "system:serviceaccount:kube-system:deployment-controller",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:kube-system", "system:authenticated"},
	}

	tests := []struct {
		name   string
		newRaw []byte
		user   authenticationv1.UserInfo
		want   string
	}{
		{
			name: "controller adds its own annotation",
			newRaw: buildTestJSON(helmLabels,
				merged(helmAnnotations, map[string]string{"deployment.kubernetes.io/revision": "1"}), managedFields, spec),
			user: deploymentController, want: ReasonAllowedNoFieldConflict,
		},
		{
			name:   "label Helm never wrote",
			newRaw: buildTestJSON(merged(helmLabels, map[string]string{"team": "a"}), helmAnnotations, managedFields, spec),
			user:   adminUser(), want: ReasonAllowedNoFieldConflict,
		},
		{
			name: "annotation Helm wrote",
			newRaw: buildTestJSON(helmLabels,
				merged(helmAnnotations, map[string]string{"meta.helm.sh/release-name": "other"}), managedFields, spec),
			user: adminUser(), want: ReasonDeniedUpdateFluxManaged,
		},
		{
			name:   "every annotation removed",
			newRaw: buildTestJSON(helmLabels, nil, managedFields, spec),
			user:   adminUser(), want: ReasonDeniedUpdateFluxManaged,
		},
		{
			name: "label Helm wrote",
			newRaw: buildTestJSON(merged(helmLabels, map[string]string{"app.kubernetes.io/managed-by": "me"}),
				helmAnnotations, managedFields, spec),
			user: adminUser(), want: ReasonDeniedUpdateFluxManaged,
		},
		{
			name:   "defaulted field attributed to Helm",
			newRaw: buildTestJSON(helmLabels, helmAnnotations, managedFields, map[string]interface{}{"replicas": int64(5)}),
			user:   adminUser(), want: ReasonDeniedUpdateFluxManaged,
		},
	}
	for _, tt := range tests {
		// The deployment controller writes its revision annotation through
		// `status`; the verdict must not depend on the door.
		for _, sub := range []string{"", "status"} {
			t.Run(tt.name+"/subresource="+sub, func(t *testing.T) {
				req := podUpdate(base, tt.newRaw, tt.user)
				req.SubResource = sub
				if got := recordedDecision(t, newTestHandler(), req); got != tt.want {
					t.Errorf("decision = %q, want %q", got, tt.want)
				}
			})
		}
	}
}
