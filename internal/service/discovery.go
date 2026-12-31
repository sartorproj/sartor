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

package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gpu"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/scan"
)

const (
	// DefaultDiscoveryInterval is the default time between two scans.
	DefaultDiscoveryInterval = 6 * time.Hour
	// MinDiscoveryInterval protects the metrics backend: a scan sends about 13
	// queries per workload.
	MinDiscoveryInterval = 5 * time.Minute

	// A background scan has time, so it leaves most of the backend to others.
	DiscoveryConcurrency = 2
	discoveryTimeout     = time.Hour
	// DiscoveryRetry is the time to the next scan after a failed one, unless
	// the interval is shorter.
	DiscoveryRetry = MinDiscoveryInterval
	// AtelierRetry is the time until discovery looks for a missing Atelier again. When
	// everything is installed at once, it is created last.
	AtelierRetry = 15 * time.Second
)

// errNoAtelier is why a scan failed that can work as soon as somebody creates one.
var errNoAtelier = errors.New("there is no Atelier")

// DiscoveryOptions configure StartDiscovery.
type DiscoveryOptions struct {
	// Interval is the time between two scans.
	Interval time.Duration
	// Namespaces limits the scans; all namespaces when empty.
	Namespaces []string
	// Cluster is the value of the Atelier's prometheus.clusterLabel or
	// metricsSource.clickhouse.clusterAttribute for the cluster the server runs
	// in.
	Cluster string
	// ReadNodes reads the machine types of the GPU nodes of the cluster from the
	// Kubernetes API when the metrics don't have them.
	ReadNodes bool
}

// Timeout is how long a scan can take.
func (o DiscoveryOptions) Timeout() time.Duration { return min(discoveryTimeout, o.Interval) }

// discovery keeps the last report in memory.
type discovery struct {
	opts DiscoveryOptions

	mu     sync.Mutex
	report *scan.Report
	// err is the error of the last scan, failedAt when it failed.
	err      error
	failedAt time.Time
}

// StartDiscovery scans the workloads of the cluster now and every
// opts.Interval until ctx ends, sooner after a failed scan, and as soon as there is an
// Atelier if it was missing. It only reads.
// Call it before the service answers requests.
func (s *Service) StartDiscovery(ctx context.Context, opts DiscoveryOptions) {
	s.discovery = &discovery{opts: opts}
	s.startDiscovery(ctx, AtelierRetry)
}

func (s *Service) startDiscovery(ctx context.Context, atelierRetry time.Duration) {
	opts := s.discovery.opts
	go func() {
		for {
			wait := opts.Interval
			if err := s.discover(ctx); err != nil {
				wait = min(DiscoveryRetry, opts.Interval)
				if errors.Is(err, errNoAtelier) {
					s.waitForAtelier(ctx, atelierRetry, wait)
					continue
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
}

// waitForAtelier returns when there is an Atelier, and at the latest after limit. It doesn't
// scan in between, because without one a scan searches the whole cluster for metrics.
func (s *Service) waitForAtelier(ctx context.Context, period, limit time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(period):
		}
		if _, err := s.Atelier(ctx); err == nil {
			return
		}
	}
}

// discover runs one scan. When it fails, the report of the one before stays.
func (s *Service) discover(ctx context.Context) error {
	log := ctrl.Log.WithName("discovery")
	d := s.discovery
	scanCtx, cancel := context.WithTimeout(ctx, d.opts.Timeout())
	defer cancel()
	start := time.Now()
	report, err := s.scanCluster(scanCtx, d.opts)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
	if err != nil {
		d.failedAt = time.Now()
		log.Error(err, "scan failed")
		return err
	}
	d.report = report
	log.Info("scan finished", "duration", time.Since(start).Round(time.Second), "workloads", report.Totals.Workloads,
		"analyzed", report.Totals.Analyzed, "partial", report.Partial)
	return nil
}

// scanCluster scans with the settings of the Atelier, or without one with the
// defaults and a metrics backend found in the cluster.
func (s *Service) scanCluster(ctx context.Context, opts DiscoveryOptions) (*scan.Report, error) {
	scanOpts := scan.Options{
		Cluster:        opts.Cluster,
		MetricsCluster: opts.Cluster,
		Namespaces:     opts.Namespaces,
		Concurrency:    DiscoveryConcurrency,
		TargetKinds:    s.TargetKinds,
		GPU:            &scan.GPUOptions{ReadNodes: opts.ReadNodes},
	}
	var src metrics.Source
	var prices pricing.Prices

	atelier, err := s.Atelier(ctx)
	var notFound *NotFoundError
	switch {
	case errors.As(err, &notFound):
		found, svc, err := scan.FindSource(ctx, s.Cluster, opts.Namespaces, func(s scan.Service) (*prometheus.Client, error) {
			return prometheus.NewClient(prometheus.Config{URL: s.ClusterURL(), GETOnly: true})
		})
		if err != nil {
			return nil, fmt.Errorf("%w and %w", errNoAtelier, err)
		}
		src = found
		scanOpts.MetricsCluster = ""
		scanOpts.MetricsSource = "service " + svc.String()
		prices.Note = "there is no Atelier with spec.pricing to get cost figures from"
	case meta.IsNoMatchError(err): // Its CRD is missing too.
		return nil, fmt.Errorf("%w: %w", errNoAtelier, err)
	case err != nil:
		return nil, fmt.Errorf("read the Atelier: %w", err)
	default:
		if err := factory.ValidateCluster(atelier, opts.Cluster); err != nil {
			return nil, fmt.Errorf("--auto-discover-cluster: %w", err)
		}
		if src, err = s.MetricsSource(ctx, atelier); err != nil {
			return nil, fmt.Errorf("metrics source of the Atelier: %w", err)
		}
		scanOpts.MetricsSource = "Atelier " + atelier.Name
		scanOpts.GPU.ClusterLabel = factory.ClusterLabel(atelier)
		return s.ScanWith(ctx, atelier, s.Cluster, src, scanOpts)
	}
	return scan.Run(ctx, s.Cluster, src, prices, scanOpts)
}

// ScanWith scans what reader and src have with the settings and prices of the
// Atelier.
func (s *Service) ScanWith(
	ctx context.Context, atelier *autoscalingv1alpha1.Atelier, reader client.Reader, src metrics.Source, opts scan.Options,
) (*scan.Report, error) {
	if err := src.CheckConnection(ctx); err != nil {
		return nil, fmt.Errorf("metrics source of the Atelier: %w", err)
	}
	opts.Policy = atelier.Spec.RecommendationPolicy
	opts.SafetyRails = engine.SafetyRails(atelier)
	opts.MinChangePercent = engine.MinChangePercent(atelier)
	openCost := s.discoveryOpenCost(ctx, atelier)
	if opts.GPU != nil {
		opts.GPU.Prices, opts.GPU.PriceNotes = discoveryGPUPrices(atelier.Spec.Pricing, openCost)
	}
	return scan.Run(ctx, reader, src, discoveryPrices(atelier, openCost), opts)
}

// discoveryOpenCost returns the OpenCost prices of the Atelier and asks for them
// once, when they are needed. Unlike a request, a scan waits until OpenCost has
// computed them.
func (s *Service) discoveryOpenCost(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) func() (pricing.UnitPrice, error) {
	return sync.OnceValues(func() (pricing.UnitPrice, error) {
		c, err := s.OpenCost(atelier)
		if err != nil {
			return pricing.UnitPrice{}, err
		}
		ctx, cancel := context.WithTimeout(ctx, openCostFetchTimeout)
		defer cancel()
		return pricing.FromOpenCost(ctx, c, time.Now())
	})
}

// discoveryPrices returns the default prices of the Atelier.
func discoveryPrices(atelier *autoscalingv1alpha1.Atelier, openCost func() (pricing.UnitPrice, error)) pricing.Prices {
	var p pricing.Prices
	p.FillFromConfig(atelier.Spec.Pricing, openCost)
	if !p.Priced() && p.Note == "" {
		p.Note = "the Atelier sets no spec.pricing to get cost figures from"
	}
	return p
}

// discoveryGPUPrices returns what GPU nodes are priced with, and which of the
// configured prices are not used as given. Without spec.pricing there are none.
func discoveryGPUPrices(cfg *autoscalingv1alpha1.PricingConfig, openCost func() (pricing.UnitPrice, error)) (*gpu.Prices, []string) {
	if cfg == nil {
		return nil, nil
	}
	own, unused, unknown := gpu.OwnPrices(cfg)
	p := &gpu.Prices{Own: own, Provider: cfg.Provider, Region: cfg.Region}
	if price, err := pricing.Lookup(cfg.Provider, cfg.Region); err == nil {
		p.Provider, p.Region = price.Provider, price.Region
	}
	// CPU and memory cost what they do where the node runs.
	p.Unit = func(provider, region string) pricing.Prices {
		here := *cfg
		here.Provider, here.Region = provider, region
		if region == "" {
			// It would be priced like the default region of the provider.
			here.Provider = ""
		}
		var unit pricing.Prices
		unit.FillFromConfig(&here, openCost)
		return unit
	}
	return p, append(unused, unknown...)
}

var ErrDiscoveryOff = errors.New("discovery is off; start the server with --auto-discover")

// DiscoveryReport returns the report of the last scan, or ErrDiscoveryOff.
func (s *Service) DiscoveryReport() (*scan.Report, error) {
	if s.discovery == nil {
		return nil, ErrDiscoveryOff
	}
	return s.discovery.last()
}

// Discovery is what the scans of a cluster found.
type Discovery struct {
	// Report is that of the last scan that finished, or nil.
	Report *scan.Report
	// Error tells why the last scan failed, without credentials.
	Error string
	// FailedAt is when it failed. It is zero when it didn't.
	FailedAt time.Time
}

// Discovery returns the state of the scans, or ErrDiscoveryOff.
func (s *Service) Discovery() (Discovery, error) {
	d := s.discovery
	if d == nil {
		return Discovery{}, ErrDiscoveryOff
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err == nil {
		return Discovery{Report: d.report}, nil
	}
	return Discovery{Report: d.report, Error: WithoutCredentials(d.err.Error()), FailedAt: d.failedAt}, nil
}

// last returns the last report, with a warning when a later scan failed.
func (d *discovery) last() (*scan.Report, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case d.report == nil && d.err == nil:
		return nil, errors.New("the first scan has not finished yet")
	case d.report == nil:
		return nil, fmt.Errorf("the scan failed: %w", d.err)
	case d.err == nil:
		return d.report, nil
	}
	report := *d.report
	report.Warnings = append(slices.Clone(report.Warnings), fmt.Sprintf(
		"This report is out of date: the scan at %s failed: %v", d.failedAt.UTC().Format(time.RFC3339), d.err))
	return &report, nil
}
