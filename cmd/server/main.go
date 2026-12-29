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
	"maps"
	"net/http"
	"os"
	"os/signal"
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
	"github.com/sartorproj/sartor/internal/controller"
	"github.com/sartorproj/sartor/internal/server/api"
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
	var addr string
	var apiKeySecretName string
	var apiKeySecretNamespace string
	var enableCORS bool
	var corsAllowedOrigins string
	var enableMCP bool
	var mcpAuth bool
	var mcpAllowWrites bool
	var workloadSourceFlag string
	var discover discoverFlags

	flag.StringVar(&addr, "addr", ":8080", "The address the server binds to.")
	flag.StringVar(&apiKeySecretName, "api-key-secret-name", defaultAPIKeySecretName,
		"Name of the Secret containing API keys. Every request needs one of them, unless the Secret is empty or, with the "+
			"default name, missing. Set it to \"\" to serve without authentication.")
	flag.StringVar(&apiKeySecretNamespace, "api-key-secret-namespace", "sartor-system", "Namespace of the API key Secret.")
	flag.BoolVar(&enableCORS, "enable-cors", false,
		"Deprecated: CORS is enabled by setting --cors-allowed-origins.")
	flag.StringVar(&corsAllowedOrigins, "cors-allowed-origins", "",
		"Comma-separated origins allowed to call the API cross-origin (e.g. https://sartor.example.com). "+
			"Empty (default) disables CORS; serve the UI same-origin instead. Use \"*\" to allow any origin.")
	flag.BoolVar(&enableMCP, "enable-mcp", true, "Serve the read-only MCP server on "+mcpPath+". "+
		"It requires the API keys of the REST API when any are loaded.")
	flag.BoolVar(&mcpAuth, "mcp-auth", true,
		"Deprecated: has no effect. "+mcpPath+" always requires an API key when API keys are loaded.")
	flag.BoolVar(&mcpAllowWrites, "mcp-allow-writes", false,
		"Add the apply_recommendations MCP tool, which writes recommendations to Git. "+
			"Only takes effect with at least one API key loaded.")
	flag.StringVar(&workloadSourceFlag, "workload-source", string(controller.WorkloadSourceKubernetes),
		"The controller's --workload-source (kubernetes or metrics). apply_recommendations writes back with "+
			"the same rules as the controller; only used with --mcp-allow-writes.")
	discover.bind(flag.CommandLine)

	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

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
	keySecret := apiKeySecret{reader: k8sClient, namespace: apiKeySecretNamespace, name: apiKeySecretName}
	apiKeys, err := keySecret.loadAtStart(background, apiKeyStartTimeout, apiKeyRetryPeriod, setupLog)
	if err != nil {
		setupLog.Error(err, "not starting, because the API could be served without the authentication it needs")
		os.Exit(1)
	}

	workloadSource, err := controller.ParseWorkloadSource(workloadSourceFlag)
	if err != nil {
		setupLog.Error(err, "invalid --workload-source")
		os.Exit(1)
	}
	controllerNamespace := controller.ResolveControllerNamespace()

	origins := api.ParseOrigins(corsAllowedOrigins)
	if enableCORS && len(origins) == 0 {
		setupLog.Info("--enable-cors has no effect without --cors-allowed-origins; CORS stays disabled")
	}
	discovery, err := discover.options()
	if err != nil {
		setupLog.Error(err, "invalid discovery flags")
		os.Exit(1)
	}
	apiHandler := api.NewHandler(k8sClient)
	apiHandler.SetControllerNamespace(controllerNamespace)
	if discovery != nil {
		setupLog.Info("discovery enabled", "interval", discovery.Interval, "namespaces", discovery.Namespaces)
		apiHandler.StartDiscovery(background, *discovery)
	}
	handler := &swapHandler{}
	useAPIKeys := func(keys map[string]bool) {
		switch {
		case len(keys) == 0:
			setupLog.Info("Warning: No API keys loaded. API will be unauthenticated!")
		case !maps.Equal(keys, rejectAll):
			setupLog.Info("Loaded API keys", "count", len(keys))
		}
		logMCP(enableMCP, mcpAuth, len(keys), setupLog)
		opts := handlerOptions{apiKeys: keys, corsOrigins: origins, enableMCP: enableMCP}
		if mcpWritesAllowed(enableMCP, mcpAllowWrites, len(keys), setupLog) {
			opts.mcpWrites = &api.MCPWriteOptions{
				ControllerNamespace: controllerNamespace,
				WorkloadSource:      workloadSource,
			}
			setupLog.Info("MCP writes enabled: apply_recommendations is registered",
				"credentialsNamespace", controllerNamespace, "workloadSource", workloadSource)
		}
		handler.set(newHandler(apiHandler, opts))
	}
	useAPIKeys(apiKeys)
	go keySecret.watch(background, apiKeys, apiKeyReloadPeriod, setupLog, useAPIKeys)

	// Create server
	server := &http.Server{
		Addr:         addr,
		Handler:      handler,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Start server in goroutine
	go func() {
		setupLog.Info("starting server", "addr", addr, "corsAllowedOrigins", origins, "auth", len(apiKeys) > 0)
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

	if err := server.Shutdown(ctx); err != nil {
		setupLog.Error(err, "server forced to shutdown")
		os.Exit(1)
	}

	setupLog.Info("server stopped")
}

// mcpPath is the path of the MCP server.
const mcpPath = "/mcp"

type handlerOptions struct {
	apiKeys     map[string]bool
	corsOrigins []string
	enableMCP   bool
	// mcpWrites adds apply_recommendations; set only when mcpWritesAllowed.
	mcpWrites *api.MCPWriteOptions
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
func mcpWritesAllowed(enableMCP, allowWrites bool, apiKeys int, log logr.Logger) bool {
	switch {
	case !allowWrites:
		return false
	case !enableMCP:
		log.Info("--mcp-allow-writes has no effect with --enable-mcp=false")
		return false
	case apiKeys == 0:
		log.Error(errors.New("--mcp-allow-writes requires at least one API key"),
			"apply_recommendations is not registered: no API keys are loaded, so "+mcpPath+" is not authenticated")
		return false
	}
	return true
}

// newHandler returns the server's routes, including mcpPath, wrapped in the CORS
// and authentication middleware. apply_recommendations is only served when that
// requires an API key, whatever opts.mcpWrites says.
func newHandler(apiHandler *api.Handler, opts handlerOptions) http.Handler {
	mux := http.NewServeMux()

	// Health endpoints
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "ok")
	})

	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "ok")
	})

	// Register API routes
	apiHandler.RegisterRoutes(mux)

	if opts.enableMCP {
		writes := opts.mcpWrites
		if len(opts.apiKeys) == 0 {
			writes = nil
		}
		mux.Handle(mcpPath, apiHandler.MCPHandler(version, writes))
	}
	return api.WrapHandler(mux, opts.apiKeys, opts.corsOrigins)
}
