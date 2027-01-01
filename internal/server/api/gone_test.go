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
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/api/openapi"
	"github.com/sartorproj/sartor/internal/server/auth"
)

// goneBehind returns the answer of a server that needs an API key.
func goneBehind(t *testing.T, method, target string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	r := httptest.NewRequest(method, target, strings.NewReader("{}"))
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	WrapHandler(next, auth.Keys{Secret: map[string]bool{"key": true}}, []string{"https://ui.example.com"}).ServeHTTP(rec, r)
	return rec
}

func TestGone(t *testing.T) {
	const web = "/api/v2/clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}"
	for path, want := range map[string]string{
		"tailorings":                                 "/api/v2/workloads",
		"tailorings/":                                "/api/v2/workloads",
		"tailorings?namespace=apps":                  "/api/v2/workloads",
		"tailorings/apps/web":                        web,
		"tailorings/apps/web/explanation":            web + "/recommendation",
		"atelier":                                    "/api/v2/settings",
		"dashboard/stats":                            "/api/v2/workloads and /api/v2/changes",
		"recommendations/apps/web":                   web + "/recommendation",
		"metrics/apps/web":                           web + "/recommendation",
		"analytics/savings":                          "/api/v2/analytics/savings",
		"analytics/savings/workloads?sort=namespace": "/api/v2/workloads",
		"analytics/top-gains":                        "/api/v2/analytics/top-gains",
		"analytics/verified-savings":                 "/api/v2/analytics/verified-savings",
		"analytics/fleet?window=168h":                "/api/v2/analytics/fleet",
		"discovery/report":                           "/api/v2/discovery, /api/v2/discovery/workloads and /api/v2/discovery/skipped",
		"fitprofiles":                                "/api/v2/fit-profiles",
		"fitprofiles/apps/balanced":                  "/api/v2/clusters/{cluster}/namespaces/{namespace}/fit-profiles/{name}",
		"strategies":                                 "/api/v2/strategies",
		"strategies/percentile":                      "/api/v2/strategies/{name}",
		"prometheus/metrics?namespace=apps":          web + "/metrics",
		"prometheus/forecast":                        web + "/forecast",
		"opencost/allocations":                       "/api/v2/costs",
		"opencost/summary":                           "/api/v2/costs",
		"opencost/namespaces":                        "/api/v2/costs?groupBy=namespace",
		"opencost/controllers":                       "/api/v2/costs?groupBy=controller",
		"opencost/health":                            "/api/v2/settings",
		"opencost/analytics/resources":               "/api/v2/costs/current",
		"opencost/analytics/costs":                   "/api/v2/costs/current",
		"opencost/analytics/cluster":                 "/api/v2/costs/current",
		"opencost/namespace/apps":                    "/api/v2/costs/current",
		"opencost/metrics":                           "",
		"argocd/apps":                                "",
		"argocd/apps/argocd/web":                     "",
		"argocd/apps/argocd/web/sync":                "",
		"argocd/apps/argocd/web/refresh?hard=true":   "",
		"argocd/detect?namespace=apps&workload=web":  "",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodOptions} {
			for _, header := range [][]string{nil, {"X-API-Key", "key"}, {"X-API-Key", "wrong"}, {"Cookie", "a=b"}} {
				rec := goneBehind(t, method, "/api/v1/"+path, header...)
				require.Equal(t, http.StatusGone, rec.Code, "%s %s %v", method, path, header)
				assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
				var p auth.Problem
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &p))
				detail := "The API v1 was removed, and the API v2 has nothing that replaces this."
				if want != "" {
					detail = "The API v1 was removed. Use GET " + want + " instead."
				}
				assert.Equal(t, auth.Problem{Title: "Gone", Status: http.StatusGone, Code: auth.CodeGone, Detail: detail}, p, path)
			}
		}
	}
	assert.Equal(t, http.StatusGone, goneBehind(t, http.MethodGet, "/api/v1/atelier?api_key=key").Code)
}

// TestGone_Others has paths that this server never had in its API v1.
func TestGone_Others(t *testing.T) {
	for _, path := range []string{
		"/api/v1", "/api/v1/", "/api/v1/query", "/api/v1/query_range", "/api/v1/tailoringsx", "/api/v1/argocd", "/api/v1/opencost/",
		"/api/v2/workloads", "/api/v2/api/v1/atelier", "/x/api/v1/atelier", "/mcp",
	} {
		assert.Equal(t, http.StatusUnauthorized, goneBehind(t, http.MethodGet, path).Code, path)
		assert.Equal(t, http.StatusTeapot, goneBehind(t, http.MethodGet, path, "X-API-Key", "key").Code, path)
	}
}

// TestGone_Exists looks for what the answers name in the specification.
func TestGone_Exists(t *testing.T) {
	spec, err := openapi3.NewLoader().LoadFromData(openapi.V2)
	require.NoError(t, err)
	named := regexp.MustCompile(auth.PathV2 + `(/[^ ?,]+)(?:\?(\w+)=(\w+))?`)
	for route, to := range removed {
		found := named.FindAllStringSubmatch(auth.PathV2+to, -1)
		assert.Equal(t, to != "", len(found) > 0, route)
		for _, f := range found {
			item := spec.Paths.Value(f[1])
			if assert.NotNil(t, item, f[1]) && assert.NotNil(t, item.Get, f[1]) && f[2] != "" {
				p := item.Get.Parameters.GetByInAndName("query", f[2])
				if assert.NotNil(t, p, f[2]) {
					assert.Contains(t, p.Schema.Value.Enum, f[3])
				}
			}
		}
	}
}

func TestGone_AnotherOrigin(t *testing.T) {
	rec := goneBehind(t, http.MethodGet, "/api/v1/atelier", "Origin", "https://ui.example.com")
	assert.Equal(t, http.StatusGone, rec.Code)
	assert.Equal(t, "https://ui.example.com", rec.Header().Get("Access-Control-Allow-Origin"), "a page can read the answer")
	rec = goneBehind(t, http.MethodOptions, "/api/v1/atelier", "Origin", "https://ui.example.com", "Access-Control-Request-Method", "GET")
	assert.Equal(t, http.StatusNoContent, rec.Code)
}
