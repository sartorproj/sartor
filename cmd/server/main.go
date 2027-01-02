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
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/alertfix"
	"github.com/sartorproj/sartor/internal/alertlogs"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/forwarding"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/messages"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/seal"
	"github.com/sartorproj/sartor/internal/secretref"
	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/webhook"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(autoscalingv1alpha1.AddToScheme(scheme))
}

// runCommand runs the command that args begin with, and returns the exit code of the process. ok is
// false when they are the flags of the server.
func runCommand(args []string) (code int, ok bool) {
	if len(args) == 0 {
		return 0, false
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	url := os.Getenv(database.URLVariable)
	switch name, args := args[0], args[1:]; name {
	case keysCommand:
		return runKeys(ctx, args, url, newKubeClient, os.Stdout, os.Stderr), true
	case secretsCommand:
		return runSecrets(ctx, args, newKubeClient, os.Stderr), true
	case clustersCommand:
		return runClusters(ctx, args, url, newKubeClient, os.Stdout, os.Stderr), true
	case signInCommand:
		return runSignIn(ctx, args, os.Stderr), true
	case sessionsCommand:
		return runSessions(ctx, args, url, os.Stderr), true
	case agentCACommand:
		return runAgentCA(ctx, args, newKubeClient, os.Stdout, os.Stderr), true
	}
	return 0, false
}

func main() {
	if code, ok := runCommand(os.Args[1:]); ok {
		os.Exit(code)
	}
	var addr string
	var enableCORS bool
	var corsAllowedOrigins string
	var workloadSourceFlag string
	var targetKindsConfig string
	var discover discoverFlags
	var access accessFlags
	var agentSettings agentFlags

	flag.StringVar(&addr, "addr", ":8080", "The address the server binds to.")
	access.bind(flag.CommandLine)
	agentSettings.bind(flag.CommandLine)
	flag.BoolVar(&enableCORS, "enable-cors", false,
		"Deprecated: CORS is enabled by setting --cors-allowed-origins.")
	flag.StringVar(&corsAllowedOrigins, "cors-allowed-origins", "",
		"Comma-separated origins allowed to call the API cross-origin (e.g. https://sartor.example.com). "+
			"Empty (default) disables CORS; serve the UI same-origin instead. Use \"*\" to allow any origin.")
	flag.StringVar(&workloadSourceFlag, "workload-source", string(engine.WorkloadSourceKubernetes),
		"The controller's --workload-source (kubernetes or metrics). apply_recommendations writes back with "+
			"the same rules as the controller; only used with --mcp-allow-writes.")
	flag.StringVar(&targetKindsConfig, targetkind.ConfigFlag, "", targetkind.ConfigFlagUsage)
	var clusterName string
	flag.StringVar(&clusterName, "cluster-name", "local",
		"The name of the cluster the server runs in, for the API v2. A Tailoring whose spec.target.cluster has this name "+
			"is about a workload in this cluster, as one without a cluster.")
	var publicURL string
	flag.StringVar(&publicURL, "public-url", "",
		"The address of the UI, such as https://sartor.example.com, for links in messages about alerts. "+
			"Without it, that in the settings of the sign-in counts, or they have none.")
	discover.bind(flag.CommandLine)
	var webhooks webhookFlags
	webhooks.bind(flag.CommandLine)
	var auditing auditFlags
	auditing.bind(flag.CommandLine)
	var signingIn signInFlags
	signingIn.bind(flag.CommandLine)

	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	targetKinds, err := targetkind.Load(targetKindsConfig)
	if err != nil {
		setupLog.Error(err, "invalid --"+targetkind.ConfigFlag)
		os.Exit(1)
	}

	// Create Kubernetes client
	cfg, err := ctrl.GetConfig()
	if err != nil {
		setupLog.Error(err, "unable to get kubeconfig")
		os.Exit(1)
	}

	k8sClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		setupLog.Error(err, "unable to create Kubernetes client")
		os.Exit(1)
	}

	background, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()

	workloadSource, err := engine.ParseWorkloadSource(workloadSourceFlag)
	if err != nil {
		setupLog.Error(err, "invalid --workload-source")
		os.Exit(1)
	}
	controllerNamespace := secretref.ResolveControllerNamespace()

	origins := parseOrigins(corsAllowedOrigins, enableCORS)
	discovery, err := discover.options()
	if err != nil {
		setupLog.Error(err, "invalid discovery flags")
		os.Exit(1)
	}
	if publicURL, err = namesOf(clusterName, publicURL); err != nil {
		setupLog.Error(err, "invalid settings of the server")
		os.Exit(1)
	}
	webhookNetworks, webhookSealer, err := webhooks.options(os.Getenv(webhook.KeyVariable))
	if err != nil {
		setupLog.Error(err, "invalid webhook settings")
		os.Exit(1)
	}
	if err := auditing.check(); err != nil {
		setupLog.Error(err, "invalid audit log settings")
		os.Exit(1)
	}
	var db *database.DB
	var auditLog *audit.Log
	var webhookStore *webhook.Store
	databaseDone := make(chan struct{})
	if url := os.Getenv(database.URLVariable); url != "" {
		if db, err = database.Open(url); err != nil {
			setupLog.Error(err, "unable to use the database")
			os.Exit(1)
		}
		defer db.Close()
		auditLog = audit.NewLog(db, clusterName, setupLog)
		webhookStore = webhook.NewStore(db, webhookSealer, webhookNetworks)
	}
	people, err := signingIn.start(db, auditLog, ctrl.Log)
	if err != nil {
		setupLog.Error(err, "unable to let people sign in")
		os.Exit(1)
	}
	if publicURL == "" && people.Configured() {
		publicURL = people.PublicURL()
	}
	integrations := wireIntegrations(webhookNetworks, db, setupLog)
	received := receivedAlerts(db, integrations.Set, targetKinds)
	agentServer, err := agentSettings.start(db, ctrl.Log)
	if err != nil {
		setupLog.Error(err, "unable to accept agents")
		os.Exit(1)
	}
	alertLogs := newAlertLogs(db, webhookSealer, agentServer, integrations.Set, ctrl.Log)
	apiHandler := api.NewHandler(k8sClient)
	apiHandler.SetControllerNamespace(controllerNamespace)
	apiHandler.SetTargetKinds(targetKinds)
	apiHandler.SetAudit(auditLog)
	apiHandler.SetAlerts(db, received, clusterName)
	ownStore := store.Kubernetes{Client: k8sClient}
	analyses := agentSettings.newFleet(agentServer, fleet.Options{
		DB: db, Kubernetes: k8sClient, Namespace: controllerNamespace, Own: ownStore,
		Cluster: clusterName, TargetKinds: targetKinds, Log: ctrl.Log.WithName("analysis"),
		Discovery: discovery, Scan: apiHandler.Service().ScanWith,
		NodePrices: apiHandler.Service().NodePrices, People: people,
	})
	apiHandler.SetFleet(analyses)
	if db != nil {
		recorder := history.NewRecorder(tailoringsOf(ownStore, analyses), clusterName, setupLog)
		sender := webhook.NewSender(webhookStore, version, setupLog)
		go func() {
			defer close(databaseDone)
			settings := func() map[string]any { return withSignIn(setOptions(flag.CommandLine), people) }
			atStart := func(ctx context.Context) error { return auditing.start(ctx, db, auditLog, settings()) }
			go watchSignIn(background, people, db, settings)
			kinds := append(auditing.jobs(os.Stdout),
				recorder.Job(), sender.Job(), received.Job(), received.PlaceJob(),
				signin.Prune(), clusterchanges.Job(), alertlogs.Cleanup())
			kinds = append(kinds, messages.NewSender(messages.NewStore(db, integrations.Set), setupLog).Jobs()...)
			watcher := troubleshoot.New(troubleshoot.Sources{
				Service: apiHandler.Service(), Fleet: analyses, Cluster: clusterName,
			}.Options(troubleshoot.Options{
				DB: db, Integrations: integrations.Set, Alerts: received, PublicURL: publicURL, TargetKinds: targetKinds,
				Log: setupLog.WithName("alerts"),
			}))
			kinds = append(kinds, newForwarding(db, integrations.Set, watcher, alertLogs, setupLog).Jobs()...)
			fixer := newFixer(db, analyses, watcher, auditLog, apiHandler, setupLog)
			err := useDatabase(background, db, auditLog, agentServer, analyses, alertLogs, watcher, fixer,
				setupLog, atStart, kinds...)
			if err != nil {
				setupLog.Error(err, "unable to use the database")
				os.Exit(1)
			}
		}()
	} else {
		close(databaseDone)
	}
	go integrations.Run(background)
	go received.Run(background)
	handler := &swapHandler{}
	options := handlerOptions{
		corsOrigins: origins, enableMCP: access.enableMCP, clusterName: clusterName, trustedProxies: auditing.trustedProxies,
		integrations: integrations, alerts: received,
	}
	if db != nil {
		options.useDatabase(db, auditLog, webhookStore)
		options.alertLogs = alertLogs
	}
	options.signIn = people
	if agentServer != nil {
		options.agents, options.agentAccess, options.fleet = agentServer.store, agentServer.access, analyses
	}
	if access.mcpAllowWrites {
		options.mcpWrites = &service.ApplyOptions{
			ControllerNamespace: controllerNamespace, WorkloadSource: workloadSource, TargetKinds: targetKinds, Audit: auditLog,
		}
	}
	keySecret := apiKeySecret{reader: k8sClient, namespace: access.apiKeySecretNamespace, name: access.apiKeySecretName}
	err = handler.start(background, keySecret, defaultAPIKeyTiming, apiHandler, options, access.mcpAuth, setupLog)
	if err != nil {
		setupLog.Error(err, "not starting, because the API could be served without the authentication it needs")
		os.Exit(1)
	}
	if discovery != nil {
		setupLog.Info("discovery enabled", "interval", discovery.Interval, "namespaces", discovery.Namespaces)
		apiHandler.StartDiscovery(background, *discovery)
	}

	var root http.Handler = handler
	if agentServer != nil {
		root = agentServer.wrap(handler)
	}

	// Create server
	server := &http.Server{
		Addr:         addr,
		Handler:      root,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Start server in goroutine
	go func() {
		setupLog.Info("starting server", "addr", addr, "corsAllowedOrigins", origins)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			setupLog.Error(err, "server failed")
			os.Exit(1)
		}
	}()

	// Wait for interrupt signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	setupLog.Info("shutting down server")
	stopBackground()

	if err := shutdown(server, agentServer, databaseDone); err != nil {
		setupLog.Error(err, "server forced to shutdown")
		os.Exit(1)
	}

	setupLog.Info("server stopped")
}

// receivedAlerts returns nil without a database.
func receivedAlerts(db *database.DB, integrations *integration.Set, kinds *targetkind.Registry) *alerts.Alerts {
	if db == nil {
		return nil
	}
	return alerts.New(alerts.Options{DB: db, Integrations: integrations, TargetKinds: kinds, Log: setupLog})
}

func parseOrigins(allowed string, enable bool) []string {
	origins := api.ParseOrigins(allowed)
	if enable && len(origins) == 0 {
		setupLog.Info("--enable-cors has no effect without --cors-allowed-origins; CORS stays disabled")
	}
	return origins
}

// tailoringsOf returns what lists the Tailorings that a controller analyzes. analyses,
// which keeps the history of the others itself, can be nil.
func tailoringsOf(own store.Store, analyses *fleet.Fleet) history.Lister {
	if analyses != nil {
		return analyses.Unrecorded
	}
	return func(ctx context.Context) ([]autoscalingv1alpha1.Tailoring, error) {
		return own.Tailorings(ctx, store.Filter{})
	}
}

// shutdown ends the open requests, and waits for databaseDone. agents can be nil.
func shutdown(server *http.Server, agents *agentServer, databaseDone <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if agents != nil {
		stopping, cancel := context.WithTimeout(ctx, 10*time.Second)
		agents.stop(stopping)
		cancel()
	}
	if err := server.Shutdown(ctx); err != nil {
		return err
	}

	// Another server can go on at once with a job that this one gives back.
	select {
	case <-databaseDone:
	case <-ctx.Done():
	}
	return nil
}

// mcpPath is the path of the MCP server.
const mcpPath = "/mcp"

type handlerOptions struct {
	apiKeys map[string]bool
	// clusterName is the name of the cluster the server runs in.
	clusterName string
	// database is nil without one, as are databaseKeys, the API keys in it.
	database     *database.DB
	databaseKeys *apikey.Store
	// audit, webhooks and alertLogs are nil without a database too.
	audit     *audit.Log
	webhooks  *webhook.Store
	alertLogs *alertlogs.Store
	// integrations is nil in tests without any.
	integrations *checks.Checks
	// alerts is nil without a database.
	alerts *alerts.Alerts
	// agents are the clusters with an agent, or nil if none can connect. What
	// they sent is not for everybody, so an API key is always needed then.
	agents      *clusters.Store
	agentAccess apiv2.AgentAccess
	// signIn is nil unless people can sign in.
	signIn *signin.Service
	// fleet is nil unless the clusters with an agent are analyzed here.
	fleet       *fleet.Fleet
	corsOrigins []string
	// trustedProxies are in front of the server.
	trustedProxies int
	enableMCP      bool
	// mcpWrites adds apply_recommendations, if mcpWritesAllowed.
	mcpWrites *service.ApplyOptions
}

func (o *handlerOptions) useDatabase(db *database.DB, log *audit.Log, webhooks *webhook.Store) {
	o.database, o.databaseKeys, o.audit, o.webhooks = db, apikey.NewStore(db), log, webhooks
}

// logMCP says at startup who can use the MCP server. mcpAuth is the deprecated
// --mcp-auth: asking for an endpoint without authentication is refused, but not
// silently.
func logMCP(enableMCP, mcpAuth bool, apiKeys int, log logr.Logger) {
	if !enableMCP {
		log.Info("MCP server disabled")
		return
	}
	log.Info("MCP server enabled", "path", mcpPath, "auth", apiKeys > 0)
	switch {
	case apiKeys == 0:
		log.Info("Warning: " + mcpPath + " is served without authentication because no API keys are loaded")
	case !mcpAuth:
		log.Info("Warning: --mcp-auth=false is ignored: " + mcpPath +
			" requires an API key because API keys are loaded. The flag is deprecated, remove it.")
	}
}

// mcpWritesAllowed tells whether apply_recommendations may be registered:
// only with --mcp-allow-writes and an API key, so that an unauthenticated
// endpoint can never write. Otherwise a requested write tool is refused with an
// error log.
func mcpWritesAllowed(enableMCP, allowWrites, hasKeys bool, log logr.Logger) bool {
	switch {
	case !allowWrites:
		return false
	case !enableMCP:
		log.Info("--mcp-allow-writes has no effect with --enable-mcp=false")
		return false
	case !hasKeys:
		log.Error(errors.New("--mcp-allow-writes requires at least one API key"),
			"apply_recommendations is not registered: no API keys are loaded, so "+mcpPath+" is not authenticated")
		return false
	}
	return true
}

// newHandler returns the server's routes, including mcpPath, wrapped in the CORS
// and authentication middleware. apply_recommendations is only served to those
// who sent an API key with the role for it, whatever opts.mcpWrites says.
func newHandler(apiHandler *api.Handler, opts handlerOptions) http.Handler {
	mux := http.NewServeMux()

	// Health endpoints
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "ok")
	})

	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if opts.database != nil && !opts.database.Ready() {
			http.Error(w, "waiting for the database", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "ok")
	})

	v2 := apiv2.New(apiv2.Options{
		Service: apiHandler.Service(), Cluster: opts.clusterName, Database: opts.database, Version: version,
		Agents: opts.agents, AgentAccess: opts.agentAccess, Fleet: opts.fleet, Audit: opts.audit, Webhooks: opts.webhooks,
		Integrations: opts.integrations, Alerts: opts.alerts, AlertLogs: opts.alertLogs,
		SecretKeys: len(opts.apiKeys) > 0, SignIn: opts.signIn,
	})
	mux.Handle(auth.PathV2, v2)
	mux.Handle(auth.PathV2+"/", v2)

	if opts.enableMCP {
		mux.Handle(mcpPath, apiHandler.MCPHandler(version, opts.mcpWrites))
	}
	keys := auth.Keys{Secret: opts.apiKeys, Database: opts.databaseKeys, Required: opts.agents != nil,
		SignIn: opts.signIn, Origins: opts.corsOrigins}
	if opts.audit != nil {
		keys.Refused = opts.audit.Refused
	}
	if opts.fleet != nil {
		keys.ByCluster = mcpPath
	}
	protected := api.WrapHandler(mux, keys, opts.corsOrigins)
	return api.RequestMiddleware(opts.trustedProxies, besideKeys(opts.signIn, protected))
}

// besideKeys answers what needs none of the credentials that all other paths take: SCIM, whose tokens
// only work there, and where clients of MCP can sign in.
func besideKeys(signIn *signin.Service, next http.Handler) http.Handler {
	if signIn == nil {
		return next
	}
	scim := signIn.SCIM()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case signIn.UsesSCIM() && strings.HasPrefix(r.URL.Path, signin.PathSCIM):
			if path.Clean(r.URL.Path) != strings.TrimSuffix(r.URL.Path, "/") {
				http.NotFound(w, r)
				return
			}
			scim.ServeHTTP(w, r)
		case signIn.Resource(w, r):
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// namesOf checks the name of the cluster and the address of the UI, and returns the address.
func namesOf(cluster, publicURL string) (string, error) {
	if cluster == "" {
		return "", errors.New("--cluster-name is empty")
	}
	address, err := troubleshoot.ParsePublicURL(publicURL)
	if err != nil {
		return "", fmt.Errorf("--public-url: %w", err)
	}
	return address, nil
}

// newAlertLogs returns what reads the logs of alerts. db and agents can be nil.
func newAlertLogs(
	db *database.DB, sealer *seal.Sealer, agents *agentServer, integrations *integration.Set, log logr.Logger,
) *alertlogs.Store {
	if db == nil {
		return nil
	}
	o := alertlogs.Options{DB: db, Sealer: sealer, Integrations: integrations, Log: log.WithName("alert-logs")}
	if agents != nil {
		o.Agents = agents.hub
	}
	return alertlogs.New(o)
}

// newForwarding returns what sends alerts on to other services. logs can be nil.
func newForwarding(
	db *database.DB, integrations *integration.Set, watcher *troubleshoot.Troubleshooter,
	logs *alertlogs.Store, log logr.Logger,
) *forwarding.Queue {
	o := forwarding.Options{DB: db, Integrations: integrations, Summary: watcher.Summary, Log: log.WithName("forwarding")}
	if logs != nil {
		o.Logs = logs.Excerpt
	}
	return forwarding.New(o)
}

// newFixer returns nil when this server analyzes nothing.
func newFixer(
	db *database.DB, analyses *fleet.Fleet, watcher *troubleshoot.Troubleshooter, auditLog *audit.Log,
	handler *api.Handler, log logr.Logger,
) *alertfix.Fixer {
	if analyses == nil {
		return nil
	}
	return alertfix.New(alertfix.Options{
		DB: db, Fleet: analyses, Evidence: watcher.Evidence, Audit: auditLog, Log: log.WithName("fixes"),
		Prices: func(ctx context.Context) (prices pricing.Prices) {
			handler.Service().AddDefaultPrices(ctx, &prices)
			return prices
		},
	})
}

// useDatabase waits until the database is ready, and then does the jobs until ctx
// ends. None of them waits for another one. atStart goes first, and agents can connect after it.
func useDatabase(
	ctx context.Context, db *database.DB, auditLog *audit.Log, agents *agentServer, analyses *fleet.Fleet,
	logs *alertlogs.Store, watcher *troubleshoot.Troubleshooter, fixer *alertfix.Fixer, log logr.Logger,
	atStart func(context.Context) error, kinds ...jobs.Kind,
) error {
	if err := db.Prepare(ctx, log); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if err := atStart(ctx); err != nil && ctx.Err() == nil {
		log.Error(err, "Could not save the settings of the audit log")
	}
	if agents != nil {
		agents.run(ctx)
	}
	var running sync.WaitGroup
	if analyses != nil {
		running.Go(func() { analyses.Run(ctx) })
	}
	if logs != nil {
		running.Go(func() { logs.Run(ctx) })
	}
	running.Go(func() { auditLog.Run(ctx) })
	if watcher != nil {
		running.Go(func() { watcher.Run(ctx) })
		running.Go(func() { jobs.NewRunner(db, log).RunPool(ctx, watcher.Pool()) })
	}
	if fixer != nil {
		running.Go(func() { fixer.Run(ctx) })
		running.Go(func() { jobs.NewRunner(db, log).RunPool(ctx, fixer.Pool()) })
	}
	for _, kind := range kinds {
		running.Go(func() { jobs.NewRunner(db, log).Run(ctx, kind) })
	}
	running.Wait()
	return nil
}
