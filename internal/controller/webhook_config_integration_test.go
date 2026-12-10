//go:build integration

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

package controller

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	"github.com/go-logr/logr/testr"
	"github.com/prometheus/client_golang/prometheus"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/pmialon/flux-drift-webhook/internal/config"
	"github.com/pmialon/flux-drift-webhook/internal/metrics"
)

// itWebhookName is a domain with ≥3 segments so the derived webhook entry names
// ("kustomize."/"helm."+itWebhookName) pass apiserver validation.
const itWebhookName = "flux-drift-webhook-it.fluxcd.io"

// newReconciler builds a reconciler wired like production (cmd/webhook/main.go),
// against the cacheless k8sClient.
func newReconciler(t *testing.T, rec events.EventRecorder) *WebhookConfigReconciler {
	t.Helper()
	return &WebhookConfigReconciler{
		Client:           k8sClient,
		Metrics:          metrics.NewMetricsWithRegistry(prometheus.NewRegistry()),
		EventRecorder:    rec,
		WebhookName:      itWebhookName,
		WebhookNamespace: "flux-system",
		WebhookService:   "flux-drift-webhook",
		WebhookPath:      config.WebhookPath,
		ResyncInterval:   5 * time.Minute,
	}
}

// seedVWC pre-creates the empty ValidatingWebhookConfiguration the reconciler
// applies into, and registers its deletion as test cleanup.
func seedVWC(t *testing.T, g *WithT) {
	t.Helper()
	vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: itWebhookName},
	}
	g.Expect(k8sClient.Create(context.Background(), vwc)).To(Succeed())
	t.Cleanup(func() {
		g.Expect(client.IgnoreNotFound(
			k8sClient.Delete(context.Background(), vwc))).To(Succeed())
	})
}

// TestIntegration_Reconcile_SSA exercises the Server-Side Apply path against a
// live apiserver — the field-management semantics and apiserver defaulting the
// fake client cannot reproduce.
func TestIntegration_Reconcile_SSA(t *testing.T) {
	g := NewWithT(t)
	// Reconcile reads its logger from the context (ctrl.LoggerFrom).
	ctx := ctrl.LoggerInto(context.Background(), testr.New(t))
	seedVWC(t, g)

	rec := events.NewFakeRecorder(16)
	r := newReconciler(t, rec)

	res, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: itWebhookName},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(5 * time.Minute))

	var got admissionregistrationv1.ValidatingWebhookConfiguration
	g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: itWebhookName}, &got)).To(Succeed())

	// Two entries: one per Flux ownership label (kustomize/helm objectSelector).
	g.Expect(got.Webhooks).To(HaveLen(2))
	wh := got.Webhooks[0]

	// Each entry pre-filters on a Flux ownership label at the apiserver.
	for _, entry := range got.Webhooks {
		g.Expect(entry.ObjectSelector).NotTo(BeNil(), "entry %s must carry an objectSelector", entry.Name)
		g.Expect(entry.ObjectSelector.MatchExpressions).To(HaveLen(1))
	}

	// One wildcard rule, accepted and kept by the apiserver.
	g.Expect(wh.Rules).To(HaveLen(1))
	g.Expect(ruleGroups(wh.Rules)).To(Equal([]string{"*"}))

	// Cluster-scoped objects are protected too: the apiserver kept the explicit
	// AllScopes rather than defaulting it away.
	g.Expect(wh.Rules[0].Scope).NotTo(BeNil())
	g.Expect(*wh.Rules[0].Scope).To(Equal(admissionregistrationv1.AllScopes))

	// Real SSA field management: the apiserver recorded our FieldOwner as an
	// Apply entry in managedFields. The fake client never populates this.
	g.Expect(hasApplyManager(got.ManagedFields, "flux-drift-webhook")).To(BeTrue(),
		"expected an Apply managedFields entry for fieldManager flux-drift-webhook")

	// The safety-critical fields are applied (not left to apiserver defaulting)
	// and survive the round-trip on both entries: a from-scratch recreation
	// must never end up with failurePolicy Fail / timeout 10s / no
	// namespaceSelector, which would fail closed cluster-wide without a
	// caBundle.
	for _, entry := range got.Webhooks {
		g.Expect(entry.FailurePolicy).To(HaveValue(Equal(admissionregistrationv1.Ignore)), "entry %s", entry.Name)
		g.Expect(entry.TimeoutSeconds).To(HaveValue(Equal(int32(3))), "entry %s", entry.Name)
		g.Expect(entry.MatchPolicy).To(HaveValue(Equal(admissionregistrationv1.Equivalent)), "entry %s", entry.Name)
		g.Expect(entry.NamespaceSelector).NotTo(BeNil(), "entry %s must carry a namespaceSelector", entry.Name)
		g.Expect(entry.NamespaceSelector.MatchExpressions).To(HaveLen(1), "entry %s", entry.Name)
		g.Expect(entry.NamespaceSelector.MatchExpressions[0].Values).To(
			Equal([]string{"kube-system", "kube-public", "kube-node-lease", "flux-system"}), "entry %s", entry.Name)
	}

	// A Normal ConfigUpdated event was emitted (Phase 3 event recorder).
	g.Eventually(rec.Events).Should(Receive(ContainSubstring("Normal ConfigUpdated")))
}

// TestIntegration_Reconcile_FromScratchRecreation exercises the recovery path
// after an out-of-band `kubectl delete vwc`: the reconciler recreates the
// object with the fail-open safety defaults (the apiserver would otherwise
// default failurePolicy to Fail — a cluster-wide lockout with no caBundle) and
// emits a Warning so the degraded window is observable.
func TestIntegration_Reconcile_FromScratchRecreation(t *testing.T) {
	g := NewWithT(t)
	ctx := ctrl.LoggerInto(context.Background(), testr.New(t))
	// Deliberately NOT seeded: the VWC does not exist yet.
	t.Cleanup(func() {
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: itWebhookName},
		}
		g.Expect(client.IgnoreNotFound(k8sClient.Delete(context.Background(), vwc))).To(Succeed())
	})

	rec := events.NewFakeRecorder(16)
	r := newReconciler(t, rec)

	_, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: itWebhookName},
	})
	g.Expect(err).NotTo(HaveOccurred())

	g.Eventually(rec.Events).Should(Receive(ContainSubstring("Warning ConfigRecreated")))

	var got admissionregistrationv1.ValidatingWebhookConfiguration
	g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: itWebhookName}, &got)).To(Succeed())
	for _, entry := range got.Webhooks {
		g.Expect(entry.FailurePolicy).To(HaveValue(Equal(admissionregistrationv1.Ignore)),
			"recreated entry %s must fail open", entry.Name)
		g.Expect(entry.NamespaceSelector).NotTo(BeNil(),
			"recreated entry %s must keep system namespaces exempt", entry.Name)
	}

	// Second pass: the VWC now exists, so no further recreation warning.
	_, err = r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: itWebhookName},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Eventually(rec.Events).Should(Receive(ContainSubstring("Normal ConfigUpdated")))
	g.Consistently(rec.Events).ShouldNot(Receive(ContainSubstring("ConfigRecreated")))
}

// TestIntegration_Reconcile_ForceOwnershipIdempotent proves the SSA path is
// idempotent under a real apiserver: a second Apply with ForceOwnership does
// not raise a field-manager conflict (the fake client cannot surface conflicts).
func TestIntegration_Reconcile_ForceOwnershipIdempotent(t *testing.T) {
	g := NewWithT(t)
	ctx := ctrl.LoggerInto(context.Background(), testr.New(t))
	seedVWC(t, g)

	r := newReconciler(t, nil) // EventRecorder nil -> event() is a no-op.

	for i := 0; i < 2; i++ {
		_, err := r.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: itWebhookName},
		})
		g.Expect(err).NotTo(HaveOccurred(), "Reconcile pass %d", i+1)
	}

	var got admissionregistrationv1.ValidatingWebhookConfiguration
	g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: itWebhookName}, &got)).To(Succeed())
	g.Expect(got.Webhooks).To(HaveLen(2))
	g.Expect(got.Webhooks[0].Rules).NotTo(BeEmpty())
}

// ruleGroups flattens the API groups referenced by the webhook rules.
func ruleGroups(rules []admissionregistrationv1.RuleWithOperations) []string {
	out := make([]string, 0, len(rules))
	for _, rule := range rules {
		out = append(out, rule.APIGroups...)
	}
	return out
}

// hasApplyManager reports whether managedFields contains an Apply-operation
// entry owned by manager.
func hasApplyManager(fields []metav1.ManagedFieldsEntry, manager string) bool {
	for _, f := range fields {
		if f.Manager == manager && f.Operation == metav1.ManagedFieldsOperationApply {
			return true
		}
	}
	return false
}

// TestIntegration_Reconcile_MatchConditionsAccepted is the only place the CEL
// expressions are actually validated. The apiserver compiles matchConditions
// when the ValidatingWebhookConfiguration is written and rejects malformed ones,
// so a typo or a wrong variable name (request.resource vs request.kind, ...)
// fails here and nowhere else — the unit tests run against a fake client that
// stores whatever string it is given.
func TestIntegration_Reconcile_MatchConditionsAccepted(t *testing.T) {
	g := NewWithT(t)
	ctx := ctrl.LoggerInto(context.Background(), testr.New(t))
	seedVWC(t, g)

	r := newReconciler(t, nil)

	_, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: itWebhookName},
	})
	g.Expect(err).NotTo(HaveOccurred(), "the apiserver rejected the generated matchConditions")

	var got admissionregistrationv1.ValidatingWebhookConfiguration
	g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: itWebhookName}, &got)).To(Succeed())
	g.Expect(got.Webhooks).To(HaveLen(2))

	excluded := config.ExcludedGroups()
	for _, entry := range got.Webhooks {
		// A single wildcard rule replaces the per-GroupVersion list.
		g.Expect(entry.Rules).To(HaveLen(1), "entry %s", entry.Name)
		g.Expect(entry.Rules[0].APIGroups).To(Equal([]string{"*"}), "entry %s", entry.Name)
		g.Expect(entry.Rules[0].APIVersions).To(Equal([]string{"*"}), "entry %s", entry.Name)
		g.Expect(entry.Rules[0].Resources).To(Equal([]string{"*", "*/status", "*/finalize"}), "entry %s", entry.Name)
		g.Expect(entry.Rules[0].Scope).NotTo(BeNil(), "entry %s", entry.Name)
		g.Expect(*entry.Rules[0].Scope).To(Equal(admissionregistrationv1.AllScopes), "entry %s", entry.Name)

		// The exclusions survived the round-trip. If the apiserver had pruned
		// them, the wildcard rule would cover the webhook's own configuration.
		g.Expect(entry.MatchConditions).To(HaveLen(len(excluded)+1), "entry %s", entry.Name)
		for i, group := range excluded {
			g.Expect(entry.MatchConditions[i].Expression).To(ContainSubstring(group), "entry %s", entry.Name)
		}
		// So did the sub-resource filter: without it every status write on a
		// Flux-labelled object would be sent to the webhook.
		g.Expect(entry.MatchConditions[len(excluded)].Expression).To(Equal(subresourceMetadataExpression), "entry %s", entry.Name)
	}
}

// TestIntegration_Reconcile_MatchConditionsIdempotent guards the repeated-apply
// path: matchConditions are an atomic list keyed by name, so a second Apply must
// not duplicate or drop them.
func TestIntegration_Reconcile_MatchConditionsIdempotent(t *testing.T) {
	g := NewWithT(t)
	ctx := ctrl.LoggerInto(context.Background(), testr.New(t))
	seedVWC(t, g)

	r := newReconciler(t, nil)

	for i := 0; i < 2; i++ {
		_, err := r.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: itWebhookName},
		})
		g.Expect(err).NotTo(HaveOccurred(), "Reconcile pass %d", i+1)
	}

	var got admissionregistrationv1.ValidatingWebhookConfiguration
	g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: itWebhookName}, &got)).To(Succeed())
	for _, entry := range got.Webhooks {
		g.Expect(entry.Rules).To(HaveLen(1), "entry %s", entry.Name)
		g.Expect(entry.MatchConditions).To(HaveLen(len(matchConditions())), "entry %s", entry.Name)
	}
}

func TestIntegration_Reconcile_CertManagerAnnotationAndServicePort(t *testing.T) {
	g := NewWithT(t)
	ctx := ctrl.LoggerInto(context.Background(), testr.New(t))
	seedVWC(t, g)

	r := newReconciler(t, nil)
	r.WebhookServicePort = 8443
	r.CertManagerInjectCAFrom = "flux-system/flux-drift-webhook"

	_, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: itWebhookName},
	})
	g.Expect(err).NotTo(HaveOccurred())

	var got admissionregistrationv1.ValidatingWebhookConfiguration
	g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: itWebhookName}, &got)).To(Succeed())
	g.Expect(got.Annotations).To(HaveKeyWithValue("cert-manager.io/inject-ca-from", "flux-system/flux-drift-webhook"))
	for _, entry := range got.Webhooks {
		g.Expect(entry.ClientConfig.Service).NotTo(BeNil())
		g.Expect(entry.ClientConfig.Service.Port).To(HaveValue(Equal(int32(8443))))
	}
}
