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

// Secure has to be called before something is done for a cluster that can't be
// repeated, such as opening a pull request. The agent then keeps a mark that an
// older copy of the database doesn't have. If this is
// such a copy, everything for the cluster has to be compared with Git afterwards.
func (h *Hub) Secure(ctx context.Context, cluster string) error {
	s, err := h.session(cluster, agentlink.CapabilityMark)
	if err != nil {
		return err
	}
	select {
	case s.marking <- struct{}{}:
		defer func() { <-s.marking }()
	case <-ctx.Done():
		return ctx.Err()
	}
	mark, err := h.options.Store.NewMark(ctx, s.stored, s.mark)
	if err != nil {
		return err
	}
	err = s.command(ctx, func(id uint64) *agentv1.ConnectResponse {
		return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_SetMark{SetMark: &agentv1.SetMark{Id: id, Mark: mark}}}
	})
	if err == nil {
		s.mark = mark
	}
	return err
}
