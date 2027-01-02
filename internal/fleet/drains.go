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
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/drains"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/service"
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

// Unblocking is a blocker that a pull request can end.
type Unblocking struct {
	Code   consolidation.Code
	Object consolidation.Object
	// Workloads are those with the pods. One of them has to be in Git.
	Workloads []consolidation.Object
	Message   string
	Fix       consolidation.Fix
}

// Unblockable finds a blocker in what was last known about the nodes of the cluster, or returns nil.
func (f *Fleet) Unblockable(ctx context.Context, cluster string, code consolidation.Code, object consolidation.Object) (*Unblocking, error) {
	list, err := f.Consolidations(ctx, access.Exactly([]string{cluster}))
	if err != nil {
		return nil, err
	}
	for _, c := range list {
		if c.Cluster != cluster || c.Result == nil {
			continue
		}
		for _, b := range c.Report.Blockers {
			if b.Code == code && b.Object == object && b.Fix != nil && b.Fix.Git != nil {
				workloads := c.Workloads[b.ID]
				if len(workloads) == 0 {
					workloads = b.Workloads
				}
				return &Unblocking{Code: code, Object: object, Workloads: workloads, Message: b.Message, Fix: *b.Fix}, nil
			}
		}
	}
	_, search, err := f.Drains.Settings(ctx, cluster)
	if err != nil {
		return nil, err
	}
	plans := search.Blocked
	ended, err := f.Drains.Last(ctx, cluster, DrainsShown)
	if err != nil {
		return nil, err
	}
	for _, d := range ended {
		if d.Result == drains.ResultBlocked && d.Plan != nil {
			plans = append(plans, d.Plan)
		}
	}
	for _, p := range plans {
		for _, b := range p.Blockers {
			if b.Code == code && b.Object == object && b.Workload != nil && b.Fix != nil && b.Fix.Git != nil {
				return &Unblocking{Code: code, Object: object, Workloads: []consolidation.Object{*b.Workload}, Message: b.Message, Fix: *b.Fix}, nil
			}
		}
	}
	return nil, nil
}

// DrainsShown is how many drains that ended are shown.
const DrainsShown = 10

// NotInGitError says why Sartor can't offer a pull request.
type NotInGitError struct{ Message string }

func (e *NotInGitError) Error() string { return e.Message }

// UnblockInGit opens a pull request that ends b, or returns the one that is open for that. It goes
// where the workload is in Git. file is another one in that repository, or "".
func (f *Fleet) UnblockInGit(ctx context.Context, cluster string, b *Unblocking, file string) (pr *provider.PullRequest, created bool, err error) {
	var not *NotInGitError
	for _, w := range b.Workloads {
		pr, created, err = f.unblockInGit(ctx, cluster, b, w, file)
		if !errors.As(err, &not) {
			return pr, created, err
		}
	}
	if err == nil {
		err = &NotInGitError{"It isn't known which workload this is about"}
	}
	return nil, false, err
}

func (f *Fleet) unblockInGit(
	ctx context.Context, cluster string, b *Unblocking, w consolidation.Object, file string,
) (pr *provider.PullRequest, created bool, err error) {
	home, key, err := f.FixTarget(ctx, history.Workload{Cluster: cluster, Namespace: w.Namespace, Group: w.Group, Kind: w.Kind, Name: w.Name}, nil)
	var unknown *engine.NoRaise
	if errors.As(err, &unknown) {
		return nil, false, &NotInGitError{fmt.Sprintf("Sartor doesn't know where %s is in Git: %s", w, unknown.Message)}
	}
	if err != nil {
		return nil, false, err
	}
	err = f.withAnalysis(ctx, home, key, writeOptions{write: true, toGit: true}, func(ctx context.Context, run *analysis, writing *service.Writing) error {
		t := writing.Tailoring
		if t.Spec.Paused {
			return &NotInGitError{fmt.Sprintf("%s is paused, so Sartor opens no pull requests for it", w)}
		}
		if strings.TrimSpace(t.Spec.WriteBack.Repository) == "" {
			return &NotInGitError{fmt.Sprintf("Sartor doesn't know where %s is in Git", w)}
		}
		place, err := engine.PlaceOfObject(t, writing.Atelier, cluster,
			writer.TargetName{Kind: b.Object.Kind, Namespace: b.Object.Namespace, Name: b.Object.Name}, string(b.Code))
		if err != nil {
			return &NotInGitError{"Sartor can't write to Git: " + err.Error()}
		}
		if file == "" && place.Type != autoscalingv1alpha1.WriteBackTypeRaw && place.Type != autoscalingv1alpha1.WriteBackTypeKustomize {
			return &NotInGitError{fmt.Sprintf("%s is made from values (%s), and it isn't known which of them this is. Change it there, or say which file has the manifest", w, place.Type)}
		}
		req := unblockRequest(place, b, cmp.Or(file, place.Path))
		var refused error
		err = run.git.Read(ctx, func() error {
			p, err := engine.NewGitProvider(ctx, f.Kubernetes, writing.Atelier, f.Namespace, f.watchedGit(func() string { return run.git.pause.check }))
			if err != nil {
				return err
			}
			pr, created, err = writeback.Unblock(ctx, p, req)
			if render := (*writeback.RenderError)(nil); errors.As(err, &render) || errors.Is(err, writeback.ErrDoneInGit) {
				refused = &NotInGitError{err.Error()}
				return nil
			}
			return err
		})
		if err != nil {
			return &GitError{err}
		}
		return refused
	})
	switch {
	case errors.Is(err, errNotSeen):
		err = &NotInGitError{fmt.Sprintf("The agent doesn't see %s any more", w)}
	case errors.Is(err, errNotAnalyzed):
		err = &NotInGitError{fmt.Sprintf("Sartor hasn't analyzed %s yet. Try again in a minute", w)}
	}
	return pr, created, err
}

// nextTo is true for a file in the directory of another one or below. Below the root is everything.
func nextTo(workload, file string) bool {
	dir := path.Dir(workload)
	return path.Dir(file) == dir || dir != "." && strings.HasPrefix(file, dir+"/")
}

func unblockRequest(place writeback.Request, b *Unblocking, file string) writeback.UnblockRequest {
	file = path.Clean(file)
	change := writer.Unblock{
		Group: b.Object.Group, Kind: b.Object.Kind, Namespace: b.Object.Namespace, Name: b.Object.Name,
		Annotation: b.Fix.Git.Annotation, Value: b.Fix.Git.Value, OneAtATime: b.Fix.Git.OneAtATime,
		Elsewhere: !nextTo(path.Clean(place.Path), file),
	}
	what := "Sets `maxUnavailable: 1` in place of what " + b.Object.String() + " has."
	switch {
	case change.OneAtATime:
	case change.Value == "":
		what = fmt.Sprintf("Removes the annotation `%s` from the pods of %s.", change.Annotation, b.Object)
	default:
		what = fmt.Sprintf("Sets the annotation `%s: %q` on the pods of %s.", change.Annotation, change.Value, b.Object)
	}
	body := fmt.Sprintf("%s\n\n**Why:** %s\n", what, b.Message)
	if b.Fix.Warning != "" {
		body += fmt.Sprintf("\n**What can go wrong:** %s Some of these settings are there on purpose.\n", b.Fix.Warning)
	}
	if place.Cluster != "" {
		body += "\nCluster: " + place.Cluster + "\n"
	}
	if !change.OneAtATime {
		body += "\nMerging this restarts the pods once, because their template changes.\n"
	}
	title := fmt.Sprintf("chore(sartor): let the pods of %s %s/%s move", b.Object.Kind, b.Object.Namespace, b.Object.Name)
	return writeback.UnblockRequest{
		Provider: place.Provider, Repository: place.Repository, BaseBranch: place.BaseBranch, Branch: place.Branch, Path: file,
		Labels: place.Labels, Change: change, Title: title, Body: body,
	}
}
