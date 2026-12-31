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
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// fleetTester is a server that analyzes the clusters with an agent.
type fleetTester struct {
	*tester
	db     *database.DB
	agents *fleettest.Agents
	fleet  *fleet.Fleet
}

func newFleetTester(t *testing.T, objs ...client.Object) *fleetTester {
	t.Helper()
	return newFleetTesterOn(t, databasetest.New(t), objs...)
}

func newFleetTesterOn(t *testing.T, db *database.DB, objs ...client.Object) *fleetTester {
	t.Helper()
	kube, agents := fakeClient(objs...), fleettest.NewAgents()
	f := fleet.New(fleet.Options{
		DB: db, Clusters: clusters.NewStore(db), Agents: agents, Kubernetes: kube, Own: store.Kubernetes{Client: kube},
		Cluster: home, Log: logr.Discard(),
	})
	// It has no keys, because what they allow is tested elsewhere.
	c := newTesterFor(t, Options{Agents: clusters.NewStore(db), Fleet: f}, kube)
	return &fleetTester{tester: c, db: db, agents: agents, fleet: f}
}

// cluster connects a cluster with these Tailorings and their results, and other objects.
func (f *fleetTester) cluster(name string, tailorings []*autoscalingv1alpha1.Tailoring, others ...client.Object) *fleettest.Cluster {
	f.Helper()
	objects := others
	for _, t := range tailorings {
		objects = append(objects, t)
	}
	c := fleettest.NewCluster(f.T, f.db, name, objects...)
	c.Results(f.T, tailorings...)
	return c
}

// TestFleetWorkloads has the same workload in three clusters.
func TestFleetWorkloads(t *testing.T) {
	c := newFleetTester(t, full())
	remote := analyzed("west", "apps", "web", "3")
	remote.Name = "remote"
	c.cluster("east", []*autoscalingv1alpha1.Tailoring{analyzed("", "apps", "web", "2"), remote})
	west := analyzed("", "apps", "web", "4")
	c.cluster("west", []*autoscalingv1alpha1.Tailoring{west})

	var list WorkloadList
	c.get("/workloads", &list)
	require.Len(t, list.Items, 3)
	for i, want := range []struct {
		cluster string
		cpu     string
		others  []service.TailoringRef
	}{
		{cluster: "east", cpu: "2"},
		{cluster: home, cpu: "250m"},
		{cluster: "west", cpu: "4", others: []service.TailoringRef{{Cluster: "east", Namespace: "apps", Name: "remote"}}},
	} {
		w := list.Items[i]
		assert.Equal(t, want.cluster, w.Cluster)
		assert.Equal(t, &service.TailoringRef{Cluster: want.cluster, Namespace: "apps", Name: "web"}, w.Tailoring)
		assert.ElementsMatch(t, want.others, value(w.OtherTailorings, nil))
		var r Recommendation
		c.get("/clusters/"+want.cluster+"/namespaces/apps/workloads/Deployment/web/recommendation", &r)
		assert.Equal(t, want.cpu, r.Containers[0].Recommended.Requests.CPU.String())
		assert.Equal(t, w.Tailoring, r.Tailoring)
	}
	var overview ClusterList
	c.get("/clusters", &overview)
	require.Len(t, overview.Items, 3)
	for _, item := range overview.Items {
		assert.Equal(t, 1, item.Workloads, item.Name)
	}
}

// backend is a metrics backend that knows what it was asked.
type backend struct {
	url string

	mu      sync.Mutex
	queries []string
}

func newBackend(t *testing.T) *backend {
	t.Helper()
	target, err := url.Parse(prometheus(t).Spec.Prometheus.URL)
	require.NoError(t, err)
	b := &backend{}
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		form, _ := url.ParseQuery(string(body) + "&" + r.URL.RawQuery)
		b.mu.Lock()
		b.queries = append(b.queries, form.Get("query"))
		b.mu.Unlock()
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	b.url = srv.URL
	return b
}

// asked returns the queries since the last call.
func (b *backend) asked() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	all := strings.Join(b.queries, "\n")
	b.queries = nil
	return all
}

func atelierOf(b *backend, label string) *autoscalingv1alpha1.Atelier {
	return &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "atelier"},
		Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: b.url, ClusterLabel: label}},
	}
}

func webOf(cluster string) string {
	return "/clusters/" + cluster + "/namespaces/apps/workloads/Deployment/web"
}

// TestFleetUsage has a cluster whose agent has the metrics, one with central ones
// under another name, and the own one with a controller.
func TestFleetUsage(t *testing.T) {
	central, eastern := newBackend(t), newBackend(t)
	own := full()
	own.Spec.Target.Cluster, own.Status.ObservedTarget.Cluster = "prod-home", "prod-home"
	c := newFleetTester(t, atelierOf(central, "cluster"), own)
	east := c.cluster("east", []*autoscalingv1alpha1.Tailoring{full()})
	c.cluster("west", []*autoscalingv1alpha1.Tailoring{full()})
	c.agents.Connect("east", eastern.url)
	metricsOf := clusters.MetricsCentral
	label := "prod-west"
	require.NoError(t, clusters.NewStore(c.db).SetMetrics(t.Context(), "west", &metricsOf, &label, actor.Actor{Kind: actor.System}))
	require.NoError(t, clusters.NewStore(c.db).SetMetricsCheck(t.Context(), east.ID, "no route"))

	for _, path := range []string{"/metrics?container=app&resource=cpu", "/forecast?container=app&resource=cpu&window=24h&horizon=1h"} {
		var got map[string]any
		c.get(webOf("east")+path, &got)
		assert.Empty(t, central.asked(), path)
		asked := eastern.asked()
		assert.Contains(t, asked, `namespace="apps"`)
		assert.NotContains(t, asked, "cluster=")

		c.get(webOf("west")+path, &got)
		assert.Empty(t, eastern.asked(), path)
		assert.Contains(t, central.asked(), `cluster="prod-west"`, path)

		c.get(webOf("prod-home")+path, &got)
		assert.Contains(t, central.asked(), `cluster="prod-home"`, path)
	}

	var chart Fleet
	c.get("/analytics/fleet?cluster=east", &chart)
	assert.Equal(t, 1, chart.Workloads)
	assert.NotNil(t, chart.CPU)
	assert.Nil(t, chart.NotCovered)
	require.Len(t, chart.Events, 1)
	assert.Equal(t, "east", chart.Events[0].Cluster)
	assert.Empty(t, central.asked())
	assert.NotContains(t, eastern.asked(), "cluster=")

	c.get("/analytics/fleet", &chart)
	assert.Equal(t, 2, chart.Workloads)
	assert.Equal(t, []string{"east"}, chart.NotCovered)
	assert.ElementsMatch(t, []string{"west", "prod-home"}, []string{chart.Events[0].Cluster, chart.Events[1].Cluster})
	assert.Contains(t, central.asked(), "prod-west")

	c.get("/analytics/fleet?cluster=west&cluster=east", &chart)
	assert.Equal(t, 1, chart.Workloads)
	assert.Equal(t, []string{"east"}, chart.NotCovered)
	asked := central.asked()
	assert.NotContains(t, asked, "prod-home")
	assert.Empty(t, eastern.asked())

	var one Cluster
	c.get("/clusters/west", &one)
	assert.Equal(t, AgentMetrics{Source: MetricsFromCentral, Configured: "central", Label: "prod-west"}, *one.Agent.Metrics)
	c.get("/clusters/east", &one)
	assert.Equal(t, MetricsFromAgent, one.Agent.Metrics.Source)
	assert.Equal(t, "no route", *one.Agent.Metrics.Error)
	require.Len(t, one.Agent.Problems, 1)
	assert.Equal(t, "metricsUnavailable", one.Agent.Problems[0].Code)

	c.agents.Disconnect("east")
	for _, path := range []string{webOf("east") + "/metrics?container=app&resource=cpu", webOf("east") + "/forecast?container=app&resource=cpu"} {
		c.problem(path, http.StatusServiceUnavailable, auth.CodeAgentUnavailable)
	}
}

// TestFleetUsage_Unlabelled has central metrics of one cluster only.
func TestFleetUsage_Unlabelled(t *testing.T) {
	central := newBackend(t)
	c := newFleetTester(t, atelierOf(central, ""))
	c.cluster("east", []*autoscalingv1alpha1.Tailoring{full()})
	c.cluster("west", []*autoscalingv1alpha1.Tailoring{full()})
	c.cluster(home, []*autoscalingv1alpha1.Tailoring{full()})
	source := clusters.MetricsCentral
	for _, name := range []string{"west", home} {
		require.NoError(t, clusters.NewStore(c.db).SetMetrics(t.Context(), name, &source, nil, actor.Actor{Kind: actor.System}))
	}
	c.problem(webOf("west")+"/metrics?container=app&resource=cpu", http.StatusServiceUnavailable, auth.CodeMetricsUnavailable)
	var got map[string]any
	c.get(webOf(home)+"/metrics?container=app&resource=cpu", &got)
	assert.NotContains(t, central.asked(), "cluster=")

	var chart Fleet
	c.get("/analytics/fleet", &chart)
	assert.Equal(t, 1, chart.Workloads)
	assert.Equal(t, 1, chart.Excluded.InvalidTarget, "west can't be told apart")
	assert.Equal(t, []string{"east"}, chart.NotCovered)
	c.get("/analytics/fleet?cluster="+home, &chart)
	assert.Equal(t, 1, chart.Workloads)
	assert.Nil(t, chart.NotCovered)
	c.agents.Connect("north", "")
	c.cluster("north", nil)
	central.asked()
	c.get("/analytics/fleet?scope=all&cluster=east&cluster=north", &chart)
	assert.Zero(t, chart.Workloads)
	assert.Equal(t, []string{"east", "north"}, chart.NotCovered)
	assert.Empty(t, central.asked())
}

func TestFleetFitProfiles(t *testing.T) {
	ours, theirs, wrong := balanced(), balanced(), balanced()
	wrong.Name, wrong.Spec.Parameters = "wrong", &runtime.RawExtension{Raw: []byte(`{"requestsBufferPercent":5000}`)}
	c := newFleetTester(t, ours)
	user := full()
	user.Spec.FitProfileRef = autoscalingv1alpha1.FitProfileRef{Name: theirs.Name, Namespace: theirs.Namespace}
	c.cluster("east", []*autoscalingv1alpha1.Tailoring{user}, theirs, wrong)

	var list FitProfileList
	c.get("/fit-profiles", &list)
	require.Len(t, list.Items, 3)
	assert.Equal(t, []string{"east", "east", home}, []string{list.Items[0].Cluster, list.Items[1].Cluster, list.Items[2].Cluster})
	assert.Equal(t, 1, list.Items[0].Workloads)
	assert.Zero(t, list.Items[2].Workloads, "it has the same name in another cluster")
	assert.True(t, list.Items[0].Validation.ParametersValid)
	c.get("/fit-profiles?cluster=east&namespace="+theirs.Namespace, &list)
	assert.Len(t, list.Items, 2)

	var one FitProfile
	c.get("/clusters/east/namespaces/"+theirs.Namespace+"/fit-profiles/wrong", &one)
	assert.False(t, one.Validation.ParametersValid)
	assert.True(t, one.Validation.StrategyValid)
	assert.NotEmpty(t, *one.Validation.Message)
	c.problem("/clusters/"+home+"/namespaces/"+theirs.Namespace+"/fit-profiles/wrong", http.StatusNotFound, auth.CodeNotFound)
}

func TestServerInfoLate(t *testing.T) {
	db := databasetest.New(t)
	east := fleettest.NewCluster(t, db, "east", bareDeployment("web", nil))
	c := newPolicyTester(t, db)
	key := newKey(t, db, access.Viewer)
	problems := func() []ServerProblem {
		t.Helper()
		var info ServerInfo
		c.get("/server-info", &info, key...)
		if info.Problems == nil {
			return nil
		}
		return *info.Problems
	}
	assert.Empty(t, problems())
	_, err := db.Exec(t.Context(), `INSERT INTO jobs (kind, key, cluster_id, version, attempt, run_at)
		VALUES ('analyze', 'a', $1, '', 1, now() - interval '2 hours')`, east.ID)
	require.NoError(t, err)
	found := problems()
	require.Len(t, found, 1)
	assert.Equal(t, "analysesLate", found[0].Code)
	assert.Contains(t, found[0].Message, "2h0m")
	assert.NotContains(t, found[0].Message, "east", "a key can be limited to other clusters")
}
