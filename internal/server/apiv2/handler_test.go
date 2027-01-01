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

package apiv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/sartorproj/sartor/api/openapi"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

// TestSpecification asks for everything once with as much in it as possible.
func TestSpecification(t *testing.T) {
	c := newTester(t, Options{}, full(), atelier(prometheus(t)), balanced(), deployment("apps", "web"), deployment("apps", "gone"),
		analyzed("east", "shop", "cart", "2"), tailoring("east", "shop", "new"))

	rec := c.send(http.MethodGet, "/openapi.yaml")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/yaml", rec.Header().Get("Content-Type"))
	assert.Equal(t, string(openapi.V2), rec.Body.String())
	c.answered["getSpecification"] = true
	assert.Contains(t, c.spec.Components.Schemas["Guardrails"].Value.Properties, "maxForecastErrorPercent")
	assert.Contains(t, c.spec.Components.Schemas["Guardrails"].Value.Properties, "maxForecastExtraPodHoursPercent")
	for field, of := range map[string]string{"flux": "flux", "autoscalerFile": "autoscaler"} {
		got := c.spec.Components.Schemas["ChangeApproval"].Value.Properties[field].Value.Properties
		assert.NotEmpty(t, got, field)
		assert.Equal(t, c.spec.Components.Schemas["WriteBack"].Value.Properties[of].Value.Properties, got, field)
	}
	assert.NotContains(t, c.spec.Components.Schemas["ApprovalRule"].Value.Properties, "maxForecastErrorPercent")

	var info ServerInfo
	c.get("/server-info", &info)
	assert.Equal(t, "v1.2.3", info.Version)
	assert.Equal(t, home, info.Cluster)
	assert.Equal(t, DatabaseNone, info.Database)
	assert.Len(t, info.Missing, 21)
	assert.Equal(t, []string{"accessRules", "agents", "alertEvidence", "alertFixes", "alertLogs", "alertRoutes", "alerts", "apiKeys", "approvals", "auditEvents", "clusterChanges", "consolidation", "discovery", "draining", "gitWriteback", "incidents", "integrations", "longHistory", "messages", "policies", "promotions", "webhooks"}, *info.Features)
	assert.Equal(t, Caller{Role: "admin", Grants: []Grant{{Role: access.Admin}}}, info.Caller)

	var clusters ClusterList
	c.get("/clusters", &clusters)
	assert.Equal(t, []Cluster{{Name: "east", Workloads: 2, LastAnalysis: &newest}, {Name: home, Own: true, Workloads: 1, OpenPullRequests: 1, LastAnalysis: &newest}}, clusters.Items)
	var cluster Cluster
	c.get("/clusters/east", &cluster)
	assert.Equal(t, clusters.Items[0], cluster)

	var list WorkloadList
	c.get("/workloads", &list)
	assert.Equal(t, []string{"east/shop/cart", "east/shop/new", "home/apps/web"}, names(list.Items))
	assert.Equal(t, 3, list.Total)
	assert.Nil(t, list.NextPageToken)
	assert.InDelta(t, 1.5, list.Totals.CPU.ReclaimableCores, 1e-9)
	assert.NotNil(t, list.Totals.Cost)
	assert.Equal(t, "aws", list.Pricing.Provider)

	var w WorkloadDetail
	c.get(webPath, &w)
	assert.Equal(t, "apps", w.Group)
	assert.Equal(t, "balanced", *w.FitProfile)
	assert.Equal(t, &State{Status: "False", Reason: ptr.To("Tested"), Message: ptr.To("It was tested.")}, w.Ready)
	assert.True(t, *w.TargetFound)
	assert.Equal(t, []string{"HPA"}, w.Autoscalers)
	assert.Equal(t, 1, w.AutoscalerConflicts)
	require.Len(t, w.Autoscaling.Targets, 2)
	assert.Equal(t, "1", *w.Autoscaling.Targets[0].RequestBase)
	assert.Equal(t, "700m", w.Autoscaling.Targets[0].After.AverageValue.String())
	assert.Equal(t, "NoRunningPods", *w.Autoscaling.Targets[1].Reason)
	assert.Equal(t, "Only shown.", *w.Autoscaling.Message)
	saved := w.Autoscaling.Savings
	assert.Equal(t, *w.Replicas, saved.Replicas)
	assert.InDelta(t, 0.6, *saved.CPUCores, 1e-9)
	assert.Nil(t, saved.MemoryGiB, "its target isn't convertible")
	assert.Less(t, saved.Cost.NetPerMonth, w.Savings.Cost.NetPerMonth)
	var convertible WorkloadList
	c.get("/workloads?convertible=true", &convertible)
	assert.InDelta(t, 1.5, convertible.Totals.CPU.NetCores, 1e-9)
	assert.InDelta(t, 0.6, convertible.ConvertedTotals.CPU.NetCores, 1e-9)
	assert.Equal(t, saved.Cost, convertible.ConvertedTotals.Cost)
	assert.Nil(t, list.ConvertedTotals)
	assert.Equal(t, Over, *w.Savings.Direction)
	assert.Equal(t, int32(1), *w.Signals.OomKills)
	assert.Equal(t, "steady", w.ProfileFit.Pattern)
	assert.Equal(t, 3, w.PullRequest.Number)
	assert.Len(t, w.Conditions, 4)
	assert.Equal(t, "It was tested.", *w.KeptInGit)
	assert.Equal(t, "https://git.example/apps", w.WriteBack.Repository, "without credentials")
	assert.Equal(t, "web.yaml", w.WriteBack.Path)
	assert.Equal(t, "recommend", *w.FitProfileMode)
	assert.Equal(t, int32(80), *w.FitProfileMinConfidence)

	var rec2 Recommendation
	c.get(webPath+"/recommendation", &rec2)
	assert.Equal(t, WorkloadIdentity{Cluster: home, Namespace: "apps", Group: "apps", Kind: "Deployment", Name: "web"}, rec2.Workload)
	assert.Equal(t, "250m", rec2.Containers[0].Recommended.Requests.CPU.String())
	assert.Equal(t, "Percentile", *rec2.Strategy)
	assert.Equal(t, "It was tested.", *rec2.KeptInGit)
	assert.Equal(t, "168h0m0s", *rec2.AnalysisWindow)
	assert.InDelta(t, 1.5, *rec2.EstimatedSaving.CPUCores, 1e-9)
	assert.Equal(t, "300m", (*rec2.Usage)[0].P99CPU.String())
	assert.Equal(t, "400Mi", (*rec2.Usage)[0].P95Memory.String())
	assert.Equal(t, "300m", (*rec2.ConfidenceWindows)[0].Containers[0].P95CPU.String())
	assert.Equal(t, int32(3), rec2.Runs.Complete)

	var past History
	c.get(webPath+"/history", &past)
	require.Len(t, past.Items, 2)
	assert.Equal(t, int64(300), *past.Items[0].CPURequestMilli, "oldest first")

	var usage UsageSeries
	c.get(webPath+"/metrics?container=app&resource=cpu&podCount=true&window=2h", &usage)
	assert.Equal(t, "max", usage.Aggregation)
	assert.NotEmpty(t, usage.Points)
	assert.NotEmpty(t, usage.PodCount)
	c.get(webPath+"/metrics?container=app&resource=memory&aggregation=sum", &usage)
	assert.Equal(t, "sum", usage.Aggregation)

	var forecast Forecast
	c.get(webPath+"/forecast?container=app&resource=cpu&horizon=6h", &forecast)
	var scaling ScalingForecastSeries
	c.get(webPath+"/scaling-forecast", &scaling)
	assert.Empty(t, scaling.Forecast)
	assert.NotEmpty(t, forecast.History)
	assert.InDelta(t, 0.95, forecast.Level, 1e-9)

	var changes ChangeList
	c.get("/changes", &changes)
	assert.Equal(t, []int{3, 2, 1}, numbers(changes.Items))
	assert.Equal(t, "168h0m0s", *changes.Items[1].BaselineWindow)
	assert.Equal(t, int32(1), *(*changes.Items[1].Baseline)[0].OOMKills)
	assert.Nil(t, changes.Items[0].Baseline)
	assert.Equal(t, home, changes.Items[0].Workload.Cluster)

	var savings Savings
	c.get("/analytics/savings", &savings)
	require.Len(t, savings.ByCluster, 2)
	assert.Equal(t, "east", savings.ByCluster[0].Cluster)
	assert.Equal(t, home, savings.ByCluster[1].Cluster)
	var gains TopGains
	c.get("/analytics/top-gains", &gains)
	assert.Equal(t, 20, gains.Limit)
	assert.Equal(t, home, gains.ByCPU[0].Cluster)
	var ended ChangeList
	c.get("/changes?phase=verified&phase=closed", &ended)
	require.Len(t, ended.Items, 2)
	var one ChangeDetail
	c.get("/changes/"+ended.Items[0].ID, &one)
	assert.Equal(t, history.Verified, history.Phase(one.Phase))
	assert.Equal(t, history.Verified, history.Phase(one.Events[len(one.Events)-1].Phase))
	assert.Equal(t, "sartor", one.Events[0].Actor.Name)
	c.problem("/changes/none", http.StatusNotFound, auth.CodeNotFound)
	var verified VerifiedSavings
	c.get("/analytics/verified-savings", &verified)
	assert.Equal(t, 1, verified.Counts.Verified)
	assert.Equal(t, home, verified.Changes[0].Cluster)

	for _, query := range []string{"", "?scope=all&window=336h", "?cluster=home"} {
		var fleet Fleet
		c.get("/analytics/fleet"+query, &fleet)
		assert.True(t, fleet.Supported)
		require.Len(t, fleet.Events, 1)
		assert.Equal(t, home, fleet.Events[0].Cluster)
	}

	c.scan()
	var discovery Discovery
	c.get("/discovery", &discovery)
	require.Len(t, discovery.Items, 2)
	assert.Equal(t, ClusterDiscovery{Cluster: "east", State: DiscoveryOff, Message: ptr.To("Only the cluster that Sartor runs in and clusters with an agent are scanned")}, discovery.Items[0])
	assert.Equal(t, DiscoveryReady, discovery.Items[1].State)
	assert.Equal(t, 2, discovery.Items[1].Totals.Workloads)
	assert.NotNil(t, discovery.Items[1].Totals.Cost)
	var found DiscoveredWorkloadList
	c.get("/discovery/workloads", &found)
	require.Len(t, found.Items, 2)
	assert.Equal(t, "gone", found.Items[0].Name)
	assert.Nil(t, found.Items[0].Tailoring)
	assert.Equal(t, &service.TailoringRef{Cluster: home, Namespace: "apps", Name: "web"}, found.Items[1].Tailoring)
	assert.NotNil(t, found.Items[0].Confidence)
	var skipped SkippedWorkloadList
	c.get("/discovery/skipped", &skipped)
	assert.Empty(t, skipped.Items)

	var profiles FitProfileList
	c.get("/fit-profiles", &profiles)
	require.Len(t, profiles.Items, 1)
	assert.Equal(t, 1, profiles.Items[0].Workloads)
	var profile FitProfile
	c.get("/clusters/home/namespaces/apps/fit-profiles/balanced", &profile)
	assert.Equal(t, profiles.Items[0], profile)
	assert.Equal(t, map[string]any{"requestsBufferPercent": 20.0}, *profile.Parameters)
	assert.True(t, profile.Validation.StrategyValid)
	var strategies StrategyList
	c.get("/strategies", &strategies)
	require.NotEmpty(t, strategies.Items)
	var strategy Strategy
	c.get("/strategies/"+strategies.Items[0].Name, &strategy)
	assert.Equal(t, strategies.Items[0], strategy)
	assert.NotEmpty(t, strategy.ParametersSchema)
	var settings Settings
	c.get("/settings", &settings)
	assert.Equal(t, "default", settings.Name)
	assert.Equal(t, ptr.To("http://opencost.example"), settings.OpenCost.URL)
	assert.Equal(t, ptr.To(false), settings.OpenCost.Connected)
	assert.Nil(t, settings.ArgoCD.Connected)
	require.NotNil(t, settings.TargetKinds)
	var integrations IntegrationList
	c.get("/integrations", &integrations)
	var integration IntegrationStatus
	c.get("/integrations/prometheus", &integration)
	assert.Contains(t, integrations.Items, integration)

	var asked url.Values
	answered := c.answered
	c = newTester(t, Options{}, openCost(t, openCostAllocations, &asked))
	c.answered = answered
	var costs Costs
	c.get("/costs", &costs)
	assert.NotEmpty(t, costs.Items)
	var now CurrentCosts
	c.get("/costs/current", &now)
	assert.NotEmpty(t, now.Nodes)

	for _, path := range []string{"/consolidation", "/consolidation/blockers", "/consolidation/nodes"} {
		var nothing map[string]any // TestConsolidation has more.
		c.get(path, &nothing)
	}

	for path, item := range c.spec.Paths.Map() {
		// The others need a database: see TestWebhooks, TestPolicies, TestApplying, TestDraining_Answers and, in cmd/server, TestSignIn.
		if op := item.Get; op != nil && !slices.Contains([]string{"getApplying", "getDraining", "getDrain"}, op.OperationID) && !slices.Contains([]string{"access", "audit", "webhooks", "policies", "sign-in", "alerts", "recorded"}, op.Tags[0]) {
			assert.True(t, c.answered[op.OperationID], "%s was never asked for", path)
		}
	}
}

func TestNothingToShow(t *testing.T) {
	c := newTester(t, Options{})
	var clusters ClusterList
	c.get("/clusters", &clusters)
	assert.Equal(t, []Cluster{{Name: home, Own: true}}, clusters.Items)
	var list WorkloadList
	c.get("/workloads", &list)
	assert.Empty(t, list.Items)
	var changes ChangeList
	c.get("/changes", &changes)
	var savings Savings
	c.get("/analytics/savings", &savings)
	c.problem("/analytics/fleet", http.StatusNotFound, auth.CodeAtelierNotFound)

	// A Tailoring that wasn't analyzed yet.
	c = newTester(t, Options{}, prometheus(t), tailoring("", "apps", "web"))
	var w WorkloadDetail
	c.get(webPath, &w)
	assert.Nil(t, w.Ready)
	assert.Nil(t, w.TargetFound)
	assert.Equal(t, "noAnalysis", *w.Savings.ExcludedReason)
	var rec Recommendation
	c.get(webPath+"/recommendation", &rec)
	assert.Contains(t, rec.Reason, "not been analyzed yet")
	assert.False(t, rec.Applicable)
	var past History
	c.get(webPath+"/history", &past)
	assert.Empty(t, past.Items)
}

func TestRefusedRequests(t *testing.T) {
	kafka := tailoring("", "apps", "bus")
	kafka.Spec.Target.APIVersion, kafka.Spec.Target.Kind = "kafka.strimzi.io/v1", "Kafka"
	c := newTester(t, Options{}, full(), prometheus(t), kafka)
	metrics := webPath + "/metrics?container=app&resource=cpu"
	for path, detail := range map[string]string{
		"/workloads?clusters=a":                                                `no parameter "clusters"`,
		"/clusters?pageSize=5":                                                 `no parameter "pageSize"`,
		"/workloads?direction=over&direction=up":                               `direction: "up"`,
		"/workloads?sort=name":                                                 `sort: "name"`,
		"/workloads?sort=cpu&sort=memory":                                      "sort",
		"/workloads?conflicts=maybe":                                           "conflicts",
		"/workloads?pageSize=0":                                                "pageSize",
		"/workloads?pageSize=1001":                                             "pageSize",
		"/workloads?pageSize=many":                                             "pageSize",
		"/changes?pageSize=0":                                                  "pageSize",
		"/changes?state=draft":                                                 `state: "draft"`,
		"/workloads?search=%zz":                                                "query",
		"/changes?name=%00":                                                    "characters that no name has",
		"/changes?name=%ff":                                                    "characters that no name has",
		"/analytics/top-gains?limit=0":                                         "limit",
		"/analytics/fleet?window=1h":                                           `window: "1h"`,
		"/analytics/fleet?cluster=east&scope=all":                              "clusterLabel",
		webPath + "/metrics":                                                   "container",
		webPath + "/metrics?container=app":                                     "resource",
		webPath + "/metrics?container=&resource=cpu":                           "container",
		webPath + "/metrics?container=a&resource=gpu":                          `resource: "gpu"`,
		metrics + "&window=1000h":                                              "window",
		metrics + "&window=1week":                                              "window",
		webPath + "/forecast?container=app&resource=cpu&horizon=soon":          "horizon",
		webPath + "/forecast?container=app&resource=cpu&horizon=800h":          "horizon",
		webPath + "/forecast?container=app&resource=cpu&confidence=1":          "confidence",
		webPath + "/forecast?container=app&resource=cpu&window=1h&horizon=24h": "shorter than horizon",
	} {
		p := c.problem(path, http.StatusBadRequest, auth.CodeInvalidParameter)
		assert.Contains(t, p.Detail, detail, path)
	}
	for _, path := range []string{
		"", "/", "/nothing", "/workloads/", "/clusters/west", "/clusters/home/namespaces/apps/workloads/Deployment/none",
		"/clusters/home/namespaces/apps/workloads/deployment/web", "/clusters/home/namespaces/apps/workloads/Deployment.extensions/web",
		"/clusters/west/namespaces/apps/workloads/Deployment/web/history", webPath + "?component=a", "/clusters/%00/namespaces/apps/workloads/Deployment/web",
	} {
		c.problem(path, http.StatusNotFound, auth.CodeNotFound)
	}
	c.problem("/clusters/home/namespaces/apps/workloads/Kafka/bus/metrics?container=app&resource=cpu", http.StatusConflict, auth.CodeNotAnalyzed)

	rec := c.send(http.MethodPost, "/workloads")
	assert.Equal(t, "GET, HEAD", rec.Header().Get("Allow"))
	c.problemOf(rec, "/workloads", http.StatusMethodNotAllowed, auth.CodeMethodNotAllowed)
	c.problemOf(c.send(http.MethodDelete, "/nothing"), "/nothing", http.StatusNotFound, auth.CodeNotFound)
	assert.Equal(t, http.StatusOK, c.send(http.MethodHead, "/workloads").Code)
}

func TestProblemOf(t *testing.T) {
	expired, cancel := context.WithDeadline(t.Context(), time.Now())
	defer cancel()
	for _, test := range []struct {
		ctx    context.Context
		err    error
		status int
		code   string
	}{
		{t.Context(), &service.TimeoutError{}, http.StatusGatewayTimeout, auth.CodeTimeout},
		{expired, errors.New("canceled"), http.StatusGatewayTimeout, auth.CodeTimeout},
		{t.Context(), errors.New("other"), http.StatusInternalServerError, auth.CodeInternal},
		{t.Context(), fmt.Errorf("reading: %w", database.ErrUnavailable), http.StatusServiceUnavailable, auth.CodeDatabaseUnavailable},
	} {
		p := problemOf(test.ctx, test.err)
		assert.Equal(t, test.status, p.Status)
		assert.Equal(t, test.code, p.Code)
	}
}

func TestBackendFails(t *testing.T) {
	atelier := prometheus(t)
	atelier.Spec.Prometheus.URL = "http://127.0.0.1:1"
	c := newTester(t, Options{}, full(), atelier)
	c.problem(webPath+"/metrics?container=app&resource=cpu", http.StatusInternalServerError, auth.CodeInternal)

	// With a cluster label the metrics need the name of the cluster, which a
	// Tailoring without one doesn't have.
	atelier = prometheus(t)
	atelier.Spec.Prometheus.ClusterLabel = "cluster"
	east := analyzed("east", "shop", "cart", "2")
	c = newTester(t, Options{}, full(), east, atelier)
	c.problem(webPath+"/metrics?container=app&resource=cpu", http.StatusBadRequest, auth.CodeInvalidParameter)
	var usage UsageSeries
	c.get("/clusters/east/namespaces/shop/workloads/Deployment/cart/metrics?container=app&resource=cpu", &usage)
	var fleet Fleet
	c.get("/analytics/fleet", &fleet)
	assert.Equal(t, 1, fleet.Workloads)
	assert.Equal(t, 1, fleet.Excluded.InvalidTarget)
	c.get("/analytics/fleet?cluster=home", &fleet)
	assert.Equal(t, 0, fleet.Workloads)
	assert.Equal(t, 1, fleet.Excluded.InvalidTarget, "it is in the cluster that was asked for")
}

// brokenAnswer is a connection that breaks after the header.
type brokenAnswer struct {
	header   http.Header
	statuses []int
}

func (b *brokenAnswer) Header() http.Header { return b.header }

func (b *brokenAnswer) WriteHeader(status int) { b.statuses = append(b.statuses, status) }

func (b *brokenAnswer) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// TestAnswer_Broken has an answer that can't be finished. No other one follows.
func TestAnswer_Broken(t *testing.T) {
	c := newTester(t, Options{}, full(), balanced())
	w := &brokenAnswer{header: http.Header{}}
	c.ServeHTTP(w, httptest.NewRequest(http.MethodGet, auth.PathV2+"/server-info", nil))
	assert.Equal(t, []int{http.StatusOK}, w.statuses)
	assert.Equal(t, "application/json", w.header.Get("Content-Type"))
}
