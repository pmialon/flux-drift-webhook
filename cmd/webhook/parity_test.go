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

package main

// The shipped manifests carry the same ValidatingWebhookConfiguration the
// controller applies: two appliers of one object that disagree rewrite each
// other for ever, and whichever wrote last decides what the webhook guards.
// Each case renders a manifest, starts the controller logic with the flags the
// rendered Deployment passes, and compares the two.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	flag "github.com/spf13/pflag"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/pmialon/flux-drift-webhook/internal/config"
	"github.com/pmialon/flux-drift-webhook/internal/controller"
	"github.com/pmialon/flux-drift-webhook/internal/metrics"
)

func decodeRendered(t *testing.T, rendered []byte) (*appsv1.Deployment, *admissionregistrationv1.ValidatingWebhookConfiguration) {
	t.Helper()
	var dep *appsv1.Deployment
	var vwc *admissionregistrationv1.ValidatingWebhookConfiguration
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(rendered), 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode: %v", err)
		}
		switch u.GetKind() {
		case "Deployment":
			dep = &appsv1.Deployment{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, dep); err != nil {
				t.Fatal(err)
			}
		case "ValidatingWebhookConfiguration":
			vwc = &admissionregistrationv1.ValidatingWebhookConfiguration{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, vwc); err != nil {
				t.Fatal(err)
			}
		}
	}
	if dep == nil || vwc == nil {
		t.Fatalf("render lacks a Deployment or a VWC")
	}
	return dep, vwc
}

// controllerVWC replays main(): flags, options, reconciler, apply.
func controllerVWC(t *testing.T, args []string) *admissionregistrationv1.ValidatingWebhookConfiguration {
	t.Helper()
	opts, err := parseOptionsFrom(flag.NewFlagSet("parity", flag.ContinueOnError), args)
	if err != nil {
		t.Fatalf("parseOptionsFrom(%v): %v", args, err)
	}
	fp, err := validateOptions(&opts)
	if err != nil {
		t.Fatalf("validateOptions: %v", err)
	}
	effectiveNS := opts.webhookNamespace
	if effectiveNS == "" {
		effectiveNS = opts.fluxNamespace
	}
	s := runtime.NewScheme()
	_ = admissionregistrationv1.AddToScheme(s)
	c := fake.NewClientBuilder().WithScheme(s).Build()
	r := &controller.WebhookConfigReconciler{
		Client:                  c,
		Metrics:                 metrics.NewMetricsWithRegistry(prometheus.NewRegistry()),
		WebhookName:             opts.webhookName,
		WebhookNamespace:        effectiveNS,
		FluxNamespace:           opts.fluxNamespace,
		WebhookService:          opts.webhookServiceName,
		WebhookServicePort:      opts.webhookServicePort,
		WebhookPath:             config.WebhookPath,
		CertManagerInjectCAFrom: opts.certManagerInjectCAFrom,
		ResyncInterval:          opts.vwcResyncInterval,
		FailurePolicy:           fp,
		TimeoutSeconds:          opts.webhookTimeout,
		ExtraExcludedNamespaces: splitCSV(opts.extraExcludedNamespaces),
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: opts.webhookName}, got); err != nil {
		t.Fatalf("controller did not create VWC %q (manifest names it differently?): %v", opts.webhookName, err)
	}
	return got
}

func compareWithController(t *testing.T, name string, rendered []byte) {
	t.Helper()
	dep, shipped := decodeRendered(t, rendered)
	applied := controllerVWC(t, dep.Spec.Template.Spec.Containers[0].Args)

	if shipped.Name != applied.Name {
		t.Errorf("[%s] VWC name: manifest=%q controller=%q", name, shipped.Name, applied.Name)
	}
	const ann = "cert-manager.io/inject-ca-from"
	if shipped.Annotations[ann] != applied.Annotations[ann] {
		t.Errorf("[%s] %s: manifest=%q controller=%q", name, ann, shipped.Annotations[ann], applied.Annotations[ann])
	}
	if len(shipped.Webhooks) != len(applied.Webhooks) {
		t.Fatalf("[%s] webhook entries: manifest=%d controller=%d", name, len(shipped.Webhooks), len(applied.Webhooks))
	}
	for i := range shipped.Webhooks {
		a, b := shipped.Webhooks[i].DeepCopy(), applied.Webhooks[i].DeepCopy()
		a.ClientConfig.CABundle, b.ClientConfig.CABundle = nil, nil
		if !reflect.DeepEqual(a, b) {
			av, bv := reflect.ValueOf(*a), reflect.ValueOf(*b)
			for f := 0; f < av.NumField(); f++ {
				if !reflect.DeepEqual(av.Field(f).Interface(), bv.Field(f).Interface()) {
					t.Errorf("[%s] webhooks[%d].%s DIVERGES\n   manifest:   %s\n   controller: %s", name, i,
						av.Type().Field(f).Name, asJSON(av.Field(f).Interface()), asJSON(bv.Field(f).Interface()))
				}
			}
		}
	}
}

func asJSON(v any) string {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&struct {
		V any `json:"v"`
	}{v})
	if err != nil {
		return "?"
	}
	b, _ := (&unstructured.Unstructured{Object: u}).MarshalJSON()
	return strings.TrimSpace(string(b))
}

// render runs a manifest renderer and returns its output. A missing tool skips
// the case (CI installs both); a failing render fails it.
func render(t *testing.T, tool string, args ...string) []byte {
	t.Helper()
	if _, err := exec.LookPath(tool); err != nil {
		t.Skipf("%s not installed", tool)
	}
	out, err := exec.Command(tool, args...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("%s %v: %v\n%s", tool, args, err, exit.Stderr)
		}
		t.Fatalf("%s %v: %v", tool, args, err)
	}
	return out
}

func TestShippedVWCMatchesControllerApply(t *testing.T) {
	root := filepath.Join("..", "..")
	chart := filepath.Join(root, "charts", "flux-drift-webhook")

	for _, dir := range []string{"deploy/base", "deploy/overlays/dev", "deploy/overlays/prod"} {
		t.Run("kustomize/"+dir, func(t *testing.T) {
			out := render(t, "kustomize", "build", filepath.Join(root, dir))
			compareWithController(t, dir, out)
		})
	}

	helmCases := []struct {
		name, release, namespace string
		// values are --set arguments; the prefix "S:" makes one a --set-string.
		values []string
	}{
		{"default", "flux-drift-webhook", "flux-system", []string{}},
		{"other-release-name", "my-release", "flux-system", []string{}},
		{"nameOverride", "flux-drift-webhook", "flux-system", []string{
			"nameOverride=fdw",
		}},
		{"fullnameOverride", "flux-drift-webhook", "flux-system", []string{
			"fullnameOverride=fdw-full",
		}},
		{"dedicated-namespace", "flux-drift-webhook", "flux-drift-webhook-system", []string{
			"config.fluxNamespace=flux-system",
		}},
		{"flux-elsewhere", "flux-drift-webhook", "flux-system", []string{
			"config.fluxNamespace=gitops",
		}},
		{"extra-excluded", "flux-drift-webhook", "flux-system", []string{
			"webhook.extraExcludedNamespaces={ci,preview}",
		}},
		{"extra-excluded-overlapping-builtins", "flux-drift-webhook", "flux-system", []string{
			"webhook.extraExcludedNamespaces={kube-system,flux-system,ci}",
		}},
		{"failurePolicy-Fail+timeout", "flux-drift-webhook", "flux-system", []string{
			"webhook.failurePolicy=Fail",
			"webhook.timeoutSeconds=10",
		}},
		{"service-port+name", "flux-drift-webhook", "flux-system", []string{
			"service.port=8443",
			"service.name=custom-svc",
		}},
		{"webhookName", "flux-drift-webhook", "flux-system", []string{
			"config.webhookName=custom.example.io",
		}},
		{"byo-tls", "flux-drift-webhook", "flux-system", []string{
			"certManager.enabled=false",
			"tls.secretName=s",
			"tls.caBundle=dGVzdA==",
		}},
		{"release-in-kube-system", "flux-drift-webhook", "kube-system", []string{
			"config.fluxNamespace=flux-system",
		}},
		{"release-in-kube-public", "flux-drift-webhook", "kube-public", []string{
			"config.fluxNamespace=flux-system",
		}},
		{"release-in-kube-node-lease", "flux-drift-webhook", "kube-node-lease", []string{
			"config.fluxNamespace=flux-system",
		}},
		{"flux-in-kube-system", "flux-drift-webhook", "webhooks", []string{
			"config.fluxNamespace=kube-system",
		}},
		{"release-in-kube-system+extras", "flux-drift-webhook", "kube-system", []string{
			"config.fluxNamespace=gitops",
			"webhook.extraExcludedNamespaces={kube-system,gitops,ci}",
		}},
		{"certificate-secretName", "flux-drift-webhook", "flux-system", []string{
			"certManager.certificate.secretName=other-tls",
		}},
		{"all-config-knobs", "flux-drift-webhook", "flux-system", []string{
			"config.logLevel=debug",
			"config.leaderElection.leaseDuration=40s",
			"config.leaderElection.renewDeadline=30s",
			"config.leaderElection.retryPeriod=5s",
			"config.kubeApiQps=100",
			"config.kubeApiBurst=200",
			"config.vwcResyncInterval=1m",
			"config.namespaceLabel=drift",
			"config.namespaceLabelValue=on",
			"config.namespaceFetchTimeout=1s",
			"S:config.systemControllerSas=ops:janitor",
			"config.enablePprof=true",
			"S:config.defaultReconcilerSa=",
			"config.allowDryRun=true",
			"config.shutdownDelay=5s",
			"config.auditOnly=true",
		}},
		{"deprecated-discoveryInterval", "flux-drift-webhook", "flux-system", []string{
			"config.discoveryInterval=2m",
		}},
		{"dedicated-ns+extras+fail+port", "fdw", "webhooks", []string{
			"config.fluxNamespace=flux-system",
			"webhook.extraExcludedNamespaces={webhooks,flux-system,ci}",
			"webhook.failurePolicy=Fail",
			"service.port=8443",
			"config.webhookName=drift.example.io",
		}},
	}
	for _, tc := range helmCases {
		t.Run("helm/"+tc.name, func(t *testing.T) {
			args := []string{"template", tc.release, chart, "-n", tc.namespace}
			for _, v := range tc.values {
				if value, isString := strings.CutPrefix(v, "S:"); isString {
					args = append(args, "--set-string", value)
				} else {
					args = append(args, "--set", v)
				}
			}
			out := render(t, "helm", args...)
			compareWithController(t, tc.name, out)
		})
	}
}
