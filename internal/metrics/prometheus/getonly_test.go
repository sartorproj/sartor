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

package prometheus

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type countingTransport struct {
	mu sync.Mutex
	n  int
}

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return http.DefaultTransport.RoundTrip(req)
}

// TestClient_GETOnly checks that no other method reaches the backend, and that
// the URL parameters and credentials are still sent.
func TestClient_GETOnly(t *testing.T) {
	var mu sync.Mutex
	var seen []*http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r)
		mu.Unlock()
		if r.URL.Path == "/prefix/api/v1/query_range" {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
			return
		}
		writeVector(w, sample{labels: map[string]string{"container": "app"}, value: "1"})
	}))
	defer server.Close()

	transport := &countingTransport{}
	client, err := NewClient(Config{URL: server.URL + "/prefix?extra_label=cluster=x", Token: "tkn", GETOnly: true, Transport: transport})
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, client.CheckConnection(ctx))
	_, err = client.GetContainerMetrics(ctx, "default", testWorkload, time.Hour)
	require.NoError(t, err)
	_, err = client.GetUsageSeries(ctx, "default", testWorkload, "app", ResourceTypeCPU, AggregationMax, time.Hour, false)
	require.NoError(t, err)

	require.NotEmpty(t, seen)
	assert.Equal(t, len(seen), transport.n)
	for _, r := range seen {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, []string{"cluster=x"}, r.URL.Query()["extra_label"])
		assert.NotEmpty(t, r.URL.Query().Get("query"))
		assert.Equal(t, "Bearer tkn", r.Header.Get("Authorization"))
	}
}

func TestClient_HasContainerMetrics(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    bool
		wantErr bool
	}{
		{name: "series", handler: func(w http.ResponseWriter, _ *http.Request) { writeVector(w, sample{value: "42"}) }, want: true},
		{name: "no series", handler: func(w http.ResponseWriter, _ *http.Request) { writeVector(w) }},
		{name: "error", handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(tt.handler)
			defer server.Close()
			client, err := NewClient(Config{URL: server.URL})
			require.NoError(t, err)
			got, err := client.HasContainerMetrics(context.Background())
			assert.Equal(t, tt.wantErr, err != nil, "error %v", err)
			assert.Equal(t, tt.want, got)
		})
	}
}
