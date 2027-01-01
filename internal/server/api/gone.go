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
	"net/http"
	"strings"

	"github.com/sartorproj/sartor/internal/server/auth"
)

const (
	pathV1   = "/api/v1/"
	workload = "/clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}"
	costsNow = "/costs/current"
)

// removed has the routes of the API v1, which was removed, and where the API v2 has the
// same. A route that ends with a slash has everything below it. Those that are empty have
// nothing in the API v2.
var removed = map[string]string{
	"tailorings":                   "/workloads",
	"tailorings/":                  workload,
	"atelier":                      "/settings",
	"dashboard/stats":              "/workloads and " + auth.PathV2 + "/changes",
	"recommendations/":             workload + "/recommendation",
	"metrics/":                     workload + "/recommendation",
	"analytics/savings":            "/analytics/savings",
	"analytics/savings/workloads":  "/workloads",
	"analytics/top-gains":          "/analytics/top-gains",
	"analytics/verified-savings":   "/analytics/verified-savings",
	"analytics/fleet":              "/analytics/fleet",
	"discovery/report":             "/discovery, " + auth.PathV2 + "/discovery/workloads and " + auth.PathV2 + "/discovery/skipped",
	"fitprofiles":                  "/fit-profiles",
	"fitprofiles/":                 "/clusters/{cluster}/namespaces/{namespace}/fit-profiles/{name}",
	"strategies":                   "/strategies",
	"strategies/":                  "/strategies/{name}",
	"prometheus/metrics":           workload + "/metrics",
	"prometheus/forecast":          workload + "/forecast",
	"opencost/allocations":         "/costs",
	"opencost/summary":             "/costs",
	"opencost/namespaces":          "/costs?groupBy=namespace",
	"opencost/controllers":         "/costs?groupBy=controller",
	"opencost/health":              "/settings",
	"opencost/analytics/resources": costsNow,
	"opencost/analytics/costs":     costsNow,
	"opencost/analytics/cluster":   costsNow,
	"opencost/namespace/":          costsNow,
	"opencost/metrics":             "",
	"argocd/apps":                  "",
	"argocd/apps/":                 "",
	"argocd/detect":                "",
}

// replacementOf returns what the API v2 has instead of a path of the API v1, and false for
// any other path.
func replacementOf(path string) (string, bool) {
	route, ok := strings.CutPrefix(path, pathV1)
	if !ok {
		return "", false
	}
	if strings.HasPrefix(route, "tailorings/") && strings.HasSuffix(route, "/explanation") {
		return workload + "/recommendation", true
	}
	if to, ok := removed[strings.TrimSuffix(route, "/")]; ok {
		return to, true
	}
	for prefix, to := range removed {
		if strings.HasSuffix(prefix, "/") && strings.HasPrefix(route, prefix) {
			return to, true
		}
	}
	return "", false
}

// Gone answers requests for the API v1, which was removed, with what to use instead. It says
// the same to everybody, so it needs no credentials.
func Gone(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		to, ok := replacementOf(r.URL.Path)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		detail := "The API v1 was removed, and the API v2 has nothing that replaces this."
		if to != "" {
			detail = "The API v1 was removed. Use GET " + auth.PathV2 + to + " instead."
		}
		auth.WriteProblem(w, auth.Problem{Status: http.StatusGone, Code: auth.CodeGone, Detail: detail})
	})
}
