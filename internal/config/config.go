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

// Package config defines shared constants, default identities, and namespace
// exclusion rules used by the admission handler and VWC controller.
package config

import (
	"slices"
	"time"
)

const (
	// WebhookName is the default ValidatingWebhookConfiguration name.
	WebhookName = "flux-drift-webhook.fluxcd.io"
	// WebhookPath is the HTTP path serving AdmissionReview requests.
	WebhookPath = "/validate"
	// DefaultWebhookPort is the default TLS port for the admission webhook server.
	DefaultWebhookPort = 9443
	// DefaultCertDir is the default directory containing TLS cert/key files.
	DefaultCertDir = "/certs"

	// KustomizeLabelName is the Flux label naming the owning Kustomization.
	KustomizeLabelName = "kustomize.toolkit.fluxcd.io/name"
	// KustomizeLabelNamespace is the Flux label naming the owning Kustomization's namespace.
	KustomizeLabelNamespace = "kustomize.toolkit.fluxcd.io/namespace"
	// HelmLabelName is the Flux label naming the owning HelmRelease.
	HelmLabelName = "helm.toolkit.fluxcd.io/name"
	// HelmLabelNamespace is the Flux label naming the owning HelmRelease's namespace.
	HelmLabelNamespace = "helm.toolkit.fluxcd.io/namespace"

	// BypassAnnotation is the opt-out annotation that waives drift prevention when
	// already present on the existing object.
	BypassAnnotation = "fluxcd.io/drift-prevention-bypass"
	// BypassValue is the annotation value that activates BypassAnnotation.
	BypassValue = "disabled"

	// KustomizeReconcileAnnotation set to "disabled" makes kustomize-controller
	// skip the object entirely; drift prevention on such an object would be
	// incoherent (Flux neither corrects nor reapplies it).
	KustomizeReconcileAnnotation = "kustomize.toolkit.fluxcd.io/reconcile"
	// ReconcileDisabledValue is the value that disables Flux reconciliation on
	// KustomizeReconcileAnnotation.
	ReconcileDisabledValue = "disabled"

	// FluxNamespaceDefault is the default namespace hosting Flux controllers.
	FluxNamespaceDefault = "flux-system"

	// DefaultVWCResyncInterval is how often the ValidatingWebhookConfiguration
	// is re-applied. The rules are static, so this only re-asserts ownership
	// after an out-of-band edit (Update events are filtered to avoid a loop
	// with cert-manager-cainjector).
	DefaultVWCResyncInterval = 5 * time.Minute

	// DefaultShutdownDelay is the grace period between marking /readyz unready on
	// SIGTERM and cancelling the manager context so in-flight requests drain.
	DefaultShutdownDelay = 3 * time.Second

	// ExcludedGroupAdmission is excluded from the webhook rules (CEL
	// matchConditions) and refused by the handler, so the webhook can never guard
	// its own configuration.
	ExcludedGroupAdmission = "admissionregistration.k8s.io"
)

// fluxReconcilerServiceAccounts are the impersonation service accounts used by
// Flux in multi-tenant mode. Kustomizations reconcile tenant resources by
// impersonating these SAs in the tenant namespace, so they are recognised as
// owning Flux controllers — but only in the owning Kustomization/HelmRelease's
// namespace (the namespace carried by the object's Flux labels); accepting the
// name in any namespace would let a SA called "flux-reconciler" in an
// attacker-controlled namespace bypass drift prevention.
var fluxReconcilerServiceAccounts = []string{
	"flux-reconciler",
}

// defaultSystemControllerServiceAccounts are Kubernetes control-plane
// controllers that legitimately act on Flux-labelled objects as part of normal
// cluster lifecycle:
//   - on CREATE they create objects that inherit a parent's Flux labels (e.g.
//     the endpoints/endpointslice controllers copy a Service's labels onto its
//     Endpoints/EndpointSlice);
//   - on DELETE they remove Flux-applied objects (the garbage collector during
//     cascade deletion; the TTL-after-finished and CronJob controllers cleaning
//     up completed Jobs).
//
// Entries are "namespace:name" service-account shorthands, or full usernames
// for non-SA component identities (reserved "system:" names). Operators can
// extend the list via --system-controller-sas without rebuilding the operator.
// Consulted by IsSystemController on both CREATE and DELETE.
var defaultSystemControllerServiceAccounts = []string{
	"kube-system:generic-garbage-collector",
	"kube-system:namespace-controller",
	"kube-system:endpoint-controller",
	"kube-system:endpointslice-controller",
	"kube-system:endpointslicemirroring-controller",
	"kube-system:ttl-after-finished-controller",
	"kube-system:cronjob-controller",
	// Pods of a gone or tainted node: without these a Flux-applied bare Pod
	// outlives its node.
	"kube-system:pod-garbage-collector",
	"kube-system:node-controller",
	// The apiserver's CRD finalizer (customresourcecleanup) deletes all
	// instances of a deleted CRD as system:apiserver; without this, a
	// Flux-pruned CRD wedges in Terminating.
	"system:apiserver",
	// KCM runs every controller under this single identity when started
	// without --use-service-account-credentials.
	"system:kube-controller-manager",
}

var excludedGroups = []string{
	ExcludedGroupAdmission,
}

// metadataSubresources are the sub-resources through which the API server
// persists metadata written on the parent object of a built-in kind: it resets
// the spec there and nothing else, so labels, annotations, ownerReferences and
// finalizers can be rewritten without a request on the main resource. Custom
// resources are not affected (their status strategy keeps the stored metadata)
// and neither is scale.
var metadataSubresources = []string{
	"status",
	"finalize",
}

// FluxReconcilerServiceAccounts returns a copy of the impersonation service
// accounts used by Flux in multi-tenant mode.
func FluxReconcilerServiceAccounts() []string { return slices.Clone(fluxReconcilerServiceAccounts) }

// BuildExcludedNamespaces returns the effective list of namespaces excluded
// from webhook interception: the control-plane trio (kube-system, kube-public,
// kube-node-lease), followed by webhookNamespace, fluxNamespace and the extras,
// in that order, skipping empty and already-present entries. Keeping a single
// shared implementation guarantees that the ValidatingWebhookConfiguration
// namespaceSelector and the in-handler filter always agree.
func BuildExcludedNamespaces(webhookNamespace, fluxNamespace string, extras []string) []string {
	excluded := []string{"kube-system", "kube-public", "kube-node-lease"}
	for _, ns := range append([]string{webhookNamespace, fluxNamespace}, extras...) {
		if ns != "" && !slices.Contains(excluded, ns) {
			excluded = append(excluded, ns)
		}
	}
	return excluded
}

// ExcludedGroups returns a copy of the API groups excluded from the webhook rules.
func ExcludedGroups() []string { return slices.Clone(excludedGroups) }

// MetadataSubresources returns a copy of the sub-resources the webhook guards
// because the parent object's metadata can be rewritten through them.
func MetadataSubresources() []string { return slices.Clone(metadataSubresources) }

// DefaultSystemControllerServiceAccounts returns a copy of the built-in
// control-plane service accounts allowed to create Flux-labelled derived
// resources and delete Flux-applied resources during normal cluster lifecycle.
func DefaultSystemControllerServiceAccounts() []string {
	return slices.Clone(defaultSystemControllerServiceAccounts)
}
