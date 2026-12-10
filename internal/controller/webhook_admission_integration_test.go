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
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	"github.com/go-logr/logr/testr"
	"github.com/prometheus/client_golang/prometheus"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/pmialon/flux-drift-webhook/internal/config"
	"github.com/pmialon/flux-drift-webhook/internal/metrics"
	webhookhandler "github.com/pmialon/flux-drift-webhook/internal/webhook"
)

// TestIntegration_AdmissionWebhook_EndToEnd starts the real admission webhook
// HTTP/TLS server against the envtest apiserver with real Flux CRDs installed,
// verifying live AdmissionReview round-trips, CEL matchConditions,
// StripOwnerForCache on real Kustomization/HelmRelease informers, and
// HelmRelease.spec.driftDetection.ignore waivers.
func TestIntegration_AdmissionWebhook_EndToEnd(t *testing.T) {
	g := NewWithT(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Install the Kustomization and HelmRelease CRDs from the vendored Flux
	// manifest so real unstructured objects and informers work on both 1.30
	// and 1.37 apiservers.
	installFluxCRDs(ctx, t, g)

	// Ensure flux-system and a test workload namespace exist.
	for _, nsName := range []string{"flux-system", "admission-it"} {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
		err := k8sClient.Create(ctx, ns)
		if err != nil && !apierrors.IsAlreadyExists(err) {
			g.Expect(err).NotTo(HaveOccurred())
		}
	}
	t.Cleanup(func() {
		_ = client.IgnoreNotFound(k8sClient.Delete(context.Background(), &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: "admission-it"},
		}))
	})

	// Build a real VWC using the production entry builder with FailurePolicy Fail
	// so any TLS/connectivity issue fails loudly instead of silently passing.
	const admissionVWCName = "admission-it.fluxcd.io"
	rec := &WebhookConfigReconciler{
		WebhookName:      admissionVWCName,
		WebhookNamespace: "flux-system",
		WebhookService:   "flux-drift-webhook",
		WebhookPath:      config.WebhookPath,
		FailurePolicy:    admissionregistrationv1.Fail,
	}
	vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: admissionVWCName},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			rec.buildWebhookEntry("kustomize."+admissionVWCName, config.KustomizeLabelName, wildcardRules()),
			rec.buildWebhookEntry("helm."+admissionVWCName, config.HelmLabelName, wildcardRules()),
		},
	}

	whOpts := envtest.WebhookInstallOptions{
		ValidatingWebhooks: []*admissionregistrationv1.ValidatingWebhookConfiguration{vwc},
	}
	g.Expect(whOpts.Install(testEnv.Config)).To(Succeed())
	t.Cleanup(func() {
		_ = whOpts.Cleanup()
	})

	mgrScheme := runtime.NewScheme()
	g.Expect(clientgoscheme.AddToScheme(mgrScheme)).To(Succeed())
	g.Expect(admissionregistrationv1.AddToScheme(mgrScheme)).To(Succeed())

	mgr, err := ctrl.NewManager(testEnv.Config, ctrl.Options{
		Scheme: mgrScheme,
		Client: client.Options{Cache: &client.CacheOptions{Unstructured: true}},
		Cache:  webhookhandler.CacheOptions(),
		Metrics: metricsserver.Options{
			BindAddress: "0",
		},
		HealthProbeBindAddress: "0",
		WebhookServer: ctrlwebhook.NewServer(ctrlwebhook.Options{
			Host:    whOpts.LocalServingHost,
			Port:    whOpts.LocalServingPort,
			CertDir: whOpts.LocalServingCertDir,
		}),
	})
	g.Expect(err).NotTo(HaveOccurred())

	registry := prometheus.NewRegistry()
	handler := &webhookhandler.DriftPreventionHandler{
		Log:                   testr.New(t),
		FluxNamespace:         "flux-system",
		AuditOnly:             false,
		Metrics:               metrics.NewMetricsWithRegistry(registry),
		NamespaceFetchTimeout: 2 * time.Second,
		Client:                mgr.GetClient(),
		SystemControllerSAs:   config.DefaultSystemControllerServiceAccounts(),
		ExcludedNamespaces:    config.BuildExcludedNamespaces("flux-system", "", nil),
	}
	mgr.GetWebhookServer().Register(config.WebhookPath, &ctrlwebhook.Admission{Handler: handler})

	for _, obj := range webhookhandler.CachedObjectTypes() {
		_, err := mgr.GetCache().GetInformer(ctx, obj)
		g.Expect(err).NotTo(HaveOccurred())
	}

	mgrDone := make(chan error, 1)
	go func() {
		mgrDone <- mgr.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-mgrDone:
			if err != nil {
				t.Logf("manager stopped with error: %v", err)
			}
		case <-time.After(10 * time.Second):
		}
	})

	// Wait until the webhook TLS listener accepts connections and informer caches sync.
	addr := net.JoinHostPort(whOpts.LocalServingHost, strconv.Itoa(whOpts.LocalServingPort))
	g.Eventually(func() error {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // envtest self-signed cert
		if err != nil {
			return err
		}
		return conn.Close()
	}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
	g.Expect(mgr.GetCache().WaitForCacheSync(ctx)).To(BeTrue())

	// Build impersonated clients for kustomize-controller and helm-controller.
	kustomizeClient := newImpersonatedClient(t, g, "system:serviceaccount:flux-system:kustomize-controller")
	helmClient := newImpersonatedClient(t, g, "system:serviceaccount:flux-system:helm-controller")

	// 1. Seed a HelmRelease carrying .spec.driftDetection.ignore and extra fat
	// spec fields, and verify the cached copy was stripped by StripOwnerForCache.
	hrGVK := schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}
	hr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2",
		"kind":       "HelmRelease",
		"metadata": map[string]any{
			"name":        "it-release",
			"namespace":   "flux-system",
			"annotations": map[string]any{"kubectl.kubernetes.io/last-applied-configuration": "should-be-stripped"},
		},
		"spec": map[string]any{
			"interval": "1h",
			"suspend":  true,
			"chart": map[string]any{
				"spec": map[string]any{
					"chart":     "demo",
					"sourceRef": map[string]any{"kind": "HelmRepository", "name": "demo"},
				},
			},
			"driftDetection": map[string]any{
				"mode": "enabled",
				"ignore": []any{
					map[string]any{"paths": []any{"/data/ignored"}},
				},
			},
		},
	}}
	g.Expect(k8sClient.Create(ctx, hr)).To(Succeed())
	t.Cleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(context.Background(), hr)) })

	g.Eventually(func(g Gomega) {
		cached := &unstructured.Unstructured{}
		cached.SetGroupVersionKind(hrGVK)
		g.Expect(mgr.GetClient().Get(ctx, types.NamespacedName{Namespace: "flux-system", Name: "it-release"}, cached)).To(Succeed())
		// Fat spec.chart and metadata.annotations must be stripped; spec.driftDetection kept.
		_, hasChart, _ := unstructured.NestedMap(cached.Object, "spec", "chart")
		g.Expect(hasChart).To(BeFalse(), "StripOwnerForCache must drop spec.chart")
		g.Expect(cached.GetAnnotations()).To(BeEmpty(), "StripOwnerForCache must drop annotations")
		_, hasDD, _ := unstructured.NestedMap(cached.Object, "spec", "driftDetection")
		g.Expect(hasDD).To(BeTrue(), "StripOwnerForCache must retain spec.driftDetection")
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

	// 2. Apply a Flux-managed Deployment as kustomize-controller via SSA.
	dep := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "web",
			Namespace: "admission-it",
			Labels: map[string]string{
				config.KustomizeLabelName:      "it-ks",
				config.KustomizeLabelNamespace: "flux-system",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "app", Image: "nginx:1.0"}},
				},
			},
		},
	}
	depUns, err := runtime.DefaultUnstructuredConverter.ToUnstructured(dep)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(kustomizeClient.Apply(ctx,
		client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: depUns}),
		client.ForceOwnership, client.FieldOwner("kustomize-controller"))).To(Succeed())

	// 3. A non-Flux admin modifying container image MUST be rejected by the real apiserver.
	var liveDep appsv1.Deployment
	g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "admission-it", Name: "web"}, &liveDep)).To(Succeed())
	liveDep.Spec.Template.Spec.Containers[0].Image = "nginx:2.0"
	err = k8sClient.Update(ctx, &liveDep)
	g.Expect(err).To(HaveOccurred(), "expected real apiserver to block image drift")
	g.Expect(err.Error()).To(ContainSubstring("Flux-managed fields"))

	// 4. Apply a Helm-managed ConfigMap as helm-controller via SSA; verify
	// /data/ignored is waived by HelmRelease.spec.driftDetection.ignore while
	// /data/managed stays blocked.
	cm := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "helm-cfg",
			Namespace: "admission-it",
			Labels: map[string]string{
				config.HelmLabelName:      "it-release",
				config.HelmLabelNamespace: "flux-system",
			},
		},
		Data: map[string]string{"managed": "v1", "ignored": "v1"},
	}
	cmUns, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cm)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(helmClient.Apply(ctx,
		client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: cmUns}),
		client.ForceOwnership, client.FieldOwner("helm-controller"))).To(Succeed())

	var liveCM corev1.ConfigMap
	g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "admission-it", Name: "helm-cfg"}, &liveCM)).To(Succeed())
	liveCM.Data["ignored"] = "edited"
	g.Expect(k8sClient.Update(ctx, &liveCM)).To(Succeed(), "expected HelmRelease driftDetection.ignore to waive /data/ignored")

	g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "admission-it", Name: "helm-cfg"}, &liveCM)).To(Succeed())
	liveCM.Data["managed"] = "drifted"
	err = k8sClient.Update(ctx, &liveCM)
	g.Expect(err).To(HaveOccurred(), "expected /data/managed to remain protected")
	g.Expect(err.Error()).To(ContainSubstring("Flux-managed fields"))

	// 5. Verify CEL matchConditions exclude admissionregistration.k8s.io even
	// when a VWC carries Flux labels (self-lockout guard).
	fluxVWC := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "flux-labelled-vwc-it.fluxcd.io",
			Labels: map[string]string{config.KustomizeLabelName: "it-ks", config.KustomizeLabelNamespace: "flux-system"},
		},
	}
	g.Expect(k8sClient.Create(ctx, fluxVWC)).To(Succeed())
	g.Expect(k8sClient.Delete(ctx, fluxVWC)).To(Succeed())

	// 6. Metadata written through `status` or `finalize` is stored on the parent.
	assertMetadataSubresourcesGuarded(ctx, g, registry, kustomizeClient)

	// 7. Controllers keep writing their own annotations on what Helm installed
	// without server-side apply.
	assertHelmClientSideObjectsStayWritable(ctx, g, helmClient)

	// 8. ... and stay guarded once the apiserver has folded Helm's entry away.
	assertFoldedHelmInstallStaysGuarded(ctx, g, helmClient, hr)
}

// assertFoldedHelmInstallStaysGuarded makes the apiserver fold the
// helm-controller entry of a Helm-installed Deployment into "ancient-changes"
// — eleven status writes under distinct field-manager names, none of which is
// forwarded to the webhook — and checks that the object is still protected,
// on the word of the HelmRelease inventory. Only a real apiserver folds.
func assertFoldedHelmInstallStaysGuarded(ctx context.Context, g *WithT, helmClient client.Client, hr *unstructured.Unstructured) {
	const ns = "admission-it"
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "helm-folded", Namespace: ns,
			Labels: map[string]string{config.HelmLabelName: hr.GetName(), config.HelmLabelNamespace: hr.GetNamespace()},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "helm-folded"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "helm-folded"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx:1.0"}}},
			},
		},
	}
	g.Expect(helmClient.Create(ctx, dep, client.FieldOwner("helm-controller"))).To(Succeed())
	key := client.ObjectKeyFromObject(dep)

	inventory := `{"status":{"inventory":{"entries":[{"id":"` + ns + `_helm-folded_apps_Deployment","v":"v1"}]}}}`
	g.Expect(k8sClient.Status().Patch(ctx, hr, client.RawPatch(types.MergePatchType, []byte(inventory)))).To(Succeed())

	for i := range 11 {
		patch := fmt.Sprintf(`{"status":{"conditions":[{"type":"Noise%d","status":"True"}]}}`, i)
		g.Expect(k8sClient.Status().Patch(ctx, dep, client.RawPatch(types.StrategicMergePatchType, []byte(patch)),
			client.FieldOwner(fmt.Sprintf("noise-%d", i)))).To(Succeed())
	}
	g.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
	managers := map[string]bool{}
	for _, mf := range dep.GetManagedFields() {
		managers[mf.Manager] = true
	}
	g.Expect(managers).To(HaveKey("ancient-changes"), "the apiserver must have folded the oldest entries: %v", managers)
	g.Expect(managers).NotTo(HaveKey("helm-controller"), "helm-controller's entry must be among the folded ones: %v", managers)

	// The inventory reaches the handler through the informer cache.
	g.Eventually(func(g Gomega) {
		live := &appsv1.Deployment{}
		g.Expect(k8sClient.Get(ctx, key, live)).To(Succeed())
		live.Spec.Template.Spec.Containers[0].Image = "drifted:1"
		err := k8sClient.Update(ctx, live)
		g.Expect(err).To(HaveOccurred(), "image of a Helm-installed Deployment whose entry was folded")
		g.Expect(err.Error()).To(ContainSubstring("Flux-managed fields"))
	}, 10*time.Second, 200*time.Millisecond).Should(Succeed())

	err := k8sClient.Delete(ctx, dep)
	g.Expect(err).To(HaveOccurred(), "delete of a Helm-installed Deployment whose entry was folded")
	g.Expect(err.Error()).To(ContainSubstring("cannot delete Flux-managed resource"))

	// What the other folded writers own is no business of Flux.
	g.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
	dep.Annotations = map[string]string{"team": "a"}
	g.Expect(k8sClient.Update(ctx, dep)).To(Succeed(), "an annotation Helm never wrote")
}

// assertHelmClientSideObjectsStayWritable creates objects the way a classic
// Helm install does — a plain CREATE, which the apiserver records as an Update
// entry owning every map the request created, "." member included — and
// replays what the control plane then writes on them. Only a real apiserver
// produces that entry; a hand-written fieldsV1 hid for a long time that the
// "." made every annotation of a Helm-installed object Flux's.
func assertHelmClientSideObjectsStayWritable(ctx context.Context, g *WithT, helmClient client.Client) {
	const ns = "admission-it"
	labels := map[string]string{
		config.HelmLabelName:           "it-release",
		config.HelmLabelNamespace:      "flux-system",
		"app.kubernetes.io/managed-by": "Helm",
	}
	// What Helm stamps on every object it installs.
	annotations := func() map[string]string {
		return map[string]string{"meta.helm.sh/release-name": "it-release", "meta.helm.sh/release-namespace": ns}
	}
	ownsAnnotationsMap := func(obj client.Object) bool {
		for _, mf := range obj.GetManagedFields() {
			if mf.Manager == "helm-controller" && mf.Operation == metav1.ManagedFieldsOperationUpdate {
				return strings.Contains(mf.FieldsV1.String(), `"f:annotations":{".":{}`)
			}
		}
		return false
	}

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "helm-classic", Namespace: ns, Labels: labels, Annotations: annotations()},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "helm-classic"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "helm-classic"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx:1.0"}}},
			},
		},
	}
	g.Expect(helmClient.Create(ctx, dep, client.FieldOwner("helm-controller"))).To(Succeed())
	key := client.ObjectKeyFromObject(dep)
	g.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
	g.Expect(ownsAnnotationsMap(dep)).To(BeTrue(), "fixture must own the annotations map itself: %v", dep.GetManagedFields())

	// The deployment controller records the revision on the Deployment and
	// sends it with the status: refused, no rollout ever progresses.
	dep.Annotations["deployment.kubernetes.io/revision"] = "1"
	dep.Status.ObservedGeneration = dep.Generation
	g.Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed(), "revision annotation through deployments/status")
	g.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
	g.Expect(dep.Annotations).To(HaveKeyWithValue("deployment.kubernetes.io/revision", "1"))

	// What Helm did write stays out of reach, through either door.
	dep.Annotations["meta.helm.sh/release-name"] = "other"
	err := k8sClient.Status().Update(ctx, dep)
	g.Expect(err).To(HaveOccurred(), "Helm-written annotation through deployments/status")
	g.Expect(err.Error()).To(ContainSubstring("Flux-managed fields"))
	g.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
	dep.Annotations["meta.helm.sh/release-name"] = "other"
	err = k8sClient.Update(ctx, dep)
	g.Expect(err).To(HaveOccurred(), "Helm-written annotation on the main resource")
	g.Expect(err.Error()).To(ContainSubstring("Flux-managed fields"))

	// The volume binder announces the provisioner on the claim with a plain
	// update: refused, the claim is never provisioned.
	storageClass := "standard"
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "helm-classic-data", Namespace: ns, Labels: labels, Annotations: annotations()},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: &storageClass,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
	g.Expect(helmClient.Create(ctx, pvc, client.FieldOwner("helm-controller"))).To(Succeed())
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pvc), pvc)).To(Succeed())
	g.Expect(ownsAnnotationsMap(pvc)).To(BeTrue(), "fixture must own the annotations map itself: %v", pvc.GetManagedFields())
	pvc.Annotations["volume.kubernetes.io/storage-provisioner"] = "example.com/provisioner"
	g.Expect(k8sClient.Update(ctx, pvc)).To(Succeed(), "provisioner annotation on a Helm-installed claim")
}

// assertMetadataSubresourcesGuarded drives the sub-resources through which the
// apiserver persists the parent's metadata. Only a real apiserver can answer
// the three questions that matter: which sub-resource requests the rule and the
// CEL pre-filter forward, what the object looks like once the status strategy
// has run, and whether the pre-filter evaluates at all — an expression that
// errors is "admit without calling the webhook" under failurePolicy Ignore.
func assertMetadataSubresourcesGuarded(ctx context.Context, g *WithT, registry *prometheus.Registry, fluxClient client.Client) {
	fluxLabels := map[string]string{
		config.KustomizeLabelName:      "it-ks",
		config.KustomizeLabelNamespace: "flux-system",
	}
	apply := func(obj client.Object) {
		uns, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(fluxClient.Apply(ctx,
			client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: uns}),
			client.ForceOwnership, client.FieldOwner("kustomize-controller"))).To(Succeed())
	}
	statusPatch := func(obj client.Object, patch string) error {
		return k8sClient.Status().Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(patch)))
	}

	svc := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "admission-it", Labels: fluxLabels},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "web"},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 80}},
		},
	}
	apply(svc)
	svcKey := client.ObjectKeyFromObject(svc)
	live := &corev1.Service{}
	g.Expect(k8sClient.Get(ctx, svcKey, live)).To(Succeed())

	// A status write that leaves metadata alone is what the sub-resource is
	// for: it must succeed without costing a webhook round-trip.
	before := webhookRequests(g, registry, "")
	live.Status.Conditions = []metav1.Condition{{
		Type: "Reconciled", Status: metav1.ConditionTrue, Reason: "Test", LastTransitionTime: metav1.Now(),
	}}
	g.Expect(k8sClient.Status().Update(ctx, live)).To(Succeed())
	g.Expect(webhookRequests(g, registry, "")).To(Equal(before), "a plain status write reached the webhook")

	// The same sub-resource carrying metadata gets the main-resource verdict.
	for _, tc := range []struct {
		name, patch, wantMessage string
	}{
		{
			"bypass annotation",
			`{"metadata":{"annotations":{"` + config.BypassAnnotation + `":"` + config.BypassValue + `"}}}`,
			"must not be added by hand",
		},
		{
			"Flux opt-out marker",
			`{"metadata":{"labels":{"kustomize.toolkit.fluxcd.io/prune":"disabled"}}}`,
			"must not be added by hand",
		},
		{
			"Flux ownership labels stripped",
			`{"metadata":{"labels":{"` + config.KustomizeLabelName + `":null,"` + config.KustomizeLabelNamespace + `":null}}}`,
			"cannot modify Flux ownership labels",
		},
		{
			"owner that does not exist",
			`{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"ConfigMap","name":"gone","uid":"00000000-0000-0000-0000-000000000000"}]}}`,
			"cannot add an ownerReference",
		},
	} {
		err := statusPatch(live, tc.patch)
		g.Expect(err).To(HaveOccurred(), "status patch (%s) was admitted", tc.name)
		g.Expect(err.Error()).To(ContainSubstring(tc.wantMessage), tc.name)
	}
	g.Expect(k8sClient.Get(ctx, svcKey, live)).To(Succeed())
	g.Expect(live.Annotations).NotTo(HaveKey(config.BypassAnnotation))
	g.Expect(live.Labels).To(HaveKeyWithValue(config.KustomizeLabelName, "it-ks"))
	g.Expect(live.Labels).NotTo(HaveKey("kustomize.toolkit.fluxcd.io/prune"))
	g.Expect(live.OwnerReferences).To(BeEmpty())

	// Controllers do write metadata this way — the cloud provider's service
	// controller adds its finalizer through a status patch. Evaluated, allowed.
	allowedBefore := webhookRequests(g, registry, webhookhandler.ReasonAllowedNoFieldConflict)
	const finalizer = "service.kubernetes.io/load-balancer-cleanup"
	g.Expect(statusPatch(live, `{"metadata":{"finalizers":["`+finalizer+`"]}}`)).To(Succeed())
	g.Expect(webhookRequests(g, registry, webhookhandler.ReasonAllowedNoFieldConflict)).To(Equal(allowedBefore+1),
		"a status write changing metadata did not reach the webhook")
	g.Expect(k8sClient.Get(ctx, svcKey, live)).To(Succeed())
	g.Expect(live.Finalizers).To(ContainElement(finalizer))
	g.Expect(statusPatch(live, `{"metadata":{"finalizers":null}}`)).To(Succeed())

	// namespaces/finalize stores metadata too. For a Namespace the request
	// namespace is the namespace itself, so its own labels decide the scope.
	ns := &corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "admission-it-finalize", Labels: fluxLabels},
	}
	apply(ns)
	liveNS := &corev1.Namespace{}
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ns), liveNS)).To(Succeed())
	before = webhookRequests(g, registry, "")
	g.Expect(k8sClient.SubResource("finalize").Update(ctx, liveNS)).To(Succeed())
	g.Expect(webhookRequests(g, registry, "")).To(Equal(before), "a finalize that changes no metadata reached the webhook")

	liveNS.Annotations = map[string]string{config.BypassAnnotation: config.BypassValue}
	err := k8sClient.SubResource("finalize").Update(ctx, liveNS)
	g.Expect(err).To(HaveOccurred(), "finalize adding the bypass annotation was admitted")
	g.Expect(err.Error()).To(ContainSubstring("must not be added by hand"))

	// scale is not selected: the apiserver keeps the stored metadata there, and
	// the autoscalers must not pay a round-trip per sync.
	dep := &appsv1.Deployment{}
	g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "admission-it", Name: "web"}, dep)).To(Succeed())
	before = webhookRequests(g, registry, "")
	g.Expect(k8sClient.SubResource("scale").Update(ctx, dep,
		client.WithSubResourceBody(&autoscalingv1.Scale{Spec: autoscalingv1.ScaleSpec{Replicas: 2}}))).To(Succeed())
	g.Expect(webhookRequests(g, registry, "")).To(Equal(before), "a scale write reached the webhook")
}

// webhookRequests returns how many admission requests the handler recorded with
// the given decision, or in total when decision is empty.
func webhookRequests(g *WithT, registry *prometheus.Registry, decision string) float64 {
	families, err := registry.Gather()
	g.Expect(err).NotTo(HaveOccurred())
	var total float64
	for _, family := range families {
		if family.GetName() != "flux_drift_webhook_requests_total" {
			continue
		}
		for _, m := range family.GetMetric() {
			for _, l := range m.GetLabel() {
				if decision == "" || (l.GetName() == "decision" && l.GetValue() == decision) {
					total += m.GetCounter().GetValue()
					break
				}
			}
		}
	}
	return total
}

func newImpersonatedClient(t *testing.T, g *WithT, username string) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(testEnv.Config)
	cfg.Impersonate = rest.ImpersonationConfig{
		UserName: username,
		Groups:   []string{"system:masters", "system:serviceaccounts", "system:serviceaccounts:flux-system", "system:authenticated"},
	}
	c, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	g.Expect(err).NotTo(HaveOccurred())
	return c
}

func installFluxCRDs(ctx context.Context, t *testing.T, g *WithT) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "e2e", "flux-install.yaml"))
	g.Expect(err).NotTo(HaveOccurred())

	crdScheme := runtime.NewScheme()
	g.Expect(apiextensionsv1.AddToScheme(crdScheme)).To(Succeed())
	crdClient, err := client.New(testEnv.Config, client.Options{Scheme: crdScheme})
	g.Expect(err).NotTo(HaveOccurred())

	wantCRDs := map[string]bool{
		"kustomizations.kustomize.toolkit.fluxcd.io": true,
		"helmreleases.helm.toolkit.fluxcd.io":        true,
	}
	var installed []*apiextensionsv1.CustomResourceDefinition
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		var u unstructured.Unstructured
		if err := dec.Decode(&u); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			g.Expect(err).NotTo(HaveOccurred())
		}
		if u.GetKind() != "CustomResourceDefinition" || !wantCRDs[u.GetName()] {
			continue
		}
		crd := &apiextensionsv1.CustomResourceDefinition{}
		g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, crd)).To(Succeed())
		if err := crdClient.Create(ctx, crd); err != nil && !apierrors.IsAlreadyExists(err) {
			g.Expect(err).NotTo(HaveOccurred())
		}
		installed = append(installed, crd)
	}
	g.Expect(installed).To(HaveLen(2), "expected Kustomization and HelmRelease CRDs in e2e/flux-install.yaml")
	g.Expect(envtest.WaitForCRDs(testEnv.Config, installed, envtest.CRDInstallOptions{
		MaxTime:      15 * time.Second,
		PollInterval: 100 * time.Millisecond,
	})).To(Succeed())
}
