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
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/incluster"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/snapshot"
)

const (
	// askTimeout is how long an agent can take to answer.
	askTimeout = 20 * time.Second
	// lostAfter is how long an agent can take to report a change that it has. A message about
	// one that is older is refused.
	lostAfter = 10 * time.Minute
	// brakeAgain is how long it can take until an agent reports a pause or stop.
	brakeAgain = 30 * time.Second
	// brakesAtOnce is how many namespaces of a cluster are paused or stopped at the same time.
	brakesAtOnce = 4
)

// unconfirmedError means that nobody knows whether the agent has a change.
type unconfirmedError struct{ cause error }

func (e *unconfirmedError) Error() string {
	return "it isn't known yet whether the agent of the cluster has the change: " + e.cause.Error()
}

func (e *unconfirmedError) Unwrap() error { return e.cause }

// beginWithAgent is the rest of Begin for a change that the agent of the cluster applies.
func (g *gitLog) beginWithAgent(ctx context.Context, t *autoscalingv1alpha1.Tailoring, req writeback.Request, approved *approval.Request) error {
	if approved == nil {
		return errors.New("an agent only applies what somebody has approved")
	}
	reason, wait, err := g.obstacle(ctx, t, approved.ChangeID)
	if err != nil {
		return err
	}
	if wait != nil {
		g.wait = wait
		return refuse(reason, nothing(true)+" yet: "+wait.Message, 0)
	}
	if g.secure != "" {
		if err := g.fleet.Agents.Secure(ctx, g.secure); err != nil {
			return fmt.Errorf("the agent of the cluster %s has to keep a mark before a change: %w", g.secure, err)
		}
	}
	return g.use(ctx, t, req, approved)
}

// obstacle returns what keeps the agent from beginning with a change now, or nil.
func (g *gitLog) obstacle(ctx context.Context, t *autoscalingv1alpha1.Tailoring, change string) (reason string, wait *history.Wait, err error) {
	id := t.TargetIdentity()
	brakes, err := incluster.Brakes(ctx, g.fleet.DB, g.target)
	if err != nil {
		return "", nil, err
	}
	applied, err := appliedIn(ctx, g.run.objects(), id.Namespace)
	if err != nil {
		return "", nil, err
	}
	if applied == nil {
		applied = &autoscalingv1alpha1.AppliedResources{}
	}
	brake := incluster.For(brakes, id.Namespace)
	switch {
	case applied.Stopped || brake != nil && brake.Level == incluster.Stop:
		return "ChangesStopped", &history.Wait{Code: history.WaitStopped, Message: "all changes in the namespace are stopped" + why(brake)}, nil
	case applied.Paused || brake != nil:
		return "ChangesPaused", &history.Wait{Code: history.WaitPaused, Message: "all changes in the namespace are paused" + why(brake)}, nil
	}
	if busy(applied, t, change) {
		return reasonEarlier, &history.Wait{Code: history.WaitEarlier, Message: "the agent isn't done with the change before"}, nil
	}
	return "", nil, nil
}

const reasonEarlier = "EarlierChange"

// busy tells whether the agent isn't done with another change of the workload. applied can be nil.
func busy(applied *autoscalingv1alpha1.AppliedResources, t *autoscalingv1alpha1.Tailoring, change string) bool {
	if applied != nil {
		id := t.TargetIdentity()
		entry, there := applied.Workloads[AppliedKey(id.Kind, id.Name)]
		if there && entry.Change != change && !replaceable(entry.Phase) {
			return true
		}
	}
	former := engine.FollowedChange(&t.Status)
	return former != nil && former.ID != change && former.Applied.Phase == ""
}

func why(b *incluster.Brake) string {
	if b == nil || b.Reason == "" {
		return ""
	}
	return ": " + b.Reason
}

// replaceable tells whether an agent takes another change for the same workload.
func replaceable(p autoscalingv1alpha1.AppliedPhase) bool {
	switch p {
	case autoscalingv1alpha1.AppliedChecking, autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedUndoing:
		return false
	}
	return true
}

// sendToAgent sends what was approved, and not what req has.
func (g *gitLog) sendToAgent(ctx context.Context, _ *writeback.Request, change string) (*writeback.Result, error) {
	r := g.using
	if r == nil || r.ChangeID != change || r.Content.Object == nil || r.State != approval.Used {
		return nil, errors.New("an agent only applies what somebody has approved")
	}
	w := r.Content.Workload
	if g.run.place.Name != w.Cluster {
		return nil, fmt.Errorf("the change is for the cluster %s", w.Cluster)
	}
	m := &agentv1.ApplyChange{
		ClusterUid: g.run.place.UID, Change: change, Revision: r.DecidedAt.UnixMicro(),
		Workload: &agentv1.WorkloadRef{Kind: w.Kind, Namespace: w.Namespace, Name: w.Name, Uid: r.Content.Object.UID},
		SentAt:   timestamppb.New(g.fleet.Now()), StartBefore: timestamppb.New(r.ExpiresAt), Automatic: r.Automatic(),
	}
	for _, u := range r.Content.Updates {
		m.Containers = append(m.Containers, &agentv1.ContainerChange{
			Name: u.ContainerName, Template: messageOf(r.Content.Object.Template[u.ContainerName]),
			From: messageOf(r.Content.Live[u.ContainerName]), To: messageOf(engine.ValuesOf(u)),
		})
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	err := g.fleet.Agents.ApplyChange(ctx, w.Cluster, m)
	var refused *agents.RefusedError
	switch {
	case errors.As(err, &refused):
		return &writeback.Result{Outcome: writeback.OutcomeRefused, Message: refused.Message, Automatic: r.Automatic()}, nil
	case err != nil:
		return nil, &unconfirmedError{err}
	}
	return &writeback.Result{Outcome: writeback.OutcomeSent, Automatic: r.Automatic()}, nil
}

func messageOf(r autoscalingv1alpha1.ResourceRequirements) *agentv1.ResourceValues {
	text := func(q *resource.Quantity) string {
		if q == nil {
			return ""
		}
		return q.String()
	}
	m := &agentv1.ResourceValues{}
	if v := r.Requests; v != nil {
		m.CpuRequest, m.MemoryRequest = text(v.CPU), text(v.Memory)
	}
	if v := r.Limits; v != nil {
		m.CpuLimit, m.MemoryLimit = text(v.CPU), text(v.Memory)
	}
	return m
}

// report is what the agent of a cluster has applied in a namespace.
type report struct {
	*autoscalingv1alpha1.AppliedResources
	// certain is true when the agent doesn't have what isn't in there.
	certain bool
}

// of returns the entry of the change of a workload, or nil.
func (r report) of(kind, name, change string) *autoscalingv1alpha1.AppliedWorkload {
	if entry := r.last(kind, name); entry != nil && entry.Change == change {
		return entry
	}
	return nil
}

// last returns the entry of the last change of a workload, or nil.
func (r report) last(kind, name string) *autoscalingv1alpha1.AppliedWorkload {
	if r.AppliedResources == nil {
		return nil
	}
	if entry, ok := r.Workloads[AppliedKey(kind, name)]; ok {
		return &entry
	}
	return nil
}

func (f *Fleet) reportOf(ctx context.Context, cluster, namespace string) (r report, err error) {
	place, err := f.placeOf(ctx, cluster)
	if err != nil || place == nil {
		return r, err
	}
	objects, err := snapshot.Open(ctx, f.DB, place.ID)
	if errors.Is(err, snapshot.ErrNoSnapshot) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	a := &autoscalingv1alpha1.AppliedResources{}
	err = objects.Get(ctx, client.ObjectKey{Namespace: namespace, Name: autoscalingv1alpha1.AppliedResourcesName}, a)
	current := place.Complete && place.Connected
	switch {
	case err == nil:
		return report{a, current}, nil
	case apierrors.IsNotFound(err):
		return report{nil, current}, nil
	case meta.IsNoMatchError(err) || apierrors.IsForbidden(err):
		return r, nil
	}
	return r, err
}

// findSent finds out whether the agent has the proposal p, whose answer nobody saw.
func (g *gitLog) findSent(ctx context.Context, t *autoscalingv1alpha1.Tailoring, p *history.Proposal) error {
	w := p.Record.Target
	if w == nil {
		return g.withdraw(ctx, "Nobody knows which workload the change was for")
	}
	r, err := g.fleet.reportOf(ctx, cmp.Or(w.Cluster, g.home), w.Namespace)
	if err != nil {
		return err
	}
	entry := r.of(w.Kind, w.Name, p.ID)
	requests, err := approval.Of(ctx, g.fleet.DB, []string{p.ID})
	if err != nil {
		return err
	}
	if entry == nil {
		undos, err := incluster.Undos(ctx, g.fleet.DB, []string{p.ID})
		if err != nil {
			return err
		}
		now := g.fleet.Now()
		over := func(at time.Time) bool { return r.certain && now.After(at.Add(lostAfter)) }
		if u, a := undos[p.ID], requests[p.ID]; a == nil || over(a.ExpiresAt) || u != nil && over(u.At) {
			return g.withdraw(ctx, "The agent of the cluster never got the change")
		}
		g.unknown, g.askAgain = &unconfirmedError{errors.New("it didn't answer")}, now.Add(applyAgain)
		return nil
	}
	if p.RequestedBy != nil {
		ctx = actor.Into(ctx, *p.RequestedBy)
	}
	p.Record.ID = p.ID
	if a := requests[p.ID]; a != nil && p.Record.Applied != nil {
		p.Record.Applied.Automatic = a.Automatic()
	}
	engine.InsertApplied(&t.Status, p.Record)
	engine.RecordApplied(&t.Status, entry, false)
	t.Status.LastPRUpdateTime = &metav1.Time{Time: g.fleet.Now()}
	g.found = true
	err = g.results.saveOnce(ctx, t, false)
	g.found = false
	if err == nil {
		g.fleet.Log.Info("The agent has a change whose answer wasn't seen", "cluster", g.home, "namespace", t.Namespace, "name", t.Name, "change", p.ID)
	}
	return err
}

func (g *gitLog) withdraw(ctx context.Context, reason string) error {
	return g.results.inTx(ctx, func(tx pgx.Tx) error { return history.Withdraw(ctx, tx, g.job, reason) })
}

// followed is what Store keeps to know which changes of agents have to be followed.
func followed(t *autoscalingv1alpha1.Tailoring) string {
	if c := engine.FollowedChange(&t.Status); c != nil {
		return c.ID
	}
	return ""
}

// undoRegressed lets the agent undo changes of t after which the workload got worse. That needs no
// other approval, because running pods only get back what they had more of.
func (f *Fleet) undoRegressed(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, cluster string) error {
	for _, c := range engine.FollowedChanges(&t.Status) {
		checked := c.Verification
		switch c.Applied.Phase {
		case autoscalingv1alpha1.AppliedUndone:
			// The agent only knows the last change, also when pods have the values of the one before.
			again := engine.WatchedAgain(&t.Status, c)
			if again == nil {
				continue
			}
			checked = again.Verification
		case autoscalingv1alpha1.AppliedUndoing, autoscalingv1alpha1.AppliedSuperseded:
			continue
		}
		if checked == nil || checked.Phase != autoscalingv1alpha1.VerificationRegressed || c.Target == nil {
			continue
		}
		err := incluster.OrderUndo(ctx, tx, incluster.Undo{
			Change: c.ID, Workload: history.In(cluster, *c.Target), OnlyMore: true, Message: checked.Message,
			By: actor.Actor{Kind: actor.System, Name: "sartor"},
		})
		if err != nil && !errors.Is(err, incluster.ErrNoApproval) {
			return err
		}
	}
	return nil
}

// follower copies what agents say about their changes to the results.
type follower struct {
	fleet *Fleet
	// seen has what was copied for each Tailoring.
	seen map[place]string
}

func newFollower(f *Fleet) *follower { return &follower{fleet: f, seen: map[place]string{}} }

type followedRow struct {
	place
	home, change string
	workload     history.Workload
	hash         []byte
	revision     int64
}

func (f *follower) follow(ctx context.Context) error {
	var list []followedRow
	err := f.fleet.DB.Query(ctx, func(rows pgx.Rows) error {
		var r followedRow
		err := rows.Scan(&r.cluster, &r.Namespace, &r.Name, &r.home, &r.change, &r.workload.Cluster, &r.workload.Namespace, &r.workload.Kind, &r.workload.Name, &r.hash, &r.revision)
		list = append(list, r)
		return err
	}, `SELECT s.cluster_id, s.namespace, s.name, home.name, s.applied_change, c.name, w.namespace, w.kind, w.name, o.hash, s.revision
		FROM tailoring_status s JOIN clusters home ON home.id = s.cluster_id JOIN changes h ON h.id = s.applied_change
			JOIN workloads w ON w.id = h.workload_id JOIN clusters c ON c.id = w.cluster_id
			LEFT JOIN cluster_objects o ON o.cluster_id = c.id AND o.api_group = $1 AND o.kind = 'AppliedResources' AND o.namespace = w.namespace AND o.name = $2
		WHERE s.applied_change <> ''`, autoscalingv1alpha1.GroupVersion.Group, autoscalingv1alpha1.AppliedResourcesName)
	if err != nil {
		return err
	}
	seen := make(map[place]string, len(list))
	var errs []error
	for _, r := range list {
		version := fmt.Sprint(r.change, r.revision, hex.EncodeToString(r.hash)) // The database can be restored.
		if r.hash != nil && f.seen[r.place] == version {
			seen[r.place] = version
			continue
		}
		decided, err := f.fleet.copyApplied(ctx, r)
		if err != nil {
			errs = append(errs, err)
		} else if decided {
			seen[r.place] = version
		}
	}
	f.seen = seen
	return errors.Join(append(errs, incluster.RecordSeen(ctx, f.fleet.DB))...)
}

// copyApplied returns true when there is nothing to copy until something changes.
func (f *Fleet) copyApplied(ctx context.Context, r followedRow) (decided bool, err error) {
	said, err := f.reportOf(ctx, r.workload.Cluster, r.workload.Namespace)
	if err != nil {
		return false, err
	}
	entry := said.last(r.workload.Kind, r.workload.Name)
	reported := entry != nil && entry.Change == r.change
	if !reported && !said.certain {
		return false, nil
	}
	results := NewStore(f.DB, r.cluster, nil, f.Own)
	results.record = f.recorder(r.home, nil)
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		decided = true
		t, err := results.Tailoring(ctx, r.NamespacedName)
		if err != nil {
			return client.IgnoreNotFound(err)
		}
		c := engine.FollowedChange(&t.Status)
		if c == nil || c.ID != r.change {
			return nil
		}
		// It can have the change without having reported it.
		early := !reported && c.Applied.Phase == "" && f.Now().Before(c.CreatedAt.Add(lostAfter))
		decided = !early
		if !engine.RecordApplied(&t.Status, entry, early) {
			return nil
		}
		decided = false // The next version is another one.
		return results.saveOnce(ctx, t, false)
	})
	return decided && err == nil, err
}

// sendOrders tells the agents that are connected here what people want. Pauses and stops don't wait
// for anything else.
func (f *Fleet) sendOrders(ctx context.Context, l *lanes) error {
	names := f.Agents.Connected(agentlink.CapabilityApply)
	if len(names) == 0 {
		return nil
	}
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return err
	}
	places = slices.DeleteFunc(places, func(p clusters.Place) bool { return !slices.Contains(names, p.Name) })
	for _, p := range places {
		l.begin(ctx, "tell the agent what to pause or stop", p.Name, func(ctx context.Context) error { return f.sendBrakes(ctx, p) })
	}
	for _, p := range places {
		l.begin(ctx, "tell the agent what to undo", p.Name, func(ctx context.Context) error { return f.sendUndos(ctx, p) })
	}
	return nil
}

// answerOf returns what an agent said when it refused, and other errors.
func answerOf(err error) (refused string, _ error) {
	var r *agents.RefusedError
	if errors.As(err, &r) {
		return cmp.Or(r.Message, "the agent refused"), nil
	}
	return "", err
}

func (f *Fleet) sendUndos(ctx context.Context, p clusters.Place) error {
	due, err := incluster.DueUndos(ctx, f.DB, []string{p.Name})
	if err != nil {
		return err
	}
	for _, u := range due {
		limited, cancel := context.WithTimeout(ctx, askTimeout)
		refused, err := answerOf(f.Agents.UndoChange(limited, p.Name, &agentv1.UndoChange{
			ClusterUid: p.UID, Change: u.Change, OnlyMore: u.OnlyMore, Message: u.Message,
			Workload: &agentv1.WorkloadRef{Kind: u.Workload.Kind, Namespace: u.Workload.Namespace, Name: u.Workload.Name, Uid: u.UID},
		}))
		cancel()
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, agents.ErrNotConnected) {
				why := err.Error()
				if errors.Is(err, context.DeadlineExceeded) {
					why = "it hasn't answered"
				}
				err = errors.Join(err, u.Unclear(ctx, f.DB, why))
			}
			return err // It won't answer the others either. They are asked for again.
		}
		if err := u.Sent(ctx, f.DB, refused); err != nil {
			return err
		}
	}
	return nil
}

// sendBrakes makes sure that the agent of p has the pauses and stops that people want. It keeps
// them itself, but its cluster can have been restored from a backup.
func (f *Fleet) sendBrakes(ctx context.Context, p clusters.Place) error {
	brakes, err := incluster.Brakes(ctx, f.DB, p.Name)
	if err != nil || len(brakes) == 0 {
		return err
	}
	applied, err := AppliedIn(ctx, f.DB, []clusters.Place{p})
	if err != nil {
		return err
	}
	reported := applied[p.Name]
	due := map[string]bool{}
	for _, b := range brakes {
		if b.SentAt == nil {
			due[b.Namespace] = true
		}
	}
	late := func(b *incluster.Brake) bool { return b.SentAt != nil && f.Now().Sub(*b.SentAt) > brakeAgain }
	for namespace, r := range reported {
		b := incluster.For(brakes, namespace)
		if b != nil && late(b) && (b.Level == incluster.Stop && !r.Stopped || b.Level == incluster.Pause && !r.Paused) || due[""] {
			due[namespace] = true
		}
	}
	all := due[""]
	delete(due, "")
	rounds := [][]string{slices.Collect(maps.Keys(due))}
	switch {
	case !all:
	case wanted(brakes, "").Level == incluster.Stop:
		rounds = [][]string{{""}} // It also reaches the namespaces that nobody knows here.
	case len(reported) == 0:
		rounds = [][]string{{""}, rounds[0]}
	default:
		// One message for all would end the stop of a namespace for a moment.
	}
	said := map[string]string{}
	for _, namespaces := range rounds {
		if err := f.sendBrakesTo(ctx, p, brakes, namespaces, said); err != nil {
			return err
		}
	}
	for i := range brakes {
		b, sent, refused := &brakes[i], false, ""
		for _, namespace := range slices.Sorted(maps.Keys(said)) {
			if namespace == b.Namespace || namespace == "" || b.Namespace == "" && (all || incluster.For(brakes, namespace) == b) {
				sent, refused = true, cmp.Or(refused, said[namespace])
			}
		}
		if sent {
			err = errors.Join(err, b.Sent(ctx, f.DB, refused))
		}
	}
	return err
}

// sendBrakesTo tells the agent of p at the same time what counts for some namespaces. It adds to said
// what the agent answered: why it refused, or "".
func (f *Fleet) sendBrakesTo(ctx context.Context, p clusters.Place, brakes []incluster.Brake, namespaces []string, said map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	// Stops are first in the queue to the agent.
	slices.SortFunc(namespaces, func(a, b string) int {
		return cmp.Or(-cmp.Compare(wanted(brakes, a).Level.Rank(), wanted(brakes, b).Level.Rank()), cmp.Compare(a, b))
	})
	answers, errs := make([]string, len(namespaces)), make([]error, len(namespaces))
	slots := make(chan struct{}, brakesAtOnce)
	var asking sync.WaitGroup
	for i, namespace := range namespaces {
		slots <- struct{}{}
		asking.Go(func() {
			defer func() { <-slots }()
			b := wanted(brakes, namespace)
			answers[i], errs[i] = answerOf(f.Agents.SetBrake(ctx, p.Name, &agentv1.SetBrake{
				ClusterUid: p.UID, Namespace: namespace, BrakeId: b.ID, Revision: incluster.Revision(brakes),
				Brake: map[incluster.Level]agentv1.Brake{
					incluster.None: agentv1.Brake_BRAKE_NONE, incluster.Pause: agentv1.Brake_BRAKE_PAUSE, incluster.Stop: agentv1.Brake_BRAKE_STOP,
				}[b.Level],
			}))
		})
	}
	asking.Wait()
	for i, namespace := range namespaces {
		said[namespace] = answers[i]
	}
	return errors.Join(errs...)
}

// wanted returns the brake for a namespace, or the last one that ended.
func wanted(all []incluster.Brake, namespace string) *incluster.Brake {
	if b := incluster.For(all, namespace); b != nil {
		return b
	}
	last := &all[0]
	for i := range all {
		if b := &all[i]; b.Namespace == namespace || b.Namespace == "" && last.Namespace != namespace {
			last = b
		}
	}
	return last
}
