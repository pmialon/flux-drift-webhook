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
	"slices"
	"strings"

	"github.com/pmialon/flux-drift-webhook/internal/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// ManagedBy values identifying which Flux controller owns a resource.
const (
	ManagedByKustomization = "kustomization"
	ManagedByHelmRelease   = "helmrelease"
)

// fluxOwnerKind gathers what distinguishes one kind of owning Flux object from
// the other, so that each fact is stated once.
type fluxOwnerKind struct {
	managedBy string
	// nameLabel and namespaceLabel are the ownership labels the reconciler sets
	// on the objects it applies.
	nameLabel, namespaceLabel string
	// controller is the core reconciler's service account in the Flux namespace.
	controller string
	// gvk is the owning object, as read through the cache.
	gvk schema.GroupVersionKind
	// ignorePath is where the owning object lists its drift-ignore rules.
	ignorePath []string
}

// fluxOwnerKinds is ordered by precedence: Kustomization wins on an object
// carrying both sets of labels.
var fluxOwnerKinds = []fluxOwnerKind{
	{
		managedBy:      ManagedByKustomization,
		nameLabel:      config.KustomizeLabelName,
		namespaceLabel: config.KustomizeLabelNamespace,
		controller:     FluxKustomizeManager,
		gvk:            schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"},
		ignorePath:     []string{"spec", fieldIgnore},
	},
	{
		managedBy:      ManagedByHelmRelease,
		nameLabel:      config.HelmLabelName,
		namespaceLabel: config.HelmLabelNamespace,
		controller:     FluxHelmManager,
		gvk:            schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"},
		ignorePath:     []string{"spec", "driftDetection", fieldIgnore},
	},
}

// ownerKind returns the entry for a ManagedBy value.
func ownerKind(managedBy string) (fluxOwnerKind, bool) {
	for _, kind := range fluxOwnerKinds {
		if kind.managedBy == managedBy {
			return kind, true
		}
	}
	return fluxOwnerKind{}, false
}

// FluxManagementInfo describes whether a resource is Flux-managed and, if so,
// which controller owns it.
type FluxManagementInfo struct {
	IsManaged      bool
	ManagedBy      string // ManagedByKustomization or ManagedByHelmRelease
	ControllerName string
	ControllerNS   string
}

// GetFluxManagementInfo returns Flux ownership info for the given labels.
// Kustomisation takes precedence when both label sets are present.
func GetFluxManagementInfo(labels map[string]string) FluxManagementInfo {
	if infos := GetAllFluxManagementInfos(labels); len(infos) > 0 {
		return infos[0]
	}
	return FluxManagementInfo{}
}

// GetAllFluxManagementInfos returns all Flux ownership entries present in
// labels, ordered with Kustomization first and HelmRelease second. This allows
// dual-labelled objects (for example a resource carrying both Kustomization
// and HelmRelease labels) to authenticate either owning reconciler without
// granting cross-controller access to single-labelled resources. Empty label
// values are ignored so a blank Kustomization label cannot mask a HelmRelease
// owner.
func GetAllFluxManagementInfos(labels map[string]string) []FluxManagementInfo {
	var infos []FluxManagementInfo
	for _, kind := range fluxOwnerKinds {
		if name := labels[kind.nameLabel]; name != "" {
			infos = append(infos, FluxManagementInfo{
				IsManaged:      true,
				ManagedBy:      kind.managedBy,
				ControllerName: name,
				ControllerNS:   labels[kind.namespaceLabel],
			})
		}
	}
	return infos
}

// ownedByHelmRelease reports whether the labels name a HelmRelease among the
// owners, alone or next to a Kustomization.
func ownedByHelmRelease(labels map[string]string) bool {
	return slices.ContainsFunc(GetAllFluxManagementInfos(labels), func(info FluxManagementInfo) bool {
		return info.ManagedBy == ManagedByHelmRelease
	})
}

// HasBypassAnnotation reports whether the bypass annotation is set to the
// disabling value.
func HasBypassAnnotation(annotations map[string]string) bool {
	return annotations[config.BypassAnnotation] == config.BypassValue
}

// IsBeingDeleted reports whether the object has a deletion timestamp set.
func IsBeingDeleted(obj metav1.ObjectMeta) bool {
	return obj.DeletionTimestamp != nil
}

// IsReconcileDisabled reports whether kustomize-controller is told to skip the
// object (kustomize.toolkit.fluxcd.io/reconcile: disabled).
func IsReconcileDisabled(annotations map[string]string) bool {
	return annotations[config.KustomizeReconcileAnnotation] == config.ReconcileDisabledValue
}

// fluxOptOutMarkers is the metadata Flux honours on the in-cluster object to
// stop reconciling it. Flux looks each pair up in labels and annotations alike
// and compares the value case-insensitively (fluxcd/pkg/ssa
// utils.AnyInMetadata), so a guard watching only the exact-case annotation
// would miss the label and "Disabled" spellings Flux obeys just the same.
var fluxOptOutMarkers = []struct{ key, value string }{
	// kustomize-controller no longer applies nor prunes the object.
	{config.KustomizeReconcileAnnotation, config.ReconcileDisabledValue},
	{"kustomize.toolkit.fluxcd.io/ssa", "ignore"},
	// kustomize-controller no longer prunes the object once Git drops it.
	{"kustomize.toolkit.fluxcd.io/prune", "disabled"},
	// helm-controller no longer detects nor corrects drift on the object.
	{"helm.toolkit.fluxcd.io/driftDetection", "disabled"},
	// Helm itself (not Flux) no longer deletes the object when an upgrade,
	// rollback or uninstall drops it: it reads the annotation on the live
	// object.
	{"helm.sh/resource-policy", "keep"},
}

// hasFluxOptOut reports whether meta carries the marker the way Flux reads it.
func hasFluxOptOut(meta metav1.ObjectMeta, key, value string) bool {
	matches := func(got string) bool { return strings.EqualFold(strings.TrimSpace(got), value) }
	return matches(meta.Labels[key]) || matches(meta.Annotations[key])
}

// protectionDisablingMetadataAdded reports whether the new object introduces
// metadata that switches protection off — the drift-prevention bypass
// annotation, or a Flux opt-out marker that makes Flux stop reconciling the
// object — absent from the old object, returning the offending key.
//
// The two annotations the webhook itself honours as a waiver are compared in
// the exact spelling it honours, before the markers are compared the way Flux
// reads them: an object already carrying `reconcile: Disabled` as a label is
// skipped by Flux and still guarded here, and must not be handed the exact
// annotation on the grounds that "the marker was already there".
func protectionDisablingMetadataAdded(oldMeta, newMeta metav1.ObjectMeta) (string, bool) {
	if !HasBypassAnnotation(oldMeta.Annotations) && HasBypassAnnotation(newMeta.Annotations) {
		return config.BypassAnnotation, true
	}
	if !IsReconcileDisabled(oldMeta.Annotations) && IsReconcileDisabled(newMeta.Annotations) {
		return config.KustomizeReconcileAnnotation, true
	}
	for _, m := range fluxOptOutMarkers {
		if !hasFluxOptOut(oldMeta, m.key, m.value) && hasFluxOptOut(newMeta, m.key, m.value) {
			return m.key, true
		}
	}
	return "", false
}

// ownerReferenceAdded reports whether newRefs names an owner absent from
// oldRefs. The garbage collector resolves an owner by API group, kind, name
// and uid, so altering any of them on an existing reference counts as a new
// owner; controller and blockOwnerDeletion do not, nor does the version: an
// operator rewriting its references after a CRD version bump (Cluster API
// does) names the same owner.
func ownerReferenceAdded(oldRefs, newRefs []metav1.OwnerReference) bool {
	type owner struct {
		group, kind, name string
		uid               types.UID
	}
	identity := func(r metav1.OwnerReference) owner {
		return owner{apiGroup(r.APIVersion), r.Kind, r.Name, r.UID}
	}
	known := make(map[owner]struct{}, len(oldRefs))
	for _, o := range oldRefs {
		known[identity(o)] = struct{}{}
	}
	return slices.ContainsFunc(newRefs, func(n metav1.OwnerReference) bool {
		_, was := known[identity(n)]
		return !was
	})
}

// apiGroup returns the group of an apiVersion ("" for the core group).
func apiGroup(apiVersion string) string {
	group, _, found := strings.Cut(apiVersion, "/")
	if !found {
		return ""
	}
	return group
}
