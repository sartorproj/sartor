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
	"slices"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/consolidation"
)

const (
	// LeaseName is the Lease in kube-system that every agent in the cluster uses, also those
	// of other servers. Only its holder drains, and the annotation has what it is doing.
	LeaseName       = "sartor-consolidation"
	stateAnnotation = "sartor.sartorproj.io/drains"

	// keptResults are the drains that are remembered. MaxPerDay is smaller, because the
	// budget counts them.
	keptResults = 25
	keptPods    = 3
	// budgetTime is the time in which a number of nodes can be drained.
	budgetTime = 24 * time.Hour
)

// Phase is how far a drain is.
type Phase string

// The phases of a drain that goes on.
const (
	Checking    Phase = "checking"
	Cordoning   Phase = "cordoning"
	Evicting    Phase = "evicting"
	Waiting     Phase = "waiting"
	RollingBack Phase = "rollingBack"
	Ended       Phase = "ended"
)

// Result is how a drain ended.
type Result string

// The results of a drain. See DrainResult in drain.proto.
const (
	Removed    Result = "removed"
	NotStarted Result = "notStarted"
	RolledBack Result = "rolledBack"
	Left       Result = "left"
)

// Reason is why a drain didn't get to the end.
type Reason string

// The reasons. See DrainReason in drain.proto.
const (
	Changed      Reason = "changed"
	Blocked      Reason = "blocked"
	NotReady     Reason = "notReady"
	NotRemoved   Reason = "notRemoved"
	Stopped      Reason = "stopped"
	Restarted    Reason = "restarted"
	Disconnected Reason = "disconnected"
	TakenOver    Reason = "takenOver"
	Failed       Reason = "failed"
)

// PodState is how far the eviction of a pod is.
type PodState string

// The states of a pod.
const (
	PodWaiting  PodState = "waiting"
	PodEvicting PodState = "evicting"
	PodGone     PodState = "gone"
	PodReady    PodState = "ready"
)

// Pod is one that is evicted.
type Pod struct {
	Namespace string   `json:"namespace"`
	Name      string   `json:"name"`
	UID       string   `json:"uid"`
	State     PodState `json:"state"`
	// Owed is there from before the eviction until the workload has its pods back.
	Owed *Owed `json:"owed,omitempty"`
}

// Owed is how many ready pods a workload had before one of them was evicted.
type Owed struct {
	Workload consolidation.Object `json:"workload"`
	Ready    int                  `json:"ready"`
}

// Record is a drain as it is stored in the cluster, before each thing that is done for it.
type Record struct {
	Drain   string `json:"drain"`
	Node    string `json:"node"`
	NodeUID string `json:"nodeUID"`
	Digest  string `json:"digest"`
	Phase   Phase  `json:"phase"`
	Result  Result `json:"result,omitempty"`
	Reason  Reason `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`

	StartedAt  time.Time  `json:"startedAt"`
	CordonedAt *time.Time `json:"cordonedAt,omitempty"`
	UpdatedAt  time.Time  `json:"updatedAt"`
	EndedAt    *time.Time `json:"endedAt,omitempty"`
	Pods       []Pod      `json:"pods,omitempty"`
}

func (r *Record) clone() *Record {
	c := *r
	c.Pods = slices.Clone(r.Pods)
	return &c
}

// state is the content of the annotation.
type state struct {
	// Active is the drain that goes on, and only the holder of the Lease changes it.
	Active *Record `json:"active,omitempty"`
	// Results are the last drains that ended, the newest first.
	Results []Record `json:"results,omitempty"`

	// repaired is true when what was there couldn't be read.
	repaired bool
}

// end moves the drain that goes on to the results. What the budget counts, and the last one
// after which nothing may start, have to stay.
func (s *state) end(r *Record) {
	s.Active = nil
	s.Results = slices.Insert(s.Results, 0, *r.clone())
	paused, day := s.pausedSince(), r.UpdatedAt.Add(-budgetTime)
	for i := len(s.Results) - 1; i > 0 && len(s.Results) > keptResults; i-- {
		o := &s.Results[i]
		if o.CordonedAt != nil && o.CordonedAt.After(day) || o.Reason == NotReady && o.EndedAt != nil && o.EndedAt.Equal(paused) {
			continue
		}
		s.Results = slices.Delete(s.Results, i, i+1)
	}
	for i := keptPods; i < len(s.Results); i++ {
		s.Results[i].Pods = slices.DeleteFunc(s.Results[i].Pods, func(p Pod) bool { return p.Owed == nil })
	}
}

var (
	// errHeld says that another process works on a drain, or did until a moment ago.
	errHeld = errors.New("another agent holds the Lease " + LeaseName + " in kube-system")
	// errLost says that this process doesn't hold the Lease any more, so it must do nothing.
	errLost = errors.New("another agent has taken the Lease " + LeaseName + " in kube-system")
	errOld  = errors.New("the Lease could not be renewed in time")
)

// lock is the Lease. Its methods can be called at the same time.
type lock struct {
	client client.Client
	id     string
	// duration is how long a holder that is silent is waited for.
	duration time.Duration

	mu sync.Mutex
	// held is true from the first write with our id until the last. state is what the Lease
	// had last, so that it can be written again if somebody deletes the Lease.
	held  bool
	state state
	// renewed is when the last write that worked began.
	renewed time.Time
	// seen is the version of a Lease that another process holds, and since is when it was
	// first seen. Only the clock of this process counts.
	seen  string
	since time.Time
}

func (l *lock) read(ctx context.Context) (*coordinationv1.Lease, *state, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	lease := &coordinationv1.Lease{}
	err := l.client.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceSystem, Name: LeaseName}, lease)
	if apierrors.IsNotFound(err) {
		return nil, &state{}, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading the Lease %s: %w", LeaseName, err)
	}
	s := &state{}
	if text := lease.Annotations[stateAnnotation]; text != "" {
		if json.Unmarshal([]byte(text), s) != nil {
			// Nobody knows what happened, so a person has to look before the next drain.
			now := time.Now().UTC()
			s = &state{repaired: true, Results: []Record{{
				Drain: "unknown", Phase: Ended, Reason: NotReady, Message: "What was drained before couldn't be read.", StartedAt: now, UpdatedAt: now, EndedAt: &now,
			}}}
		}
	}
	return lease, s, nil
}

func holder(l *coordinationv1.Lease) string {
	if l == nil || l.Spec.HolderIdentity == nil {
		return ""
	}
	return *l.Spec.HolderIdentity
}

// acquire takes the Lease if nobody has it, or if its holder is silent for too long, and
// writes what change makes of the state.
func (l *lock) acquire(ctx context.Context, change func(*state) error) error {
	return l.update(ctx, true, func(s *state) (bool, error) { return true, change(s) })
}

// save writes what change makes of the state while this process holds the Lease.
func (l *lock) save(ctx context.Context, change func(*state)) error {
	return l.update(ctx, false, func(s *state) (bool, error) { change(s); return true, nil })
}

// finish does the same and gives the Lease away.
func (l *lock) finish(ctx context.Context, change func(*state)) error {
	return l.update(ctx, false, func(s *state) (bool, error) { change(s); return false, nil })
}

func (l *lock) update(ctx context.Context, take bool, change func(*state) (keep bool, err error)) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !take && !l.held {
		return errLost
	}
	var err error
	for range 5 {
		if err = l.try(ctx, take, change); !apierrors.IsConflict(err) && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	return err
}

func (l *lock) try(ctx context.Context, take bool, change func(*state) (bool, error)) error {
	lease, s, err := l.read(ctx)
	if err != nil {
		return err
	}
	switch by := holder(lease); {
	case lease == nil && l.held:
		*s = state{Active: l.state.Active, Results: slices.Clone(l.state.Results)} // Somebody has deleted it.
	case lease == nil || by == l.id:
	case l.held:
		l.held = false
		return errLost
	case by != "" && !l.silent(lease):
		return errHeld
	case !take:
		l.held = false
		return errLost
	}
	keep, err := change(s)
	if err != nil {
		return err
	}
	text, err := json.Marshal(s)
	if err != nil {
		return err
	}
	create := lease == nil
	if create {
		lease = &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: LeaseName}}
	}
	if lease.Annotations == nil {
		lease.Annotations = map[string]string{}
	}
	lease.Annotations[stateAnnotation] = string(text)
	began := time.Now()
	now, seconds := metav1.NewMicroTime(began), int32(l.duration.Seconds())
	if holder(lease) != l.id {
		transitions := int32(1)
		if t := lease.Spec.LeaseTransitions; t != nil {
			transitions += *t
		}
		lease.Spec.AcquireTime, lease.Spec.LeaseTransitions = &now, &transitions
	}
	lease.Spec.HolderIdentity, lease.Spec.RenewTime, lease.Spec.LeaseDurationSeconds = &l.id, &now, &seconds
	if !keep {
		nobody := ""
		lease.Spec.HolderIdentity = &nobody
	}
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	if create {
		err = l.client.Create(ctx, lease)
	} else {
		err = l.client.Update(ctx, lease)
	}
	if err != nil {
		return err
	}
	l.held, l.state, l.renewed = keep, *s, began
	return nil
}

// last returns the state that was written last.
func (l *lock) last() state {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state
}

// silent reports whether the holder of a Lease hasn't written it for as long as it is good.
func (l *lock) silent(lease *coordinationv1.Lease) bool {
	if lease.ResourceVersion != l.seen {
		l.seen, l.since = lease.ResourceVersion, time.Now()
		return false
	}
	return time.Since(l.since) > l.duration
}

// safe returns a context for something that only the holder may do. It ends before another
// process can think that the holder is gone.
func (l *lock) safe(ctx context.Context) (context.Context, context.CancelFunc, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	until := l.renewed.Add(l.duration * 3 / 4)
	if !l.held || !time.Now().Before(until) {
		return nil, nil, errOld
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	return ctx, cancel, nil
}
