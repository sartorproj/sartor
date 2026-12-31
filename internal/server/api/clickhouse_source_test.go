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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/controller"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

func clickHouseAtelier(ch autoscalingv1alpha1.ClickHouseConfig) *autoscalingv1alpha1.Atelier {
	return &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: autoscalingv1alpha1.AtelierSpec{MetricsSource: &autoscalingv1alpha1.MetricsSourceConfig{
			Type: autoscalingv1alpha1.MetricsSourceClickHouse, ClickHouse: &ch,
		}},
	}
}

func TestGetAtelier_MetricsSource(t *testing.T) {
	clickHouse := clickHouseAtelier(autoscalingv1alpha1.ClickHouseConfig{URL: "http://clickhouse:8123", Preset: "otel"})
	switched := clickHouse.DeepCopy()
	clickHouse.Status = autoscalingv1alpha1.AtelierStatus{MetricsSourceType: "clickhouse", MetricsSourceConnected: true}
	// Not checked yet since the switch from Prometheus.
	switched.Status = autoscalingv1alpha1.AtelierStatus{MetricsSourceType: "prometheus", MetricsSourceConnected: true}
	// As written by a controller that does not know metricsSource.
	prometheus := &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: "http://prometheus:9090"}},
		Status:     autoscalingv1alpha1.AtelierStatus{PrometheusConnected: true},
	}
	// A type that isn't known here has nothing to do with Prometheus.
	other := prometheus.DeepCopy()
	other.Spec.MetricsSource = &autoscalingv1alpha1.MetricsSourceConfig{Type: "other"}
	other.Status = autoscalingv1alpha1.AtelierStatus{MetricsSourceType: "other", MetricsSourceConnected: true}
	for name, tc := range map[string]struct {
		atelier       *autoscalingv1alpha1.Atelier
		want          string
		prometheusURL string
		connected     bool
	}{
		"clickhouse": {clickHouse, `{"type":"clickhouse","url":"http://clickhouse:8123","connected":true,"preset":"otel"}`, "", false},
		"unchecked":  {switched, `{"type":"clickhouse","url":"http://clickhouse:8123","connected":false,"preset":"otel"}`, "", false},
		"other":      {other, `{"type":"other","url":"","connected":true}`, "http://prometheus:9090", false},
		"prometheus": {prometheus, `{"type":"prometheus","url":"http://prometheus:9090","connected":true}`, "http://prometheus:9090", true},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			NewHandler(newFakeClient(tc.atelier)).GetAtelier(rec, httptest.NewRequest(http.MethodGet, "/api/v1/atelier", nil))
			require.Equal(t, http.StatusOK, rec.Code)
			var body struct {
				Data struct {
					MetricsSource       json.RawMessage `json:"metricsSource"`
					PrometheusURL       string          `json:"prometheusUrl"`
					PrometheusConnected bool            `json:"prometheusConnected"`
				} `json:"data"`
			}
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&body))
			assert.JSONEq(t, tc.want, string(body.Data.MetricsSource))
			assert.Equal(t, tc.prometheusURL, body.Data.PrometheusURL)
			assert.Equal(t, tc.connected, body.Data.PrometheusConnected)
		})
	}
}

// TestGetAtelier_MetricsSourceMessage lets the controller check backends that
// fail and reads why from the API.
func TestGetAtelier_MetricsSourceMessage(t *testing.T) {
	const user, password = "secret-user", "secret-password"
	refuse := func(status int, body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, body)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	const closed = "127.0.0.1:1"
	denied := "Code: 516. DB::Exception: " + user + ": Authentication failed: password is incorrect, or there is no user with such name."
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "sartor"},
		Data:       map[string][]byte{"username": []byte(user), "password": []byte(password)},
	}
	prometheus := func(url string) *autoscalingv1alpha1.Atelier {
		return &autoscalingv1alpha1.Atelier{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: url}},
		}
	}
	clickHouse := func(url, secretNamespace string) *autoscalingv1alpha1.Atelier {
		return clickHouseAtelier(autoscalingv1alpha1.ClickHouseConfig{
			URL: url, SecretRef: &corev1.SecretReference{Name: "creds", Namespace: secretNamespace},
		})
	}
	for name, tc := range map[string]struct {
		atelier *autoscalingv1alpha1.Atelier
		want    string
	}{
		"prometheus": {
			prometheus("http://" + user + ":" + password + "@" + closed + "/prom?token=" + password),
			`Failed to connect to Prometheus: failed to connect to Prometheus: Post "http://127.0.0.1:1/prom/api/v1/query": dial tcp`,
		},
		"prometheus refuses": {prometheus(refuse(http.StatusUnauthorized, "no")), "client error: 401"},
		// Parts of the password end up in these errors of the parser.
		"prometheus escape": {prometheus("http://" + user + ":%zz" + password + "@" + closed), "Failed to connect to Prometheus: invalid Prometheus URL"},
		"prometheus port":   {prometheus("http://" + user + ":" + password + "/@" + closed), "Failed to connect to Prometheus: invalid Prometheus URL"},
		"clickhouse":        {clickHouse("http://"+closed+"/?password="+password, "sartor"), "Failed to connect to ClickHouse: "},
		"clickhouse refuses": {
			clickHouse(refuse(http.StatusForbidden, denied), "sartor"),
			"HTTP 403: Code: 516. DB::Exception: Authentication failed: password is incorrect",
		},
		"clickhouse port":        {clickHouse("http://"+user+":"+password+"/@"+closed, "sartor"), "Failed to connect to ClickHouse: invalid ClickHouse URL"},
		"clickhouse credentials": {clickHouse("http://"+user+":"+password+"@"+closed, "sartor"), "must not contain credentials; use secretRef"},
		"clickhouse secret":      {clickHouse("http://"+closed, "monitoring"), "monitoring"},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(tc.atelier, secret.DeepCopy()).WithStatusSubresource(tc.atelier).Build()
			r := &controller.AtelierReconciler{Client: c, Scheme: scheme, ControllerNamespace: "sartor"}
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
			require.NoError(t, err)

			var atelier autoscalingv1alpha1.Atelier
			require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "default"}, &atelier))
			got := service.MetricsSourceSummaryOf(&atelier)
			assert.False(t, *got.Connected)
			assert.Contains(t, got.Message, tc.want)
			assert.NotContains(t, got.Message, "secret-")
			assert.NotContains(t, got.Message, "zz")

			// Another backend was selected and not checked yet.
			atelier.Status.MetricsSourceType = "other"
			if tc.atelier.Spec.MetricsSource != nil {
				assert.Empty(t, service.MetricsSourceSummaryOf(&atelier).Message)
			}
		})
	}
}

// TestCredentialsInURLs checks that no answer and no log of a failed check
// contains credentials from the URL of a backend.
func TestCredentialsInURLs(t *testing.T) {
	const secret = "hunter2"
	backend := func(rest string) string { return "http://" + secret + "-user:" + secret + "@" + rest }
	for name, tc := range map[string]struct{ url, want string }{
		"unreachable": {backend("127.0.0.1:1/prom?token=" + secret + "&extra_label=cluster=example"), "http://127.0.0.1:1/prom?token=REDACTED&extra_label=cluster=example"},
		"malformed":   {backend("[::1"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			atelier := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}, Spec: autoscalingv1alpha1.AtelierSpec{
				Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: tc.url},
				OpenCost:   &autoscalingv1alpha1.OpenCostConfig{Enabled: true, URL: tc.url},
			}}
			tailoring := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Name: "example-api", Namespace: "apps"}}
			tailoring.Spec.Target = autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "example-api"}
			c := newFakeClient(atelier, tailoring)
			var logs strings.Builder
			ctx := log.IntoContext(t.Context(), funcr.New(func(_, args string) { logs.WriteString(args + "\n") }, funcr.Options{}))
			_, err := (&controller.AtelierReconciler{Client: c, Scheme: c.Scheme(), ControllerNamespace: "sartor"}).
				Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
			require.NoError(t, err)
			assert.Contains(t, logs.String(), `"error"=`, "the failure is logged")
			assert.NotContains(t, logs.String(), secret)
			var checked autoscalingv1alpha1.Atelier
			require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "default"}, &checked))
			conditions, err := json.Marshal(checked.Status)
			require.NoError(t, err)
			assert.NotContains(t, string(conditions), secret)

			mux := http.NewServeMux()
			NewHandler(c).RegisterRoutes(mux)
			for path, status := range map[string]int{
				"/api/v1/atelier": http.StatusOK,
				"/api/v1/metrics/apps/example-api?container=app": http.StatusInternalServerError,
				"/api/v1/opencost/allocations":                   http.StatusInternalServerError,
				"/api/v1/opencost/health":                        http.StatusOK,
				"/api/v1/opencost/metrics":                       http.StatusInternalServerError,
			} {
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				assert.Equal(t, status, rec.Code, "%s: %s", path, rec.Body)
				assert.NotContains(t, rec.Body.String(), secret, path)
				if path != "/api/v1/atelier" {
					continue
				}
				var body struct{ Data AtelierSummary }
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				assert.Equal(t, []string{tc.want, tc.want, tc.want}, []string{body.Data.PrometheusURL, body.Data.MetricsSource.URL, body.Data.OpenCostURL})
			}

			res := callTool(t, connectMCP(t, NewHandler(c)), toolGetWorkloadMetrics, map[string]any{
				"namespace": "apps", "workload": "example-api", "container": "app", "resource": "cpu",
			})
			requireToolError(t, res, "Failed to")
			assert.NotContains(t, toolText(res), secret)
		})
	}
}

func TestUsageFromClickHouse(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		got = r
		_, _ = fmt.Fprintf(w, `{"ts":%d,"value":0.25,"pods":2}`, time.Now().Unix()/18*18)
	}))
	defer srv.Close()

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))
	request := func(ref *corev1.SecretReference, attribute, controllerNamespace, query string) (int, string) {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects([]client.Object{
			clickHouseAtelier(autoscalingv1alpha1.ClickHouseConfig{URL: srv.URL, SecretRef: ref, ClusterAttribute: attribute}),
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "sartor"}, Data: map[string][]byte{"username": []byte("reader")}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "monitoring"}, Data: map[string][]byte{"username": []byte("other")}},
		}...).Build()
		h := NewHandler(c)
		h.SetControllerNamespace(controllerNamespace)
		rec := httptest.NewRecorder()
		h.GetPrometheusMetrics(rec, httptest.NewRequest(http.MethodGet,
			"/api/v1/prometheus?namespace=apps&name=example-api&containerName=app&resourceType=cpu"+query, nil))
		body, err := io.ReadAll(rec.Body)
		require.NoError(t, err)
		return rec.Code, string(body)
	}

	status, body := request(&corev1.SecretReference{Name: "creds"}, "k8s.cluster.name", "sartor", "&cluster=cluster-a&include=podCount")
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, `"value":0.25`)
	user, _, _ := got.BasicAuth()
	assert.Equal(t, "reader", user)
	assert.Equal(t, "cluster-a", got.FormValue("param_cluster"))

	got = nil
	for _, tc := range []struct {
		ref                                   *corev1.SecretReference
		attribute, controllerNamespace, query string
		status                                int
		message                               string
	}{
		{&corev1.SecretReference{Name: "creds", Namespace: "monitoring"}, "", "sartor", "", http.StatusInternalServerError, "Failed to create ClickHouse client: refusing to read Secret monitoring/creds"},
		{&corev1.SecretReference{Name: "creds", Namespace: "sartor"}, "", "", "", http.StatusInternalServerError, "controller namespace is unknown"},
		{nil, "k8s.cluster.name", "sartor", "", http.StatusBadRequest, "a target cluster is required when the Atelier sets metricsSource.clickhouse.clusterAttribute"},
		{nil, "", "sartor", "&cluster=cluster-a", http.StatusBadRequest, "sets no metricsSource.clickhouse.clusterAttribute"},
	} {
		status, body := request(tc.ref, tc.attribute, tc.controllerNamespace, tc.query)
		assert.Equal(t, tc.status, status)
		assert.Contains(t, body, tc.message)
	}
	assert.Nil(t, got, "nothing was queried")
}

func TestFleetFromClickHouse(t *testing.T) {
	var missing atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, r.ParseMultipartForm(1<<20))
		end := r.FormValue("param_end")
		switch query := r.FormValue("query"); {
		case !strings.Contains(query, "cpu_unlimited"):
			_, _ = fmt.Fprintf(w, `{"ts":%s,"cluster":"","cpu":0.5,"mem":1073741824}`, end)
		case missing.Load():
			http.Error(w, "Code: 60. DB::Exception: Unknown table expression identifier 'default.otel_metrics_gauge'", http.StatusNotFound)
		default:
			_, _ = fmt.Fprintf(w, `{"ts":%s,"cluster":"","cpu_request":4,"cpu_limit":6,"mem_request":2147483648,"mem_limit":4294967296,"cpu_unlimited":1,"mem_unlimited":0}`, end)
		}
	}))
	defer srv.Close()
	api, web := fleetTailoring("example-api", "app"), fleetTailoring("example-web", "app")
	now := time.Now()
	api.Status.RecommendationHistory = []autoscalingv1alpha1.RecommendationPoint{recommendationPoint(now, 3, 1000)}
	get := func(query string) (service.FleetReport, string) {
		mux := http.NewServeMux()
		NewHandler(newFakeClient(clickHouseAtelier(autoscalingv1alpha1.ClickHouseConfig{URL: srv.URL}), &api, &web)).RegisterRoutes(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/analytics/fleet"+query, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp struct{ Data service.FleetReport }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp.Data, rec.Body.String()
	}

	for _, scope := range []string{"managed", "all"} {
		got, body := get("?scope=" + scope)
		assert.True(t, got.Supported)
		assert.False(t, got.Partial)
		assert.Empty(t, got.Errors, body)
		last := len(got.Timestamps) - 1
		cpu, memory := got.CPU, got.Memory
		assert.Equal(t, []any{4.0, 6.0, 0.5}, floats([]*float64{cpu.Requested[last], cpu.Limits[last], cpu.Usage[last]}))
		assert.Equal(t, []any{2.0, 4.0, 1.0}, floats([]*float64{memory.Requested[last], memory.Limits[last], memory.Usage[last]}))
		assert.Equal(t, int32(1), *cpu.ContainersWithoutLimit)
		require.NotNil(t, cpu.Recommended, "only the requests of the other workloads are read for it")
	}

	missing.Store(true)
	got, _ := get("")
	assert.Equal(t, 0.5, *got.CPU.Usage[len(got.Timestamps)-1], "the usage is still shown")
	require.NotEmpty(t, got.Errors)
	assert.Contains(t, got.Errors[0].Message, "Unknown table expression identifier")
}

// TestGetAtelier_ServerChecks has a server that analyzes, and no controller that writes to
// the status of the Atelier.
func TestGetAtelier_ServerChecks(t *testing.T) {
	prometheus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"1"]}]}}`)
	}))
	defer prometheus.Close()
	atelier := &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: prometheus.URL}},
	}
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	db, kube := databasetest.Connect(t, proxy.URL), newFakeClient(atelier)
	analyses := fleet.New(fleet.Options{
		DB: db, Clusters: clusters.NewStore(db), Agents: fleettest.NewAgents(), Kubernetes: kube,
		Own: store.Kubernetes{Client: kube}, Cluster: "home", Log: logr.Discard(),
	})
	h := NewHandler(kube)
	h.SetFleet(analyses)
	var git map[string]any
	get := func() (source map[string]any, connected any, known bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.GetAtelier(rec, httptest.NewRequest(http.MethodGet, "/api/v1/atelier", nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body)
		var body struct{ Data map[string]any }
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&body))
		connected, known = body.Data["prometheusConnected"]
		git = body.Data
		return body.Data["metricsSource"].(map[string]any), connected, known
	}
	source, _, known := get()
	assert.False(t, known, "nobody checked it yet")
	assert.NotContains(t, source, "connected")
	assert.NotContains(t, git, "gitProviderConnected")
	assert.Equal(t, engine.ReasonWriteBackDisabled, git["gitProviderReason"])
	analyses.WriteToGit = true
	get()
	assert.NotContains(t, git, "gitProviderConnected")
	assert.NotContains(t, git, "gitProviderReason")

	problem, err := analyses.CheckSource(t.Context(), atelier)
	require.NoError(t, err)
	require.Empty(t, problem)
	source, connected, _ := get()
	assert.Equal(t, true, connected)
	assert.Equal(t, true, source["connected"])
	assert.Equal(t, "server", source["checkedBy"])

	// Without the database, the rest of the settings is still there.
	proxy.Cut()
	source, _, known = get()
	assert.False(t, known)
	assert.NotContains(t, source, "connected")
}
