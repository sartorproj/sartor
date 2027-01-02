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
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func TestAgents(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	db := databasetest.Connect(t, proxy.URL)
	store := clusters.NewStore(db)
	by := actor.Actor{Kind: actor.System}
	for _, name := range []string{"east", "new"} {
		require.NoError(t, store.Create(t.Context(), name, by))
	}
	_, expires, err := store.CreateToken(t.Context(), "new", by, false, time.Hour)
	require.NoError(t, err)
	set := func(sql string, args ...any) {
		t.Helper()
		_, err := db.Exec(t.Context(), sql+" FROM clusters c WHERE c.id = cluster_id AND c.name = 'east'", args...)
		require.NoError(t, err)
	}
	set(`UPDATE agents SET registered_at = now(), last_seen_at = now(), connected_at = now(), version = '1.3.2', transport = 'grpc',
		capabilities = '{snapshot/v1}', collectors = '[{"kind":"Deployment","state":"active"},{"kind":"HorizontalPodAutoscaler","state":"active","omitted":2},
		{"kind":"Kafka","state":"notInstalled"},{"kind":"Rollout","state":"forbidden","message":"no permission"}]'`)
	_, err = db.Exec(t.Context(), `INSERT INTO agent_certificates (fingerprint, cluster_id, public_key, certificate, expires_at)
		SELECT sha256('x'), id, '', '', now() + interval '1 day' FROM clusters WHERE name = 'east'`)
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), "INSERT INTO agent_problems (cluster_id, code, message) SELECT id, 'tokenReused', 'look' FROM clusters WHERE name = 'east'")
	require.NoError(t, err)

	c := newTester(t, Options{}, full(), analyzed("east", "shop", "cart", "2"))
	c.Handler = New(Options{Service: serviceFor(full(), analyzed("east", "shop", "cart", "2")), Cluster: home, Database: db, Agents: store, Version: "1.5.0"})
	var list ClusterList
	c.get("/clusters", &list)
	require.Len(t, list.Items, 3)
	assert.Nil(t, list.AgentsUnavailable)
	byName := map[string]Cluster{}
	for _, item := range list.Items {
		byName[item.Name] = item
	}
	assert.Nil(t, byName[home].Agent)
	waiting := byName["new"].Agent
	assert.Equal(t, AgentWaiting, waiting.State)
	assert.True(t, expires.Equal(*waiting.TokenExpiresAt))
	assert.Nil(t, waiting.UpdateAvailable)
	assert.Zero(t, byName["new"].Workloads)

	east := byName["east"]
	assert.Equal(t, 1, east.Workloads)
	a := east.Agent
	assert.Equal(t, AgentConnected, a.State)
	assert.Equal(t, "1.3", *a.MinimumVersion)
	assert.True(t, *a.UpdateAvailable)
	assert.Nil(t, a.TokenExpiresAt)
	assert.Equal(t, "tokenReused", a.Problems[0].Code)
	two := int64(2)
	message := "no permission"
	assert.Equal(t, []AgentCollector{
		{Kind: "HorizontalPodAutoscaler", State: "partial", Omitted: &two}, {Kind: "Rollout", State: "forbidden", Message: &message},
	}, a.MissingCollectors)

	assert.Nil(t, a.InPlaceResize, "it hasn't said so")
	for capability, want := range map[string]AgentInPlaceResize{
		"cluster.no-resize/v1": ResizeNone, "cluster.resize/v1": ResizeRunningPods, "cluster.resize/v1,cluster.new-pods/v1": ResizeAllPods,
	} {
		set("UPDATE agents SET capabilities = $1", "{snapshot/v1,"+capability+"}")
		var one Cluster
		c.get("/clusters/east", &one)
		assert.Equal(t, want, *one.Agent.InPlaceResize)
	}

	set("UPDATE agents SET closed_at = now()")
	set("UPDATE agent_certificates SET expires_at = now() - interval '1 minute'")
	var one Cluster
	c.get("/clusters/east", &one)
	assert.Equal(t, AgentCertificateExpired, one.Agent.State)
	assert.True(t, one.Agent.CertificateExpiresAt.Before(time.Now()))
	require.NoError(t, store.Revoke(t.Context(), "east", actor.Actor{Kind: actor.System}))
	one = Cluster{}
	c.get("/clusters/east", &one)
	assert.Equal(t, AgentCertificateRevoked, one.Agent.State)
	assert.Nil(t, one.Agent.CertificateExpiresAt)

	proxy.Cut()
	list = ClusterList{}
	c.get("/clusters", &list)
	assert.True(t, *list.AgentsUnavailable)
	require.Len(t, list.Items, 2, "those with a Tailoring")
	for _, item := range list.Items {
		assert.Nil(t, item.Agent)
	}
	c.problem("/clusters/east", http.StatusServiceUnavailable, auth.CodeDatabaseUnavailable)
}
