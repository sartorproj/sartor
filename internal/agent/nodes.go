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
	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/nodes"
)

// nodesState is which snapshot of nodes and pods was sent. It outlives a
// connection, so that one isn't sent twice.
type nodesState struct {
	sent *nodes.Snapshot
	// end is the number of the message with its last part, until the connection is
	// over.
	end uint64
}

// confirm is called at the end of a connection with the number of the last message
// that the server has confirmed.
func (s *nodesState) confirm(number uint64) {
	if number < s.end {
		s.sent = nil
	}
	s.end = 0
}

// collectNodes reads nodes and pods for as long as there is a server that wants
// them.
func (s *session) collectNodes() error {
	if s.withNodes {
		s.options.Nodes.Run(s.ctx)
	}
	return nil
}

func (s *session) nodeCollectors() []*agentv1.Collector {
	if !s.withNodes {
		return nil
	}
	kinds := s.options.Nodes.Kinds()
	out := make([]*agentv1.Collector, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, &agentv1.Collector{
			Capability: agentlink.CapabilityNodes, Group: k.Group, Kind: k.Kind, Version: k.Version, State: k.State, Message: k.Message,
			Count: int64(k.Count),
		})
	}
	return out
}

// sendNodes sends the last snapshot of nodes and pods if it is a new one.
func (y *syncing) sendNodes() error {
	if !y.withNodes {
		return nil
	}
	snapshot := y.options.Nodes.Snapshot()
	if snapshot == nil || snapshot == y.nodes.sent {
		return nil
	}
	// An attempt that doesn't get to the end is repeated from the start.
	y.nodes = nodesState{}
	for _, part := range snapshot.Parts(batchSize) {
		if err := y.number(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_NodeSnapshot{NodeSnapshot: part}}); err != nil {
			return err
		}
	}
	y.nodes = nodesState{sent: snapshot, end: y.sent.Load()}
	return nil
}
