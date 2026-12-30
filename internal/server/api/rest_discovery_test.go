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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/scan"
	"github.com/sartorproj/sartor/internal/service"
)

func getDiscoveryReport(t *testing.T, h *Handler) (int, scan.Report, string) {
	t.Helper()
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/discovery/report", nil))
	var resp struct {
		Data  scan.Report
		Error string
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return rec.Code, resp.Data, resp.Error
}

func TestGetDiscoveryReport(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	h := NewHandler(readOnlyClient(t, atelierFor(usageBackend(t, &down, nil).URL), discoveryDeployment("apps", "example-api")))
	status, _, msg := getDiscoveryReport(t, h)
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, "Discovery is off; start the server with --auto-discover", msg)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.StartDiscovery(ctx, service.DiscoveryOptions{Interval: 500 * time.Millisecond})
	require.Eventually(t, func() bool {
		status, _, msg = getDiscoveryReport(t, h)
		return strings.Contains(msg, "metrics source of the Atelier")
	}, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, http.StatusServiceUnavailable, status)

	down.Store(false)
	var report scan.Report
	require.Eventually(t, func() bool {
		// A scan may take as long as the interval, so a slow one has no workloads.
		status, report, _ = getDiscoveryReport(t, h)
		return status == http.StatusOK && len(report.Workloads) == 1
	}, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, "Atelier default", report.MetricsSource)
}
