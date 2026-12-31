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

package query

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
)

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	file := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	return file
}

func containerUsage() *agentv1.Query {
	return &agentv1.Query{Id: 7, Query: &agentv1.Query_Clickhouse{Clickhouse: &agentv1.ClickHouseQuery{
		Name: "containerUsage", Version: 1, Parameters: map[string]string{"workload": "api"},
	}}}
}

func newClickHouse(t *testing.T, handler http.HandlerFunc, credentialsDir, more string) *Proxy {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	p, err := NewClickHouse(write(t, t.TempDir(), "config.yaml", "url: "+s.URL+more), credentialsDir, logr.Discard())
	require.NoError(t, err)
	return p
}

func TestClickHouse(t *testing.T) {
	var got string
	dir := t.TempDir()
	write(t, dir, "username", "u\n")
	write(t, dir, "password", " p \n")
	p := newClickHouse(t, func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		got = strings.Join([]string{user, password, r.FormValue("param_workload"), r.FormValue("param_cluster"), r.FormValue("param_clusterAttribute")}, "|")
		assert.Contains(t, r.FormValue("query"), "AS cpu_p95")
		assert.Contains(t, r.FormValue("query"), "example.gauges")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "no table")
	}, dir, "\ndatabase: example\ntables: {gauge: gauges}\nclusterAttribute: k8s.cluster.name\ncluster: east\n")
	assert.Equal(t, agentlink.CapabilityClickHouse, p.Capability())
	parts := run(t.Context(), p, containerUsage())
	require.Len(t, parts, 1)
	assert.Equal(t, int32(404), parts[0].GetStatus())
	assert.Equal(t, "no table", string(parts[0].GetData()))
	assert.Equal(t, "u| p |api|east|k8s.cluster.name", got)

	write(t, dir, "password", "new")
	run(t.Context(), p, containerUsage())
	assert.Equal(t, "u|new|api|east|k8s.cluster.name", got)

	got = ""
	require.NoError(t, os.Remove(filepath.Join(dir, "username")))
	for _, token := range []string{"", "a token is not enough"} {
		write(t, dir, "token", token)
		parts = run(t.Context(), p, containerUsage())
		assert.Equal(t, agentv1.QueryError_QUERY_ERROR_UNREACHABLE, parts[0].GetError())
		assert.Contains(t, parts[0].GetMessage(), "there are no credentials")
	}

	own := containerUsage()
	own.GetClickhouse().Name = "SELECT 1"
	broken := containerUsage()
	broken.GetClickhouse().Tables = []*agentv1.ClickHouseTable{{Name: "workloads", Rows: []byte("x")}}
	for want, q := range map[string]*agentv1.Query{"has no ClickHouse query": own, "can't be read": broken, "are in ClickHouse": instant()} {
		parts := run(t.Context(), p, q)
		require.Len(t, parts, 1)
		assert.Equal(t, agentv1.QueryError_QUERY_ERROR_UNSUPPORTED, parts[0].GetError())
		assert.Contains(t, parts[0].GetMessage(), want)
	}
	assert.Empty(t, got, "nothing was asked")

	prometheus := newProxy(t, func(http.ResponseWriter, *http.Request) { t.Error("asked") }, nil)
	assert.Equal(t, agentlink.CapabilityPromQL, prometheus.Capability())
	assert.Contains(t, run(t.Context(), prometheus, containerUsage())[0].GetMessage(), "aren't in ClickHouse")
}

func TestClickHouse_Limits(t *testing.T) {
	size := agentlink.QueryChunk + 1
	stopped := make(chan struct{}, 1)
	p := newClickHouse(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if size == 0 {
			<-r.Context().Done()
			stopped <- struct{}{}
			return
		}
		_, _ = io.WriteString(w, strings.Repeat("x", size))
	}, "", "")
	waitStopped := func() {
		t.Helper()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Error("ClickHouse still works on the query")
		}
	}
	p.maxResult = 2 * agentlink.QueryChunk
	parts := run(t.Context(), p, containerUsage())
	require.Len(t, parts, 2)
	assert.True(t, parts[1].GetLast())
	size = 2*agentlink.QueryChunk + 1
	parts = run(t.Context(), p, containerUsage())
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_TOO_LARGE, parts[len(parts)-1].GetError())

	size = 0
	slow := containerUsage()
	slow.Timeout = durationpb.New(300 * time.Millisecond)
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_TIMEOUT, run(t.Context(), p, slow)[0].GetError())
	waitStopped()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	assert.Empty(t, run(ctx, p, containerUsage()), "nobody waits any more")
	waitStopped()
}

func TestNewClickHouse_Fails(t *testing.T) {
	dir := t.TempDir()
	for want, content := range map[string]string{
		"unknown field":            "url: http://clickhouse:8123\npassword: hunter2",
		"error converting YAML":    "url: [",
		"--clickhouse-credentials": "url: http://clickhouse:8123\nsecretRef: {name: clickhouse}",
		"URL":                      "database: otel",
		"preset":                   "url: http://clickhouse:8123\npreset: other",
		"target cluster":           "url: http://clickhouse:8123\nclusterAttribute: k8s.cluster.name",
		"sets no":                  "url: http://clickhouse:8123\ncluster: east",
		"unknown ClickHouse":       "url: http://clickhouse:8123\nqueries: {other: SELECT 1}",
		"time: invalid duration":   "url: http://clickhouse:8123\nmaxExecutionTime: soon",
	} {
		_, err := NewClickHouse(write(t, dir, "config.yaml", content), "", logr.Discard())
		assert.ErrorContains(t, err, want)
		assert.NotContains(t, err.Error(), "hunter2")
	}
	_, err := NewClickHouse(filepath.Join(dir, "none"), "", logr.Discard())
	require.ErrorIs(t, err, os.ErrNotExist)
}
