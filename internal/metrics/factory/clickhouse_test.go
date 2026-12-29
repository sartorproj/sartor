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
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/secretref"
)

func clickHouseAtelier(spec *autoscalingv1alpha1.ClickHouseConfig) *autoscalingv1alpha1.Atelier {
	return &autoscalingv1alpha1.Atelier{Spec: autoscalingv1alpha1.AtelierSpec{
		MetricsSource: &autoscalingv1alpha1.MetricsSourceConfig{
			Type: autoscalingv1alpha1.MetricsSourceClickHouse, ClickHouse: spec,
		},
		// Not used, and must not be.
		Prometheus: autoscalingv1alpha1.PrometheusConfig{
			URL: "http://127.0.0.1:1", ClusterLabel: "cluster", SecretRef: &corev1.SecretReference{Name: "absent"},
		},
	}}
}

func TestNew_ClickHouse(t *testing.T) {
	var got *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, r.ParseMultipartForm(1<<20))
		got = r
		_, _ = io.WriteString(w, `{"value":2}`)
	}))
	defer server.Close()

	a := clickHouseAtelier(&autoscalingv1alpha1.ClickHouseConfig{
		URL:              server.URL,
		Database:         "metrics",
		Tables:           &autoscalingv1alpha1.ClickHouseTables{Gauge: "my_gauge"},
		Preset:           autoscalingv1alpha1.ClickHousePresetPrometheusNames,
		ClusterAttribute: "k8s.cluster.name",
		SecretRef:        &corev1.SecretReference{Name: "creds"},
		MaxExecutionTime: autoscalingv1alpha1.NewDuration(7 * time.Second),
	})
	src, err := New(context.Background(), reader(secret(controllerNS, map[string]string{"username": "reader", "password": "pass"})), a, controllerNS, Options{})
	require.NoError(t, err)
	assert.Nil(t, got, "New must not contact the backend")

	n, err := src.GetReplicas(context.Background(), "apps", metrics.Workload{Kind: metrics.KindDeployment, Name: "example-api", Cluster: "cluster-a"})
	require.NoError(t, err)
	assert.EqualValues(t, 2, *n)
	user, password, _ := got.BasicAuth()
	assert.Equal(t, "reader:pass", user+":"+password)
	assert.Equal(t, "7", got.URL.Query().Get("max_execution_time"))
	assert.Contains(t, got.FormValue("query"), "FROM metrics.my_gauge")
	assert.Contains(t, got.FormValue("query"), "kube_deployment_spec_replicas")
	assert.Equal(t, "k8s.cluster.name", got.FormValue("param_clusterAttribute"))
	assert.Equal(t, "cluster-a", got.FormValue("param_cluster"))

	a.Spec.MetricsSource.ClickHouse.Queries = map[string]string{"replicas": "SELECT 1 AS value"}
	src, err = New(context.Background(), reader(secret(controllerNS, map[string]string{"username": "reader"})), a, controllerNS, Options{})
	require.NoError(t, err)
	_, err = src.GetReplicas(context.Background(), "apps", metrics.Workload{Kind: metrics.KindDeployment, Name: "example-api", Cluster: "cluster-a"})
	require.NoError(t, err)
	assert.Equal(t, "SELECT 1 AS value\nFORMAT JSONEachRow", got.FormValue("query"))

	a.Spec.MetricsSource.ClickHouse = &autoscalingv1alpha1.ClickHouseConfig{
		URL:    server.URL,
		Preset: autoscalingv1alpha1.ClickHousePresetSigNoz,
		Tables: &autoscalingv1alpha1.ClickHouseTables{Samples: "my_samples", TimeSeries: "my_series"},
	}
	src, err = New(context.Background(), reader(), a, controllerNS, Options{})
	require.NoError(t, err)
	_, err = src.GetReplicas(context.Background(), "apps", metrics.Workload{Kind: metrics.KindDeployment, Name: "example-api"})
	require.NoError(t, err)
	assert.Contains(t, got.FormValue("query"), "FROM signoz_metrics.my_samples")
	assert.Contains(t, got.FormValue("query"), "FROM signoz_metrics.my_series")
}

func TestNew_ClickHouseErrors(t *testing.T) {
	const url = "http://clickhouse:8123"
	ref := func(namespace string) *autoscalingv1alpha1.ClickHouseConfig {
		return &autoscalingv1alpha1.ClickHouseConfig{URL: url, SecretRef: &corev1.SecretReference{Name: "creds", Namespace: namespace}}
	}
	for name, tc := range map[string]struct {
		spec         *autoscalingv1alpha1.ClickHouseConfig
		controllerNS string
		opts         Options
		credentials  bool
		is           func(error) bool
		contains     string
	}{
		"no settings":     {spec: nil, contains: "metricsSource.clickhouse is required"},
		"invalid setting": {spec: &autoscalingv1alpha1.ClickHouseConfig{URL: "tcp://clickhouse:9000"}, contains: "invalid ClickHouse URL"},
		"unreadable time limit": {
			spec:     &autoscalingv1alpha1.ClickHouseConfig{URL: "http://clickhouse:8123", MaxExecutionTime: new(autoscalingv1alpha1.Duration("1d"))},
			contains: "invalid metricsSource.clickhouse.maxExecutionTime",
		},
		"missing Secret": {spec: ref("absent"), controllerNS: "absent", credentials: true, is: apierrors.IsNotFound},
		"Secret without username": {
			spec: ref(""), controllerNS: controllerNS, credentials: true, contains: "the Secret creds has no key username",
		},
		"other namespace": {spec: ref("monitoring"), controllerNS: controllerNS, credentials: true, is: secretref.IsNamespaceError},
		"other namespace, though allowed for Prometheus": {
			spec: ref("monitoring"), controllerNS: controllerNS, opts: Options{AllowAnySecretNamespace: true},
			credentials: true, is: secretref.IsNamespaceError,
		},
		"unknown controller namespace": {
			spec: ref(controllerNS), opts: Options{AllowAnySecretNamespace: true}, credentials: true, is: secretref.IsNamespaceError,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := reader(secret(controllerNS, map[string]string{"token": "x"}), secret("monitoring", map[string]string{"username": "x"}))
			src, err := New(context.Background(), c, clickHouseAtelier(tc.spec), tc.controllerNS, tc.opts)
			require.Error(t, err)
			assert.Nil(t, src)
			assert.Equal(t, tc.credentials, IsCredentialsError(err))
			assert.ErrorContains(t, err, tc.contains)
			if tc.is != nil {
				assert.True(t, tc.is(err), "unexpected error %v", err)
			}
		})
	}
}

func TestSelectedSource(t *testing.T) {
	promRef, chRef := &corev1.SecretReference{Name: "prom"}, &corev1.SecretReference{Name: "ch"}
	a := &autoscalingv1alpha1.Atelier{Spec: autoscalingv1alpha1.AtelierSpec{
		Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: "http://prometheus:9090", ClusterLabel: "cluster", SecretRef: promRef},
	}}
	clickHouse := &autoscalingv1alpha1.ClickHouseConfig{URL: "http://clickhouse:8123", SecretRef: chRef}

	for _, source := range []*autoscalingv1alpha1.MetricsSourceConfig{
		nil,
		{Type: autoscalingv1alpha1.MetricsSourcePrometheus, ClickHouse: clickHouse},
	} {
		a.Spec.MetricsSource = source
		assert.Equal(t, "Prometheus", DisplayName(a))
		assert.Same(t, promRef, SecretRef(a))
		assert.NoError(t, ValidateCluster(a, "cluster-a"))
		assert.ErrorContains(t, ValidateCluster(a, ""), "prometheus.clusterLabel (cluster)")
	}

	a.Spec.MetricsSource = &autoscalingv1alpha1.MetricsSourceConfig{Type: autoscalingv1alpha1.MetricsSourceClickHouse, ClickHouse: clickHouse}
	assert.Equal(t, "ClickHouse", DisplayName(a))
	assert.Same(t, chRef, SecretRef(a))
	assert.NoError(t, ValidateCluster(a, ""))
	assert.ErrorContains(t, ValidateCluster(a, "cluster-a"), "metricsSource.clickhouse.clusterAttribute")
	a.Spec.MetricsSource.ClickHouse = nil
	assert.Nil(t, SecretRef(a))
	assert.NoError(t, ValidateCluster(a, ""))

	a.Spec.MetricsSource.Type = "graphite"
	_, err := New(context.Background(), reader(), a, controllerNS, Options{})
	assert.EqualError(t, err, `unsupported metricsSource.type "graphite"`)
}
