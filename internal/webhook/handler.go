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

// Package webhook implements the validating admission handler, SSA field diff
// engine, drift-ignore matcher, identity checks, and cache transforms for
// flux-drift-webhook.
package webhook

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	sigsjson "sigs.k8s.io/json"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	"github.com/pmialon/flux-drift-webhook/internal/config"
	"github.com/pmialon/flux-drift-webhook/internal/metrics"
)

// DefaultNamespaceFetchTimeout is the default timeout for namespace label
// lookups used by the optional namespace filter.
const DefaultNamespaceFetchTimeout = 2 * time.Second

// DriftPreventionHandler is the admission webhook handler that prevents manual
// drift on Flux-managed resources.
type DriftPreventionHandler struct {
	Log                   logr.Logger
	FluxNamespace         string
	AuditOnly             bool
	Metrics               *metrics.Metrics
	NamespaceLabel        string        // Optional: filter by namespace label key
	NamespaceLabelValue   string        // Optional: filter by namespace label value
	NamespaceFetchTimeout time.Duration // Timeout for namespace label lookups (default: 2s)
	Client                client.Client
	// SystemControllerSAs is the effective allow-list of "namespace:name"
	// control-plane service accounts permitted to CREATE resources that merely
	// inherit a parent's Flux labels (e.g. the endpoints/endpointslice
	// controllers) and to DELETE Flux-applied resources as part of normal
	// cluster lifecycle (garbage collection, Job TTL/CronJob cleanup). See
	// IsSystemController.
	SystemControllerSAs []string
	// ReconcilerFallbackSAs lists service account names accepted in the owning
	// Kustomization/HelmRelease namespace when the owner cannot be read or sets
	// no .spec.serviceAccountName. When nil, defaults to
	// config.FluxReconcilerServiceAccounts(); set to a non-nil empty slice
	// ([]string{}) to disable the fallback entirely.
	ReconcilerFallbackSAs []string
	// ExcludedNamespaces lists namespaces skipped by the admission handler
	// (aligned with the VWC namespaceSelector built by
	// config.BuildExcludedNamespaces). When empty, falls back to
	// config.ExcludedNamespaces().
	ExcludedNamespaces []string
	// AllowDryRun allows server-side dry-run requests (e.g. kubectl diff /
	// flux diff) with warnings instead of blocking them when true. Default
	// false preserves fail-closed enforce behaviour on dry-run previews while
	// still suppressing denial/conflict alert counters on dry-run requests.
	AllowDryRun bool
}

func isDryRun(req admission.Request) bool {
	return req.DryRun != nil && *req.DryRun
}

// Handle evaluates an admission request and allows or denies it according to
// the drift-prevention rules. It implements the controller-runtime
// admission.Handler interface.
func (h *DriftPreventionHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	log := h.Log.WithValues(
		"operation", req.Operation,
		"namespace", req.Namespace,
		"name", req.Name,
		"kind", req.Kind.Kind,
		"user", req.UserInfo.Username,
		"dryRun", isDryRun(req),
	)

	// Sub-resource requests (status, scale, ...) do not carry the parent object
	// required for drift evaluation, and our VWC rules (Resources: ["*"]) do not
	// select them. Allow defensively in case the rules ever change.
	if req.SubResource != "" {
		h.Metrics.RecordRequest(string(req.Operation), ReasonAllowedSubresource)
		return admission.Allowed("subresource not subject to drift prevention")
	}

	// Never guard the admission API itself. The VWC rules already exclude that
	// group, so this changes no behaviour today — it exists so a
	// mis-scoped VWC can never lock the webhook out of its own configuration.
	// Denying a write to a Flux-applied ValidatingWebhookConfiguration would be
	// unrecoverable: repairing it means updating the very object the webhook is
	// now refusing to let anyone update.
	if slices.Contains(config.ExcludedGroups(), req.Resource.Group) {
		h.Metrics.RecordRequest(string(req.Operation), ReasonAllowedExcludedGroup)
		return admission.Allowed("API group excluded from drift prevention")
	}

	timer := h.Metrics.StartTimer(string(req.Operation))
	defer timer.ObserveDuration()

	if shouldSkip, resp := h.checkNamespaceScope(ctx, req, log); shouldSkip {
		return resp
	}

	objMeta, oldObjMeta, err := h.extractRequestMetadata(req)
	if err != nil {
		// Through buildResponse like every other fail-closed path: honoured in
		// audit-only mode and visible in the metrics — a hard deny that skips
		// both would violate the audit contract exactly when a rollout is
		// watching for 100% of the would-denies.
		log.Error(err, "failed to extract metadata")
		return h.buildResponse(req, decisionResult{false, ReasonDeniedMetadataError,
			"failed to extract metadata from request"}, log)
	}

	var fluxInfo FluxManagementInfo
	if req.Operation == admissionv1.Update {
		// On UPDATE, pre-request labels are authoritative: a request may strip
		// or swap Flux ownership labels in the same payload, so the existing
		// owner must be resolved first. Only fall back to the new labels when
		// the existing object was unmanaged (initial adoption).
		fluxInfo = GetFluxManagementInfo(oldObjMeta.Labels)
		if !fluxInfo.IsManaged {
			fluxInfo = GetFluxManagementInfo(objMeta.Labels)
		}
	} else {
		fluxInfo = GetFluxManagementInfo(objMeta.Labels)
	}
	if !fluxInfo.IsManaged {
		h.Metrics.RecordRequest(string(req.Operation), ReasonAllowedNotManaged)
		return admission.Allowed("not managed by Flux")
	}

	log = log.WithValues("managedBy", fluxInfo.ManagedBy, "controller", fluxInfo.ControllerName)
	decision := h.checkBypass(ctx, req, objMeta, oldObjMeta, fluxInfo, log)

	return h.buildResponse(req, decision, log)
}

func (h *DriftPreventionHandler) checkNamespaceScope(
	ctx context.Context, req admission.Request, log logr.Logger,
) (skip bool, resp admission.Response) {
	// When creating a Namespace object, the API server sets req.Namespace to
	// the new namespace's own name, which does not exist in the cluster cache
	// yet. Evaluate exclusions and any --namespace-label filter directly
	// against the request payload instead of querying the cache.
	if req.Operation == admissionv1.Create && req.Kind.Group == "" && req.Kind.Kind == kindNamespace {
		nsName := cmp.Or(req.Name, req.Namespace)
		if slices.Contains(h.excludedNamespaces(), nsName) {
			h.Metrics.RecordRequest(string(req.Operation), ReasonAllowedNamespaceFilter)
			return true, admission.Allowed("namespace not in webhook scope")
		}
		if h.NamespaceLabel == "" {
			return false, admission.Response{}
		}
		var meta metav1.ObjectMeta
		if err := h.extractMetadata(req.Object.Raw, &meta); err != nil {
			// Fail closed: let Handle's extractRequestMetadata report
			// ReasonDeniedMetadataError through buildResponse.
			return false, admission.Response{}
		}
		if !h.namespaceLabelsMatch(meta.Labels) {
			h.Metrics.RecordRequest(string(req.Operation), ReasonAllowedNamespaceFilter)
			return true, admission.Allowed("namespace not in webhook scope")
		}
		return false, admission.Response{}
	}

	// shouldProcessNamespace fails CLOSED: a namespace lookup error comes back
	// with shouldProcess=true, so the request stays in scope and is evaluated
	// rather than skipping protection. Only a clean "not in scope" verdict
	// reaches the allow below — which is why the error needs no handling here
	// (it is logged at the lookup site).
	shouldProcess, _ := h.shouldProcessNamespace(ctx, req.Namespace, log)
	if shouldProcess {
		return false, admission.Response{}
	}
	h.Metrics.RecordRequest(string(req.Operation), ReasonAllowedNamespaceFilter)
	return true, admission.Allowed("namespace not in webhook scope")
}

func (h *DriftPreventionHandler) extractRequestMetadata(
	req admission.Request,
) (metav1.ObjectMeta, metav1.ObjectMeta, error) {
	var objMeta, oldObjMeta metav1.ObjectMeta

	if req.Operation == admissionv1.Delete {
		return objMeta, oldObjMeta, h.extractMetadata(req.OldObject.Raw, &objMeta)
	}

	if err := h.extractMetadata(req.Object.Raw, &objMeta); err != nil {
		return objMeta, oldObjMeta, err
	}

	if req.Operation == admissionv1.Update {
		return objMeta, oldObjMeta, h.extractMetadata(req.OldObject.Raw, &oldObjMeta)
	}

	return objMeta, oldObjMeta, nil
}

func (h *DriftPreventionHandler) buildResponse(
	req admission.Request, decision decisionResult, log logr.Logger,
) admission.Response {
	dryRun := isDryRun(req)
	h.Metrics.RecordRequest(string(req.Operation), decision.reason)
	if !decision.allowed && !dryRun {
		h.Metrics.RecordDenial(string(req.Operation), req.Kind.Kind)
	}

	if h.AuditOnly && !decision.allowed {
		log.Info("AUDIT: would deny request", "reason", decision.reason, "message", decision.message)
		resp := admission.Allowed(fmt.Sprintf("audit-only: %s", decision.message))
		resp.Warnings = []string{
			"⚠️  AUDIT MODE: This operation would be BLOCKED in enforce mode",
			decision.message,
		}
		return resp
	}

	if h.AllowDryRun && dryRun && !decision.allowed {
		log.Info("DRY-RUN: allowing request that would be denied on real apply",
			"reason", decision.reason, "message", decision.message)
		resp := admission.Allowed(fmt.Sprintf("dry-run: %s", decision.message))
		resp.Warnings = []string{
			"DRY-RUN MODE: This operation would be BLOCKED on a real apply",
			decision.message,
		}
		return resp
	}

	if decision.allowed {
		log.V(1).Info("allowing request", "reason", decision.reason)
		return admission.Allowed(decision.message)
	}

	log.Info("denying request", "reason", decision.reason)
	resp := admission.Denied(decision.message)
	resp.Warnings = []string{
		"This operation is blocked by Flux drift prevention",
		"To fix: modify the resource in Git; for manual intervention, apply the " +
			"fluxcd.io/drift-prevention-bypass: disabled annotation via Git first",
	}
	return resp
}

// Shared decision reason/message for managedFields extraction failures
// (fail-closed), used by the DELETE and UPDATE paths.
const messageManagedFieldsError = "failed to extract managed fields from Flux-managed resource"

type decisionResult struct {
	allowed bool
	reason  string
	message string
}

func (h *DriftPreventionHandler) checkBypass(
	ctx context.Context,
	req admission.Request,
	objMeta metav1.ObjectMeta,
	oldObjMeta metav1.ObjectMeta,
	fluxInfo FluxManagementInfo,
	log logr.Logger,
) decisionResult {
	authoritativeLabels := objMeta.Labels
	if req.Operation == admissionv1.Update && GetFluxManagementInfo(oldObjMeta.Labels).IsManaged {
		authoritativeLabels = oldObjMeta.Labels
	}

	if h.matchesAnyOwningFluxReconciler(ctx, req, authoritativeLabels, log) {
		return h.checkFluxOwnership(req, objMeta, oldObjMeta)
	}

	// Cross-owner conflict on UPDATE: a different Flux controller or tenant
	// reconciler attempting to overwrite the Flux ownership labels with its own
	// (e.g. helm-controller or tenant-b taking over a Kustomization resource).
	// Route through checkFluxOwnership so bypass/reconcile:disabled hand-off is
	// honoured and genuine conflicts emit denied_wrong_flux_controller + the
	// ownership-conflict metric.
	if req.Operation == admissionv1.Update &&
		!isOwningController(req.Operation, objMeta.Labels, oldObjMeta.Labels) &&
		h.matchesAnyOwningFluxReconciler(ctx, req, objMeta.Labels, log) {
		return h.checkFluxOwnership(req, objMeta, oldObjMeta)
	}

	if d, ok := h.checkBypassAnnotation(req, objMeta, oldObjMeta); ok {
		// Log at info level so bypass usage is auditable
		log.Info("bypass annotation used", "user", req.UserInfo.Username)
		return d
	}

	if d, ok := h.checkReconcileDisabled(req, objMeta, oldObjMeta, fluxInfo); ok {
		log.Info("reconcile-disabled annotation honoured", "user", req.UserInfo.Username)
		return d
	}

	if req.Operation == admissionv1.Delete {
		if IsBeingDeleted(objMeta) {
			return decisionResult{true, ReasonAllowedDeletionInProgress, "resource already being deleted"}
		}
		// Cascade deletes during namespace teardown: the kube namespace-controller
		// issues a direct DELETE on each finalizer-free child, so the child never
		// carries its own deletionTimestamp. Blocking these cannot prevent drift —
		// the parent namespace is already gone — it only wedges the namespace in
		// Terminating. Allow once the parent namespace is itself being deleted.
		if h.namespaceIsTerminating(ctx, req.Namespace, log) {
			return decisionResult{true, ReasonAllowedNamespaceTerminating,
				"namespace is terminating; cascade deletion allowed"}
		}
	}

	return h.operationDecision(ctx, req, objMeta, oldObjMeta, fluxInfo, log)
}

func (h *DriftPreventionHandler) matchesAnyOwningFluxReconciler(
	ctx context.Context, req admission.Request, labels map[string]string, log logr.Logger,
) bool {
	for _, info := range GetAllFluxManagementInfos(labels) {
		if h.isOwningFluxReconciler(ctx, req, info, log) {
			return true
		}
	}
	return false
}

func (h *DriftPreventionHandler) checkFluxOwnership(
	req admission.Request,
	objMeta, oldObjMeta metav1.ObjectMeta,
) decisionResult {
	if req.Operation == admissionv1.Update {
		oldFluxInfo := GetFluxManagementInfo(oldObjMeta.Labels)
		if !oldFluxInfo.IsManaged {
			// Initial adoption of a previously unmanaged resource by Flux.
			return decisionResult{true, ReasonAllowedOwningFluxController, "request from owning Flux controller"}
		}

		if !isOwningController(req.Operation, objMeta.Labels, oldObjMeta.Labels) {
			// Honour Git-applied hand-off annotations on the existing object so
			// operators can intentionally transfer ownership between Flux
			// reconcilers without tripping a permanent conflict.
			if HasBypassAnnotation(oldObjMeta.Annotations) {
				return decisionResult{true, ReasonAllowedBypassAnnotation, "bypass annotation present"}
			}
			if oldFluxInfo.ManagedBy == ManagedByKustomization && IsReconcileDisabled(oldObjMeta.Annotations) {
				return decisionResult{true, ReasonAllowedReconcileDisabled,
					"Flux reconciliation is disabled for this object (kustomize.toolkit.fluxcd.io/reconcile: disabled)"}
			}

			// Dual/multiple ownership: the Flux owner labels flipped between two
			// reconcilers. Record the conflicting owner pair so the culprits are
			// directly identifiable in the metric (skipped on dry-run previews).
			newFluxInfo := GetFluxManagementInfo(objMeta.Labels)
			if !isDryRun(req) {
				h.Metrics.RecordOwnershipConflict(
					req.Kind.Kind,
					fluxOwnerKey(oldFluxInfo),
					fluxOwnerKey(newFluxInfo),
				)
			}
			return decisionResult{
				allowed: false,
				reason:  ReasonDeniedWrongFluxController,
				message: fmt.Sprintf(
					"Flux controller mismatch: resource managed by %s/%s, but modification attempted by different controller",
					oldFluxInfo.ControllerNS, oldFluxInfo.ControllerName,
				),
			}
		}
	}
	return decisionResult{true, ReasonAllowedOwningFluxController, "request from owning Flux controller"}
}

// fluxOwnerKey renders a Flux owner as "<namespace>/<name>" for metric labels,
// or "<none>" when the object carries no Flux owner labels.
func fluxOwnerKey(info FluxManagementInfo) string {
	if !info.IsManaged {
		return "<none>"
	}
	return info.ControllerNS + "/" + info.ControllerName
}

// isOwningFluxReconciler reports whether the request comes from the Flux
// controller (or impersonated reconciler service account) that owns the
// resource. In multi-tenant mode, Flux reconciles via a service account named
// in the owning Kustomization/HelmRelease's .spec.serviceAccountName.
func (h *DriftPreventionHandler) isOwningFluxReconciler(
	ctx context.Context, req admission.Request, fluxInfo FluxManagementInfo, log logr.Logger,
) bool {
	// Core controllers run as themselves in the Flux namespace (no impersonation).
	// Restrict the bypass to the controller that actually reconciles fluxInfo's
	// kind (kustomize-controller vs helm-controller), not source/notification/
	// image controllers.
	if IsOwningFluxController(req.UserInfo, h.FluxNamespace, fluxInfo.ManagedBy) {
		return true
	}

	saNamespace, saName, ok := ParseServiceAccount(req.UserInfo)
	if !ok {
		return false
	}

	// Preferred: match the service account configured on the owning object.
	if ns, name, found := h.owningReconcilerSA(ctx, fluxInfo, log); found {
		return saNamespace == ns && saName == name
	}

	// Fallback when the owner cannot be read or sets no serviceAccountName:
	// recognise well-known reconciler SA names, bound to the owner's
	// namespace. In Flux multi-tenancy the impersonated reconciler SA always
	// lives in the namespace of the owning Kustomization/HelmRelease, and
	// ControllerNS comes from the object's labels — not from reading the
	// owner — so the binding costs nothing even when the owner is unreadable.
	// Without it, a SA named "flux-reconciler" in ANY namespace an attacker
	// controls would count as the owning reconciler.
	fallbackSAs := h.ReconcilerFallbackSAs
	if fallbackSAs == nil {
		fallbackSAs = config.FluxReconcilerServiceAccounts()
	}
	return saNamespace == fluxInfo.ControllerNS &&
		slices.Contains(fallbackSAs, saName)
}

// owningReconcilerSA reads .spec.serviceAccountName from the owning
// Kustomization/HelmRelease. The service account lives in the owner's namespace.
func (h *DriftPreventionHandler) owningReconcilerSA(
	ctx context.Context, fluxInfo FluxManagementInfo, log logr.Logger,
) (namespace, name string, found bool) {
	owner, ok := h.getOwner(ctx, fluxInfo, log)
	if !ok {
		return "", "", false
	}

	sa, _, _ := unstructured.NestedString(owner.Object, "spec", "serviceAccountName")
	if sa == "" {
		return "", "", false
	}
	return fluxInfo.ControllerNS, sa, true
}

// getOwner fetches the owning Kustomization/HelmRelease named by the Flux labels
// through the controller-runtime cache. The same object backs reconciler-SA
// resolution, inventory membership and .spec.ignore evaluation; cache-backed
// reads keep repeat fetches within a request cheap.
func (h *DriftPreventionHandler) getOwner(
	ctx context.Context, fluxInfo FluxManagementInfo, log logr.Logger,
) (*unstructured.Unstructured, bool) {
	gvk, ok := ownerGVK(fluxInfo.ManagedBy)
	if !ok || h.Client == nil || fluxInfo.ControllerName == "" || fluxInfo.ControllerNS == "" {
		return nil, false
	}

	fetchCtx, cancel := context.WithTimeout(ctx, cmp.Or(h.NamespaceFetchTimeout, DefaultNamespaceFetchTimeout))
	defer cancel()

	owner := &unstructured.Unstructured{}
	owner.SetGroupVersionKind(gvk)
	key := client.ObjectKey{Namespace: fluxInfo.ControllerNS, Name: fluxInfo.ControllerName}
	if err := h.Client.Get(fetchCtx, key, owner); err != nil {
		// Counted, not just logged at debug: an unreadable owner is the root
		// cause behind denied_create_inventory_unavailable denials and lost
		// .spec.ignore waivers, and enforce rollouts need to tell owner/cache
		// trouble from genuine squats without raising the log level.
		h.Metrics.RecordOwnerLookupError(gvk.Kind)
		log.V(1).Info("could not read owning Flux object", "error", err)
		return nil, false
	}
	return owner, true
}

// ownerGVK maps a Flux management kind to the GVK of the owning object.
func ownerGVK(managedBy string) (schema.GroupVersionKind, bool) {
	switch managedBy {
	case ManagedByKustomization:
		return schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"}, true
	case ManagedByHelmRelease:
		return schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}, true
	default:
		return schema.GroupVersionKind{}, false
	}
}

// CachedObjectTypes returns every object the handler reads through the
// controller-runtime cache: namespaces (namespaceIsTerminating and the
// --namespace-label filter) and the owning Kustomization/HelmRelease (getOwner,
// for multi-tenant service-account resolution, the CREATE inventory veto and
// the .spec.ignore waiver).
//
// The manager pre-warms these informers at startup. Kept next to ownerGVK so the
// pre-warm list cannot silently drift from what the handler actually reads —
// a type missing here is created lazily by the first request that needs it,
// which pays the list+watch inline and, since every cache-backed check is
// fail-closed, gets denied while it completes.
//
// Namespaces appear as PartialObjectMetadata: the handler reads them
// metadata-only (see NamespaceMetadata), so the pre-warmed informer must be
// the metadata one — pre-warming a full corev1.Namespace informer would sync
// a cache the handler never reads.
func CachedObjectTypes() []client.Object {
	objs := []client.Object{NamespaceMetadata()}
	for _, managedBy := range []string{ManagedByKustomization, ManagedByHelmRelease} {
		gvk, ok := ownerGVK(managedBy)
		if !ok {
			continue
		}
		owner := &unstructured.Unstructured{}
		owner.SetGroupVersionKind(gvk)
		objs = append(objs, owner)
	}
	return objs
}

func (h *DriftPreventionHandler) checkBypassAnnotation(
	req admission.Request, objMeta, oldObjMeta metav1.ObjectMeta,
) (decisionResult, bool) {
	// Only the PRE-REQUEST state proves the annotation came through Git. On
	// CREATE there is no pre-request state, so the annotation is never
	// honoured — otherwise including it in the created object would defeat the
	// CREATE protection (inventory squat veto included). On UPDATE the old
	// object is checked to prevent single-step bypass attacks.
	if req.Operation == admissionv1.Create {
		return decisionResult{}, false
	}
	bypassMeta := objMeta
	if req.Operation == admissionv1.Update {
		bypassMeta = oldObjMeta
	}
	if HasBypassAnnotation(bypassMeta.Annotations) {
		return decisionResult{true, ReasonAllowedBypassAnnotation, "bypass annotation present"}, true
	}
	return decisionResult{}, false
}

// checkReconcileDisabled honours kustomize.toolkit.fluxcd.io/reconcile:
// disabled as a bypass for Kustomization-owned objects: kustomize-controller
// skips such objects entirely, so drift prevention on them is incoherent —
// Flux would neither correct nor reapply manual changes. The pre-request state
// is authoritative (same anti-single-step rule as the bypass annotation), and
// CREATE is never honoured. helm-controller has no per-object equivalent, so
// HelmRelease-owned objects are unaffected.
func (h *DriftPreventionHandler) checkReconcileDisabled(
	req admission.Request, objMeta, oldObjMeta metav1.ObjectMeta, fluxInfo FluxManagementInfo,
) (decisionResult, bool) {
	if fluxInfo.ManagedBy != ManagedByKustomization || req.Operation == admissionv1.Create {
		return decisionResult{}, false
	}
	meta := objMeta
	if req.Operation == admissionv1.Update {
		meta = oldObjMeta
	}
	if IsReconcileDisabled(meta.Annotations) {
		return decisionResult{true, ReasonAllowedReconcileDisabled,
			"Flux reconciliation is disabled for this object (kustomize.toolkit.fluxcd.io/reconcile: disabled)"}, true
	}
	return decisionResult{}, false
}

func (h *DriftPreventionHandler) operationDecision(
	ctx context.Context,
	req admission.Request,
	objMeta metav1.ObjectMeta,
	oldObjMeta metav1.ObjectMeta,
	fluxInfo FluxManagementInfo,
	log logr.Logger,
) decisionResult {
	switch req.Operation {
	case admissionv1.Create:
		return h.checkDerivedResourceCreate(ctx, req, objMeta, fluxInfo, log)
	case admissionv1.Update:
		return h.checkUpdateFieldConflict(ctx, req, objMeta, oldObjMeta, fluxInfo, log)
	case admissionv1.Delete:
		return h.checkDeleteManaged(req, objMeta, fluxInfo, log)
	default:
		log.Info("unknown operation type received, allowing", "operation", req.Operation)
		return decisionResult{true, ReasonAllowedUnknownOperation, "unknown operation, allowing"}
	}
}

// checkDerivedResourceCreate decides CREATEs of resources that carry Flux
// labels but do not come from the owning Flux reconciler. The owner
// Kustomization/HelmRelease .status.inventory is consulted first and is
// authoritative when readable:
//   - id present => the object is genuinely Flux-declared; only Flux may
//     create it. Denied regardless of any ownerReference or requester
//     identity — the API server does not validate ownerReferences on CREATE,
//     so a forged controller reference must not enable squatting.
//   - id absent => Flux does not manage it; the labels are inherited from a
//     parent (e.g. an operator-generated VMServiceScrape derived from a
//     Flux-applied ServiceMonitor). Allowed.
//
// When the inventory cannot be read (owner missing, empty inventory, cache
// lag), two non-inheritable heuristics identify derived objects:
//  1. a controller ownerReference => derived/owned child (EndpointSlice,
//     CertificateRequest, any operator's owned children, incl. cert-manager).
//  2. the requester is a recognised Kubernetes control-plane controller =>
//     covers classic Endpoints, which carry NO ownerReference.
//
// Otherwise fail closed, with a reason distinct from the squat deny so
// enforce-mode rollouts can tell owner/cache trouble from real squats.
//
// managedFields cannot be used here: the API server populates them only after
// admission on CREATE.
func (h *DriftPreventionHandler) checkDerivedResourceCreate(
	ctx context.Context, req admission.Request, objMeta metav1.ObjectMeta,
	fluxInfo FluxManagementInfo, log logr.Logger,
) decisionResult {
	// Reject non-Flux CREATE requests that spoof a Flux SSA fieldManager
	// (e.g. kubectl apply --server-side --field-manager=kustomize-controller).
	if _, err := FluxManagedFields(objMeta.ManagedFields); err != nil {
		log.Error(err, "failed to extract Flux managed fields on create")
		return decisionResult{false, ReasonDeniedManagedFieldsError, messageManagedFieldsError}
	}
	if HasFluxApplyManager(objMeta.ManagedFields) {
		log.Info("non-Flux CREATE spoofed Flux SSA fieldManager", "user", req.UserInfo.Username)
		return decisionResult{
			allowed: false,
			reason:  ReasonDeniedManagedFieldsTampered,
			message: fmt.Sprintf(
				"cannot spoof Flux SSA fieldManager on resource creation (managed by %s/%s)",
				fluxInfo.ControllerNS, fluxInfo.ControllerName,
			),
		}
	}

	found, available := h.ownerInventoryContains(ctx, req, objMeta, fluxInfo, log)
	if available && found {
		return decisionResult{
			allowed: false,
			reason:  ReasonDeniedCreateFluxLabels,
			message: fmt.Sprintf(
				"cannot create resource declared in the Flux inventory of %s/%s",
				fluxInfo.ControllerNS, fluxInfo.ControllerName,
			),
		}
	}
	if metav1.GetControllerOf(&objMeta) != nil {
		return decisionResult{true, ReasonAllowedOwnedResource,
			"resource has a controller ownerReference; Flux labels are inherited from its parent"}
	}
	if IsSystemController(req.UserInfo, h.SystemControllerSAs) {
		return decisionResult{true, ReasonAllowedSystemController,
			"request from a recognised Kubernetes control-plane controller"}
	}
	if available {
		return decisionResult{true, ReasonAllowedNotInOwnerInventory,
			"object is not in the owning Flux inventory; Flux labels are inherited from a parent"}
	}
	return decisionResult{
		allowed: false,
		reason:  ReasonDeniedCreateInventoryUnavail,
		message: fmt.Sprintf(
			"cannot verify against the Flux inventory of %s/%s (owner unreadable or not yet reconciled); resource carries Flux management labels",
			fluxInfo.ControllerNS, fluxInfo.ControllerName,
		),
	}
}

// ownerInventoryContains reports whether the object's cli-utils id appears in the
// owning Kustomization/HelmRelease .status.inventory. The second return is true
// only when that inventory could actually be read (a non-empty entries list), so
// callers can distinguish "proven absent" from "could not determine".
func (h *DriftPreventionHandler) ownerInventoryContains(
	ctx context.Context, req admission.Request, objMeta metav1.ObjectMeta,
	fluxInfo FluxManagementInfo, log logr.Logger,
) (found, available bool) {
	owner, ok := h.getOwner(ctx, fluxInfo, log)
	if !ok {
		return false, false
	}

	entries, _, err := unstructured.NestedSlice(owner.Object, "status", "inventory", "entries")
	if err != nil || len(entries) == 0 {
		return false, false
	}

	id := inventoryID(
		req.Kind.Group, req.Kind.Kind,
		objectNamespace(req, objMeta), cmp.Or(objMeta.Name, req.Name),
	)
	for _, e := range entries {
		entry, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		if entryID, _ := entry["id"].(string); entryID == id {
			return true, true
		}
	}
	return false, true
}

// objectNamespace returns the object's Kubernetes namespace for inventory IDs
// and .spec.ignore target matching. The API server sets req.Namespace to the
// namespace's own name for v1/Namespace admission requests even though
// Namespace is cluster-scoped; Flux inventory entries and kustomize Selectors
// use an empty namespace for it.
func objectNamespace(req admission.Request, meta metav1.ObjectMeta) string {
	if req.Kind.Group == "" && req.Kind.Kind == kindNamespace {
		return ""
	}
	return cmp.Or(meta.Namespace, req.Namespace)
}

// rbacKinds are the rbac.authorization.k8s.io kinds whose names may contain
// colons; Flux's cli-utils inventory id transcodes ":" -> "__" for them.
var rbacKinds = map[string]bool{
	"Role": true, "ClusterRole": true, "RoleBinding": true, "ClusterRoleBinding": true,
}

// inventoryID builds the cli-utils object id used in Flux .status.inventory
// entries: "<namespace>_<name>_<group>_<kind>". The group segment is empty for
// the core API group; the version is stored separately and is not part of the id.
// For rbac.authorization.k8s.io kinds, colons in the name are transcoded to "__"
// to match Flux's serialisation (cli-utils ObjMetadata.String).
func inventoryID(group, kind, namespace, name string) string {
	if group == "rbac.authorization.k8s.io" && rbacKinds[kind] {
		name = strings.ReplaceAll(name, ":", "__")
	}
	return fmt.Sprintf("%s_%s_%s_%s", namespace, name, group, kind)
}

// namespaceIsTerminating reports whether the given namespace currently has a
// deletionTimestamp (is being torn down). Cluster-scoped requests (empty
// namespace) are never terminating. Fails closed (false) when the namespace
// cannot be read, preserving the default deny.
func (h *DriftPreventionHandler) namespaceIsTerminating(ctx context.Context, namespace string, log logr.Logger) bool {
	if namespace == "" || h.Client == nil {
		return false
	}

	fetchCtx, cancel := context.WithTimeout(ctx, cmp.Or(h.NamespaceFetchTimeout, DefaultNamespaceFetchTimeout))
	defer cancel()

	// Metadata-only read: served from the metadata informer, so the cache
	// never stores namespace spec/status (see NamespaceMetadata).
	ns := NamespaceMetadata()
	if err := h.Client.Get(fetchCtx, client.ObjectKey{Name: namespace}, ns); err != nil {
		log.V(1).Info("could not read namespace for terminating check", "namespace", namespace, "error", err)
		return false
	}
	return ns.DeletionTimestamp != nil
}

// checkDeleteManaged denies a DELETE only when the object was actually applied
// by Flux, proven by a Flux fieldManager in .metadata.managedFields. Two
// deletions are nonetheless allowed:
//   - objects that merely inherit a Flux label
//     (Endpoints/EndpointSlice/CertificateRequest) carry no Flux fieldManager,
//     so their deletion is allowed (mirrors the UPDATE field-conflict logic and
//     Config Sync's "require real management evidence" approach);
//   - deletions by a recognised Kubernetes control-plane controller (garbage
//     collector cascade, completed-Job cleanup by the TTL-after-finished and
//     CronJob controllers) are legitimate lifecycle, not human drift.
func (h *DriftPreventionHandler) checkDeleteManaged(
	req admission.Request, objMeta metav1.ObjectMeta, fluxInfo FluxManagementInfo, log logr.Logger,
) decisionResult {
	fluxManagedFields, err := FluxManagedFields(objMeta.ManagedFields)
	if err != nil {
		log.Error(err, "failed to extract Flux managed fields")
		return decisionResult{false, ReasonDeniedManagedFieldsError, messageManagedFieldsError}
	}

	if fluxManagedFields.Empty() {
		log.V(1).Info("no Flux-managed fields found, label is inherited; allowing delete")
		return decisionResult{true, ReasonAllowedNoFluxManagedFields,
			"resource carries Flux labels by inheritance but was not applied by Flux; deletion allowed"}
	}

	// Recognised control-plane controllers (garbage collector, Job TTL/CronJob
	// cleanup) legitimately delete Flux-applied resources as part of normal
	// cluster lifecycle. Humans and tenants never carry these identities.
	if IsSystemController(req.UserInfo, h.SystemControllerSAs) {
		log.V(1).Info("delete by recognised control-plane controller; allowing", "user", req.UserInfo.Username)
		return decisionResult{true, ReasonAllowedSystemController,
			"deletion by a recognised Kubernetes control-plane controller"}
	}

	return decisionResult{
		allowed: false,
		reason:  ReasonDeniedDeleteFluxManaged,
		message: fmt.Sprintf(
			"cannot delete Flux-managed resource (managed by %s/%s)",
			fluxInfo.ControllerNS, fluxInfo.ControllerName,
		),
	}
}

// checkUpdateFieldConflict allows updates to fields NOT managed by Flux
// (e.g. HPA updating .spec.replicas) while blocking changes to Flux-owned fields.
//
// The protected set MUST come from the OLD object: the API server transfers
// field ownership to the requester BEFORE validating admission runs, so on the
// new object the drifted fields are no longer attributed to Flux and the check
// would never fire.
func (h *DriftPreventionHandler) checkUpdateFieldConflict(
	ctx context.Context,
	req admission.Request,
	objMeta metav1.ObjectMeta,
	oldObjMeta metav1.ObjectMeta,
	fluxInfo FluxManagementInfo,
	log logr.Logger,
) decisionResult {
	fluxManagedFields, err := FluxManagedFields(oldObjMeta.ManagedFields)
	if err != nil {
		log.Error(err, "failed to extract Flux managed fields")
		return decisionResult{false, ReasonDeniedManagedFieldsError, messageManagedFieldsError}
	}

	// Reject non-Flux UPDATEs that introduce a new Flux SSA fieldManager or
	// expand an existing Flux manager's field ownership (e.g. kubectl apply
	// --server-side --field-manager=kustomize-controller). Runs before the
	// empty-managedFields check so inherited-label resources cannot be
	// retroactively forged with a Flux manager.
	addedFluxFields, spoofedMgr, err := CheckFluxManagedFieldsTampering(oldObjMeta.ManagedFields, objMeta.ManagedFields)
	if err != nil {
		log.Error(err, "failed to validate Flux managed fields on update")
		return decisionResult{false, ReasonDeniedManagedFieldsError, messageManagedFieldsError}
	}
	if spoofedMgr != "" {
		log.Info("non-Flux UPDATE spoofed Flux SSA fieldManager",
			"manager", spoofedMgr, "user", req.UserInfo.Username)
		return decisionResult{
			allowed: false,
			reason:  ReasonDeniedManagedFieldsTampered,
			message: fmt.Sprintf(
				"cannot spoof Flux SSA fieldManager %q (managed by %s/%s)",
				spoofedMgr, fluxInfo.ControllerNS, fluxInfo.ControllerName,
			),
		}
	}
	if !addedFluxFields.Empty() {
		log.Info("non-Flux UPDATE expanded Flux SSA field ownership",
			"addedFields", addedFluxFields.String(), "user", req.UserInfo.Username)
		return decisionResult{
			allowed: false,
			reason:  ReasonDeniedManagedFieldsTampered,
			message: fmt.Sprintf(
				"cannot expand Flux SSA field ownership (managed by %s/%s): %s",
				fluxInfo.ControllerNS, fluxInfo.ControllerName, addedFluxFields.String(),
			),
		}
	}

	if fluxManagedFields.Empty() {
		log.V(1).Info("no Flux-managed fields found in managedFields, allowing update")
		return decisionResult{true, ReasonAllowedNoFluxManagedFields, "no Flux-managed fields detected"}
	}

	// Protection-disabling annotations (drift-prevention bypass, reconcile:
	// disabled) may only be introduced through Git: Flux applies them and the
	// request is then allowed as the owning reconciler before reaching this
	// check. A non-Flux UPDATE adding one never overlaps the Flux field set
	// (Flux never applied that key), yet it would disarm drift prevention for
	// every subsequent request — a two-step bypass.
	if key, added := protectionDisablingAnnotationAdded(oldObjMeta.Annotations, objMeta.Annotations); added {
		log.Info("protection-disabling annotation added by non-Flux requester",
			"annotation", key, "user", req.UserInfo.Username)
		return decisionResult{
			allowed: false,
			reason:  ReasonDeniedBypassAnnotationAdded,
			message: fmt.Sprintf(
				"the %s annotation must be applied via Git (managed by %s/%s), not added directly",
				key, fluxInfo.ControllerNS, fluxInfo.ControllerName,
			),
		}
	}

	// Never let a non-Flux UPDATE strip or swap the Flux ownership labels, even
	// when the owning Kustomization's .spec.ignore waives broad paths such as
	// "/metadata/labels" or "".
	if !isOwningController(req.Operation, objMeta.Labels, oldObjMeta.Labels) {
		log.Info("non-Flux UPDATE attempted to modify Flux ownership labels",
			"user", req.UserInfo.Username)
		return decisionResult{
			allowed: false,
			reason:  ReasonDeniedUpdateFluxManaged,
			message: fmt.Sprintf(
				"cannot modify Flux ownership labels (managed by %s/%s)",
				fluxInfo.ControllerNS, fluxInfo.ControllerName,
			),
		}
	}

	modifiedFields, parseDenied := h.parseAndDiff(req, log)
	if parseDenied != nil {
		return *parseDenied
	}

	conflict := GetConflictingFields(modifiedFields, fluxManagedFields)

	// The owning Kustomization may exclude some fields from drift detection via
	// .spec.ignore (Flux DriftIgnoreRules); Flux neither corrects nor reapplies
	// those, so the webhook must not block them either. Resolve the ignore set
	// only when there is a conflict to waive, keeping the owner fetch off the
	// common no-conflict path. The same set is applied to the managedFields
	// tampering check below: a legitimate edit to an ignored field transfers that
	// field out of Flux's managedFields on the new object, which must not read as
	// tampering.
	ignoreSet := fieldpath.NewSet()
	if !conflict.Empty() {
		ignoreSet = h.driftIgnoreSet(ctx, req, oldObjMeta, fluxInfo, log)
	}

	if remaining := WaiveIgnoredConflicts(conflict, ignoreSet); !remaining.Empty() {
		log.Info("update conflicts with Flux-managed fields",
			"conflictingFields", remaining.String(), "user", req.UserInfo.Username)
		return decisionResult{
			allowed: false,
			reason:  ReasonDeniedUpdateFluxManaged,
			message: fmt.Sprintf("cannot modify Flux-managed fields (managed by %s/%s): %s",
				fluxInfo.ControllerNS, fluxInfo.ControllerName, remaining.String()),
		}
	}

	// No (non-ignored) value conflict, yet the Flux entry shrank between old and
	// new: managedFields tampering (wiping .metadata.managedFields, or SSA-applying
	// a reduced config under the kustomize-/helm-controller manager name).
	// Legitimate ownership transfers only accompany a value change caught above —
	// so any remaining shrinkage (beyond ignored fields) would silently disarm the
	// field check for every later request.
	newFluxFields, err := FluxManagedFields(objMeta.ManagedFields)
	if err != nil {
		log.Error(err, "failed to extract Flux managed fields from new object")
		return decisionResult{false, ReasonDeniedManagedFieldsError, messageManagedFieldsError}
	}
	removedRaw := fluxManagedFields.Difference(newFluxFields)
	var removed *fieldpath.Set
	if ignoreSet.Has(fieldpath.Path{}) {
		// A root "" ignore pointer waives value conflicts on modified fields,
		// but must not waive wiping managedFields on untouched fields.
		removed = removedRaw.Difference(GetConflictingFields(modifiedFields, removedRaw))
	} else {
		removed = WaiveIgnoredConflicts(removedRaw, ignoreSet)
	}
	if !removed.Empty() {
		log.Info("update releases Flux-managed fields without a value change",
			"releasedFields", removed.String(), "user", req.UserInfo.Username)
		return decisionResult{
			allowed: false,
			reason:  ReasonDeniedManagedFieldsTampered,
			message: fmt.Sprintf(
				"cannot release Flux field ownership (managed by %s/%s): %s",
				fluxInfo.ControllerNS, fluxInfo.ControllerName, removed.String()),
		}
	}

	if !conflict.Empty() {
		log.Info("update conflicts waived by Flux drift ignore rules",
			"waivedFields", conflict.String(), "user", req.UserInfo.Username)
		return decisionResult{true, ReasonAllowedDriftIgnoredField,
			"modified fields are excluded from drift detection by the owning Flux resource's ignore rules"}
	}

	log.V(1).Info("update does not affect Flux-managed fields, allowing", "user", req.UserInfo.Username)
	return decisionResult{true, ReasonAllowedNoFieldConflict,
		"modified fields do not overlap with Flux-managed fields"}
}

// driftIgnoreSet returns the field paths the owning Kustomization (.spec.ignore)
// or HelmRelease (.spec.driftDetection.ignore) excludes from drift detection
// for this object, or an empty set when there are none. Fails closed to an
// empty set (no waiver) when the owner cannot be read or a rule is malformed.
// The owner is fetched (cache-backed) only on the would-deny path, so the common
// no-conflict UPDATE is unaffected. Matching uses the OLD object's identity and
// metadata, consistent with the rest of the field check.
func (h *DriftPreventionHandler) driftIgnoreSet(
	ctx context.Context,
	req admission.Request,
	oldObjMeta metav1.ObjectMeta,
	fluxInfo FluxManagementInfo,
	log logr.Logger,
) *fieldpath.Set {
	if fluxInfo.ManagedBy != ManagedByKustomization && fluxInfo.ManagedBy != ManagedByHelmRelease {
		return fieldpath.NewSet()
	}
	owner, ok := h.getOwner(ctx, fluxInfo, log)
	if !ok {
		return fieldpath.NewSet()
	}
	rules, err := parseOwnerIgnoreRules(owner, fluxInfo.ManagedBy)
	if err != nil {
		log.V(1).Info("malformed drift ignore rules; not waiving", "error", err)
		return fieldpath.NewSet()
	}
	if len(rules) == 0 {
		return fieldpath.NewSet()
	}

	gvk := schema.GroupVersionKind{Group: req.Kind.Group, Version: req.Kind.Version, Kind: req.Kind.Kind}
	ignoreSet, err := ignoreSetForObject(
		rules, gvk,
		cmp.Or(oldObjMeta.Name, req.Name), objectNamespace(req, oldObjMeta),
		oldObjMeta.Labels, oldObjMeta.Annotations,
	)
	if err != nil {
		log.V(1).Info("could not evaluate drift ignore rules; not waiving", "error", err)
		return fieldpath.NewSet()
	}
	return ignoreSet
}

// parseAndDiff parses old/new objects and computes the field diff. Fail-closed:
// a parse failure yields the deny decision directly (nil on success). Uses
// sigs.k8s.io/json.UnmarshalCaseSensitivePreserveInts so int64 values > 2^53
// are preserved exactly instead of colliding after float64 rounding.
func (h *DriftPreventionHandler) parseAndDiff(
	req admission.Request, log logr.Logger,
) (*fieldpath.Set, *decisionResult) {
	oldObj := &unstructured.Unstructured{}
	if err := sigsjson.UnmarshalCaseSensitivePreserveInts(req.OldObject.Raw, &oldObj.Object); err != nil {
		log.Error(err, "failed to parse old object for field diff")
		return nil, &decisionResult{false, ReasonDeniedParseError,
			"failed to parse old object for Flux-managed resource"}
	}

	newObj := &unstructured.Unstructured{}
	if err := sigsjson.UnmarshalCaseSensitivePreserveInts(req.Object.Raw, &newObj.Object); err != nil {
		log.Error(err, "failed to parse new object for field diff")
		return nil, &decisionResult{false, ReasonDeniedParseError,
			"failed to parse new object for Flux-managed resource"}
	}

	return ComputeFieldDiff(oldObj, newObj), nil
}

// isOwningController returns false if Flux management labels changed between
// old and new objects, indicating an ownership conflict.
func isOwningController(operation admissionv1.Operation, newLabels, oldLabels map[string]string) bool {
	if operation != admissionv1.Update {
		return true
	}

	for _, key := range []string{
		config.KustomizeLabelName,
		config.KustomizeLabelNamespace,
		config.HelmLabelName,
		config.HelmLabelNamespace,
	} {
		if oldLabels[key] != newLabels[key] {
			return false
		}
	}

	return true
}

func (h *DriftPreventionHandler) extractMetadata(raw []byte, meta *metav1.ObjectMeta) error {
	var env struct {
		Metadata json.RawMessage `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("unmarshal metadata: %w", err)
	}
	if len(env.Metadata) == 0 {
		*meta = metav1.ObjectMeta{}
		return nil
	}
	if err := json.Unmarshal(env.Metadata, meta); err != nil {
		return fmt.Errorf("unmarshal metadata: %w", err)
	}
	return nil
}

func (h *DriftPreventionHandler) shouldProcessNamespace(ctx context.Context, namespace string, log logr.Logger) (bool, error) {
	// Cluster-scoped objects (empty namespace) are always in scope: the
	// namespace label filter is a namespaced-only concept and must not trigger
	// a lookup of a namespace named "".
	if namespace == "" {
		return true, nil
	}

	if slices.Contains(h.excludedNamespaces(), namespace) {
		return false, nil
	}

	if h.NamespaceLabel == "" {
		return true, nil
	}

	fetchCtx, cancel := context.WithTimeout(ctx, cmp.Or(h.NamespaceFetchTimeout, DefaultNamespaceFetchTimeout))
	defer cancel()

	// Metadata-only read, like namespaceIsTerminating: the label filter needs
	// nothing beyond metadata.
	ns := NamespaceMetadata()
	if err := h.Client.Get(fetchCtx, client.ObjectKey{Name: namespace}, ns); err != nil {
		log.Error(err, "failed to get namespace", "namespace", namespace)
		return true, err
	}

	return h.namespaceLabelsMatch(ns.Labels), nil
}

func (h *DriftPreventionHandler) excludedNamespaces() []string {
	if len(h.ExcludedNamespaces) > 0 {
		return h.ExcludedNamespaces
	}
	return config.ExcludedNamespaces()
}

func (h *DriftPreventionHandler) namespaceLabelsMatch(labels map[string]string) bool {
	labelValue, hasLabel := labels[h.NamespaceLabel]
	if !hasLabel {
		return false
	}
	if h.NamespaceLabelValue != "" && labelValue != h.NamespaceLabelValue {
		return false
	}
	return true
}
