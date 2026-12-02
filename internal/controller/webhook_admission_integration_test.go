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
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	"github.com/go-logr/logr/testr"
	"github.com/prometheus/client_golang/prometheus"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	installFluxCRDs(t, g, ctx)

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

	handler := &webhookhandler.DriftPreventionHandler{
		Log:                   testr.New(t),
		FluxNamespace:         "flux-system",
		AuditOnly:             false,
		Metrics:               metrics.NewMetricsWithRegistry(prometheus.NewRegistry()),
		NamespaceFetchTimeout: 2 * time.Second,
		Client:                mgr.GetClient(),
		SystemControllerSAs:   config.DefaultSystemControllerServiceAccounts(),
		ExcludedNamespaces:    config.BuildExcludedNamespaces("flux-system", nil),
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
		case <-mgrDone:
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

func installFluxCRDs(t *testing.T, g *WithT, ctx context.Context) {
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
