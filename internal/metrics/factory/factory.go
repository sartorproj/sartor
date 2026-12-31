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

// Package factory creates the metrics source an Atelier configures.
package factory

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/secretref"
)

// Options are the settings of a source that come from the caller, not from
// the Atelier.
type Options struct {
	// OwnerJoinOnly makes Prometheus queries always select a workload's pods
	// through their ownership series, never by pod name. Set in metrics-only
	// mode, where the workload itself is read from kube-state-metrics.
	OwnerJoinOnly bool

	// AllowAnySecretNamespace reads the Prometheus Secret from exactly the
	// namespace in secretRef instead of only from the controller's namespace.
	// The API server sets it: its own RBAC decides which Secrets it can read.
	// It does not apply to other backends.
	AllowAnySecretNamespace bool
}

// CredentialsError reports that the backend's Secret was refused or could
// not be read. Its message is that of the cause.
type CredentialsError struct {
	Err error
}

func (e *CredentialsError) Error() string { return e.Err.Error() }

func (e *CredentialsError) Unwrap() error { return e.Err }

// IsCredentialsError reports whether err is a *CredentialsError.
func IsCredentialsError(err error) bool {
	var credErr *CredentialsError
	return errors.As(err, &credErr)
}

// DisplayName returns the name of the Atelier's metrics backend for messages.
func DisplayName(atelier *autoscalingv1alpha1.Atelier) string {
	if atelier.Spec.MetricsSourceType() == autoscalingv1alpha1.MetricsSourceClickHouse {
		return "ClickHouse"
	}
	return "Prometheus"
}

// SecretRef returns the reference to the credentials of the Atelier's metrics
// backend, or nil.
func SecretRef(atelier *autoscalingv1alpha1.Atelier) *corev1.SecretReference {
	if atelier.Spec.MetricsSourceType() != autoscalingv1alpha1.MetricsSourceClickHouse {
		return atelier.Spec.Prometheus.SecretRef
	}
	if atelier.Spec.MetricsSource.ClickHouse == nil {
		return nil
	}
	return atelier.Spec.MetricsSource.ClickHouse.SecretRef
}

// ClusterLabel returns the label or attribute that holds the cluster in the
// Atelier's metrics backend; empty when it stores a single one.
func ClusterLabel(atelier *autoscalingv1alpha1.Atelier) string {
	if atelier.Spec.MetricsSourceType() != autoscalingv1alpha1.MetricsSourceClickHouse {
		return atelier.Spec.Prometheus.ClusterLabel
	}
	if atelier.Spec.MetricsSource.ClickHouse == nil {
		return ""
	}
	return atelier.Spec.MetricsSource.ClickHouse.ClusterAttribute
}

// ValidateCluster checks that a workload's cluster suits the cluster label or
// attribute of the Atelier's metrics backend.
func ValidateCluster(atelier *autoscalingv1alpha1.Atelier, cluster string) error {
	if atelier.Spec.MetricsSourceType() != autoscalingv1alpha1.MetricsSourceClickHouse {
		return metrics.ValidateCluster(ClusterLabel(atelier), cluster)
	}
	return metrics.ValidateClusterAttribute(ClusterLabel(atelier), cluster)
}

// New creates the metrics source of the Atelier. It reads the credentials
// Secret with reader but does not contact the backend.
//
// The Secret is only read from controllerNamespace; a secretRef elsewhere
// fails with an error satisfying secretref.IsNamespaceError. For Prometheus,
// opts.AllowAnySecretNamespace lifts this. Failures to get the Secret are a
// *CredentialsError, anything else is an invalid configuration.
func New(
	ctx context.Context,
	reader client.Reader,
	atelier *autoscalingv1alpha1.Atelier,
	controllerNamespace string,
	opts Options,
) (metrics.Source, error) {
	switch t := atelier.Spec.MetricsSourceType(); t {
	case autoscalingv1alpha1.MetricsSourcePrometheus:
		return newPrometheus(ctx, reader, atelier.Spec.Prometheus, controllerNamespace, opts)
	case autoscalingv1alpha1.MetricsSourceClickHouse:
		return newClickHouse(ctx, reader, atelier.Spec.MetricsSource.ClickHouse, controllerNamespace)
	default:
		return nil, fmt.Errorf("unsupported metricsSource.type %q", t)
	}
}

func newPrometheus(
	ctx context.Context, reader client.Reader, spec autoscalingv1alpha1.PrometheusConfig, controllerNamespace string, opts Options,
) (metrics.Source, error) {
	cfg := prometheus.Config{
		URL:                spec.URL,
		InsecureSkipVerify: spec.InsecureSkipVerify,
		ClusterLabel:       spec.ClusterLabel,
		OwnerJoinOnly:      opts.OwnerJoinOnly,
	}
	if spec.SecretRef != nil {
		secret, err := getSecret(ctx, reader, controllerNamespace, *spec.SecretRef, opts)
		if err != nil {
			return nil, &CredentialsError{Err: err}
		}
		cfg.Username = string(secret.Data["username"])
		cfg.Password = string(secret.Data["password"])
		cfg.Token = string(secret.Data["token"])
	}

	// Returned separately so that a failure is a nil interface, not one
	// holding a nil *prometheus.Client.
	c, err := prometheus.NewClient(cfg)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func newClickHouse(
	ctx context.Context, reader client.Reader, spec *autoscalingv1alpha1.ClickHouseConfig, controllerNamespace string,
) (metrics.Source, error) {
	if spec == nil {
		return nil, errors.New("metricsSource.clickhouse is required when metricsSource.type is clickhouse")
	}
	cfg, err := ClickHouseConfig(spec)
	if err != nil {
		return nil, fmt.Errorf("invalid metricsSource.clickhouse.%w", err)
	}
	if spec.SecretRef != nil {
		secret, err := secretref.Get(ctx, reader, controllerNamespace, *spec.SecretRef)
		if err != nil {
			return nil, &CredentialsError{Err: err}
		}
		cfg.Username = string(secret.Data["username"])
		cfg.Password = string(secret.Data["password"])
		if cfg.Username == "" {
			return nil, &CredentialsError{Err: fmt.Errorf("the Secret %s has no key username", spec.SecretRef.Name)}
		}
	}
	c, err := clickhouse.NewClient(cfg)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// ClickHouseConfig returns the configuration of the client without credentials. An
// error begins with the name of the field.
func ClickHouseConfig(spec *autoscalingv1alpha1.ClickHouseConfig) (clickhouse.Config, error) {
	cfg := clickhouse.Config{
		URL:                spec.URL,
		InsecureSkipVerify: spec.InsecureSkipVerify,
		Database:           spec.Database,
		Preset:             string(spec.Preset),
		ClusterAttribute:   spec.ClusterAttribute,
		Queries:            spec.Queries,
	}
	if spec.Tables != nil {
		cfg.GaugeTable, cfg.SumTable = spec.Tables.Gauge, spec.Tables.Sum
		cfg.SamplesTable, cfg.TimeSeriesTable = spec.Tables.Samples, spec.Tables.TimeSeries
	}
	if spec.MaxExecutionTime != nil {
		d, err := spec.MaxExecutionTime.Parse()
		if err != nil {
			return cfg, fmt.Errorf("maxExecutionTime: %w", err)
		}
		cfg.MaxExecutionTime = d
	}
	return cfg, nil
}

func getSecret(ctx context.Context, reader client.Reader, controllerNamespace string, ref corev1.SecretReference, opts Options) (*corev1.Secret, error) {
	if !opts.AllowAnySecretNamespace {
		return secretref.Get(ctx, reader, controllerNamespace, ref)
	}
	secret := &corev1.Secret{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, secret); err != nil {
		return nil, err
	}
	return secret, nil
}
