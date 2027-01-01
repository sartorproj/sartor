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

package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/store"
)

const appNamespace = "payments"

func tailoring(name string) *autoscalingv1alpha1.Tailoring {
	return &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: name, Generation: 1},
		Spec: autoscalingv1alpha1.TailoringSpec{
			Target:    autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: name},
			WriteBack: autoscalingv1alpha1.WriteBackConfig{Type: autoscalingv1alpha1.WriteBackTypeRaw, Path: "x.yaml"},
		},
	}
}

func deployment(name string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: name},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("1Gi"),
			}},
		}}}}},
	}
}

func usage(cpu float64) *fleettest.Prometheus {
	return &fleettest.Prometheus{Containers: []string{"app"}, CPU: cpu, Memory: 300 << 20}
}

type fixture struct {
	t      *testing.T
	url    string
	db     *database.DB
	agents *fleettest.Agents
	// atelier can be changed before the first server.
	atelier *autoscalingv1alpha1.Atelier
	// gitProvider is what servers write to, if any.
	gitProvider provider.Provider
	// own is in the cluster of the servers.
	own []client.Object
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	url := databasetest.URL(t)
	return &fixture{
		t: t, url: url, db: databasetest.Connect(t, url), agents: fleettest.NewAgents(),
		atelier: &autoscalingv1alpha1.Atelier{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: "http://central.invalid"}},
		},
	}
}

func (f *fixture) cluster(name string, prometheus *fleettest.Prometheus, objects ...client.Object) *fleettest.Cluster {
	f.t.Helper()
	c := fleettest.NewCluster(f.t, f.db, name, objects...)
	url := ""
	if prometheus != nil {
		url = prometheus.Start(f.t)
	}
	f.agents.Connect(name, url)
	return c
}

func (f *fixture) server(db *database.DB) *Fleet {
	f.t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "sartor", Name: "git"}, Data: map[string][]byte{"token": []byte("t")}}
	kube := fake.NewClientBuilder().WithScheme(fleettest.Scheme(f.t)).WithObjects(append(f.own, f.atelier, secret)...).Build()
	git := f.gitProvider
	return New(Options{
		WriteToGit: git != nil, NewGitProvider: func(provider.Config) (provider.Provider, error) { return git, nil },
		DB: db, Clusters: clusters.NewStore(db), Agents: f.agents, Kubernetes: kube, Namespace: "sartor",
		Own: store.Kubernetes{Client: kube}, Cluster: "server", Log: logr.Discard(),
		Jitter: func(*autoscalingv1alpha1.Tailoring) float64 { return 0 },
	})
}

// analyze runs the jobs of a server until the returned function is called.
func (f *fixture) analyze(server *Fleet) (stop func()) {
	ctx, cancel := context.WithCancel(f.t.Context())
	var running sync.WaitGroup
	running.Go(func() {
		p := server.pool()
		p.Poll = 5 * time.Millisecond
		jobs.NewRunner(server.DB, logr.Discard()).RunPool(ctx, p)
	})
	stop = sync.OnceFunc(func() { cancel(); running.Wait() })
	f.t.Cleanup(stop)
	return stop
}

func (f *fixture) sync(server *Fleet) {
	f.t.Helper()
	require.NoError(f.t, server.selectWorkloads(f.t.Context(), server.DB.InTx))
	require.NoError(f.t, server.syncJobs(f.t.Context()))
}

func (f *fixture) exec(sql string) {
	f.t.Helper()
	_, err := f.db.Exec(f.t.Context(), sql)
	require.NoError(f.t, err)
}

func (f *fixture) count(from string) (n int) {
	f.t.Helper()
	require.NoError(f.t, f.db.Query(f.t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, "SELECT count(*) FROM "+from))
	return n
}

func (f *fixture) status(cluster *fleettest.Cluster, name string) *autoscalingv1alpha1.TailoringStatus {
	f.t.Helper()
	var status *autoscalingv1alpha1.TailoringStatus
	require.NoError(f.t, f.db.Query(f.t.Context(), func(rows pgx.Rows) error {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return err
		}
		return json.Unmarshal(data, &status)
	}, "SELECT status FROM tailoring_status WHERE cluster_id = $1 AND name = $2", cluster.ID, name))
	return status
}

func (f *fixture) eventually(check func() bool, what string) {
	f.t.Helper()
	require.Eventually(f.t, check, 20*time.Second, 5*time.Millisecond, what)
}

// waitFor returns the status once there is one.
func (f *fixture) waitFor(cluster *fleettest.Cluster, name string) (s *autoscalingv1alpha1.TailoringStatus) {
	f.t.Helper()
	f.eventually(func() bool { s = f.status(cluster, name); return s != nil }, "no result")
	return s
}

func cpuRequest(t *testing.T, s *autoscalingv1alpha1.TailoringStatus) string {
	t.Helper()
	require.NotNil(t, s.LastAnalysis, "%+v", s.Conditions)
	require.Len(t, s.LastAnalysis.Containers, 1)
	return s.LastAnalysis.Containers[0].Recommended.Requests.CPU.String()
}

func analyzedCondition(t *testing.T, s *autoscalingv1alpha1.TailoringStatus) metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(s.Conditions, engine.ConditionTypeAnalyzed)
	require.NotNil(t, c, "%+v", s.Conditions)
	return *c
}

// TestFleet_SameNames has two clusters with the same workload.
func TestFleet_SameNames(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", usage(0.1), tailoring("api"), deployment("api"))
	west := f.cluster("west", usage(0.2), tailoring("api"), deployment("api"))
	server := f.server(f.db)
	f.sync(server)
	f.analyze(server)
	assert.Equal(t, "120m", cpuRequest(t, f.waitFor(east, "api")))
	assert.Equal(t, "240m", cpuRequest(t, f.waitFor(west, "api")))
	assert.Empty(t, f.status(east, "api").ObservedTarget.Cluster)

	require.NoError(t, server.sendResults(t.Context()))
	for cluster, cpu := range map[string]string{"east": "120m", "west": "240m"} {
		got := f.agents.Results(cluster)
		require.Len(t, got, 1)
		assert.Equal(t, "api", got[0].GetName())
		assert.NotEmpty(t, got[0].GetUid())
		assert.Equal(t, int64(1), got[0].GetObservedGeneration())
		require.Len(t, got[0].GetContainers(), 1)
		assert.Equal(t, cpu, got[0].GetContainers()[0].GetCpuRequest())
	}
	require.NoError(t, server.sendResults(t.Context()))
	assert.Len(t, f.agents.Results("east"), 1, "it has that already")
}

func TestFleet_ResultsAreSentAgain(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", usage(0.1), tailoring("api"), deployment("api"))
	server := f.server(f.db)
	f.sync(server)
	f.analyze(server)
	f.waitFor(east, "api")

	f.agents.Disconnect("east")
	require.NoError(t, server.sendResults(t.Context()))
	f.agents.Connect("east", "")
	f.agents.RefuseResults(errors.New("no permission"))
	require.NoError(t, server.sendResults(t.Context()))
	f.agents.RefuseResults(nil)
	require.NoError(t, server.sendResults(t.Context()))
	assert.Empty(t, f.agents.Results("east"), "it waits after a failure")
	f.exec("UPDATE tailoring_status SET send_after = now()")
	require.NoError(t, server.sendResults(t.Context()))
	assert.Len(t, f.agents.Results("east"), 1)
}

// TestFleet_AgentAway doesn't analyze with what may be out of date.
func TestFleet_AgentAway(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", usage(0.1), tailoring("api"), deployment("api"))
	server := f.server(f.db)
	ready := func() bool {
		ids, err := server.ready(t.Context())
		require.NoError(t, err)
		return len(ids) == 1
	}
	assert.True(t, ready())
	east.Set(t, "last_seen_at = now() - interval '2 minutes'")
	assert.False(t, ready(), "nobody has heard of it")
	east.Set(t, "last_seen_at = now(), closed_at = now()")
	assert.False(t, ready(), "it is away")
	east.Set(t, "closed_at = NULL, snapshot_at = NULL")
	assert.False(t, ready(), "its objects aren't all there")
	east.Set(t, "snapshot_at = now()")
	f.agents.Disconnect("east")
	assert.False(t, ready(), "another server has the connection")
	east.Set(t, "metrics_source = 'central'")
	assert.True(t, ready(), "every server reaches the central metrics")
}

// TestFleet_ClickHouse has agents whose metrics are in a ClickHouse. The connection of one
// ends during the analysis.
func TestFleet_ClickHouse(t *testing.T) {
	f := newFixture(t)
	add := func(name string, source fleettest.ClickHouse) *fleettest.Cluster {
		source.Containers = []string{"app"}
		c := f.cluster(name, nil, tailoring("api"), deployment("api"))
		c.Set(t, "capabilities = ARRAY['"+agentlink.CapabilitySnapshot+"', '"+agentlink.CapabilityClickHouse+"', '"+agentlink.CapabilityStatus+"']")
		f.agents.ConnectClickHouse(name, source.Start(t))
		return c
	}
	var left atomic.Bool
	good := add("good", fleettest.ClickHouse{CPU: 0.1, Memory: 300 << 20})
	leaving := add("leaving", fleettest.ClickHouse{CPU: 0.2, Memory: 300 << 20, Before: func(http.ResponseWriter, string) bool {
		if left.CompareAndSwap(false, true) {
			f.agents.Disconnect("leaving")
		}
		return false
	}})
	bad := add("bad", fleettest.ClickHouse{Before: func(w http.ResponseWriter, _ string) bool {
		http.Error(w, "Code: 60. no table", http.StatusNotFound)
		return true
	}})
	server := f.server(f.db)
	f.sync(server)
	stop := f.analyze(server)
	assert.Equal(t, "120m", cpuRequest(t, f.waitFor(good, "api")))
	c := analyzedCondition(t, f.waitFor(bad, "api"))
	assert.Equal(t, "MetricsQueryError", c.Reason)
	assert.Contains(t, c.Message, "no table")
	f.eventually(func() bool { return f.count("jobs WHERE failures = 1 AND leased_until IS NULL") == 1 }, "the analysis goes on")
	assert.Nil(t, f.status(leaving, "api"))
	stop()

	require.NoError(t, server.checkMetrics(t.Context()))
	list, err := server.Clusters.List(t.Context(), access.Everything())
	require.NoError(t, err)
	for _, c := range list {
		switch c.Name {
		case "good":
			assert.NotNil(t, c.Metrics.CheckedAt)
			assert.Empty(t, c.Metrics.Error)
		case "bad":
			assert.Contains(t, c.Metrics.Error, "no table")
		case "leaving":
			assert.Nil(t, c.Metrics.CheckedAt)
		}
	}
}

// TestFleet_AgentLeavesDuringAnalysis has no result then, not even a failed one.
func TestFleet_AgentLeavesDuringAnalysis(t *testing.T) {
	f := newFixture(t)
	metrics := usage(0.1)
	var left atomic.Bool
	metrics.Before = func(_ http.ResponseWriter, query string) bool {
		if strings.Contains(query, "memory") && left.CompareAndSwap(false, true) {
			f.agents.Disconnect("east")
		}
		return false
	}
	east := f.cluster("east", metrics, tailoring("api"), deployment("api"))
	server := f.server(f.db)
	f.sync(server)
	f.analyze(server)
	f.eventually(func() bool { return f.count("jobs WHERE failures = 1 AND leased_until IS NULL") == 1 }, "the analysis goes on")
	assert.Nil(t, f.status(east, "api"))

	f.agents.Connect("east", metrics.Start(t))
	f.exec("UPDATE jobs SET run_at = now()")
	assert.Equal(t, "120m", cpuRequest(t, f.waitFor(east, "api")))
}

// TestFleet_OtherBackendDuringAnalysis has an agent that is started again with another
// metrics backend, which the next attempt uses.
func TestFleet_OtherBackendDuringAnalysis(t *testing.T) {
	f := newFixture(t)
	prometheus := usage(0.1).Start(t)
	var changed atomic.Bool
	east := f.cluster("east", nil, tailoring("api"), deployment("api"))
	capabilities := func(metrics string) string {
		return "capabilities = ARRAY['" + agentlink.CapabilitySnapshot + "', '" + metrics + "', '" + agentlink.CapabilityStatus + "']"
	}
	east.Set(t, capabilities(agentlink.CapabilityClickHouse))
	source := fleettest.ClickHouse{CPU: 0.2, Memory: 300 << 20, Containers: []string{"app"}, Before: func(http.ResponseWriter, string) bool {
		if changed.CompareAndSwap(false, true) {
			f.agents.Disconnect("east")
			f.agents.Connect("east", prometheus)
		}
		return false
	}}
	f.agents.ConnectClickHouse("east", source.Start(t))
	server := f.server(f.db)
	f.sync(server)
	f.analyze(server)
	f.eventually(func() bool { return f.count("jobs WHERE failures = 1 AND leased_until IS NULL") == 1 }, "the analysis goes on")
	assert.Nil(t, f.status(east, "api"))

	east.Set(t, capabilities(agentlink.CapabilityPromQL))
	f.exec("UPDATE jobs SET run_at = now()")
	assert.Equal(t, "120m", cpuRequest(t, f.waitFor(east, "api")))
}

func TestFleet_Metrics(t *testing.T) {
	for name, tt := range map[string]struct {
		metrics *fleettest.Prometheus
		change  func(*Fleet)
		reason  string
		message string
	}{
		"missing": {metrics: &fleettest.Prometheus{}, reason: "NoMetrics"},
		"failing": {
			metrics: &fleettest.Prometheus{Before: func(w http.ResponseWriter, _ string) bool {
				http.Error(w, "overloaded", http.StatusServiceUnavailable)
				return true
			}},
			reason: "MetricsQueryError",
		},
		"over a limit": {
			metrics: &fleettest.Prometheus{Before: func(w http.ResponseWriter, query string) bool {
				http.Error(w, "query exceeded memory: "+strings.Repeat(query, 100), http.StatusUnprocessableEntity)
				return true
			}},
			reason:  "MetricsQueryError",
			message: "failed to query P95 CPU: the query needs more memory than the metrics backend allows",
		},
		"a long answer": {
			metrics: &fleettest.Prometheus{Before: func(w http.ResponseWriter, query string) bool {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = fmt.Fprintf(w, `{"status":"error","errorType":"execution","error":%q}`, strings.Repeat("the query is wrong\n", 1000))
				return true
			}},
			reason:  "MetricsQueryError",
			message: "failed to query P95 CPU: execution: " + strings.Repeat("the query is wrong ", 13) + "the query is wro…",
		},
		"too slow": {
			metrics: &fleettest.Prometheus{Before: func(http.ResponseWriter, string) bool { time.Sleep(2 * time.Second); return false }},
			change:  func(f *Fleet) { f.timeout, f.saving = 10*time.Second, 9*time.Second },
			reason:  "MetricsQueryError",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			east := f.cluster("east", tt.metrics, tailoring("api"), deployment("api"))
			server := f.server(f.db)
			if tt.change != nil {
				tt.change(server)
			}
			f.sync(server)
			f.analyze(server)
			s := f.waitFor(east, "api")
			assert.Equal(t, tt.reason, analyzedCondition(t, s).Reason)
			if tt.message != "" {
				assert.Equal(t, tt.message, analyzedCondition(t, s).Message)
			}
			assert.Equal(t, int32(1), s.ConsecutiveFailures)
			assert.NotNil(t, s.NextAnalysisTime)
			require.NoError(t, server.sendResults(t.Context()))
			assert.Empty(t, f.agents.Results("east"), "there is nothing to tell")
		})
	}
}

// TestFleet_PartialMetrics recommends with what is there, as the controller does.
func TestFleet_PartialMetrics(t *testing.T) {
	f := newFixture(t)
	metrics := usage(0.1)
	metrics.Before = func(w http.ResponseWriter, query string) bool {
		if strings.Contains(query, "kube_") {
			http.Error(w, "no kube-state-metrics", http.StatusInternalServerError)
			return true
		}
		return false
	}
	east := f.cluster("east", metrics, tailoring("api"), deployment("api"))
	server := f.server(f.db)
	f.sync(server)
	f.analyze(server)
	assert.Equal(t, "120m", cpuRequest(t, f.waitFor(east, "api")))
}

func TestFleet_CentralMetrics(t *testing.T) {
	f := newFixture(t)
	central := usage(0.1)
	var asked atomic.Value
	central.Before = func(_ http.ResponseWriter, query string) bool { asked.Store(query); return false }
	f.atelier.Spec.Prometheus.URL = central.Start(t)
	east := f.cluster("east", nil, tailoring("api"), deployment("api"))
	east.Set(t, "metrics_source = 'central'")
	server := f.server(f.db)
	f.sync(server)
	stop := f.analyze(server)
	c := analyzedCondition(t, f.waitFor(east, "api"))
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Contains(t, c.Message, "can't be told apart by cluster")
	stop()
	assert.Nil(t, asked.Load())

	f.atelier.Spec.Prometheus.ClusterLabel = "cluster"
	f.exec("DELETE FROM tailoring_status")
	f.exec("UPDATE jobs SET run_at = now()")
	require.NoError(t, server.Clusters.SetMetrics(t.Context(), "east", nil, new("eu-east"), actor.Actor{Kind: actor.System}))
	f.analyze(f.server(f.db))
	assert.Equal(t, "120m", cpuRequest(t, f.waitFor(east, "api")))
	assert.Contains(t, asked.Load(), `cluster="eu-east"`)
}

// TestFleet_OtherCluster has Tailorings for workloads in other clusters.
func TestFleet_OtherCluster(t *testing.T) {
	f := newFixture(t)
	f.atelier.Spec.Prometheus.ClusterLabel = "cluster"
	central := usage(0.3)
	var foreign atomic.Bool
	central.Before = func(_ http.ResponseWriter, query string) bool {
		foreign.Store(foreign.Load() || strings.Contains(query, `cluster="far"`))
		return false
	}
	f.atelier.Spec.Prometheus.URL = central.Start(t)
	withAgent, withoutAgent := tailoring("api"), tailoring("far")
	withAgent.Spec.Target.Cluster, withoutAgent.Spec.Target.Cluster = "west", "far"
	east := f.cluster("east", usage(0.1), withAgent, withoutAgent)
	west := f.cluster("west", usage(0.2), deployment("api"))
	server := f.server(f.db)
	f.sync(server)
	assert.Equal(t, 1, f.count(fmt.Sprintf("jobs WHERE cluster_id = %d", west.ID)), "it needs the agent there")
	f.analyze(server)
	s := f.waitFor(east, "api")
	assert.Equal(t, "240m", cpuRequest(t, s))
	assert.Equal(t, "west", s.ObservedTarget.Cluster)
	s = f.waitFor(east, "far")
	assert.True(t, foreign.Load(), "%+v", s.Conditions)
}

// TestFleet_DatabaseAway loses the database in the middle of an analysis.
func TestFleet_DatabaseAway(t *testing.T) {
	f := newFixture(t)
	proxy := databasetest.NewProxy(t, f.url)
	metrics := usage(0.1)
	var queries atomic.Int32
	metrics.Before = func(_ http.ResponseWriter, query string) bool {
		if queries.Add(1) == 1 {
			proxy.Cut()
			time.AfterFunc(700*time.Millisecond, proxy.Restore)
		}
		return false
	}
	east := f.cluster("east", metrics, tailoring("api"), deployment("api"))
	server := f.server(databasetest.Connect(t, proxy.URL))
	f.sync(server)
	f.analyze(server)
	f.eventually(func() bool {
		f.exec("UPDATE jobs SET run_at = now() WHERE failures > 0") // Not after 10 seconds.
		return f.status(east, "api") != nil
	}, "no result")
	s := f.status(east, "api")
	assert.Equal(t, "120m", cpuRequest(t, s))
	assert.Zero(t, s.ConsecutiveFailures)
}

// TestFleet_SeveralServers share the work, and nothing is done twice.
func TestFleet_SeveralServers(t *testing.T) {
	f := newFixture(t)
	const workloads = 40
	metrics := usage(0.1)
	var mu sync.Mutex
	asked := map[string]int{}
	metrics.Before = func(_ http.ResponseWriter, query string) bool {
		mu.Lock()
		defer mu.Unlock()
		if name := regexp.MustCompile(`owner_name="(api-\d+)"`).FindStringSubmatch(query); name != nil {
			asked[name[1]]++
		}
		return false
	}
	objects := make([]client.Object, 0, 2*workloads)
	for i := range workloads {
		objects = append(objects, tailoring(fmt.Sprint("api-", i)), deployment(fmt.Sprint("api-", i)))
	}
	east := f.cluster("east", metrics, objects...)
	for range 3 {
		server := f.server(databasetest.Connect(t, f.url))
		f.sync(server)
		f.analyze(server)
	}
	assert.Equal(t, workloads, f.count("jobs"))
	f.eventually(func() bool { return f.count("tailoring_status") == workloads }, "not all are analyzed")
	f.eventually(func() bool { return f.count("jobs WHERE run_at <= now() OR leased_until IS NOT NULL") == 0 }, "jobs are left")
	assert.Equal(t, workloads, f.count("tailoring_status WHERE revision = 1"))
	assert.Equal(t, "120m", cpuRequest(t, f.status(east, "api-7")))
	mu.Lock()
	defer mu.Unlock()
	want := asked["api-0"]
	assert.NotZero(t, want)
	for workload, n := range asked {
		assert.Equal(t, want, n, "%s was analyzed more than once", workload)
	}
}

// TestFleet_Crash lets another server take over, and then the first one, which was
// only slow, goes on.
func TestFleet_Crash(t *testing.T) {
	f := newFixture(t)
	metrics := usage(0.1)
	stuck, release := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	metrics.Before = func(http.ResponseWriter, string) bool {
		if once.CompareAndSwap(false, true) {
			close(stuck)
			<-release
		}
		return false
	}
	east := f.cluster("east", metrics, tailoring("api"), deployment("api"))
	first := f.server(f.db)
	f.sync(first)
	stop := f.analyze(first)
	<-stuck
	f.exec("UPDATE jobs SET leased_until = now()") // Its time is over.
	f.analyze(f.server(databasetest.Connect(t, f.url)))
	f.waitFor(east, "api")
	f.exec("UPDATE tailoring_status SET updated_at = 'epoch'")
	close(release)
	stop()
	assert.Equal(t, 1, f.count("tailoring_status WHERE revision = 1 AND updated_at = 'epoch'"), "the first server must not save any more")
}

// TestFleet_ChangedDuringAnalysis edits, replaces and deletes a Tailoring.
func TestFleet_ChangedDuringAnalysis(t *testing.T) {
	for name, tt := range map[string]struct {
		change func() []client.Object
		saved  bool
	}{
		"edited": {saved: true, change: func() []client.Object {
			edited := tailoring("api")
			edited.Generation, edited.Spec.Paused = 2, true
			return []client.Object{edited, deployment("api")}
		}},
		"replaced": {change: func() []client.Object {
			other := tailoring("api")
			other.UID = "other"
			return []client.Object{other, deployment("api")}
		}},
		"deleted": {change: func() []client.Object { return []client.Object{deployment("api")} }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			metrics := usage(0.1)
			stuck, release := make(chan struct{}), make(chan struct{})
			var once atomic.Bool
			metrics.Before = func(http.ResponseWriter, string) bool {
				if once.CompareAndSwap(false, true) {
					close(stuck)
					<-release
				}
				return false
			}
			east := f.cluster("east", metrics, tailoring("api"), deployment("api"))
			server := f.server(f.db)
			f.sync(server)
			stop := f.analyze(server)
			<-stuck
			east.Send(t, tt.change()...)
			close(release)
			f.eventually(func() bool { return f.count("jobs WHERE leased_until IS NOT NULL") == 0 }, "the analysis goes on")
			stop()
			s := f.status(east, "api")
			assert.Equal(t, tt.saved, s != nil)
			if tt.saved {
				assert.Equal(t, int64(1), s.ObservedGeneration, "that is what was analyzed")
			}
			f.sync(server)
			due := 1
			if name == "deleted" {
				due = 0
				assert.Zero(t, f.count("jobs"))
			}
			assert.Equal(t, due, f.count("jobs WHERE run_at <= now()"))
		})
	}
}

func TestFleet_CheckMetrics(t *testing.T) {
	f := newFixture(t)
	f.cluster("good", usage(0.1))
	f.cluster("bad", &fleettest.Prometheus{Before: func(w http.ResponseWriter, _ string) bool {
		http.Error(w, "no", http.StatusBadGateway)
		return true
	}})
	f.cluster("central", usage(0.1)).Set(t, "metrics_source = 'central'")
	server := f.server(f.db)
	require.NoError(t, server.checkMetrics(t.Context()))
	list, err := server.Clusters.List(t.Context(), access.Everything())
	require.NoError(t, err)
	got := map[string]clusters.Metrics{}
	for _, c := range list {
		got[c.Name] = c.Metrics
	}
	assert.NotNil(t, got["good"].CheckedAt)
	assert.Empty(t, got["good"].Error)
	assert.NotNil(t, got["bad"].CheckedAt)
	assert.NotEmpty(t, got["bad"].Error)
	assert.Contains(t, got["central"].Error, "can't be told apart")

	failing := &fleettest.Prometheus{Before: func(w http.ResponseWriter, query string) bool {
		if query == "vector(1)" {
			return false
		}
		http.Error(w, "too many samples", http.StatusUnprocessableEntity)
		return true
	}}
	f.atelier.Spec.Prometheus = autoscalingv1alpha1.PrometheusConfig{URL: failing.Start(t), ClusterLabel: "cluster"}
	server = f.server(f.db)
	places, err := server.Clusters.Places(t.Context())
	require.NoError(t, err)
	for _, p := range places {
		if p.Name == "central" {
			require.ErrorContains(t, server.checkCentral(t.Context(), p), "cpu usage: ")
		}
	}
}

// TestFleet_Run starts everything.
func TestFleet_Run(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", usage(0.1), tailoring("api"), deployment("api"))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.server(f.db).Run(ctx) }()
	f.waitFor(east, "api")
	f.eventually(func() bool { return len(f.agents.Results("east")) == 1 }, "the cluster got nothing")
	cancel()
	<-done
}

// TestFleet_Controller leaves a cluster alone while a controller there does the
// same.
func TestFleet_Controller(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", usage(0.1), tailoring("api"), deployment("api"))
	server := f.server(f.db)
	f.sync(server)
	assert.Equal(t, 1, f.count("jobs"))
	east.Report(t, "sartor")
	f.sync(server)
	assert.Zero(t, f.count("jobs"))

	east.Report(t, "")
	east.Send(t, tailoring("api"), deployment("api"))
	f.sync(server)
	east.Report(t, "sartor") // Just before the job starts.
	stop := f.analyze(server)
	f.eventually(func() bool { return f.count("jobs WHERE run_at <= now() OR leased_until IS NOT NULL") == 0 }, "the job is left")
	stop()
	assert.Zero(t, f.count("tailoring_status"))
}
