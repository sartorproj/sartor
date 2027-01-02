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

// Package fleettest gives tests clusters with an agent, without the agents.
package fleettest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
	nodecollect "github.com/sartorproj/sartor/internal/nodes/collect"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
	"github.com/sartorproj/sartor/internal/pki"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// Scheme has all kinds that tests use.
func Scheme(t testing.TB) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))
	return scheme
}

// Cluster is a cluster whose agent is connected and can do everything.
type Cluster struct {
	ID   int64
	Name string

	db      *database.DB
	session clusters.Session
	scheme  *runtime.Scheme
	// applier applies changes, if the agent can do that.
	applier *Applier
	// given are the objects of Send.
	given []client.Object

	mu sync.Mutex
	// sent are the objects of the cluster.
	sent []*unstructured.Unstructured
	// objects and nodes say what the agent can read.
	objects, nodes []clusters.Collector
}

// NewCluster creates a cluster that has these objects.
func NewCluster(t testing.TB, db *database.DB, name string, objects ...client.Object) *Cluster {
	t.Helper()
	c := &Cluster{Name: name, db: db, scheme: Scheme(t)}
	store := clusters.NewStore(db)
	by := actor.Actor{Kind: actor.System, Name: "test", Origin: "command"}
	require.NoError(t, store.Create(t.Context(), name, by))
	token, _, err := store.CreateToken(t.Context(), name, by, false, time.Hour)
	require.NoError(t, err)
	authority, err := pki.CreateAuthority(t.TempDir())
	require.NoError(t, err)
	key, err := pki.NewKey()
	require.NoError(t, err)
	request, err := pki.NewRequest(key)
	require.NoError(t, err)
	r, err := store.Register(t.Context(), clusters.Registration{Token: token, CertificateRequest: request, ClusterUID: name}, authority)
	require.NoError(t, err)
	c.session, err = store.Open(t.Context(), clusters.SessionStart{
		Certificate: r.Certificate, ClusterUID: name, Instance: "one",
		Capabilities: []string{agentlink.CapabilitySnapshot, agentlink.CapabilityPromQL, agentlink.CapabilityStatus, agentlink.CapabilityMark,
			agentlink.CapabilityNodes,
		},
	})
	require.NoError(t, err)
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&c.ID) },
		"SELECT id FROM clusters WHERE name = $1", name))
	c.Set(t, "last_seen_at = now() + interval '1 day'") // Nothing refreshes it.
	c.Send(t, objects...)
	return c
}

// Set changes columns of the agent, as in "closed_at = now()".
func (c *Cluster) Set(t testing.TB, columns string, args ...any) {
	t.Helper()
	_, err := c.db.Exec(t.Context(), "UPDATE agents SET "+columns+" WHERE cluster_id = $1", append([]any{c.ID}, args...)...)
	require.NoError(t, err)
}

// Send replaces everything in the cluster by these objects, as the agent reads
// and reduces them. The cluster has the kinds of Kubernetes and Sartor, and those
// of the objects.
func (c *Cluster) Send(t testing.TB, objects ...client.Object) {
	t.Helper()
	c.given = objects
	c.resend(t)
}

func (c *Cluster) resend(t testing.TB) {
	t.Helper()
	objects := c.given
	if c.applier != nil {
		objects = slices.Concat(c.applier.records(t), objects)
	}
	sent := make([]*unstructured.Unstructured, 0, len(objects))
	for _, o := range objects {
		sent = append(sent, c.unstructured(t, o))
	}
	c.mu.Lock()
	c.sent = sent
	c.mu.Unlock()
	if c.applier != nil {
		c.applier.sync(t.Context(), t)
	}
	registry, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	collectors := append(append(collect.All(registry), collect.Kargo()...), collect.Applied())
	c.collect(t, collectors)

	states := make([]clusters.Collector, 0, len(collectors))
	changed := []clusters.Object{}
	for _, collector := range collectors {
		status := collector.Status()
		state := clusters.Collector{
			Capability: collector.Capability, Group: collector.Group, Kind: collector.Kind, Version: status.Version,
			State: clusters.CollectorNotInstalled, Count: int64(status.Count), Omitted: int64(status.Omitted),
		}
		if status.State == agentv1.CollectorState_COLLECTOR_STATE_ACTIVE {
			state.State = clusters.CollectorActive
		}
		states = append(states, state)
		collector.Items(func(i *collect.Item) {
			o := i.Object
			changed = append(changed, clusters.Object{
				Key: agentlink.KeyOf(o.GetKey()), Version: o.GetVersion(), Hash: o.GetHash(), Content: o.GetContent(),
				Memory: clusters.MemoryOf(o.GetMemory()),
			})
		})
	}
	c.store(t, states, changed)
}

// Results saves the statuses of these Tailorings of the cluster, as an analysis
// does.
func (c *Cluster) Results(t testing.TB, tailorings ...*autoscalingv1alpha1.Tailoring) {
	t.Helper()
	for _, item := range tailorings {
		status, err := json.Marshal(item.Status)
		require.NoError(t, err)
		saved, err := c.db.Exec(t.Context(), `INSERT INTO tailoring_status (cluster_id, namespace, name, uid, status)
			SELECT cluster_id, namespace, name, content->'metadata'->>'uid', $4 FROM cluster_objects
				WHERE cluster_id = $1 AND kind = 'Tailoring' AND namespace = $2 AND name = $3
			ON CONFLICT (cluster_id, namespace, name) DO UPDATE SET uid = excluded.uid, status = excluded.status,
				revision = tailoring_status.revision + 1`, c.ID, item.Namespace, item.Name, string(status))
		require.NoError(t, err)
		require.EqualValues(t, 1, saved, "the cluster has no Tailoring %s/%s", item.Namespace, item.Name)
	}
}

// Forecast stores a forecast of the cpu load of a workload in a cluster. It was made
// ten minutes ago, and expects more load an hour from now.
func Forecast(t testing.TB, db *database.DB, cluster, namespace, kind, name string) {
	t.Helper()
	start := time.Now().UTC().Truncate(5 * time.Minute).Add(-10 * time.Minute)
	next := slices.Repeat([]float64{1}, 288+3)
	next[14] = 6
	encoded := func(v any) string {
		data, err := json.Marshal(v)
		require.NoError(t, err)
		return string(data)
	}
	type object = map[string]any
	limits := object{"maxErrorPercent": 20, "maxExtraPodHoursPercent": 15}
	check := object{
		"state": "ready", "reasons": []any{}, "method": "sameTime", "errorPercent": 8, "limits": limits,
		"replay": object{
			"from": start.Add(-7 * 24 * time.Hour), "to": start, "badMinutesBefore": 300, "badMinutesAfter": 20,
			"podHoursBefore": 1680, "podHoursAfter": 1848, "extraPodHoursPercent": 10,
		},
	}
	report := object{
		"mode": "show", "lead": object{"minutes": 15, "source": "default", "pods": 0, "waitedForNode": 0}, "checkedAt": start, "forecastAt": start,
	}
	maps.Copy(report, check)
	data := object{
		"basis":    object{"limits": limits, "target": object{"min": 2, "max": 10, "cpuPerPod": 0.5}},
		"measured": forecast.Load{Start: start.Add(-10 * time.Minute), Values: []float64{0.9, math.NaN()}},
		"next":     forecast.Load{Start: start, Values: next},
		"before":   forecast.Load{Start: start.Add(-10 * time.Minute), Values: []float64{1.1, 1.2}},
	}
	row := []any{cluster, namespace, kind, name}
	for _, sql := range []string{
		`INSERT INTO forecasts (cluster, namespace, kind, name, component, api_group, cluster_id, job_key, report, data)
			VALUES ($1, $2, $3, $4, '', 'apps', (SELECT id FROM clusters WHERE name = $1), 'test', $5, $6)`,
		`INSERT INTO forecast_checks (cluster, namespace, kind, name, component, api_group, cluster_id, day, result)
			VALUES ($1, $2, $3, $4, '', 'apps', (SELECT id FROM clusters WHERE name = $1), $6::date, $5)`,
	} {
		args := append(slices.Clone(row), encoded(report), encoded(data))
		if strings.Contains(sql, "forecast_checks") {
			args = append(slices.Clone(row), encoded(check), start)
		}
		_, err := db.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
}

// SendNodes sends the nodes and pods of api as if the agent had read them at this
// time, or that it doesn't collect them if api is nil.
func (c *Cluster) SendNodes(t testing.TB, api *collecttest.API, at time.Time) {
	t.Helper()
	store := clusters.NewStore(c.db)
	c.nodes = nil
	if api == nil {
		require.NoError(t, store.SetReport(t.Context(), c.session, clusters.Report{Collectors: c.objects}))
		return
	}
	reader, err := nodecollect.NewReader(api.Config())
	require.NoError(t, err)
	kinds := reader.Check(t.Context())
	snapshot, err := reader.Read(t.Context(), kinds)
	require.NoError(t, err)
	states := map[agentv1.CollectorState]string{
		agentv1.CollectorState_COLLECTOR_STATE_ACTIVE: clusters.CollectorActive, agentv1.CollectorState_COLLECTOR_STATE_FORBIDDEN: clusters.CollectorForbidden,
		agentv1.CollectorState_COLLECTOR_STATE_NOT_INSTALLED: clusters.CollectorNotInstalled, agentv1.CollectorState_COLLECTOR_STATE_FAILED: clusters.CollectorFailed,
	}
	for _, k := range kinds {
		c.nodes = append(c.nodes, clusters.Collector{
			Capability: agentlink.CapabilityNodes, Group: k.Group, Kind: k.Kind, Version: k.Version, State: states[k.State], Message: k.Message,
		})
	}
	require.NoError(t, store.SetReport(t.Context(), c.session, clusters.Report{Collectors: slices.Concat(c.objects, c.nodes)}))
	if snapshot != nil {
		snapshot.CollectedAt = at
		require.NoError(t, store.SetNodes(t.Context(), c.session, snapshot))
	}
}

// BlockedSince changes since when the server has seen the blockers of the nodes.
func (c *Cluster) BlockedSince(t testing.TB, at time.Time) {
	t.Helper()
	_, err := c.db.Exec(t.Context(), "UPDATE consolidation_blockers SET first_seen = $2 WHERE cluster_id = $1", c.ID, at)
	require.NoError(t, err)
}

// Restored tells the server that the agent keeps a mark that isn't in the database.
func (c *Cluster) Restored(t testing.TB) {
	t.Helper()
	_, err := clusters.NewStore(c.db).NewMark(t.Context(), c.session, rand.Text())
	require.NoError(t, err)
}

// Report says where a controller runs in the cluster; "" for nowhere. The agent
// can read nothing until Send.
func (c *Cluster) Report(t testing.TB, controller string) {
	t.Helper()
	require.NoError(t, clusters.NewStore(c.db).SetReport(t.Context(), c.session, clusters.Report{Controller: controller}))
}

func (c *Cluster) store(t testing.TB, states []clusters.Collector, objects []clusters.Object) {
	t.Helper()
	session := c.session
	store := clusters.NewStore(c.db)
	c.objects = states
	require.NoError(t, store.SetReport(t.Context(), session, clusters.Report{Collectors: slices.Concat(states, c.nodes)}))
	hashes, err := store.Hashes(t.Context(), session)
	require.NoError(t, err)
	for _, o := range objects {
		delete(hashes, o.Key)
	}
	removed := make([]agentlink.Key, 0, len(hashes))
	for key := range hashes {
		removed = append(removed, key)
	}
	require.NoError(t, store.Apply(t.Context(), session, objects, removed, true))
}

func (c *Cluster) unstructured(t testing.TB, o client.Object) *unstructured.Unstructured {
	t.Helper()
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o.DeepCopyObject())
	require.NoError(t, err)
	u := &unstructured.Unstructured{Object: content}
	gvk, err := apiutil.GVKForObject(o, c.scheme)
	require.NoError(t, err)
	u.SetGroupVersionKind(gvk)
	if u.GetUID() == "" {
		// Every object of a cluster has one.
		sum := sha256.Sum256([]byte(gvk.Kind + "/" + o.GetNamespace() + "/" + o.GetName()))
		u.SetUID(types.UID(hex.EncodeToString(sum[:16])))
	}
	return u
}

// collect runs the collectors until each has read its kind.
func (c *Cluster) collect(t testing.TB, collectors []*collect.Collector) {
	t.Helper()
	served := []string{"", "apps", "batch", "autoscaling", autoscalingv1alpha1.GroupVersion.Group}
	lists := map[schema.GroupVersionResource]string{}
	disco := &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{}}
	resources := map[schema.GroupKind]string{}
	for _, collector := range collectors {
		resources[schema.GroupKind{Group: collector.Group, Kind: collector.Kind}] = collector.Resource
		for _, version := range collector.Versions {
			gv := schema.GroupVersion{Group: collector.Group, Version: version}
			lists[gv.WithResource(collector.Resource)] = collector.Kind + "List"
			if slices.Contains(served, collector.Group) || slices.ContainsFunc(c.sent, func(u *unstructured.Unstructured) bool {
				return u.GroupVersionKind() == gv.WithKind(collector.Kind)
			}) {
				i := slices.IndexFunc(disco.Resources, func(l *metav1.APIResourceList) bool { return l.GroupVersion == gv.String() })
				if i < 0 {
					i = len(disco.Resources)
					disco.Resources = append(disco.Resources, &metav1.APIResourceList{GroupVersion: gv.String()})
				}
				list := disco.Resources[i]
				list.APIResources = append(list.APIResources, metav1.APIResource{Name: collector.Resource, Kind: collector.Kind})
			}
		}
	}
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists)
	for _, u := range c.sent {
		gvk := u.GroupVersionKind()
		gvr := gvk.GroupVersion().WithResource(resources[gvk.GroupKind()])
		require.NotEmpty(t, gvr.Resource, "no agent reads %s", gvk)
		_, err := dynamic.Resource(gvr).Namespace(u.GetNamespace()).Create(t.Context(), u, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var running sync.WaitGroup
	running.Go(func() { collect.NewRunner(dynamic, disco, logr.Discard()).Run(ctx, collectors) })
	require.Eventually(t, func() bool {
		return !slices.ContainsFunc(collectors, func(c *collect.Collector) bool { return !c.Status().Settled })
	}, 20*time.Second, time.Millisecond)
	cancel()
	running.Wait()
}

// Agents are the agents of clusters, connected to one server.
type Agents struct {
	// MaxDecreasePercent is for the ones that Apply gives, and 50 without it.
	MaxDecreasePercent int

	mu sync.Mutex
	// metrics has the address of the metrics backend of each cluster.
	metrics map[string]string
	runners map[string]clickhouse.Runner
	results map[string][]*agentv1.TailoringStatus
	refuse  error
	// secured is how often Secure was called for each cluster.
	secured map[string]int
	// sessions are the numbers of the connections, and forecasts what was sent.
	sessions     map[string]int64
	forecasts    map[string][]*agentv1.Forecasts
	refuseSecure error
	appliers     map[string]*Applier
	drainers     map[string]*Drainer
}

// NewAgents returns agents without a connection.
func NewAgents() *Agents {
	return &Agents{
		metrics: map[string]string{}, runners: map[string]clickhouse.Runner{}, results: map[string][]*agentv1.TailoringStatus{},
		secured: map[string]int{}, appliers: map[string]*Applier{}, drainers: map[string]*Drainer{},
		sessions: map[string]int64{}, forecasts: map[string][]*agentv1.Forecasts{},
	}
}

// Connect connects the agent of a cluster, with the address of its metrics
// backend or "".
func (a *Agents) Connect(cluster, metricsURL string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.metrics[cluster] = metricsURL
}

// ConnectClickHouse connects the agent of a cluster that has a ClickHouse.
func (a *Agents) ConnectClickHouse(cluster string, runner clickhouse.Runner) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.metrics[cluster], a.runners[cluster] = "", runner
}

// ClickHouse implements fleet.Agents.
func (a *Agents) ClickHouse(cluster string, _ bool) clickhouse.Runner {
	return runner(func(ctx context.Context, q clickhouse.Query) (int, []byte, error) {
		a.mu.Lock()
		r, prometheus := a.runners[cluster], a.metrics[cluster]
		a.mu.Unlock()
		if r == nil && prometheus != "" {
			return 0, nil, agents.ErrNoCapability
		}
		if r == nil {
			return 0, nil, agents.ErrNotConnected
		}
		return r.RunQuery(ctx, q)
	})
}

type runner func(context.Context, clickhouse.Query) (int, []byte, error)

func (r runner) RunQuery(ctx context.Context, q clickhouse.Query) (int, []byte, error) {
	return r(ctx, q)
}

// Disconnect ends the connection of a cluster.
func (a *Agents) Disconnect(cluster string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.metrics, cluster)
	delete(a.runners, cluster)
}

// RefuseResults lets every agent answer a result with this error, or none.
func (a *Agents) RefuseResults(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuse = err
}

// RefuseSecure lets Secure fail with this error, or not.
func (a *Agents) RefuseSecure(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuseSecure = err
}

// Secured returns how often Secure was called for a cluster.
func (a *Agents) Secured(cluster string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.secured[cluster]
}

// Secure implements fleet.Agents.
func (a *Agents) Secure(_ context.Context, cluster string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.metrics[cluster]; !ok {
		return agents.ErrNotConnected
	}
	a.secured[cluster]++
	return a.refuseSecure
}

// ConnectAgain gives the agent of a cluster another connection.
func (a *Agents) ConnectAgain(cluster string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessions[cluster]++
}

// Session implements fleet.Agents.
func (a *Agents) Session(cluster, _ string) (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.metrics[cluster]; !ok {
		return 0, agents.ErrNotConnected
	}
	return a.sessions[cluster], nil
}

// SendForecasts implements fleet.Agents.
func (a *Agents) SendForecasts(_ context.Context, cluster string, session int64, forecasts *agentv1.Forecasts) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.metrics[cluster]; !ok || a.sessions[cluster] != session {
		return agents.ErrNotConnected
	}
	a.forecasts[cluster] = append(a.forecasts[cluster], forecasts)
	return nil
}

// Forecasts returns the forecasts that a cluster was sent since the last call.
func (a *Agents) Forecasts(cluster string) []*agentv1.Forecasts {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.forecasts[cluster]
	delete(a.forecasts, cluster)
	return out
}

// Results returns what a cluster was sent.
func (a *Agents) Results(cluster string) []*agentv1.TailoringStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.results[cluster])
}

// Connected implements fleet.Agents.
func (a *Agents) Connected(capability string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for name, metricsURL := range a.metrics {
		can := true
		switch capability {
		case agentlink.CapabilityPromQL:
			can = metricsURL != ""
		case agentlink.CapabilityClickHouse:
			can = a.runners[name] != nil
		case agentlink.CapabilityApply:
			can = a.appliers[name] != nil
		case agentlink.CapabilityDrain:
			can = a.drainers[name] != nil
		}
		if can {
			out = append(out, name)
		}
	}
	return out
}

// SendStatus implements fleet.Agents.
func (a *Agents) SendStatus(_ context.Context, cluster string, result *agentv1.TailoringStatus) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.metrics[cluster]; !ok {
		return agents.ErrNotConnected
	}
	if a.refuse != nil {
		return a.refuse
	}
	a.results[cluster] = append(a.results[cluster], result)
	return nil
}

// Transport implements fleet.Agents.
func (a *Agents) Transport(cluster string, _ bool) http.RoundTripper {
	return roundTripper(func(r *http.Request) (*http.Response, error) {
		a.mu.Lock()
		target, err := url.Parse(a.metrics[cluster])
		a.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if target.Host == "" {
			return nil, agents.ErrNotConnected
		}
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host, r.Host = target.Scheme, target.Host, target.Host
		return http.DefaultTransport.RoundTrip(r)
	})
}

// ClickHouse is a Prometheus for agents with a ClickHouse. Before gets the SQL.
type ClickHouse Prometheus

// Start serves it until the test ends and returns what runs queries there like an agent.
func (c *ClickHouse) Start(t testing.TB) clickhouse.Runner {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.FormValue("query")
		if c.Before != nil && c.Before(w, query) || !strings.Contains(query, "AS cpu_p95") {
			return
		}
		for _, name := range c.Containers {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"container": name, "cpu_p95": c.CPU, "cpu_p99": c.CPU, "mem_p95": c.Memory, "mem_p99": c.Memory,
				"oldest_sample": time.Now().Add(-30 * 24 * time.Hour).Unix(),
			})
		}
	}))
	t.Cleanup(server.Close)
	e, err := clickhouse.NewExecutor(clickhouse.Config{URL: server.URL}, "")
	require.NoError(t, err)
	return runner(func(ctx context.Context, q clickhouse.Query) (int, []byte, error) {
		status, body, err := e.Run(ctx, q)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = body.Close() }()
		data, err := io.ReadAll(body)
		return status, data, err
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Prometheus is a metrics backend where each container of any workload uses the
// same. Before, if it is set, is called with each query and can answer it itself
// by returning true.
type Prometheus struct {
	Containers []string
	CPU        float64
	Memory     float64
	Before     func(w http.ResponseWriter, query string) bool
	// Load is the cpu usage of all pods together in the 5 minutes before a time. Without
	// it there is none.
	Load func(time.Time) float64
}

// Start serves it until the test ends and returns its URL.
func (p *Prometheus) Start(t testing.TB) string {
	t.Helper()
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	return server.URL
}

func (p *Prometheus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	query := r.FormValue("query")
	if p.Before != nil && p.Before(w, query) {
		return
	}
	type sample struct {
		Metric map[string]string `json:"metric"`
		Value  [2]any            `json:"value"`
		Values [][2]any          `json:"values,omitempty"`
	}
	kind := "vector"
	if r.FormValue("end") != "" {
		kind = "matrix"
	}
	samples := []sample{}
	add := func(labels map[string]string, value float64) {
		s := sample{Metric: labels, Value: [2]any{time.Now().Unix(), strconv.FormatFloat(value, 'f', -1, 64)}}
		number := func(name string) float64 { v, _ := strconv.ParseFloat(r.FormValue(name), 64); return v }
		if step := number("step"); step > 0 {
			for at := number("start"); at <= number("end"); at += step {
				s.Values = append(s.Values, [2]any{at, s.Value[1]})
			}
		}
		samples = append(samples, s)
	}
	usage := 0.0
	switch {
	case strings.HasPrefix(query, "sum(max by (namespace, pod, container)"):
		if add(map[string]string{}, 0); p.Load == nil {
			samples = samples[:0]
			break
		}
		for i, v := range samples[0].Values {
			samples[0].Values[i][1] = strconv.FormatFloat(p.Load(time.Unix(int64(v[0].(float64)), 0)), 'f', -1, 64)
		}
	case query == "vector(1)":
		add(map[string]string{}, 1)
	case strings.Contains(query, "kube_"):
	case strings.Contains(query, "memory"):
		usage = p.Memory
	case strings.Contains(query, "cpu"):
		usage = p.CPU
	}
	if usage > 0 {
		for _, c := range p.Containers {
			add(map[string]string{"container": c}, usage)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": kind, "result": samples}})
}

// Drainer is the part of an agent that empties nodes. It only keeps what it is asked for.
type Drainer struct {
	mu      sync.Mutex
	plans   map[string]*consolidation.DrainPlan
	err     error
	queries []*agentv1.DrainPlanQuery
	started []*agentv1.StartDrain
	stopped []*agentv1.StopDrain
}

// Drain lets the agent of a cluster empty nodes.
func (a *Agents) Drain(cluster string) *Drainer {
	a.mu.Lock()
	defer a.mu.Unlock()
	d := &Drainer{plans: map[string]*consolidation.DrainPlan{}}
	a.drainers[cluster] = d
	return d
}

// Plan makes p what the agent answers for its node.
func (d *Drainer) Plan(p consolidation.DrainPlan) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.plans[p.Node] = &p
}

// Remove lets a node go.
func (d *Drainer) Remove(node string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.plans, node)
}

// Fail is what the agent answers to everything, or nil. An *agents.RefusedError is a no.
func (d *Drainer) Fail(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
}

// Queries, Started and Stopped are what it was asked for since the last call.
func (d *Drainer) Queries() []*agentv1.DrainPlanQuery { return taken(d, &d.queries) }

// Started has the drains that it should start.
func (d *Drainer) Started() []*agentv1.StartDrain { return taken(d, &d.started) }

// Stopped has the drains that it should end.
func (d *Drainer) Stopped() []*agentv1.StopDrain { return taken(d, &d.stopped) }

func taken[T any](d *Drainer, list *[]T) []T {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := *list
	*list = nil
	return out
}

func (a *Agents) drainer(cluster string) (*Drainer, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.metrics[cluster]; !ok {
		return nil, agents.ErrNotConnected
	}
	if a.drainers[cluster] == nil {
		return nil, agents.ErrNoCapability
	}
	return a.drainers[cluster], nil
}

// DrainPlan implements fleet.Agents.
func (a *Agents) DrainPlan(_ context.Context, cluster string, q *agentv1.DrainPlanQuery) (*consolidation.DrainAnswer, error) {
	d, err := a.drainer(cluster)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queries = append(d.queries, q)
	if d.err != nil {
		return nil, d.err
	}
	names := slices.Clone(q.GetNodes())
	if !q.GetOnly() {
		for name := range d.plans {
			names = append(names, name)
		}
		slices.Sort(names[len(q.GetNodes()):])
	}
	out := &consolidation.DrainAnswer{Blocked: []*consolidation.DrainPlan{}}
	for _, name := range names {
		p := d.plans[name]
		if p == nil || slices.Contains(q.GetSkip(), name) {
			continue
		}
		out.Nodes++
		if len(p.Blockers) == 0 {
			out.Plan = p
			break
		}
		out.Blocked = append(out.Blocked, p)
	}
	return out, nil
}

// StartDrain implements fleet.Agents.
func (a *Agents) StartDrain(_ context.Context, cluster string, m *agentv1.StartDrain) error {
	d, err := a.drainer(cluster)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.started = append(d.started, m)
	return d.err
}

// StopDrain implements fleet.Agents.
func (a *Agents) StopDrain(_ context.Context, cluster string, m *agentv1.StopDrain) error {
	d, err := a.drainer(cluster)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = append(d.stopped, m)
	return d.err
}
