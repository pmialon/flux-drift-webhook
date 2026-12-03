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
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	flag "github.com/spf13/pflag"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/pmialon/flux-drift-webhook/internal/config"
	webhookhandler "github.com/pmialon/flux-drift-webhook/internal/webhook"
)

func TestGetEnv(t *testing.T) {
	tests := []struct {
		name         string
		key          string
		envValue     string
		defaultValue string
		want         string
	}{
		{"returns default when unset", "TEST_GETENV_UNSET", "", "default", "default"},
		{"returns env value when set", "TEST_GETENV_SET", "custom", "default", "custom"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.key, tt.envValue)
			if got := getEnv(tt.key, tt.defaultValue); got != tt.want {
				t.Errorf("getEnv(%q, %q) = %q, want %q", tt.key, tt.defaultValue, got, tt.want)
			}
		})
	}
}

func TestGetEnvDuration(t *testing.T) {
	tests := []struct {
		name         string
		envValue     string
		defaultValue time.Duration
		want         time.Duration
		wantErr      bool
	}{
		{"returns default when unset", "", 5 * time.Minute, 5 * time.Minute, false},
		{"parses valid duration", "10s", 5 * time.Minute, 10 * time.Second, false},
		{"errors on invalid duration", "not-a-duration", 5 * time.Minute, 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := "TEST_DURATION_VAR"
			t.Setenv(key, tt.envValue)
			got, err := getEnvDuration(key, tt.defaultValue)
			if (err != nil) != tt.wantErr {
				t.Fatalf("getEnvDuration() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("getEnvDuration() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMergeSystemControllerSAs(t *testing.T) {
	base, err := mergeSystemControllerSAs("")
	if err != nil {
		t.Fatalf("mergeSystemControllerSAs(\"\") error = %v", err)
	}
	defaults := len(base)
	if defaults == 0 {
		t.Fatal("expected built-in default system-controller service accounts")
	}

	tests := []struct {
		name    string
		csv     string
		want    int
		wantErr bool
	}{
		{"empty keeps defaults only", "", defaults, false},
		{"adds one extra entry", "tenant-ns:custom-controller", defaults + 1, false},
		{"deduplicates against defaults", "kube-system:endpoint-controller", defaults, false},
		{"trims and ignores blanks", " , tenant-ns:a , ", defaults + 1, false},
		{"full system: username accepted", "system:kube-scheduler", defaults + 1, false},
		// The full SA username form can never match either comparison branch
		// in IsSystemController and would be silently inert — fail fast.
		{"full SA username form rejected", "system:serviceaccount:kube-system:foo", 0, true},
		{"colonless entry rejected", "just-a-name", 0, true},
		{"empty namespace rejected", ":name", 0, true},
		{"empty name rejected", "ns:", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mergeSystemControllerSAs(tt.csv)
			if (err != nil) != tt.wantErr {
				t.Fatalf("mergeSystemControllerSAs(%q) error = %v, wantErr %v", tt.csv, err, tt.wantErr)
			}
			if !tt.wantErr && len(got) != tt.want {
				t.Errorf("mergeSystemControllerSAs(%q) returned %d entries, want %d", tt.csv, len(got), tt.want)
			}
		})
	}
}

func TestCachesSyncedCheck(t *testing.T) {
	c := &cachesSynced{ch: make(chan struct{})}

	if err := c.Check(nil); err == nil {
		t.Fatal("Check() returned nil before the caches synced, want an error so readyz stays red")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx) }()

	// Start closes the channel immediately; poll rather than sleep so the test
	// does not depend on goroutine scheduling.
	deadline := time.After(5 * time.Second)
	for {
		if err := c.Check(nil); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("Check() never returned nil after Start()")
		default:
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start() returned %v, want nil on context cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start() did not return after its context was cancelled")
	}
}

// TestCachesSyncedNeedLeaderElection guards a trap: controller-runtime's
// runnables.Add sends a Runnable that does not implement LeaderElectionRunnable
// to the leader-election group. The deploy overlays enable leader election, so
// were this to report true, every non-leader replica would block on the readyz
// check forever and the Deployment would never roll out.
func TestCachesSyncedNeedLeaderElection(t *testing.T) {
	c := &cachesSynced{ch: make(chan struct{})}
	if c.NeedLeaderElection() {
		t.Error("NeedLeaderElection() = true, want false so the runnable starts on every replica")
	}
	var _ manager.LeaderElectionRunnable = c
	var _ manager.Runnable = c
}

// TestResyncIntervalDefault pins the environment precedence for the resync
// interval. DISCOVERY_INTERVAL is the pre-1.0 name kept as an alias, so a
// deployment that set it must not silently fall back to the built-in default
// on upgrade.
func TestResyncIntervalDefault(t *testing.T) {
	tests := []struct {
		name    string
		vwcEnv  string
		legacy  string
		want    time.Duration
		wantErr bool
	}{
		{name: "neither set uses the built-in default", want: config.DefaultVWCResyncInterval},
		{name: "legacy alone is honoured", legacy: "7m", want: 7 * time.Minute},
		{name: "new name alone", vwcEnv: "4m", want: 4 * time.Minute},
		{name: "new name wins over the alias", vwcEnv: "4m", legacy: "7m", want: 4 * time.Minute},
		{name: "invalid new name errors", vwcEnv: "nope", wantErr: true},
		{name: "invalid alias errors", legacy: "nope", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("VWC_RESYNC_INTERVAL", tt.vwcEnv)
			t.Setenv("DISCOVERY_INTERVAL", tt.legacy)

			got, err := resyncIntervalDefault()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("resyncIntervalDefault() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseFailurePolicy(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"Ignore", "Ignore", false},
		{"Fail", "Fail", false},
		{"", "", true},
		{"ignore", "", true}, // case-sensitive, like the API enum
		{"Always", "", true},
	}
	for _, tt := range tests {
		got, err := parseFailurePolicy(tt.in)
		if (err != nil) != tt.wantErr {
			t.Errorf("parseFailurePolicy(%q) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			continue
		}
		if string(got) != tt.want {
			t.Errorf("parseFailurePolicy(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestSplitCSV(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"a", []string{"a"}},
		{"a,b", []string{"a", "b"}},
		{" a , ,b, ", []string{"a", "b"}},
		// Order must be preserved: the VWC exclusion list is order-sensitive
		// under SSA and mirrors the deployed manifest.
		{"z,a", []string{"z", "a"}},
	}
	for _, tt := range tests {
		got := splitCSV(tt.in)
		if len(got) != len(tt.want) {
			t.Errorf("splitCSV(%q) = %v, want %v", tt.in, got, tt.want)
			continue
		}
		for i := range tt.want {
			if got[i] != tt.want[i] {
				t.Errorf("splitCSV(%q)[%d] = %q, want %q", tt.in, i, got[i], tt.want[i])
			}
		}
	}
}

func TestGetEnvBool(t *testing.T) {
	tests := []struct {
		name         string
		envValue     string
		defaultValue bool
		want         bool
		wantErr      bool
	}{
		{"empty uses default false", "", false, false, false},
		{"empty uses default true", "", true, true, false},
		{"true parses", "true", false, true, false},
		{"false parses", "false", true, false, false},
		{"invalid errors", "not-a-bool", false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TEST_BOOL_VAR", tt.envValue)
			got, err := getEnvBool("TEST_BOOL_VAR", tt.defaultValue)
			if (err != nil) != tt.wantErr {
				t.Fatalf("getEnvBool() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("getEnvBool() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetEnvAllowEmpty(t *testing.T) {
	if got := getEnvAllowEmpty("TEST_ALLOW_EMPTY_UNSET_XYZ", "fallback"); got != "fallback" {
		t.Errorf("unset env = %q, want fallback", got)
	}
	t.Setenv("TEST_ALLOW_EMPTY_SET", "")
	if got := getEnvAllowEmpty("TEST_ALLOW_EMPTY_SET", "fallback"); got != "" {
		t.Errorf("explicit empty env = %q, want empty string", got)
	}
	t.Setenv("TEST_ALLOW_EMPTY_VAL", "custom")
	if got := getEnvAllowEmpty("TEST_ALLOW_EMPTY_VAL", "fallback"); got != "custom" {
		t.Errorf("non-empty env = %q, want custom", got)
	}
}

func TestConfigureWebhookTLS(t *testing.T) {
	cfg := &tls.Config{}
	configureWebhookTLS(cfg)
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion = %x, want TLS 1.2 (%x)", cfg.MinVersion, tls.VersionTLS12)
	}
	if len(cfg.CipherSuites) == 0 {
		t.Error("expected explicit AEAD cipher suites")
	}
}

func TestGetEnvInt32(t *testing.T) {
	tests := []struct {
		name         string
		envValue     string
		defaultValue int32
		want         int32
		wantErr      bool
	}{
		{"empty uses default", "", 443, 443, false},
		{"valid int parses", "8443", 443, 8443, false},
		{"invalid errors", "not-an-int", 443, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TEST_INT32_VAR", tt.envValue)
			got, err := getEnvInt32("TEST_INT32_VAR", tt.defaultValue)
			if (err != nil) != tt.wantErr {
				t.Fatalf("getEnvInt32() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("getEnvInt32() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestShutdownGateAndDrainingContext(t *testing.T) {
	t.Run("delays cancellation while marking readyz unready immediately", func(t *testing.T) {
		gate := &shutdownGate{}
		if err := gate.Check(nil); err != nil {
			t.Fatalf("Check() before shutdown = %v, want nil", err)
		}

		parent, cancelParent := context.WithCancel(context.Background())
		const delay = 40 * time.Millisecond
		mgrCtx, stop := newDrainingContext(parent, delay, gate, logr.Discard())
		defer stop()

		start := time.Now()
		cancelParent()

		// Wait briefly for the watcher goroutine to react to parent cancellation.
		deadline := time.After(time.Second)
		for gate.Check(nil) == nil {
			select {
			case <-deadline:
				t.Fatal("shutdownGate.Check() never became unready after parent cancel")
			default:
				time.Sleep(time.Millisecond)
			}
		}

		// mgrCtx must remain active during the drain delay and cancel after it.
		select {
		case <-mgrCtx.Done():
			if elapsed := time.Since(start); elapsed < delay/2 {
				t.Fatalf("mgrCtx cancelled too early after %v (delay=%v)", elapsed, delay)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("mgrCtx was never cancelled after drain delay")
		}
	})

	t.Run("zero delay cancels immediately", func(t *testing.T) {
		gate := &shutdownGate{}
		parent, cancelParent := context.WithCancel(context.Background())
		mgrCtx, stop := newDrainingContext(parent, 0, gate, logr.Discard())
		defer stop()

		cancelParent()
		select {
		case <-mgrCtx.Done():
		case <-time.After(time.Second):
			t.Fatal("mgrCtx was not cancelled immediately with delay=0")
		}
		if err := gate.Check(nil); err == nil {
			t.Error("expected shutdownGate.Check() to return an error after shutdown")
		}
	})

	t.Run("early stop cancels derived context cleanly", func(t *testing.T) {
		gate := &shutdownGate{}
		parent, cancelParent := context.WithCancel(context.Background())
		defer cancelParent()

		mgrCtx, stop := newDrainingContext(parent, time.Minute, gate, logr.Discard())
		stop()
		select {
		case <-mgrCtx.Done():
		case <-time.After(time.Second):
			t.Fatal("mgrCtx was not cancelled after early stop()")
		}
	})
}

func TestValidateOptions(t *testing.T) {
	baseOpts := func() webhookOptions {
		return webhookOptions{
			failurePolicy:         "Ignore",
			webhookTimeout:        3,
			vwcResyncInterval:     5 * time.Minute,
			namespaceFetchTimeout: 2 * time.Second,
			webhookServiceName:    "flux-drift-webhook",
			webhookServicePort:    443,
			shutdownDelay:         3 * time.Second,
		}
	}

	t.Run("valid defaults pass", func(t *testing.T) {
		o := baseOpts()
		if _, err := validateOptions(&o); err != nil {
			t.Fatalf("validateOptions() unexpected error = %v", err)
		}
	})
	t.Run("zero shutdown delay allowed", func(t *testing.T) {
		o := baseOpts()
		o.shutdownDelay = 0
		if _, err := validateOptions(&o); err != nil {
			t.Fatalf("validateOptions() unexpected error = %v", err)
		}
	})
	t.Run("negative shutdown delay rejected", func(t *testing.T) {
		o := baseOpts()
		o.shutdownDelay = -time.Second
		if _, err := validateOptions(&o); err == nil {
			t.Fatal("expected error for negative shutdown delay")
		}
	})
	t.Run("namespaceLabelValue without namespaceLabel rejected", func(t *testing.T) {
		o := baseOpts()
		o.namespaceLabelValue = "enabled"
		if _, err := validateOptions(&o); err == nil {
			t.Fatal("expected error when namespaceLabelValue is set without namespaceLabel")
		}
	})
	t.Run("empty service name rejected", func(t *testing.T) {
		o := baseOpts()
		o.webhookServiceName = "   "
		if _, err := validateOptions(&o); err == nil {
			t.Fatal("expected error for blank webhookServiceName")
		}
	})
	t.Run("invalid failure policy rejected", func(t *testing.T) {
		o := baseOpts()
		o.failurePolicy = "Always"
		if _, err := validateOptions(&o); err == nil {
			t.Fatal("expected error for invalid failurePolicy")
		}
	})
	t.Run("out of range webhook timeout rejected", func(t *testing.T) {
		for _, bad := range []int32{0, 31} {
			o := baseOpts()
			o.webhookTimeout = bad
			if _, err := validateOptions(&o); err == nil {
				t.Fatalf("expected error for webhookTimeout=%d", bad)
			}
		}
	})
	t.Run("non-positive intervals rejected", func(t *testing.T) {
		o := baseOpts()
		o.vwcResyncInterval = 0
		if _, err := validateOptions(&o); err == nil {
			t.Fatal("expected error for vwcResyncInterval=0")
		}
		o = baseOpts()
		o.namespaceFetchTimeout = 0
		if _, err := validateOptions(&o); err == nil {
			t.Fatal("expected error for namespaceFetchTimeout=0")
		}
	})
	t.Run("out of range webhook service port rejected", func(t *testing.T) {
		for _, bad := range []int32{0, 70000} {
			o := baseOpts()
			o.webhookServicePort = bad
			if _, err := validateOptions(&o); err == nil {
				t.Fatalf("expected error for webhookServicePort=%d", bad)
			}
		}
	})
}

func TestBuildEffectiveExcludedNamespaces(t *testing.T) {
	got := buildEffectiveExcludedNamespaces("flux-drift-webhook-system", "flux-system", []string{"ci", "flux-system"})
	want := []string{"kube-system", "kube-public", "kube-node-lease", "flux-drift-webhook-system", "flux-system", "ci"}
	if !slices.Equal(got, want) {
		t.Errorf("buildEffectiveExcludedNamespaces() = %v, want %v", got, want)
	}
}

func TestFormatVersion(t *testing.T) {
	got := formatVersion()
	if !strings.Contains(got, "flux-drift-webhook") || !strings.Contains(got, version) || !strings.Contains(got, commit) {
		t.Errorf("formatVersion() = %q, want prefix + version (%q) + commit (%q)", got, version, commit)
	}
}

func TestParseOptionsFrom_DefaultsAndFlags(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		opts, err := parseOptionsFrom(fs, nil)
		if err != nil {
			t.Fatalf("parseOptionsFrom() error = %v", err)
		}
		if opts.fluxNamespace != config.FluxNamespaceDefault || opts.webhookServicePort != 443 || opts.shutdownDelay != config.DefaultShutdownDelay {
			t.Errorf("unexpected defaults: fluxNS=%q port=%d shutdownDelay=%v", opts.fluxNamespace, opts.webhookServicePort, opts.shutdownDelay)
		}
	})

	t.Run("explicit flags and env overrides", func(t *testing.T) {
		t.Setenv("WEBHOOK_NAMESPACE", "webhook-system")
		t.Setenv("ALLOW_DRY_RUN", "true")
		t.Setenv("DEFAULT_RECONCILER_SA", "")
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		opts, err := parseOptionsFrom(fs, []string{
			"--version",
			"--audit-only=true",
			"--flux-namespace=custom-flux",
			"--shutdown-delay=5s",
			"--enable-pprof=true",
			"--webhook-service-name=custom-svc",
			"--webhook-service-port=8443",
			"--cert-manager-inject-ca-from=webhook-system/cert",
		})
		if err != nil {
			t.Fatalf("parseOptionsFrom() error = %v", err)
		}
		if !opts.showVersion || !opts.auditOnly || !opts.allowDryRun || !opts.enablePprof {
			t.Errorf("boolean flags not applied: %+v", opts)
		}
		if opts.fluxNamespace != "custom-flux" || opts.webhookNamespace != "webhook-system" || opts.defaultReconcilerSA != "" {
			t.Errorf("namespace/SA flags unexpected: flux=%q webhook=%q sa=%q", opts.fluxNamespace, opts.webhookNamespace, opts.defaultReconcilerSA)
		}
		if opts.shutdownDelay != 5*time.Second || opts.webhookServiceName != "custom-svc" || opts.webhookServicePort != 8443 {
			t.Errorf("service/drain flags unexpected: delay=%v svc=%q port=%d", opts.shutdownDelay, opts.webhookServiceName, opts.webhookServicePort)
		}
	})

	t.Run("discovery-interval deprecated alias precedence", func(t *testing.T) {
		fs1 := flag.NewFlagSet("legacy-only", flag.ContinueOnError)
		opts1, err := parseOptionsFrom(fs1, []string{"--discovery-interval=9m"})
		if err != nil {
			t.Fatalf("legacy-only parse error = %v", err)
		}
		if opts1.vwcResyncInterval != 9*time.Minute {
			t.Errorf("legacy-only vwcResyncInterval = %v, want 9m", opts1.vwcResyncInterval)
		}

		fs2 := flag.NewFlagSet("both-set", flag.ContinueOnError)
		opts2, err := parseOptionsFrom(fs2, []string{"--discovery-interval=9m", "--vwc-resync-interval=4m"})
		if err != nil {
			t.Fatalf("both-set parse error = %v", err)
		}
		if opts2.vwcResyncInterval != 4*time.Minute {
			t.Errorf("explicit --vwc-resync-interval should win, got %v, want 4m", opts2.vwcResyncInterval)
		}
	})
}

func TestParseOptionsFrom_EnvAndFlagErrors(t *testing.T) {
	tests := []struct {
		name string
		envK string
		envV string
		args []string
	}{
		{"bad VWC_RESYNC_INTERVAL", "VWC_RESYNC_INTERVAL", "notaduration", nil},
		{"bad ENABLE_PPROF", "ENABLE_PPROF", "notabool", nil},
		{"bad ALLOW_DRY_RUN", "ALLOW_DRY_RUN", "notabool", nil},
		{"bad WEBHOOK_SERVICE_PORT", "WEBHOOK_SERVICE_PORT", "notanint", nil},
		{"bad SHUTDOWN_DELAY", "SHUTDOWN_DELAY", "notaduration", nil},
		{"unknown CLI flag", "", "", []string{"--no-such-flag"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envK != "" {
				t.Setenv(tt.envK, tt.envV)
			}
			fs := flag.NewFlagSet(tt.name, flag.ContinueOnError)
			if _, err := parseOptionsFrom(fs, tt.args); err == nil {
				t.Fatalf("expected error for %s, got nil", tt.name)
			}
		})
	}
}

type fakeReadyzRegistrar struct {
	runnables []manager.Runnable
	checks    map[string]healthz.Checker
	addErr    error
	failCheck string
}

func (f *fakeReadyzRegistrar) Add(r manager.Runnable) error {
	if f.addErr != nil {
		return f.addErr
	}
	f.runnables = append(f.runnables, r)
	return nil
}

func (f *fakeReadyzRegistrar) AddReadyzCheck(name string, check healthz.Checker) error {
	if name == f.failCheck {
		return errors.New("boom")
	}
	if f.checks == nil {
		f.checks = make(map[string]healthz.Checker)
	}
	f.checks[name] = check
	return nil
}

func TestRegisterReadinessGates(t *testing.T) {
	started := func(_ *http.Request) error { return nil }

	t.Run("registers all three gates and runnable", func(t *testing.T) {
		reg := &fakeReadyzRegistrar{}
		gate, err := registerReadinessGates(reg, started)
		if err != nil {
			t.Fatalf("registerReadinessGates() error = %v", err)
		}
		if len(reg.runnables) != 1 {
			t.Fatalf("registered %d runnables, want 1", len(reg.runnables))
		}
		for _, name := range []string{"webhook-server", "cache-sync", "shutting-down"} {
			if _, ok := reg.checks[name]; !ok {
				t.Errorf("missing readyz check %q", name)
			}
		}
		if err := reg.checks["shutting-down"](nil); err != nil {
			t.Errorf("shutting-down check before drain = %v, want nil", err)
		}
		gate.BeginDrain()
		if err := reg.checks["shutting-down"](nil); err == nil {
			t.Error("shutting-down check after BeginDrain = nil, want error")
		}
	})

	t.Run("propagates registration errors", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			reg  fakeReadyzRegistrar
		}{
			{"webhook-server fail", fakeReadyzRegistrar{failCheck: "webhook-server"}},
			{"runnable add fail", fakeReadyzRegistrar{addErr: errors.New("add failed")}},
			{"cache-sync fail", fakeReadyzRegistrar{failCheck: "cache-sync"}},
			{"shutting-down fail", fakeReadyzRegistrar{failCheck: "shutting-down"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := registerReadinessGates(&tc.reg, started); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
			})
		}
	})
}

type fakeInformerGetter struct {
	seen []client.Object
	err  error
}

func (f *fakeInformerGetter) GetInformer(_ context.Context, obj client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	f.seen = append(f.seen, obj)
	if f.err != nil {
		return nil, f.err
	}
	return nil, nil
}

func TestWarmInformerCaches(t *testing.T) {
	wantCount := len(webhookhandler.CachedObjectTypes())

	t.Run("registers every cached object type", func(t *testing.T) {
		getter := &fakeInformerGetter{}
		warmInformerCaches(context.Background(), scheme, getter, logr.Discard())
		if len(getter.seen) != wantCount {
			t.Errorf("warmed %d types, want %d", len(getter.seen), wantCount)
		}
	})

	t.Run("continues gracefully when GetInformer fails", func(t *testing.T) {
		getter := &fakeInformerGetter{err: errors.New("no matches for kind")}
		warmInformerCaches(context.Background(), scheme, getter, logr.Discard())
		if len(getter.seen) != wantCount {
			t.Errorf("attempted %d types despite error, want %d", len(getter.seen), wantCount)
		}
	})
}
