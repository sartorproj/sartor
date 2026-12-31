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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/nodes"
)

func TestStore_Nodes(t *testing.T) {
	f := newFixture(t, "shop", "bank")
	get := func(cluster string) *nodes.Snapshot {
		t.Helper()
		n, err := f.Nodes(t.Context(), cluster)
		require.NoError(t, err)
		if n != nil {
			n.CollectedAt = n.CollectedAt.UTC()
		}
		return n
	}
	at := time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC)
	one, two := &nodes.Snapshot{Data: []byte("1"), CollectedAt: at}, &nodes.Snapshot{Data: []byte("2"), CollectedAt: at.Add(-time.Hour), Partial: true}
	certificate := f.registered("shop", "uid-1")
	old, err := f.open(certificate, "uid-1", "a")
	require.NoError(t, err)
	bank, err := f.open(f.registered("bank", "uid-2"), "uid-2", "a")
	require.NoError(t, err)
	assert.Nil(t, get("shop"))
	assert.Nil(t, get("nowhere"))
	require.NoError(t, f.SetNodes(t.Context(), old, one))
	require.NoError(t, f.SetNodes(t.Context(), bank, one))
	require.NoError(t, f.SetNodes(t.Context(), old, two), "the clock of the cluster may have been changed")
	assert.Equal(t, two, get("shop"))
	assert.Equal(t, one, get("bank"))

	s, err := f.open(certificate, "uid-1", "a")
	require.NoError(t, err)
	require.ErrorIs(t, f.SetNodes(t.Context(), old, one), ErrSuperseded)
	forbidden := Collector{Capability: agentlink.CapabilityNodes, Kind: "Pod", State: CollectorForbidden}
	require.NoError(t, f.SetReport(t.Context(), s, Report{Collectors: []Collector{forbidden}}))
	assert.Equal(t, two, get("shop"), "the last one stays when the permission is gone")
	require.NoError(t, f.SetReport(t.Context(), s, Report{}))
	assert.Nil(t, get("shop"), "it is turned off")
	assert.Equal(t, one, get("bank"))

	require.NoError(t, f.SetNodes(t.Context(), s, one))
	_, err = f.register(f.token("shop", true), "uid-1")
	require.NoError(t, err)
	assert.Equal(t, one, get("shop"), "it is the same cluster")
	_, err = f.register(f.token("shop", true), "uid-3")
	require.NoError(t, err)
	assert.Nil(t, get("shop"), "it was that of another cluster")

	require.NoError(t, f.Remove(t.Context(), "bank", creator))
	assert.Nil(t, get("bank"))
	require.NoError(t, f.Create(t.Context(), "bank", creator))
	assert.Nil(t, get("bank"))
}
