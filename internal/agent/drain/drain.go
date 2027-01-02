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

// Package drain empties a node, so that the autoscaler of the cluster removes it. It cordons
// one node at a time and asks Kubernetes to evict its pods one after the other. It never
// deletes a pod or a node.
//
// What it is doing is stored in a Lease in the cluster before it does it. An agent that
// starts and finds a drain there takes it back: it uncordons the node if Sartor has cordoned
// it, and nobody else has touched that since. Pods that were evicted stay where they are.
package drain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agent/apply"
	"github.com/sartorproj/sartor/internal/agent/query"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/nodes"
	"github.com/sartorproj/sartor/internal/nodes/collect"
)

// requestTime is how long one answer of Kubernetes can take.
const requestTime = 15 * time.Second

// Options are what a Drainer needs.
type Options struct {
	// Client has no cache.
	Client client.Client
	// Reader reads the facts for a plan, and has Identify set.
	Reader *collect.Reader
	// Applies is true when this agent also changes the resources of pods.
	Applies    bool
	ClusterUID string
	// Namespace and Name are those of the pod of this agent, which has to stay.
	Namespace, Name string
	// ID is different for every process.
	ID  string
	Log logr.Logger
}

// timing is different in tests.
type timing struct {
	// lease is how long a holder of the Lease can be silent, and renew how often it writes.
	lease, renew time.Duration
	// look is how often the agent looks for a drain that nobody works on any more.
	look time.Duration
	// poll is how often pods are looked at, and retry how long something that can go away by
	// itself is waited for before the next look.
	poll, retry time.Duration
	// stop is how long a pod has to be gone after its grace period.
	stop time.Duration
	// disconnected is after how long without the server a drain is taken back, because nobody
	// could stop it.
	disconnected time.Duration
	// shutdown is how long taking a drain back can take when the agent stops.
	shutdown time.Duration
	// read is how long reading the cluster for a plan can take.
	read time.Duration
	// ready and removal are the shortest times that a server can ask for.
	ready, removal time.Duration
}

var defaultTiming = timing{
	lease: time.Minute, renew: 10 * time.Second, look: 30 * time.Second, poll: 5 * time.Second, retry: 10 * time.Second, stop: time.Minute,
	disconnected: 2 * time.Minute, shutdown: 20 * time.Second, read: 3 * time.Minute,
	ready: MinReadyTimeout, removal: MinRemovalTimeout,
}

// Drainer drains nodes.
type Drainer struct {
	Options
	timing timing
	lock   *lock

	// reading is held while the cluster is read for a plan, which can take a lot of memory.
	reading chan struct{}
	// beginning is held while a drain is stored that the loop hasn't got yet.
	beginning chan struct{}
	next      chan *run
	// heard is when the last message of the server arrived.
	heard atomic.Int64

	// cordoning is held while a node is cordoned, and while pods are changed.
	cordoning sync.Mutex

	mu sync.Mutex
	// current is the drain that goes on here, or nil.
	current *run
	known   state
	looked  bool
	changed chan struct{}
}

// run is a drain that goes on in this process.
type run struct {
	record         *Record
	ready, removal time.Duration
	startBefore    time.Time
	stopped        chan struct{}
	stop           sync.Once
	stoppedBy      string
	blockedSince   time.Time
	// planned are the pods of the plan by their UID.
	planned map[string]consolidation.DrainPod
	// most is how many ready pods each workload had before one was evicted.
	most map[consolidation.Object]int
}

// New returns a Drainer.
func New(o Options) *Drainer { return newDrainer(o, defaultTiming) }

func newDrainer(o Options, t timing) *Drainer {
	d := &Drainer{
		Options: o, timing: t, lock: &lock{client: o.Client, id: o.ID, duration: t.lease},
		reading: make(chan struct{}, 1), beginning: make(chan struct{}, 1), next: make(chan *run, 1), changed: make(chan struct{}, 1),
	}
	d.Heard()
	return d
}

// Heard says that there is a connection to the server.
func (d *Drainer) Heard() { d.heard.Store(time.Now().UnixNano()) }

func (d *Drainer) disconnected() bool {
	return time.Since(time.Unix(0, d.heard.Load())) > d.timing.disconnected
}

// Changed is readable after the report has changed.
func (d *Drainer) Changed() <-chan struct{} { return d.changed }

// Report returns the drain that goes on and the last ones, or nil before they were read.
func (d *Drainer) Report() *agentv1.DrainReport {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.looked {
		return nil
	}
	return d.known.report()
}

func (d *Drainer) publish(s state) {
	next := state{Results: slices.Clone(s.Results)}
	if s.Active != nil {
		next.Active = s.Active.clone()
	}
	d.mu.Lock()
	same := d.looked && reflect.DeepEqual(next, d.known)
	d.known, d.looked = next, true
	d.mu.Unlock()
	if same {
		return
	}
	select {
	case d.changed <- struct{}{}:
	default:
	}
}

// drains reads the cluster.
func (d *Drainer) drains(ctx context.Context, o consolidation.DrainOptions) (*consolidation.Drains, error) {
	select {
	case d.reading <- struct{}{}:
		defer func() { <-d.reading }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, d.timing.read)
	defer cancel()
	if o.Running == "" {
		owing, err := d.owing(ctx)
		if err != nil {
			return nil, err
		}
		o.General = owing
	}
	reader := *d.Reader
	if d.Applies {
		var records autoscalingv1alpha1.AppliedResourcesList
		if err := d.Client.List(ctx, &records); err != nil {
			return nil, fmt.Errorf("reading what new pods get: %w", err)
		}
		replaced := apply.Replaced(records.Items)
		reader.Replaced = func(p *corev1.Pod) *corev1.Pod {
			_, kind, name := collect.WorkloadOf(p)
			return replaced(kind, name, p)
		}
	}
	snapshot, err := reader.Read(ctx, reader.Check(ctx))
	if err != nil {
		return nil, fmt.Errorf("reading the cluster: %w", err)
	}
	if snapshot == nil {
		return nil, errors.New("the nodes and pods of the cluster can't be read")
	}
	facts, err := nodes.Decode(snapshot.Data)
	if err != nil {
		return nil, err
	}
	o.CollectedAt, o.AgentNamespace, o.AgentName = time.Now(), d.Namespace, d.Name
	return consolidation.NewDrains(facts, o), nil
}

// Run answers a query for a plan.
func (d *Drainer) Run(ctx context.Context, q *agentv1.Query, send func(*agentv1.QueryResult) error) {
	timeout := agentlink.MaxQueryTime
	if t := q.GetTimeout().AsDuration(); t > 0 {
		timeout = min(timeout, t)
	}
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ask := q.GetDrainPlan()
	drains, err := d.drains(limited, consolidation.DrainOptions{RemovalTimeout: ask.GetRemovalTimeout().AsDuration()})
	if ctx.Err() != nil {
		return
	}
	var data []byte
	if err == nil {
		data, err = json.Marshal(drains.Answer(ask.GetNodes(), ask.GetSkip(), ask.GetOnly()))
	}
	if err != nil {
		reason := agentv1.QueryError_QUERY_ERROR_UNREACHABLE
		if limited.Err() != nil {
			reason = agentv1.QueryError_QUERY_ERROR_TIMEOUT
		}
		_ = send(query.Failed(q.GetId(), reason, cut(err.Error())))
		return
	}
	for {
		part := data[:min(len(data), agentlink.QueryChunk)]
		data = data[len(part):]
		last := len(data) == 0
		if err := send(&agentv1.QueryResult{Id: q.GetId(), Status: http.StatusOK, Data: part, Last: last}); err != nil || last {
			return
		}
	}
}

// Begin stores a drain and begins with it.
func (d *Drainer) Begin(ctx context.Context, m *agentv1.StartDrain) error {
	if m.GetClusterUid() != d.ClusterUID {
		return apply.Refuse("the message is for another cluster")
	}
	select {
	case d.beginning <- struct{}{}:
		defer func() { <-d.beginning }()
	case <-time.After(requestTime):
		return errors.New("the agent is ending an earlier drain, try again")
	case <-ctx.Done():
		return ctx.Err()
	}
	now := time.Now().UTC()
	r := &run{
		record: &Record{
			Drain: m.GetDrain(), Node: m.GetNode(), NodeUID: m.GetNodeUid(), Digest: m.GetDigest(), Phase: Checking, StartedAt: now, UpdatedAt: now,
		},
		ready: m.GetReadyTimeout().AsDuration(), removal: m.GetRemovalTimeout().AsDuration(), startBefore: m.GetStartBefore().AsTime(),
		stopped: make(chan struct{}),
	}
	known := false
	errKnown := errors.New("known")
	err := d.lock.acquire(ctx, func(s *state) error {
		if s.knows(r.record.Drain) {
			known = true
			return errKnown
		}
		if err := d.check(m, now); err != nil {
			return apply.Refuse("%w", err)
		}
		switch since := s.pausedSince(); {
		case s.Active != nil:
			return apply.Refuse("the node %s is being drained, and only one of a cluster goes at a time", s.Active.Node)
		case !since.IsZero() && !m.GetSettledAt().AsTime().After(since):
			return apply.Refuse("pods didn't get ready after the last drain: somebody has to save the settings of the cluster again")
		case s.cordonedSince(now.Add(-budgetTime)) >= int(m.GetMaxPerDay()):
			return apply.Refuse("the cluster has reached its number of nodes for 24 hours")
		}
		s.Active = r.record.clone()
		return nil
	})
	switch {
	case known:
		return nil
	case errors.Is(err, errHeld):
		return apply.Refuse("%w, so a drain goes on or has just ended", err)
	case err != nil:
		return err
	}
	d.setCurrent(r)
	d.Heard()
	d.publish(d.lock.last())
	d.next <- r // There is room, because nothing was active.
	return nil
}

// Spare calls fn with the nodes that are being emptied. Until it returns, no other one is cordoned.
func (d *Drainer) Spare(ctx context.Context, fn func(drained map[string]bool) error) error {
	d.cordoning.Lock()
	defer d.cordoning.Unlock()
	list, err := d.labelled(ctx)
	if err != nil {
		return fmt.Errorf("reading which nodes are being emptied: %w", err)
	}
	drained := map[string]bool{}
	for _, n := range list {
		drained[n.Name] = true
	}
	return fn(drained)
}

func (d *Drainer) setCurrent(r *run) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.current = r
}

// Stop ends a drain.
func (d *Drainer) Stop(_ context.Context, m *agentv1.StopDrain) error {
	if m.GetClusterUid() != d.ClusterUID {
		return apply.Refuse("the message is for another cluster")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if r := d.current; r != nil && r.record.Drain == m.GetDrain() {
		r.stop.Do(func() {
			r.stoppedBy = cut(m.GetMessage())
			close(r.stopped)
		})
		return nil
	}
	if d.known.knows(m.GetDrain()) {
		return nil // It has ended, or the next look takes it back.
	}
	return apply.Refuse("the agent doesn't know the drain")
}

// NeedLeaderElection makes sure that one process of an installation drains. The Lease in
// kube-system does that for all installations of the cluster.
func (*Drainer) NeedLeaderElection() bool { return true }

// Start drains, and takes back what an earlier process didn't finish, until ctx is done.
func (d *Drainer) Start(ctx context.Context) error {
	tick := time.NewTicker(d.timing.look)
	defer tick.Stop()
	d.recover(ctx)
	for {
		select {
		case <-ctx.Done():
			select {
			case r := <-d.next:
				d.execute(ctx, r)
			default:
			}
			return nil
		case r := <-d.next:
			d.execute(ctx, r)
		case <-tick.C:
			d.recover(ctx)
		}
	}
}

// recover takes back a drain that nobody works on any more, and every cordon that Sartor has
// made without one.
func (d *Drainer) recover(ctx context.Context) {
	select {
	case d.beginning <- struct{}{}:
		defer func() { <-d.beginning }()
	default:
		return // A drain begins, so there is no other one.
	}
	if len(d.next) > 0 {
		return
	}
	labelled, err := d.labelled(ctx)
	if err != nil {
		d.logError(ctx, err, "Could not look for nodes that Sartor has cordoned")
		return
	}
	_, s, err := d.lock.read(ctx)
	switch {
	case err != nil:
		d.logError(ctx, err, "Could not read what was drained last")
		return
	case s.Active == nil && len(labelled) == 0 && !s.repaired:
		d.publish(*s)
		return
	}
	var active *Record
	if err := d.lock.acquire(ctx, func(s *state) error {
		if s.Active != nil {
			active = s.Active.clone()
		}
		return nil
	}); errors.Is(err, errHeld) {
		d.publish(*s)
		return
	} else if err != nil {
		d.logError(ctx, err, "Could not take over what was drained last")
		return
	}
	if active != nil {
		d.Log.Info("Found a drain that wasn't finished", "drain", active.Drain, "node", active.Node, "phase", active.Phase)
		r := &run{record: active, removal: d.timing.removal, stopped: make(chan struct{})}
		d.resume(ctx, r)
		return // The next look finds other nodes.
	}
	keeping, stop := d.keep(ctx)
	defer stop()
	for i := range labelled {
		n := &labelled[i]
		left, err := d.release(keeping, n)
		if err != nil {
			d.logError(ctx, err, "Could not uncordon a node that Sartor has cordoned", "node", n.Name)
			continue
		}
		d.Log.Info("Found a node that Sartor had cordoned for a drain that isn't known", "node", n.Name, "uncordoned", !left)
	}
	if err := d.lock.finish(ctx, func(*state) {}); err != nil {
		d.logError(ctx, err, "Could not release the Lease")
	}
}

func (d *Drainer) logError(ctx context.Context, err error, message string, values ...any) {
	if ctx.Err() == nil {
		d.Log.Error(err, message, values...)
	}
}

func (d *Drainer) labelled(ctx context.Context) ([]corev1.Node, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	var list corev1.NodeList
	err := d.Client.List(ctx, &list, client.HasLabels{NodeLabel})
	return list.Items, err
}

// keep renews the Lease until stop is called. The context ends when it is lost.
func (d *Drainer) keep(ctx context.Context) (kept context.Context, stop func()) {
	kept, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-kept.Done():
				return
			case <-time.After(d.timing.renew):
			}
			switch err := d.lock.save(kept, func(*state) {}); {
			case errors.Is(err, errLost):
				cancel(errLost)
				return
			case err != nil:
				d.logError(kept, err, "Could not renew the Lease, trying again")
			}
		}
	})
	return kept, func() {
		cancel(context.Canceled)
		wg.Wait()
	}
}

// end is how the work on a drain ended.
type end struct {
	reason  Reason
	message string
	err     error
}

func (d *Drainer) execute(ctx context.Context, r *run) {
	log := d.Log.WithValues("drain", r.record.Drain, "node", r.record.Node)
	log.Info("Beginning with a drain")
	kept, stop := d.keep(ctx)
	e := d.drain(kept, r)
	stop()
	d.finish(ctx, r, e)
}

// resume takes back a drain of another process, except when its node is being removed.
func (d *Drainer) resume(ctx context.Context, r *run) {
	e := &end{reason: Restarted, message: "The agent stopped or lost its connection to Kubernetes while it drained the node."}
	if r.record.Phase == RollingBack {
		e.reason, e.message = r.record.Reason, r.record.Message
	}
	if r.record.Phase == Waiting {
		d.setCurrent(r)
		kept, stop := d.keep(ctx)
		if n, err := d.node(kept, r.record.Node, r.record.NodeUID); err == nil && n != nil && consolidation.Leaving(n) {
			e = d.wait(kept, r)
		}
		stop()
	}
	d.finish(ctx, r, e)
}

// store writes the drain into the Lease, and has to work before the next step.
func (d *Drainer) store(ctx context.Context, r *run, change func(*Record)) error {
	next := r.record.clone()
	change(next)
	next.UpdatedAt = time.Now().UTC()
	if err := d.lock.save(ctx, func(s *state) { s.Active = next.clone() }); err != nil {
		return err
	}
	r.record = next
	d.publish(d.lock.last())
	return nil
}

// finish takes a drain back, or writes down that its node is gone. It goes on until that
// worked, because nobody else would uncordon the node.
func (d *Drainer) finish(ctx context.Context, r *run, e *end) {
	log := d.Log.WithValues("drain", r.record.Drain, "node", r.record.Node)
	defer func() {
		d.mu.Lock()
		if d.current == r { // The next one may have begun.
			d.current = nil
		}
		d.mu.Unlock()
	}()
	if e != nil && e.err != nil {
		log.Error(e.err, "A drain ended with an error", "reason", e.reason)
	}
	attempt := func(ctx context.Context) (done bool) {
		kept, stop := d.keep(ctx)
		defer stop()
		wait := d.timing.poll / 5
		for {
			err := d.takeBack(kept, r, e)
			switch {
			case err == nil:
				log.Info("A drain ended", "result", r.record.Result, "reason", r.record.Reason, "message", r.record.Message)
				return true
			case errors.Is(err, errLost), errors.Is(context.Cause(kept), errLost):
				log.Info("Another agent has taken over the drain")
				return true
			case !apierrors.IsConflict(err):
				d.logError(ctx, err, "Could not end a drain, trying again")
				wait = min(2*wait, d.timing.look)
			}
			select {
			case <-kept.Done():
				return errors.Is(context.Cause(kept), errLost)
			case <-time.After(wait):
			}
		}
	}
	if ctx.Err() == nil && attempt(ctx) {
		return
	}
	last, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.timing.shutdown)
	defer cancel()
	if !attempt(last) {
		log.Info("The agent stops before the drain is taken back. The next one does it")
	}
}

// takeBack does that once. Without an end, the node is gone.
func (d *Drainer) takeBack(ctx context.Context, r *run, e *end) error {
	result := Removed
	if e != nil {
		err := d.store(ctx, r, func(o *Record) { o.Phase, o.Reason, o.Message = RollingBack, e.reason, messageOf(e.message, e.err) })
		if err != nil {
			return err
		}
		n, err := d.node(ctx, r.record.Node, r.record.NodeUID)
		if err != nil {
			return err
		}
		switch {
		case n == nil && r.record.CordonedAt != nil:
			result = Removed
		case n == nil:
			result = NotStarted
		case n.Labels[NodeLabel] == r.record.Drain:
			result = RolledBack
			left, err := d.release(ctx, n)
			if err != nil {
				return err
			}
			if left {
				result = Left
			}
		case r.record.CordonedAt != nil:
			result = Left
		default:
			result = NotStarted
		}
	}
	done := r.record.clone()
	now := time.Now().UTC()
	done.Phase, done.Result, done.UpdatedAt, done.EndedAt = Ended, result, now, &now
	if done.CordonedAt == nil && result != NotStarted {
		done.CordonedAt = &now // The agent didn't get to writing it down.
	}
	if result == Removed && done.Reason != NotReady { // Nothing may begin after that, however fast the node went.
		done.Reason, done.Message = "", ""
	}
	if err := d.lock.finish(ctx, func(s *state) { s.end(done) }); err != nil {
		return err
	}
	r.record = done
	ended.WithLabelValues(string(done.Result), string(done.Reason)).Inc()
	d.publish(d.lock.last())
	return nil
}
