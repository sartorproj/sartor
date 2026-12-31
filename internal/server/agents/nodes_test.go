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

package agents

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/nodes"
)

func nodesOf(t *testing.T, name string) *nodes.Snapshot {
	t.Helper()
	w := nodes.NewWriter()
	require.NoError(t, w.Add(&agentv1.NodeFacts{Nodes: []*agentv1.Node{{Name: name}}}))
	data, err := w.Finish()
	require.NoError(t, err)
	return &nodes.Snapshot{Data: data, CollectedAt: time.Now().UTC().Truncate(time.Microsecond)}
}

func messages(s *nodes.Snapshot, size int) (out []*agentv1.ConnectRequest) {
	for _, p := range s.Parts(size) {
		out = append(out, &agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_NodeSnapshot{NodeSnapshot: p}})
	}
	return out
}

func nodesReport() *agentv1.ConnectRequest {
	m := reportOf(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE)
	m.GetReport().Collectors = append(m.GetReport().Collectors, &agentv1.Collector{
		Capability: agentlink.CapabilityNodes, Kind: "Pod", State: agentv1.CollectorState_COLLECTOR_STATE_FORBIDDEN, Message: "missing permission",
	})
	return m
}

func (f *fixture) nodes() *nodes.Snapshot {
	f.t.Helper()
	s, err := f.store.Nodes(f.t.Context(), "shop")
	require.NoError(f.t, err)
	if s != nil {
		s.CollectedAt = s.CollectedAt.UTC()
	}
	return s
}

func TestHub_Nodes(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	a := f.connect(r, config, false, helloOf("shop", "1.4.0", agentlink.CapabilityNodes))
	assert.Contains(t, a.welcome().GetCapabilities(), agentlink.CapabilityNodes)
	a.store(nodesReport())
	assert.Equal(t, "missing permission", f.cluster("shop").Collectors[1].Message)

	first, second := nodesOf(t, "a"), nodesOf(t, "b")
	parts := messages(first, 10)
	require.Greater(t, len(parts), 2)
	for i, m := range parts {
		assert.Nil(t, f.nodes())
		if i == 1 { // Other messages can come in between.
			a.store(a.objects([]*agentv1.Object{object("Deployment", "web", "1")}))
		}
		a.store(m)
	}
	assert.Equal(t, first, f.nodes())

	// The connection ends in the middle of the next one.
	parts = messages(second, 10)
	a.store(parts[0])
	a = f.connect(r, config, false, helloOf("shop", "1.4.0", agentlink.CapabilityNodes))
	a.welcome()
	for _, m := range parts[1:] {
		a.store(m)
	}
	assert.Equal(t, first, f.nodes(), "it isn't put together from two connections")

	// What can't be used is confirmed all the same, or it would come again and again.
	broken := messages(&nodes.Snapshot{Data: []byte("private"), CollectedAt: time.Now()}, 100)[0]
	a.store(broken)
	assert.Equal(t, first, f.nodes())
	assert.Contains(t, f.logs.String(), "nodes and pods that can't be used")
	assert.NotContains(t, f.logs.String(), "private")
	a.store(messages(second, 1<<20)[0])
	assert.Equal(t, second, f.nodes())

	// An older agent, or one that has it turned off, doesn't report the kinds.
	a = f.connect(r, config, false, helloOf("shop", "1.4.0"))
	a.welcome()
	assert.Equal(t, second, f.nodes(), "not before it has said so")
	a.store(reportOf(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE))
	assert.Nil(t, f.nodes())
}

func TestHub_NodesWhileTheDatabaseIsAway(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	f := newFixture(t, proxy.URL)
	r := f.replica(testTiming)
	a := f.connect(r, f.register(r, "shop"), false, helloOf("shop", "1.4.0", agentlink.CapabilityNodes))
	a.welcome()
	want := nodesOf(t, "a")
	proxy.Cut()
	a.send(messages(want, 1<<20)[0])
	a.send(a.heartbeat())
	require.NotNil(t, a.receive().GetHeartbeatReply())
	eventually(t, func() bool { return strings.Contains(f.logs.String(), "trying again") })
	proxy.Restore()
	require.Equal(t, a.number, a.receive().GetAck().GetNumber())
	assert.Equal(t, want, f.nodes())
}
