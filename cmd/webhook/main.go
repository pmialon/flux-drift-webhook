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

// Command flux-drift-webhook runs the validating admission webhook that
// prevents manual drift on FluxCD-managed resources. It bootstraps a
// controller-runtime manager from the fluxcd/pkg/runtime option structs.
package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	flag "github.com/spf13/pflag"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/fluxcd/pkg/runtime/events"
	"github.com/fluxcd/pkg/runtime/leaderelection"
	"github.com/fluxcd/pkg/runtime/logger"
	"github.com/fluxcd/pkg/runtime/pprof"
	"github.com/fluxcd/pkg/runtime/probes"

	"github.com/pmialon/flux-drift-webhook/internal/config"
	"github.com/pmialon/flux-drift-webhook/internal/controller"
	"github.com/pmialon/flux-drift-webhook/internal/metrics"
	webhookhandler "github.com/pmialon/flux-drift-webhook/internal/webhook"
)

var (
	// version and commit are overridden at link time via -ldflags.
	version = "dev"
	commit  = "unknown"

	scheme = runtime.NewScheme()
)

func init() {
	_ = clientgoscheme.AddToScheme(scheme)
	_ = admissionregistrationv1.AddToScheme(scheme)
}

type webhookOptions struct {
	showVersion             bool
	webhookPort             int
	metricsAddr             string
	healthAddr              string
	certDir                 string
	auditOnly               bool
	fluxNamespace           string
	webhookNamespace        string
	webhookName             string
	vwcResyncInterval       time.Duration
	discoveryInterval       time.Duration
	namespaceLabel          string
	namespaceLabelValue     string
	namespaceFetchTimeout   time.Duration
	systemControllerSAs     string
	kubeAPIQPS              float32
	kubeAPIBurst            int
	failurePolicy           string
	webhookTimeout          int32
	extraExcludedNamespaces string
	enablePprof             bool
	defaultReconcilerSA     string
	webhookServiceName      string
	webhookServicePort      int32
	certManagerInjectCAFrom string
	allowDryRun             bool
	shutdownDelay           time.Duration

	leaderElectionOptions leaderelection.Options
	loggerOptions         logger.Options
}

func formatVersion() string {
	return fmt.Sprintf("flux-drift-webhook %s (%s)", version, commit)
}

func parseOptionsFrom(fs *flag.FlagSet, args []string) (webhookOptions, error) {
	var opts webhookOptions

	// Fail fast on malformed environment values: a typo silently falling back
	// to a default is worse than a crash at startup.
	resyncDefault, err := resyncIntervalDefault()
	if err != nil {
		return opts, err
	}
	enablePprofDefault, err := getEnvBool("ENABLE_PPROF", false)
	if err != nil {
		return opts, err
	}
	allowDryRunDefault, err := getEnvBool("ALLOW_DRY_RUN", false)
	if err != nil {
		return opts, err
	}
	webhookServicePortDefault, err := getEnvInt32("WEBHOOK_SERVICE_PORT", 443)
	if err != nil {
		return opts, err
	}
	shutdownDelayDefault, err := getEnvDuration("SHUTDOWN_DELAY", config.DefaultShutdownDelay)
	if err != nil {
		return opts, err
	}
	defaultReconcilerSADefault := getEnvAllowEmpty("DEFAULT_RECONCILER_SA", strings.Join(config.FluxReconcilerServiceAccounts(), ","))

	fs.BoolVar(&opts.showVersion, "version", false, "Print version information and exit")
	fs.IntVar(&opts.webhookPort, "webhook-port", config.DefaultWebhookPort, "Webhook server port")
	fs.StringVar(&opts.metricsAddr, "metrics-bind-addr", ":8080", "Metrics endpoint address")
	fs.StringVar(&opts.healthAddr, "health-probe-bind-addr", ":8081", "Health probe address")
	fs.StringVar(&opts.certDir, "cert-dir", config.DefaultCertDir, "TLS certificates directory")
	fs.BoolVar(&opts.auditOnly, "audit-only", false, "Audit-only mode (log without blocking)")
	fs.StringVar(&opts.fluxNamespace, "flux-namespace", getEnv("FLUX_NAMESPACE", config.FluxNamespaceDefault),
		"Namespace where Flux controllers run (used to recognise owning Flux reconciler ServiceAccounts)")
	fs.StringVar(&opts.webhookNamespace, "webhook-namespace", getEnv("WEBHOOK_NAMESPACE", ""),
		"Namespace where the webhook Service and leader-election Lease live (defaults to --flux-namespace)")
	fs.StringVar(&opts.webhookName, "webhook-name", getEnv("WEBHOOK_NAME", config.WebhookName), "ValidatingWebhookConfiguration name")
	fs.DurationVar(&opts.vwcResyncInterval, "vwc-resync-interval", resyncDefault,
		"Interval between ValidatingWebhookConfiguration re-applies")
	fs.DurationVar(&opts.discoveryInterval, "discovery-interval", resyncDefault,
		"Deprecated alias for --vwc-resync-interval")
	fs.StringVar(&opts.namespaceLabel, "namespace-label", "", "Optional: namespace label key to filter webhook scope")
	fs.StringVar(&opts.namespaceLabelValue, "namespace-label-value", "", "Optional: namespace label value to match (requires namespace-label)")
	fs.DurationVar(&opts.namespaceFetchTimeout, "namespace-fetch-timeout", webhookhandler.DefaultNamespaceFetchTimeout,
		"Timeout for namespace label lookups")
	fs.StringVar(&opts.systemControllerSAs, "system-controller-sas", getEnv("SYSTEM_CONTROLLER_SAS", ""),
		"Extra control-plane identities (CSV of namespace:name SA shorthands or full system: usernames) "+
			"allowed to create Flux-labelled derived resources, delete Flux-applied resources and add "+
			"ownerReferences to them; merged with built-in defaults")
	fs.Float32Var(&opts.kubeAPIQPS, "kube-api-qps", 50.0, "The maximum queries-per-second of requests sent to the Kubernetes API.")
	fs.IntVar(&opts.kubeAPIBurst, "kube-api-burst", 300, "The maximum burst queries-per-second of requests sent to the Kubernetes API.")
	fs.StringVar(&opts.failurePolicy, "failure-policy", getEnv("FAILURE_POLICY", string(admissionregistrationv1.Ignore)),
		"failurePolicy the controller applies to both VWC entries (Ignore or Fail); "+
			"must match the deployed manifest or the two SSA appliers churn")
	fs.Int32Var(&opts.webhookTimeout, "webhook-timeout", 3,
		"timeoutSeconds the controller applies to both VWC entries (1-30); must match the deployed manifest")
	fs.StringVar(&opts.extraExcludedNamespaces, "extra-excluded-namespaces", getEnv("EXTRA_EXCLUDED_NAMESPACES", ""),
		"CSV of extra namespaces appended to the VWC namespaceSelector exclusion list "+
			"(after kube-system, kube-public, kube-node-lease, webhook namespace and Flux namespace); "+
			"must match the deployed manifest order")
	fs.BoolVar(&opts.enablePprof, "enable-pprof", enablePprofDefault,
		"Expose /debug/pprof/* handlers on the metrics server port (disabled by default)")
	fs.StringVar(&opts.defaultReconcilerSA, "default-reconciler-sa", defaultReconcilerSADefault,
		"CSV of fallback reconciler service account names accepted in the owning "+
			"Kustomization/HelmRelease namespace when .spec.serviceAccountName is unset "+
			"or the owner is unreadable; set to empty string to disable fallback")
	fs.StringVar(&opts.webhookServiceName, "webhook-service-name", getEnv("WEBHOOK_SERVICE_NAME", "flux-drift-webhook"),
		"Name of the backing Kubernetes Service referenced by the ValidatingWebhookConfiguration")
	fs.Int32Var(&opts.webhookServicePort, "webhook-service-port", webhookServicePortDefault,
		"Port of the backing Kubernetes Service referenced by the ValidatingWebhookConfiguration (1-65535)")
	fs.StringVar(&opts.certManagerInjectCAFrom, "cert-manager-inject-ca-from", getEnv("CERT_MANAGER_INJECT_CA_FROM", ""),
		"Optional cert-manager.io/inject-ca-from annotation (<namespace>/<certificate>) applied to the VWC so recreated VWCs self-heal their caBundle")
	fs.BoolVar(&opts.allowDryRun, "allow-dry-run", allowDryRunDefault,
		"Allow server-side dry-run requests (e.g. kubectl diff / flux diff) with warnings instead of denying (default false)")
	fs.DurationVar(&opts.shutdownDelay, "shutdown-delay", shutdownDelayDefault,
		"Grace period after SIGTERM during which /readyz reports unready before stopping the manager (allows endpoints to drain)")

	opts.leaderElectionOptions.BindFlags(fs)
	opts.loggerOptions.BindFlags(fs)

	// pflag prints a deprecation warning whenever the alias is used and hides
	// it from --help; the precedence logic below still honours it.
	_ = fs.MarkDeprecated("discovery-interval", "use --vwc-resync-interval")

	if err := fs.Parse(args); err != nil {
		return opts, err
	}

	// An explicit --vwc-resync-interval wins over the deprecated alias.
	if fs.Changed("discovery-interval") && !fs.Changed("vwc-resync-interval") {
		opts.vwcResyncInterval = opts.discoveryInterval
	}

	return opts, nil
}

func validateOptions(opts *webhookOptions) (admissionregistrationv1.FailurePolicyType, error) {
	if opts.namespaceLabelValue != "" && opts.namespaceLabel == "" {
		return "", errors.New("namespace-label-value requires namespace-label to be set")
	}
	vwcFailurePolicy, err := parseFailurePolicy(opts.failurePolicy)
	if err != nil {
		return "", fmt.Errorf("invalid --failure-policy: %w", err)
	}
	if opts.webhookTimeout < 1 || opts.webhookTimeout > 30 {
		return "", fmt.Errorf("invalid --webhook-timeout: must be between 1 and 30 seconds, got %d", opts.webhookTimeout)
	}
	if opts.vwcResyncInterval <= 0 {
		return "", fmt.Errorf("invalid --vwc-resync-interval: must be positive, got %s", opts.vwcResyncInterval)
	}
	if opts.namespaceFetchTimeout <= 0 {
		return "", fmt.Errorf("invalid --namespace-fetch-timeout: must be positive, got %s", opts.namespaceFetchTimeout)
	}
	if opts.webhookServicePort < 1 || opts.webhookServicePort > 65535 {
		return "", fmt.Errorf("invalid --webhook-service-port: must be between 1 and 65535, got %d", opts.webhookServicePort)
	}
	if strings.TrimSpace(opts.webhookServiceName) == "" {
		return "", errors.New("invalid --webhook-service-name: must be non-empty")
	}
	if opts.shutdownDelay < 0 {
		return "", fmt.Errorf("invalid --shutdown-delay: must be non-negative, got %s", opts.shutdownDelay)
	}
	return vwcFailurePolicy, nil
}

func main() {
	if err := run(ctrl.SetupSignalHandler(), os.Args[1:], os.Stdout, os.Stderr, ctrl.GetConfig); err != nil {
		os.Exit(1)
	}
}

// run is the whole program: it parses args, validates the configuration and
// serves until ctx is cancelled. Whatever makes it stop is reported before it
// returns — on stderr while there is no logger yet, through the logger after.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, restConfig func() (*rest.Config, error)) error {
	fs := flag.NewFlagSet("flux-drift-webhook", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opts, err := parseOptionsFrom(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return err
	}

	if opts.showVersion {
		fmt.Fprintln(stdout, formatVersion())
		return nil
	}

	log := logger.NewLogger(opts.loggerOptions)
	logger.SetLogger(log)

	if err := serve(ctx, opts, restConfig, log); err != nil {
		log.Error(err, "flux-drift-webhook stopped")
		return err
	}
	log.Info("shutdown complete")
	return nil
}

// serve builds the manager the options describe and runs it until ctx is
// cancelled and the shutdown delay has passed.
func serve(ctx context.Context, opts webhookOptions, restConfig func() (*rest.Config, error), log logr.Logger) error {
	// Fail fast on invalid VWC/runtime knobs: the apiserver would reject the SSA
	// apply at runtime, which with failurePolicy Ignore degrades to silent fail-open.
	vwcFailurePolicy, err := validateOptions(&opts)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	systemControllerSAs, err := mergeSystemControllerSAs(opts.systemControllerSAs)
	if err != nil {
		return fmt.Errorf("invalid --system-controller-sas: %w", err)
	}

	effectiveWebhookNamespace := cmp.Or(opts.webhookNamespace, opts.fluxNamespace)

	log.Info("starting flux-drift-webhook",
		"version", version,
		"commit", commit,
		"auditOnly", opts.auditOnly,
		"fluxNamespace", opts.fluxNamespace,
		"webhookNamespace", effectiveWebhookNamespace,
		"vwcResyncInterval", opts.vwcResyncInterval,
		"shutdownDelay", opts.shutdownDelay,
	)

	cfg, err := restConfig()
	if err != nil {
		return fmt.Errorf("unable to load the Kubernetes client configuration: %w", err)
	}
	cfg.QPS = opts.kubeAPIQPS
	cfg.Burst = opts.kubeAPIBurst

	metricsOptions := metricsserver.Options{
		BindAddress: opts.metricsAddr,
	}
	if opts.enablePprof {
		metricsOptions.ExtraHandlers = pprof.GetHandlers()
	}

	cacheOpts := webhookhandler.CacheOptions()
	// Scope the ValidatingWebhookConfiguration informer to the single managed
	// VWC by name. Kept outside webhookhandler.CacheOptions so that helper
	// stays free of ByObject entries (which are REST-mapped eagerly and would
	// fail on clusters missing optional CRDs). admissionregistration.k8s.io/v1
	// is a built-in GA group always present on Kubernetes 1.30+.
	cacheOpts.ByObject = map[client.Object]cache.ByObject{
		&admissionregistrationv1.ValidatingWebhookConfiguration{}: {
			Field: fields.OneTermEqualSelector("metadata.name", opts.webhookName),
		},
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		// Serve unstructured reads (owning Kustomization/HelmRelease lookups)
		// from the cache instead of hitting the API server on every request.
		Client: client.Options{Cache: &client.CacheOptions{Unstructured: true}},
		// The informers are cluster-wide and grow with the GitOps estate, while
		// the container runs under a small memory limit: cache only what the
		// handler reads (owners stripped to four fields, namespaces
		// metadata-only, managedFields dropped everywhere). See
		// webhookhandler.CacheOptions and the "Resource sizing" README section.
		Cache:                  cacheOpts,
		Metrics:                metricsOptions,
		HealthProbeBindAddress: opts.healthAddr,
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    opts.webhookPort,
			CertDir: opts.certDir,
			TLSOpts: []func(*tls.Config){configureWebhookTLS},
		}),
		LeaderElection:                opts.leaderElectionOptions.Enable,
		LeaderElectionID:              "flux-drift-webhook-leader",
		LeaderElectionNamespace:       effectiveWebhookNamespace,
		LeaderElectionReleaseOnCancel: opts.leaderElectionOptions.ReleaseOnCancel,
		LeaseDuration:                 &opts.leaderElectionOptions.LeaseDuration,
		RenewDeadline:                 &opts.leaderElectionOptions.RenewDeadline,
		RetryPeriod:                   &opts.leaderElectionOptions.RetryPeriod,
	})
	if err != nil {
		return fmt.Errorf("unable to create manager: %w", err)
	}

	m := metrics.NewMetrics()

	extraExcluded := splitCSV(opts.extraExcludedNamespaces)
	handler := newAdmissionHandler(opts, effectiveWebhookNamespace, systemControllerSAs)
	handler.Log = log.WithName("webhook")
	handler.Metrics = m
	handler.Client = mgr.GetClient()

	mgr.GetWebhookServer().Register(config.WebhookPath, &webhook.Admission{Handler: handler})

	// Local Kubernetes Events only (no external notification-controller webhook),
	// hence an empty webhook address. events.Recorder wraps the manager's
	// events/v1 recorder and satisfies k8s.io/client-go/tools/events.EventRecorder.
	eventRecorder, err := events.NewRecorder(log.WithName("event-recorder"), "", "flux-drift-webhook", events.WithManager(mgr))
	if err != nil {
		return fmt.Errorf("unable to create event recorder: %w", err)
	}

	if err := (&controller.WebhookConfigReconciler{
		Client:                  mgr.GetClient(),
		Metrics:                 m,
		EventRecorder:           eventRecorder,
		WebhookName:             opts.webhookName,
		WebhookNamespace:        effectiveWebhookNamespace,
		FluxNamespace:           opts.fluxNamespace,
		WebhookService:          opts.webhookServiceName,
		WebhookServicePort:      opts.webhookServicePort,
		WebhookPath:             config.WebhookPath,
		CertManagerInjectCAFrom: opts.certManagerInjectCAFrom,
		ResyncInterval:          opts.vwcResyncInterval,
		FailurePolicy:           vwcFailurePolicy,
		TimeoutSeconds:          opts.webhookTimeout,
		ExtraExcludedNamespaces: extraExcluded,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to setup webhook config controller: %w", err)
	}

	probes.SetupChecks(mgr, log)

	gate, err := registerReadinessGates(mgr, mgr.GetWebhookServer().StartedChecker())
	if err != nil {
		return fmt.Errorf("unable to register readiness checks: %w", err)
	}

	warmInformerCaches(ctx, mgr.GetScheme(), mgr.GetCache(), log)

	mgrCtx, stopDrain := newDrainingContext(ctx, opts.shutdownDelay, gate, log)
	defer stopDrain()

	log.Info("starting manager")
	if err := mgr.Start(mgrCtx); err != nil {
		return fmt.Errorf("manager exited with error: %w", err)
	}
	return nil
}

type readyzRegistrar interface {
	Add(manager.Runnable) error
	AddReadyzCheck(name string, check healthz.Checker) error
}

// registerReadinessGates attaches the three custom readyz checks:
//  1. webhook-server: green once the TLS listener is bound.
//  2. cache-sync: green once the informer caches have completed initial sync.
//  3. shutting-down: flips red immediately on SIGTERM while in-flight traffic drains.
func registerReadinessGates(r readyzRegistrar, startedChecker healthz.Checker) (*shutdownGate, error) {
	// Gate readiness on the webhook server actually serving: probes.SetupChecks
	// only registers ping checks, so without this the pod reports Ready before
	// the TLS listener is bound and the Service could route requests into a
	// connection refused (failurePolicy Ignore would silently allow them).
	if err := r.AddReadyzCheck("webhook-server", startedChecker); err != nil {
		return nil, fmt.Errorf("register webhook-server check: %w", err)
	}

	// Gate readiness on the informer caches too. controller-runtime deliberately
	// starts the webhook server *before* the caches (see the WARNING in
	// manager/internal.go), so the TLS listener is up — and StartedChecker green —
	// while every cache-backed lookup still fails. Those lookups are fail-closed,
	// so without this the pod takes admission traffic during its cold start and
	// denies legitimate requests.
	synced := &cachesSynced{ch: make(chan struct{})}
	if err := r.Add(synced); err != nil {
		return nil, fmt.Errorf("register cache-sync runnable: %w", err)
	}
	if err := r.AddReadyzCheck("cache-sync", synced.Check); err != nil {
		return nil, fmt.Errorf("register cache-sync check: %w", err)
	}

	gate := &shutdownGate{}
	if err := r.AddReadyzCheck("shutting-down", gate.Check); err != nil {
		return nil, fmt.Errorf("register shutting-down check: %w", err)
	}
	return gate, nil
}

// shutdownGate flips /readyz unready on SIGTERM so kube-proxy / EndpointSlices
// remove the pod from Service routing before the TLS listener shuts down.
type shutdownGate struct {
	draining atomic.Bool
}

// BeginDrain marks the pod as draining so Check immediately fails readiness.
func (g *shutdownGate) BeginDrain() {
	g.draining.Store(true)
}

// Check is the readyz checker backed by the draining flag.
func (g *shutdownGate) Check(_ *http.Request) error {
	if g.draining.Load() {
		return errors.New("webhook is shutting down")
	}
	return nil
}

// newDrainingContext derives a context for mgr.Start that delays cancellation
// by delay after parent is cancelled (SIGTERM/SIGINT). On parent cancellation,
// gate is flipped unready immediately so the pod is removed from Service
// endpoints while the TLS listener keeps serving in-flight/in-transit requests.
// Call the returned stop function after mgr.Start returns to release the
// watcher goroutine if the manager exits early.
func newDrainingContext(parent context.Context, delay time.Duration, gate *shutdownGate, log logr.Logger) (context.Context, func()) {
	mgrCtx, cancelMgr := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer cancelMgr()
		select {
		case <-parent.Done():
			gate.BeginDrain()
			if delay > 0 {
				log.Info("shutdown signal received; marked unready and draining", "shutdownDelay", delay)
				timer := time.NewTimer(delay)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-done:
				}
			}
		case <-done:
		}
	}()
	return mgrCtx, func() {
		close(done)
	}
}

// cachesSynced reports whether the manager's informer caches have completed
// their initial sync. controller-runtime starts the "Others" runnable group only
// after runnables.Caches.Start has waited for that sync, so Start being called is
// the signal.
//
// NeedLeaderElection must report false: a bare Runnable falls through to the
// leader-election group, which with --enable-leader-election (the deploy
// overlays set it) would leave every non-leader replica permanently unready.
type cachesSynced struct {
	ch chan struct{}
}

func (c *cachesSynced) Start(ctx context.Context) error {
	close(c.ch)
	<-ctx.Done()
	return nil
}

func (c *cachesSynced) NeedLeaderElection() bool { return false }

// Check is the readyz checker backed by the signal above.
func (c *cachesSynced) Check(_ *http.Request) error {
	select {
	case <-c.ch:
		return nil
	default:
		return errors.New("informer caches have not completed their initial sync")
	}
}

// warmInformerCaches registers the informers the admission handler reads from
// before the manager starts. Informers registered at this point are covered by
// the manager's initial cache sync, so by the time readiness flips the lookups
// are served from a warm cache. Left to itself the cache creates each informer
// lazily, on the first request that needs it, which pays the list+watch inline.
//
// Registration is cheap and non-blocking here: cache.GetInformer only waits for
// a sync once the cache is running, which it is not before mgr.Start.
//
// A type that cannot be resolved — CRD absent, e.g. a cluster running
// kustomize-controller but not helm-controller — is skipped with a warning
// rather than being fatal. The handler already tolerates an unreadable owner,
// and refusing to start would make the webhook unusable on such clusters.
type informerGetter interface {
	GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error)
}

func warmInformerCaches(ctx context.Context, s *runtime.Scheme, c informerGetter, log logr.Logger) {
	for _, obj := range webhookhandler.CachedObjectTypes() {
		name := fmt.Sprintf("%T", obj)
		if gvk, err := apiutil.GVKForObject(obj, s); err == nil {
			name = gvk.String()
		}
		if _, err := c.GetInformer(ctx, obj); err != nil {
			log.Info("skipping informer pre-warm; this type is not cached, so the checks "+
				"that read it stay fail-closed until its first use syncs it",
				"type", name, "error", err.Error())
			continue
		}
		log.V(1).Info("informer registered for initial cache sync", "type", name)
	}
}

// resyncIntervalDefault resolves the ValidatingWebhookConfiguration resync
// default from the environment. VWC_RESYNC_INTERVAL wins; DISCOVERY_INTERVAL is
// the pre-1.0 name, still honoured so an upgrade does not silently reset the
// cadence of a deployment that set it.
func resyncIntervalDefault() (time.Duration, error) {
	legacy, err := getEnvDuration("DISCOVERY_INTERVAL", config.DefaultVWCResyncInterval)
	if err != nil {
		return 0, err
	}
	return getEnvDuration("VWC_RESYNC_INTERVAL", legacy)
}

// parseFailurePolicy validates the --failure-policy flag value.
func parseFailurePolicy(v string) (admissionregistrationv1.FailurePolicyType, error) {
	switch admissionregistrationv1.FailurePolicyType(v) {
	case admissionregistrationv1.Ignore:
		return admissionregistrationv1.Ignore, nil
	case admissionregistrationv1.Fail:
		return admissionregistrationv1.Fail, nil
	default:
		return "", fmt.Errorf("must be %q or %q, got %q",
			admissionregistrationv1.Ignore, admissionregistrationv1.Fail, v)
	}
}

// splitCSV splits a comma-separated flag value into trimmed, non-empty tokens,
// preserving their order (the VWC exclusion list is order-sensitive under SSA).
func splitCSV(csv string) []string {
	var out []string
	for _, e := range strings.Split(csv, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}

// newAdmissionHandler builds the admission handler the options describe,
// without its logger, metrics and client. The namespaces it leaves alone are
// those the ValidatingWebhookConfiguration excludes: the webhook's own, the
// Flux namespace and the extra ones.
func newAdmissionHandler(opts webhookOptions, webhookNamespace string, systemControllerSAs []string) *webhookhandler.DriftPreventionHandler {
	return &webhookhandler.DriftPreventionHandler{
		FluxNamespace:         opts.fluxNamespace,
		AuditOnly:             opts.auditOnly,
		NamespaceLabel:        opts.namespaceLabel,
		NamespaceLabelValue:   opts.namespaceLabelValue,
		NamespaceFetchTimeout: opts.namespaceFetchTimeout,
		SystemControllerSAs:   systemControllerSAs,
		ReconcilerFallbackSAs: splitCSV(opts.defaultReconcilerSA),
		ExcludedNamespaces: config.BuildExcludedNamespaces(
			webhookNamespace, opts.fluxNamespace, splitCSV(opts.extraExcludedNamespaces)),
		AllowDryRun: opts.allowDryRun,
	}
}

// mergeSystemControllerSAs returns the built-in default control-plane service
// accounts unioned with any operator-supplied entries (CSV). Defaults are
// always included so configuring extras never drops them.
//
// Entries are validated: a well-intentioned entry in the FULL service-account
// username form (system:serviceaccount:<ns>:<name>) can never match either
// comparison branch in IsSystemController — the username branch excludes that
// prefix and the shorthand branch compares "<ns>:<name>" — so it would be
// silently inert, producing unexplainable denies in production. Failing fast
// at startup is the policy for exactly this class of mistake.
func mergeSystemControllerSAs(csv string) ([]string, error) {
	result := config.DefaultSystemControllerServiceAccounts()
	for _, e := range splitCSV(csv) {
		if slices.Contains(result, e) {
			continue
		}
		if strings.HasPrefix(e, "system:serviceaccount:") {
			return nil, fmt.Errorf(
				"entry %q uses the full service-account username form, which never matches; "+
					"use the namespace:name shorthand instead", e)
		}
		if !strings.HasPrefix(e, "system:") {
			parts := strings.Split(e, ":")
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				return nil, fmt.Errorf(
					"entry %q is neither a namespace:name service-account shorthand nor a "+
						"full system: component username", e)
			}
		}
		result = append(result, e)
	}
	return result, nil
}

func getEnv(key, defaultValue string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultValue
}

// getEnvAllowEmpty returns the value of key when set in the environment
// (including an explicit empty string ""), and defaultValue only when unset.
func getEnvAllowEmpty(key, defaultValue string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return defaultValue
}

func getEnvBool(key string, defaultValue bool) (bool, error) {
	v := os.Getenv(key)
	if v == "" {
		return defaultValue, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("invalid boolean %q for %s: %w", v, key, err)
	}
	return b, nil
}

func getEnvInt32(key string, defaultValue int32) (int32, error) {
	v := os.Getenv(key)
	if v == "" {
		return defaultValue, nil
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid integer %q for %s: %w", v, key, err)
	}
	return int32(n), nil
}

// configureWebhookTLS enforces TLS 1.2+ with modern AEAD ECDHE cipher suites
// on the webhook server listener (TLS 1.3 cipher suites are managed by Go).
func configureWebhookTLS(cfg *tls.Config) {
	cfg.MinVersion = tls.VersionTLS12
	cfg.CipherSuites = []uint16{
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
		tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
	}
}

func getEnvDuration(key string, defaultValue time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return defaultValue, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q for %s: %w", v, key, err)
	}
	return d, nil
}
