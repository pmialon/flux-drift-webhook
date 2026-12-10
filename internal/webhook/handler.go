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
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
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

// DefaultNamespaceFetchTimeout is the default of --namespace-fetch-timeout,
// which bounds every cache-backed namespace and owner lookup.
const DefaultNamespaceFetchTimeout = 2 * time.Second

// ownerKindUnservedTTL is how long the handler remembers that the API server
// does not serve an owner kind (see lookupOwner). Long enough to spare a burst
// of requests the discovery round-trip each, short enough that a Flux
// controller installed afterwards is seen within one reconciliation interval.
const ownerKindUnservedTTL = 30 * time.Second

// errOwnerKindUnserved is the remembered answer for an owner kind the API
// server did not serve less than ownerKindUnservedTTL ago.
var errOwnerKindUnserved = errors.New("owner kind was not served by the API server a moment ago")

// DriftPreventionHandler is the admission webhook handler that prevents manual
// drift on Flux-managed resources.
type DriftPreventionHandler struct {
	Log                   logr.Logger
	FluxNamespace         string
	AuditOnly             bool
	Metrics               *metrics.Metrics
	NamespaceLabel        string        // Optional: filter by namespace label key
	NamespaceLabelValue   string        // Optional: filter by namespace label value
	NamespaceFetchTimeout time.Duration // Timeout for namespace and owner lookups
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
	// no .spec.serviceAccountName. Empty disables the fallback.
	ReconcilerFallbackSAs []string
	// ExcludedNamespaces lists namespaces skipped by the admission handler
	// (aligned with the VWC namespaceSelector built by
	// config.BuildExcludedNamespaces).
	ExcludedNamespaces []string
	// AllowDryRun allows server-side dry-run requests (e.g. kubectl diff /
	// flux diff) with warnings instead of blocking them when true. Default
	// false preserves fail-closed enforce behaviour on dry-run previews while
	// still suppressing denial/conflict alert counters on dry-run requests.
	AllowDryRun bool

	// unservedOwnerKinds holds, per ManagedBy value, the time.Time until which
	// the owner kind is taken as not served (see lookupOwner). The zero value
	// is ready to use.
	unservedOwnerKinds sync.Map
	// now replaces time.Now in tests of that memory.
	now func() time.Time
}

func isDryRun(req admission.Request) bool {
	return req.DryRun != nil && *req.DryRun
}

// updatesMetadataSubresource reports whether req is the one kind of
// sub-resource request that is evaluated: an UPDATE through one of
// config.MetadataSubresources. The API server persists the metadata written
// there on the parent of a built-in kind, so labels, annotations,
// ownerReferences and finalizers can be rewritten without a request on the main
// resource — enough to add the bypass annotation, strip the Flux labels or name
// a new owner. Such a request carries the parent object as it would be stored
// and goes through the same checks as any other UPDATE; the VWC only forwards
// the ones that do change metadata. Every other sub-resource is out of scope.
func updatesMetadataSubresource(req admission.Request) bool {
	return req.Operation == admissionv1.Update &&
		slices.Contains(config.MetadataSubresources(), req.SubResource)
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
		"subResource", req.SubResource,
	)

	if req.SubResource != "" && !updatesMetadataSubresource(req) {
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

	if !h.namespaceInScope(ctx, req, log) {
		h.Metrics.RecordRequest(string(req.Operation), ReasonAllowedNamespaceFilter)
		return admission.Allowed("namespace not in webhook scope")
	}

	objMeta, oldObjMeta, err := extractRequestMetadata(req)
	if err != nil {
		// Through buildResponse like every other fail-closed path: honoured in
		// audit-only mode and visible in the metrics — a hard deny that skips
		// both would violate the audit contract exactly when a rollout is
		// watching for 100% of the would-denies.
		log.Error(err, "failed to extract metadata")
		return h.buildResponse(req, decisionResult{false, ReasonDeniedMetadataError,
			"failed to extract metadata from request"}, log)
	}

	authoritativeLabels := ownershipLabels(req, objMeta, oldObjMeta)
	fluxInfo := GetFluxManagementInfo(authoritativeLabels)
	if !fluxInfo.IsManaged {
		h.Metrics.RecordRequest(string(req.Operation), ReasonAllowedNotManaged)
		return admission.Allowed("not managed by Flux")
	}

	log = log.WithValues("managedBy", fluxInfo.ManagedBy, "controller", fluxInfo.ControllerName)
	decision := h.checkBypass(ctx, req, objMeta, oldObjMeta, authoritativeLabels, fluxInfo, log)

	return h.buildResponse(req, decision, log)
}

// ownershipLabels returns the labels that say who owns the object. On UPDATE
// the pre-request labels are authoritative: a request may strip or swap the
// Flux ownership labels in the same payload, so the existing owner must be
// resolved first. The new labels only count when the existing object was
// unmanaged (initial adoption).
func ownershipLabels(req admission.Request, objMeta, oldObjMeta metav1.ObjectMeta) map[string]string {
	if req.Operation == admissionv1.Update && GetFluxManagementInfo(oldObjMeta.Labels).IsManaged {
		return oldObjMeta.Labels
	}
	return objMeta.Labels
}

// namespaceInScope reports whether the request's namespace is subject to drift
// prevention. It fails CLOSED: when the scope cannot be determined (lookup or
// payload error) the request stays in scope and is evaluated.
func (h *DriftPreventionHandler) namespaceInScope(ctx context.Context, req admission.Request, log logr.Logger) bool {
	// When creating a Namespace object, the API server sets req.Namespace to
	// the new namespace's own name, which does not exist in the cluster cache
	// yet. Evaluate exclusions and any --namespace-label filter directly
	// against the request payload instead of querying the cache.
	if req.Operation == admissionv1.Create && req.Kind.Group == "" && req.Kind.Kind == kindNamespace {
		if slices.Contains(h.ExcludedNamespaces, cmp.Or(req.Name, req.Namespace)) {
			return false
		}
		if h.NamespaceLabel == "" {
			return true
		}
		var meta metav1.ObjectMeta
		if err := extractMetadata(req.Object.Raw, &meta); err != nil {
			// Let Handle's extractRequestMetadata report
			// ReasonDeniedMetadataError through buildResponse.
			return true
		}
		return h.namespaceLabelsMatch(meta.Labels)
	}
	return h.shouldProcessNamespace(ctx, req.Namespace, log)
}

func extractRequestMetadata(req admission.Request) (objMeta, oldObjMeta metav1.ObjectMeta, err error) {
	if req.Operation == admissionv1.Delete {
		return objMeta, oldObjMeta, extractMetadata(req.OldObject.Raw, &objMeta)
	}

	if err := extractMetadata(req.Object.Raw, &objMeta); err != nil {
		return objMeta, oldObjMeta, err
	}

	if req.Operation == admissionv1.Update {
		return objMeta, oldObjMeta, extractMetadata(req.OldObject.Raw, &oldObjMeta)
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

// ownerReferencesPath is where an ignore rule must point (/metadata/ownerReferences)
// to let a non-Flux UPDATE name a new owner on a Flux-applied object.
var ownerReferencesPath = fieldpath.MakePathOrDie("metadata", "ownerReferences")

type decisionResult struct {
	allowed bool
	reason  string
	message string
}

// denyf builds a deny decision with a formatted message.
func denyf(reason, format string, args ...any) decisionResult {
	return decisionResult{reason: reason, message: fmt.Sprintf(format, args...)}
}

func (h *DriftPreventionHandler) checkBypass(
	ctx context.Context,
	req admission.Request,
	objMeta metav1.ObjectMeta,
	oldObjMeta metav1.ObjectMeta,
	authoritativeLabels map[string]string,
	fluxInfo FluxManagementInfo,
	log logr.Logger,
) decisionResult {
	if h.matchesAnyOwningFluxReconciler(ctx, req, authoritativeLabels, log) {
		return h.checkFluxOwnership(ctx, req, objMeta, oldObjMeta, log)
	}

	// Cross-owner conflict on UPDATE: a different Flux controller or tenant
	// reconciler attempting to overwrite the Flux ownership labels with its own
	// (e.g. helm-controller or tenant-b taking over a Kustomization resource).
	// Route through checkFluxOwnership so bypass/reconcile:disabled hand-off is
	// honoured and genuine conflicts emit denied_wrong_flux_controller + the
	// ownership-conflict metric.
	if req.Operation == admissionv1.Update &&
		!ownershipLabelsUnchanged(objMeta.Labels, oldObjMeta.Labels) &&
		h.matchesAnyOwningFluxReconciler(ctx, req, objMeta.Labels, log) {
		return h.checkFluxOwnership(ctx, req, objMeta, oldObjMeta, log)
	}

	prior := priorAnnotations(req, objMeta, oldObjMeta)
	if d, ok := bypassWaiver(prior); ok {
		// Log at info level so bypass usage is auditable
		log.Info("bypass annotation used")
		return d
	}

	if d, ok := reconcileDisabledWaiver(prior, fluxInfo.ManagedBy); ok {
		log.Info("reconcile-disabled annotation honoured")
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

// checkFluxOwnership decides a request that comes from a Flux reconciler of the
// object's current labels or, when the request changes them, of its new ones.
// Such a requester may do anything but take an object over from another owner:
// that takes a hand-off annotation delivered through Git, or a previous owner
// that no longer exists.
func (h *DriftPreventionHandler) checkFluxOwnership(
	ctx context.Context,
	req admission.Request,
	objMeta, oldObjMeta metav1.ObjectMeta,
	log logr.Logger,
) decisionResult {
	if req.Operation == admissionv1.Update {
		oldFluxInfo := GetFluxManagementInfo(oldObjMeta.Labels)
		if !oldFluxInfo.IsManaged {
			// Initial adoption of a previously unmanaged resource by Flux.
			return decisionResult{true, ReasonAllowedOwningFluxController, "request from owning Flux controller"}
		}

		if !ownershipLabelsUnchanged(objMeta.Labels, oldObjMeta.Labels) {
			// Honour Git-applied hand-off annotations on the existing object so
			// operators can intentionally transfer ownership between Flux
			// reconcilers without tripping a permanent conflict.
			if d, ok := bypassWaiver(oldObjMeta.Annotations); ok {
				return d
			}
			if d, ok := reconcileDisabledWaiver(oldObjMeta.Annotations, oldFluxInfo.ManagedBy); ok {
				return d
			}

			// An owner deleted without pruning, or renamed, leaves its objects
			// behind, and nobody can deliver a hand-off annotation on its behalf
			// any more: denying would keep them out of reach of every later
			// Kustomization or HelmRelease.
			if h.ownersProvenAbsent(ctx, oldObjMeta.Labels, log) {
				log.Info("adoption of a resource whose previous owner no longer exists",
					"previousOwner", fluxOwnerKey(oldFluxInfo))
				return decisionResult{true, ReasonAllowedOwningFluxController, fmt.Sprintf(
					"request from a Flux reconciler; the previous owner %s no longer exists", fluxOwnerKey(oldFluxInfo))}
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
			return denyf(ReasonDeniedWrongFluxController,
				"Flux controller mismatch: resource managed by %s, but modification attempted by different controller", fluxOwnerKey(oldFluxInfo))
		}
	}
	return decisionResult{true, ReasonAllowedOwningFluxController, "request from owning Flux controller"}
}

// ownersProvenAbsent reports whether every owner the labels name is known not
// to exist: the read answered NotFound for the object itself. An owner that
// could not be read (no client, kind not served, timeout, any other error)
// proves nothing.
func (h *DriftPreventionHandler) ownersProvenAbsent(
	ctx context.Context, labels map[string]string, log logr.Logger,
) bool {
	infos := GetAllFluxManagementInfos(labels)
	for _, info := range infos {
		if _, absent := h.lookupOwner(ctx, info, log); !absent {
			return false
		}
	}
	return len(infos) > 0
}

// fluxOwnerKey renders a Flux owner as "<namespace>/<name>" for decision
// messages and metric labels, or "<none>" when the object carries no Flux owner
// labels.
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

	// An impersonated reconciler lives in the owner's namespace, whether it is
	// named by the owner or by the fallback list: any other service account is
	// answered without reading the owner.
	saNamespace, saName, ok := ParseServiceAccount(req.UserInfo)
	if !ok || saNamespace != fluxInfo.ControllerNS {
		return false
	}

	// Preferred: match the service account configured on the owning object.
	if name, found := h.owningReconcilerSA(ctx, fluxInfo, log); found {
		return saName == name
	}

	// Fallback when the owner cannot be read or sets no serviceAccountName:
	// recognise well-known reconciler SA names, bound to the owner's
	// namespace. In Flux multi-tenancy the impersonated reconciler SA always
	// lives in the namespace of the owning Kustomization/HelmRelease, and
	// ControllerNS comes from the object's labels — not from reading the
	// owner — so the binding costs nothing even when the owner is unreadable.
	// Without it, a SA named "flux-reconciler" in ANY namespace an attacker
	// controls would count as the owning reconciler.
	return slices.Contains(h.ReconcilerFallbackSAs, saName)
}

// owningReconcilerSA reads .spec.serviceAccountName from the owning
// Kustomization/HelmRelease. The service account lives in the owner's namespace.
func (h *DriftPreventionHandler) owningReconcilerSA(
	ctx context.Context, fluxInfo FluxManagementInfo, log logr.Logger,
) (name string, found bool) {
	owner, ok := h.getOwner(ctx, fluxInfo, log)
	if !ok {
		return "", false
	}
	name, _, _ = unstructured.NestedString(owner.Object, ownerServiceAccountPath...)
	return name, name != ""
}

// getOwner returns the owning Kustomization/HelmRelease named by the Flux
// labels, or false when it could not be read. See lookupOwner.
func (h *DriftPreventionHandler) getOwner(
	ctx context.Context, fluxInfo FluxManagementInfo, log logr.Logger,
) (*unstructured.Unstructured, bool) {
	owner, _ := h.lookupOwner(ctx, fluxInfo, log)
	return owner, owner != nil
}

// lookupOwner reads the owning Kustomization/HelmRelease named by the Flux
// labels. The same object backs reconciler-SA resolution, inventory membership
// and .spec.ignore evaluation.
//
// The owner is returned compact (see compactOwner) whatever the client hands
// back — a transformed object from the cache in production, a raw one from an
// uncached or fake client — and must be treated as READ-ONLY: the read skips
// the cache's deep copy, which cost every request from a service account a
// copy of an inventory that can list tens of thousands of objects, so the
// object is the informer's own. A client that is not a cache ignores the
// option.
//
// absent is true only when the owner is proven not to exist: the read answered
// NotFound for the object. It is false for every owner that merely could not
// be read, which callers must not take for a deleted one.
//
// A kind the API server does not serve (no helm-controller, say) is remembered
// for ownerKindUnservedTTL and answered without calling the client. Each such
// read otherwise costs a discovery round-trip, behind a client-side rate
// limiter that outlasts the lookup timeout, and the labels choosing the kind
// are the requester's: a burst of them made the API server give up waiting
// and, under failurePolicy Ignore, admit the requests.
//
// Every failure, remembered ones and NotFound included, is counted: the owner
// is unreadable either way, and that is the root cause behind
// denied_create_inventory_unavailable denials and lost .spec.ignore waivers,
// which enforce rollouts need to tell from genuine squats without raising the
// log level.
func (h *DriftPreventionHandler) lookupOwner(
	ctx context.Context, fluxInfo FluxManagementInfo, log logr.Logger,
) (owner *unstructured.Unstructured, absent bool) {
	kind, ok := ownerKind(fluxInfo.ManagedBy)
	if !ok || h.Client == nil || fluxInfo.ControllerName == "" || fluxInfo.ControllerNS == "" {
		return nil, false
	}

	now := time.Now
	if h.now != nil {
		now = h.now
	}

	var err error
	if until, found := h.unservedOwnerKinds.Load(kind.managedBy); found && now().Before(until.(time.Time)) {
		err = errOwnerKindUnserved
	} else {
		fetchCtx, cancel := context.WithTimeout(ctx, h.NamespaceFetchTimeout)
		defer cancel()

		owner = &unstructured.Unstructured{}
		owner.SetGroupVersionKind(kind.gvk)
		key := client.ObjectKey{Namespace: fluxInfo.ControllerNS, Name: fluxInfo.ControllerName}
		err = h.Client.Get(fetchCtx, key, owner, client.UnsafeDisableDeepCopy)
		if meta.IsNoMatchError(err) {
			h.unservedOwnerKinds.Store(kind.managedBy, now().Add(ownerKindUnservedTTL))
		}
	}
	if err != nil {
		h.Metrics.RecordOwnerLookupError(kind.gvk.Kind)
		log.V(1).Info("could not read owning Flux object", "error", err)
		// An uncached client answers 404 for a resource it has no route to as
		// well; that one says nothing about the object.
		return nil, apierrors.IsNotFound(err) &&
			!apierrors.HasStatusCause(err, metav1.CauseTypeUnexpectedServerResponse)
	}
	return compactOwner(owner), false
}

// CachedObjectTypes returns every object the handler reads through the
// controller-runtime cache: namespaces (namespaceIsTerminating and the
// --namespace-label filter) and the owning Kustomization/HelmRelease (getOwner,
// for multi-tenant service-account resolution, the CREATE inventory veto and
// the .spec.ignore waiver).
//
// The manager pre-warms these informers at startup. The owners come from
// fluxOwnerKinds, the table getOwner reads, so the pre-warm list cannot silently
// drift from what the handler actually reads — a type missing here is created
// lazily by the first request that needs it, which pays the list+watch inline
// and, since every cache-backed check is fail-closed, gets denied while it
// completes.
//
// Namespaces appear as PartialObjectMetadata: the handler reads them
// metadata-only (see NamespaceMetadata), so the pre-warmed informer must be
// the metadata one — pre-warming a full corev1.Namespace informer would sync
// a cache the handler never reads.
func CachedObjectTypes() []client.Object {
	objs := make([]client.Object, 0, 1+len(fluxOwnerKinds))
	objs = append(objs, NamespaceMetadata())
	for _, kind := range fluxOwnerKinds {
		owner := &unstructured.Unstructured{}
		owner.SetGroupVersionKind(kind.gvk)
		objs = append(objs, owner)
	}
	return objs
}

// priorAnnotations returns the annotations of the PRE-REQUEST object — the only
// state that proves an annotation came through Git. On CREATE there is none
// (nil), so a protection-disabling annotation is never honoured there —
// otherwise including it in the created object would defeat the CREATE
// protection (inventory squat veto included). On UPDATE the old object is used
// to prevent single-step bypass attacks.
func priorAnnotations(req admission.Request, objMeta, oldObjMeta metav1.ObjectMeta) map[string]string {
	switch req.Operation {
	case admissionv1.Create:
		return nil
	case admissionv1.Update:
		return oldObjMeta.Annotations
	default:
		// A DELETE carries only the old object, decoded into objMeta. Any other
		// operation is allowed whatever is returned here.
		return objMeta.Annotations
	}
}

func bypassWaiver(prior map[string]string) (decisionResult, bool) {
	if HasBypassAnnotation(prior) {
		return decisionResult{true, ReasonAllowedBypassAnnotation, "bypass annotation present"}, true
	}
	return decisionResult{}, false
}

// reconcileDisabledWaiver honours kustomize.toolkit.fluxcd.io/reconcile:
// disabled as a bypass for Kustomization-owned objects: kustomize-controller
// skips such objects entirely, so drift prevention on them is incoherent —
// Flux would neither correct nor reapply manual changes. helm-controller has no
// per-object equivalent, so HelmRelease-owned objects are unaffected.
func reconcileDisabledWaiver(prior map[string]string, managedBy string) (decisionResult, bool) {
	if managedBy == ManagedByKustomization && IsReconcileDisabled(prior) {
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
		return h.checkDeleteManaged(ctx, req, objMeta, fluxInfo, log)
	default:
		log.Info("unknown operation type received, allowing")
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
	if _, err := FluxManagedFields(objMeta.ManagedFields, true); err != nil {
		log.Error(err, "failed to extract Flux managed fields on create")
		return decisionResult{false, ReasonDeniedManagedFieldsError, messageManagedFieldsError}
	}
	if HasFluxManagerEntry(objMeta.ManagedFields) {
		log.Info("non-Flux CREATE spoofed Flux SSA fieldManager")
		return denyf(ReasonDeniedManagedFieldsTampered,
			"cannot spoof Flux SSA fieldManager on resource creation (managed by %s)", fluxOwnerKey(fluxInfo))
	}

	found, available := h.ownerInventoryContains(ctx, req, objMeta, fluxInfo, log)
	if available && found {
		return denyf(ReasonDeniedCreateFluxLabels,
			"cannot create resource declared in the Flux inventory of %s", fluxOwnerKey(fluxInfo))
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
	return denyf(ReasonDeniedCreateInventoryUnavail,
		"cannot verify against the Flux inventory of %s (owner unreadable or not yet reconciled); resource carries Flux management labels", fluxOwnerKey(fluxInfo))
}

// ownerInventoryContains reports whether the object's cli-utils id appears in the
// owning Kustomization/HelmRelease .status.inventory. The second return is true
// only when that inventory could actually be read (a non-empty entries list), so
// callers can distinguish "proven absent" from "could not determine". The
// compact owner holds the ids as one string: membership is a scan, with no copy
// of an inventory that can list tens of thousands of objects.
func (h *DriftPreventionHandler) ownerInventoryContains(
	ctx context.Context, req admission.Request, objMeta metav1.ObjectMeta,
	fluxInfo FluxManagementInfo, log logr.Logger,
) (found, available bool) {
	owner, ok := h.getOwner(ctx, fluxInfo, log)
	if !ok {
		return false, false
	}

	inventory, _, _ := unstructured.NestedString(owner.Object, ownerInventoryPath...)
	if inventory == "" {
		return false, false
	}

	id := inventoryID(
		req.Kind.Group, req.Kind.Kind,
		objectNamespace(req, objMeta), cmp.Or(objMeta.Name, req.Name),
	)
	return inventoryContains(inventory, id), true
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

	fetchCtx, cancel := context.WithTimeout(ctx, h.NamespaceFetchTimeout)
	defer cancel()

	// Metadata-only read: served from the metadata informer, so the cache
	// never stores namespace spec/status (see NamespaceMetadata).
	ns := NamespaceMetadata()
	if err := h.Client.Get(fetchCtx, client.ObjectKey{Name: namespace}, ns); err != nil {
		log.V(1).Info("could not read namespace for terminating check", "error", err)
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
	ctx context.Context, req admission.Request, objMeta metav1.ObjectMeta, fluxInfo FluxManagementInfo, log logr.Logger,
) decisionResult {
	fluxManagedFields, err := FluxManagedFields(objMeta.ManagedFields, ownedByHelmRelease(objMeta.Labels))
	if err != nil {
		log.Error(err, "failed to extract Flux managed fields")
		return decisionResult{false, ReasonDeniedManagedFieldsError, messageManagedFieldsError}
	}

	if fluxManagedFields.Empty() && !h.helmInstallFolded(ctx, req, objMeta, log) {
		log.V(1).Info("no Flux-managed fields found, label is inherited; allowing delete")
		return decisionResult{true, ReasonAllowedNoFluxManagedFields,
			"resource carries Flux labels by inheritance but was not applied by Flux; deletion allowed"}
	}

	// Recognised control-plane controllers (garbage collector, Job TTL/CronJob
	// cleanup) legitimately delete Flux-applied resources as part of normal
	// cluster lifecycle. Humans and tenants never carry these identities.
	if IsSystemController(req.UserInfo, h.SystemControllerSAs) {
		log.V(1).Info("delete by recognised control-plane controller; allowing")
		return decisionResult{true, ReasonAllowedSystemController,
			"deletion by a recognised Kubernetes control-plane controller"}
	}

	return denyf(ReasonDeniedDeleteFluxManaged,
		"cannot delete Flux-managed resource (managed by %s)", fluxOwnerKey(fluxInfo))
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
	// Reject non-Flux UPDATEs that introduce a new Flux SSA fieldManager or
	// expand an existing Flux manager's field ownership (e.g. kubectl apply
	// --server-side --field-manager=kustomize-controller). Runs before the
	// empty-managedFields check so inherited-label resources cannot be
	// retroactively forged with a Flux manager.
	flux, err := CompareFluxManagedFields(oldObjMeta.ManagedFields, objMeta.ManagedFields,
		ownedByHelmRelease(ownershipLabels(req, objMeta, oldObjMeta)), ownFluxFieldManager(req.UserInfo, h.FluxNamespace))
	if err != nil {
		log.Error(err, "failed to extract Flux managed fields")
		return decisionResult{false, ReasonDeniedManagedFieldsError, messageManagedFieldsError}
	}
	if flux, err = h.withFoldedHelmInstall(ctx, req, objMeta, oldObjMeta, flux, log); err != nil {
		log.Error(err, "failed to extract folded managed fields")
		return decisionResult{false, ReasonDeniedManagedFieldsError, messageManagedFieldsError}
	}
	fluxManagedFields, newFluxFields, addedFluxFields, spoofedMgr := flux.Old, flux.New, flux.Added, flux.SpoofedManager
	if spoofedMgr != "" {
		log.Info("non-Flux UPDATE spoofed Flux SSA fieldManager", "manager", spoofedMgr)
		return denyf(ReasonDeniedManagedFieldsTampered,
			"cannot spoof Flux SSA fieldManager %q (managed by %s)", spoofedMgr, fluxOwnerKey(fluxInfo))
	}
	if !addedFluxFields.Empty() {
		log.Info("non-Flux UPDATE expanded Flux SSA field ownership", "addedFields", describeFields(addedFluxFields))
		return denyf(ReasonDeniedManagedFieldsTampered,
			"cannot expand Flux SSA field ownership (managed by %s): %s", fluxOwnerKey(fluxInfo), describeFields(addedFluxFields))
	}

	if fluxManagedFields.Empty() {
		log.V(1).Info("no Flux-managed fields found in managedFields, allowing update")
		return decisionResult{true, ReasonAllowedNoFluxManagedFields, "no Flux-managed fields detected"}
	}

	// Protection-disabling metadata — the drift-prevention bypass annotation and
	// the Flux opt-out markers (reconcile: disabled, ssa: ignore, prune:
	// disabled, driftDetection: disabled) — must not be introduced by a non-Flux
	// UPDATE. It never overlaps the Flux field set (Flux never applied that
	// key), yet it would disarm drift prevention, or Flux's own reconciliation
	// of the object, for every subsequent request — a two-step bypass.
	if key, added := protectionDisablingMetadataAdded(oldObjMeta, objMeta); added {
		log.Info("protection-disabling metadata added by non-Flux requester", "key", key)
		return denyf(ReasonDeniedBypassAnnotationAdded,
			"%s must not be added by hand to a Flux-managed resource (managed by %s); "+
				"to bypass drift prevention, apply %s: %s via Git",
			key, fluxOwnerKey(fluxInfo), config.BypassAnnotation, config.BypassValue)
	}

	// Never let a non-Flux UPDATE strip or swap the Flux ownership labels, even
	// when the owning Kustomization's .spec.ignore waives broad paths such as
	// "/metadata/labels" or "".
	if !ownershipLabelsUnchanged(objMeta.Labels, oldObjMeta.Labels) {
		log.Info("non-Flux UPDATE attempted to modify Flux ownership labels")
		return denyf(ReasonDeniedUpdateFluxManaged,
			"cannot modify Flux ownership labels (managed by %s)", fluxOwnerKey(fluxInfo))
	}

	modifiedFields, parseDenied := parseAndDiff(req, log)
	if parseDenied != nil {
		return *parseDenied
	}

	// An object being deleted waits only for its finalizers: the deletion was
	// let through already, and whoever lifts a finalizer — its controller, or
	// an admin unblocking a stuck deletion — decides nothing about what Git
	// declares. Refused, a finalizer Git declares could never be removed: the
	// object stayed Terminating for good, Flux having no way to reach an object
	// it has pruned. (The API server accepts no new finalizer at that point.)
	deleting := fieldpath.NewSet()
	if IsBeingDeleted(oldObjMeta) {
		deleting = finalizerFields
	}
	declared := GetConflictingFields(modifiedFields, fluxManagedFields)
	conflict := WaiveIgnoredConflicts(declared, deleting)

	// Naming a new owner hands the object to the garbage collector, which
	// deletes it once that owner is gone (or at once when it never existed) —
	// under an identity the DELETE check lets through. Only the identities
	// allowed to delete Flux-applied objects may do so.
	ownerAdded := ownerReferenceAdded(oldObjMeta.OwnerReferences, objMeta.OwnerReferences) &&
		!IsSystemController(req.UserInfo, h.SystemControllerSAs)

	// The owning Kustomization may exclude some fields from drift detection via
	// .spec.ignore (Flux DriftIgnoreRules); Flux neither corrects nor reapplies
	// those, so the webhook must not block them either. Resolve the ignore set
	// only when there is something to waive, keeping the owner fetch off the
	// common no-conflict path. The same set is applied to the managedFields
	// tampering check below: a legitimate edit to an ignored field transfers that
	// field out of Flux's managedFields on the new object, which must not read as
	// tampering.
	ignoreSet := deleting
	if !conflict.Empty() || ownerAdded {
		ignoreSet = deleting.Union(h.driftIgnoreSet(ctx, req, oldObjMeta, fluxInfo, log))
	}

	if remaining := WaiveIgnoredConflicts(conflict, ignoreSet); !remaining.Empty() {
		log.Info("update conflicts with Flux-managed fields", "conflictingFields", describeFields(remaining))
		return denyf(ReasonDeniedUpdateFluxManaged,
			"cannot modify Flux-managed fields (managed by %s): %s", fluxOwnerKey(fluxInfo), describeFields(remaining))
	}

	// Only an ignore rule naming /metadata/ownerReferences itself waives the
	// owner check: a broad pointer ("" or /metadata) says nothing about letting
	// the garbage collector delete the object.
	if ownerAdded && !ignoreSet.Has(ownerReferencesPath) {
		log.Info("non-Flux UPDATE added an ownerReference to a Flux-applied resource")
		return denyf(ReasonDeniedOwnerReferenceAdded,
			"cannot add an ownerReference to a Flux-managed resource (managed by %s): "+
				"the garbage collector would delete it along with that owner; to allow it, list "+
				"/metadata/ownerReferences in the ignore rules of the owning Flux resource",
			fluxOwnerKey(fluxInfo))
	}

	// No (non-ignored) value conflict, yet the Flux entry shrank between old and
	// new: managedFields tampering (wiping .metadata.managedFields, or SSA-applying
	// a reduced config under the kustomize-/helm-controller manager name).
	// Legitimate ownership transfers only accompany a value change caught above —
	// so any remaining shrinkage (beyond ignored fields) would silently disarm the
	// field check for every later request.
	removed := WaiveIgnoredConflicts(fluxManagedFields.Difference(newFluxFields), ignoreSet)
	if !removed.Empty() {
		log.Info("update releases Flux-managed fields without a value change", "releasedFields", describeFields(removed))
		return denyf(ReasonDeniedManagedFieldsTampered,
			"cannot release Flux field ownership (managed by %s): %s", fluxOwnerKey(fluxInfo), describeFields(removed))
	}

	if !conflict.Empty() || ownerAdded {
		log.Info("update conflicts waived by Flux drift ignore rules",
			"waivedFields", conflict.String(), "ownerReferenceAdded", ownerAdded)
		return decisionResult{true, ReasonAllowedDriftIgnoredField,
			"modified fields are excluded from drift detection by the owning Flux resource's ignore rules"}
	}

	if !declared.Empty() {
		log.V(1).Info("finalizers lifted from an object being deleted, allowing", "fields", declared.String())
		return decisionResult{true, ReasonAllowedDeletionInProgress,
			"resource already being deleted; its finalizers may be removed"}
	}

	log.V(1).Info("update does not affect Flux-managed fields, allowing")
	return decisionResult{true, ReasonAllowedNoFieldConflict,
		"modified fields do not overlap with Flux-managed fields"}
}

// helmInstallFolded reports whether meta is an object of a Helm release whose
// helm-controller entry the API server folded away (see helmEntryFolded), on
// unless the HelmRelease itself says otherwise: only an inventory that could
// be read and does not list the object proves that it carries the labels by
// inheritance and happens to have many writers.
func (h *DriftPreventionHandler) helmInstallFolded(
	ctx context.Context, req admission.Request, meta metav1.ObjectMeta, log logr.Logger,
) bool {
	return helmEntryFolded(meta.ManagedFields) && h.helmReleaseDeclares(ctx, req, meta, log)
}

// helmReleaseDeclares reports whether the object may be one the HelmRelease
// named by the labels of meta installed: its inventory lists it, or cannot be
// read. An unreadable inventory proves nothing either way, and an object whose
// helm-controller entry is intact stays guarded without it — so does this one.
func (h *DriftPreventionHandler) helmReleaseDeclares(
	ctx context.Context, req admission.Request, meta metav1.ObjectMeta, log logr.Logger,
) bool {
	for _, info := range GetAllFluxManagementInfos(meta.Labels) {
		if info.ManagedBy != ManagedByHelmRelease {
			continue
		}
		if found, available := h.ownerInventoryContains(ctx, req, meta, info, log); found || !available {
			return true
		}
	}
	return false
}

// withFoldedHelmInstall completes flux for an object of a Helm release whose
// managedFields are folded, before or by this request, unless the HelmRelease
// inventory was read and does not list it. What the folded entry holds then stands for what Helm
// installed — along with what every other folded writer owned, which is pinned
// too until the next Helm upgrade writes a fresh entry: the safe side of not
// knowing. Counting it on the new object keeps the write that triggers the
// fold from being read as Flux releasing its fields.
func (h *DriftPreventionHandler) withFoldedHelmInstall(
	ctx context.Context, req admission.Request, objMeta, oldObjMeta metav1.ObjectMeta,
	flux FluxFieldChange, log logr.Logger,
) (FluxFieldChange, error) {
	foldedBefore, foldedAfter := helmEntryFolded(oldObjMeta.ManagedFields), helmEntryFolded(objMeta.ManagedFields)
	if flux.SpoofedManager != "" || (!foldedBefore && !foldedAfter) || !h.helmReleaseDeclares(ctx, req, oldObjMeta, log) {
		return flux, nil
	}
	log.Info("helm-controller's managedFields entry is folded; reading the folded entry as the Helm install")
	if foldedAfter {
		folded, err := foldedFields(objMeta.ManagedFields)
		if err != nil {
			return flux, err
		}
		flux.New = flux.New.Union(folded)
	}
	if foldedBefore {
		folded, err := foldedFields(oldObjMeta.ManagedFields)
		if err != nil {
			return flux, err
		}
		flux.Old = flux.Old.Union(folded)
	}
	return flux, nil
}

// maxDescribedFields bounds the field paths named in a denial and its log line:
// the request decides how many there are, and a hundred thousand of them made
// megabytes of response, log and garbage.
const maxDescribedFields = 20

// describeFields lists the first paths of set, and counts the rest.
func describeFields(set *fieldpath.Set) string {
	var b strings.Builder
	n := 0
	set.Iterate(func(p fieldpath.Path) {
		if n < maxDescribedFields {
			if n > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p.String())
		}
		n++
	})
	if n > maxDescribedFields {
		fmt.Fprintf(&b, "\n(and %d more)", n-maxDescribedFields)
	}
	return b.String()
}

// finalizerFields are the fields an object being deleted waits on: its
// finalizers and, for a Namespace, those of its spec, which the namespace
// controller empties through the finalize sub-resource.
var finalizerFields = fieldpath.NewSet(finalizersPath, fieldpath.MakePathOrDie("spec", "finalizers"))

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
	owner, ok := h.getOwner(ctx, fluxInfo, log)
	if !ok {
		return fieldpath.NewSet()
	}
	rules, err := parseOwnerIgnoreRules(owner, fluxInfo.ManagedBy)
	if err != nil {
		log.V(1).Info("malformed drift ignore rules; not waiving", "error", err)
		return fieldpath.NewSet()
	}

	gvk := schema.GroupVersionKind{Group: req.Kind.Group, Version: req.Kind.Version, Kind: req.Kind.Kind}
	ignoreSet, err := ignoreSetForObject(
		rules, gvk,
		oldObjMeta.Name, objectNamespace(req, oldObjMeta),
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
func parseAndDiff(req admission.Request, log logr.Logger) (*fieldpath.Set, *decisionResult) {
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

// ownershipLabelsUnchanged returns false if Flux management labels changed
// between old and new objects, indicating an ownership conflict.
func ownershipLabelsUnchanged(newLabels, oldLabels map[string]string) bool {
	for _, kind := range fluxOwnerKinds {
		if oldLabels[kind.nameLabel] != newLabels[kind.nameLabel] ||
			oldLabels[kind.namespaceLabel] != newLabels[kind.namespaceLabel] {
			return false
		}
	}
	return true
}

func extractMetadata(raw []byte, meta *metav1.ObjectMeta) error {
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

func (h *DriftPreventionHandler) shouldProcessNamespace(ctx context.Context, namespace string, log logr.Logger) bool {
	// Cluster-scoped objects (empty namespace) are always in scope: the
	// namespace label filter is a namespaced-only concept and must not trigger
	// a lookup of a namespace named "".
	if namespace == "" {
		return true
	}

	if slices.Contains(h.ExcludedNamespaces, namespace) {
		return false
	}

	if h.NamespaceLabel == "" {
		return true
	}

	fetchCtx, cancel := context.WithTimeout(ctx, h.NamespaceFetchTimeout)
	defer cancel()

	// Metadata-only read, like namespaceIsTerminating: the label filter needs
	// nothing beyond metadata.
	ns := NamespaceMetadata()
	if err := h.Client.Get(fetchCtx, client.ObjectKey{Name: namespace}, ns); err != nil {
		log.Error(err, "failed to get namespace")
		return true
	}

	return h.namespaceLabelsMatch(ns.Labels)
}

func (h *DriftPreventionHandler) namespaceLabelsMatch(labels map[string]string) bool {
	value, ok := labels[h.NamespaceLabel]
	return ok && (h.NamespaceLabelValue == "" || value == h.NamespaceLabelValue)
}
