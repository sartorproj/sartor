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
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/apply"
	"github.com/sartorproj/sartor/internal/agentlink"
)

// drains notes what is asked of it.
type drains struct {
	calls   chan string
	heard   chan struct{}
	changed chan struct{}
}

func (d *drains) Run(_ context.Context, q *agentv1.Query, send func(*agentv1.QueryResult) error) {
	_ = send(&agentv1.QueryResult{Id: q.GetId(), Data: []byte("{}"), Last: true})
}

func (d *drains) Begin(_ context.Context, m *agentv1.StartDrain) error {
	d.calls <- "begin " + m.GetDrain()
	return nil
}

func (d *drains) Stop(_ context.Context, m *agentv1.StopDrain) error {
	d.calls <- "stop " + m.GetDrain()
	return apply.Refuse("no such drain")
}

func (d *drains) Heard() {
	select {
	case d.heard <- struct{}{}:
	default:
	}
}

func (d *drains) Report() *agentv1.DrainReport {
	return &agentv1.DrainReport{Drains: []*agentv1.Drain{{Drain: "d"}}}
}

func (d *drains) Changed() <-chan struct{} { return d.changed }

func drainMessages() []*agentv1.ConnectResponse {
	return []*agentv1.ConnectResponse{
		{Message: &agentv1.ConnectResponse_StartDrain{StartDrain: &agentv1.StartDrain{Id: 1, Drain: "d"}}},
		{Message: &agentv1.ConnectResponse_StopDrain{StopDrain: &agentv1.StopDrain{Id: 2, Drain: "d"}}},
		{Message: &agentv1.ConnectResponse_Query{Query: &agentv1.Query{Id: 3, Query: &agentv1.Query_DrainPlan{DrainPlan: &agentv1.DrainPlanQuery{}}}}},
	}
}

// An agent without --drain-nodes does nothing, whatever the server says, and doesn't offer it.
func TestSession_NoDrains(t *testing.T) {
	authority, _ := newAuthority(t)
	got, results := map[uint64]string{}, make(chan *agentv1.QueryResult, 1)
	a := scripted(t, authority, newCluster(t, "uid-1"), func(s serverStream) error {
		if err := s.Send(welcome(nil, time.Hour)); err != nil {
			return err
		}
		for _, m := range drainMessages() {
			if err := s.Send(m); err != nil {
				return err
			}
		}
		for len(got) < 2 || len(results) < 1 {
			m, err := s.Recv()
			if err != nil {
				return err
			}
			if m.GetDrainReport() != nil {
				return errors.New("it sent a report")
			}
			if r := m.GetCommandResult(); r != nil {
				assert.True(t, r.GetRefused())
				got[r.GetId()] = r.GetError()
			}
			if r := m.GetQueryResult(); r != nil {
				results <- r
			}
		}
		return nil
	})
	require.ErrorContains(t, a.attempt(t.Context()), "closed the connection")
	assert.Equal(t, map[uint64]string{1: errNoDrains.Error(), 2: errNoDrains.Error()}, got)
	assert.Equal(t, agentv1.QueryError_QUERY_ERROR_DISABLED, (<-results).GetError())
	assert.NotContains(t, a.describe(t.Context()).GetCapabilities(), agentlink.CapabilityDrain)
}

func TestSession_Drains(t *testing.T) {
	authority, _ := newAuthority(t)
	d := &drains{calls: make(chan string, 2), heard: make(chan struct{}, 1), changed: make(chan struct{}, 1)}
	got, reports := map[uint64]string{}, 0
	a := scripted(t, authority, newCluster(t, "uid-1"), func(s serverStream) error {
		if err := s.Send(welcome(nil, time.Hour)); err != nil {
			return err
		}
		for _, m := range drainMessages() {
			if err := s.Send(m); err != nil {
				return err
			}
		}
		for len(got) < 3 || reports < 2 {
			m, err := s.Recv()
			if err != nil {
				return err
			}
			if r := m.GetDrainReport(); r != nil {
				if reports++; reports == 1 {
					d.changed <- struct{}{}
				}
			}
			if r := m.GetCommandResult(); r != nil {
				got[r.GetId()] = r.GetError()
			}
			if r := m.GetQueryResult(); r != nil {
				got[r.GetId()] = string(r.GetData())
			}
		}
		return nil
	})
	a.options.Drains = d
	require.ErrorContains(t, a.attempt(t.Context()), "closed the connection")
	assert.Equal(t, map[uint64]string{1: "", 2: "no such drain", 3: "{}"}, got)
	assert.ElementsMatch(t, []string{"begin d", "stop d"}, []string{<-d.calls, <-d.calls})
	<-d.heard
	assert.Contains(t, a.describe(t.Context()).GetCapabilities(), agentlink.CapabilityDrain)
}

// A server that missed something, or that waits for a drain the agent has forgotten, hears it later.
func TestDrains_ReportedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		s := &session{Agent: &Agent{options: Options{Drains: &drains{}}}, ctx: ctx, cancel: cancel, out: make(chan *agentv1.ConnectRequest, 10)}
		go func() { _ = s.reportDrains() }()
		time.Sleep(2*drainReportEvery + time.Second)
		assert.Len(t, s.out, 3)
		cancel(nil)
		synctest.Wait()
	})
}
