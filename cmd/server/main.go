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
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/secretref"
	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/targetkind"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(autoscalingv1alpha1.AddToScheme(scheme))
}

func main() {
	if len(os.Args) > 1 {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		switch os.Args[1] {
		case keysCommand:
			os.Exit(runKeys(ctx, os.Args[2:], os.Getenv(database.URLVariable), os.Stdout, os.Stderr))
		case clustersCommand:
			os.Exit(runClusters(ctx, os.Args[2:], os.Getenv(database.URLVariable), newKubeClient, os.Stdout, os.Stderr))
		case agentCACommand:
			os.Exit(runAgentCA(ctx, os.Args[2:], newKubeClient, os.Stdout, os.Stderr))
		}
		stop()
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
	discover.bind(flag.CommandLine)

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

	origins := api.ParseOrigins(corsAllowedOrigins)
	if enableCORS && len(origins) == 0 {
		setupLog.Info("--enable-cors has no effect without --cors-allowed-origins; CORS stays disabled")
	}
	discovery, err := discover.options()
	if err != nil {
		setupLog.Error(err, "invalid discovery flags")
		os.Exit(1)
	}
	if clusterName == "" {
		setupLog.Error(errors.New("it is empty"), "invalid --cluster-name")
		os.Exit(1)
	}
	var db *database.DB
	databaseDone := make(chan struct{})
	if url := os.Getenv(database.URLVariable); url != "" {
		if db, err = database.Open(url); err != nil {
			setupLog.Error(err, "unable to use the database")
			os.Exit(1)
		}
		defer db.Close()
	}
	agentServer, err := agentSettings.start(db, ctrl.Log)
	if err != nil {
		setupLog.Error(err, "unable to accept agents")
		os.Exit(1)
	}
	analyses := agentSettings.newFleet(agentServer, fleet.Options{
		DB: db, Kubernetes: k8sClient, Namespace: controllerNamespace, Settings: store.Kubernetes{Client: k8sClient},
		Cluster: clusterName, TargetKinds: targetKinds, Log: ctrl.Log.WithName("analysis"),
	})
	if db != nil {
		go func() {
			defer close(databaseDone)
			if err := useDatabase(background, db, k8sClient, clusterName, agentServer, analyses, setupLog); err != nil {
				setupLog.Error(err, "unable to use the database")
				os.Exit(1)
			}
		}()
	} else {
		close(databaseDone)
	}
	apiHandler := api.NewHandler(k8sClient)
	apiHandler.SetControllerNamespace(controllerNamespace)
	apiHandler.SetTargetKinds(targetKinds)
	handler := &swapHandler{}
	options := handlerOptions{corsOrigins: origins, enableMCP: access.enableMCP, clusterName: clusterName}
	if db != nil {
		options.useDatabase(db)
	}
	if agentServer != nil {
		options.agents = agentServer.store
	}
	if access.mcpAllowWrites {
		options.mcpWrites = &service.ApplyOptions{
			ControllerNamespace: controllerNamespace, WorkloadSource: workloadSource, TargetKinds: targetKinds,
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

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if agentServer != nil {
		stopping, cancel := context.WithTimeout(ctx, 10*time.Second)
		agentServer.stop(stopping)
		cancel()
	}
	if err := server.Shutdown(ctx); err != nil {
		setupLog.Error(err, "server forced to shutdown")
		os.Exit(1)
	}

	// Another server can go on at once with a job that this one gives back.
	select {
	case <-databaseDone:
	case <-ctx.Done():
	}

	setupLog.Info("server stopped")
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
	// agents are the clusters with an agent, or nil if none can connect. What
	// they sent is not for everybody, so an API key is always needed then.
	agents      *clusters.Store
	corsOrigins []string
	enableMCP   bool
	// mcpWrites adds apply_recommendations, if mcpWritesAllowed.
	mcpWrites *service.ApplyOptions
}

func (o *handlerOptions) useDatabase(db *database.DB) {
	o.database, o.databaseKeys = db, apikey.NewStore(db)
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

	// Register API routes
	apiHandler.RegisterRoutes(mux)
	v2 := apiv2.New(apiv2.Options{
		Service: apiHandler.Service(), Cluster: opts.clusterName, Database: opts.database,
		Agents: opts.agents, Version: version,
	})
	mux.Handle(auth.PathV2, v2)
	mux.Handle(auth.PathV2+"/", v2)

	if opts.enableMCP {
		mux.Handle(mcpPath, apiHandler.MCPHandler(version, opts.mcpWrites))
	}
	keys := auth.Keys{Secret: opts.apiKeys, Database: opts.databaseKeys, Required: opts.agents != nil}
	return api.WrapHandler(mux, keys, opts.corsOrigins)
}

// useDatabase waits until the database is ready, and then keeps the history in
// it until ctx ends. Agents can connect from then on.
func useDatabase(
	ctx context.Context, db *database.DB, c client.Client, clusterName string, agents *agentServer, analyses *fleet.Fleet,
	log logr.Logger,
) error {
	if err := db.Prepare(ctx, log); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if agents != nil {
		agents.run(ctx)
	}
	var running sync.WaitGroup
	defer running.Wait()
	if analyses != nil {
		running.Go(func() { analyses.Run(ctx) })
	}
	recorder := history.NewRecorder(store.Kubernetes{Client: c}, clusterName, log)
	jobs.NewRunner(db, log).Run(ctx, recorder.Job())
	return nil
}
