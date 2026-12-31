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
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/integration"
)

// PodLogs lets the agent of a cluster read the last lines of a container. The agent
// decides whether it does, and has cleaned what it sends. Work in the background leaves
// room for other queries.
func (h *Hub) PodLogs(ctx context.Context, cluster string, background bool, q *agentv1.PodLogsQuery) (*agentv1.PodLogs, error) {
	answer, err := h.ask(ctx, cluster, agentlink.CapabilityPodLogs, background, &agentv1.Query{Query: &agentv1.Query_PodLogs{PodLogs: q}})
	if err != nil {
		return nil, err
	}
	var logs agentv1.PodLogs
	if err := proto.Unmarshal(answer.data.Bytes(), &logs); err != nil {
		return nil, errors.New("the answer of the agent isn't a log")
	}
	size := 0
	for _, l := range logs.GetLines() {
		if size += len(l.GetText()); len(l.GetText()) > integration.MaxLogLine {
			return nil, fmt.Errorf("a line in the answer of the agent is longer than %d bytes", integration.MaxLogLine)
		}
	}
	if len(logs.GetLines()) > int(q.GetMaxLines()) || size > int(q.GetMaxBytes()) {
		return nil, errors.New("the answer of the agent is longer than what it was asked for")
	}
	return &logs, nil
}
