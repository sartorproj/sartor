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

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
	"github.com/sartorproj/sartor/internal/secretref"
)

var clickHouseBackend = Backend{
	Type: autoscalingv1alpha1.MetricsSourceClickHouse, Name: "ClickHouse",
	DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/configuration.md#clickhouse",
	Fields: []Field{
		{Path: "spec.metricsSource.clickhouse.url", Required: true, Help: "The address of the HTTP interface of ClickHouse",
			Set: func(s *autoscalingv1alpha1.AtelierSpec) bool { return clickHouseOf(s).URL != "" }},
		{Path: "spec.metricsSource.clickhouse.secretRef", Secret: true, Help: "The Secret with a username and password",
			Set: func(s *autoscalingv1alpha1.AtelierSpec) bool { return clickHouseOf(s).SecretRef != nil }},
		{Path: "spec.metricsSource.clickhouse.clusterAttribute", Help: "The attribute with the name of the cluster, if there are several in it",
			Set: func(s *autoscalingv1alpha1.AtelierSpec) bool { return clickHouseOf(s).ClusterAttribute != "" }},
	},
	secretRef:       func(s *autoscalingv1alpha1.AtelierSpec) *corev1.SecretReference { return clickHouseOf(s).SecretRef },
	clusterLabel:    func(s *autoscalingv1alpha1.AtelierSpec) string { return clickHouseOf(s).ClusterAttribute },
	validateCluster: metrics.ValidateClusterAttribute,
	create:          newClickHouse,
}

// clickHouseOf returns empty settings when there are none.
func clickHouseOf(s *autoscalingv1alpha1.AtelierSpec) *autoscalingv1alpha1.ClickHouseConfig {
	if s.MetricsSource == nil || s.MetricsSource.ClickHouse == nil {
		return &autoscalingv1alpha1.ClickHouseConfig{}
	}
	return s.MetricsSource.ClickHouse
}

func newClickHouse(
	ctx context.Context, reader client.Reader, atelier *autoscalingv1alpha1.AtelierSpec, controllerNamespace string, _ Options,
) (metrics.Source, error) {
	spec := atelier.MetricsSource.ClickHouse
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
