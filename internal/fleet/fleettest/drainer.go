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

package fleettest

import (
	"context"
	"slices"
	"sync"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/server/agents"
)

// Drainer is the part of an agent that empties nodes. It only keeps what it is asked for.
type Drainer struct {
	mu      sync.Mutex
	plans   map[string]*consolidation.DrainPlan
	err     error
	queries []*agentv1.DrainPlanQuery
	started []*agentv1.StartDrain
	stopped []*agentv1.StopDrain
}

// Drain lets the agent of a cluster empty nodes.
func (a *Agents) Drain(cluster string) *Drainer {
	a.mu.Lock()
	defer a.mu.Unlock()
	d := &Drainer{plans: map[string]*consolidation.DrainPlan{}}
	a.drainers[cluster] = d
	return d
}

// Plan makes p what the agent answers for its node.
func (d *Drainer) Plan(p consolidation.DrainPlan) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.plans[p.Node] = &p
}

// Remove lets a node go.
func (d *Drainer) Remove(node string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.plans, node)
}

// Fail is what the agent answers to everything, or nil. An *agents.RefusedError is a no.
func (d *Drainer) Fail(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
}

// Queries, Started and Stopped are what it was asked for since the last call.
func (d *Drainer) Queries() []*agentv1.DrainPlanQuery { return taken(d, &d.queries) }

// Started has the drains that it should start.
func (d *Drainer) Started() []*agentv1.StartDrain { return taken(d, &d.started) }

// Stopped has the drains that it should end.
func (d *Drainer) Stopped() []*agentv1.StopDrain { return taken(d, &d.stopped) }

func taken[T any](d *Drainer, list *[]T) []T {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := *list
	*list = nil
	return out
}

func (a *Agents) drainer(cluster string) (*Drainer, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.metrics[cluster]; !ok {
		return nil, agents.ErrNotConnected
	}
	if a.drainers[cluster] == nil {
		return nil, agents.ErrNoCapability
	}
	return a.drainers[cluster], nil
}

// DrainPlan implements fleet.Agents.
func (a *Agents) DrainPlan(_ context.Context, cluster string, q *agentv1.DrainPlanQuery) (*consolidation.DrainAnswer, error) {
	d, err := a.drainer(cluster)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queries = append(d.queries, q)
	if d.err != nil {
		return nil, d.err
	}
	names := slices.Clone(q.GetNodes())
	if !q.GetOnly() {
		for name := range d.plans {
			names = append(names, name)
		}
		slices.Sort(names[len(q.GetNodes()):])
	}
	out := &consolidation.DrainAnswer{Blocked: []*consolidation.DrainPlan{}}
	for _, name := range names {
		p := d.plans[name]
		if p == nil || slices.Contains(q.GetSkip(), name) {
			continue
		}
		out.Nodes++
		if len(p.Blockers) == 0 {
			out.Plan = p
			break
		}
		out.Blocked = append(out.Blocked, p)
	}
	return out, nil
}

// StartDrain implements fleet.Agents.
func (a *Agents) StartDrain(_ context.Context, cluster string, m *agentv1.StartDrain) error {
	d, err := a.drainer(cluster)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.started = append(d.started, m)
	return d.err
}

// StopDrain implements fleet.Agents.
func (a *Agents) StopDrain(_ context.Context, cluster string, m *agentv1.StopDrain) error {
	d, err := a.drainer(cluster)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = append(d.stopped, m)
	return d.err
}
