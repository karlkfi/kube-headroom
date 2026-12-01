package main

import (
	"context"
	"crypto/tls"
	"flag"
	"os"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	corev1 "k8s.io/api/core/v1"

	kubeheadroomv1beta1 "github.com/karlkfi/kube-headroom/api/v1beta1"
	"github.com/karlkfi/kube-headroom/internal/controller"
	"github.com/karlkfi/kube-headroom/internal/vpa"
	webhookv1 "github.com/karlkfi/kube-headroom/internal/webhook/v1"
	// +kubebuilder:scaffold:imports
)

// Documented defaults for the controller's global Kubernetes client rate limits
// (§8.6), mirroring the HeadroomConfig CRD defaults for rateLimits.clientQPS and
// rateLimits.clientBurst. Used when the singleton config is absent at startup.
const (
	defaultClientQPS   float32 = 50
	defaultClientBurst int     = 100
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(kubeheadroomv1beta1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var backoffPeriod time.Duration
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.DurationVar(&backoffPeriod, "backoff-period", controller.DefaultBackoffPeriod,
		"How long a pod is left alone after a CPU-limit resize is refused before it is retried.")
	// Production defaults: JSON encoding, Info level, no stacktraces on warnings.
	// Developers can still opt into console/debug output via the --zap-* flags
	// (e.g. --zap-devel), which BindFlags wires up below.
	opts := zap.Options{
		Development: false,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if backoffPeriod <= 0 {
		setupLog.Error(nil, "--backoff-period must be positive", "backoff-period", backoffPeriod)
		os.Exit(1)
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	// Apply the configured global client QPS/burst to the REST config before the
	// manager builds its clients, so spec.rateLimits bounds cluster-wide write
	// pressure (§8.6) — not just the per-node token bucket. A short bootstrap read
	// of the singleton is needed because the manager's cache isn't up yet.
	restConfig := ctrl.GetConfigOrDie()
	qps, burst := bootstrapRateLimits(context.Background(), restConfig)
	shareClientRateLimit(restConfig, qps, burst)
	setupLog.Info("Applied client rate limits", "qps", qps, "burst", burst)

	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "605152a6.dev",
		// LeaderElectionReleaseOnCancel makes the outgoing leader release its lease
		// on graceful shutdown so the standby starts reconciling near-instantly,
		// instead of waiting the full LeaseDuration (~15s) on every rollout. This is
		// safe only if the binary exits immediately once the manager stops: Headroom
		// does no post-stop cleanup — mgr.Start is the last call in main() with no
		// deferred teardown — so the precondition holds (Q38).
		LeaderElectionReleaseOnCancel: true,
		// The pod cache holds every pod in the cluster, so drop what nothing reads (§9.4.3).
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {Transform: controller.StripPod},
		}},
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	vpas := vpa.NewPoller(mgr.GetAPIReader())
	if err := mgr.Add(vpas); err != nil {
		setupLog.Error(err, "Failed to add the VerticalPodAutoscaler poller")
		os.Exit(1)
	}

	// The node reconciler owns the managed-pod accounting; the config reconciler
	// reads it to populate HeadroomConfig status, so it is constructed first and
	// handed in (Q26).
	nodeReconciler := &controller.NodeReconciler{
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		Recorder:      mgr.GetEventRecorder("headroom-node-controller"),
		BackoffPeriod: backoffPeriod,
		VPAs:          vpas,
	}
	if err := nodeReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "node")
		os.Exit(1)
	}
	if err := (&controller.HeadroomConfigReconciler{
		Client:       mgr.GetClient(),
		Scheme:       mgr.GetScheme(),
		ManagedState: nodeReconciler,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "headroomconfig")
		os.Exit(1)
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1.SetupPodWebhookWithManager(mgr, vpas); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "Pod")
			os.Exit(1)
		}
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

// bootstrapRateLimits reads the singleton HeadroomConfig with a short-lived
// direct client (the manager's cache isn't running yet) and returns the client
// QPS/burst to apply to the REST config. Any failure — client build error,
// config absent, or read error — falls back to the documented defaults so a
// fresh install still starts with a bounded write budget (§8.6).
func bootstrapRateLimits(ctx context.Context, restConfig *rest.Config) (float32, int) {
	c, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		setupLog.Info("Bootstrap client for rate-limit read failed; using default client rate limits",
			"err", err.Error())
		return defaultClientQPS, defaultClientBurst
	}
	var hc kubeheadroomv1beta1.HeadroomConfig
	if err := c.Get(ctx, types.NamespacedName{Name: kubeheadroomv1beta1.SingletonName}, &hc); err != nil {
		if !apierrors.IsNotFound(err) {
			setupLog.Info("Reading HeadroomConfig for rate limits failed; using defaults", "err", err.Error())
		}
		return defaultClientQPS, defaultClientBurst
	}
	return rateLimitsFrom(&hc)
}

// shareClientRateLimit gives every client built from restConfig one token bucket.
// With only QPS and Burst set, client-go builds a bucket per REST client, and
// controller-runtime keeps one per kind and per typed or unstructured form, so a
// resize and a status annotation write would each get the whole budget.
func shareClientRateLimit(restConfig *rest.Config, qps float32, burst int) {
	restConfig.QPS = qps
	restConfig.Burst = burst
	restConfig.RateLimiter = flowcontrol.NewTokenBucketRateLimiter(qps, burst)
}

// rateLimitsFrom resolves the client QPS/burst from a HeadroomConfig, applying
// the documented defaults for any unset (zero) field. The apiserver normally
// defaults these via the CRD schema; the explicit fallback keeps the controller
// correct even against a config written without them.
func rateLimitsFrom(hc *kubeheadroomv1beta1.HeadroomConfig) (float32, int) {
	qps, burst := defaultClientQPS, defaultClientBurst
	if hc == nil {
		return qps, burst
	}
	if v := hc.Spec.RateLimits.ClientQPS; v > 0 {
		qps = float32(v)
	}
	if v := hc.Spec.RateLimits.ClientBurst; v > 0 {
		burst = int(v)
	}
	return qps, burst
}
