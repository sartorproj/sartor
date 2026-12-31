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
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/common/model"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth" // cloud provider logins in kubeconfig files
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/gpu"
	"github.com/sartorproj/sartor/internal/httptransport"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/nodes/collect"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/scan"
	"github.com/sartorproj/sartor/internal/targetkind"
)

type scanOptions struct {
	kubeconfig      string
	context         string
	namespaces      []string
	metricsURL      string
	window          time.Duration
	compare         bool
	pricingProvider string
	pricingRegion   string
	output          string
	concurrency     int
	timeout         time.Duration
	noGPU           bool
	noConsolidation bool
	clusterLabel    string
	cluster         string
	targetKinds     *targetkind.Registry
	// prices are the prices of the pricing flags.
	prices pricing.Prices
}

// parseScanFlags returns flag.ErrHelp for --help. It prints other errors to
// stderr.
func parseScanFlags(args []string, stdout, stderr io.Writer) (*scanOptions, error) {
	o := &scanOptions{}
	var namespace, window, targetKindsConfig string
	fs := flag.NewFlagSet("sartor scan", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.kubeconfig, "kubeconfig", "",
		"Path to the kubeconfig `file`. Defaults to $KUBECONFIG, then ~/.kube/config.")
	fs.StringVar(&o.context, "context", "", "The kubeconfig `context` to use. Defaults to the current one.")
	fs.StringVar(&namespace, "namespace", "", "Comma-separated `namespaces` to scan. Defaults to all.")
	fs.StringVar(&o.metricsURL, "metrics-url", "",
		"`URL` of the Prometheus API to read usage from, for example http://localhost:9090. "+
			"By default a Prometheus, VictoriaMetrics or Thanos in the cluster is used through the Kubernetes API.")
	fs.StringVar(&window, "window", "7d", "The usage `window` to analyze, for example 24h or 14d.")
	fs.BoolVar(&o.compare, "compare-30d", false,
		"Compare the usage with that of the last 30 days, to find workloads that were unusually quiet. "+
			"The scan takes about 40% longer.")
	fs.StringVar(&o.pricingProvider, "pricing-provider", "",
		"Price the savings with this `provider`: "+strings.Join(slices.Sorted(maps.Keys(pricing.Providers())), ", ")+
			". By default it is read from the nodes.")
	fs.StringVar(&o.pricingRegion, "pricing-region", "",
		"The provider's `region`. Needs --pricing-provider; defaults to its main region.")
	fs.BoolVar(&o.noGPU, "no-gpu", false, "Leave out the GPUs.")
	fs.BoolVar(&o.noConsolidation, "no-consolidation", false,
		"Leave out what keeps Karpenter or the Cluster Autoscaler from removing nodes. "+
			"All nodes and pods are read for it.")
	fs.StringVar(&o.clusterLabel, "cluster-label", "",
		"The metrics `label` that holds the cluster, when the metrics are those of several clusters. Needs --cluster. "+
			"GPUs are then reported for all of them.")
	fs.StringVar(&o.cluster, "cluster", "", "The `value` of --cluster-label for the cluster of the kubeconfig.")
	fs.StringVar(&o.output, "output", scan.FormatTable, "Output `format`: table, json or markdown.")
	fs.StringVar(&o.output, "o", scan.FormatTable, "Short for --output `format`.")
	fs.StringVar(&targetKindsConfig, targetkind.ConfigFlag, "", targetkind.ConfigFlagUsage)
	fs.IntVar(&o.concurrency, "concurrency", scan.DefaultConcurrency, "How many workloads to analyze at a time.")
	fs.DurationVar(&o.timeout, "timeout", time.Minute, "Stop after this time and report what is finished.")

	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprint(stdout, "Usage: sartor scan [flags]\n\n"+
			"Reports what right-sizing the workloads of a cluster would save. It only sends GET requests.\n\nFlags:\n")
		fs.SetOutput(stdout)
		fs.PrintDefaults()
		return nil, err
	}
	if err == nil {
		err = o.complete(fs.Args(), namespace, window)
	}
	if err == nil {
		o.targetKinds, err = targetkind.Load(targetKindsConfig)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "sartor scan: %v\nRun \"sartor scan --help\" for the flags.\n", err)
		return nil, err
	}
	return o, nil
}

func (o *scanOptions) complete(args []string, namespace, window string) error {
	if len(args) > 0 {
		return fmt.Errorf("unexpected argument %q", args[0])
	}
	for ns := range strings.SplitSeq(namespace, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			o.namespaces = append(o.namespaces, ns)
		}
	}
	d, err := model.ParseDuration(window)
	if err != nil || d <= 0 {
		return fmt.Errorf("--window %q is not a duration such as 24h or 7d", window)
	}
	o.window = time.Duration(d)
	if !slices.Contains([]string{scan.FormatTable, scan.FormatJSON, scan.FormatMarkdown}, o.output) {
		return fmt.Errorf("--output %q is not table, json or markdown", o.output)
	}
	if o.concurrency < 1 || o.concurrency > 100 {
		return errors.New("--concurrency must be between 1 and 100")
	}
	if o.timeout <= 0 {
		return errors.New("--timeout must be positive")
	}
	if o.metricsURL != "" {
		u, err := url.Parse(o.metricsURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("--metrics-url must be an http or https URL")
		}
	}
	if (o.clusterLabel == "") != (o.cluster == "") {
		return errors.New("--cluster-label and --cluster need each other")
	}
	if o.clusterLabel != "" && !model.LegacyValidation.IsValidLabelName(o.clusterLabel) {
		return fmt.Errorf("--cluster-label %q is not a label name", o.clusterLabel)
	}
	if o.pricingProvider == "" {
		if o.pricingRegion != "" {
			return errors.New("--pricing-region needs --pricing-provider")
		}
		return nil
	}
	price, err := pricing.Lookup(o.pricingProvider, o.pricingRegion)
	if err != nil {
		return err
	}
	o.prices.Fill(price)
	return nil
}

func runScan(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, err := parseScanFlags(args, stdout, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err != nil {
		return exitUsage
	}
	// The report carries what matters; logs of the libraries would mix with it.
	ctrl.SetLogger(logr.Discard())

	scanCtx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	report, err := scanCluster(scanCtx, o, stderr)
	switch {
	case ctx.Err() != nil:
		_, _ = fmt.Fprintln(stderr, "sartor scan: interrupted")
		return exitFailure
	case err != nil:
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("nothing was analyzed within --timeout %s: %w", o.timeout, err)
		}
		_, _ = fmt.Fprintf(stderr, "sartor scan: %v\n", err)
		return exitFailure
	}
	if err := report.Write(stdout, o.output); err != nil {
		_, _ = fmt.Fprintf(stderr, "sartor scan: %v\n", err)
		return exitFailure
	}
	return exitOK
}

func scanCluster(ctx context.Context, o *scanOptions, stderr io.Writer) (*scan.Report, error) {
	cfg, cluster, err := o.restConfig()
	if err != nil {
		return nil, err
	}
	reader, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	if err != nil {
		return nil, fmt.Errorf("connect to the Kubernetes API: %w", err)
	}

	prices := make(chan pricing.Prices, 1)
	go func() {
		if o.pricingProvider != "" {
			prices <- o.prices
			return
		}
		prices <- scan.GuessPrices(ctx, reader)
	}()
	src, name, err := o.metricsSource(ctx, cfg, reader)
	if err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintf(stderr, "Reading usage from %s\n", name)

	price := <-prices
	var gpus *scan.GPUOptions
	if !o.noGPU {
		gpus = &scan.GPUOptions{
			ClusterLabel: o.clusterLabel, ReadNodes: true,
			Prices: &gpu.Prices{Provider: price.Provider, Region: price.Region},
		}
	}
	var nodes *collect.Reader
	if !o.noConsolidation {
		if nodes, err = collect.NewReader(cfg); err != nil {
			return nil, fmt.Errorf("connect to the Kubernetes API: %w", err)
		}
	}
	report, err := scan.Run(ctx, reader, src, price, scan.Options{
		Cluster:        cluster,
		MetricsSource:  name,
		MetricsCluster: o.cluster,
		GPU:            gpus,
		Nodes:          nodes,
		Namespaces:     o.namespaces,
		Window:         o.window,
		Concurrency:    o.concurrency,
		SkipComparison: !o.compare,
		TargetKinds:    o.targetKinds,
	})
	if apierrors.IsForbidden(err) && len(o.namespaces) == 0 {
		err = fmt.Errorf("%w; use --namespace to scan only the namespaces you can read", err)
	}
	return report, err
}

// restConfig returns the read-only client configuration and the cluster's name.
func (o *scanOptions) restConfig() (*rest.Config, string, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = o.kubeconfig
	overrides := &clientcmd.ConfigOverrides{CurrentContext: o.context}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides)
	cfg, err := loader.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("load kubeconfig: %w", err)
	}
	cluster := ""
	if raw, err := loader.RawConfig(); err == nil {
		current := raw.CurrentContext
		if o.context != "" {
			current = o.context
		}
		if c := raw.Contexts[current]; c != nil {
			// EKS names clusters by their ARN, which holds the account ID.
			cluster = c.Cluster[strings.LastIndex(c.Cluster, "/")+1:]
		}
	}

	cfg.UserAgent = "sartor-scan/" + version
	cfg.WarningHandler = rest.NoWarnings{}
	// Discovery takes no context, so it needs the timeout here.
	cfg.Timeout = o.timeout
	cfg.QPS, cfg.Burst = 50, 100
	cfg.Wrap(scan.ReadOnly)
	return cfg, cluster, nil
}

// metricsSource returns the client of --metrics-url or of a service in the
// cluster, and a name for it without credentials.
func (o *scanOptions) metricsSource(
	ctx context.Context, cfg *rest.Config, reader client.Reader,
) (*prometheus.Client, string, error) {
	if o.metricsURL != "" {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.MaxIdleConnsPerHost = o.concurrency
		c, err := prometheus.NewClient(prometheus.Config{
			URL: o.metricsURL, GETOnly: true, Transport: scan.ReadOnly(transport), ClusterLabel: o.clusterLabel,
		})
		if err != nil {
			return nil, "", err
		}
		u, err := url.Parse(o.metricsURL)
		if err != nil {
			return nil, "", err
		}
		u.User, u.RawQuery, u.Fragment = nil, "", ""
		ok, err := c.HasContainerMetrics(ctx)
		if err != nil {
			return nil, "", fmt.Errorf("query %s: %w", u, err)
		}
		if !ok {
			return nil, "", fmt.Errorf("%s has no container metrics (container_memory_working_set_bytes)", u)
		}
		return c, u.String(), nil
	}

	apiServer, _, err := rest.DefaultServerUrlFor(cfg)
	if err != nil {
		return nil, "", err
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, "", err
	}
	// A service can redirect, and transport adds the credentials of the cluster.
	transport = httptransport.NewClient(transport, 0).Transport
	c, svc, err := scan.FindSource(ctx, reader, o.namespaces, func(s scan.Service) (*prometheus.Client, error) {
		return prometheus.NewClient(prometheus.Config{
			URL: s.ProxyURL(apiServer), GETOnly: true, Transport: transport, ClusterLabel: o.clusterLabel,
		})
	})
	if err != nil {
		return nil, "", fmt.Errorf("%w; set --metrics-url to use another one", err)
	}
	return c, "service " + svc.String(), nil
}
