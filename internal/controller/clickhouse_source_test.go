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

package controller

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
)

// fakeClickHouse answers the built-in queries for one container named app.
func fakeClickHouse(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.FormValue("query")
		switch {
		case strings.Contains(query, "cpu_p95"):
			if r.FormValue("param_workload") == "web" {
				_, _ = io.WriteString(w, `{"container":"app","cpu_p95":0.2,"cpu_p99":0.25,"mem_p95":268435456,"mem_p99":300000000,"oldest_sample":1700000000}`)
			}
		case strings.Contains(query, "k8s.deployment.desired"):
			_, _ = io.WriteString(w, `{"value":3}`)
		case strings.Contains(query, "{quantile:Float64}"):
			_, _ = io.WriteString(w, `{"container":"app","value":290000000}`)
		case strings.Contains(query, "short_lived_pods"):
			_, _ = io.WriteString(w, `{"last_rollout":null,"oldest_pod":null,"pods":4,"short_lived_pods":3}`)
		default:
			http.Error(w, "unexpected query", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func useClickHouse(a *autoscalingv1alpha1.Atelier, ch *autoscalingv1alpha1.ClickHouseConfig) {
	a.Spec.MetricsSource = &autoscalingv1alpha1.MetricsSourceConfig{Type: autoscalingv1alpha1.MetricsSourceClickHouse, ClickHouse: ch}
}

func TestTailoringReconcile_ClickHouse(t *testing.T) {
	objs := reconcileFixtures("")
	useClickHouse(objs[0].(*autoscalingv1alpha1.Atelier), &autoscalingv1alpha1.ClickHouseConfig{URL: fakeClickHouse(t).URL})
	c, _ := secretGetRecorder(t, objs...)
	r := &TailoringReconciler{Client: c, Scheme: c.Scheme(), ControllerNamespace: "sartor"}
	key := types.NamespacedName{Namespace: "example", Name: "web"}
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)

	tl := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, c.Get(t.Context(), key, tl))
	cond := meta.FindStatusCondition(tl.Status.Conditions, ConditionTypeAnalyzed)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status, cond.Message)
	require.NotNil(t, tl.Status.LastAnalysis)
	assert.EqualValues(t, 3, *tl.Status.LastAnalysis.Replicas)
	require.Len(t, tl.Status.LastAnalysis.Containers, 1)
	assert.Equal(t, "app", tl.Status.LastAnalysis.Containers[0].Name)
	require.NotNil(t, tl.Status.LastAnalysis.Confidence)
	reasons := map[string]string{}
	for _, reason := range tl.Status.LastAnalysis.Confidence.Reasons {
		reasons[reason.Code] = reason.Message
	}
	assert.Contains(t, reasons, autoscalingv1alpha1.ConfidenceShortLivedPods)
}

func TestTailoringReconcile_ClickHouseErrors(t *testing.T) {
	const url = "http://127.0.0.1:1"
	for name, tt := range map[string]struct {
		spec                    autoscalingv1alpha1.ClickHouseConfig
		wantReason, wantMessage string
	}{
		"missing Secret": {
			autoscalingv1alpha1.ClickHouseConfig{URL: url, SecretRef: &corev1.SecretReference{Name: "creds"}},
			"MetricsSourceConfigError", `failed to get ClickHouse secret: secrets "creds" not found`,
		},
		"Secret in another namespace": {
			autoscalingv1alpha1.ClickHouseConfig{URL: url, SecretRef: &corev1.SecretReference{Name: "creds", Namespace: "monitoring"}},
			ReasonSecretNamespaceNotAllowed, "failed to get ClickHouse secret: refusing to read Secret monitoring/creds: " +
				`secretRef.namespace must be empty or "sartor" (the controller namespace)`,
		},
		"invalid query": {
			autoscalingv1alpha1.ClickHouseConfig{URL: url, Queries: map[string]string{"replicas": "SELECT {{.Workload}}"}},
			"MetricsSourceClientError", `invalid ClickHouse query "replicas"`,
		},
		"query failure": {autoscalingv1alpha1.ClickHouseConfig{URL: url}, "MetricsQueryError", "ClickHouse query containerUsage failed"},
	} {
		t.Run(name, func(t *testing.T) {
			objs := reconcileFixtures("")
			useClickHouse(objs[0].(*autoscalingv1alpha1.Atelier), &tt.spec)
			c, _ := secretGetRecorder(t, objs...)
			r := &TailoringReconciler{Client: c, Scheme: c.Scheme(), ControllerNamespace: "sartor"}
			key := types.NamespacedName{Namespace: "example", Name: "web"}
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			require.NoError(t, err)

			tl := &autoscalingv1alpha1.Tailoring{}
			require.NoError(t, c.Get(t.Context(), key, tl))
			cond := meta.FindStatusCondition(tl.Status.Conditions, ConditionTypeAnalyzed)
			require.NotNil(t, cond)
			assert.Equal(t, tt.wantReason, cond.Reason)
			assert.Contains(t, cond.Message, tt.wantMessage)
		})
	}
}

// TestAtelierReconcile_MetricsSource switches the backend from Prometheus to
// ClickHouse and back, and checks that the status only describes the one in use.
func TestAtelierReconcile_MetricsSource(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"1"]}]}}`)
	}))
	t.Cleanup(prom.Close)
	atelier := &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: prom.URL}},
	}
	c, _ := secretGetRecorder(t, atelier)
	r := &AtelierReconciler{Client: c, Scheme: c.Scheme(), ControllerNamespace: "sartor"}
	key := types.NamespacedName{Name: "default"}
	reconcile := func(mutate func(*autoscalingv1alpha1.Atelier)) *autoscalingv1alpha1.Atelier {
		t.Helper()
		got := &autoscalingv1alpha1.Atelier{}
		require.NoError(t, c.Get(t.Context(), key, got))
		mutate(got)
		require.NoError(t, c.Update(t.Context(), got))
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
		require.NoError(t, c.Get(t.Context(), key, got))
		assert.NotNil(t, got.Status.LastMetricsSourceCheck)
		return got
	}
	condition := func(a *autoscalingv1alpha1.Atelier, conditionType string) (metav1.ConditionStatus, string, string) {
		t.Helper()
		cond := meta.FindStatusCondition(a.Status.Conditions, conditionType)
		require.NotNil(t, cond, conditionType)
		return cond.Status, cond.Reason, cond.Message
	}

	checkPrometheus := func(got *autoscalingv1alpha1.Atelier) {
		t.Helper()
		assert.Equal(t, autoscalingv1alpha1.MetricsSourcePrometheus, got.Status.MetricsSourceType)
		assert.True(t, got.Status.MetricsSourceConnected)
		assert.True(t, got.Status.PrometheusConnected)
		assert.NotNil(t, got.Status.LastPrometheusCheck)
		for _, conditionType := range []string{engine.ConditionTypeMetricsSourceConnected, engine.ConditionTypePrometheusConnected} {
			status, reason, message := condition(got, conditionType)
			assert.Equal(t, metav1.ConditionTrue, status)
			assert.Equal(t, "Connected", reason)
			assert.Equal(t, "Prometheus connection successful", message)
		}
	}
	checkPrometheus(reconcile(func(*autoscalingv1alpha1.Atelier) {}))

	got := reconcile(func(a *autoscalingv1alpha1.Atelier) {
		// The Prometheus settings may stay; their Secret no longer matters.
		a.Spec.Prometheus.SecretRef = &corev1.SecretReference{Name: "creds", Namespace: "monitoring"}
		useClickHouse(a, &autoscalingv1alpha1.ClickHouseConfig{URL: fakeClickHouse(t).URL})
	})
	assert.Equal(t, autoscalingv1alpha1.MetricsSourceClickHouse, got.Status.MetricsSourceType)
	assert.True(t, got.Status.MetricsSourceConnected)
	assert.False(t, got.Status.PrometheusConnected)
	assert.Nil(t, got.Status.LastPrometheusCheck)
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, engine.ConditionTypePrometheusConnected))
	_, _, message := condition(got, engine.ConditionTypeMetricsSourceConnected)
	assert.Equal(t, "ClickHouse connection successful", message)
	status, _, _ := condition(got, engine.ConditionTypeSecretRefsValid)
	assert.Equal(t, metav1.ConditionTrue, status)

	got = reconcile(func(a *autoscalingv1alpha1.Atelier) { a.Spec.MetricsSource.ClickHouse.URL = "http://127.0.0.1:1" })
	assert.False(t, got.Status.MetricsSourceConnected)
	status, reason, message := condition(got, engine.ConditionTypeMetricsSourceConnected)
	assert.Equal(t, metav1.ConditionFalse, status)
	assert.Equal(t, "ConnectionFailed", reason)
	assert.Contains(t, message, "Failed to connect to ClickHouse: ")

	got = reconcile(func(a *autoscalingv1alpha1.Atelier) {
		a.Spec.MetricsSource.ClickHouse.SecretRef = &corev1.SecretReference{Name: "creds", Namespace: "monitoring"}
	})
	for _, conditionType := range []string{engine.ConditionTypeMetricsSourceConnected, engine.ConditionTypeSecretRefsValid} {
		status, reason, _ = condition(got, conditionType)
		assert.Equal(t, metav1.ConditionFalse, status)
		assert.Equal(t, ReasonSecretNamespaceNotAllowed, reason)
	}

	checkPrometheus(reconcile(func(a *autoscalingv1alpha1.Atelier) {
		a.Spec.MetricsSource, a.Spec.Prometheus.SecretRef = nil, nil
	}))
}

// TestEnvtest_MetricsSourceValidation checks the CRD's rules and defaults.
func TestEnvtest_MetricsSourceValidation(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; envtest binaries unavailable")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: unitScheme(t)})
	require.NoError(t, err)

	type object = map[string]any
	prometheus := object{"url": "http://prometheus:9090"}
	clickHouse := func(more object) object {
		out := object{"url": "http://clickhouse:8123"}
		for k, v := range more {
			out[k] = v
		}
		return object{"type": "clickhouse", "clickhouse": out}
	}
	for name, tt := range map[string]struct {
		spec    object
		wantErr string
	}{
		"prometheus only":                     {object{"prometheus": prometheus}, ""},
		"clickhouse only":                     {object{"metricsSource": clickHouse(nil)}, ""},
		"both":                                {object{"prometheus": prometheus, "metricsSource": clickHouse(nil)}, ""},
		"type prometheus":                     {object{"prometheus": prometheus, "metricsSource": object{"type": "prometheus"}}, ""},
		"no source":                           {object{}, "prometheus is required unless metricsSource.type is clickhouse"},
		"type prometheus without prometheus":  {object{"metricsSource": object{"type": "prometheus"}}, "prometheus is required unless"},
		"type clickhouse without its setting": {object{"metricsSource": object{"type": "clickhouse"}}, "clickhouse is required when type is clickhouse"},
		"datadog only":                        {object{"metricsSource": object{"type": "datadog", "datadog": object{"site": "datadoghq.eu"}}}, ""},
		"type datadog without its setting":    {object{"metricsSource": object{"type": "datadog"}}, "datadog is required when type is datadog"},
		"unknown site":                        {object{"metricsSource": object{"type": "datadog", "datadog": object{"site": "example.com"}}}, "Unsupported value"},
		"invalid cluster tag":                 {object{"metricsSource": object{"type": "datadog", "datadog": object{"site": "datadoghq.eu", "clusterTag": "a}*"}}}, "clusterTag"},
		"prometheus without URL":              {object{"prometheus": object{}}, "spec.prometheus.url"},
		"unknown type":                        {object{"prometheus": prometheus, "metricsSource": object{"type": "graphite"}}, "Unsupported value"},
		"native protocol":                     {object{"metricsSource": clickHouse(object{"url": "tcp://clickhouse:9000"})}, "metricsSource.clickhouse.url"},
		"unknown preset":                      {object{"metricsSource": clickHouse(object{"preset": "graphite"})}, "Unsupported value"},
		"invalid database":                    {object{"metricsSource": clickHouse(object{"database": "a.b"})}, "metricsSource.clickhouse.database"},
		"invalid table":                       {object{"metricsSource": clickHouse(object{"tables": object{"sum": "a b"}})}, "tables.sum"},
		"invalid attribute":                   {object{"metricsSource": clickHouse(object{"clusterAttribute": "a'b"})}, "clusterAttribute"},
		"time limit in days":                  {object{"metricsSource": clickHouse(object{"maxExecutionTime": "1d"})}, "must be a duration in hours, minutes and seconds"},
	} {
		t.Run(name, func(t *testing.T) {
			tt.spec["gitProvider"] = object{"type": "github", "secretRef": object{"name": "git"}}
			u := &unstructured.Unstructured{Object: object{"metadata": object{"generateName": "atelier-"}, "spec": tt.spec}}
			u.SetGroupVersionKind(autoscalingv1alpha1.GroupVersion.WithKind("Atelier"))
			err := c.Create(context.Background(), u)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			// The controller's own types round-trip: an update must not add an
			// empty prometheus.
			got := &autoscalingv1alpha1.Atelier{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(u), got))
			got.Labels = map[string]string{"updated": "true"}
			require.NoError(t, c.Update(context.Background(), got))
			if got.Spec.MetricsSourceType() == autoscalingv1alpha1.MetricsSourceClickHouse {
				ch := got.Spec.MetricsSource.ClickHouse
				assert.Equal(t, autoscalingv1alpha1.ClickHousePresetOTel, ch.Preset)
				assert.Equal(t, new(autoscalingv1alpha1.Duration("30s")), ch.MaxExecutionTime)
			}
		})
	}
}
