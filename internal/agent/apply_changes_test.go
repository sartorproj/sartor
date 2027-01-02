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
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/apply"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agentlink"
)

// changes notes what is asked of it. Apply takes until open is closed.
type changes struct {
	open  chan struct{}
	calls chan string
	ended chan error
}

func newChanges() *changes {
	return &changes{open: make(chan struct{}), calls: make(chan string, 200), ended: make(chan error, 200)}
}

func (c *changes) Apply(ctx context.Context, m *agentv1.ApplyChange) error {
	c.calls <- "apply " + m.GetChange()
	select {
	case <-c.open:
	case <-ctx.Done():
	}
	c.ended <- ctx.Err()
	return ctx.Err()
}

func (c *changes) Undo(_ context.Context, m *agentv1.UndoChange) error {
	c.calls <- "undo " + m.GetChange()
	return apply.Refuse("no such change")
}

func (c *changes) Brake(context.Context, *agentv1.SetBrake) error {
	c.calls <- "brake"
	return nil
}

func applyChange(id uint64, change string) *agentv1.ConnectResponse {
	return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_ApplyChange{ApplyChange: &agentv1.ApplyChange{Id: id, Change: change}}}
}

func undoChange(id uint64) *agentv1.ConnectResponse {
	return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_UndoChange{UndoChange: &agentv1.UndoChange{Id: id, Change: "c"}}}
}

func setBrake(id uint64) *agentv1.ConnectResponse {
	return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_SetBrake{SetBrake: &agentv1.SetBrake{Id: id}}}
}

// answers sends messages and returns the first count answers to them. Those that say that
// nothing was done begin with "refused".
func answers(s serverStream, count int, messages ...*agentv1.ConnectResponse) (map[uint64]string, error) {
	for _, m := range messages {
		if err := s.Send(m); err != nil {
			return nil, err
		}
	}
	out := map[uint64]string{}
	for len(out) < count {
		m, err := s.Recv()
		if err != nil {
			return out, err
		}
		if r := m.GetCommandResult(); r != nil {
			out[r.GetId()] = r.GetError()
			if r.GetRefused() {
				out[r.GetId()] = "refused: " + r.GetError()
			}
		}
	}
	return out, nil
}

// An agent that may not change pods says so, and doesn't offer it.
func TestSession_NoChanges(t *testing.T) {
	authority, _ := newAuthority(t)
	got := make(chan map[uint64]string, 1)
	server := &script{connect: func(s serverStream) error {
		out, err := answers(s, 3, welcome(nil, time.Hour), applyChange(1, "c"), undoChange(2), setBrake(3))
		got <- out
		return err
	}}
	a := server.agent(t, authority, newCluster(t, "uid-1"))
	require.ErrorContains(t, a.attempt(t.Context()), "closed the connection")
	refused := "refused: " + errNoChanges.Error()
	assert.Equal(t, map[uint64]string{1: refused, 2: refused, 3: refused}, <-got)
	assert.Nil(t, server.hello.Load().GetApplyLimits())
	assert.NotContains(t, a.describe(t.Context()).GetCapabilities(), agentlink.CapabilityApply)
	assert.NotContains(t, a.describe(t.Context()).GetCapabilities(), collect.CapabilityApplied)
	a.options.Changes, a.options.ApplyLimits = newChanges(), &agentv1.ApplyLimits{CpuFloor: "10m"}
	assert.Contains(t, a.describe(t.Context()).GetCapabilities(), agentlink.CapabilityApply)
	assert.Contains(t, a.describe(t.Context()).GetCapabilities(), collect.CapabilityApplied)
	require.ErrorContains(t, a.attempt(t.Context()), "closed the connection")
	<-got
	assert.Equal(t, "10m", server.hello.Load().GetApplyLimits().GetCpuFloor())
}

// A stop is done at once while changes wait, and too many of these are refused.
func TestSession_Changes(t *testing.T) {
	authority, _ := newAuthority(t)
	c := newChanges()
	type result struct {
		first, rest map[uint64]string
	}
	got := make(chan result, 1)
	a := scripted(t, authority, newCluster(t, "uid-1"), func(s serverStream) error {
		if err := errors.Join(s.Send(welcome(nil, time.Hour)), s.Send(applyChange(1, "slow"))); err != nil {
			return err
		}
		if call := <-c.calls; call != "apply slow" {
			return errors.New(call)
		}
		var many []*agentv1.ConnectResponse
		for i := range maxChanges {
			many = append(many, undoChange(uint64(100+i)))
		}
		var r result
		var err error
		if r.first, err = answers(s, 2, append(many, undoChange(2), setBrake(3))...); err != nil {
			return err
		}
		if call := <-c.calls; call != "brake" {
			return errors.New(call)
		}
		close(c.open)
		r.rest, err = answers(s, 1+maxChanges)
		got <- r
		return err
	})
	a.options.Changes = c
	require.ErrorContains(t, a.attempt(t.Context()), "closed the connection")
	r := <-got
	assert.Equal(t, map[uint64]string{2: errBusy.Error(), 3: ""}, r.first)
	assert.Len(t, r.rest, 1+maxChanges)
	assert.Empty(t, r.rest[1])
	assert.Equal(t, "refused: no such change", r.rest[100])
}

// What has begun ends although the connection is lost, and what waited is forgotten: the
// server asks again.
func TestSession_LostWhileChanging(t *testing.T) {
	authority, _ := newAuthority(t)
	c := newChanges()
	a := scripted(t, authority, newCluster(t, "uid-1"), func(s serverStream) error {
		err := errors.Join(s.Send(welcome(nil, time.Hour)), s.Send(applyChange(1, "begun")), s.Send(applyChange(2, "waits")))
		<-c.calls
		time.AfterFunc(100*time.Millisecond, func() { close(c.open) })
		return err
	})
	a.options.Changes = c
	require.ErrorContains(t, a.attempt(t.Context()), "closed the connection")
	require.NoError(t, <-c.ended)
	var rest []string
	for len(c.calls) > 0 {
		rest = append(rest, <-c.calls)
	}
	// The queue is read once more when both are ready.
	assert.True(t, len(rest) == 0 || slices.Equal(rest, []string{"apply waits"}), rest)
}
