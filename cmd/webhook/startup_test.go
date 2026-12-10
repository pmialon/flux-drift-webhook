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

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	flag "github.com/spf13/pflag"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/pmialon/flux-drift-webhook/internal/config"
)

func shipped(t *testing.T, file string, into interface{}) {
	t.Helper()
	manifest, err := os.ReadFile(filepath.Join("..", "..", "deploy", "base", file))
	if err != nil {
		t.Fatalf("read deploy/base/%s: %v", file, err)
	}
	if err := yaml.Unmarshal(manifest, into); err != nil {
		t.Fatalf("parse deploy/base/%s: %v", file, err)
	}
}

func TestParseOptions_ShippedDeploymentEnforcesAndAppliesWhatIsShipped(t *testing.T) {
	// deploy/base starts the webhook with a handful of flags and leaves the
	// rest to their defaults, so those defaults are part of what is shipped.
	var deployment appsv1.Deployment
	shipped(t, "flux-drift-webhook-deployment.yaml", &deployment)
	var vwc admissionregistrationv1.ValidatingWebhookConfiguration
	shipped(t, "flux-drift-webhook-validatingwebhookconfiguration.yaml", &vwc)
	// The Deployment sets none of the variables the flags fall back on.
	for _, name := range []string{
		"ALLOW_DRY_RUN", "ENABLE_PPROF", "FAILURE_POLICY", "WEBHOOK_NAME",
		"WEBHOOK_SERVICE_NAME", "WEBHOOK_SERVICE_PORT", "CERT_MANAGER_INJECT_CA_FROM",
	} {
		t.Setenv(name, "")
	}

	opts, err := parseOptionsFrom(flag.NewFlagSet("webhook", flag.ContinueOnError), deployment.Spec.Template.Spec.Containers[0].Args)
	if err != nil {
		t.Fatalf("parseOptionsFrom() error = %v", err)
	}
	failurePolicy, err := validateOptions(&opts)
	if err != nil {
		t.Fatalf("validateOptions() error = %v", err)
	}

	if opts.auditOnly || opts.allowDryRun || opts.enablePprof {
		t.Errorf("audit-only=%v allow-dry-run=%v enable-pprof=%v, want all three off unless asked for",
			opts.auditOnly, opts.allowDryRun, opts.enablePprof)
	}
	// The controller server-side applies these onto the very object the
	// manifest declares: a default that differs from it is two appliers
	// overwriting each other for as long as the pod runs.
	if vwc.Name != opts.webhookName || vwc.Annotations["cert-manager.io/inject-ca-from"] != opts.certManagerInjectCAFrom {
		t.Errorf("configured for %q with inject-ca-from %q, the manifest declares %q with %q",
			opts.webhookName, opts.certManagerInjectCAFrom, vwc.Name, vwc.Annotations["cert-manager.io/inject-ca-from"])
	}
	for _, entry := range vwc.Webhooks {
		service := entry.ClientConfig.Service
		if *entry.FailurePolicy != failurePolicy || *entry.TimeoutSeconds != opts.webhookTimeout ||
			service.Name != opts.webhookServiceName || *service.Port != opts.webhookServicePort {
			t.Errorf("entry %s: configured for failurePolicy=%s timeoutSeconds=%d service=%s:%d, the manifest declares %s, %d, %s:%d",
				entry.Name, failurePolicy, opts.webhookTimeout, opts.webhookServiceName, opts.webhookServicePort,
				*entry.FailurePolicy, *entry.TimeoutSeconds, service.Name, *service.Port)
		}
	}
	// A lookup still waiting when the API server gives up is a request
	// admitted without an answer.
	if patience := time.Duration(opts.webhookTimeout) * time.Second; opts.namespaceFetchTimeout >= patience {
		t.Errorf("cache lookups wait %s, the API server waits %s for the webhook", opts.namespaceFetchTimeout, patience)
	}
}

func TestConfigureWebhookTLS_OffersOnlyForwardSecretAEADSuites(t *testing.T) {
	cfg := &tls.Config{}

	configureWebhookTLS(cfg)

	for _, id := range cfg.CipherSuites {
		name := tls.CipherSuiteName(id)
		aead := strings.Contains(name, "_GCM_") || strings.Contains(name, "_CHACHA20_POLY1305")
		if !strings.HasPrefix(name, "TLS_ECDHE_") || !aead {
			t.Errorf("%s is offered to TLS 1.2 clients", name)
		}
	}
}

// readiness collects what registerReadinessGates registers.
type readiness struct {
	checks    map[string]healthz.Checker
	runnables []manager.Runnable
}

func (r *readiness) Add(runnable manager.Runnable) error {
	r.runnables = append(r.runnables, runnable)
	return nil
}

func (r *readiness) AddReadyzCheck(name string, check healthz.Checker) error {
	r.checks[name] = check
	return nil
}

func TestRegisterReadinessGates_NotReadyBeforeTheServerAndTheCaches(t *testing.T) {
	// Ready is what puts the pod behind the Service. Before the listener is
	// bound the API server gets a refused connection, and before the caches
	// have synced every lookup fails closed: both must hold readiness back.
	serverState := errors.New("webhook server has not started")
	registered := &readiness{checks: map[string]healthz.Checker{}}
	if _, err := registerReadinessGates(registered, func(*http.Request) error { return serverState }); err != nil {
		t.Fatalf("registerReadinessGates() error = %v", err)
	}
	failing := func() []string {
		var names []string
		for _, name := range []string{"webhook-server", "cache-sync"} {
			if registered.checks[name](nil) != nil {
				names = append(names, name)
			}
		}
		return names
	}

	if got := failing(); len(got) != 2 {
		t.Fatalf("checks holding readiness back at startup = %v, want webhook-server and cache-sync", got)
	}

	// The manager starts the runnable once the caches have synced; with a
	// context already done it returns as soon as it has recorded that.
	serverState = nil
	synced, cancel := context.WithCancel(context.Background())
	cancel()
	for _, runnable := range registered.runnables {
		if err := runnable.Start(synced); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
	}

	if got := failing(); len(got) != 0 {
		t.Errorf("checks still failing once the server and the caches are up: %v", got)
	}
}

func TestNewAdmissionHandler_LeavesAloneTheNamespacesTheConfigurationExcludes(t *testing.T) {
	// The handler and the ValidatingWebhookConfiguration must exclude the same
	// namespaces: one the handler forgot would have its Flux objects refused
	// the day the namespaceSelector is lost.
	opts, err := parseOptionsFrom(flag.NewFlagSet("test", flag.ContinueOnError), []string{
		"--flux-namespace=gitops", "--webhook-namespace=guard", "--extra-excluded-namespaces=infra, vault",
		"--audit-only", "--allow-dry-run", "--default-reconciler-sa=tenant-a,tenant-b",
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := newAdmissionHandler(opts, "guard", []string{"kube-system:generic-garbage-collector"})

	want := config.BuildExcludedNamespaces("guard", "gitops", []string{"infra", "vault"})
	if !slices.Equal(handler.ExcludedNamespaces, want) {
		t.Errorf("excluded namespaces = %v, want %v", handler.ExcludedNamespaces, want)
	}
	for _, ns := range []string{"guard", "gitops", "infra", "vault", "kube-system"} {
		if !slices.Contains(handler.ExcludedNamespaces, ns) {
			t.Errorf("namespace %q is not excluded: %v", ns, handler.ExcludedNamespaces)
		}
	}
	if handler.FluxNamespace != "gitops" || !handler.AuditOnly || !handler.AllowDryRun {
		t.Errorf("flux namespace %q, audit-only %v, allow-dry-run %v", handler.FluxNamespace, handler.AuditOnly, handler.AllowDryRun)
	}
	if !slices.Equal(handler.ReconcilerFallbackSAs, []string{"tenant-a", "tenant-b"}) {
		t.Errorf("fallback reconcilers = %v", handler.ReconcilerFallbackSAs)
	}
	if !slices.Equal(handler.SystemControllerSAs, []string{"kube-system:generic-garbage-collector"}) {
		t.Errorf("system controllers = %v", handler.SystemControllerSAs)
	}
}

func TestRun_StopsBeforeServing(t *testing.T) {
	noCluster := func() (*rest.Config, error) { return nil, errors.New("no cluster") }
	tests := []struct {
		name       string
		args       []string
		wantErr    string // "" for a clean exit
		wantStdout string
		wantStderr string
	}{
		{name: "version", args: []string{"--version"}, wantStdout: formatVersion() + "\n"},
		{name: "help", args: []string{"--help"}, wantStderr: "--audit-only"},
		{name: "unknown flag", args: []string{"--no-such-flag"}, wantErr: "no-such-flag", wantStderr: "error: unknown flag"},
		{name: "refused value", args: []string{"--webhook-timeout=0", "--log-level=error"}, wantErr: "invalid configuration"},
		{
			name: "identity that could never match", args: []string{"--system-controller-sas=just-a-name", "--log-level=error"},
			wantErr: "invalid --system-controller-sas",
		},
		{name: "no cluster to talk to", args: []string{"--log-level=error"}, wantErr: "no cluster"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			err := run(context.Background(), tt.args, &stdout, &stderr, noCluster)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("run() error = %v, want a clean exit", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("run() error = %v, want one mentioning %q", err, tt.wantErr)
			}
			if tt.wantStdout != "" && stdout.String() != tt.wantStdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), tt.wantStdout)
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

// A client configuration the manager cannot use is returned as an error.
func TestRun_UnusableClientConfiguration(t *testing.T) {
	cfg := &rest.Config{
		Host:            "https://127.0.0.1:1",
		TLSClientConfig: rest.TLSClientConfig{CAFile: filepath.Join(t.TempDir(), "absent.crt")},
	}
	err := run(context.Background(), []string{"--log-level=error"}, io.Discard, io.Discard,
		func() (*rest.Config, error) { return cfg, nil })
	if err == nil || !strings.Contains(err.Error(), "unable to create manager") {
		t.Fatalf("run() error = %v, want the manager creation to fail", err)
	}
}
