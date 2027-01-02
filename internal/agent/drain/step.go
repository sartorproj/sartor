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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/nodes/collect"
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
		r.planned = map[string]consolidation.DrainPod{}
		for _, p := range plan.Evict {
			r.planned[p.UID] = p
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
	if waited, e := d.settle(ctx, r, plan); waited || e != nil {
		return false, e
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

func setPod(uid string, s PodState, owed *Owed) func(*Record) {
	return func(o *Record) {
		o.Message = ""
		for i := range o.Pods {
			if o.Pods[i].UID == uid {
				o.Pods[i].State, o.Pods[i].Owed = s, owed
			}
		}
	}
}

// settle waits for the workload of a pod that has gone although its eviction had failed, or that
// something else has deleted. Without that, the next pod would be evicted too early.
func (d *Drainer) settle(ctx context.Context, r *run, plan *consolidation.DrainPlan) (waited bool, e *end) {
	for _, o := range r.record.Pods {
		p, known := r.planned[o.UID]
		stays := slices.ContainsFunc(plan.Evict, func(p consolidation.DrainPod) bool { return p.UID == o.UID })
		if !known || o.State != PodWaiting || stays && o.Owed == nil {
			continue
		}
		w, err := d.workload(ctx, p)
		if err != nil {
			return true, d.hold(ctx, r, err.Error())
		}
		if w.pod == nil || w.pod.DeletionTimestamp != nil {
			return true, d.vanished(ctx, r, p, o.Owed, w)
		}
	}
	return false, nil
}

// vanished goes on as after an eviction. When nobody has counted the pods before, the workload needs
// as many as it wants.
func (d *Drainer) vanished(ctx context.Context, r *run, p consolidation.DrainPod, owed *Owed, w *workload) *end {
	if owed == nil {
		ready, err := d.wanted(ctx, p.Workload, math.MaxInt)
		if err != nil {
			return d.hold(ctx, r, err.Error())
		}
		if ready == math.MaxInt {
			ready = w.ready
		}
		owed = &Owed{Workload: p.Workload, Ready: ready}
	}
	if e := d.persist(ctx, r, setPod(p.UID, PodEvicting, owed)); e != nil {
		return e
	}
	until := time.Now().Add(d.timing.stop)
	if w.pod != nil {
		until = until.Add(gracePeriod(w.pod))
	}
	return d.replaced(ctx, r, p, owed, until)
}

// replaced waits until a pod is gone, and then until its workload has as many ready pods as before.
func (d *Drainer) replaced(ctx context.Context, r *run, p consolidation.DrainPod, owed *Owed, gone time.Time) *end {
	r.blockedSince = time.Time{}
	if e := d.waitGone(ctx, r, p, owed, gone); e != nil {
		return e
	}
	return d.waitReady(ctx, r, p, owed.Ready)
}

// owing finds the workloads that still don't have their pods back after the drains of the last day.
// When pods weren't ready in time, somebody has to save the settings instead.
func (d *Drainer) owing(ctx context.Context) (list []consolidation.DrainBlocker, err error) {
	_, s, err := d.lock.read(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range s.Results {
		if r.Reason == NotReady || r.EndedAt == nil || time.Since(*r.EndedAt) > budgetTime {
			continue
		}
		for _, p := range r.Pods {
			if p.Owed == nil {
				continue
			}
			of := p.Owed.Workload
			w, err := d.workload(ctx, consolidation.DrainPod{Namespace: p.Namespace, Name: p.Name, UID: p.UID, Workload: of})
			if err != nil {
				return nil, err
			}
			enough, err := d.enough(ctx, w, of, p.Owed.Ready)
			if err != nil {
				return nil, err
			}
			if !enough {
				list = append(list, consolidation.DrainBlocker{
					Code: consolidation.CodePodNotReady, Object: of, Workload: &of, Temporary: true,
					Message: fmt.Sprintf("%s has fewer ready pods than before Sartor evicted one from the node %s.", of, r.Node),
				})
			}
		}
	}
	return list, nil
}

func (d *Drainer) enough(ctx context.Context, w *workload, of consolidation.Object, before int) (bool, error) {
	if w.ready >= before {
		return true, nil
	}
	wanted, err := d.wanted(ctx, of, before)
	return err == nil && w.ready >= wanted, err
}

// move evicts a pod, and waits until its workload has as many ready pods as before.
func (d *Drainer) move(ctx context.Context, r *run, p consolidation.DrainPod) *end {
	before, err := d.workload(ctx, p)
	if err != nil {
		return d.hold(ctx, r, err.Error())
	}
	if before.pod == nil {
		return d.vanished(ctx, r, p, nil, before)
	}
	// A pod that got ready in place of an earlier one can have failed since.
	most := max(r.most[p.Workload], before.ready)
	enough, err := d.enough(ctx, before, p.Workload, most)
	if err != nil {
		return d.hold(ctx, r, err.Error())
	}
	if !enough {
		return d.hold(ctx, r, fmt.Sprintf("%s has fewer ready pods than before.", p.Workload))
	}
	if r.most == nil {
		r.most = map[consolidation.Object]int{}
	}
	r.most[p.Workload] = most
	owed := &Owed{Workload: p.Workload, Ready: before.ready}
	if e := d.persist(ctx, r, setPod(p.UID, PodEvicting, owed)); e != nil {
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
			if e := d.persist(ctx, r, setPod(p.UID, PodWaiting, owed)); e != nil {
				return e
			}
			return d.hold(ctx, r, messageOf(fmt.Sprintf("The pod %s/%s couldn't be evicted yet", p.Namespace, p.Name), err))
		}
	}
	return d.replaced(ctx, r, p, owed, time.Now().Add(gracePeriod(before.pod)+d.timing.stop))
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

func (d *Drainer) waitGone(ctx context.Context, r *run, p consolidation.DrainPod, owed *Owed, until time.Time) *end {
	late := fmt.Sprintf("The pod %s/%s was evicted, but didn't stop in time.", p.Namespace, p.Name)
	if e := d.look(ctx, r, p, until, late, func(w *workload) (bool, error) { return w.pod == nil, nil }); e != nil {
		return e
	}
	return d.persist(ctx, r, setPod(p.UID, PodGone, owed))
}

func (d *Drainer) waitReady(ctx context.Context, r *run, p consolidation.DrainPod, before int) *end {
	late := fmt.Sprintf("%s doesn't have as many ready pods as before %s after the pod %s was evicted.", p.Workload, r.ready, p.Name)
	e := d.look(ctx, r, p, time.Now().Add(r.ready), late, func(w *workload) (bool, error) {
		return d.enough(ctx, w, p.Workload, before)
	})
	if e != nil {
		return e
	}
	return d.persist(ctx, r, setPod(p.UID, PodReady, nil))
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

const (
	// NodeLabel has the id of the drain for which a node is cordoned. Without it, Sartor
	// never uncordons a node.
	NodeLabel = "sartor.sartorproj.io/drain"
	// manager is who the cordon belongs to in the managedFields of a node.
	manager = "sartor-drain"
)

// cordoned is who has cordoned a node.
type cordoned int

const (
	byNobody cordoned = iota
	byUs
	byOthers
)

// cordonOf finds out who has cordoned a node. Kubernetes keeps who has set each field, and
// somebody who uncordons a node and cordons it again owns the field from then on.
func cordonOf(n *corev1.Node) cordoned {
	if !n.Spec.Unschedulable {
		return byNobody
	}
	ours := false
	for _, m := range n.ManagedFields {
		if m.FieldsV1 == nil {
			continue
		}
		var fields struct {
			Spec map[string]json.RawMessage `json:"f:spec"`
		}
		if json.Unmarshal(m.FieldsV1.GetRawBytes(), &fields) != nil {
			return byOthers // It can't be read, so it isn't known.
		}
		if _, ok := fields.Spec["f:unschedulable"]; !ok {
			continue
		}
		if m.Manager != manager {
			return byOthers
		}
		ours = true
	}
	if !ours {
		return byOthers
	}
	return byUs
}

// node returns a node, or nil if it is gone. It asks for a list, because the agent isn't
// allowed anything else.
func (d *Drainer) node(ctx context.Context, name, uid string) (*corev1.Node, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	var list corev1.NodeList
	if err := d.Client.List(ctx, &list, client.MatchingFields{"metadata.name": name}); err != nil {
		return nil, fmt.Errorf("reading the node %s: %w", name, err)
	}
	for i := range list.Items {
		if n := &list.Items[i]; n.Name == name && string(n.UID) == uid {
			return n, nil
		}
	}
	return nil, nil
}

// patchNode changes the label and the cordon together, if the node still is as it was read.
func (d *Drainer) patchNode(ctx context.Context, name, version string, label, unschedulable any) (*corev1.Node, error) {
	change := map[string]any{"metadata": map[string]any{"resourceVersion": version, "labels": map[string]any{NodeLabel: label}}}
	if unschedulable != keep {
		change["spec"] = map[string]any{"unschedulable": unschedulable}
	}
	patch, err := json.Marshal(change)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := d.Client.Patch(ctx, n, client.RawPatch(types.MergePatchType, patch), client.FieldOwner(manager)); err != nil {
		return nil, err
	}
	return n, nil
}

// keep leaves the cordon as it is.
const keep = "keep"

var errNotOurs = errors.New("the cordon isn't from Sartor, as far as Kubernetes knows")

// cordon cordons the node that was checked. It is an error if the node changed since.
func (d *Drainer) cordon(ctx context.Context, name, version, drain string) error {
	d.cordoning.Lock()
	defer d.cordoning.Unlock()
	ctx, cancel, err := d.lock.safe(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	n, err := d.patchNode(ctx, name, version, drain, true)
	if err != nil {
		return err
	}
	if cordonOf(n) != byUs {
		// Nobody could tell later whose it is, so it is taken back while that is certain.
		_, err := d.patchNode(ctx, name, n.ResourceVersion, nil, nil)
		return errors.Join(errNotOurs, err)
	}
	return nil
}

// release takes back what cordon did, and nothing else. A cordon that somebody else has
// made stays.
func (d *Drainer) release(ctx context.Context, n *corev1.Node) (left bool, err error) {
	if cordonOf(n) == byUs {
		_, err = d.patchNode(ctx, n.Name, n.ResourceVersion, nil, nil)
		return false, err
	}
	_, err = d.patchNode(ctx, n.Name, n.ResourceVersion, nil, keep)
	return true, err
}

// counted are the workloads that say how many pods they want.
var counted = map[schema.GroupKind]string{
	{Group: "apps", Kind: "Deployment"}:     "v1",
	{Group: "apps", Kind: "StatefulSet"}:    "v1",
	{Group: "argoproj.io", Kind: "Rollout"}: "v1alpha1",
}

// workload is what is known about the pods of a workload.
type workload struct {
	// ready are the pods that are ready and stay.
	ready int
	// pod is the one that was asked for, or nil if it is gone.
	pod *corev1.Pod
}

func (d *Drainer) workload(ctx context.Context, of consolidation.DrainPod) (*workload, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	w, next := &workload{}, ""
	for {
		var list corev1.PodList
		if err := d.Client.List(ctx, &list, client.InNamespace(of.Namespace), client.Limit(500), client.Continue(next)); err != nil {
			return nil, fmt.Errorf("reading the pods in %s: %w", of.Namespace, err)
		}
		for i := range list.Items {
			p := &list.Items[i]
			if string(p.UID) == of.UID {
				w.pod = p.DeepCopy()
			}
			group, kind, name := collect.WorkloadOf(p)
			if group == of.Workload.Group && kind == of.Workload.Kind && name == of.Workload.Name && p.DeletionTimestamp == nil && isReady(p) {
				w.ready++
			}
		}
		if next = list.Continue; next == "" {
			return w, nil
		}
	}
}

func isReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// wanted returns how many pods a workload should have, at most this many. It can have been
// scaled down since.
func (d *Drainer) wanted(ctx context.Context, of consolidation.Object, most int) (int, error) {
	version, ok := counted[schema.GroupKind{Group: of.Group, Kind: of.Kind}]
	if !ok {
		return most, nil
	}
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: of.Group, Version: version, Kind: of.Kind + "List"})
	if err := d.Client.List(ctx, &list, client.InNamespace(of.Namespace), client.MatchingFields{"metadata.name": of.Name}); err != nil {
		return 0, fmt.Errorf("reading %s: %w", of, err)
	}
	for _, o := range list.Items {
		if o.GetName() != of.Name {
			continue
		}
		replicas, found, err := unstructured.NestedInt64(o.Object, "spec", "replicas")
		if err != nil || !found {
			return min(most, 1), nil // The default.
		}
		return min(most, int(replicas)), nil
	}
	return 0, nil // It was deleted.
}

// evict asks Kubernetes to evict the pod that was checked, which respects every
// PodDisruptionBudget. Nothing else here makes a pod go.
func (d *Drainer) evict(ctx context.Context, p consolidation.DrainPod) error {
	ctx, cancel, err := d.lock.safe(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	ctx, done := context.WithTimeout(ctx, requestTime)
	defer done()
	uid := types.UID(p.UID)
	return d.Client.SubResource("eviction").Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name}}, &policyv1.Eviction{
		ObjectMeta:    metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name},
		DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &p.Version}},
	})
}

// gracePeriod is how long a pod has to stop.
func gracePeriod(p *corev1.Pod) time.Duration {
	seconds := int64(30)
	if s := p.Spec.TerminationGracePeriodSeconds; s != nil {
		seconds = *s
	}
	if s := p.DeletionGracePeriodSeconds; s != nil {
		seconds = *s
	}
	return time.Duration(seconds) * time.Second
}
