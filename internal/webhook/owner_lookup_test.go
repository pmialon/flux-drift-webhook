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
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/pmialon/flux-drift-webhook/internal/config"
	"github.com/pmialon/flux-drift-webhook/internal/metrics"
)

var helmReleaseGVK = schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}

// ownerObject builds a raw Kustomization or HelmRelease, as the API server
// serves it.
func ownerObject(gvk schema.GroupVersionKind, namespace, name string, fields map[string]any) *unstructured.Unstructured {
	owner := &unstructured.Unstructured{Object: runtime.DeepCopyJSON(fields)}
	owner.SetGroupVersionKind(gvk)
	owner.SetNamespace(namespace)
	owner.SetName(name)
	return owner
}

// inventoryOf builds a raw .status.inventory listing the ids.
func inventoryOfIDs(ids ...string) map[string]any {
	entries := make([]any, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, map[string]any{"id": id, "v": "v1"})
	}
	return map[string]any{"status": map[string]any{"inventory": map[string]any{"entries": entries}}}
}

// ownerClient returns a fake client serving the owners, which answers NotFound
// for any other Kustomization or HelmRelease.
func ownerClient(owners ...*unstructured.Unstructured) client.WithWatch {
	scheme := runtime.NewScheme()
	for _, gvk := range []schema.GroupVersionKind{kustomizationGVK, helmReleaseGVK} {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, owner := range owners {
		builder = builder.WithObjects(owner)
	}
	return builder.Build()
}

// countingClient wraps inner, counts the owner reads and answers them with
// answer when it returns a non-nil error.
func countingClient(inner client.WithWatch, reads *atomic.Int64, answer func(gvk schema.GroupVersionKind) error) client.Client {
	return interceptor.NewClient(inner, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			reads.Add(1)
			if answer != nil {
				if err := answer(obj.GetObjectKind().GroupVersionKind()); err != nil {
					return err
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

// counterTotal sums every series of one counter family.
func counterTotal(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var total float64
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, m := range family.GetMetric() {
			total += m.GetCounter().GetValue()
		}
	}
	return total
}

const (
	lookupErrorsMetric = "flux_drift_webhook_owner_lookup_errors_total"
)

// withRegistry gives the handler metrics that can be read back.
func withRegistry(h *DriftPreventionHandler) *prometheus.Registry {
	reg := prometheus.NewRegistry()
	h.Metrics = metrics.NewMetricsWithRegistry(reg)
	return reg
}

func kustomizeLabels(namespace, name string) map[string]string {
	return map[string]string{config.KustomizeLabelName: name, config.KustomizeLabelNamespace: namespace}
}

// relabel is the UPDATE by which a reconciler takes over a Flux-applied Pod:
// the same object with other ownership labels.
func relabel(from, to map[string]string, user admission.Request) admission.Request {
	req := createAdmissionRequest(admissionv1.Update,
		runtime.RawExtension{Raw: buildTestJSON(to, nil, fluxKustomizeManagedFields(), nil)}, "default", "test-pod")
	req.OldObject = runtime.RawExtension{Raw: buildTestJSON(from, nil, fluxKustomizeManagedFields(), nil)}
	req.UserInfo = user.UserInfo
	req.DryRun = user.DryRun
	return req
}

func as(user string, dryRun bool) admission.Request {
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UserInfo: saUser(user), DryRun: &dryRun,
	}}
}

// --- change 1: one compact shape -------------------------------------------

// What a tenant can make arbitrarily large is held as text: no decoded map or
// slice survives the transform for the inventory nor for the ignore rules, and
// rules over the cap are replaced by a marker that parses to an error.
func TestCompactOwner_HoldsTextNotTrees(t *testing.T) {
	const entries = 20000
	ids := make([]string, entries)
	for i := range ids {
		ids[i] = fmt.Sprintf("team-a_app-%05d_apps_Deployment", i)
	}
	rules := make([]any, 0, 4000)
	for i := range 4000 {
		rules = append(rules, map[string]any{"paths": []any{fmt.Sprintf("/spec/field-%04d", i)}})
	}
	if text, _ := json.Marshal(rules); len(text) <= maxIgnoreRulesBytes {
		t.Fatalf("fixture too small: %d bytes of rules", len(text))
	}

	fields := inventoryOfIDs(ids...)
	fields["spec"] = map[string]any{
		"ignore":         rules,
		"driftDetection": map[string]any{"mode": "enabled", "ignore": rules},
	}
	compact := compactOwner(ownerObject(kustomizationGVK, "team-a", "apps", fields))

	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				walk(path+"."+k, child)
			}
		case []any:
			t.Errorf("%s holds a decoded list of %d items", path, len(v))
		}
	}
	walk("spec", compact.Object["spec"])
	walk("status", compact.Object["status"])
	if size := len(compact.Object["status"].(map[string]any)); size != 1 {
		t.Errorf("status keeps %d fields, want the inventory only", size)
	}

	inventory, _, _ := unstructured.NestedString(compact.Object, "status", "inventory")
	if want := entries*len("\n"+ids[0]) + 1; len(inventory) != want {
		t.Errorf("inventory text is %d bytes, want %d (ids and delimiters only)", len(inventory), want)
	}
	for _, id := range []string{ids[0], ids[entries/2], ids[entries-1]} {
		if !inventoryContains(inventory, id) {
			t.Errorf("id %q lost by the transform", id)
		}
	}
	// A prefix, a suffix or two ids at once are not ids.
	for _, id := range []string{"team-a_app-00001_apps", "app-00001_apps_Deployment", ids[1] + "\n" + ids[2], ""} {
		if inventoryContains(inventory, id) {
			t.Errorf("inventoryContains(%q) = true", id)
		}
	}

	for _, kind := range fluxOwnerKinds {
		if text, _, _ := unstructured.NestedString(compact.Object, kind.ignorePath...); text != ignoreRulesUnusable {
			t.Errorf("%v = %.40q, want the over-cap marker", kind.ignorePath, text)
		}
		if rules, err := parseOwnerIgnoreRules(compact, kind.managedBy); err == nil || rules != nil {
			t.Errorf("parseOwnerIgnoreRules(%s) = (%d rules, %v), want an error", kind.managedBy, len(rules), err)
		}
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(compact.Object, "spec", "driftDetection", "mode"); found {
		t.Error("spec.driftDetection keeps more than its ignore list")
	}
}

// The cap is on the JSON text: rules at the cap are kept and decoded, one more
// byte and the owner waives nothing.
func TestCompactOwner_IgnoreRulesCap(t *testing.T) {
	rulesOfSize := func(size int) []any {
		const envelope = len(`[{"paths":["/"]}]`)
		return []any{map[string]any{"paths": []any{"/" + strings.Repeat("a", size-envelope)}}}
	}
	for _, tt := range []struct {
		size int
		kept bool
	}{{maxIgnoreRulesBytes, true}, {maxIgnoreRulesBytes + 1, false}} {
		rules := rulesOfSize(tt.size)
		if text, _ := json.Marshal(rules); len(text) != tt.size {
			t.Fatalf("fixture is %d bytes, want %d", len(text), tt.size)
		}
		owner := ownerObject(kustomizationGVK, "flux-system", "my-app", map[string]any{"spec": map[string]any{"ignore": rules}})
		parsed, err := parseOwnerIgnoreRules(owner, ManagedByKustomization)
		if kept := err == nil && len(parsed) == 1; kept != tt.kept {
			t.Errorf("%d bytes of rules: parsed %d rules, error %v; want kept=%v", tt.size, len(parsed), err, tt.kept)
		}
	}
}

// An owner over the cap waives nothing; the same edit under the same rule is
// waived when the rules fit.
func TestHandle_IgnoreRulesOverCapWaiveNothing(t *testing.T) {
	filler := func(n int) []any {
		rules := make([]any, 0, 1+n)
		rules = append(rules, ignoreEntry(nil, "/spec/replicas"))
		for i := range n {
			rules = append(rules, ignoreEntry(nil, fmt.Sprintf("/spec/field-%04d", i)))
		}
		return rules
	}
	oldRaw := deploymentJSON(fluxKustomizeLabels, fluxManagedReplicasFields(), "nginx:1.0", 1)
	newRaw := deploymentJSON(fluxKustomizeLabels, fluxManagedReplicasFields(), "nginx:1.0", 5)

	for _, tt := range []struct {
		rules int
		want  string
	}{{100, ReasonAllowedDriftIgnoredField}, {4000, ReasonDeniedUpdateFluxManaged}} {
		handler := newHandlerWithOwnerIgnore(t, filler(tt.rules)...)
		if got := recordedDecision(t, handler, deploymentUpdateRequest(oldRaw, newRaw)); got != tt.want {
			t.Errorf("%d ignore rules: decision = %q, want %q", tt.rules, got, tt.want)
		}
	}
}

// Edge shapes of the two compacted fields, and what the readers make of them.
func TestCompactOwner_EdgeShapes(t *testing.T) {
	inventory := func(value any) (string, bool) {
		compact := compactOwner(&unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"inventory": value}}})
		text, found, _ := unstructured.NestedString(compact.Object, "status", "inventory")
		return text, found
	}
	for name, tt := range map[string]struct {
		raw   any
		want  string
		found bool
	}{
		"no entries":       {map[string]any{"entries": []any{}}, "", false},
		"entries missing":  {map[string]any{}, "", false},
		"not an object":    {[]any{"x"}, "", false},
		"entries a string": {map[string]any{"entries": "x"}, "", false},
		// Entries without a usable id make the inventory readable and match
		// nothing, as before: the CREATE is a derived object, not a failure.
		"no usable id": {map[string]any{"entries": []any{"x", map[string]any{}, map[string]any{"id": int64(7)}, map[string]any{"id": ""}}}, "\n", true},
		// A newline cannot be smuggled in to list two ids with one entry.
		"newline in id": {map[string]any{"entries": []any{map[string]any{"id": "a\nb"}, map[string]any{"id": "c"}}}, "\nc\n", true},
	} {
		if got, found := inventory(tt.raw); got != tt.want || found != tt.found {
			t.Errorf("%s: inventory = (%q, %v), want (%q, %v)", name, got, found, tt.want, tt.found)
		}
	}

	for name, tt := range map[string]struct {
		spec    map[string]any
		wantErr bool
		rules   int
	}{
		"empty list":             {map[string]any{"ignore": []any{}}, false, 0},
		"null":                   {map[string]any{"ignore": nil}, true, 0},
		"an object":              {map[string]any{"ignore": map[string]any{"paths": []any{"/spec"}}}, true, 0},
		"a number":               {map[string]any{"ignore": int64(1)}, true, 0},
		"text that is not rules": {map[string]any{"ignore": "/spec"}, true, 0},
		"one rule":               {map[string]any{"ignore": []any{map[string]any{"paths": []any{"/spec"}}}}, false, 1},
	} {
		owner := &unstructured.Unstructured{Object: map[string]any{"spec": tt.spec}}
		rules, err := parseOwnerIgnoreRules(owner, ManagedByKustomization)
		if (err != nil) != tt.wantErr || len(rules) != tt.rules {
			t.Errorf("%s: parseOwnerIgnoreRules = (%d rules, %v), want (%d rules, error %v)", name, len(rules), err, tt.rules, tt.wantErr)
		}
	}

	// serviceAccountName is kept only as a string.
	compact := compactOwner(&unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"serviceAccountName": map[string]any{"big": "tree"}},
	}})
	if _, found := compact.Object["spec"]; found {
		t.Errorf("a non-string serviceAccountName survived: %#v", compact.Object["spec"])
	}
}

// compactOwner on a compact owner returns the very same object: that is what
// makes normalising on every read free, and what keeps the handler's hands off
// the cache's object.
func TestCompactOwner_Idempotent(t *testing.T) {
	fields := inventoryOfIDs("default_test-pod__Pod")
	fields["spec"] = map[string]any{
		"serviceAccountName": "tenant",
		"path":               "./apps",
		"ignore":             []any{ignoreEntry(nil, "/spec/replicas")},
		"driftDetection":     map[string]any{"mode": "enabled", "ignore": []any{ignoreEntry(nil, "/spec/replicas")}},
	}
	raw := ownerObject(kustomizationGVK, "team-a", "apps", fields)
	raw.SetAnnotations(map[string]string{"a": "b"})

	once := compactOwner(raw)
	if once == raw {
		t.Fatal("a raw owner was taken for a compact one")
	}
	if !ownerIsCompact(once.Object) {
		t.Fatalf("output is not compact: %#v", once.Object)
	}
	if twice := compactOwner(once); twice != once {
		t.Error("a compact owner was rebuilt")
	}
	if allocs := testing.AllocsPerRun(100, func() { compactOwner(once) }); allocs > 12 {
		t.Errorf("compactOwner on a compact owner allocates %v times", allocs)
	}

	// Anything the transform does not emit makes an owner raw again.
	for name, mutate := range map[string]func(obj map[string]any){
		"extra spec field":   func(obj map[string]any) { obj["spec"].(map[string]any)["path"] = "./apps" },
		"extra status field": func(obj map[string]any) { obj["status"].(map[string]any)["conditions"] = "x" },
		"annotations":        func(obj map[string]any) { obj["metadata"].(map[string]any)["annotations"] = map[string]any{} },
		"decoded inventory":  func(obj map[string]any) { obj["status"].(map[string]any)["inventory"] = map[string]any{} },
		"decoded rules":      func(obj map[string]any) { obj["spec"].(map[string]any)["ignore"] = []any{} },
		"other drift fields": func(obj map[string]any) {
			obj["spec"].(map[string]any)["driftDetection"].(map[string]any)["mode"] = "x"
		},
		"top-level field": func(obj map[string]any) { obj["data"] = "x" },
		"empty section":   func(obj map[string]any) { obj["status"] = map[string]any{} },
	} {
		obj := once.DeepCopy().Object
		mutate(obj)
		if ownerIsCompact(obj) {
			t.Errorf("%s: still taken for compact", name)
		}
	}
}

// The handler decides the same whether its client hands back raw owners (an
// uncached client, the fake one) or the cache's transformed ones.
func TestHandle_SameDecisionsOnRawAndCachedOwners(t *testing.T) {
	podCreate := func(user string) admission.Request {
		req := createAdmissionRequest(admissionv1.Create, createTestObject(fluxKustomizeLabels, nil), "default", "test-pod")
		req.UserInfo = saUser(user)
		return req
	}
	scale := deploymentUpdateRequest(
		deploymentJSON(fluxKustomizeLabels, fluxManagedReplicasFields(), "nginx:1.0", 1),
		deploymentJSON(fluxKustomizeLabels, fluxManagedReplicasFields(), "nginx:1.0", 5))
	tenantScale := scale
	tenantScale.UserInfo = saUser("system:serviceaccount:flux-system:tenant")

	for name, tt := range map[string]struct {
		owner map[string]any
		req   admission.Request
		want  string
	}{
		"id in inventory":     {inventoryOfIDs("default_test-pod__Pod"), podCreate("system:serviceaccount:vm:operator"), ReasonDeniedCreateFluxLabels},
		"id not in inventory": {inventoryOfIDs("default_other__Pod"), podCreate("system:serviceaccount:vm:operator"), ReasonAllowedNotInOwnerInventory},
		"empty inventory":     {inventoryOfIDs(), podCreate("system:serviceaccount:vm:operator"), ReasonDeniedCreateInventoryUnavail},
		"no status":           {map[string]any{}, podCreate("system:serviceaccount:vm:operator"), ReasonDeniedCreateInventoryUnavail},
		"ignored field": {map[string]any{"spec": map[string]any{"ignore": []any{ignoreEntry(nil, "/spec/replicas")}}},
			scale, ReasonAllowedDriftIgnoredField},
		"field not ignored": {map[string]any{"spec": map[string]any{"ignore": []any{ignoreEntry(nil, "/spec/paused")}}},
			scale, ReasonDeniedUpdateFluxManaged},
		"named service account": {map[string]any{"spec": map[string]any{"serviceAccountName": "tenant"}},
			tenantScale, ReasonAllowedOwningFluxController},
		"another service account named": {map[string]any{"spec": map[string]any{"serviceAccountName": "other"}},
			tenantScale, ReasonDeniedUpdateFluxManaged},
	} {
		raw := ownerObject(kustomizationGVK, "flux-system", "my-app", tt.owner)
		cached, err := cacheTransform(raw.DeepCopy())
		if err != nil {
			t.Fatalf("%s: cacheTransform: %v", name, err)
		}
		for shape, owner := range map[string]*unstructured.Unstructured{"raw": raw, "cached": cached.(*unstructured.Unstructured)} {
			handler := newTestHandler()
			handler.Client = ownerClient(owner)
			if got := recordedDecision(t, handler, tt.req); got != tt.want {
				t.Errorf("%s, %s owner: decision = %q, want %q", name, shape, got, tt.want)
			}
		}
	}
}

// --- change 2: the cache's own object, read-only ----------------------------

// sharedOwnerClient serves one owner the way the informer cache does: its own
// object unless the caller asks for a copy by not opting out of it.
type sharedOwnerClient struct {
	client.Client
	owner  *unstructured.Unstructured
	copies atomic.Int64
}

func (c *sharedOwnerClient) Get(_ context.Context, key client.ObjectKey, out client.Object, opts ...client.GetOption) error {
	if key.Name != c.owner.GetName() || key.Namespace != c.owner.GetNamespace() {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "Kustomization"}, key.Name)
	}
	var get client.GetOptions
	get.ApplyOptions(opts)
	served := c.owner
	if get.UnsafeDisableDeepCopy == nil || !*get.UnsafeDisableDeepCopy {
		c.copies.Add(1)
		served = served.DeepCopy()
	}
	*out.(*unstructured.Unstructured) = *served
	return nil
}

// bigOwner is the cached form of a Kustomization with a large inventory, ignore
// rules and an impersonated reconciler.
func bigOwner(t testing.TB, entries int) *unstructured.Unstructured {
	t.Helper()
	ids := make([]string, entries)
	for i := range ids {
		ids[i] = fmt.Sprintf("default_app-%05d_apps_Deployment", i)
	}
	fields := inventoryOfIDs(ids...)
	fields["spec"] = map[string]any{
		"serviceAccountName": "tenant",
		"ignore":             []any{ignoreEntry(nil, "/spec/replicas")},
	}
	cached, err := cacheTransform(ownerObject(kustomizationGVK, "flux-system", "my-app", fields))
	if err != nil {
		t.Fatalf("cacheTransform: %v", err)
	}
	return cached.(*unstructured.Unstructured)
}

// Requests sharing one cached owner read it concurrently and leave it as they
// found it. Run under -race: a write to the shared object is a data race with
// the other readers.
func TestHandle_SharedOwnerIsNeverCopiedNorMutated(t *testing.T) {
	shared := &sharedOwnerClient{owner: bigOwner(t, 20000)}
	snapshot := shared.owner.DeepCopy()

	handler := newTestHandlerWithSystemSAs()
	handler.Client = shared

	tenant := saUser("system:serviceaccount:flux-system:tenant")
	stranger := saUser("system:serviceaccount:flux-system:stranger")
	oldRaw := deploymentJSON(fluxKustomizeLabels, fluxManagedReplicasFields(), "nginx:1.0", 1)
	newRaw := deploymentJSON(fluxKustomizeLabels, fluxManagedReplicasFields(), "nginx:1.0", 5)
	requests := map[string]admission.Request{}
	for name, user := range map[string]string{"tenant": tenant.Username, "stranger": stranger.Username} {
		create := createAdmissionRequest(admissionv1.Create, createTestObject(fluxKustomizeLabels, nil), "default", "test-pod")
		update := deploymentUpdateRequest(oldRaw, newRaw)
		remove := createAdmissionRequest(admissionv1.Delete, runtime.RawExtension{}, "default", "test-pod")
		remove.OldObject = runtime.RawExtension{Raw: buildTestJSON(fluxKustomizeLabels, nil, fluxKustomizeManagedFields(), nil)}
		for op, req := range map[string]admission.Request{"create": create, "update": update, "delete": remove} {
			req.UserInfo = saUser(user)
			requests[name+" "+op] = req
		}
	}
	want := map[string]bool{
		"tenant create": true, "tenant update": true, "tenant delete": true,
		"stranger create": true, // not in the inventory: a derived object
		"stranger update": true, // .spec.replicas is ignored by the owner
		"stranger delete": false,
	}

	var wg sync.WaitGroup
	for range 8 {
		for name, req := range requests {
			wg.Go(func() {
				if got := handler.Handle(context.Background(), req).Allowed; got != want[name] {
					t.Errorf("%s: allowed = %v, want %v", name, got, want[name])
				}
			})
		}
	}
	wg.Wait()

	if n := shared.copies.Load(); n != 0 {
		t.Errorf("%d owner reads asked the cache for a deep copy", n)
	}
	if !reflect.DeepEqual(shared.owner, snapshot) {
		t.Error("the cached owner was mutated by the handler")
	}
}

// The option that skips the cache's copy changes nothing on a client that is
// not a cache: the fake client still hands back an object of its own.
func TestLookupOwner_NoCopyOptionHarmlessOffCache(t *testing.T) {
	handler := newTestHandler()
	handler.Client = ownerClient(ownerObject(kustomizationGVK, "flux-system", "my-app", inventoryOfIDs("a_b__Pod")))
	info := GetFluxManagementInfo(fluxKustomizeLabels)

	first, ok := handler.getOwner(context.Background(), info, logr.Discard())
	if !ok {
		t.Fatal("owner not read")
	}
	first.Object["status"] = "scribbled"
	second, _ := handler.getOwner(context.Background(), info, logr.Discard())
	if inventory, _, _ := unstructured.NestedString(second.Object, "status", "inventory"); !inventoryContains(inventory, "a_b__Pod") {
		t.Errorf("the fake client served a shared object: %#v", second.Object)
	}
}

// A service account outside the owner's namespace can be neither the named
// reconciler nor a fallback one: the owner is not read for it, and a read that
// never happened is not counted as a failed one.
func TestIsOwningFluxReconciler_SkipsLookupOutsideOwnerNamespace(t *testing.T) {
	for name, tt := range map[string]struct {
		user  string
		reads int64
	}{
		"other namespace":           {"system:serviceaccount:team-b:flux-reconciler", 0},
		"owner namespace":           {"system:serviceaccount:team-a:flux-reconciler", 1},
		"not a service account":     {"jane", 0},
		"core controller, no read":  {"system:serviceaccount:flux-system:kustomize-controller", 0},
		"another core controller":   {"system:serviceaccount:flux-system:helm-controller", 0},
		"owner namespace, any name": {"system:serviceaccount:team-a:whoever", 1},
	} {
		var reads atomic.Int64
		handler := newTestHandler()
		reg := withRegistry(handler)
		// The owner does not exist: every read that happens is a counted error.
		handler.Client = countingClient(ownerClient(), &reads, nil)

		req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{UserInfo: saUser(tt.user)}}
		info := GetFluxManagementInfo(kustomizeLabels("team-a", "apps"))
		handler.isOwningFluxReconciler(context.Background(), req, info, logr.Discard())

		if got := reads.Load(); got != tt.reads {
			t.Errorf("%s: %d owner reads, want %d", name, got, tt.reads)
		}
		if got := counterTotal(t, reg, lookupErrorsMetric); got != float64(tt.reads) {
			t.Errorf("%s: %v lookup errors counted, want %d", name, got, tt.reads)
		}
	}
}

// --- change 3: an owner kind that is not served ------------------------------

// On a cluster without helm-controller, a burst of requests naming a HelmRelease
// costs one discovery round-trip, not one each; every one of them is still
// counted as a failed lookup, and the kind is tried again after the window.
func TestLookupOwner_RemembersUnservedKind(t *testing.T) {
	var reads atomic.Int64
	served := false
	clock := time.Unix(1_700_000_000, 0)

	handler := newTestHandler()
	reg := withRegistry(handler)
	handler.now = func() time.Time { return clock }
	handler.Client = countingClient(
		ownerClient(
			ownerObject(helmReleaseGVK, "flux-system", "my-release", nil),
			ownerObject(kustomizationGVK, "flux-system", "my-app", nil),
		),
		&reads,
		func(gvk schema.GroupVersionKind) error {
			if gvk.Kind == "HelmRelease" && !served {
				return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
			}
			return nil
		})

	helm := GetFluxManagementInfo(fluxHelmLabels)
	kustomize := GetFluxManagementInfo(fluxKustomizeLabels)
	lookups := func(info FluxManagementInfo, n int) (found int) {
		for range n {
			owner, absent := handler.lookupOwner(context.Background(), info, logr.Discard())
			if absent {
				t.Error("an unserved kind must not prove its owners absent")
			}
			if owner != nil {
				found++
			}
		}
		return found
	}

	if found := lookups(helm, 50); found != 0 || reads.Load() != 1 {
		t.Errorf("50 lookups of an unserved kind: %d found, %d client reads; want 0 and 1", found, reads.Load())
	}
	if got := counterTotal(t, reg, lookupErrorsMetric); got != 50 {
		t.Errorf("%v lookup errors counted, want 50: a remembered answer is still an unreadable owner", got)
	}

	// The other kind is served and unaffected.
	if found := lookups(kustomize, 3); found != 3 || reads.Load() != 4 {
		t.Errorf("served kind: %d found of 3, %d client reads in all; want 3 and 4", found, reads.Load())
	}

	// helm-controller gets installed: not seen within the window...
	served = true
	clock = clock.Add(ownerKindUnservedTTL - time.Second)
	if found := lookups(helm, 5); found != 0 || reads.Load() != 4 {
		t.Errorf("within the window: %d found, %d client reads; want 0 and 4", found, reads.Load())
	}
	// ...and seen once it has elapsed.
	clock = clock.Add(time.Second)
	if found := lookups(helm, 5); found != 5 || reads.Load() != 9 {
		t.Errorf("after the window: %d found of 5, %d client reads; want 5 and 9", found, reads.Load())
	}

	// Still unserved after the window: asked again once, remembered again.
	served = false
	if found := lookups(helm, 5); found != 0 || reads.Load() != 10 {
		t.Errorf("unserved again: %d found, %d client reads; want 0 and 10", found, reads.Load())
	}
}

// Only "no such kind" is remembered: an owner that does not exist, or a read
// that fails for any other reason, is read again by the next request.
func TestLookupOwner_OtherErrorsAreNotRemembered(t *testing.T) {
	for name, answer := range map[string]error{
		"not found": nil, // the fake client's own answer
		"forbidden": apierrors.NewForbidden(schema.GroupResource{Resource: "helmreleases"}, "x", errors.New("rbac")),
		"timeout":   context.DeadlineExceeded,
	} {
		var reads atomic.Int64
		handler := newTestHandler()
		handler.Client = countingClient(ownerClient(), &reads, func(schema.GroupVersionKind) error { return answer })
		for range 3 {
			handler.lookupOwner(context.Background(), GetFluxManagementInfo(fluxHelmLabels), logr.Discard())
		}
		if got := reads.Load(); got != 3 {
			t.Errorf("%s: %d client reads for 3 lookups", name, got)
		}
	}
}

// The zero-value handler remembers concurrently (run under -race).
func TestLookupOwner_UnservedKindConcurrent(t *testing.T) {
	var reads atomic.Int64
	handler := newTestHandler()
	handler.Client = countingClient(ownerClient(), &reads, func(gvk schema.GroupVersionKind) error {
		return &meta.NoKindMatchError{GroupKind: gvk.GroupKind()}
	})
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			handler.lookupOwner(context.Background(), GetFluxManagementInfo(fluxHelmLabels), logr.Discard())
		})
	}
	wg.Wait()
	handler.lookupOwner(context.Background(), GetFluxManagementInfo(fluxHelmLabels), logr.Discard())
	if got := reads.Load(); got < 1 || got > 64 {
		t.Errorf("%d client reads", got)
	}
	before := reads.Load()
	handler.lookupOwner(context.Background(), GetFluxManagementInfo(fluxHelmLabels), logr.Discard())
	if reads.Load() != before {
		t.Error("the kind was read again within the window")
	}
}

// --- change 4: adoption of an object whose owner is gone ---------------------

const (
	kustomizeController = "system:serviceaccount:flux-system:kustomize-controller"
	helmController      = "system:serviceaccount:flux-system:helm-controller"
)

func TestHandle_AdoptionWhenPreviousOwnerIsGone(t *testing.T) {
	gone := kustomizeLabels("flux-system", "deleted-ks")
	current := kustomizeLabels("flux-system", "my-app")
	existing := ownerObject(kustomizationGVK, "flux-system", "my-app", nil)
	tenantOwner := ownerObject(kustomizationGVK, "team-b", "apps", map[string]any{"spec": map[string]any{"serviceAccountName": "deployer"}})
	release := ownerObject(helmReleaseGVK, "flux-system", "my-release", nil)
	goneRelease := map[string]string{config.HelmLabelName: "deleted-hr", config.HelmLabelNamespace: "flux-system"}

	notServed := func(gvk schema.GroupVersionKind) error {
		return &meta.NoKindMatchError{GroupKind: gvk.GroupKind()}
	}
	failWith := func(err error) func(schema.GroupVersionKind) error {
		return func(schema.GroupVersionKind) error { return err }
	}

	for name, tt := range map[string]struct {
		from, to  map[string]string
		user      string
		dryRun    bool
		noClient  bool
		answer    func(schema.GroupVersionKind) error
		want      string
		conflicts float64
	}{
		"previous owner gone: adopted": {
			from: gone, to: current, user: kustomizeController,
			want: ReasonAllowedOwningFluxController,
		},
		"previous owner gone: stale labels stripped by its controller": {
			from: gone, to: nil, user: kustomizeController,
			want: ReasonAllowedOwningFluxController,
		},
		"previous owner gone: adopted by the other controller": {
			from: gone, to: fluxHelmLabels, user: helmController,
			want: ReasonAllowedOwningFluxController,
		},
		"previous HelmRelease gone: adopted": {
			from: goneRelease, to: current, user: kustomizeController,
			want: ReasonAllowedOwningFluxController,
		},
		"previous owner gone, dry-run: adopted": {
			from: gone, to: current, user: kustomizeController, dryRun: true,
			want: ReasonAllowedOwningFluxController,
		},
		// Multi-tenant: the reconciler another namespace's Kustomization names
		// adopts what a deleted owner elsewhere left behind.
		"previous owner gone: adopted by a tenant reconciler": {
			from: gone, to: kustomizeLabels("team-b", "apps"), user: "system:serviceaccount:team-b:deployer",
			want: ReasonAllowedOwningFluxController,
		},
		"previous owner exists: tenant reconciler denied": {
			from: current, to: kustomizeLabels("team-b", "apps"), user: "system:serviceaccount:team-b:deployer",
			want: ReasonDeniedWrongFluxController, conflicts: 1,
		},
		"previous owner exists: denied and counted": {
			from: current, to: kustomizeLabels("flux-system", "other"), user: kustomizeController,
			want: ReasonDeniedWrongFluxController, conflicts: 1,
		},
		"previous owner exists, dry-run: denied, not counted": {
			from: current, to: kustomizeLabels("flux-system", "other"), user: kustomizeController, dryRun: true,
			want: ReasonDeniedWrongFluxController,
		},
		"no client: denied": {
			from: gone, to: current, user: kustomizeController, noClient: true,
			want: ReasonDeniedWrongFluxController, conflicts: 1,
		},
		"kind not served: denied": {
			from: gone, to: current, user: kustomizeController, answer: notServed,
			want: ReasonDeniedWrongFluxController, conflicts: 1,
		},
		"forbidden: denied": {
			from: gone, to: current, user: kustomizeController,
			answer: failWith(apierrors.NewForbidden(schema.GroupResource{Resource: "kustomizations"}, "deleted-ks", errors.New("rbac"))),
			want:   ReasonDeniedWrongFluxController, conflicts: 1,
		},
		"timeout: denied": {
			from: gone, to: current, user: kustomizeController, answer: failWith(context.DeadlineExceeded),
			want: ReasonDeniedWrongFluxController, conflicts: 1,
		},
		"cache not synced: denied": {
			from: gone, to: current, user: kustomizeController,
			answer: failWith(apierrors.NewTimeoutError("failed waiting for Informer to sync", 0)),
			want:   ReasonDeniedWrongFluxController, conflicts: 1,
		},
		// What an uncached client gets for a resource the server has no route
		// to: a 404 that says nothing about the object.
		"404 for the resource, not the object: denied": {
			from: gone, to: current, user: kustomizeController,
			answer: failWith(apierrors.NewGenericServerResponse(404, "get",
				schema.GroupResource{Resource: "kustomizations"}, "deleted-ks", "404 page not found", 0, true)),
			want: ReasonDeniedWrongFluxController, conflicts: 1,
		},
		// Both sets of labels name an owner: one of them still exists.
		"the Kustomization of two previous owners exists: denied": {
			from: merged(goneRelease, current), to: kustomizeLabels("flux-system", "other"), user: kustomizeController,
			want: ReasonDeniedWrongFluxController, conflicts: 1,
		},
		"the HelmRelease of two previous owners exists: denied": {
			from: merged(fluxHelmLabels, gone), to: kustomizeLabels("flux-system", "other"), user: kustomizeController,
			want: ReasonDeniedWrongFluxController, conflicts: 1,
		},
		"both previous owners gone: adopted": {
			from: merged(goneRelease, gone), to: current, user: kustomizeController,
			want: ReasonAllowedOwningFluxController,
		},
		// The owner's namespace label is missing: nothing can be looked up.
		"previous owner unnamed: denied": {
			from: map[string]string{config.KustomizeLabelName: "deleted-ks"}, to: current, user: kustomizeController,
			want: ReasonDeniedWrongFluxController, conflicts: 1,
		},
		// Adoption is for Flux reconcilers: an owner that is gone opens nothing
		// to anybody else.
		"previous owner gone: a user relabelling is denied": {
			from: gone, to: current, user: "jane",
			want: ReasonDeniedUpdateFluxManaged,
		},
		"previous owner gone: a service account that reconciles neither is denied": {
			from: gone, to: kustomizeLabels("team-b", "apps"), user: "system:serviceaccount:team-b:someone",
			want: ReasonDeniedUpdateFluxManaged,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var reads atomic.Int64
			handler := newTestHandler()
			if !tt.noClient {
				handler.Client = countingClient(ownerClient(existing, tenantOwner, release), &reads, tt.answer)
			}
			req := relabel(tt.from, tt.to, as(tt.user, tt.dryRun))

			reg := prometheus.NewRegistry()
			handler.Metrics = metrics.NewMetricsWithRegistry(reg)
			resp := handler.Handle(context.Background(), req)

			allowed := tt.want == ReasonAllowedOwningFluxController
			if resp.Allowed != allowed {
				t.Errorf("allowed = %v (%s), want %v", resp.Allowed, resp.Result.Message, allowed)
			}
			if allowed && !strings.Contains(resp.Result.Message, "no longer exists") {
				t.Errorf("message %q does not say why the adoption is allowed", resp.Result.Message)
			}
			if got := counterTotal(t, reg, conflictsMetric); got != tt.conflicts {
				t.Errorf("%v ownership conflicts recorded, want %v", got, tt.conflicts)
			}
			if got := recordedDecision(t, handler, req); got != tt.want {
				t.Errorf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

// The remembered "kind not served" proves nothing either: a second request
// within the window is denied like the first, without a read.
func TestHandle_AdoptionDeniedOnRememberedUnservedKind(t *testing.T) {
	var reads atomic.Int64
	handler := newTestHandler()
	handler.Client = countingClient(ownerClient(), &reads, func(gvk schema.GroupVersionKind) error {
		return &meta.NoKindMatchError{GroupKind: gvk.GroupKind()}
	})
	req := relabel(kustomizeLabels("flux-system", "deleted-ks"), kustomizeLabels("flux-system", "my-app"), as(kustomizeController, false))
	for i := range 2 {
		if got := recordedDecision(t, handler, req); got != ReasonDeniedWrongFluxController {
			t.Errorf("request %d: decision = %q, want %q", i, got, ReasonDeniedWrongFluxController)
		}
	}
	if got := reads.Load(); got != 1 {
		t.Errorf("%d client reads, want 1", got)
	}
}

// Once adopted, the object belongs to its new owner like any other: the old
// labels are gone, and with them the way back in for anybody else.
func TestHandle_AdoptedObjectIsProtectedAgain(t *testing.T) {
	handler := newTestHandler()
	handler.Client = ownerClient(ownerObject(kustomizationGVK, "flux-system", "my-app", nil))

	adopted := kustomizeLabels("flux-system", "my-app")
	req := relabel(adopted, kustomizeLabels("team-b", "apps"), as("system:serviceaccount:team-b:flux-reconciler", false))
	if got := recordedDecision(t, handler, req); got != ReasonDeniedWrongFluxController {
		t.Errorf("decision = %q, want %q", got, ReasonDeniedWrongFluxController)
	}

	remove := createAdmissionRequest(admissionv1.Delete, runtime.RawExtension{}, "default", "test-pod")
	remove.OldObject = runtime.RawExtension{Raw: buildTestJSON(adopted, nil, fluxKustomizeManagedFields(), nil)}
	remove.UserInfo = adminUser()
	if got := recordedDecision(t, handler, remove); got != ReasonDeniedDeleteFluxManaged {
		t.Errorf("decision = %q, want %q", got, ReasonDeniedDeleteFluxManaged)
	}
}
