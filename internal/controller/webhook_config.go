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

// Package controller reconciles the ValidatingWebhookConfiguration managed by
// flux-drift-webhook via server-side apply.
package controller

import (
	"cmp"
	"context"
	"fmt"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kubeevents "k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/pmialon/flux-drift-webhook/internal/config"
	"github.com/pmialon/flux-drift-webhook/internal/metrics"
)

const (
	// eventAction is the events/v1 action attached to every Event: the apiserver
	// rejects events.k8s.io Events without one, and each outcome stems from applying
	// the configuration.
	eventAction = "Apply"

	// certManagerInjectCAAnnotation is the cert-manager cainjector annotation
	// copied onto the VWC when CertManagerInjectCAFrom is configured.
	certManagerInjectCAAnnotation = "cert-manager.io/inject-ca-from"

	defaultWebhookServicePort int32 = 443
	maxReconcileBackoff             = 2 * time.Minute
)

// WebhookConfigReconciler reconciles the ValidatingWebhookConfiguration that
// selects Flux-managed resources, applying it via server-side apply.
//
// The rules are static: one wildcard rule per webhook entry, with the API-group
// exclusions carried by CEL matchConditions. Reconciling is therefore only about
// re-asserting the configuration, not rebuilding it.
type WebhookConfigReconciler struct {
	client.Client
	// Metrics records configuration-update outcomes.
	Metrics *metrics.Metrics
	// EventRecorder emits Kubernetes Events for configuration-update outcomes.
	// It is optional; when nil, no Events are emitted.
	EventRecorder kubeevents.EventRecorder
	// WebhookName is the name of the managed ValidatingWebhookConfiguration.
	// The two webhook entries are derived from it ("kustomize."/"helm." prefixes).
	WebhookName string
	// WebhookNamespace is the namespace of the backing webhook Service.
	WebhookNamespace string
	// FluxNamespace is the namespace hosting Flux controllers. When non-empty
	// and distinct from WebhookNamespace, it is excluded from VWC interception
	// immediately after WebhookNamespace (before ExtraExcludedNamespaces).
	FluxNamespace string
	// WebhookService is the name of the backing webhook Service.
	WebhookService string
	// WebhookServicePort is the port on the backing webhook Service. Zero
	// defaults to 443.
	WebhookServicePort int32
	// WebhookPath is the admission request path served by the webhook.
	WebhookPath string
	// CertManagerInjectCAFrom, when non-empty (e.g. "<ns>/<cert-name>"), is
	// applied as the cert-manager.io/inject-ca-from annotation on the VWC so an
	// out-of-band delete self-heals its caBundle automatically via cainjector.
	CertManagerInjectCAFrom string
	// ResyncInterval is the requeue interval between re-applies.
	ResyncInterval time.Duration
	// FailurePolicy is applied to both webhook entries (--failure-policy).
	// Empty defaults to Ignore — fail open on webhook outage, the safe
	// degradation for a recreated VWC with no caBundle.
	FailurePolicy admissionregistrationv1.FailurePolicyType
	// TimeoutSeconds is applied to both webhook entries (--webhook-timeout).
	// Zero defaults to 3.
	TimeoutSeconds int32
	// ExtraExcludedNamespaces are appended to the built-in namespaceSelector
	// exclusions (--extra-excluded-namespaces), in the given order. The value
	// must match the deployed manifest: the selector list is atomic under SSA,
	// so a mismatch makes the two appliers churn.
	ExtraExcludedNamespaces []string
}

// Reconcile applies the ValidatingWebhookConfiguration via server-side apply
// and requeues after ResyncInterval.
func (r *WebhookConfigReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx).WithValues("webhook", r.WebhookName)

	rules := wildcardRules()

	// SSA merges by webhook entry name, so they must match the deployed manifest.
	// The TypeMeta carries the GVK required by SSA (and by the Event reference).
	vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "admissionregistration.k8s.io/v1",
			Kind:       "ValidatingWebhookConfiguration",
		},
		ObjectMeta: metav1.ObjectMeta{Name: r.WebhookName},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			r.buildWebhookEntry("kustomize."+r.WebhookName, config.KustomizeLabelName, rules),
			r.buildWebhookEntry("helm."+r.WebhookName, config.HelmLabelName, rules),
		},
	}
	if r.CertManagerInjectCAFrom != "" {
		vwc.Annotations = map[string]string{certManagerInjectCAAnnotation: r.CertManagerInjectCAFrom}
	}

	fail := func(action string, err error) (ctrl.Result, error) {
		r.Metrics.RecordConfigUpdate("error")
		r.Metrics.SetConfigSyncSuccess(false)
		r.event(vwc, corev1.EventTypeWarning, "ConfigUpdateFailed", "failed to %s ValidatingWebhookConfiguration: %v", action, err)
		log.Error(err, "failed to "+action+" ValidatingWebhookConfiguration")
		return ctrl.Result{}, err
	}

	// Detect an out-of-band delete so from-scratch recreation is surfaced via a
	// Warning Event, while propagating transient/RBAC Get failures instead of
	// masking them as a normal steady-state apply.
	recreating := false
	existing := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := r.Get(ctx, client.ObjectKey{Name: r.WebhookName}, existing); err != nil {
		if !apierrors.IsNotFound(err) {
			return fail("get", err)
		}
		recreating = true
	}

	// Server-side apply: the VWC is converted to an unstructured apply configuration.
	uns, err := runtime.DefaultUnstructuredConverter.ToUnstructured(vwc)
	if err != nil {
		return fail("convert", err)
	}
	applyConfig := client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: uns})
	if err := r.Apply(ctx, applyConfig, client.ForceOwnership, client.FieldOwner("flux-drift-webhook")); err != nil {
		return fail("apply", err)
	}

	r.Metrics.RecordConfigUpdate("success")
	r.Metrics.SetConfigSyncSuccess(true)

	// Observe whether the applied VWC currently carries a populated caBundle on
	// every webhook entry so operators can alert on silent TLS fail-open windows.
	var applied admissionregistrationv1.ValidatingWebhookConfiguration
	if err := r.Get(ctx, client.ObjectKey{Name: r.WebhookName}, &applied); err == nil {
		r.Metrics.SetCABundleValid(allCABundlesPresent(applied.Webhooks))
	} else {
		r.Metrics.SetCABundleValid(false)
	}

	if recreating {
		if r.CertManagerInjectCAFrom != "" {
			r.event(vwc, corev1.EventTypeWarning, "ConfigRecreated",
				"ValidatingWebhookConfiguration %s was absent and has been recreated with %s=%s; "+
					"admission calls fail open until cert-manager cainjector injects the caBundle",
				r.WebhookName, certManagerInjectCAAnnotation, r.CertManagerInjectCAFrom)
			log.Info("recreated absent ValidatingWebhookConfiguration with cert-manager inject-ca-from annotation",
				"injectCAFrom", r.CertManagerInjectCAFrom)
		} else {
			r.event(vwc, corev1.EventTypeWarning, "ConfigRecreated",
				"ValidatingWebhookConfiguration %s was absent and has been recreated without the cert-manager caBundle annotation; "+
					"admission calls fail TLS (fail-open under failurePolicy Ignore) until the deployment manifest is reapplied", r.WebhookName)
			log.Info("recreated absent ValidatingWebhookConfiguration; reapply the deployment manifest to restore the cert-manager annotation")
		}
	}
	r.event(vwc, corev1.EventTypeNormal, "ConfigUpdated", "updated ValidatingWebhookConfiguration with %d rules", len(rules))
	log.V(1).Info("updated ValidatingWebhookConfiguration", "rulesCount", len(rules))

	return ctrl.Result{RequeueAfter: r.ResyncInterval}, nil
}

// buildWebhookEntry assembles one webhook entry scoped by an objectSelector on
// the given Flux ownership label. Two entries (Kustomization and HelmRelease
// labels) express the OR that a single label selector cannot: the API server
// only sends requests for objects carrying at least one Flux ownership label,
// sparing every unrelated write a webhook round-trip. The selector matches the
// old OR the new object on UPDATE/DELETE, so label stripping cannot dodge
// interception; the in-handler label gate remains as defence in depth.
// The safety-critical fields (failurePolicy, timeoutSeconds, namespaceSelector,
// matchPolicy) are applied here IN ADDITION to being shipped in the deployed
// manifests, with identical values so both SSA appliers converge without churn.
// They must be part of the apply because the controller recreates a deleted VWC
// from scratch: without them the recreated object would get the apiserver
// defaults — failurePolicy Fail, timeout 10s, no namespaceSelector — and, with
// no caBundle, deny every write to every Flux-labelled object cluster-wide.
//
// The cert-manager inject-ca-from annotation is applied only when
// CertManagerInjectCAFrom is explicitly configured (e.g. via
// --cert-manager-inject-ca-from); when unset (such as with a static BYO
// caBundle), failurePolicy Ignore keeps a recreated VWC fail-open until the
// deployment manifest is reapplied, and the ConfigRecreated Warning event makes
// that window observable.
func (r *WebhookConfigReconciler) buildWebhookEntry(
	name, labelKey string, rules []admissionregistrationv1.RuleWithOperations,
) admissionregistrationv1.ValidatingWebhook {
	servicePort := r.WebhookServicePort
	if servicePort <= 0 {
		servicePort = defaultWebhookServicePort
	}
	return admissionregistrationv1.ValidatingWebhook{
		Name:  name,
		Rules: rules,
		ClientConfig: admissionregistrationv1.WebhookClientConfig{
			Service: &admissionregistrationv1.ServiceReference{
				Name:      r.WebhookService,
				Namespace: r.WebhookNamespace,
				Path:      &r.WebhookPath,
				Port:      &servicePort,
			},
		},
		NamespaceSelector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      "kubernetes.io/metadata.name",
					Operator: metav1.LabelSelectorOpNotIn,
					Values:   config.BuildExcludedNamespaces(r.WebhookNamespace, r.FluxNamespace, r.ExtraExcludedNamespaces),
				},
			},
		},
		ObjectSelector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: labelKey, Operator: metav1.LabelSelectorOpExists},
			},
		},
		FailurePolicy:           new(cmp.Or(r.FailurePolicy, admissionregistrationv1.Ignore)),
		MatchPolicy:             new(admissionregistrationv1.Equivalent),
		TimeoutSeconds:          new(cmp.Or(r.TimeoutSeconds, 3)),
		SideEffects:             new(admissionregistrationv1.SideEffectClassNone),
		AdmissionReviewVersions: []string{"v1"},
		MatchConditions:         matchConditions(),
	}
}

// subresourceMetadataExpression keeps the sub-resource requests the rule
// selects out of the webhook unless they change the parent's metadata. Status
// is written constantly (every controller, every HPA sync), almost never
// together with metadata: without this pre-filter each of those writes would
// pay a webhook round-trip for nothing.
//
// request.subResource is absent, not empty, on a main-resource request, and
// reading an absent key is an evaluation error — which failurePolicy Ignore
// turns into "admit without calling the webhook", for every request. Hence
// has() first; the comparison with "" only guards against the API server ever
// serialising the empty value.
const subresourceMetadataExpression = `!has(request.subResource) || request.subResource == "" || ` +
	`(request.operation == "UPDATE" && ` +
	`["labels", "annotations", "ownerReferences", "finalizers"].exists(f, ` +
	`(f in object.metadata ? object.metadata[f] : null) != (f in oldObject.metadata ? oldObject.metadata[f] : null)))`

// matchConditions returns the CEL pre-filters: the API-group exclusions, one
// per entry in config.ExcludedGroups, then the sub-resource filter.
//
// The API server evaluates matchConditions after the rules, namespaceSelector
// and objectSelector, so these only run for objects already carrying a Flux
// ownership label — the cost is negligible and the exclusion is exact. The
// handler does not depend on either: it allows the excluded groups itself and
// evaluates whatever sub-resource update reaches it.
func matchConditions() []admissionregistrationv1.MatchCondition {
	excluded := config.ExcludedGroups()
	conditions := make([]admissionregistrationv1.MatchCondition, 0, len(excluded)+1)
	for _, group := range excluded {
		conditions = append(conditions, admissionregistrationv1.MatchCondition{
			Name:       "exclude-" + group,
			Expression: fmt.Sprintf("request.resource.group != %q", group),
		})
	}
	return append(conditions, admissionregistrationv1.MatchCondition{
		Name:       "subresource-changes-metadata",
		Expression: subresourceMetadataExpression,
	})
}

// wildcardRules returns the single rule the webhook registers: every group,
// version and resource, at every scope, plus the sub-resources of
// config.MetadataSubresources ("*" alone selects no sub-resource). The API-group
// exclusions live in the CEL matchConditions instead of in the rule list.
//
// This replaced a rule per discovered GroupVersion, refreshed on a timer. A CRD
// installed at any moment is now covered immediately rather than after up to a
// refresh interval, and the ValidatingWebhookConfiguration no longer carries a
// rule list that grows with the cluster's API surface.
func wildcardRules() []admissionregistrationv1.RuleWithOperations {
	subresources := config.MetadataSubresources()
	resources := make([]string, 0, 1+len(subresources))
	resources = append(resources, "*")
	for _, sub := range subresources {
		resources = append(resources, "*/"+sub)
	}
	return []admissionregistrationv1.RuleWithOperations{{
		Rule: admissionregistrationv1.Rule{
			APIGroups:   []string{"*"},
			APIVersions: []string{"*"},
			Resources:   resources,
			Scope:       new(admissionregistrationv1.AllScopes),
		},
		Operations: []admissionregistrationv1.OperationType{
			admissionregistrationv1.Create,
			admissionregistrationv1.Update,
			admissionregistrationv1.Delete,
		},
	}}
}

// event emits a Kubernetes Event for obj when an EventRecorder is configured.
// It is a no-op when EventRecorder is nil, so the reconciler stays usable in
// unit tests that omit a recorder.
func (r *WebhookConfigReconciler) event(obj runtime.Object, eventtype, reason, messageFmt string, args ...any) {
	if r.EventRecorder != nil {
		r.EventRecorder.Eventf(obj, nil, eventtype, reason, eventAction, messageFmt, args...)
	}
}

// SetupWithManager registers the reconciler with the manager. It watches only
// the managed ValidatingWebhookConfiguration (by name) and reconciles on
// Create, Delete, and semantic spec/rule Update events while ignoring pure
// metadata or caBundle-only updates (preventing loops with
// cert-manager-cainjector).
func (r *WebhookConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	nameFilter := func(obj client.Object) bool {
		return obj.GetName() == r.WebhookName
	}

	// One reconciliation as soon as the controller runs, whatever the cluster
	// holds: a configuration deleted while no replica was leading raises no
	// event, and nothing else would ever bring it back.
	atStart := make(chan event.GenericEvent, 1)
	atStart <- event.GenericEvent{Object: &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: r.WebhookName},
	}}

	return ctrl.NewControllerManagedBy(mgr).
		Named("webhook-config").
		For(&admissionregistrationv1.ValidatingWebhookConfiguration{}).
		WatchesRawSource(source.Channel(atStart, &handler.EnqueueRequestForObject{})).
		WithOptions(ctrlcontroller.Options{
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](
				time.Second,
				maxReconcileBackoff,
			),
		}).
		WithEventFilter(predicate.Funcs{
			CreateFunc: func(e event.CreateEvent) bool {
				return nameFilter(e.Object)
			},
			UpdateFunc: func(e event.UpdateEvent) bool {
				return vwcNeedsReconcile(e.ObjectOld, e.ObjectNew, r.WebhookName, r.CertManagerInjectCAFrom)
			},
			DeleteFunc: func(e event.DeleteEvent) bool {
				return nameFilter(e.Object)
			},
		}).
		Complete(r)
}

// vwcNeedsReconcile reports whether an Update event on the managed VWC altered
// any semantic webhook field (rules, selectors, failurePolicy, timeout, service,
// matchConditions) or removed/changed the managed cert-manager annotation.
// Updates that touch only metadata (resourceVersion, managedFields) or
// clientConfig.caBundle (cert-manager-cainjector) return false so no reconcile
// loop can occur.
func vwcNeedsReconcile(oldObj, newObj client.Object, webhookName, expectedInjectCAFrom string) bool {
	if newObj == nil || newObj.GetName() != webhookName {
		return false
	}
	oldVWC, okOld := oldObj.(*admissionregistrationv1.ValidatingWebhookConfiguration)
	newVWC, okNew := newObj.(*admissionregistrationv1.ValidatingWebhookConfiguration)
	if !okOld || !okNew {
		return false
	}
	if expectedInjectCAFrom != "" {
		if newVWC.Annotations[certManagerInjectCAAnnotation] != expectedInjectCAFrom {
			return true
		}
	}
	return !apiequality.Semantic.DeepEqual(stripCABundles(oldVWC.Webhooks), stripCABundles(newVWC.Webhooks))
}

func stripCABundles(webhooks []admissionregistrationv1.ValidatingWebhook) []admissionregistrationv1.ValidatingWebhook {
	if len(webhooks) == 0 {
		return nil
	}
	out := make([]admissionregistrationv1.ValidatingWebhook, len(webhooks))
	for i := range webhooks {
		webhooks[i].DeepCopyInto(&out[i])
		out[i].ClientConfig.CABundle = nil
	}
	return out
}

func allCABundlesPresent(webhooks []admissionregistrationv1.ValidatingWebhook) bool {
	if len(webhooks) == 0 {
		return false
	}
	for i := range webhooks {
		if len(webhooks[i].ClientConfig.CABundle) == 0 {
			return false
		}
	}
	return true
}
