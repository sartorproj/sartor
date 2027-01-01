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

package drain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/sartorproj/sartor/internal/consolidation"
)

// drain does the steps one after the other. It returns why it has to be taken back, or nil
// when the node is gone.
func (d *Drainer) drain(ctx context.Context, r *run) *end {
	if e := d.start(ctx, r); e != nil {
		return e
	}
	if err := d.persist(ctx, r, func(o *Record) { o.Phase = Evicting }); err != nil {
		return err
	}
	for {
		done, e := d.evictNext(ctx, r)
		if e != nil {
			return e
		}
		if done {
			break
		}
	}
	if err := d.persist(ctx, r, func(o *Record) { o.Phase = Waiting }); err != nil {
		return err
	}
	return d.wait(ctx, r)
}

// persist stores a change of the drain. Without that, nothing else may happen.
func (d *Drainer) persist(ctx context.Context, r *run, change func(*Record)) *end {
	if err := d.store(ctx, r, change); err != nil {
		return d.failed(ctx, "What the agent does couldn't be written down", err)
	}
	return nil
}

// failed is the end after an error, which can come from the agent stopping.
func (d *Drainer) failed(ctx context.Context, message string, err error) *end {
	if ctx.Err() != nil {
		return &end{reason: Restarted, message: "The agent stopped."}
	}
	return &end{reason: Failed, message: message, err: err}
}

// interrupted says why nothing else may begin.
func (d *Drainer) interrupted(ctx context.Context, r *run) *end {
	select {
	case <-r.stopped:
		return &end{reason: Stopped, message: r.stoppedBy}
	default:
	}
	switch {
	case ctx.Err() != nil:
		return &end{reason: Restarted, message: "The agent stopped."}
	case d.disconnected():
		return &end{reason: Disconnected, message: fmt.Sprintf("The agent had no connection to the server for %s, so nobody could have stopped it.", d.timing.disconnected)}
	}
	return nil
}

// pause waits, but not longer than until something interrupts.
func (d *Drainer) pause(ctx context.Context, r *run, t time.Duration) {
	select {
	case <-ctx.Done():
	case <-r.stopped:
	case <-time.After(t):
	}
}

func (d *Drainer) plan(ctx context.Context, r *run, running bool) (*consolidation.DrainPlan, error) {
	o := consolidation.DrainOptions{RemovalTimeout: r.removal}
	if running {
		o.Running, o.Evicted = r.record.Node, map[string]bool{}
		for _, p := range r.record.Pods {
			if p.State != PodWaiting {
				o.Evicted[p.UID] = true
			}
		}
	}
	drains, err := d.drains(ctx, o)
	if err != nil {
		return nil, err
	}
	return drains.Plan(r.record.Node), nil
}

// start makes the plan again, and cordons the node if it is the one that was approved.
func (d *Drainer) start(ctx context.Context, r *run) *end {
	for try := 1; ; try++ {
		if e := d.interrupted(ctx, r); e != nil {
			return e
		}
		plan, err := d.plan(ctx, r, false)
		switch {
		case err != nil:
			return d.failed(ctx, "The cluster couldn't be read", err)
		case plan == nil:
			return &end{reason: Changed, message: "The node is gone."}
		case len(plan.Blockers) > 0:
			return &end{reason: Blocked, message: plan.Blockers[0].Message}
		case plan.Digest() != r.record.Digest:
			return &end{reason: Changed, message: "The node has other pods than in the plan that was approved."}
		case len(plan.Evict) > MaxPods:
			return &end{reason: Blocked, message: fmt.Sprintf("More than %d pods would have to be evicted.", MaxPods)}
		case !time.Now().Before(r.startBefore):
			return &end{reason: Changed, message: "The time in which the drain had to begin is over."}
		}
		if e := d.persist(ctx, r, func(o *Record) {
			o.Phase, o.Pods = Cordoning, nil
			for _, p := range plan.Evict {
				o.Pods = append(o.Pods, Pod{Namespace: p.Namespace, Name: p.Name, UID: p.UID, State: PodWaiting})
			}
		}); e != nil {
			return e
		}
		if e := d.interrupted(ctx, r); e != nil {
			return e
		}
		err = d.cordon(ctx, plan.Node, plan.NodeVersion(), r.record.Drain)
		if apierrors.IsConflict(err) && try < 5 {
			continue // The node has changed since it was read, so the plan may be another one.
		}
		if err != nil {
			return d.failed(ctx, "The node couldn't be cordoned", err)
		}
		now := time.Now().UTC()
		return d.persist(ctx, r, func(o *Record) { o.CordonedAt = &now })
	}
}

// evictNext makes the plan again and evicts the next pod, or returns true if there is none.
func (d *Drainer) evictNext(ctx context.Context, r *run) (done bool, e *end) {
	if e := d.interrupted(ctx, r); e != nil {
		return false, e
	}
	plan, err := d.plan(ctx, r, true)
	if err != nil {
		return false, d.hold(ctx, r, messageOf("The cluster couldn't be read", err))
	}
	if plan == nil {
		return true, nil // It is gone, and wait finds that too.
	}
	if b := blockerOf(plan, false); b != nil {
		return false, &end{reason: Blocked, message: b.Message}
	}
	for _, p := range plan.Evict {
		if !slices.ContainsFunc(r.record.Pods, func(o Pod) bool { return o.UID == p.UID }) {
			return false, &end{reason: Changed, message: fmt.Sprintf("The pod %s/%s came to the node after the plan was approved.", p.Namespace, p.Name)}
		}
	}
	if len(plan.Evict) == 0 {
		return true, nil
	}
	if b := blockerOf(plan, true); b != nil {
		return false, d.hold(ctx, r, b.Message)
	}
	n, err := d.node(ctx, r.record.Node, r.record.NodeUID)
	switch {
	case err != nil:
		return false, d.hold(ctx, r, err.Error())
	case n == nil:
		return true, nil
	case n.Labels[NodeLabel] != r.record.Drain || cordonOf(n) != byUs:
		return false, &end{reason: TakenOver, message: "Somebody else has cordoned or uncordoned the node."}
	}
	return false, d.move(ctx, r, plan.Evict[0])
}

func blockerOf(p *consolidation.DrainPlan, temporary bool) *consolidation.DrainBlocker {
	for i := range p.Blockers {
		if p.Blockers[i].Temporary == temporary {
			return &p.Blockers[i]
		}
	}
	return nil
}

// hold waits for something that can go away by itself, but not forever.
func (d *Drainer) hold(ctx context.Context, r *run, why string) *end {
	if r.blockedSince.IsZero() {
		r.blockedSince = time.Now()
	}
	if time.Since(r.blockedSince) > r.ready {
		return &end{reason: Blocked, message: fmt.Sprintf("After %s: %s", r.ready, why)}
	}
	if why = cut(why); r.record.Message != why {
		d.Log.Info("A drain waits", "drain", r.record.Drain, "node", r.record.Node, "reason", why)
		if e := d.persist(ctx, r, func(o *Record) { o.Message = why }); e != nil {
			return e
		}
	}
	d.pause(ctx, r, d.timing.retry)
	return nil
}

func setPod(uid string, s PodState) func(*Record) {
	return func(o *Record) {
		o.Message = ""
		for i := range o.Pods {
			if o.Pods[i].UID == uid {
				o.Pods[i].State = s
			}
		}
	}
}

// move evicts a pod, and waits until its workload has as many ready pods as before.
func (d *Drainer) move(ctx context.Context, r *run, p consolidation.DrainPod) *end {
	before, err := d.workload(ctx, p)
	if err != nil {
		return d.hold(ctx, r, err.Error())
	}
	if before.pod == nil {
		return d.persist(ctx, r, setPod(p.UID, PodGone))
	}
	if e := d.persist(ctx, r, setPod(p.UID, PodEvicting)); e != nil {
		return e
	}
	if e := d.interrupted(ctx, r); e != nil {
		return e
	}
	d.Log.Info("Evicting a pod", "drain", r.record.Drain, "node", r.record.Node, "namespace", p.Namespace, "pod", p.Name)
	switch err := d.evict(ctx, p); {
	case err == nil:
		evictions.Inc()
	case apierrors.IsNotFound(err):
	case apierrors.IsForbidden(err), apierrors.IsInvalid(err), apierrors.IsMethodNotSupported(err),
		apierrors.IsInternalError(err) && strings.Contains(err.Error(), "PodDisruptionBudget"):
		return d.failed(ctx, fmt.Sprintf("The pod %s/%s couldn't be evicted", p.Namespace, p.Name), err)
	default:
		// It was refused for now, or nobody knows. A pod that is on its way is waited for.
		now, readErr := d.workload(ctx, p)
		if readErr != nil {
			return d.failed(ctx, "It isn't known whether a pod was evicted", errors.Join(err, readErr))
		}
		if now.pod != nil && now.pod.DeletionTimestamp == nil {
			if e := d.persist(ctx, r, setPod(p.UID, PodWaiting)); e != nil {
				return e
			}
			return d.hold(ctx, r, messageOf(fmt.Sprintf("The pod %s/%s couldn't be evicted yet", p.Namespace, p.Name), err))
		}
	}
	r.blockedSince = time.Time{}
	if e := d.waitGone(ctx, r, p, time.Now().Add(gracePeriod(before.pod)+d.timing.stop)); e != nil {
		return e
	}
	return d.waitReady(ctx, r, p, before.ready)
}

// look waits for something about the pods of a workload until the time is over.
func (d *Drainer) look(ctx context.Context, r *run, p consolidation.DrainPod, until time.Time, late string, is func(*workload) (bool, error)) *end {
	for {
		if e := d.interrupted(ctx, r); e != nil {
			return e
		}
		w, err := d.workload(ctx, p)
		ok := false
		if err == nil {
			ok, err = is(w)
		}
		switch {
		case err == nil && ok:
			return nil
		case time.Now().After(until) && err != nil:
			return d.failed(ctx, "The pods couldn't be read", err)
		case time.Now().After(until):
			return &end{reason: NotReady, message: late}
		}
		d.pause(ctx, r, d.timing.poll)
	}
}

func (d *Drainer) waitGone(ctx context.Context, r *run, p consolidation.DrainPod, until time.Time) *end {
	late := fmt.Sprintf("The pod %s/%s was evicted, but didn't stop in time.", p.Namespace, p.Name)
	if e := d.look(ctx, r, p, until, late, func(w *workload) (bool, error) { return w.pod == nil, nil }); e != nil {
		return e
	}
	return d.persist(ctx, r, setPod(p.UID, PodGone))
}

func (d *Drainer) waitReady(ctx context.Context, r *run, p consolidation.DrainPod, before int) *end {
	late := fmt.Sprintf("%s doesn't have as many ready pods as before %s after the pod %s was evicted.", p.Workload, r.ready, p.Name)
	e := d.look(ctx, r, p, time.Now().Add(r.ready), late, func(w *workload) (bool, error) {
		if w.ready >= before {
			return true, nil
		}
		wanted, err := d.wanted(ctx, p.Workload, before)
		return err == nil && w.ready >= wanted, err
	})
	if e != nil {
		return e
	}
	return d.persist(ctx, r, setPod(p.UID, PodReady))
}

// wait gives the autoscaler time to remove the empty node. Nobody is hurt by that, so it
// also goes on without the server.
func (d *Drainer) wait(ctx context.Context, r *run) *end {
	until, longest := time.Now().Add(r.removal), time.Now().Add(2*r.removal)
	for {
		if e := d.interrupted(ctx, r); e != nil && e.reason != Disconnected {
			return e
		}
		n, err := d.node(ctx, r.record.Node, r.record.NodeUID)
		switch now := time.Now(); {
		case err != nil && now.After(longest):
			return d.failed(ctx, "The node couldn't be read", err)
		case err != nil:
		case n == nil:
			return nil
		case consolidation.Leaving(n) && now.Before(longest):
		case n.Labels[NodeLabel] != r.record.Drain || cordonOf(n) != byUs:
			return &end{reason: TakenOver, message: "Somebody else has cordoned or uncordoned the node."}
		case now.After(until):
			return &end{reason: NotRemoved, message: fmt.Sprintf("The node was empty, but nothing removed it within %s.", r.removal)}
		}
		d.pause(ctx, r, d.timing.retry)
	}
}
