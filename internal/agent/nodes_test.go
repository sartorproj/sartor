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

package agent

import (
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/nodes"
	nodescollect "github.com/sartorproj/sartor/internal/nodes/collect"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
)

func nodeAPI(t *testing.T) *collecttest.API {
	t.Helper()
	api := collecttest.New(t)
	api.Nodes(corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a"}})
	return api
}

func setPod(api *collecttest.API, name string) {
	api.Pods(corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}, Spec: corev1.PodSpec{NodeName: "a"}})
}

func nodeCollector(t *testing.T, api *collecttest.API, interval time.Duration) *nodescollect.Collector {
	t.Helper()
	reader, err := nodescollect.NewReader(api.Config())
	require.NoError(t, err)
	c := nodescollect.NewCollector(reader, logr.Discard())
	c.Interval, c.Recheck, c.Retry = interval, 20*time.Millisecond, 20*time.Millisecond
	return c
}

// pod returns the name of the only pod that the server has.
func (s *server) pod() string {
	s.t.Helper()
	n, err := s.store.Nodes(s.t.Context(), "shop")
	require.NoError(s.t, err)
	if n == nil {
		return ""
	}
	f, err := nodes.Decode(n.Data)
	require.NoError(s.t, err)
	require.Len(s.t, f.GetPods(), 1)
	return f.GetPods()[0].GetName()
}

func nodeStates(c clusters.Cluster) map[string]clusters.Collector {
	out := map[string]clusters.Collector{}
	for _, k := range c.Collectors {
		if k.Capability == agentlink.CapabilityNodes {
			out[k.Kind] = k
		}
	}
	return out
}

func TestAgent_Nodes(t *testing.T) {
	s := newServer(t)
	authority, _ := newAuthority(t)
	r := s.start(authority, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	c.putToken(s.token("shop", false))
	api := nodeAPI(t)
	setPod(api, "one")
	api.Forbid("pods", "csinodes")
	o := c.options(r, r.grpc)
	o.Nodes = nodeCollector(t, api, 20*time.Millisecond)
	p := c.run(o, testTiming)

	eventually(t, func() bool { return nodeStates(s.cluster("shop"))["Pod"].State == clusters.CollectorForbidden }, "it says what is missing")
	s.waitFor("web=1")
	states := nodeStates(s.cluster("shop"))
	assert.Equal(t, "missing permission to list pods in the whole cluster", states["Pod"].Message)
	assert.Equal(t, clusters.CollectorNotInstalled, states["NodePool"].State)
	assert.Contains(t, s.cluster("shop").Capabilities, agentlink.CapabilityNodes)
	assert.Empty(t, s.pod())

	api.Forbid("csinodes")
	eventually(t, func() bool { return s.pod() == "one" }, "it works without a restart")
	eventually(t, func() bool {
		states := nodeStates(s.cluster("shop"))
		return states["Pod"].State == clusters.CollectorActive && states["CSINode"].State == clusters.CollectorForbidden
	}, "the server knows what is still missing")
	setPod(api, "two")
	eventually(t, func() bool { return s.pod() == "two" }, "the next one")

	api.Forbid("nodes")
	eventually(t, func() bool { return nodeStates(s.cluster("shop"))["Node"].State == clusters.CollectorForbidden }, "the permission is gone")
	assert.Equal(t, "two", s.pod(), "the last one stays")
	p.stop()

	c.run(c.options(r, r.grpc), testTiming)
	eventually(t, func() bool { return s.pod() == "" }, "it is turned off")
	assert.Empty(t, nodeStates(s.cluster("shop")))
}

// The snapshot is sent again to a server that has removed the cluster.
func TestAgent_NodesAfterAnotherRegistration(t *testing.T) {
	s := newServer(t)
	authority, _ := newAuthority(t)
	r := s.start(authority, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1")
	c.putToken(s.token("shop", false))
	api := nodeAPI(t)
	setPod(api, "one")
	o := c.options(r, r.grpc)
	o.Nodes = nodeCollector(t, api, time.Hour)
	c.run(o, testTiming)
	eventually(t, func() bool { return s.pod() == "one" }, "the first one")
	require.NoError(t, s.store.Remove(t.Context(), "shop", by))
	c.putToken(s.token("shop", false))
	eventually(t, func() bool { return s.pod() == "one" }, "it has it again")
}

// nodesScript is a server that keeps the snapshots that it gets.
type nodesScript struct {
	capabilities []string
	ends         int
	// waits is true when the connection stays until the end of a snapshot arrives.
	waits   bool
	confirm bool
	reports []*agentv1.Report
}

// quiet is how long the agent has to send something that it shouldn't.
const quiet = 300 * time.Millisecond

func (n *nodesScript) connect(stream serverStream) error {
	// With a short interval, the agent would take a busy machine for a silent server.
	w := welcome(nil, time.Hour)
	w.GetWelcome().Capabilities = n.capabilities
	if err := stream.Send(w); err != nil {
		return err
	}
	received := make(chan *agentv1.ConnectRequest)
	go func() {
		defer close(received)
		for {
			m, err := stream.Recv()
			if err != nil {
				return
			}
			select {
			case received <- m:
			case <-stream.Context().Done():
				return
			}
		}
	}()
	var over <-chan time.Time
	if !n.waits {
		over = time.After(quiet)
	}
	for {
		var m *agentv1.ConnectRequest
		select {
		case <-over:
			return nil
		case m = <-received:
		}
		switch {
		case m == nil:
			return errors.New("the agent has gone")
		case m.GetReport() != nil:
			n.reports = append(n.reports, m.GetReport())
		case m.GetNodeSnapshot().GetLast():
			n.ends++
			if !n.confirm {
				return nil
			}
			over = time.After(quiet)
		}
		if err := stream.Send(ack(m.GetNumber())); err != nil {
			return err
		}
	}
}

func TestSession_Nodes(t *testing.T) {
	authority, _ := newAuthority(t)
	api := nodeAPI(t)
	setPod(api, "one")
	var broken atomic.Bool
	api.Before(func(string, string) error {
		if broken.Load() {
			return errors.New("away")
		}
		return nil
	})
	server := &nodesScript{}
	a := scripted(t, authority, newCluster(t, "uid-1"), server.connect)
	a.options.Nodes = nodeCollector(t, api, time.Hour)
	attempt := func() {
		t.Helper()
		require.ErrorContains(t, a.attempt(t.Context()), "closed the connection")
	}

	attempt()
	assert.Zero(t, server.ends, "an older server doesn't know the message")
	assert.Empty(t, api.Requests(), "and nothing is read for it")
	for _, r := range server.reports {
		assert.Empty(t, r.GetCollectors())
	}

	server.capabilities, server.waits = []string{agentlink.CapabilityNodes}, true
	attempt()
	assert.Equal(t, 1, server.ends)
	require.NotEmpty(t, server.reports)
	assert.True(t, slices.ContainsFunc(server.reports[len(server.reports)-1].GetCollectors(), func(c *agentv1.Collector) bool {
		return c.GetCapability() == agentlink.CapabilityNodes && c.GetKind() == "Pod"
	}))
	before := len(api.Requests())
	server.confirm = true
	attempt()
	assert.Equal(t, 2, server.ends, "the end was not confirmed")
	server.waits = false
	attempt()
	assert.Equal(t, 2, server.ends, "it has it now")
	assert.Len(t, api.Requests(), before, "it isn't read again for that")
	assert.False(t, strings.Contains(server.reports[0].String(), "Pod"))
}

func TestSyncing_ReportDue(t *testing.T) {
	a := &agentv1.Collector{Kind: "A", State: agentv1.CollectorState_COLLECTOR_STATE_ACTIVE}
	b := &agentv1.Collector{Kind: "B", State: agentv1.CollectorState_COLLECTOR_STATE_ACTIVE}
	report := func(c ...*agentv1.Collector) *agentv1.Report { return &agentv1.Report{Collectors: c} }
	y := &syncing{}
	assert.True(t, y.reportDue(report(a)))
	y.reported, y.at = report(a, b), time.Now()
	assert.False(t, y.reportDue(report(a, b)))
	assert.True(t, y.reportDue(report(a)))
	assert.True(t, y.reportDue(report(a, b, b)))
	changed := proto.CloneOf(b)
	changed.State = agentv1.CollectorState_COLLECTOR_STATE_FORBIDDEN
	assert.True(t, y.reportDue(report(a, changed)))
}
