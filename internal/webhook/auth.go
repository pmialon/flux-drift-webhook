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

	authenticationv1 "k8s.io/api/authentication/v1"
)

// ParseServiceAccount extracts the namespace and name from a service-account
// username (system:serviceaccount:<ns>:<name>), validating both the username
// format and system:serviceaccounts group membership as defence-in-depth.
func ParseServiceAccount(userInfo authenticationv1.UserInfo) (namespace, name string, ok bool) {
	if !strings.HasPrefix(userInfo.Username, "system:serviceaccount:") {
		return "", "", false
	}

	parts := strings.Split(userInfo.Username, ":")
	if len(parts) != 4 {
		return "", "", false
	}

	if !slices.Contains(userInfo.Groups, "system:serviceaccounts") {
		return "", "", false
	}

	return parts[2], parts[3], true
}

// IsOwningFluxController reports whether the request comes from the specific
// core Flux controller responsible for managedBy running in fluxNamespace:
// kustomize-controller for Kustomization-owned objects and helm-controller for
// HelmRelease-owned objects. Non-reconciling Flux controllers (such as
// source-controller or notification-controller) and mismatched controllers do
// not match.
func IsOwningFluxController(userInfo authenticationv1.UserInfo, fluxNamespace, managedBy string) bool {
	ns, name, ok := ParseServiceAccount(userInfo)
	kind, known := ownerKind(managedBy)
	return ok && known && ns == fluxNamespace && name == kind.controller
}

// ownFluxFieldManager returns the field manager userInfo applies under when it
// is one of the Flux reconcilers running in fluxNamespace, and "" for anyone
// else. A reconciler writing under its own name is not spoofing it:
// helm-controller records the finalizer it puts on a HelmRelease under
// "helm-controller", whoever applied that HelmRelease.
func ownFluxFieldManager(userInfo authenticationv1.UserInfo, fluxNamespace string) string {
	for _, kind := range fluxOwnerKinds {
		if IsOwningFluxController(userInfo, fluxNamespace, kind.managedBy) {
			return kind.controller
		}
	}
	return ""
}

// IsSystemController reports whether userInfo is a recognised Kubernetes
// control-plane controller that legitimately acts on Flux-labelled objects as
// part of normal cluster lifecycle: creating resources that merely inherit a
// parent's Flux labels (endpoints/endpointslice controllers), or deleting
// Flux-applied resources (the garbage collector during cascade deletion, the
// TTL-after-finished and CronJob controllers cleaning up completed Jobs, the
// apiserver's CRD finalizer removing instances of a deleted CRD).
// entries is the effective allow-list (built-in defaults union
// operator-configured) of "namespace:name" service-account shorthands or full
// usernames for non-SA component identities (e.g. system:apiserver, or
// system:kube-controller-manager when KCM runs without
// --use-service-account-credentials).
func IsSystemController(userInfo authenticationv1.UserInfo, entries []string) bool {
	// Non-SA component identities authenticate with reserved "system:"
	// usernames, never issued to users or tenants. The prefix guard stops a
	// crafted external username from matching a namespace:name shorthand.
	if strings.HasPrefix(userInfo.Username, "system:") &&
		!strings.HasPrefix(userInfo.Username, "system:serviceaccount:") &&
		slices.Contains(entries, userInfo.Username) {
		return true
	}
	ns, name, ok := ParseServiceAccount(userInfo)
	if !ok {
		return false
	}
	// The inverse guard: a namespace:name shorthand must never match a
	// full-username entry. "system" is a legal, unreserved namespace name, so
	// a ServiceAccount named "apiserver" in a namespace named "system" renders
	// the shorthand "system:apiserver" — a default full-username entry — and
	// would otherwise be treated as the apiserver itself. Entries carrying the
	// reserved "system:" prefix are therefore skipped when comparing against
	// the shorthand (built-in shorthands are all "kube-system:…"; the
	// consequence is that a namespace literally named "system" cannot be
	// allow-listed via --system-controller-sas shorthand).
	shorthand := ns + ":" + name
	for _, entry := range entries {
		if strings.HasPrefix(entry, "system:") {
			continue
		}
		if entry == shorthand {
			return true
		}
	}
	return false
}
