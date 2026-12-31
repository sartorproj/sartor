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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
)

// MetricsSourceType is the kind of backend usage metrics are read from.
// +kubebuilder:validation:Enum=prometheus;clickhouse;datadog
type MetricsSourceType string

const (
	// MetricsSourcePrometheus reads spec.prometheus.
	MetricsSourcePrometheus MetricsSourceType = "prometheus"
	// MetricsSourceClickHouse reads spec.metricsSource.clickhouse.
	MetricsSourceClickHouse MetricsSourceType = "clickhouse"
	// MetricsSourceDatadog reads spec.metricsSource.datadog.
	MetricsSourceDatadog MetricsSourceType = "datadog"
)

// MetricsSourceConfig selects the backend usage metrics are read from.
// +kubebuilder:validation:XValidation:rule="self.type != 'clickhouse' || has(self.clickhouse)",message="clickhouse is required when type is clickhouse"
// +kubebuilder:validation:XValidation:rule="self.type != 'datadog' || has(self.datadog)",message="datadog is required when type is datadog"
type MetricsSourceConfig struct {
	// Type is the backend: prometheus reads spec.prometheus, clickhouse and
	// datadog read the settings with their name below.
	// +kubebuilder:validation:Required
	Type MetricsSourceType `json:"type"`

	// ClickHouse defines the ClickHouse connection and queries. Required when
	// type is clickhouse.
	// +optional
	ClickHouse *ClickHouseConfig `json:"clickhouse,omitempty"`

	// Datadog defines where in Datadog the metrics are. Required when type is
	// datadog.
	// +optional
	Datadog *DatadogConfig `json:"datadog,omitempty"`
}

// DatadogConfig defines how usage metrics are read from Datadog.
type DatadogConfig struct {
	// Site is where the organization is, as in the address of Datadog.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=datadoghq.com;us3.datadoghq.com;us5.datadoghq.com;datadoghq.eu;ap1.datadoghq.com;ap2.datadoghq.com;uk1.datadoghq.com;ddog-gov.com;us2.ddog-gov.com
	Site string `json:"site"`

	// SecretRef references a Secret with the keys 'api-key' and 'app-key'. It
	// is only read from the namespace Sartor runs in. The application key only
	// needs the scope timeseries_query. Without it, the keys in the environment
	// of Sartor are used, if they are for the same site.
	// +optional
	SecretRef *corev1.SecretReference `json:"secretRef,omitempty"`

	// ClusterTag is the tag that identifies a workload's cluster, usually
	// "kube_cluster_name". When set, every query matches it against the
	// Tailoring's spec.target.cluster. It is required when the organization has
	// the metrics of several clusters.
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9_./-]*$`
	// +kubebuilder:validation:MaxLength=100
	// +optional
	ClusterTag string `json:"clusterTag,omitempty"`
}

// ClickHousePreset names a set of built-in queries.
// +kubebuilder:validation:Enum=otel;prometheus-names;signoz
type ClickHousePreset string

const (
	// ClickHousePresetOTel reads the metrics of the OpenTelemetry collector's
	// kubeletstats and k8s_cluster receivers.
	ClickHousePresetOTel ClickHousePreset = "otel"
	// ClickHousePresetPrometheusNames reads cAdvisor and kube-state-metrics
	// metrics scraped by the collector's prometheus receiver.
	ClickHousePresetPrometheusNames ClickHousePreset = "prometheus-names"
	// ClickHousePresetSigNoz reads the metrics of the otel preset from the
	// tables of SigNoz.
	ClickHousePresetSigNoz ClickHousePreset = "signoz"
)

// ClickHouseConfig defines how usage metrics are read from ClickHouse.
type ClickHouseConfig struct {
	// URL is the address of ClickHouse's HTTP interface. It must not contain
	// credentials; use secretRef.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^https?://`
	URL string `json:"url"`

	// Database holds the metrics tables. Defaults to "default", or to
	// "signoz_metrics" with the preset signoz.
	// +kubebuilder:validation:Pattern=`^[a-zA-Z_][a-zA-Z0-9_]*$`
	// +optional
	Database string `json:"database,omitempty"`

	// SecretRef references a Secret with the keys 'username' and 'password'.
	// It is only read from the namespace Sartor runs in. Use a ClickHouse user
	// that can only read the metrics tables: whoever can edit this resource
	// controls the SQL it runs.
	// +optional
	SecretRef *corev1.SecretReference `json:"secretRef,omitempty"`

	// InsecureSkipVerify skips TLS certificate verification.
	// +optional
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`

	// Preset selects the built-in queries: otel for the metrics of the
	// OpenTelemetry collector's kubeletstats and k8s_cluster receivers,
	// prometheus-names for cAdvisor and kube-state-metrics metrics scraped by
	// its prometheus receiver, signoz for the metrics of otel in the tables of
	// SigNoz.
	// +kubebuilder:default=otel
	// +optional
	Preset ClickHousePreset `json:"preset,omitempty"`

	// Tables overrides the names of the metrics tables.
	// +optional
	Tables *ClickHouseTables `json:"tables,omitempty"`

	// ClusterAttribute is the resource or data point attribute that identifies
	// a workload's cluster (for example "k8s.cluster.name"). When set, every
	// query matches it against the Tailoring's spec.target.cluster.
	// +kubebuilder:validation:Pattern=`^[a-zA-Z_][a-zA-Z0-9_./-]*$`
	// +optional
	ClusterAttribute string `json:"clusterAttribute,omitempty"`

	// Queries replaces built-in queries by name with SQL templates. See the
	// configuration reference for the names, the columns each must return and
	// the parameters it can use.
	// +optional
	Queries map[string]string `json:"queries,omitempty"`

	// MaxExecutionTime is the time limit of a query on the server.
	// +kubebuilder:default="30s"
	// +optional
	MaxExecutionTime *Duration `json:"maxExecutionTime,omitempty"`
}

// ClickHouseTables names the tables of the OpenTelemetry ClickHouse exporter
// or, for the preset signoz, those of SigNoz.
type ClickHouseTables struct {
	// Gauge is the gauge metrics table. Defaults to "otel_metrics_gauge".
	// +kubebuilder:validation:Pattern=`^[a-zA-Z_][a-zA-Z0-9_]*$`
	// +optional
	Gauge string `json:"gauge,omitempty"`

	// Sum is the sum metrics table. Defaults to "otel_metrics_sum".
	// +kubebuilder:validation:Pattern=`^[a-zA-Z_][a-zA-Z0-9_]*$`
	// +optional
	Sum string `json:"sum,omitempty"`

	// Samples is SigNoz's table of samples. Defaults to
	// "distributed_samples_v4".
	// +kubebuilder:validation:Pattern=`^[a-zA-Z_][a-zA-Z0-9_]*$`
	// +optional
	Samples string `json:"samples,omitempty"`

	// TimeSeries is SigNoz's table of series and their attributes. Defaults to
	// "distributed_time_series_v4".
	// +kubebuilder:validation:Pattern=`^[a-zA-Z_][a-zA-Z0-9_]*$`
	// +optional
	TimeSeries string `json:"timeSeries,omitempty"`
}

// MetricsSourceType returns the backend usage metrics are read from:
// Prometheus unless metricsSource selects another one.
func (s *AtelierSpec) MetricsSourceType() MetricsSourceType {
	if s.MetricsSource == nil || s.MetricsSource.Type == "" {
		return MetricsSourcePrometheus
	}
	return s.MetricsSource.Type
}
