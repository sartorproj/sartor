/*
Copyright 2025.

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
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/engine"

	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/controller"
	"github.com/sartorproj/sartor/internal/oom"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/secretref"
	"github.com/sartorproj/sartor/internal/targetkind"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(autoscalingv1alpha1.AddToScheme(scheme))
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
	var tlsOpts []func(*tls.Config)
	var enableOOMPatching bool
	var enableGitWriteBack bool
	var analysisInterval time.Duration
	var workloadSourceFlag string
	var targetKindsConfig string
	var trackPullRequests *bool
	var prCheckInterval time.Duration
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
	flag.BoolVar(&enableOOMPatching, "enable-oom-patching", false,
		"If set, watch pods for OOMKilled containers and raise the memory limit of workloads "+
			"targeted by a non-paused Tailoring. Requires update/patch on deployments, statefulsets and daemonsets.")
	flag.BoolVar(&enableGitWriteBack, "enable-git-writeback", false,
		"If set, write recommendations back to Git and open pull requests, or merge requests on GitLab. "+
			"When unset the controller never touches Git.")
	flag.DurationVar(&analysisInterval, "analysis-interval", engine.DefaultAnalysisInterval,
		"Time between analyses of a Tailoring. Spec changes are picked up by the next scheduled analysis; "+
			"only a new target is analyzed right away.")
	flag.StringVar(&workloadSourceFlag, "workload-source", string(engine.WorkloadSourceKubernetes),
		"Where workload state is read from: \"kubernetes\" (the Kubernetes API) or \"metrics\" "+
			"(kube-state-metrics series in the metrics backend; the target cluster's API is not used).")
	flag.StringVar(&targetKindsConfig, targetkind.ConfigFlag, "", targetkind.ConfigFlagUsage)
	flag.BoolFunc("track-pull-requests",
		"If set, check the pull or merge requests Sartor opened and record in the Tailoring status when they are merged, "+
			"closed or closed with the sartor-ignore label. Defaults to the value of --enable-git-writeback. "+
			"Set it when pull requests are only opened through the server's MCP tools.",
		func(value string) error {
			v, err := strconv.ParseBool(value)
			trackPullRequests = &v
			return err
		})
	flag.DurationVar(&prCheckInterval, "pr-check-interval", controller.PRCheckInterval,
		"Time between checks of an open pull or merge request, at least 1m. Closed ones are checked hourly. "+
			"Every check is one request to the Git provider.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if analysisInterval <= 0 {
		setupLog.Error(nil, "--analysis-interval must be positive", "value", analysisInterval)
		os.Exit(1)
	}
	if prCheckInterval < controller.MinPRCheckInterval {
		setupLog.Error(nil, "--pr-check-interval is too short",
			"value", prCheckInterval, "minimum", controller.MinPRCheckInterval)
		os.Exit(1)
	}
	workloadSource, err := validateWorkloadSource(workloadSourceFlag, enableOOMPatching)
	if err != nil {
		setupLog.Error(err, "invalid flags")
		os.Exit(1)
	}

	targetKinds, err := targetkind.Load(targetKindsConfig)
	if err != nil {
		setupLog.Error(err, "invalid --"+targetkind.ConfigFlag)
		os.Exit(1)
	}
	if workloadSource == engine.WorkloadSourceMetrics {
		// The resources are in the Kubernetes API, which this mode doesn't use.
		targetKinds = nil
	}

	controllerNamespace := secretref.ResolveControllerNamespace()
	if controllerNamespace == "" {
		setupLog.Info("Controller namespace is unknown; credential Secrets cannot be read. Set " + secretref.PodNamespaceEnv)
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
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
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.4/pkg/metrics/server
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
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.4/pkg/metrics/filters#WithAuthenticationAndAuthorization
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

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Client:                 managerClientOptions(),
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       agentlink.ControllerLease,
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err := (&controller.TailoringReconciler{
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		APIReader:           mgr.GetAPIReader(),
		AnalysisInterval:    analysisInterval,
		WorkloadSource:      workloadSource,
		TargetKinds:         targetKinds,
		ControllerNamespace: controllerNamespace,
		EnableGitWriteBack:  enableGitWriteBack,
		OOMPatching:         enableOOMPatching,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Tailoring")
		os.Exit(1)
	}
	if err := (&controller.AtelierReconciler{
		Client:              mgr.GetClient(),
		APIReader:           mgr.GetAPIReader(),
		TargetKinds:         targetKinds,
		Scheme:              mgr.GetScheme(),
		ControllerNamespace: controllerNamespace,
		EnableGitWriteBack:  enableGitWriteBack,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Atelier")
		os.Exit(1)
	}

	if err := setupPullRequestTracking(mgr, tracksPullRequests(trackPullRequests, enableGitWriteBack),
		prCheckInterval, controllerNamespace); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "PullRequest")
		os.Exit(1)
	}

	if err := setupOOMPatching(mgr, enableOOMPatching); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "OOM")
		os.Exit(1)
	}

	// Create strategy registry and register default strategies
	strategyRegistry := strategy.NewStrategyRegistry()
	strategyRegistry.Register(strategy.NewPercentileStrategy())
	strategyRegistry.Register(strategy.NewDSPStrategy(strategy.DefaultDSPSampleInterval))
	strategyRegistry.Register(strategy.NewARIMAStrategy(strategy.DefaultARIMASampleInterval))

	if err := (&controller.FitProfileReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		StrategyRegistry: strategyRegistry,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "FitProfile")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// validateWorkloadSource parses --workload-source. OOM patching edits live
// workloads through the Kubernetes API, which metrics-only mode does not use.
func validateWorkloadSource(value string, enableOOMPatching bool) (engine.WorkloadSource, error) {
	source, err := engine.ParseWorkloadSource(value)
	if err != nil {
		return "", err
	}
	if source == engine.WorkloadSourceMetrics && enableOOMPatching {
		return "", fmt.Errorf("--enable-oom-patching cannot be used with --workload-source=%s", source)
	}
	return source, nil
}

// tracksPullRequests resolves --track-pull-requests: unset (nil) follows
// --enable-git-writeback, so a controller that does not write to Git does not
// read Git credentials either.
func tracksPullRequests(track *bool, enableGitWriteBack bool) bool {
	if track != nil {
		return *track
	}
	return enableGitWriteBack
}

// setupPullRequestTracking registers the pull request controller only when
// enabled; otherwise nothing polls the Git provider.
func setupPullRequestTracking(
	mgr ctrl.Manager, enabled bool, interval time.Duration, controllerNamespace string,
) error {
	if !enabled {
		setupLog.Info("Pull request tracking disabled; merged and closed pull requests are not noticed")
		return nil
	}
	return (&controller.PullRequestReconciler{
		Client:              mgr.GetClient(),
		APIReader:           mgr.GetAPIReader(),
		ControllerNamespace: controllerNamespace,
		CheckInterval:       interval,
	}).SetupWithManager(mgr)
}

// setupOOMPatching registers the OOM controller only when enabled, so with
// OOM patching off there is no Pod watch and no workload writes at all.
func setupOOMPatching(mgr ctrl.Manager, enabled bool) error {
	if !enabled {
		setupLog.Info("OOM patching disabled (--enable-oom-patching=false); not watching pods")
		return nil
	}
	setupLog.Info("OOM patching enabled; only workloads with a non-paused Tailoring are patched")
	return (&controller.OOMController{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		Interceptor: oom.NewInterceptor(mgr.GetClient(), oom.InterceptorConfig{
			MemoryIncreasePercent: oom.DefaultMemoryIncrease,
			Enabled:               true,
		}),
	}).SetupWithManager(mgr)
}

// managerClientOptions configures the manager's client. Secrets are read
// directly from the API server: a cached Get would start a cluster-wide
// Secret informer that needs list/watch on all Secrets.
func managerClientOptions() client.Options {
	return client.Options{
		Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}},
	}
}
