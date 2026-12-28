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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/secretref"
)

// Options are the settings of a source that come from the caller, not from
// the Atelier.
type Options struct {
	// OwnerJoinOnly always selects a workload's pods through their ownership
	// series, never by pod name. Set in metrics-only mode, where the
	// workload itself is read from kube-state-metrics.
	OwnerJoinOnly bool

	// AllowAnySecretNamespace reads the Secret from exactly the namespace in
	// secretRef instead of only from the controller's namespace. The API
	// server sets it: it may not know the controller's namespace, and its
	// own RBAC decides which Secrets it can read.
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

// New creates the metrics source of the Atelier. It reads the credentials
// Secret with reader but does not contact the backend.
//
// The Secret is only read from controllerNamespace unless
// opts.AllowAnySecretNamespace is set; a secretRef elsewhere fails with an
// error satisfying secretref.IsNamespaceError. Failures to get the Secret are
// a *CredentialsError, anything else is an invalid configuration.
func New(
	ctx context.Context,
	reader client.Reader,
	atelier *autoscalingv1alpha1.Atelier,
	controllerNamespace string,
	opts Options,
) (metrics.Source, error) {
	spec := atelier.Spec.Prometheus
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
