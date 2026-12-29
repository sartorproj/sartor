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
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/controller"
	"github.com/sartorproj/sartor/internal/server/api"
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
	var addr string
	var apiKeySecretName string
	var apiKeySecretNamespace string
	var enableCORS bool
	var corsAllowedOrigins string
	var enableMCP bool
	var mcpAuth bool
	var mcpAllowWrites bool
	var workloadSourceFlag string
	var targetKindsConfig string
	var discover discoverFlags

	flag.StringVar(&addr, "addr", ":8080", "The address the server binds to.")
	flag.StringVar(&apiKeySecretName, "api-key-secret-name", "sartor-api-keys", "Name of the Secret containing API keys.")
	flag.StringVar(&apiKeySecretNamespace, "api-key-secret-namespace", "sartor-system", "Namespace of the API key Secret.")
	flag.BoolVar(&enableCORS, "enable-cors", false,
		"Deprecated: CORS is enabled by setting --cors-allowed-origins.")
	flag.StringVar(&corsAllowedOrigins, "cors-allowed-origins", "",
		"Comma-separated origins allowed to call the API cross-origin (e.g. https://sartor.example.com). "+
			"Empty (default) disables CORS; serve the UI same-origin instead. Use \"*\" to allow any origin.")
	flag.BoolVar(&enableMCP, "enable-mcp", true, "Serve the read-only MCP server on "+mcpPath+".")
	flag.BoolVar(&mcpAuth, "mcp-auth", false,
		"Require the API keys of the REST API on "+mcpPath+". When false, "+mcpPath+
			" is served without API-key checks even if API keys are loaded.")
	flag.BoolVar(&mcpAllowWrites, "mcp-allow-writes", false,
		"Add the apply_recommendations MCP tool, which writes recommendations to Git. "+
			"Only takes effect with --mcp-auth=true and at least one API key loaded.")
	flag.StringVar(&workloadSourceFlag, "workload-source", string(controller.WorkloadSourceKubernetes),
		"The controller's --workload-source (kubernetes or metrics). apply_recommendations writes back with "+
			"the same rules as the controller; only used with --mcp-allow-writes.")
	flag.StringVar(&targetKindsConfig, targetkind.ConfigFlag, "", targetkind.ConfigFlagUsage)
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

	// Load API keys from Secret
	apiKeys := loadAPIKeys(k8sClient, apiKeySecretNamespace, apiKeySecretName)
	if len(apiKeys) == 0 {
		setupLog.Info("Warning: No API keys loaded. API will be unauthenticated!")
	} else {
		setupLog.Info("Loaded API keys", "count", len(apiKeys))
	}

	switch {
	case !enableMCP:
		setupLog.Info("MCP server disabled")
	case mcpAuth:
		setupLog.Info("MCP server enabled", "path", mcpPath, "auth", true)
	default:
		setupLog.Info("MCP server enabled", "path", mcpPath, "auth", false)
		if len(apiKeys) > 0 {
			setupLog.Info("Warning: MCP authentication is disabled although API keys are configured; " +
				mcpPath + " is served without API-key checks. Set --mcp-auth=true to require them.")
		}
	}

	workloadSource, err := controller.ParseWorkloadSource(workloadSourceFlag)
	if err != nil {
		setupLog.Error(err, "invalid --workload-source")
		os.Exit(1)
	}
	controllerNamespace := controller.ResolveControllerNamespace()

	var mcpWrites *api.MCPWriteOptions
	if mcpWritesAllowed(enableMCP, mcpAllowWrites, mcpAuth, len(apiKeys), setupLog) {
		mcpWrites = &api.MCPWriteOptions{
			ControllerNamespace: controllerNamespace,
			TargetKinds:         targetKinds,
			WorkloadSource:      workloadSource,
		}
		setupLog.Info("MCP writes enabled: apply_recommendations is registered",
			"credentialsNamespace", mcpWrites.ControllerNamespace, "workloadSource", workloadSource)
	}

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
	apiHandler.SetTargetKinds(targetKinds)
	discoveryCtx, stopDiscovery := context.WithCancel(context.Background())
	defer stopDiscovery()
	if discovery != nil {
		setupLog.Info("discovery enabled", "interval", discovery.Interval, "namespaces", discovery.Namespaces)
		apiHandler.StartDiscovery(discoveryCtx, *discovery)
	}
	handler := newHandler(apiHandler, handlerOptions{
		apiKeys:     apiKeys,
		corsOrigins: origins,
		enableMCP:   enableMCP,
		mcpAuth:     mcpAuth,
		mcpWrites:   mcpWrites,
	})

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
	stopDiscovery()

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
	// mcpAuth puts mcpPath behind the API-key authentication of the REST API.
	mcpAuth bool
	// mcpWrites adds apply_recommendations; set only when mcpWritesAllowed.
	mcpWrites *api.MCPWriteOptions
}

// mcpWritesAllowed tells whether apply_recommendations may be registered:
// only with --mcp-allow-writes on an MCP endpoint that requires an API key,
// so that an unauthenticated endpoint can never write. Otherwise a requested
// write tool is refused with an error log.
func mcpWritesAllowed(enableMCP, allowWrites, mcpAuth bool, apiKeys int, log logr.Logger) bool {
	switch {
	case !allowWrites:
		return false
	case !enableMCP:
		log.Info("--mcp-allow-writes has no effect with --enable-mcp=false")
		return false
	case !mcpAuth:
		log.Error(errors.New("--mcp-allow-writes requires --mcp-auth=true"),
			"apply_recommendations is not registered: "+mcpPath+" is served without authentication")
		return false
	case apiKeys == 0:
		log.Error(errors.New("--mcp-allow-writes requires at least one API key"),
			"apply_recommendations is not registered: no API keys are loaded, so "+mcpPath+" is not authenticated")
		return false
	}
	return true
}

// newHandler returns the server's routes wrapped in the CORS and
// authentication middleware. Without mcpAuth, only the exact mcpPath skips
// authentication; every other path, including subpaths of mcpPath, keeps it.
// apply_recommendations is only served when mcpPath requires an API key,
// whatever opts.mcpWrites says.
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

	if !opts.enableMCP {
		return api.WrapHandler(mux, opts.apiKeys, opts.corsOrigins)
	}
	writes := opts.mcpWrites
	if !opts.mcpAuth || len(opts.apiKeys) == 0 {
		writes = nil
	}
	mcpHandler := apiHandler.MCPHandler(version, writes)
	if opts.mcpAuth {
		mux.Handle(mcpPath, mcpHandler)
		return api.WrapHandler(mux, opts.apiKeys, opts.corsOrigins)
	}
	protected := api.WrapHandler(mux, opts.apiKeys, opts.corsOrigins)
	public := api.WrapHandler(mcpHandler, nil, opts.corsOrigins)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == mcpPath {
			public.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

// loadAPIKeys loads API keys from a Kubernetes Secret.
func loadAPIKeys(c client.Client, namespace, name string) map[string]bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, secret); err != nil {
		setupLog.Info("Could not load API key secret", "error", err.Error())
		return nil
	}

	keys := make(map[string]bool)
	for keyName, value := range secret.Data {
		if strings.HasPrefix(keyName, "key-") || keyName == "api-key" {
			keys[string(value)] = true
		}
	}

	return keys
}
