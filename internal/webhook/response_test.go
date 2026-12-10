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

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	requestsMetric = "flux_drift_webhook_requests_total"
	denialsMetric  = "flux_drift_webhook_denials_total"
	latencyMetric  = "flux_drift_webhook_latency_seconds"
)

// imageDrift is the canonical refused request: a human changing the image of a
// Deployment whose containers Flux declares.
func imageDrift() admission.Request {
	return deploymentUpdateRequest(
		deploymentJSON(fluxKustomizeLabels, realisticDeploymentManagedFields(), "nginx:1.0", 1),
		deploymentJSON(fluxKustomizeLabels, realisticDeploymentManagedFields(), "nginx:2.0", 1))
}

// undecodableMetadata is an UPDATE whose metadata no decision can be based on.
func undecodableMetadata() admission.Request {
	raw := []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"test-pod","labels":["not","a","map"]}}`)
	req := createAdmissionRequest(admissionv1.Update, runtime.RawExtension{Raw: raw}, "default", "test-pod")
	req.OldObject = runtime.RawExtension{Raw: raw}
	req.UserInfo = adminUser()
	return req
}

func TestHandle_OnlyActualDryRunsAreExempted(t *testing.T) {
	// --allow-dry-run exists for `kubectl diff` and `flux diff`. The API server
	// sends dryRun on every request — false for the ones it will persist — so
	// the field being set means nothing: those are refused and counted whatever
	// the flag says.
	yes, no := true, false
	tests := []struct {
		name        string
		allowDryRun bool
		dryRun      *bool
		wantAllowed bool
		wantDenials float64
	}{
		{name: "persisted request, flag off", wantDenials: 1},
		{name: "persisted request, flag on", allowDryRun: true, wantDenials: 1},
		{name: "explicit dryRun=false, flag on", allowDryRun: true, dryRun: &no, wantDenials: 1},
		{name: "dry-run, flag off", dryRun: &yes},
		{name: "dry-run, flag on", allowDryRun: true, dryRun: &yes, wantAllowed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestHandler()
			handler.AllowDryRun = tt.allowDryRun
			reg := instrumented(handler)
			req := imageDrift()
			req.DryRun = tt.dryRun

			resp := handler.Handle(context.Background(), req)

			if resp.Allowed != tt.wantAllowed {
				t.Errorf("allowed = %v, want %v (%s)", resp.Allowed, tt.wantAllowed, resp.Result.Message)
			}
			labels := map[string]string{"operation": "UPDATE", "kind": "Deployment"}
			if got := seriesCount(t, reg, denialsMetric, labels); got != tt.wantDenials {
				t.Errorf("%s%v = %v, want %v", denialsMetric, labels, got, tt.wantDenials)
			}
			// Dry-run or not, the decision itself is always visible.
			decision := map[string]string{"operation": "UPDATE", "decision": ReasonDeniedUpdateFluxManaged}
			if got := seriesCount(t, reg, requestsMetric, decision); got != 1 {
				t.Errorf("%s%v = %v, want 1", requestsMetric, decision, got)
			}
		})
	}
}

func TestHandle_AuditOnlyRewritesDenialsOnly(t *testing.T) {
	t.Run("an allowed request is answered as in enforce mode", func(t *testing.T) {
		// Warnings on every admitted write would train users to ignore them.
		inherited := podDelete(buildTestJSON(fluxKustomizeLabels, nil, nil, nil), adminUser())
		enforce := newTestHandler()
		audit := newTestHandler()
		audit.AuditOnly = true

		want := enforce.Handle(context.Background(), inherited)
		got := audit.Handle(context.Background(), inherited)

		if !got.Allowed || len(got.Warnings) != 0 || got.Result.Message != want.Result.Message {
			t.Errorf("audit-only answer = allowed %v, warnings %v, message %q; want the enforce answer %q without warnings",
				got.Allowed, got.Warnings, got.Result.Message, want.Result.Message)
		}
	})

	t.Run("a would-deny is admitted, announced and counted", func(t *testing.T) {
		// An audit rollout decides when to enforce from these numbers: every
		// would-deny has to show up in them, the fail-closed ones included.
		tests := []struct {
			name   string
			req    admission.Request
			kind   string
			reason string
		}{
			{"drift", imageDrift(), "Deployment", ReasonDeniedUpdateFluxManaged},
			{"undecodable metadata", undecodableMetadata(), "Pod", ReasonDeniedMetadataError},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				handler := newTestHandler()
				handler.AuditOnly = true
				reg := instrumented(handler)

				resp := handler.Handle(context.Background(), tt.req)

				if !resp.Allowed || !strings.HasPrefix(resp.Result.Message, "audit-only: ") || len(resp.Warnings) != 2 {
					t.Errorf("answer = allowed %v, message %q, warnings %v; want an audit-only admission with 2 warnings",
						resp.Allowed, resp.Result.Message, resp.Warnings)
				}
				decision := map[string]string{"operation": "UPDATE", "decision": tt.reason}
				if got := seriesCount(t, reg, requestsMetric, decision); got != 1 {
					t.Errorf("%s%v = %v, want 1", requestsMetric, decision, got)
				}
				denial := map[string]string{"operation": "UPDATE", "kind": tt.kind}
				if got := seriesCount(t, reg, denialsMetric, denial); got != 1 {
					t.Errorf("%s%v = %v, want 1", denialsMetric, denial, got)
				}
			})
		}
	})
}

func TestHandle_UndecodableMetadataDenied(t *testing.T) {
	// Labels that cannot be read must not be taken for absent labels: "not
	// managed by Flux" is the one verdict that skips every check.
	managed := buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), nil)
	shapes := map[string]string{
		"metadata is not an object": `{"apiVersion":"v1","kind":"Pod","metadata":"oops"}`,
		"labels is not a map":       `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"test-pod","labels":["a"]}}`,
		"label value is not text":   `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"test-pod","labels":{"app":1}}}`,
	}
	for name, raw := range shapes {
		bad := []byte(raw)
		requests := map[string]admission.Request{
			"CREATE":                      podCreate(bad, adminUser()),
			"UPDATE, object":              podUpdate(managed, bad, adminUser()),
			"UPDATE, pre-request object":  podUpdate(bad, managed, adminUser()),
			"DELETE, pre-request object":  podDelete(bad, adminUser()),
			"UPDATE through status":       withSubResource(podUpdate(bad, managed, adminUser()), "status"),
			"UPDATE by a Flux controller": podUpdate(bad, managed, fluxControllerUserInfo),
		}
		for op, req := range requests {
			t.Run(name+"/"+op, func(t *testing.T) {
				if got := recordedDecision(t, newTestHandler(), req); got != ReasonDeniedMetadataError {
					t.Errorf("decision = %q, want %q", got, ReasonDeniedMetadataError)
				}
			})
		}
	}
}

func withSubResource(req admission.Request, subResource string) admission.Request {
	req.SubResource = subResource
	return req
}

func TestHandle_LatencyObservedOncePerEvaluatedRequest(t *testing.T) {
	// The latency histogram is what shows lookups creeping towards the API
	// server's timeout, past which failurePolicy: Ignore admits unevaluated.
	handler := newTestHandler()
	reg := instrumented(handler)

	handler.Handle(context.Background(), imageDrift())

	labels := map[string]string{"operation": "UPDATE"}
	if got := seriesCount(t, reg, latencyMetric, labels); got != 1 {
		t.Errorf("%s%v sample count = %v, want 1", latencyMetric, labels, got)
	}
}
