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
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sartorproj/sartor/internal/agent/record"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/visible"
)

func (s *server) changes() (out []string) {
	s.t.Helper()
	list, err := clusterchanges.List(s.t.Context(), s.db, clusterchanges.Query{
		Scope: visible.Everything(), Since: time.Unix(0, 0), Before: time.Now().Add(time.Hour), Limit: 100,
	})
	require.NoError(s.t, err)
	for _, c := range list {
		for _, f := range c.Fields {
			out = append(out, c.Object.Name+" "+f.Path+" "+*f.After)
		}
	}
	return out
}

func (s *server) gaps() (out []clusterchanges.Gap) {
	s.t.Helper()
	now := time.Now()
	out, err := clusterchanges.Gaps(s.t.Context(), s.db, clusterchanges.Query{
		Scope: visible.Everything(), Clusters: []string{"shop"}, Types: []clusterchanges.Kind{clusterchanges.Spec}, Since: now.Add(-time.Hour), Before: now,
	}, "", now)
	require.NoError(s.t, err)
	return out
}

func (c *cluster) scale(replicas int64) {
	c.t.Helper()
	_, err := c.dynamic.Resource(deployments).Namespace("shop").Update(c.t.Context(), deployment("web", replicas), metav1.UpdateOptions{})
	require.NoError(c.t, err)
}

func TestAgent_Changes(t *testing.T) {
	s := newServer(t)
	authority, _ := newAuthority(t)
	r := s.start(authority, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	c.putToken(s.token("shop", false))
	p := c.run(c.options(r, r.grpc), testTiming)
	reason := func(want clusterchanges.Reason, open bool) func() bool {
		return func() bool {
			gaps := s.gaps()
			return len(gaps) == 1 && gaps[0].Reason == want && (gaps[0].To == nil) == open
		}
	}
	eventually(t, reason(clusterchanges.Off, true), "it says that nothing is recorded")
	c.scale(2)
	s.waitFor("web=2")
	p.stop()

	o := c.options(r, r.grpc)
	o.Recorder = record.New(c.dynamic, o.Collectors, false, logr.Discard())
	c.run(o, testTiming)
	eventually(t, reason(clusterchanges.Off, false), "it is turned on")
	c.scale(3)
	eventually(t, func() bool { return len(s.changes()) == 1 }, "what changed")
	require.Equal(t, []string{"web spec.replicas 3"}, s.changes())
	require.Contains(t, s.cluster("shop").Capabilities, agentlink.CapabilityChanges)
}
