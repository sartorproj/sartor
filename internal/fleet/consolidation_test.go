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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// checker is a server that prices a node with 4 cores at 116.80 a month.
func (f *fixture) checker() *Fleet {
	server := f.server(f.db)
	server.NodePrices = func(context.Context, *autoscalingv1alpha1.Atelier) consolidation.Prices {
		return consolidation.Prices{Source: consolidation.PriceOwn, Units: pricing.Prices{CPUPricePerCoreHour: ptr.To(0.04), MemPricePerGiBHour: ptr.To(0.0)}}
	}
	return server
}

// check does the checks that are due.
func (f *fixture) check(server *Fleet) {
	f.t.Helper()
	require.NoError(f.t, server.syncConsolidations(f.t.Context()))
	ctx, cancel := context.WithCancel(f.t.Context())
	var running sync.WaitGroup
	running.Go(func() {
		p := server.checks()
		p.Poll = 5 * time.Millisecond
		jobs.NewRunner(server.DB, logr.Discard()).RunPool(ctx, p)
	})
	defer running.Wait()
	defer cancel()
	f.eventually(func() bool {
		return f.count("jobs WHERE kind = 'consolidation' AND (run_at <= now() OR leased_until IS NOT NULL)") == 0
	}, "it isn't checked")
}

func (f *fixture) consolidation(server *Fleet, cluster string) Consolidation {
	f.t.Helper()
	all, err := server.Consolidations(f.t.Context(), access.Everything())
	require.NoError(f.t, err)
	for _, c := range all {
		if c.Cluster == cluster {
			return c
		}
	}
	require.Fail(f.t, "no cluster "+cluster)
	return Consolidation{}
}

func (f *fixture) resolved(server *Fleet, names ...string) []Found {
	f.t.Helper()
	scope := access.Everything()
	if len(names) > 0 {
		scope = access.Exactly(names)
	}
	list, err := server.Resolved(f.t.Context(), scope)
	require.NoError(f.t, err)
	return list
}

func TestConsolidations(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", nil)
	west := f.cluster("west", nil)
	server := f.checker()
	east.SendNodes(t, collecttest.KarpenterNodes(t, 3, 0), collecttest.NodesAt)
	west.SendNodes(t, collecttest.KarpenterNodes(t, 3), collecttest.NodesAt)
	pending := f.consolidation(server, "east")
	assert.Equal(t, ConsolidationPending, pending.State)
	assert.Nil(t, pending.Result)

	f.check(server)
	first := f.consolidation(server, "east")
	assert.Equal(t, ConsolidationReady, first.State)
	assert.Empty(t, first.Message)
	assert.Equal(t, "east", first.Report.Blockers[0].Cluster)
	assert.True(t, first.Report.CollectedAt.Equal(collecttest.NodesAt))
	assert.Equal(t, 1, first.Report.Totals.Blocked)
	assert.Zero(t, first.Report.Totals.Removable.Nodes, "it was never seen before")
	assert.Same(t, first.Report, f.consolidation(server, "east").Report, "it is only decoded once")
	assert.Empty(t, f.consolidation(server, "west").Report.Blockers)
	assert.Empty(t, f.resolved(server))

	// It isn't checked again without new nodes, but once a day.
	require.NoError(t, server.syncConsolidations(t.Context()))
	assert.Equal(t, 2, f.count("jobs WHERE kind = 'consolidation' AND run_at > now() + interval '20 hours'"))

	// The blocker has been there for a day.
	f.exec("UPDATE consolidation_blockers SET first_seen = first_seen - interval '1 day'")
	east.SendNodes(t, collecttest.KarpenterNodes(t, 3, 0), collecttest.NodesAt.Add(10*time.Minute))
	f.check(server)
	saving := f.consolidation(server, "east").Report.Totals.Removable
	assert.Equal(t, 1, saving.Nodes)
	assert.InDelta(t, 4*0.04*730, saving.PerMonth, 1e-6)

	// The blocker is gone.
	later := collecttest.NodesAt.Add(20 * time.Minute)
	east.SendNodes(t, collecttest.KarpenterNodes(t, 3), later)
	f.check(server)
	assert.Empty(t, f.consolidation(server, "east").Report.Blockers)
	gone := f.resolved(server)
	require.Len(t, gone, 1)
	assert.Equal(t, first.Report.Blockers[0].ID, gone[0].Blocker.ID)
	assert.True(t, gone[0].Blocker.ResolvedAt.Equal(later))
	require.Len(t, gone[0].Workloads, 1)
	assert.Equal(t, "app-0", gone[0].Workloads[0].Name)
	assert.Len(t, f.resolved(server, "east", "west"), 1)
	assert.Empty(t, f.resolved(server, "west"))

	// It comes back, and starts over.
	east.SendNodes(t, collecttest.KarpenterNodes(t, 3, 0), later.Add(10*time.Minute))
	f.check(server)
	again := f.consolidation(server, "east").Report.Blockers[0]
	assert.Equal(t, first.Report.Blockers[0].ID, again.ID)
	assert.True(t, again.Since.Equal(later.Add(10*time.Minute)), "%s", again.Since)
	assert.Empty(t, f.resolved(server))

	// What the agent collected goes with the setting, and with the cluster.
	east.SendNodes(t, nil, time.Time{})
	off := f.consolidation(server, "east")
	assert.Equal(t, ConsolidationOff, off.State)
	assert.Nil(t, off.Result)
	require.NoError(t, server.syncConsolidations(t.Context()))
	assert.Equal(t, 1, f.count("jobs WHERE kind = 'consolidation'"))
	require.NoError(t, clusters.NewStore(f.db).Remove(t.Context(), "west", actor.Actor{Kind: actor.System}))
	assert.Zero(t, f.count("consolidation_reports"))
	assert.Zero(t, f.count("consolidation_blockers"))
}

// TestConsolidations_PricesChange has a cluster whose agent sends nothing new.
func TestConsolidations_PricesChange(t *testing.T) {
	f := newFixture(t)
	f.atelier.Spec.Pricing = &autoscalingv1alpha1.PricingConfig{CPUPerCoreHour: "0.04", MemoryPerGiBHour: "0"}
	server := f.server(f.db)
	server.NodePrices = service.New(service.Options{}).NodePrices
	kube := server.Own.(store.Kubernetes).Client
	at := collecttest.NodesAt
	names := []string{"east", "west"}
	for _, name := range names {
		f.cluster(name, nil).SendNodes(t, collecttest.KarpenterNodes(t, 3, 0), at)
	}
	f.check(server)
	price := func(name string) *consolidation.NodePrice {
		t.Helper()
		p := f.consolidation(server, name).Report.Nodes[0].Price
		require.NotNil(t, p)
		return p
	}
	change := func(fn func(*autoscalingv1alpha1.Atelier)) {
		t.Helper()
		atelier := &autoscalingv1alpha1.Atelier{}
		require.NoError(t, kube.Get(t.Context(), client.ObjectKey{Name: f.atelier.Name}, atelier))
		fn(atelier)
		require.NoError(t, kube.Update(t.Context(), atelier))
	}
	due := "jobs WHERE kind = 'consolidation' AND run_at <= now()"
	for _, name := range names {
		assert.InDelta(t, 4*0.04*730, price(name).PerMonth, 1e-6)
	}
	since := f.consolidation(server, "east").Report.Blockers[0].Since

	change(func(a *autoscalingv1alpha1.Atelier) { a.Spec.Pricing.CPUPerCoreHour = "0.08" })
	f.check(server)
	for _, name := range names {
		assert.InDelta(t, 4*0.08*730, price(name).PerMonth, 1e-6)
	}
	assert.Equal(t, since, f.consolidation(server, "east").Report.Blockers[0].Since)

	change(func(a *autoscalingv1alpha1.Atelier) { a.Spec.Prometheus.URL = "http://other.invalid" })
	require.NoError(t, server.syncConsolidations(t.Context()))
	assert.Zero(t, f.count(due), "it has nothing to do with prices")

	change(func(a *autoscalingv1alpha1.Atelier) { a.Spec.Pricing = nil })
	f.check(server)
	for _, name := range names {
		assert.Equal(t, "USD", price(name).Currency)
	}

	// Without an Atelier, the list prices count too.
	require.NoError(t, kube.DeleteAllOf(t.Context(), &autoscalingv1alpha1.Atelier{}))
	f.check(server)
	assert.Equal(t, 2, f.count("jobs WHERE kind = 'consolidation' AND failures = 0 AND run_at > now() + interval '20 hours'"))
	assert.Equal(t, consolidation.PriceList, f.consolidation(server, "west").Report.Pricing.Source)
}

// TestConsolidations_Since has a blocker whose age only the server knows.
func TestConsolidations_Since(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", nil)
	server := f.checker()
	send := func(at time.Time, forbidden ...string) consolidation.Blocker {
		t.Helper()
		nodes := collecttest.KarpenterNodes(t, 3)
		pool := collecttest.KarpenterPool("WhenEmpty")
		nodes.NodePools(pool)
		nodes.Forbid(forbidden...)
		east.SendNodes(t, nodes, at)
		f.check(server)
		report := f.consolidation(server, "east").Report
		require.Len(t, report.Blockers, 1)
		return report.Blockers[0]
	}
	at := collecttest.NodesAt
	b := send(at)
	assert.Equal(t, consolidation.CodeOnlyEmptyNodes, b.Code)
	assert.Equal(t, consolidation.ReasonRecent, b.Reason)
	assert.True(t, b.Since.Equal(at))
	for hour := 2; hour <= 22; hour += 2 {
		b = send(at.Add(time.Duration(hour) * time.Hour))
		require.Equal(t, consolidation.ReasonRecent, b.Reason, "after %d hours", hour)
	}
	b = send(at.Add(24 * time.Hour))
	assert.Empty(t, b.Reason)
	assert.Positive(t, b.Alone.Nodes)
	assert.True(t, b.Since.Equal(at))

	// Nobody looked for more than two hours.
	at = at.Add(27 * time.Hour)
	b = send(at)
	assert.Equal(t, consolidation.ReasonRecent, b.Reason)
	assert.True(t, b.Since.Equal(at))
	assert.Empty(t, f.resolved(server))
}

// TestConsolidations_KindMissing can't tell whether a blocker is gone.
func TestConsolidations_KindMissing(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", nil)
	server := f.checker()
	at := collecttest.NodesAt
	nodes := collecttest.KarpenterNodes(t, 3)
	nodes.NodePools(collecttest.KarpenterPool("WhenEmpty"))
	east.SendNodes(t, nodes, at)
	f.check(server)
	require.Len(t, f.consolidation(server, "east").Report.Blockers, 1)

	nodes.Forbid("nodepools")
	east.SendNodes(t, nodes, at.Add(time.Hour))
	f.check(server)
	partial := f.consolidation(server, "east")
	assert.Equal(t, ConsolidationReady, partial.State)
	assert.True(t, partial.Report.Partial)
	assert.NotEmpty(t, partial.Report.Missing)
	assert.Empty(t, f.resolved(server))
	assert.Equal(t, 1, f.count("consolidation_blockers"), "it still counts from when it was first seen")

	nodes = collecttest.KarpenterNodes(t, 3)
	nodes.NodePools(collecttest.KarpenterPool("WhenEmpty"))
	east.SendNodes(t, nodes, at.Add(2*time.Hour))
	f.check(server)
	b := f.consolidation(server, "east").Report.Blockers
	require.Len(t, b, 1)
	assert.True(t, b[0].Since.Equal(at), "%s", b[0].Since)
}

func TestConsolidations_Unreadable(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", nil)
	server := f.checker()
	nodes := collecttest.KarpenterNodes(t, 3, 0)
	east.SendNodes(t, nodes, collecttest.NodesAt)
	f.check(server)
	f.exec("UPDATE node_snapshots SET facts = 'x', received_at = now() + interval '1 second'")
	f.check(server)
	c := f.consolidation(server, "east")
	assert.Equal(t, ConsolidationFailed, c.State)
	assert.Contains(t, c.Message, "can't be read")
	assert.Len(t, c.Report.Blockers, 1, "the last report stays")
	assert.Equal(t, 1, f.count("jobs WHERE kind = 'consolidation' AND run_at BETWEEN now() AND now() + interval '11 minutes'"))

	east.SendNodes(t, nodes, collecttest.NodesAt.Add(time.Minute))
	f.check(server)
	assert.Equal(t, ConsolidationReady, f.consolidation(server, "east").State)
}

func TestConsolidationState(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	pod := clusters.Collector{Capability: "collector.nodes/v1", Kind: "Pod", State: clusters.CollectorActive}
	node := pod
	node.Kind = "Node"
	other := clusters.Collector{Capability: "collector.workload/v1", Kind: "Deployment", State: clusters.CollectorActive}
	forbidden := func(c clusters.Collector) clusters.Collector { c.State = clusters.CollectorForbidden; return c }
	budgets := forbidden(clusters.Collector{Capability: pod.Capability, Group: "policy", Kind: "PodDisruptionBudget"})
	failed := pod
	failed.State, failed.Message = clusters.CollectorFailed, "the API server is away"
	done := checked{result: &consolidation.Result{}}
	all := []clusters.Collector{other, pod, node}
	for _, tc := range []struct {
		name    string
		change  func(*clusters.Cluster)
		report  checked
		state   ConsolidationState
		message []string
	}{
		{name: "ready", report: done, state: ConsolidationReady},
		{name: "never connected", change: func(c *clusters.Cluster) { *c = clusters.Cluster{} }, state: ConsolidationNoAgent, message: []string{"never connected"}},
		{
			name: "too old", change: func(c *clusters.Cluster) { c.Capabilities, c.Version = []string{"snapshot/v1"}, "0.3.0" },
			state: ConsolidationOff, message: []string{"(0.3.0) is too old", "later than 0.3.0", "--collect-nodes", "agent.collectNodes.enabled=true"},
		},
		{
			name: "off", change: func(c *clusters.Cluster) { c.Collectors = []clusters.Collector{other} },
			state: ConsolidationOff, message: []string{"off by default", "--collect-nodes", "agent.collectNodes.enabled=true"},
		},
		{
			name: "no permission", change: func(c *clusters.Cluster) { c.Collectors = []clusters.Collector{forbidden(pod), forbidden(node)} }, report: done,
			state: ConsolidationNoPermission, message: []string{"list pods and nodes", "nodes_role.yaml", "agent.collectNodes.enabled=true"},
		},
		{name: "budgets are missing", change: func(c *clusters.Cluster) { c.Collectors = append(all, budgets) }, report: done, state: ConsolidationReady},
		{
			name: "the agent can't read", change: func(c *clusters.Cluster) { c.Collectors = []clusters.Collector{failed, node} }, report: done,
			state: ConsolidationFailed, message: []string{"the API server is away"},
		},
		{name: "not checked", report: checked{err: "It is broken."}, state: ConsolidationFailed, message: []string{"It is broken."}},
		{name: "nothing yet", state: ConsolidationPending, message: []string{"hasn't sent"}},
		{
			name: "disconnected", change: func(c *clusters.Cluster) { c.LastSeenAt = ptr.To(now.Add(-3 * time.Hour)) }, report: done,
			state: ConsolidationDisconnected, message: []string{"isn't connected", "2026-06-10 at 09:00 UTC"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := clusters.Cluster{
				Capabilities: []string{"collector.nodes/v1"}, Collectors: all, RegisteredAt: ptr.To(now.Add(-time.Hour)), ConnectedAt: ptr.To(now.Add(-time.Hour)),
				LastSeenAt: &now, CertificateExpiresAt: ptr.To(now.Add(time.Hour)),
			}
			if tc.change != nil {
				tc.change(&c)
			}
			state, message := consolidationState(c, tc.report, now)
			assert.Equal(t, tc.state, state, message)
			assert.Equal(t, len(tc.message) == 0, message == "")
			for _, part := range tc.message {
				assert.Contains(t, message, part)
			}
			assert.False(t, strings.Contains(message, "  "))
		})
	}
}
