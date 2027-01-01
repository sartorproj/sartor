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

package clickhouse

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

func TestNewClientErrors(t *testing.T) {
	const addr = "http://clickhouse:8123"
	for name, tc := range map[string]struct {
		cfg  Config
		want string
	}{
		"no URL":              {Config{}, "invalid ClickHouse URL: must be an http or https address"},
		"native protocol":     {Config{URL: "clickhouse://clickhouse:9000"}, "invalid ClickHouse URL: must be an http or https address"},
		"credentials in URL":  {Config{URL: "http://reader:hunter2@clickhouse:8123"}, "invalid ClickHouse URL: must not contain credentials; use secretRef"},
		"unparsable URL":      {Config{URL: "http://reader:hunter2@click house:8123"}, "invalid ClickHouse URL: cannot be parsed"},
		"database":            {Config{URL: addr, Database: "default.x; DROP"}, `invalid ClickHouse database "default.x; DROP"`},
		"gauge table":         {Config{URL: addr, GaugeTable: "a b"}, `invalid ClickHouse tables.gauge "a b"`},
		"sum table":           {Config{URL: addr, SumTable: "1a"}, `invalid ClickHouse tables.sum "1a"`},
		"samples table":       {Config{URL: addr, SamplesTable: "a.b"}, `invalid ClickHouse tables.samples "a.b"`},
		"series table":        {Config{URL: addr, TimeSeriesTable: "a;b"}, `invalid ClickHouse tables.timeSeries "a;b"`},
		"preset":              {Config{URL: addr, Preset: "graphite"}, `unknown ClickHouse preset "graphite"`},
		"preset directory":    {Config{URL: addr, Preset: "../queries/common"}, "unknown ClickHouse preset"},
		"time limit":          {Config{URL: addr, MaxExecutionTime: time.Millisecond}, "invalid ClickHouse maxExecutionTime 1ms: must be at least 1s"},
		"negative time limit": {Config{URL: addr, MaxExecutionTime: -time.Second}, "must be at least 1s"},
		"unknown query": {
			Config{URL: addr, Queries: map[string]string{"cpu": "SELECT 1"}},
			`unknown ClickHouse query "cpu": must be one of containerUsage, cpuLoad, fleetRequestSamples, fleetRequests, fleetUsage, fleetUsageSamples, gpuActivity, gpuClusters, gpuDevices, gpuInitContainers, gpuNodePods, gpuNodes, gpuOwners, gpuPods, gpuRequests, gpuRoom, gpuRunning, gpuSamples, gpuStates, gpuUnlabelled, gpuUsage, nodeMemory, peakPodMemory, podCounts, podHistory, podSamples, podUsage, replicaHistory, replicas, restartSamples, restarts, runJobs, runOOMKills, runPods, runUsage, runUsageSeries, sampledSteps, scalingSignals, terminationSamples, throttling, throttlingSamples, usageHistory, usageSamples, usageSeries, workloadState`,
		},
		"empty query":      {Config{URL: addr, Queries: map[string]string{"replicas": " ;\n"}}, `ClickHouse query "replicas" is empty`},
		"template syntax":  {Config{URL: addr, Queries: map[string]string{"replicas": "SELECT {{.Database"}}, `invalid ClickHouse query "replicas"`},
		"unknown field":    {Config{URL: addr, Queries: map[string]string{"replicas": "SELECT {{.Workload}}"}}, `invalid ClickHouse query "replicas"`},
		"unknown template": {Config{URL: addr, Queries: map[string]string{"replicas": `{{template "cpu"}}`}}, `invalid ClickHouse query "replicas"`},
		"error in a nested query": {
			Config{URL: addr, Queries: map[string]string{"usageSamples": "SELECT {{.Workload}}"}}, "can't evaluate field Workload",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewClient(tc.cfg)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "hunter2")
		})
	}
}

func TestRequest(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, r.ParseMultipartForm(1<<20))
		got = r
		_, _ = io.WriteString(w, `{"value":"3"}`+"\n")
	}))
	defer srv.Close()

	c := newTestClient(t, Config{
		URL: srv.URL + "/proxy/?log_comment=sartor&readonly=0", Username: "reader", Password: "secret",
		MaxExecutionTime: 1500 * time.Millisecond, Database: "metrics", GaugeTable: "gauge",
	})
	replicas, err := c.GetReplicas(t.Context(), "apps", exampleAPI)
	require.NoError(t, err)
	assert.EqualValues(t, 3, *replicas, "64-bit integers may be quoted")

	assert.Equal(t, http.MethodPost, got.Method)
	assert.Equal(t, "/proxy/", got.URL.Path)
	user, password, _ := got.BasicAuth()
	assert.Equal(t, "reader:secret", user+":"+password)
	settings := got.URL.Query()
	assert.Equal(t, "sartor", settings.Get("log_comment"), "parameters of the URL are kept")
	assert.Equal(t, []string{"2"}, settings["readonly"], "the URL cannot turn off read-only mode")
	assert.Equal(t, "2", settings.Get("max_execution_time"))
	assert.NotContains(t, got.URL.RawQuery, "example-api")

	query := got.FormValue("query")
	assert.Contains(t, query, "FROM metrics.gauge")
	assert.True(t, strings.HasSuffix(query, "\nFORMAT JSONEachRow"))
	assert.NotContains(t, query, "example-api", "values are bound, not part of the query")
	assert.Equal(t, "example-api", got.FormValue("param_workload"))
	assert.Equal(t, "apps", got.FormValue("param_namespace"))
}

func TestRequestErrors(t *testing.T) {
	t.Run("server error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "Code: 60. DB::Exception: "+strings.Repeat("é", 2000))
		}))
		defer srv.Close()
		err := newTestClient(t, Config{URL: srv.URL}).CheckConnection(t.Context())
		require.ErrorContains(t, err, "failed to connect to ClickHouse: ClickHouse query containerUsage failed: HTTP 500: Code: 60.")
		assert.Less(t, len(err.Error()), 700)
	})
	t.Run("over a limit", func(t *testing.T) {
		for code, tooLarge := range map[string]bool{"158": true, "241": true, "307": true, "396": false, "60": false, "2410": false} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "Code: "+code+". DB::Exception: while executing a long query")
			}))
			err := newTestClient(t, Config{URL: srv.URL}).CheckConnection(t.Context())
			srv.Close()
			var e *metrics.TooLargeError
			require.Equal(t, tooLarge, errors.As(err, &e), code)
			if tooLarge {
				assert.NotContains(t, err.Error(), "DB::Exception")
				assert.ErrorContains(t, e.Cause, "DB::Exception", "the log has what ClickHouse said")
			}
		}
	})
	t.Run("redirect", func(t *testing.T) {
		srv := httptest.NewServer(http.RedirectHandler("/login", http.StatusFound))
		defer srv.Close()
		assert.ErrorContains(t, newTestClient(t, Config{URL: srv.URL}).CheckConnection(t.Context()), "HTTP 302")
	})
	t.Run("not ClickHouse", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }))
		defer srv.Close()
		assert.ErrorContains(t, newTestClient(t, Config{URL: srv.URL}).CheckConnection(t.Context()), "returned invalid JSON")
	})
	t.Run("unreachable", func(t *testing.T) {
		err := newTestClient(t, Config{URL: "http://127.0.0.1:1/?token=hunter2"}).CheckConnection(t.Context())
		require.ErrorContains(t, err, "connection refused")
		assert.NotContains(t, err.Error(), "hunter2")
	})
	t.Run("TLS", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		defer srv.Close()
		assert.ErrorContains(t, newTestClient(t, Config{URL: srv.URL}).CheckConnection(t.Context()), "certificate")
		assert.NoError(t, newTestClient(t, Config{URL: srv.URL, InsecureSkipVerify: true}).CheckConnection(t.Context()))
	})
}
