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

// Package apply changes the cpu and memory of pods in the cluster, without a change of
// their workload. A record in each namespace, an AppliedResources, has what was approved.
// An admission policy gives it to new pods, and the agent to running ones.
//
// The agent never changes a workload, never deletes a pod, and never gives running pods
// less memory. Whatever a server asks for, it stays within the namespaces and limits it
// was started with.
package apply

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/podvalues"
)

const (
	// maxWorking and maxWorkingPerNamespace are how many workloads are changed at once.
	maxWorking             = 5
	maxWorkingPerNamespace = 1
	// maxUndone is how many changes the agent undoes within undonePeriod before it
	// pauses all of them.
	maxUndone    = 3
	undonePeriod = 24 * time.Hour
	keepUndone   = 20
	// pausedByAgent is who has paused then.
	pausedByAgent = autoscalingv1alpha1.PausedByAgent
)

// The reasons in the notices of a namespace.
const (
	reasonPolicyMissing = "PolicyMissing"
	reasonPolicyDiffers = "PolicyDiffers"
	reasonNoResize      = "ResizeMissing"
	reasonNoPermission  = "NoPermission"
	reasonUnknown       = "NotChecked"
)

// Options are what an Applier needs.
type Options struct {
	// Client has no cache.
	Client            client.Client
	ClusterUID        string
	KubernetesVersion string
	Namespaces        []string
	Limits            podvalues.Limits
	Log               logr.Logger
	// Discovery tells what the API of the cluster has. Without it, everything is there.
	Discovery Discovery
	// Drains are the nodes that this agent empties, or nil when it never does.
	Drains Drains
}

// Drains knows the nodes that are being emptied. Their pods stay as they are, because they go anyway.
type Drains interface {
	// Spare calls fn with the names of these nodes, and no other node is cordoned before it returns.
	Spare(ctx context.Context, fn func(drained map[string]bool) error) error
}

// Applier makes the changes. Only one of a cluster may run.
type Applier struct {
	Options
	reader
	timing timing
	now    func() time.Time
	// evicts is true for versions of Kubernetes that can evict other pods to make room
	// for a running one that gets more.
	evicts bool
	wake   chan struct{}

	mu        sync.Mutex
	condition conditions
	// hurry is true when all namespaces are due.
	hurry bool

	// The rest is only used by the loop.
	memories map[string]*memory
	working  map[string]int
	undone   map[string][]metav1.Time
	next     map[string]time.Time
}

// conditions are what the agent has found out about the cluster.
type conditions struct {
	// support is what the API has, or nil before anybody knows.
	support *Support
	// policy is why new pods don't get the values, or nil.
	policy *autoscalingv1alpha1.AppliedNotice
	// denied are the namespaces in which the agent may not change pods.
	denied map[string]*autoscalingv1alpha1.AppliedNotice
	// nodes is true when the agent can see how much room there is on a node.
	nodes bool
}

// New returns an Applier.
func New(o Options) *Applier {
	o.Namespaces = sorted(o.Namespaces)
	a := &Applier{
		Options: o, reader: reader{o.Client}, timing: defaultTiming, now: time.Now, evicts: true,
		wake:     make(chan struct{}, 1),
		memories: map[string]*memory{}, working: map[string]int{}, undone: map[string][]metav1.Time{}, next: map[string]time.Time{},
		condition: conditions{policy: notice(reasonUnknown, "The agent hasn't checked the admission policy yet.")},
	}
	if v, err := version.ParseGeneric(o.KubernetesVersion); err == nil {
		a.evicts = v.AtLeast(version.MustParseGeneric("1.38.0-0"))
	}
	return a
}

func notice(reason, message string) *autoscalingv1alpha1.AppliedNotice {
	return &autoscalingv1alpha1.AppliedNotice{Reason: reason, Message: message}
}

// NeedLeaderElection makes sure that only one process of a cluster changes pods.
func (*Applier) NeedLeaderElection() bool { return true }

// Start goes on with what is in the records until ctx is done. It doesn't need the server.
func (a *Applier) Start(ctx context.Context) error {
	var checked time.Time
	for {
		if now := a.now(); now.Sub(checked) >= a.timing.check {
			a.check(ctx)
			checked = now
		}
		a.tick(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-a.wake:
		case <-time.After(a.timing.busy):
		}
	}
}

// onlyRunning reports whether new pods can't get other values than their workload has, so that the
// agent has to change them once they run.
func (a *Applier) onlyRunning() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.condition.support != nil && !a.condition.support.NewPods
}

// nudge makes the loop look at everything at once.
func (a *Applier) nudge() {
	a.mu.Lock()
	a.hurry = true
	a.mu.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// problem returns why no pod of a namespace may be changed now, or nil.
func (a *Applier) problem(namespace string) *autoscalingv1alpha1.AppliedNotice {
	a.mu.Lock()
	defer a.mu.Unlock()
	return cmp.Or(a.condition.policy, a.condition.denied[namespace])
}

func (a *Applier) seesNodes() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.condition.nodes
}

// tick looks at the namespaces that are due.
func (a *Applier) tick(ctx context.Context) {
	now := a.now()
	a.mu.Lock()
	hurry := a.hurry
	a.hurry = false
	a.mu.Unlock()
	for _, namespace := range a.Namespaces {
		if ctx.Err() != nil {
			return
		}
		if !hurry && now.Before(a.next[namespace]) {
			continue
		}
		busy, err := a.visit(ctx, namespace)
		if err != nil && ctx.Err() == nil && !apierrors.IsConflict(err) {
			a.Log.Error(err, "Could not look after the changes", "namespace", namespace)
		}
		wait := a.timing.idle
		if busy {
			wait = a.timing.busy
		}
		a.next[namespace] = now.Add(wait)
	}
}

// visit makes a step of every change in a namespace. It returns true if it has to be
// soon again.
func (a *Applier) visit(ctx context.Context, namespace string) (busy bool, err error) {
	record, err := a.record(ctx, namespace)
	if err != nil {
		return false, err
	}
	a.undone[namespace] = record.UndoneAt
	a.count(record)
	if err := a.tidy(ctx, record); err != nil {
		return true, err
	}
	if record.Stopped {
		return false, a.hold(ctx, record)
	}
	var errs []error
	for _, k := range inOrder(record.Workloads) {
		soon, err := a.visitWorkload(ctx, record, k)
		busy = busy || soon
		if err != nil {
			if apierrors.IsConflict(err) {
				return true, err // Somebody has changed the record, so it has to be read again.
			}
			errs = append(errs, fmt.Errorf("%s: %w", k, err))
		}
	}
	return busy, errors.Join(errs...)
}

// hold notes that begun changes may not go on while everything is stopped.
func (a *Applier) hold(ctx context.Context, record *autoscalingv1alpha1.AppliedResources) error {
	held := false
	for k, e := range record.Workloads {
		if e.StartedAt != nil && !final(e.Phase) && e.HeldSince == nil {
			hold(&e, a.now())
			record.Workloads[k], held = e, true
		}
	}
	if !held {
		return nil
	}
	return a.save(ctx, record)
}

// inOrder puts the change first that ends first.
func inOrder(workloads map[string]autoscalingv1alpha1.AppliedWorkload) []string {
	return slices.SortedFunc(maps.Keys(workloads), func(x, y string) int {
		a, b := workloads[x], workloads[y]
		return cmp.Or(a.StartBefore.Compare(b.StartBefore.Time), strings.Compare(x, y))
	})
}

func (a *Applier) count(record *autoscalingv1alpha1.AppliedResources) {
	n := 0
	for _, e := range record.Workloads {
		if working(e.Phase) {
			n++
		}
	}
	a.working[record.Namespace] = n
}

func (a *Applier) slot(namespace string) bool {
	all := 0
	for _, n := range a.working {
		all += n
	}
	return a.working[namespace] < maxWorkingPerNamespace && all < maxWorking
}

// record returns that of a namespace. It creates an empty one, so that everybody can stop
// changes there at any time.
func (a *Applier) record(ctx context.Context, namespace string) (*autoscalingv1alpha1.AppliedResources, error) {
	record := &autoscalingv1alpha1.AppliedResources{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: autoscalingv1alpha1.AppliedResourcesName}}
	err := a.Get(ctx, client.ObjectKeyFromObject(record), record)
	if apierrors.IsNotFound(err) {
		err = a.Create(ctx, record, client.FieldOwner(fieldManager))
		if apierrors.IsAlreadyExists(err) { // The loop and a message can do this at once.
			err = a.Get(ctx, client.ObjectKeyFromObject(record), record)
		}
	}
	return record, err
}

// save writes a record as a whole. If somebody has changed it in the meantime, such as to
// stop, that is an error, and nothing of theirs gets lost.
func (a *Applier) save(ctx context.Context, record *autoscalingv1alpha1.AppliedResources) error {
	return a.Update(ctx, record, client.FieldOwner(fieldManager))
}

// tidy removes old changes, and says what is wrong in the namespace.
func (a *Applier) tidy(ctx context.Context, record *autoscalingv1alpha1.AppliedResources) error {
	before := record.DeepCopy()
	for k, e := range record.Workloads {
		if a.timing.idles(&e, a.now()) && a.now().Sub(e.Since.Time) >= a.timing.keep {
			delete(record.Workloads, k)
			delete(a.memories, record.Namespace+"/"+k)
		}
	}
	record.Notices = a.notices(record.Namespace)
	if equality.Semantic.DeepEqual(before, record) {
		return nil
	}
	return a.save(ctx, record)
}

func (a *Applier) notices(namespace string) []autoscalingv1alpha1.AppliedNotice {
	var out []autoscalingv1alpha1.AppliedNotice
	if p := a.problem(namespace); p != nil {
		out = append(out, *p)
	}
	if !a.seesNodes() {
		out = append(out, *notice(reasonNodesHidden, a.nodesHidden()))
	}
	return out
}

func (a *Applier) nodesHidden() string {
	text := "The agent may not list the nodes and the pods of all namespaces, so it can't see if a node has room for more. "
	if a.evicts {
		text += "Running pods don't get more requests, because this version of Kubernetes can evict others for that. " +
			"Such values don't come with new pods either before a pod has tried them. "
	} else {
		text += "It tries, and takes the values back when there is no room. "
	}
	return text + "The permission is in config/agent/nodes_role.yaml."
}

// visitWorkload makes one step. The record is always written before any pod, so that
// another agent can go on from there. It returns true if the next step is soon.
func (a *Applier) visitWorkload(ctx context.Context, record *autoscalingv1alpha1.AppliedResources, k string) (bool, error) {
	entry := record.Workloads[k]
	if a.timing.idles(&entry, a.now()) {
		return false, nil
	}
	w, err := a.load(ctx, record.Namespace, k, &entry)
	if err != nil {
		return false, err
	}
	m := a.memory(record.Namespace+"/"+k, entry.Change)
	if a.Drains != nil {
		if err := a.Drains.Spare(ctx, func(drained map[string]bool) error { m.drained = drained; return nil }); err != nil {
			return false, err
		}
	}
	d := step(a.timing, state{
		now: a.now(), entry: entry, workload: w, memory: m, paused: record.Paused, problem: a.problem(record.Namespace), slot: a.slot(record.Namespace), limits: a.Limits,
		onlyRunning: a.onlyRunning(),
	})
	if !equality.Semantic.DeepEqual(entry, d.entry) {
		if entry.Phase != d.entry.Phase {
			a.Log.Info("A change goes on", "namespace", record.Namespace, "workload", k, "change", entry.Change,
				"from", entry.Phase, "to", d.entry.Phase, "reason", d.entry.Reason, "message", d.entry.Message)
		}
		record.Workloads[k] = d.entry
		if d.undone {
			undone.WithLabelValues(d.entry.Reason).Inc()
			record.UndoneAt = append(record.UndoneAt, metav1.NewTime(a.now()))
			record.UndoneAt = record.UndoneAt[max(0, len(record.UndoneAt)-keepUndone):]
			a.undone[record.Namespace] = record.UndoneAt
		}
		if err := a.save(ctx, record); err != nil {
			return false, err
		}
		a.count(record)
	}
	if d.undone {
		a.pauseAfterUndoing(ctx)
	}
	return d.soon || working(d.entry.Phase), a.write(ctx, record.Namespace, k, &d.entry, d.pods, m)
}

// Holds reports whether pods of a workload get other values than those in its template.
func (a *Applier) Holds(ctx context.Context, namespace, kind, name string) (bool, error) {
	if !slices.Contains(a.Namespaces, namespace) {
		return false, nil
	}
	record, err := a.record(ctx, namespace)
	if err != nil {
		return false, err
	}
	e, ok := record.Workloads[key(kind, name)]
	return ok && !record.Stopped && (e.Active || e.StartedAt != nil && !final(e.Phase)), nil
}

func (a *Applier) memory(k, change string) *memory {
	m := a.memories[k]
	if m == nil || m.change != change {
		m = &memory{change: change}
		a.memories[k] = m
	}
	return m
}

// load reads what a step needs.
func (a *Applier) load(ctx context.Context, namespace, k string, e *autoscalingv1alpha1.AppliedWorkload) (*workload, error) {
	kind, name, _ := strings.Cut(k, "/")
	w, err := a.workload(ctx, kind, namespace, name)
	if err != nil || w == nil || string(w.uid) != e.UID {
		return w, err
	}
	if err := a.readPods(ctx, w); err != nil {
		return nil, err
	}
	if w.missing {
		if w.rejectedReason, err = a.readRejected(ctx, w); err != nil {
			// It must not keep the agent from undoing.
			w.rejectedReason = "the agent can't find out why: " + err.Error()
		}
	}
	if e.Phase == autoscalingv1alpha1.AppliedChecking {
		if w.quotas, err = a.readQuotas(ctx, namespace); err != nil {
			return nil, err
		}
		if w.obstacle, err = a.readObstacle(ctx, w, e); err != nil {
			return nil, err
		}
		return w, a.readFailingNodes(ctx, w)
	}
	if e.Phase != autoscalingv1alpha1.AppliedUndoing && (!final(e.Phase) || e.Active && a.onlyRunning()) {
		// What can't be found out must not keep the agent from undoing.
		if w.obstacle, err = a.readObstacle(ctx, w, e); err != nil {
			w.obstacle = &obstacle{reason: reasonUnknown, message: "The agent can't find out if the workload may be changed: " + err.Error()}
		}
	}
	return w, a.readFailingNodes(ctx, w)
}

// pauseAfterUndoing holds up everything after too many changes that did harm. The values
// themselves may be wrong then.
func (a *Applier) pauseAfterUndoing(ctx context.Context) {
	n, since := 0, a.now().Add(-undonePeriod)
	for _, times := range a.undone {
		for _, t := range times {
			if t.After(since) {
				n++
			}
		}
	}
	if n < maxUndone {
		return
	}
	a.Log.Info("Too many changes had to be undone, so all are paused", "undone", n, "period", undonePeriod)
	for _, namespace := range a.Namespaces {
		err := a.modify(ctx, namespace, func(r *autoscalingv1alpha1.AppliedResources) error {
			if !r.Paused {
				r.Paused, r.PausedBy, r.AgentPaused = true, pausedByAgent, true
			}
			return nil
		})
		if err != nil {
			a.Log.Error(err, "Could not pause the changes", "namespace", namespace)
		}
	}
}

// Replaced returns what makes a pod of a workload as that would make it again, as far as that can ask for
// more than the pod does now. It is nil for a pod that none of the records is about.
func Replaced(records []autoscalingv1alpha1.AppliedResources) func(kind, name string, p *corev1.Pod) *corev1.Pod {
	entries := map[string]autoscalingv1alpha1.AppliedWorkload{}
	for _, r := range records {
		for k, e := range r.Workloads {
			if e.Phase == autoscalingv1alpha1.AppliedSuperseded && e.Live == 0 {
				continue // All its pods have what the workload has now.
			}
			if r.Stopped {
				e = *e.DeepCopy()
				deactivate(&e)
			}
			entries[r.Namespace+"/"+k] = e
		}
	}
	return func(kind, name string, p *corev1.Pod) *corev1.Pod {
		e, ok := entries[p.Namespace+"/"+key(kind, name)]
		if !ok {
			return nil
		}
		p = &corev1.Pod{ObjectMeta: p.ObjectMeta, Spec: *p.Spec.DeepCopy()}
		for i := range p.Spec.Containers {
			c := &p.Spec.Containers[i]
			change, ok := e.Containers[c.Name]
			if !ok {
				continue
			}
			asks := []values{change.Template, *cmp.Or(change.NewPods, &change.Template)}
			if !final(e.Phase) && e.Phase != autoscalingv1alpha1.AppliedUndoing {
				asks = append(asks, change.To) // New pods can get that before the node is empty.
			}
			for _, v := range asks {
				for resource, q := range requirements(v).Requests {
					if have := c.Resources.Requests[resource]; have.Cmp(q) < 0 {
						if c.Resources.Requests == nil {
							c.Resources.Requests = corev1.ResourceList{}
						}
						c.Resources.Requests[resource] = q
					}
				}
			}
		}
		return p
	}
}
