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
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
)

// suites has what each backend needs for the tests that are the same for all of them.
var suites = map[autoscalingv1alpha1.MetricsSourceType]struct {
	empty   http.HandlerFunc
	atelier func(url string, ref *corev1.SecretReference) *autoscalingv1alpha1.Atelier
}{
	autoscalingv1alpha1.MetricsSourcePrometheus: {
		empty: func(w http.ResponseWriter, r *http.Request) {
			kind := "matrix"
			if strings.HasSuffix(r.URL.Path, "/query") {
				kind = "vector"
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":%q,"result":[]}}`, kind)
		},
		atelier: func(url string, ref *corev1.SecretReference) *autoscalingv1alpha1.Atelier {
			return atelier(func(p *autoscalingv1alpha1.PrometheusConfig) { p.URL, p.SecretRef = url, ref })
		},
	},
	autoscalingv1alpha1.MetricsSourceClickHouse: {
		empty: func(http.ResponseWriter, *http.Request) {},
		atelier: func(url string, ref *corev1.SecretReference) *autoscalingv1alpha1.Atelier {
			return clickHouseAtelier(&autoscalingv1alpha1.ClickHouseConfig{URL: url, SecretRef: ref})
		},
	},
	autoscalingv1alpha1.MetricsSourceDatadog: {
		empty: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"type":"timeseries_response","attributes":{"series":[],"times":[],"values":[]}}}`))
		},
		atelier: datadogAtelier,
	},
}

func TestBackends(t *testing.T) {
	types := make([]autoscalingv1alpha1.MetricsSourceType, 0, len(suites))
	for _, b := range Backends() {
		types = append(types, b.Type)
		assert.NotEmpty(t, b.Name)
		assert.Contains(t, b.DocsURL, "https://")
		require.NotEmpty(t, b.Fields)
		for _, f := range b.Fields {
			assert.NotEmpty(t, f.Help, f.Path)
			assert.False(t, f.Set(&autoscalingv1alpha1.AtelierSpec{}), f.Path)
		}
		t.Run(b.Name, func(t *testing.T) {
			suite := suites[b.Type]
			full := suite.atelier("http://metrics.example.com", &corev1.SecretReference{Name: "creds"})
			assert.Same(t, b, backendOf(full))
			assert.Equal(t, b.Name, DisplayName(full))
			for _, f := range b.Fields {
				if f.Required || f.Secret {
					assert.True(t, f.Set(&full.Spec), f.Path)
				}
			}
			metricstest.RunSource(t, metricstest.SourceCase{
				Workload: metrics.Workload{Kind: metrics.KindDeployment, Name: "web"}, Empty: suite.empty, Secrets: []string{"hunter2"},
				New: func(t *testing.T, url string) metrics.Source {
					creds := reader(secret(controllerNS, map[string]string{
						"username": "reader", "password": "hunter2", "api-key": "hunter2-api", "app-key": "hunter2-app",
					}))
					source, err := New(t.Context(), creds, suite.atelier(url, &corev1.SecretReference{Name: "creds"}), controllerNS, Options{})
					require.NoError(t, err)
					return source
				},
			})
		})
	}
	assert.ElementsMatch(t, slices.Collect(maps.Keys(suites)), types)
}

func TestNew_UnknownBackend(t *testing.T) {
	a := &autoscalingv1alpha1.Atelier{}
	a.Spec.MetricsSource = &autoscalingv1alpha1.MetricsSourceConfig{Type: "graphite"}
	_, err := New(t.Context(), reader(), a, controllerNS, Options{})
	require.EqualError(t, err, `unsupported metricsSource.type "graphite"`)
	assert.Equal(t, "Prometheus", DisplayName(a))
	assert.Nil(t, SecretRef(a))
	assert.Empty(t, ClusterLabel(a))
}
