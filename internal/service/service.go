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

// Package service answers questions about the fleet and applies
// recommendations. It is the core that the REST API and MCP share: they parse
// requests, word answers and choose status codes, and leave the rest to it.
package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/opencost"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// Options configure a Service.
type Options struct {
	// Store has the Tailorings and the settings they are analyzed with.
	Store store.Store
	// Cluster reads workloads and credential Secrets.
	Cluster client.Client
	// ControllerNamespace is the namespace Sartor runs in. Without it, a
	// ClickHouse metrics source with a secretRef is refused.
	ControllerNamespace string
	// TargetKinds are the kinds that are known besides Deployment, StatefulSet
	// and DaemonSet. Nil means none.
	TargetKinds *targetkind.Registry
	// ForecastTimeout bounds one forecast.
	ForecastTimeout time.Duration
}

// Service answers what the REST API and MCP have in common, without knowing
// which of them asks. Create it with New.
type Service struct {
	Options
	// forecastSlots bounds the number of concurrent forecast fits.
	forecastSlots  chan struct{}
	fleet          *fleetCache
	openCostPrices *openCostPriceCache
	// discovery is nil unless StartDiscovery was called.
	discovery *discovery
}

// New creates a Service.
func New(o Options) *Service {
	o.ForecastTimeout = cmp.Or(o.ForecastTimeout, defaultForecastTimeout)
	return &Service{
		Options:        o,
		forecastSlots:  make(chan struct{}, maxConcurrentForecasts),
		fleet:          newFleetCache(),
		openCostPrices: newOpenCostPriceCache(),
	}
}

// Atelier retrieves the Atelier resource.
func (s *Service) Atelier(ctx context.Context) (*autoscalingv1alpha1.Atelier, error) {
	atelier, err := s.Store.Atelier(ctx)
	if errors.Is(err, store.ErrNoAtelier) {
		return nil, &NotFoundError{message: "No Atelier found"}
	}
	return atelier, err
}

// MetricsSource creates a client of the Atelier's metrics backend.
func (s *Service) MetricsSource(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (metrics.Source, error) {
	return factory.New(ctx, s.Cluster, atelier, s.ControllerNamespace, factory.Options{AllowAnySecretNamespace: true})
}

// MetricsSourceFor returns a client of the Atelier's metrics backend after
// checking that cluster suits its cluster label or attribute.
func (s *Service) MetricsSourceFor(ctx context.Context, cluster string) (metrics.Source, error) {
	atelier, err := s.Atelier(ctx)
	if err != nil {
		return nil, err
	}
	if err := factory.ValidateCluster(atelier, cluster); err != nil {
		return nil, &InvalidError{message: err.Error()}
	}
	promClient, err := s.MetricsSource(ctx, atelier)
	if err != nil {
		return nil, internalError("Failed to create %s client: %v", factory.DisplayName(atelier), err)
	}
	return promClient, nil
}

// OpenCost creates an OpenCost client from Atelier configuration.
func (s *Service) OpenCost(atelier *autoscalingv1alpha1.Atelier) (*opencost.Client, error) {
	if atelier.Spec.OpenCost == nil || !atelier.Spec.OpenCost.Enabled {
		return nil, fmt.Errorf("OpenCost integration is not enabled")
	}

	if atelier.Spec.OpenCost.URL == "" {
		return nil, fmt.Errorf("OpenCost URL is not configured")
	}

	return opencost.NewClient(opencost.Config{
		URL:                atelier.Spec.OpenCost.URL,
		InsecureSkipVerify: atelier.Spec.OpenCost.InsecureSkipVerify,
	})
}

// NotFoundError says what is missing.
type NotFoundError struct{ message string }

func (e *NotFoundError) Error() string { return e.message }

// InvalidError says what is wrong with a request.
type InvalidError struct{ message string }

func (e *InvalidError) Error() string { return e.message }

// TimeoutError says that a request was cancelled or took too long.
type TimeoutError struct{ message string }

func (e *TimeoutError) Error() string { return e.message }

// internalError is fmt.Errorf for the texts that start with a capital letter.
func internalError(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}
