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
	"slices"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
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

// Backend is a kind of metrics source. Each has a file in this package.
type Backend struct {
	// Type is spec.metricsSource.type.
	Type autoscalingv1alpha1.MetricsSourceType
	// Name is for people.
	Name    string
	DocsURL string
	Fields  []Field

	secretRef       func(*autoscalingv1alpha1.AtelierSpec) *corev1.SecretReference
	clusterLabel    func(*autoscalingv1alpha1.AtelierSpec) string
	validateCluster func(label, cluster string) error
	create          func(ctx context.Context, reader client.Reader, spec *autoscalingv1alpha1.AtelierSpec, controllerNamespace string, opts Options) (metrics.Source, error)
}

// Field is a setting in the Atelier.
type Field struct {
	// Path is such as "spec.prometheus.url".
	Path     string
	Required bool
	// Secret is true for what names a Secret.
	Secret bool
	// Help is for people.
	Help string
	// Set tells whether it has a value.
	Set func(*autoscalingv1alpha1.AtelierSpec) bool
}

var backends = []*Backend{&prometheusBackend, &clickHouseBackend, &datadogBackend}

// Backends returns all kinds of metrics sources.
func Backends() []*Backend { return slices.Clone(backends) }

// backendOf returns nil for a type that this version doesn't know.
func backendOf(atelier *autoscalingv1alpha1.Atelier) *Backend {
	t := atelier.Spec.MetricsSourceType()
	i := slices.IndexFunc(backends, func(b *Backend) bool { return b.Type == t })
	if i < 0 {
		return nil
	}
	return backends[i]
}

// selected is backendOf for what can't fail: without a type that is known, the
// settings of Prometheus are the ones that are there. New refuses such an Atelier.
func selected(atelier *autoscalingv1alpha1.Atelier) *Backend {
	if b := backendOf(atelier); b != nil {
		return b
	}
	return &prometheusBackend
}

// DisplayName returns the name of the Atelier's metrics backend for messages.
func DisplayName(atelier *autoscalingv1alpha1.Atelier) string { return selected(atelier).Name }

// SecretRef returns the reference to the credentials of the Atelier's metrics
// backend, or nil.
func SecretRef(atelier *autoscalingv1alpha1.Atelier) *corev1.SecretReference {
	return selected(atelier).secretRef(&atelier.Spec)
}

// ClusterLabel returns the label or attribute that holds the cluster in the
// Atelier's metrics backend; empty when it stores a single one.
func ClusterLabel(atelier *autoscalingv1alpha1.Atelier) string {
	return selected(atelier).clusterLabel(&atelier.Spec)
}

// ValidateCluster checks that a workload's cluster suits the cluster label or
// attribute of the Atelier's metrics backend.
func ValidateCluster(atelier *autoscalingv1alpha1.Atelier, cluster string) error {
	return selected(atelier).validateCluster(ClusterLabel(atelier), cluster)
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
	b := backendOf(atelier)
	if b == nil {
		return nil, fmt.Errorf("unsupported metricsSource.type %q", atelier.Spec.MetricsSourceType())
	}
	return b.create(ctx, reader, &atelier.Spec, controllerNamespace, opts)
}
