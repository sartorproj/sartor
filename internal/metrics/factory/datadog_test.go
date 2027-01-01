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
	"net/http"
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics/datadog"
	"github.com/sartorproj/sartor/internal/safehttp"
	"github.com/sartorproj/sartor/internal/secretref"
)

// elsewhere sends requests to an address on this machine. A site can't be one.
type elsewhere struct{ url string }

func (e *elsewhere) RoundTrip(r *http.Request) (*http.Response, error) {
	to, err := url.Parse(e.url)
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = to.Scheme, to.Host
	return http.DefaultTransport.RoundTrip(r)
}

var datadogServer = &elsewhere{}

func TestMain(m *testing.M) {
	datadogHTTP = safehttp.NewClientVia(datadogServer, "sartor/test")
	os.Exit(m.Run())
}

func datadogAtelier(address string, ref *corev1.SecretReference) *autoscalingv1alpha1.Atelier {
	datadogServer.url = address
	return &autoscalingv1alpha1.Atelier{Spec: autoscalingv1alpha1.AtelierSpec{
		MetricsSource: &autoscalingv1alpha1.MetricsSourceConfig{
			Type: autoscalingv1alpha1.MetricsSourceDatadog, Datadog: &autoscalingv1alpha1.DatadogConfig{Site: "datadoghq.eu", SecretRef: ref},
		},
	}}
}

func TestNew_Datadog(t *testing.T) {
	for _, name := range []string{"SARTOR_DATADOG_SITE", "SARTOR_DATADOG_API_KEY", "SARTOR_DATADOG_APP_KEY"} {
		t.Setenv(name, "")
	}
	ref := &corev1.SecretReference{Name: "creds"}
	keys := map[string]string{"api-key": "hunter2-api", "app-key": "hunter2-app\n"}

	a := datadogAtelier("", ref)
	_, err := New(t.Context(), reader(secret(controllerNS, keys)), a, controllerNS, Options{})
	require.ErrorContains(t, err, "invalid metricsSource.datadog")
	assert.NotContains(t, err.Error(), "hunter2")
	keys["app-key"] = "hunter2-app"
	source, err := New(t.Context(), reader(secret(controllerNS, keys)), a, controllerNS, Options{})
	require.NoError(t, err)
	assert.IsType(t, &datadog.Client{}, source)
	assert.Same(t, ref, SecretRef(a))
	assert.Empty(t, ClusterLabel(a))
	require.Error(t, ValidateCluster(a, "one"))
	a.Spec.MetricsSource.Datadog.ClusterTag = "kube_cluster_name"
	assert.Equal(t, "kube_cluster_name", ClusterLabel(a))
	require.NoError(t, ValidateCluster(a, "one"))
	require.Error(t, ValidateCluster(a, ""))

	delete(keys, "app-key")
	_, err = New(t.Context(), reader(secret(controllerNS, keys)), a, controllerNS, Options{})
	require.EqualError(t, err, "the Secret creds has no key app-key")
	assert.True(t, IsCredentialsError(err))
	_, err = New(t.Context(), reader(), a, controllerNS, Options{})
	assert.True(t, IsCredentialsError(err))
	a.Spec.MetricsSource.Datadog.SecretRef = &corev1.SecretReference{Name: "creds", Namespace: "elsewhere"}
	_, err = New(t.Context(), reader(), a, controllerNS, Options{AllowAnySecretNamespace: true})
	assert.True(t, secretref.IsNamespaceError(err))

	a.Spec.MetricsSource.Datadog.SecretRef = nil
	_, err = New(t.Context(), reader(), a, controllerNS, Options{})
	require.ErrorIs(t, err, datadog.ErrNoKeys)
	assert.True(t, IsCredentialsError(err))
	t.Setenv("SARTOR_DATADOG_SITE", "datadoghq.eu")
	t.Setenv("SARTOR_DATADOG_API_KEY", "hunter2-api")
	t.Setenv("SARTOR_DATADOG_APP_KEY", "hunter2-app")
	_, err = New(t.Context(), reader(), a, controllerNS, Options{})
	require.NoError(t, err)
	a.Spec.MetricsSource.Datadog.Site = "datadoghq.com"
	_, err = New(t.Context(), reader(), a, controllerNS, Options{})
	assert.True(t, IsCredentialsError(err))
	assert.NotContains(t, err.Error(), "hunter2")

	a.Spec.MetricsSource.Datadog = nil
	_, err = New(t.Context(), reader(), a, controllerNS, Options{})
	require.ErrorContains(t, err, "metricsSource.datadog is required")
}

// The list in the custom resource definition has to be that of the client.
func TestDatadog_Sites(t *testing.T) {
	crd, err := os.ReadFile("../../../config/crd/bases/autoscaling.sartorproj.io_ateliers.yaml")
	require.NoError(t, err)
	for _, site := range datadog.Sites {
		assert.Contains(t, string(crd), "- "+site+"\n")
	}
}
