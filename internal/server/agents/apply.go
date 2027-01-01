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
	"encoding/json"
	"errors"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/consolidation"
)

// RefusedError is what an agent said that doesn't do what it was asked for.
type RefusedError struct{ Message string }

func (e *RefusedError) Error() string { return e.Message }

// ApplyChange asks the agent of a cluster to apply an approved change. It returns a
// *RefusedError when the agent doesn't want it. After any other error, nobody knows whether the
// agent has it, and it can be asked again with the same message.
func (h *Hub) ApplyChange(ctx context.Context, cluster string, m *agentv1.ApplyChange) error {
	return h.change(ctx, cluster, func(id uint64) *agentv1.ConnectResponse {
		m.Id = id
		return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_ApplyChange{ApplyChange: m}}
	})
}

// UndoChange asks the agent of a cluster to take a change back, like ApplyChange.
func (h *Hub) UndoChange(ctx context.Context, cluster string, m *agentv1.UndoChange) error {
	return h.change(ctx, cluster, func(id uint64) *agentv1.ConnectResponse {
		m.Id = id
		return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_UndoChange{UndoChange: m}}
	})
}

// SetBrake holds up all changes in a cluster or a namespace of it, or lets them go on, like
// ApplyChange.
func (h *Hub) SetBrake(ctx context.Context, cluster string, m *agentv1.SetBrake) error {
	return h.change(ctx, cluster, func(id uint64) *agentv1.ConnectResponse {
		m.Id = id
		return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_SetBrake{SetBrake: m}}
	})
}

// DrainPlan asks the agent of a cluster what draining a node would do.
func (h *Hub) DrainPlan(ctx context.Context, cluster string, q *agentv1.DrainPlanQuery) (*consolidation.DrainAnswer, error) {
	answer, err := h.ask(ctx, cluster, agentlink.CapabilityDrain, true, &agentv1.Query{Query: &agentv1.Query_DrainPlan{DrainPlan: q}})
	if err != nil {
		return nil, err
	}
	var a consolidation.DrainAnswer
	if err := json.Unmarshal(answer.data.Bytes(), &a); err != nil {
		return nil, errors.New("the answer of the agent isn't a plan")
	}
	return &a, nil
}

// StartDrain asks the agent of a cluster to empty a node, like ApplyChange.
func (h *Hub) StartDrain(ctx context.Context, cluster string, m *agentv1.StartDrain) error {
	return h.command(ctx, cluster, agentlink.CapabilityDrain, func(id uint64) *agentv1.ConnectResponse {
		m.Id = id
		return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_StartDrain{StartDrain: m}}
	})
}

// StopDrain asks the agent of a cluster to end a drain, like ApplyChange.
func (h *Hub) StopDrain(ctx context.Context, cluster string, m *agentv1.StopDrain) error {
	return h.command(ctx, cluster, agentlink.CapabilityDrain, func(id uint64) *agentv1.ConnectResponse {
		m.Id = id
		return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_StopDrain{StopDrain: m}}
	})
}

func (h *Hub) change(ctx context.Context, cluster string, message func(id uint64) *agentv1.ConnectResponse) error {
	return h.command(ctx, cluster, agentlink.CapabilityApply, message)
}

func (h *Hub) command(ctx context.Context, cluster, capability string, message func(id uint64) *agentv1.ConnectResponse) error {
	s, err := h.session(cluster, capability)
	if err != nil {
		return err
	}
	return s.command(ctx, message)
}
