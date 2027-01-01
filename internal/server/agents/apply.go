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

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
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

func (h *Hub) change(ctx context.Context, cluster string, message func(id uint64) *agentv1.ConnectResponse) error {
	s, err := h.session(cluster, agentlink.CapabilityApply)
	if err != nil {
		return err
	}
	return s.command(ctx, message)
}
