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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/scan"
	"github.com/sartorproj/sartor/internal/service"
)

func deployment(namespace, name string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](2), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi"),
			}}}},
		}}},
	}
}

// balanced is the Fit Profile that the Tailorings use, with everything in it.
func balanced() *autoscalingv1alpha1.FitProfile {
	at := metav1.NewTime(newest)
	return &autoscalingv1alpha1.FitProfile{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "balanced", CreationTimestamp: at},
		Spec: autoscalingv1alpha1.FitProfileSpec{
			Strategy: "percentile", DisplayName: "Balanced", Description: "For most workloads.", Priority: 3,
			Parameters:          &runtime.RawExtension{Raw: []byte(`{"requestsBufferPercent":20}`)},
			SafetyRailsOverride: &autoscalingv1alpha1.SafetyRailsConfig{MinCPU: ptr.To(resource.MustParse("50m"))},
			Labels:              map[string]string{"tier": "web"},
		},
		Status: autoscalingv1alpha1.FitProfileStatus{StrategyValid: true, ParametersValid: true, LastValidated: &at},
	}
}

// atelier fills in everything that the settings show.
func atelier(a *autoscalingv1alpha1.Atelier) *autoscalingv1alpha1.Atelier {
	at := metav1.NewTime(newest)
	a.Spec.GitProvider.Type = "github"
	a.Spec.SafetyRails = &autoscalingv1alpha1.SafetyRailsConfig{MaxMemory: ptr.To(resource.MustParse("64Gi"))}
	a.Spec.PRSettings = &autoscalingv1alpha1.PRSettingsConfig{
		CooldownPeriod: autoscalingv1alpha1.NewDuration(24 * time.Hour), MinChangePercent: ptr.To[int32](15), BaseBranch: "main", BranchPrefix: "sartor/", Labels: []string{"resources"},
	}
	a.Spec.ArgoCD = &autoscalingv1alpha1.ArgoCDConfig{Enabled: true, ServerURL: "https://user:hunter2@argocd.example"}
	a.Spec.Flux = &autoscalingv1alpha1.FluxConfig{Enabled: true}
	a.Spec.OpenCost = &autoscalingv1alpha1.OpenCostConfig{Enabled: true, URL: "http://opencost.example"}
	a.Spec.DefaultAnalysisWindow = autoscalingv1alpha1.NewDuration(168 * time.Hour)
	a.Spec.RecommendationPolicy = &autoscalingv1alpha1.RecommendationPolicy{}
	a.Status.LastOpenCostCheck = &at
	a.Status.TargetKinds = []autoscalingv1alpha1.TargetKindStatus{{
		Definition: "argo-rollouts", Preset: true, Group: "argoproj.io", Kind: "Rollout", Version: "v1alpha1", State: "Active", Message: "-",
	}}
	return a
}

// scan waits for the first scan of the cluster.
func (t *tester) scan() {
	t.Helper()
	t.service.StartDiscovery(t.Context(), service.DiscoveryOptions{Interval: time.Hour})
	require.Eventually(t, func() bool {
		d, err := t.service.Discovery()
		return assert.NoError(t, err) && (d.Report != nil || d.Error != "")
	}, 20*time.Second, 5*time.Millisecond)
}

// scanned is a cluster with n Deployments, of which every second has a
// Tailoring, and one that is scaled to zero.
func scanned(t *testing.T, o Options, n int) *tester {
	idle := deployment("apps", "idle")
	idle.Spec.Replicas = ptr.To[int32](0)
	c := newTester(t, o, atelier(prometheus(t)), idle)
	for i := range n {
		name := fmt.Sprintf("web-%02d", i)
		d := deployment([]string{"apps", "shop"}[i%2], name)
		d.Spec.Replicas = ptr.To(int32(1 + i))
		require.NoError(t, c.k8s.Create(t.Context(), d))
		if i%2 == 0 {
			require.NoError(t, c.k8s.Create(t.Context(), tailoring("", "apps", name)))
		}
	}
	// The same names in another cluster are other workloads.
	require.NoError(t, c.k8s.Create(t.Context(), tailoring("east", "shop", "web-01")))
	c.scan()
	return c
}

func foundNames(items []DiscoveredWorkload) []string {
	names := make([]string, 0, len(items))
	for _, w := range items {
		names = append(names, w.Namespace+"/"+w.Name)
	}
	return names
}

func TestDiscoveredWorkloads(t *testing.T) {
	c := scanned(t, Options{}, 6)
	for query, want := range map[string][]string{
		"":                                      {"apps/web-00", "apps/web-02", "apps/web-04", "shop/web-01", "shop/web-03", "shop/web-05"},
		"?sort=cpu&order=desc":                  {"shop/web-05", "apps/web-04", "shop/web-03", "apps/web-02", "shop/web-01", "apps/web-00"},
		"?sort=memory":                          {"apps/web-00", "shop/web-01", "apps/web-02", "shop/web-03", "apps/web-04", "shop/web-05"},
		"?sort=cost&namespace=shop":             {"shop/web-01", "shop/web-03", "shop/web-05"},
		"?managed=true":                         {"apps/web-00", "apps/web-02", "apps/web-04"},
		"?managed=false&search=WEB-0":           {"shop/web-01", "shop/web-03", "shop/web-05"},
		"?kind=Deployment.apps&search=-05":      {"shop/web-05"},
		"?kind=StatefulSet":                     {},
		"?cluster=east":                         {},
		"?cluster=east&cluster=home&search=-00": {"apps/web-00"},
	} {
		var list DiscoveredWorkloadList
		c.get("/discovery/workloads"+query, &list)
		assert.Equal(t, want, foundNames(list.Items), query)
		assert.Equal(t, len(want), list.Total, query)

		paged := []string{}
		next := "/discovery/workloads" + withQuery(query) + "pageSize=2"
		for path := next; path != ""; {
			c.get(path, &list)
			assert.LessOrEqual(t, len(list.Items), 2)
			assert.Equal(t, len(want), list.Total)
			paged = append(paged, foundNames(list.Items)...)
			path = ""
			if list.NextPageToken != nil {
				path = next + "&pageToken=" + *list.NextPageToken
			}
		}
		assert.Equal(t, want, paged, query)
	}

	var all DiscoveredWorkloadList
	c.get("/discovery/workloads", &all)
	for _, w := range all.Items {
		require.NotNil(t, w.Usage, w.Name)
		require.Len(t, *w.Usage, 1, w.Name)
		usage := (*w.Usage)[0]
		assert.Equal(t, []string{"app", "500m", "500m"}, []string{usage.Name, usage.P95CPU.String(), usage.P99CPU.String()}, "what the metrics say")
	}

	var skipped SkippedWorkloadList
	c.get("/discovery/skipped?kind=Deployment&namespace=apps", &skipped)
	assert.Equal(t, 1, skipped.Total)
	assert.Equal(t, []SkippedWorkload{{
		Workload: WorkloadIdentity{Cluster: home, Namespace: "apps", Group: "apps", Kind: "Deployment", Name: "idle"}, Reason: "scaledToZero",
	}}, skipped.Items)
	for _, query := range []string{"?namespace=shop", "?cluster=east"} {
		c.get("/discovery/skipped"+query, &skipped)
		assert.Empty(t, skipped.Items, query)
	}

	c.problem("/discovery/workloads?pageSize=0", http.StatusBadRequest, "invalid_parameter")
	c.problem("/discovery/workloads?sort=name", http.StatusBadRequest, "invalid_parameter")
	c.problem("/discovery/workloads?pageToken=x", http.StatusBadRequest, "invalid_page_token")
	c.problem("/discovery/skipped?pageSize=0", http.StatusBadRequest, "invalid_parameter")
	c.problem("/discovery/skipped?pageToken=x", http.StatusBadRequest, "invalid_page_token")
}

func withQuery(query string) string {
	if query == "" {
		return "?"
	}
	return query + "&"
}

func TestDiscoveryStates(t *testing.T) {
	c := newTester(t, Options{}, deployment("apps", "web"))
	state := func() ClusterDiscovery {
		var d Discovery
		c.get("/discovery", &d)
		require.Len(t, d.Items, 1)
		return d.Items[0]
	}
	off := state()
	assert.Equal(t, DiscoveryOff, off.State)
	assert.Contains(t, *off.Message, "--auto-discover")
	var info ServerInfo
	c.get("/server-info", &info)
	assert.Contains(t, missing(info), "discovery")
	var found DiscoveredWorkloadList
	c.get("/discovery/workloads", &found)
	assert.Empty(t, found.Items)
	var skipped SkippedWorkloadList
	c.get("/discovery/skipped", &skipped)
	assert.Empty(t, skipped.Items)

	c.scan()
	failed := state()
	assert.Equal(t, DiscoveryFailed, failed.State)
	assert.Contains(t, *failed.Message, "there is no Atelier")
	assert.NotNil(t, failed.FailedAt)
	assert.Nil(t, failed.Totals)
	c.get("/server-info", &info)
	assert.NotContains(t, missing(info), "discovery")
}

func missing(info ServerInfo) []string {
	features := make([]string, 0, len(info.Missing))
	for _, m := range info.Missing {
		features = append(features, m.Feature)
	}
	return features
}

// TestDiscoveryPendingAndStale has a scan that waits, and a later one that fails.
func TestDiscoveryPendingAndStale(t *testing.T) {
	answer := make(chan int)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case status := <-answer:
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[0,"1"]}]}}`)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(backend.Close)
	a := prometheus(t)
	a.Spec.Prometheus.URL = strings.Replace(backend.URL, "http://", "http://user:hunter2@", 1)
	c := newTester(t, Options{}, a)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.service.StartDiscovery(ctx, service.DiscoveryOptions{Interval: time.Second})
	state := func() ClusterDiscovery {
		rec := c.send(http.MethodGet, "/discovery")
		assert.NotContains(t, rec.Body.String(), "hunter2")
		var d Discovery
		c.get("/discovery", &d)
		return d.Items[0]
	}
	assert.Equal(t, ClusterDiscovery{Cluster: home, State: DiscoveryPending}, state())
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case answer <- http.StatusOK:
			case <-stop:
				return
			}
		}
	}()
	require.Eventually(t, func() bool { return state().State == DiscoveryReady }, 20*time.Second, 10*time.Millisecond)
	close(stop)
	go func() {
		for {
			select {
			case answer <- http.StatusBadGateway:
			case <-ctx.Done():
				return
			}
		}
	}()
	require.Eventually(t, func() bool { return state().FailedAt != nil }, 20*time.Second, 10*time.Millisecond)
	stale := state()
	assert.Equal(t, DiscoveryReady, stale.State)
	assert.NotNil(t, stale.Totals)
	assert.NotEmpty(t, *stale.Message)
}

func TestFitProfiles(t *testing.T) {
	invalid := balanced()
	invalid.Namespace, invalid.Name = "shop", "wrong"
	invalid.Spec.Parameters.Raw = []byte(`[]`)
	invalid.Status = autoscalingv1alpha1.FitProfileStatus{}
	shared := tailoring("", "shop", "cart")
	shared.Spec.FitProfileRef.Namespace = "apps"
	c := newTester(t, Options{}, invalid, balanced(), tailoring("", "apps", "web"), tailoring("east", "apps", "web-2"), shared, tailoring("", "shop", "new"))
	var list FitProfileList
	c.get("/fit-profiles", &list)
	require.Len(t, list.Items, 2)
	assert.Equal(t, 3, list.Items[0].Workloads)
	assert.Equal(t, "wrong", list.Items[1].Name)
	assert.Zero(t, list.Items[1].Workloads)
	assert.Nil(t, list.Items[1].Parameters)
	assert.Nil(t, list.Items[1].Validation)
	c.get("/fit-profiles?namespace=shop", &list)
	assert.Len(t, list.Items, 1)
	c.get("/fit-profiles?cluster=east", &list)
	assert.Empty(t, list.Items)
	c.problem("/clusters/east/namespaces/apps/fit-profiles/balanced", http.StatusNotFound, "not_found")
	c.problem("/clusters/home/namespaces/apps/fit-profiles/none", http.StatusNotFound, "not_found")
	c.problem("/strategies/none", http.StatusNotFound, "not_found")
}

func TestSettings(t *testing.T) {
	newTester(t, Options{}).problem("/settings", http.StatusNotFound, "atelier_not_found")

	a := atelier(prometheus(t))
	a.Spec.Prometheus.URL = "http://user:hunter2@prometheus.example?token=hunter2"
	a.Spec.OpenCost.URL = "http://user:hunter2@opencost.example"
	a.Status.Conditions = []metav1.Condition{{
		Type: "GitProviderConnected", Status: metav1.ConditionFalse, Reason: "Failed", Message: "Get https://user:hunter2@git.example: refused", LastTransitionTime: metav1.Now(),
	}, {
		Type: "PrometheusConnected", Status: metav1.ConditionFalse, Reason: "Failed", Message: "Get http://user:hunter2@prometheus.example?token=hunter2: refused", LastTransitionTime: metav1.Now(),
	}}
	c := newTester(t, Options{}, a)
	assert.NotContains(t, c.send(http.MethodGet, "/settings").Body.String(), "hunter2")
	var s Settings
	c.get("/settings", &s)
	assert.Equal(t, "Failed", *s.GitProvider.Reason)
	assert.False(t, *s.GitProvider.Connected, "a controller always says it")
	assert.Nil(t, s.GitProvider.CheckedAt)
	assert.Contains(t, s.MetricsSource.Message, "refused")

	a = prometheus(t)
	newTester(t, Options{}, a).get("/settings", &s)
	assert.Equal(t, Integration{}, s.OpenCost)
	assert.Nil(t, s.TargetKinds)
}

// TestDiscoveryAndSettingsOfLimitedKeys uses keys for one of the clusters.
func TestDiscoveryAndSettingsOfLimitedKeys(t *testing.T) {
	db := databasetest.New(t)
	c := scanned(t, Options{Database: db}, 2)
	require.NoError(t, c.k8s.Create(t.Context(), balanced()))
	ownKey, eastKey := limitedKey(t, db, home), limitedKey(t, db, "east")

	var d Discovery
	c.get("/discovery", &d, "X-API-Key", ownKey)
	require.Len(t, d.Items, 1)
	assert.Equal(t, home, d.Items[0].Cluster)
	assert.Nil(t, d.Items[0].Gpu)
	c.get("/discovery", &d, "X-API-Key", eastKey)
	require.Len(t, d.Items, 1)
	assert.Equal(t, DiscoveryOff, d.Items[0].State)

	var found DiscoveredWorkloadList
	c.get("/discovery/workloads", &found, "X-API-Key", ownKey)
	assert.Len(t, found.Items, 2)
	c.get("/discovery/workloads", &found, "X-API-Key", eastKey)
	assert.Empty(t, found.Items)
	assert.Zero(t, found.Total)
	var skipped SkippedWorkloadList
	c.get("/discovery/skipped", &skipped, "X-API-Key", eastKey)
	assert.Empty(t, skipped.Items)
	var profiles FitProfileList
	c.get("/fit-profiles", &profiles, "X-API-Key", ownKey)
	require.Len(t, profiles.Items, 1)
	assert.Equal(t, 1, profiles.Items[0].Workloads, "the workload in the other cluster is not counted")
	c.get("/fit-profiles", &profiles, "X-API-Key", eastKey)
	assert.Empty(t, profiles.Items)
	for _, path := range []string{
		"/discovery?cluster=home", "/discovery/workloads?cluster=home", "/discovery/skipped?cluster=home", "/fit-profiles?cluster=home",
		"/clusters/home/namespaces/apps/fit-profiles/balanced",
	} {
		c.problem(path, http.StatusForbidden, "forbidden", "X-API-Key", eastKey)
	}

	var strategies StrategyList
	c.get("/strategies", &strategies, "X-API-Key", eastKey)
	assert.NotEmpty(t, strategies.Items)
	var s Settings
	c.get("/settings", &s, "X-API-Key", ownKey)
	assert.NotNil(t, s.TargetKinds)
	c.get("/settings", &s, "X-API-Key", eastKey)
	assert.Equal(t, "default", s.Name)
	assert.Nil(t, s.TargetKinds)
}

func limitedKey(t *testing.T, db *database.DB, cluster string) string {
	t.Helper()
	token, _, err := apikey.NewStore(db).Create(t.Context(), apikey.Key{
		Name: cluster, Role: access.Viewer, Clusters: []string{cluster}, CreatedBy: actor.Actor{Kind: actor.System},
	}, time.Hour)
	require.NoError(t, err)
	return token
}

// TestFleetDiscovery has a scan of the own cluster and of one with an agent, and
// clusters without one.
func TestFleetDiscovery(t *testing.T) {
	c := newFleetTester(t, atelier(prometheus(t)), deployment("apps", "web"), tailoring("elsewhere", "apps", "web"))
	state := func(cluster string) ClusterDiscovery {
		t.Helper()
		var got Discovery
		c.get("/discovery?cluster="+cluster, &got)
		require.Len(t, got.Items, 1)
		return got.Items[0]
	}
	c.cluster("east", []*autoscalingv1alpha1.Tailoring{analyzed("", "apps", "web", "2")})
	c.cluster("west", nil)
	assert.Equal(t, DiscoveryOff, state("east").State)
	assert.Contains(t, *state("east").Message, "--auto-discover")

	c.scan()
	c.fleet.Discovery = &service.DiscoveryOptions{Interval: time.Hour}
	assert.Equal(t, DiscoveryPending, state("east").State)
	assert.Equal(t, DiscoveryReady, state(home).State)
	assert.Equal(t, DiscoveryOff, state("elsewhere").State)
	assert.Contains(t, *state("elsewhere").Message, "clusters with an agent")

	own, err := c.service.Discovery()
	require.NoError(t, err)
	report := *own.Report
	report.Skipped = []scan.Skipped{{Namespace: "apps", Kind: "Deployment", Name: "idle", Reason: "ScaledToZero"}}
	content, err := json.Marshal(report)
	require.NoError(t, err)
	_, err = c.db.Exec(t.Context(), `INSERT INTO discovery_reports (cluster_id, report, generated_at, error, failed_at)
		SELECT id, CASE name WHEN 'east' THEN $1::json END, CASE name WHEN 'east' THEN now() END, 'no route', now()
		FROM clusters WHERE name IN ('east', 'west')`, string(content))
	require.NoError(t, err)
	assert.Equal(t, DiscoveryReady, state("east").State)
	assert.Equal(t, "no route", *state("east").Message)
	assert.Equal(t, DiscoveryFailed, state("west").State)

	for query, want := range map[string][]string{
		"":                {"east apps/web true", "home apps/web false"},
		"?cluster=east":   {"east apps/web true"},
		"?cluster=west":   {},
		"?managed=false":  {"home apps/web false"},
		"?namespace=shop": {},
	} {
		var list DiscoveredWorkloadList
		c.get("/discovery/workloads"+query, &list)
		got := make([]string, 0, len(list.Items))
		for _, w := range list.Items {
			got = append(got, fmt.Sprintf("%s %s/%s %t", w.Cluster, w.Namespace, w.Name, w.Tailoring != nil))
		}
		assert.Equal(t, want, got, query)
	}
	var skipped SkippedWorkloadList
	c.get("/discovery/skipped", &skipped)
	require.Len(t, skipped.Items, 1)
	assert.Equal(t, "east", skipped.Items[0].Workload.Cluster)
	assert.Equal(t, "ScaledToZero", skipped.Items[0].Reason)

	c.handler.Fleet = nil
	c.handler.Agents = clusters.NewStore(c.db)
	assert.Contains(t, *state("east").Message, "--enable-analysis")
}
