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
	"errors"
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/datadog"
	"github.com/sartorproj/sartor/internal/safehttp"
	"github.com/sartorproj/sartor/internal/secretref"
)

// The keys of the Secret.
const (
	datadogAPIKey = "api-key"
	datadogAppKey = "app-key"
)

// datadogHTTP is shared, because a source is made for every analysis. It reaches only
// what is on the public internet, where all sites are.
var datadogHTTP = safehttp.NewClient(safehttp.Networks{}, nil, "sartor")

var datadogBackend = Backend{
	Type: autoscalingv1alpha1.MetricsSourceDatadog, Name: "Datadog",
	DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/datadog.md",
	Fields: []Field{
		{Path: "spec.metricsSource.datadog.site", Required: true, Help: "The site of the organization, such as datadoghq.eu",
			Set: func(s *autoscalingv1alpha1.AtelierSpec) bool { return datadogOf(s).Site != "" }},
		{Path: "spec.metricsSource.datadog.secretRef", Secret: true, Help: "The Secret with an api-key, and an app-key with the scope timeseries_query",
			Set: func(s *autoscalingv1alpha1.AtelierSpec) bool { return datadogOf(s).SecretRef != nil }},
		{Path: "spec.metricsSource.datadog.clusterTag", Help: "The tag with the name of the cluster, if the organization has several",
			Set: func(s *autoscalingv1alpha1.AtelierSpec) bool { return datadogOf(s).ClusterTag != "" }},
	},
	secretRef:       func(s *autoscalingv1alpha1.AtelierSpec) *corev1.SecretReference { return datadogOf(s).SecretRef },
	clusterLabel:    func(s *autoscalingv1alpha1.AtelierSpec) string { return datadogOf(s).ClusterTag },
	validateCluster: datadog.ValidateCluster,
	create:          newDatadog,
}

// datadogOf returns empty settings when there are none.
func datadogOf(s *autoscalingv1alpha1.AtelierSpec) *autoscalingv1alpha1.DatadogConfig {
	if s.MetricsSource == nil || s.MetricsSource.Datadog == nil {
		return &autoscalingv1alpha1.DatadogConfig{}
	}
	return s.MetricsSource.Datadog
}

func newDatadog(
	ctx context.Context, reader client.Reader, atelier *autoscalingv1alpha1.AtelierSpec, controllerNamespace string, _ Options,
) (metrics.Source, error) {
	spec := atelier.MetricsSource.Datadog
	if spec == nil {
		return nil, errors.New("metricsSource.datadog is required when metricsSource.type is datadog")
	}
	keys, err := datadogKeys(ctx, reader, spec, controllerNamespace)
	if err != nil {
		return nil, &CredentialsError{Err: err}
	}
	c, err := datadog.NewClient(datadogHTTP, datadog.Config{Site: spec.Site, Keys: keys, ClusterTag: spec.ClusterTag})
	if err != nil {
		return nil, fmt.Errorf("invalid metricsSource.datadog: %w", err)
	}
	return c, nil
}

func datadogKeys(ctx context.Context, reader client.Reader, spec *autoscalingv1alpha1.DatadogConfig, controllerNamespace string) (datadog.Keys, error) {
	if spec.SecretRef == nil {
		return datadog.EnvironmentKeys(os.LookupEnv, spec.Site)
	}
	secret, err := secretref.Get(ctx, reader, controllerNamespace, *spec.SecretRef)
	if err != nil {
		return datadog.Keys{}, err
	}
	for _, key := range []string{datadogAPIKey, datadogAppKey} {
		if len(secret.Data[key]) == 0 {
			return datadog.Keys{}, fmt.Errorf("the Secret %s has no key %s", spec.SecretRef.Name, key)
		}
	}
	return datadog.Keys{API: string(secret.Data[datadogAPIKey]), Application: string(secret.Data[datadogAppKey])}, nil
}
