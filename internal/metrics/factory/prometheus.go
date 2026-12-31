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

package factory

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/secretref"
)

var prometheusBackend = Backend{
	Type: autoscalingv1alpha1.MetricsSourcePrometheus, Name: "Prometheus",
	DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/configuration.md#prometheusconfig",
	Fields: []Field{
		{Path: "spec.prometheus.url", Required: true, Help: "The address of Prometheus, or of something with the same API",
			Set: func(s *autoscalingv1alpha1.AtelierSpec) bool { return s.Prometheus.URL != "" }},
		{Path: "spec.prometheus.secretRef", Secret: true, Help: "The Secret with a username and password, or a token",
			Set: func(s *autoscalingv1alpha1.AtelierSpec) bool { return s.Prometheus.SecretRef != nil }},
		{Path: "spec.prometheus.clusterLabel", Help: "The label with the name of the cluster, if there are several in it",
			Set: func(s *autoscalingv1alpha1.AtelierSpec) bool { return s.Prometheus.ClusterLabel != "" }},
	},
	secretRef:       func(s *autoscalingv1alpha1.AtelierSpec) *corev1.SecretReference { return s.Prometheus.SecretRef },
	clusterLabel:    func(s *autoscalingv1alpha1.AtelierSpec) string { return s.Prometheus.ClusterLabel },
	validateCluster: metrics.ValidateCluster,
	create:          newPrometheus,
}

func newPrometheus(
	ctx context.Context, reader client.Reader, atelier *autoscalingv1alpha1.AtelierSpec, controllerNamespace string, opts Options,
) (metrics.Source, error) {
	spec := atelier.Prometheus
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
