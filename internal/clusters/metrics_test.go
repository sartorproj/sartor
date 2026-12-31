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

package clusters

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

func TestMetricsOf(t *testing.T) {
	queries := []string{agentlink.CapabilityPromQL}
	assert.Equal(t, MetricsAgent, MetricsOf(MetricsAuto, queries))
	assert.Equal(t, MetricsAgent, MetricsOf(MetricsAuto, []string{agentlink.CapabilityClickHouse}))
	assert.Equal(t, MetricsCentral, MetricsOf(MetricsAuto, nil))
	assert.Equal(t, MetricsAgent, MetricsOf(MetricsAgent, nil))
	assert.Equal(t, MetricsCentral, MetricsOf(MetricsCentral, queries))
}

func TestStore_Places(t *testing.T) {
	db := databasetest.New(t)
	s := NewStore(db)
	for _, name := range []string{"east", "west", "new"} {
		require.NoError(t, s.Create(t.Context(), name, creator))
	}
	set := func(name, columns string) {
		_, err := db.Exec(t.Context(), "UPDATE agents SET registered_at = now(), "+columns+
			" FROM clusters c WHERE c.id = cluster_id AND c.name = $1", name)
		require.NoError(t, err)
	}
	set("east", "capabilities = ARRAY['"+agentlink.CapabilityPromQL+"'], snapshot_at = now(), last_seen_at = now()")
	set("west", "last_seen_at = now() - interval '1 hour'")

	places, err := s.Places(t.Context())
	require.NoError(t, err)
	require.Len(t, places, 2, "the agent of the third has never connected")
	assert.Equal(t, Place{ID: places[0].ID, Name: "east", Label: "east", Source: MetricsAgent, CanQuery: true,
		Complete: true, Connected: true}, places[0])
	assert.Equal(t, Place{ID: places[1].ID, Name: "west", Label: "west", Source: MetricsCentral}, places[1])

	require.NoError(t, s.SetMetrics(t.Context(), "east", new(MetricsCentral), new("prod"), creator))
	places, err = s.Places(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "prod", places[0].Label)
	assert.Equal(t, MetricsCentral, places[0].Source)
	assert.Equal(t, "west", places[1].Label)
	set("west", "capabilities = ARRAY['"+agentlink.CapabilityClickHouse+"']")
	places, err = s.Places(t.Context())
	require.NoError(t, err)
	assert.Equal(t, Place{ID: places[1].ID, Name: "west", Label: "west", Source: MetricsAgent, CanQuery: true, ClickHouse: true}, places[1])
	set("west", "capabilities = ARRAY['"+agentlink.CapabilityApply+"'], kubernetes_version = 'v1.36.2'")
	places, err = s.Places(t.Context())
	require.NoError(t, err)
	assert.Equal(t, Place{ID: places[1].ID, Name: "west", Label: "west", Source: MetricsCentral, CanApply: true, Kubernetes: "v1.36.2"}, places[1])
	require.ErrorIs(t, s.SetMetrics(t.Context(), "none", nil, new("a"), creator), ErrUnknown)
	require.ErrorContains(t, s.SetMetrics(t.Context(), "east", new(MetricsSource("x")), nil, creator), "must be")

	events, err := audit.NewLog(db, "", logr.Discard()).Events(t.Context(), audit.Query{Scope: access.Everything(), Action: "cluster.update", Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, map[string]any{"metricsSource": "central", "metricsLabel": "prod"}, events[0].Details)
}
