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
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
	"github.com/sartorproj/sartor/internal/server/auth"
)

// checkNodes lets the server check the nodes of these clusters that were collected at
// this time.
func (f *fleetTester) checkNodes(at time.Time, names ...string) {
	f.Helper()
	ctx, cancel := context.WithCancel(f.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.fleet.Run(ctx) }()
	defer func() { cancel(); <-done }()
	require.Eventually(f.T, func() bool {
		list, err := f.fleet.Consolidations(f.Context(), access.Everything())
		require.NoError(f.T, err)
		ready := map[string]bool{}
		for _, c := range list {
			ready[c.Cluster] = c.Result != nil && c.Report.CollectedAt.Equal(at)
		}
		for _, name := range names {
			if !ready[name] {
				return false
			}
		}
		return true
	}, 40*time.Second, 20*time.Millisecond)
}

func TestConsolidation(t *testing.T) {
	c := newFleetTester(t, full())
	east, west := c.cluster("east", nil), c.cluster("west", nil)
	at := collecttest.NodesAt
	east.SendNodes(t, collecttest.KarpenterNodes(t, 5, 0, 1, 2), at)
	c.checkNodes(at, "east")
	east.BlockedSince(t, at.Add(-25*time.Hour))
	at = at.Add(10 * time.Minute)
	east.SendNodes(t, collecttest.KarpenterNodes(t, 5, 0, 1, 2), at)
	west.SendNodes(t, collecttest.KarpenterNodes(t, 3, 0), at)
	c.checkNodes(at, "east", "west")
	c.cluster("quiet", nil)

	var all Consolidation
	c.get("/consolidation", &all)
	states := map[string]ConsolidationState{}
	for _, item := range all.Items {
		states[item.Cluster] = item.State
		assert.Equal(t, item.State == ConsolidationReady, item.Message == nil, item.Cluster)
		assert.Equal(t, item.State == ConsolidationReady, item.Report != nil, item.Cluster)
	}
	assert.Equal(t, map[string]ConsolidationState{
		home: ConsolidationNoAgent, "east": ConsolidationReady, "west": ConsolidationReady, "quiet": ConsolidationOff,
	}, states)
	c.get("/consolidation?cluster=east", &all)
	require.Len(t, all.Items, 1)
	totals := all.Items[0].Report.Totals
	assert.Equal(t, 5, totals.Nodes)
	assert.Equal(t, 3, totals.Blocked)
	assert.Equal(t, 3, totals.Removable.Nodes)
	assert.Positive(t, totals.Removable.PerMonth)

	blockers := func(query string) (names []string, total int) {
		t.Helper()
		var list ConsolidationBlockerList
		c.get("/consolidation/blockers"+query, &list)
		for _, b := range list.Items {
			names = append(names, b.Cluster+"/"+b.Object.Name)
		}
		return names, list.Total
	}
	names, total := blockers("")
	assert.Equal(t, 4, total)
	assert.Equal(t, "west/app-0", names[3], "it has no amount yet")
	for query, want := range map[string]int{
		"?cluster=east": 3, "?code=doNotDisrupt": 4, "?code=pdbNotNow": 0, "?autoscaler=karpenter": 4, "?autoscaler=clusterAutoscaler": 0,
		"?effect=blocks": 4, "?effect=temporary": 0, "?namespace=shop": 4, "?namespace=other": 0, "?kind=Deployment&name=app-0": 2,
		"?name=app": 0, "?search=APP-1": 1, "?search=%20app%20": 4, "?search=nothing": 0, "?resolved=true": 0, "?resolved=false": 4,
	} {
		_, got := blockers(query)
		assert.Equal(t, want, got, query)
	}
	names, _ = blockers("?sort=since&order=asc")
	assert.Equal(t, "west/app-0", names[3], "it is the youngest")

	// Pages have each one once, in either order.
	for _, query := range []string{"", "&order=asc", "&sort=nodes", "&sort=since"} {
		seen, token := map[string]bool{}, ""
		for {
			var page ConsolidationBlockerList
			c.get("/consolidation/blockers?pageSize=1"+query+token, &page)
			require.Len(t, page.Items, 1)
			assert.False(t, seen[page.Items[0].ID], query)
			seen[page.Items[0].ID] = true
			if page.NextPageToken == nil {
				break
			}
			token = "&pageToken=" + url.QueryEscape(*page.NextPageToken)
		}
		assert.Len(t, seen, 4, query)
	}

	nodes := func(query string) ConsolidationNodeList {
		t.Helper()
		var list ConsolidationNodeList
		c.get("/consolidation/nodes"+query, &list)
		return list
	}
	first := nodes("?cluster=east&blocked=true")
	assert.Equal(t, totals.Blocked, first.Total, "it is the same as in the totals")
	ref := first.Items[0].Blockers[0]
	assert.Equal(t, consolidation.CodeDoNotDisrupt, ref.Code)
	assert.Equal(t, "Deployment", ref.Object.Kind)
	assert.Equal(t, 1, nodes("?blocker="+ref.ID).Total)
	for query, want := range map[string]int{
		"": 8, "?cluster=west": 3, "?blocked=false": 4, "?outcome=removable": 3, "?outcome=recent": 1, "?outcome=notManaged": 2, "?autoscaler=karpenter": 6,
		"?search=NODE-0": 2, "?search=general": 6,
	} {
		assert.Equal(t, want, nodes(query).Total, query)
	}
	byName := nodes("?sort=name&order=asc").Items
	assert.Equal(t, []string{"node-0", "node-0", "node-1"}, []string{byName[0].Name, byName[1].Name, byName[2].Name})
	assert.Equal(t, "east", byName[0].Cluster)
	assert.NotEmpty(t, nodes("?sort=price&pageSize=2").NextPageToken)

	for path, code := range map[string]string{
		"/consolidation/blockers?pageSize=0": "invalid_parameter", "/consolidation/blockers?code=x": "invalid_parameter",
		"/consolidation/nodes?sort=x": "invalid_parameter", "/consolidation/nodes?pageToken=x": "invalid_page_token",
		"/consolidation/nodes?outcome=x": "invalid_parameter",
	} {
		c.problem(path, http.StatusBadRequest, code)
	}
	// A page token is only for the same question.
	next := nodes("?pageSize=1").NextPageToken
	c.problem("/consolidation/nodes?pageSize=1&cluster=east&pageToken="+url.QueryEscape(*next), http.StatusBadRequest, "invalid_page_token")

	// What is gone is listed for a while.
	at = at.Add(10 * time.Minute)
	east.SendNodes(t, collecttest.KarpenterNodes(t, 5, 0, 1), at)
	c.checkNodes(at, "east")
	var gone ConsolidationBlockerList
	c.get("/consolidation/blockers?resolved=true", &gone)
	require.Len(t, gone.Items, 1)
	assert.Equal(t, "app-2", gone.Items[0].Object.Name)
	assert.True(t, gone.Items[0].ResolvedAt.Equal(at))
	_, total = blockers("?resolved=true&cluster=west")
	assert.Zero(t, total)
	_, total = blockers("?resolved=true&search=app-1")
	assert.Zero(t, total)
}

func TestConsolidation_WithoutFleet(t *testing.T) {
	c := newTester(t, Options{}, full(), tailoring("east", "shop", "new"))
	var all Consolidation
	c.get("/consolidation", &all)
	require.Len(t, all.Items, 2)
	for _, item := range all.Items {
		assert.Equal(t, ConsolidationNoAgent, item.State)
		assert.NotEmpty(t, item.Message)
	}
	var blockers ConsolidationBlockerList
	c.get("/consolidation/blockers", &blockers)
	assert.Empty(t, blockers.Items)
	c.get("/consolidation/blockers?resolved=true", &blockers)
	assert.Zero(t, blockers.Total)
	var nodes ConsolidationNodeList
	c.get("/consolidation/nodes", &nodes)
	assert.Zero(t, nodes.Total)
}

// TestConsolidation_LimitedKeys must not tell a key anything about other clusters.
func TestConsolidation_LimitedKeys(t *testing.T) {
	c := newFleetTester(t)
	at := collecttest.NodesAt
	for i, name := range []string{"east", "west"} {
		c.cluster(name, nil).SendNodes(t, collecttest.KarpenterNodes(t, 3+i, 0), at)
	}
	c.checkNodes(at, "east", "west")
	limited := newTesterFor(t, Options{Agents: c.handler.Agents, Fleet: c.fleet, Database: c.db}, c.k8s)
	key := limitedKey(t, c.db, "east")
	var all Consolidation
	limited.get("/consolidation", &all, "X-API-Key", key)
	require.Len(t, all.Items, 1)
	assert.Equal(t, "east", all.Items[0].Cluster)
	var blockers ConsolidationBlockerList
	limited.get("/consolidation/blockers", &blockers, "X-API-Key", key)
	assert.Equal(t, 1, blockers.Total)
	limited.get("/consolidation/blockers?resolved=true", &blockers, "X-API-Key", key)
	assert.Zero(t, blockers.Total)
	var nodes ConsolidationNodeList
	limited.get("/consolidation/nodes", &nodes, "X-API-Key", key)
	assert.Equal(t, 3, nodes.Total)
	for _, path := range []string{"/consolidation?", "/consolidation/blockers?", "/consolidation/blockers?resolved=true&", "/consolidation/nodes?"} {
		limited.problem(path+"cluster=west", http.StatusForbidden, auth.CodeForbidden, "X-API-Key", key)
	}
}

// TestConsolidation_Namespaces has keys that see only a namespace of a cluster, where the
// numbers and amounts of its nodes would tell something about all others.
func TestConsolidation_Namespaces(t *testing.T) {
	c := newFleetTester(t)
	at := collecttest.NodesAt
	east, west := c.cluster("east", nil), c.cluster("west", nil)
	east.SendNodes(t, collecttest.KarpenterNodes(t, 3, 0), at)
	west.SendNodes(t, collecttest.KarpenterNodes(t, 6, 0, 1, 2), at)
	c.checkNodes(at, "east", "west")
	at = at.Add(10 * time.Minute)
	west.SendNodes(t, collecttest.KarpenterNodes(t, 6, 0, 1), at)
	c.checkNodes(at, "west")
	limited := newTesterFor(t, Options{Agents: c.handler.Agents, Fleet: c.fleet, Database: c.db}, c.k8s)
	admin := keyFor(t, c.db, apikey.Key{Role: access.Admin})
	paths := []string{"/consolidation?", "/consolidation/blockers?", "/consolidation/blockers?resolved=true&", "/consolidation/nodes?"}
	answer := func(path string, key []string) string {
		t.Helper()
		rec := limited.send(http.MethodGet, path, key...)
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", path, rec.Body)
		return rec.Body.String()
	}
	for _, path := range paths {
		require.Contains(t, answer(path, admin), `"west"`, path)
	}

	for name, k := range map[string]apikey.Key{
		"one":                {Role: access.Viewer, Clusters: []string{"east"}, Namespaces: []string{"shop"}},
		"in all clusters":    {Role: access.Operator, Namespaces: []string{"shop"}},
		"every one, by name": {Role: access.Viewer, Clusters: []string{"east"}, Namespaces: []string{"*"}},
	} {
		key := keyFor(t, c.db, k)
		for _, path := range paths {
			for _, query := range []string{"", "cluster=east", "cluster=west", "cluster=nowhere"} {
				limited.problem(path+query, http.StatusForbidden, auth.CodeForbidden, key...)
			}
		}
		limited.problem("/consolidation/blockers?namespace=shop", http.StatusForbidden, auth.CodeForbidden, key...)
		assert.NotEmpty(t, limited.send(http.MethodGet, "/clusters", key...).Body.String(), name)
	}

	// The whole of one cluster and a namespace of another give only what is about the first.
	whole := keyFor(t, c.db, apikey.Key{Role: access.Viewer, Clusters: []string{"east"}})
	mixed := keyFor(t, c.db, apikey.Key{Role: access.Viewer, Clusters: []string{"east"}})
	rule := fmt.Sprintf(`{"role": "operator", "clusters": ["west"], "namespaces": ["shop"], "subject": {"type": "apiKey", "id": %q}}`, idOf(mixed))
	require.Equal(t, http.StatusCreated, limited.sendBody(http.MethodPut, "/access-rules/west", rule, admin...).Code)
	require.Contains(t, answer("/clusters", mixed), `"west"`)
	for _, path := range paths {
		got := answer(path, mixed)
		assert.Equal(t, answer(path+"cluster=east", admin), got, path)
		assert.Equal(t, answer(path, whole), got, path)
		assert.NotContains(t, got, "west", path)
		hidden, none := limited.send(http.MethodGet, path+"cluster=west", mixed...), limited.send(http.MethodGet, path+"cluster=nope", mixed...)
		assert.Equal(t, http.StatusForbidden, hidden.Code, path)
		assert.Equal(t, strings.ReplaceAll(none.Body.String(), "nope", "west"), hidden.Body.String(), path)
	}

	// Nor does the page token of somebody else lead further.
	var page ConsolidationNodeList
	limited.get("/consolidation/nodes?pageSize=1", &page, admin...)
	limited.get("/consolidation/nodes?pageSize=100&pageToken="+url.QueryEscape(*page.NextPageToken), &page, mixed...)
	assert.Equal(t, 3, page.Total)
	for _, n := range page.Items {
		assert.Equal(t, "east", n.Cluster)
	}
}
