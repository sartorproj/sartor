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

package fleet

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/drains"
	"github.com/sartorproj/sartor/internal/server/agents"
)

// drainEvery is how often it is checked what has to be done with the nodes of a cluster.
const drainEvery = 2 * time.Second

// drainNodes looks after the clusters whose agents are connected here and can empty nodes.
func (f *Fleet) drainNodes(ctx context.Context, l *lanes) error {
	names := f.Agents.Connected(agentlink.CapabilityDrain)
	if len(names) == 0 {
		return nil
	}
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return err
	}
	for _, p := range places {
		if slices.Contains(names, p.Name) {
			l.begin(ctx, "empty a node", p.Name, func(ctx context.Context) error { return f.drainIn(ctx, p) })
		}
	}
	return nil
}

func (f *Fleet) drainIn(ctx context.Context, p clusters.Place) error {
	ask, err := f.Drains.Next(ctx, p.Name, f.WriteToGit)
	if err != nil || ask == nil {
		return err
	}
	switch {
	case ask.Search:
		err = f.searchDrain(ctx, p, ask)
	case ask.Check != nil:
		var a *consolidation.DrainAnswer
		if a, err = f.askForPlan(ctx, p.Name, ask.Settings, &agentv1.DrainPlanQuery{Nodes: []string{ask.Check.Node}, Only: true}); err == nil {
			return f.Drains.Checked(ctx, ask.Check, onlyPlan(a))
		}
	case ask.Start != nil:
		err = f.startDrain(ctx, p, ask)
	case ask.Stop != nil:
		err = f.stopDrain(ctx, p, ask.Stop)
	}
	if err == nil || ctx.Err() != nil || errors.Is(err, agents.ErrNotConnected) {
		return err
	}
	why := err.Error()
	if errors.Is(err, context.DeadlineExceeded) {
		why = "the agent hasn't answered"
	}
	return errors.Join(err, f.Drains.Failed(ctx, p.Name, cmp.Or(ask.Check, ask.Start, ask.Stop), why))
}

// askForPlan asks the agent to plan, and changes nothing.
func (f *Fleet) askForPlan(ctx context.Context, cluster string, s drains.Settings, q *agentv1.DrainPlanQuery) (*consolidation.DrainAnswer, error) {
	q.RemovalTimeout = durationpb.New(s.RemovalTimeout)
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	return f.Agents.DrainPlan(ctx, cluster, q)
}

// onlyPlan returns the plan for the only node that was asked for, also when something keeps it.
func onlyPlan(a *consolidation.DrainAnswer) *consolidation.DrainPlan {
	if a.Plan == nil && len(a.Blocked) > 0 {
		return a.Blocked[0]
	}
	return a.Plan
}

func (f *Fleet) searchDrain(ctx context.Context, p clusters.Place, ask *drains.Ask) error {
	prices, order, err := f.nodePricesIn(ctx, p.Name)
	if err != nil {
		return err
	}
	q := &agentv1.DrainPlanQuery{Nodes: order, Skip: ask.Skip}
	if ask.Wanted != nil {
		q = &agentv1.DrainPlanQuery{Nodes: []string{ask.Wanted.Node}, Only: true}
	}
	a, err := f.askForPlan(ctx, p.Name, ask.Settings, q)
	if err != nil {
		return err
	}
	if ask.Wanted != nil {
		return f.Drains.Answered(ctx, p.Name, *ask.Wanted, onlyPlan(a), prices[ask.Wanted.Node])
	}
	return f.Drains.Found(ctx, p.Name, ask.Settings, a, prices)
}

// nodePricesIn returns what the nodes cost by the last report, and the names with the most
// expensive ones first.
func (f *Fleet) nodePricesIn(ctx context.Context, cluster string) (prices map[string]*consolidation.NodePrice, order []string, err error) {
	reports, err := f.consolidationReports(ctx)
	if err != nil {
		return nil, nil, err
	}
	prices = map[string]*consolidation.NodePrice{}
	r := reports[cluster].result
	if r == nil {
		return prices, nil, nil
	}
	for _, n := range r.Report.Nodes {
		if n.Price != nil {
			prices[n.Name] = n.Price
			order = append(order, n.Name)
		}
	}
	slices.SortStableFunc(order, func(a, b string) int { return -cmp.Compare(prices[a].PerMonth, prices[b].PerMonth) })
	return prices, order, nil
}

func (f *Fleet) startDrain(ctx context.Context, p clusters.Place, ask *drains.Ask) error {
	d, s := ask.Start, ask.Settings
	approved := d.Approval.Content.Drain
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	refused, err := answerOf(f.Agents.StartDrain(ctx, p.Name, &agentv1.StartDrain{
		ClusterUid: p.UID, Drain: d.ID, Node: d.Node, NodeUid: d.Plan.NodeUID, Digest: d.Plan.Digest(),
		SentAt: timestamppb.New(f.Now()), StartBefore: timestamppb.New(*d.StartBefore), MaxPerDay: int32(s.MaxPerDay), //nolint:gosec // At most 20.
		SettledAt: timestamppb.New(s.SettledAt), ReadyTimeout: durationpb.New(approved.ReadyTimeout), RemovalTimeout: durationpb.New(approved.RemovalTimeout),
	}))
	if err != nil {
		return err // Nobody knows whether the agent has it, so it is asked again.
	}
	return f.Drains.Started(context.WithoutCancel(ctx), d, refused)
}

func (f *Fleet) stopDrain(ctx context.Context, p clusters.Place, d *drains.Drain) error {
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	refused, err := answerOf(f.Agents.StopDrain(ctx, p.Name, &agentv1.StopDrain{ClusterUid: p.UID, Drain: d.ID, Message: d.StopMessage}))
	if err != nil {
		return err
	}
	return f.Drains.Stopped(context.WithoutCancel(ctx), d, refused)
}
