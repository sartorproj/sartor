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

// The agent connects the cluster it runs in to a Sartor server.
package main

import (
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agent"
	"github.com/sartorproj/sartor/internal/agent/apply"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agent/drain"
	"github.com/sartorproj/sartor/internal/agent/forecast"
	"github.com/sartorproj/sartor/internal/agent/podlogs"
	"github.com/sartorproj/sartor/internal/agent/query"
	"github.com/sartorproj/sartor/internal/agent/record"
	"github.com/sartorproj/sartor/internal/controller"
	nodescollect "github.com/sartorproj/sartor/internal/nodes/collect"
	"github.com/sartorproj/sartor/internal/oom"
	"github.com/sartorproj/sartor/internal/pki"
	"github.com/sartorproj/sartor/internal/podvalues"
	"github.com/sartorproj/sartor/internal/secretref"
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

// flags are the settings of the agent.
type flags struct {
	servers, caHash, caHashFile                  string
	tokenFile, serverCAFile                      string
	identitySecret, targetKinds                  string
	prometheusURL, prometheusCredentials         string
	clickhouseConfig, clickhouseCreds            string
	prometheusInsecure, oomPatching              bool
	collectNodes, measurePodStarts, collectKargo bool
	drainNodes                                   bool
	forecastAddr, forecastURL                    string
	applyNamespaces                              string
	applyFloor, applyCeiling                     string
	applyMaxDecrease                             int
	recordChanges, recordConfig                  bool
	podLogs                                      bool
	podLogNamespaces                             string
	// logNamespaces are those of podLogNamespaces, once options has checked it.
	logNamespaces          []string
	metricsAddr, probeAddr string
	metricsSecure          bool
}

func (f *flags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.servers, "server", "",
		"The addresses of the server, separated by commas and in the order they are tried: "+
			"grpcs://host:port for a direct connection, wss://host for one through a proxy that ends TLS.")
	fs.StringVar(&f.caHash, "server-ca-hash", "", "The hash of the server's certificate authority (sha256:...), "+
		"as \"server agent-ca hash\" prints it. It is only used to register the cluster.")
	fs.StringVar(&f.caHashFile, "server-ca-hash-file", "/var/run/secrets/sartor-agent/ca-hash",
		"A file with that hash, which is read if --server-ca-hash is empty. It is only used to register the cluster "+
			"and can be missing at the start, like the bootstrap token.")
	fs.StringVar(&f.tokenFile, "token-file", "/var/run/secrets/sartor-agent/token",
		"The file with the bootstrap token. It is only used to register the cluster and may be missing afterwards.")
	fs.StringVar(&f.serverCAFile, "server-ca-file", "",
		"A PEM file with the authorities for the certificate of a wss:// address, instead of those of the system.")
	fs.StringVar(&f.identitySecret, "identity-secret", "sartor-agent-identity",
		"The Secret in the namespace of the agent where it keeps its certificate and key.")
	fs.StringVar(&f.targetKinds, targetkind.ConfigFlag, "", targetkind.ConfigFlagUsage)
	fs.StringVar(&f.prometheusURL, "prometheus-url", "",
		"The address of a Prometheus-compatible API that the server queries through the agent. "+
			"Empty if the server reaches it itself.")
	fs.StringVar(&f.prometheusCredentials, "prometheus-credentials-dir", "",
		"A directory with the files username and password, or token, for --prometheus-url. They never leave the cluster.")
	fs.BoolVar(&f.prometheusInsecure, "prometheus-insecure-skip-verify", false,
		"Don't verify the certificate of --prometheus-url.")
	fs.StringVar(&f.clickhouseConfig, "clickhouse-config", "",
		"A YAML file about a ClickHouse that the server queries through the agent, instead of --prometheus-url. "+
			"It has the fields of metricsSource.clickhouse in an Atelier without secretRef, and cluster, "+
			"the value of clusterAttribute. "+
			"The server can only run the queries that the agent has.")
	fs.StringVar(&f.clickhouseCreds, "clickhouse-credentials-dir", "",
		"A directory with the files username and password for --clickhouse-config. They never leave the cluster.")
	fs.BoolVar(&f.oomPatching, "enable-oom-patching", false,
		"If set, watch pods for OOMKilled containers and raise the memory limit of workloads "+
			"targeted by a non-paused Tailoring. The agent decides this itself, never the server. "+
			"Requires update/patch on deployments, statefulsets and daemonsets.")
	fs.BoolVar(&f.collectNodes, "collect-nodes", false,
		"If set, send the nodes, the pods with what decides where they can run, disruption budgets, volumes and "+
			"the settings of the node autoscaler every 10 minutes. Requires the permissions in nodes_role.yaml.")
	fs.BoolVar(&f.drainNodes, "drain-nodes", false,
		"If set, the server can ask the agent to empty a node whose pods fit on others: it cordons the node "+
			"and evicts its pods one after the other, and the node autoscaler removes it. The agent checks everything itself "+
			"before each step. Requires --collect-nodes and the permissions in drain_role.yaml.")
	fs.BoolVar(&f.measurePodStarts, "measure-pod-starts", false,
		"If set, watch pods and send how long new ones of workloads with a KEDA ScaledObject take to be ready, "+
			"for the forecast of their load. Requires the permissions in pod_starts_role.yaml.")
	fs.StringVar(&f.forecastAddr, "forecast-bind-address", "0",
		"The address where KEDA reads how many pods workloads need soon, such as :8082, or 0 to turn it off. "+
			"Requires the permissions and the Service in forecast.yaml.")
	fs.StringVar(&f.forecastURL, "forecast-address", "",
		"The address of that Service, which pull requests put into ScaledObjects. "+
			"The default is http://"+forecast.ServiceName+".<namespace of the agent>.svc:8082.")
	fs.StringVar(&f.applyNamespaces, "apply-namespaces", "",
		"The namespaces, separated by commas, in which the server may ask for other CPU and memory of pods without a change "+
			"in Git. Empty means nowhere. Requires a cluster that can change running pods, the permissions "+
			"in apply_role.yaml and, from Kubernetes 1.36 on, the policy in apply_policy.yaml with the same namespaces.")
	fs.IntVar(&f.applyMaxDecrease, "apply-max-decrease-percent", 50,
		"How much less one change can give a container, in percent.")
	fs.StringVar(&f.applyFloor, "apply-floor", "cpu=10m,memory=32Mi",
		"The least CPU and memory a change can give a container.")
	fs.StringVar(&f.applyCeiling, "apply-ceiling", "",
		"The most CPU and memory a change can give a container, such as cpu=8,memory=32Gi.")
	fs.BoolVar(&f.collectKargo, "collect-kargo", false,
		"If set, send the stages and promotions of Kargo in this cluster, without the configuration of their steps. "+
			"Requires the permissions in kargo_role.yaml.")
	fs.BoolVar(&f.recordChanges, "record-changes", false,
		"If set, record rollouts, changed settings of workloads and autoscalers, warnings of Kubernetes and what happens to "+
			"nodes, and send it. Requires the permissions in recorder_role.yaml.")
	fs.BoolVar(&f.recordConfig, "record-config", false,
		"If set, also record which keys of ConfigMaps change, never their values. Requires --record-changes and "+
			"the permissions in config_role.yaml.")
	fs.BoolVar(&f.podLogs, "allow-pod-logs", false,
		"If set, the server can read the last lines of the pods that an alert is about. What looks like a credential or "+
			"like personal data is removed first, but nothing finds all of it. Requires the permissions in logs_role.yaml.")
	fs.StringVar(&f.podLogNamespaces, "pod-log-namespaces", "",
		"The only namespaces whose logs can be read, separated by commas, or empty for all. Requires --allow-pod-logs.")
	fs.StringVar(&f.metricsAddr, "metrics-bind-address", "0",
		"The address the metrics endpoint binds to, or 0 to turn it off.")
	fs.BoolVar(&f.metricsSecure, "metrics-secure", true,
		"Serve the metrics with HTTPS, and only to those who may read them.")
	fs.StringVar(&f.probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
}

// pin is empty when the hash is, because a registered cluster doesn't need it.
func (f *flags) pin() (string, error) {
	if f.caHash == "" {
		return "", nil
	}
	return pki.ParsePin(f.caHash)
}

// options checks the flags. What depends on the cluster is still missing.
func (f *flags) options() (agent.Options, error) {
	var o agent.Options
	var err error
	if o.Servers, err = agent.ParseServers(f.servers); err != nil {
		return o, fmt.Errorf("--server: %w", err)
	}
	if o.Pin, err = f.pin(); err != nil {
		return o, fmt.Errorf("--server-ca-hash: %w", err)
	}
	if f.serverCAFile != "" {
		data, err := os.ReadFile(f.serverCAFile)
		if err != nil {
			return o, fmt.Errorf("--server-ca-file: %w", err)
		}
		o.OuterCAs = x509.NewCertPool()
		if !o.OuterCAs.AppendCertsFromPEM(data) {
			return o, fmt.Errorf("--server-ca-file: %s has no certificates", f.serverCAFile)
		}
	}
	if err := f.checkForecasts(); err != nil {
		return o, err
	}
	if f.identitySecret == "" {
		return o, errors.New("--identity-secret is empty")
	}
	if f.drainNodes && !f.collectNodes {
		return o, errors.New("--drain-nodes needs --collect-nodes")
	}
	if f.recordConfig && !f.recordChanges {
		return o, errors.New("--record-config needs --record-changes")
	}
	if f.logNamespaces, err = podlogs.ParseNamespaces(f.podLogNamespaces); err != nil {
		return o, fmt.Errorf("--pod-log-namespaces: %w", err)
	}
	if len(f.logNamespaces) > 0 && !f.podLogs {
		return o, errors.New("--pod-log-namespaces needs --allow-pod-logs")
	}
	kinds, err := targetkind.Load(f.targetKinds)
	if err != nil {
		return o, fmt.Errorf("--%s: %w", targetkind.ConfigFlag, err)
	}
	o.Collectors = collect.All(kinds)
	if f.measurePodStarts {
		o.Collectors = append(o.Collectors, collect.StartsOf(o.Collectors))
	}
	if f.collectKargo {
		o.Collectors = append(o.Collectors, collect.Kargo()...)
	}
	if f.prometheusURL != "" && f.clickhouseConfig != "" {
		return o, errors.New("--prometheus-url and --clickhouse-config can't both be set")
	}
	if f.clickhouseConfig != "" {
		o.Queries, err = query.NewClickHouse(f.clickhouseConfig, f.clickhouseCreds, ctrl.Log.WithName("query"))
		if err != nil {
			return o, fmt.Errorf("--clickhouse-config: %w", err)
		}
	}
	if f.prometheusURL != "" {
		o.Queries, err = query.New(f.prometheusURL, f.prometheusCredentials, f.prometheusInsecure, ctrl.Log.WithName("query"))
		if err != nil {
			return o, fmt.Errorf("--prometheus-url: %w", err)
		}
	}
	if f.applyNamespaces != "" {
		o.Collectors = append(o.Collectors, collect.Applied())
	}
	o.TokenFile, o.PinFile, o.OOMPatching = f.tokenFile, f.caHashFile, f.oomPatching
	o.Version, o.Log = version, ctrl.Log.WithName("agent")
	return o, nil
}

// apply returns the options for changes of pods, and false when they are turned off.
func (f *flags) apply(ownNamespace string) (o apply.Options, enabled bool, err error) {
	if f.applyNamespaces == "" {
		return o, false, nil
	}
	for name := range strings.SplitSeq(f.applyNamespaces, ",") {
		name = strings.TrimSpace(name)
		switch {
		case len(validation.IsDNS1123Label(name)) > 0:
			return o, false, fmt.Errorf("--apply-namespaces: %q is no namespace", name)
		case name == ownNamespace || strings.HasPrefix(name, "kube-"):
			return o, false, fmt.Errorf("--apply-namespaces: pods in %s can't be changed", name)
		}
		o.Namespaces = append(o.Namespaces, name)
	}
	if f.applyMaxDecrease < 0 || f.applyMaxDecrease > 90 {
		return o, false, errors.New("--apply-max-decrease-percent has to be from 0 to 90")
	}
	o.Limits.MaxDecreasePercent = f.applyMaxDecrease
	if o.Limits.Floor, err = podvalues.ParseResources(f.applyFloor); err != nil {
		return o, false, fmt.Errorf("--apply-floor: %w", err)
	}
	if o.Limits.Ceiling, err = podvalues.ParseResources(f.applyCeiling); err != nil {
		return o, false, fmt.Errorf("--apply-ceiling: %w", err)
	}
	return o, true, nil
}

func (f *flags) servesForecasts() bool { return f.forecastAddr != "0" && f.forecastAddr != "" }

func (f *flags) checkForecasts() error {
	if f.forecastURL == "" {
		return nil
	}
	if !f.servesForecasts() {
		return errors.New("--forecast-address needs --forecast-bind-address")
	}
	u, err := url.Parse(f.forecastURL)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || strings.HasSuffix(u.Path, "/") {
		return errors.New("--forecast-address must look like http://host:port")
	}
	return nil
}

// addForecasts lets KEDA read forecasts from this pod.
func addForecasts(mgr manager.Manager, cfg *rest.Config, namespace string, f flags, o *agent.Options) error {
	o.Forecasts = forecast.New(forecast.Options{
		Namespace: namespace, Collectors: o.Collectors, Elected: mgr.Elected(),
		Log: ctrl.Log.WithName("forecast"),
	})
	cfg = rest.CopyConfig(cfg)
	cfg.Wrap(o.Forecasts.ReadClock)
	var err error
	if o.Forecasts.Client, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	o.ForecastAddress = cmp.Or(f.forecastURL, forecast.Address(namespace))
	o.Collectors = append(slices.Clone(o.Collectors), o.Forecasts.Answers)
	if err := mgr.Add(o.Forecasts); err != nil {
		return err
	}
	return mgr.Add(forecast.Server{Store: o.Forecasts, Address: f.forecastAddr})
}

func main() {
	var f flags
	f.bind(flag.CommandLine)
	var zapOptions zap.Options
	zapOptions.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOptions)))
	if err := start(ctrl.SetupSignalHandler(), &f); err != nil {
		setupLog.Error(err, "the agent stopped")
		os.Exit(1)
	}
}

func start(ctx context.Context, f *flags) error {
	options, err := f.options()
	if err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("unable to get kubeconfig: %w", err)
	}
	return run(ctx, cfg, *f, options)
}

func run(ctx context.Context, cfg *rest.Config, f flags, o agent.Options) error {
	namespace := secretref.ResolveControllerNamespace()
	if namespace == "" {
		return errors.New("the namespace of the agent is unknown, set " + secretref.PodNamespaceEnv)
	}
	applyOptions, applies, err := f.apply(namespace)
	if err != nil {
		return err
	}
	metricsOptions := metricsserver.Options{BindAddress: f.metricsAddr, SecureServing: f.metricsSecure}
	if f.metricsSecure {
		metricsOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme, Metrics: metricsOptions, HealthProbeBindAddress: f.probeAddr,
		// Two agents for one cluster would take the connection from each other.
		LeaderElection: true, LeaderElectionID: "agent.sartorproj.io", LeaderElectionNamespace: namespace,
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return err
	}
	// It has no cache: the agent reads one Secret, and is not allowed to list them.
	direct, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	if err := describeCluster(ctx, direct, disco, &o); err != nil {
		return err
	}
	if o.Instance, err = os.Hostname(); err != nil {
		return err
	}
	o.Identity = agent.SecretStore{
		Client: direct, Name: types.NamespacedName{Namespace: namespace, Name: f.identitySecret},
	}
	o.Status, o.Leases = agent.Tailorings{Client: direct}, direct
	o.ClusterCapabilities = func(ctx context.Context) ([]string, error) {
		s, err := apply.Discover(ctx, disco)
		if err != nil {
			return nil, err
		}
		return s.Capabilities(), nil
	}

	if err := f.addNodes(mgr, cfg, namespace, applies, &applyOptions, &o); err != nil {
		return err
	}

	if f.servesForecasts() {
		if err := addForecasts(mgr, cfg, namespace, f, &o); err != nil {
			return err
		}
	}
	if f.podLogs {
		if o.Logs, err = podlogs.New(cfg, f.logNamespaces, ctrl.Log.WithName("logs")); err != nil {
			return err
		}
	}

	collectors := o.Collectors
	if f.recordChanges {
		o.Recorder = record.New(dyn, o.Collectors, f.recordConfig, ctrl.Log.WithName("record"))
		o.Recorder.IgnoreConfigMaps(namespace, forecast.ConfigMaps()...)
		collectors = slices.Concat(o.Collectors, o.Recorder.Collectors())
		err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			o.Recorder.Run(ctx)
			return nil
		}))
		if err != nil {
			return err
		}
	}
	runner := collect.NewRunner(dyn, disco, ctrl.Log.WithName("collect"))
	err = mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		runner.Run(ctx, collectors)
		return nil
	}))
	if err != nil {
		return err
	}
	var held func(context.Context, string, string, string) (bool, error)
	if applies {
		applier, err := newApplier(cfg, disco, applyOptions, &o)
		if err != nil {
			return err
		}
		if err := mgr.Add(applier); err != nil {
			return err
		}
		o.Changes, o.ApplyLimits, held = applier, applyOptions.Limits.Message(), applier.Holds
		setupLog.Info("Pods can be changed without Git", "namespaces", applyOptions.Namespaces)
	}
	if err := mgr.Add(agent.New(o)); err != nil {
		return err
	}
	if o.OOMPatching {
		setupLog.Info("OOM patching enabled; only workloads with a non-paused Tailoring are patched")
		var patched func(event oom.OOMEvent, before, limit *resource.Quantity)
		if o.Recorder != nil {
			patched = func(e oom.OOMEvent, before, limit *resource.Quantity) {
				old := ""
				if before != nil {
					old = before.String()
				}
				o.Recorder.OOMPatched(e.Namespace, e.OwnerKind, e.OwnerName, e.ContainerName, old, limit.String())
			}
		}
		oomController := &controller.OOMController{
			Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
			Interceptor: oom.NewInterceptor(mgr.GetClient(), oom.InterceptorConfig{
				MemoryIncreasePercent: oom.DefaultMemoryIncrease, Enabled: true, Held: held, Patched: patched,
			}),
		}
		if err := oomController.SetupWithManager(mgr); err != nil {
			return err
		}
	}
	// A connection that is refused is no reason to restart the agent.
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	setupLog.Info("Starting the agent", "version", version, "kubernetesVersion", o.KubernetesVersion)
	return mgr.Start(ctx)
}

// newApplier has a client of its own, so that a stop doesn't have to wait for anything
// else that the agent asks Kubernetes.
func newApplier(
	cfg *rest.Config, disco apply.Discovery, options apply.Options, o *agent.Options,
) (*apply.Applier, error) {
	cfg = rest.CopyConfig(cfg)
	cfg.QPS, cfg.Burst, cfg.Timeout = 50, 100, 30*time.Second
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	options.Client, options.Discovery, options.Log = c, disco, ctrl.Log.WithName("apply")
	options.ClusterUID, options.KubernetesVersion = o.ClusterUID, o.KubernetesVersion
	return apply.New(options), nil
}

// addNodes gives the drainer a client of its own too, because the Lease has to be renewed in time.
func (f flags) addNodes(
	mgr manager.Manager, cfg *rest.Config, namespace string, applies bool, a *apply.Options, o *agent.Options,
) error {
	if f.collectNodes {
		reader, err := nodescollect.NewReader(cfg)
		if err != nil {
			return err
		}
		o.Nodes = nodescollect.NewCollector(reader, ctrl.Log.WithName("nodes"))
	}
	if !f.drainNodes {
		return nil
	}
	reader, err := nodescollect.NewReader(cfg)
	if err != nil {
		return err
	}
	reader.Identify = true
	cfg = rest.CopyConfig(cfg)
	cfg.QPS, cfg.Burst, cfg.Timeout = 20, 40, 30*time.Second
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	drainer := drain.New(drain.Options{
		Client: c, Reader: reader, Applies: applies, ClusterUID: o.ClusterUID,
		Namespace: namespace, Name: cmp.Or(os.Getenv("POD_NAME"), o.Instance),
		ID: fmt.Sprintf("%s_%016x", o.Instance, rand.Uint64()), Log: ctrl.Log.WithName("drain"),
	})
	o.Drains, a.Drains = drainer, drainer
	setupLog.Info("Nodes can be drained")
	return mgr.Add(drainer)
}

// describeCluster finds out what doesn't change while the agent runs.
func describeCluster(ctx context.Context, c client.Client, d discovery.ServerVersionInterface, o *agent.Options) error {
	// No two clusters have the same one, and it stays when the agent is
	// installed again.
	var system corev1.Namespace
	if err := c.Get(ctx, client.ObjectKey{Name: metav1.NamespaceSystem}, &system); err != nil {
		return fmt.Errorf("reading the namespace %s for its UID: %w", metav1.NamespaceSystem, err)
	}
	o.ClusterUID = string(system.UID)
	v, err := d.ServerVersion()
	if err != nil {
		return fmt.Errorf("reading the version of Kubernetes: %w", err)
	}
	o.KubernetesVersion = v.GitVersion
	return nil
}
