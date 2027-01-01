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
)

func (s *session) changeCollectors() []*agentv1.Collector {
	if !s.withChanges || s.options.Recorder == nil {
		return nil
	}
	var out []*agentv1.Collector
	for _, c := range s.options.Recorder.Collectors() {
		status := c.Status()
		if !status.Settled {
			continue
		}
		out = append(out, &agentv1.Collector{
			Capability: agentlink.CapabilityChanges, Group: c.Group, Kind: c.Kind, Version: status.Version, State: status.State, Message: status.Message,
		})
	}
	return out
}

// backfill looks for the rollouts that the server doesn't have.
func (s *session) backfill(settings *agentv1.RecorderSettings) {
	if s.options.Recorder == nil {
		return
	}
	if settings.GetKnownUntil() == nil {
		s.options.Recorder.Backfill(nil)
		return
	}
	known := settings.GetKnownUntil().AsTime()
	s.options.Recorder.Backfill(&known)
}

// sendChanges sends what was recorded, or that nothing is.
func (y *syncing) sendChanges() error {
	send := func(batch *agentv1.ChangeBatch) error {
		return y.number(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_ChangeBatch{ChangeBatch: batch}})
	}
	switch {
	case !y.withChanges:
		return nil
	case y.options.Recorder == nil:
		if y.saidOff {
			return nil
		}
		y.saidOff = true
		return send(&agentv1.ChangeBatch{})
	}
	for {
		// Only this goroutine sends messages with a number.
		batch, more := y.options.Recorder.Next(batchSize, y.sent.Load()+1)
		if batch == nil {
			return nil
		}
		if err := send(batch); err != nil || !more {
			return err
		}
	}
}
