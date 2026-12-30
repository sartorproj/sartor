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

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/service"
)

func mustFleetQuery(t *testing.T, raw string) service.FleetQuery {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/?"+raw, nil)
	q, err := parseFleetQuery(r.URL.Query())
	require.NoError(t, err)
	return q
}

func TestParseFleetQuery(t *testing.T) {
	q := mustFleetQuery(t, "")
	assert.Equal(t, service.FleetScopeManaged, q.Scope)
	assert.Equal(t, service.FleetWindow{Length: 168 * time.Hour, Step: time.Hour}, q.Window)
	assert.Nil(t, q.Clusters)
	q = mustFleetQuery(t, "scope=all&window=720h&cluster=east,west&namespace=apps&namespace=tools&unknown=1")
	assert.Equal(t, service.FleetScopeAll, q.Scope)
	assert.Equal(t, service.FleetWindow{Length: 720 * time.Hour, Step: 4 * time.Hour}, q.Window)
	assert.Equal(t, map[string]bool{"east": true, "west": true}, q.Clusters)
	assert.Equal(t, map[string]bool{"apps": true, "tools": true}, q.Namespaces)

	for raw, want := range map[string]string{
		"window=24h":              "must be 168h, 336h or 720h",
		"window=7d":               "must be 168h, 336h or 720h",
		"window=168h&window=336h": "window must be given at most once",
		"scope=some":              "must be managed or all",
		"namespace=Apps":          "invalid namespace",
	} {
		_, err := parseFleetQuery(httptest.NewRequest(http.MethodGet, "/?"+raw, nil).URL.Query())
		assert.ErrorContains(t, err, want, raw)
	}
}

func TestHandler_GetFleet(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[%s,"2147483648"]]}]}}`, r.FormValue("end"))
	}))
	defer prom.Close()
	atelier := &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: prom.URL}},
	}
	clickHouse := &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: autoscalingv1alpha1.AtelierSpec{MetricsSource: &autoscalingv1alpha1.MetricsSourceConfig{
			Type:       autoscalingv1alpha1.MetricsSourceClickHouse,
			ClickHouse: &autoscalingv1alpha1.ClickHouseConfig{URL: "http://127.0.0.1:1", ClusterAttribute: "k8s.cluster.name"},
		}},
	}
	tailoring := fleetTailoring("example-api", "app")
	get := func(method, query string, objs ...client.Object) *httptest.ResponseRecorder {
		mux := http.NewServeMux()
		NewHandler(newFakeClient(objs...)).RegisterRoutes(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, "/api/v1/analytics/fleet"+query, nil))
		return rec
	}

	rec := get(http.MethodGet, "", atelier, &tailoring)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		Success bool
		Data    service.FleetReport
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Success)
	assert.True(t, resp.Data.Supported)
	require.Len(t, resp.Data.Memory.Requested, 168)
	assert.InDelta(t, 2, *resp.Data.Memory.Requested[167], 0)
	for _, field := range []string{"recommended", "savings", "errors", "excluded"} {
		assert.NotContains(t, rec.Body.String(), `"`+field, "a field that is not available is absent")
	}

	for _, tt := range []struct {
		method, query string
		objs          []client.Object
		status        int
		want          string
	}{
		{http.MethodPost, "", []client.Object{atelier}, http.StatusMethodNotAllowed, "method not allowed"},
		{http.MethodGet, "?window=1h", []client.Object{atelier}, http.StatusBadRequest, "invalid window"},
		{http.MethodGet, "?window=%zz", []client.Object{atelier}, http.StatusBadRequest, "malformed query string"},
		{http.MethodGet, "?cluster=east", []client.Object{atelier}, http.StatusBadRequest, "clusterLabel"},
		{http.MethodGet, "?cluster=east&scope=all", []client.Object{clickHouse}, http.StatusOK, `"errors":[{"resource":"cpu","series":"requested"`},
		{http.MethodGet, "", nil, http.StatusNotFound, "No Atelier found"},
	} {
		rec := get(tt.method, tt.query, tt.objs...)
		assert.Equal(t, tt.status, rec.Code, tt.query)
		assert.True(t, strings.Contains(rec.Body.String(), tt.want), rec.Body.String())
	}
}
