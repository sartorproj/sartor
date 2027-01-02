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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/types/known/timestamppb"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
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

// Limits of what a server can ask for.
const (
	MaxPerDay         = 20
	MinReadyTimeout   = time.Minute
	MaxReadyTimeout   = time.Hour
	MinRemovalTimeout = 5 * time.Minute
	MaxRemovalTimeout = 2 * time.Hour
	// MaxPods is how many pods can be evicted from a node.
	MaxPods = 250

	maxClockDifference = 5 * time.Minute
	maxStartBefore     = 24 * time.Hour
	maxMessage         = 500
)

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$`) // It becomes the value of a label.

// check finds what is wrong with a message, whatever the cluster is like.
func (d *Drainer) check(m *agentv1.StartDrain, now time.Time) error {
	ready, removal := m.GetReadyTimeout().AsDuration(), m.GetRemovalTimeout().AsDuration()
	switch {
	case !idPattern.MatchString(m.GetDrain()):
		return errors.New("the drain has no valid id")
	case m.GetNode() == "" || m.GetNodeUid() == "" || m.GetDigest() == "":
		return errors.New("the drain has no node or no digest")
	case m.GetSentAt().CheckValid() != nil || m.GetStartBefore().CheckValid() != nil || m.GetSettledAt().CheckValid() != nil:
		return errors.New("the drain has no valid times")
	case now.Sub(m.GetSentAt().AsTime()).Abs() > maxClockDifference:
		return errors.New("the message is too old, or a clock is wrong")
	case !now.Before(m.GetStartBefore().AsTime()):
		return errors.New("the time in which the drain had to begin is over")
	case m.GetStartBefore().AsTime().Sub(now) > maxStartBefore+maxClockDifference:
		return errors.New("a drain has to begin within 24 hours")
	case m.GetMaxPerDay() < 1 || m.GetMaxPerDay() > MaxPerDay:
		return errors.New("the number of nodes per day isn't valid")
	case ready < d.timing.ready || ready > MaxReadyTimeout || removal < d.timing.removal || removal > MaxRemovalTimeout:
		return errors.New("the timeouts aren't valid")
	}
	return nil
}

func cut(text string) string {
	r := []rune(text)
	if len(r) <= maxMessage {
		return text
	}
	return string(r[:maxMessage-3]) + "..."
}

var phases = map[Phase]agentv1.DrainPhase{
	Checking: agentv1.DrainPhase_DRAIN_PHASE_CHECKING, Cordoning: agentv1.DrainPhase_DRAIN_PHASE_CORDONING,
	Evicting: agentv1.DrainPhase_DRAIN_PHASE_EVICTING, Waiting: agentv1.DrainPhase_DRAIN_PHASE_WAITING,
	RollingBack: agentv1.DrainPhase_DRAIN_PHASE_ROLLING_BACK, Ended: agentv1.DrainPhase_DRAIN_PHASE_ENDED,
}

var results = map[Result]agentv1.DrainResult{
	Removed: agentv1.DrainResult_DRAIN_RESULT_REMOVED, NotStarted: agentv1.DrainResult_DRAIN_RESULT_NOT_STARTED,
	RolledBack: agentv1.DrainResult_DRAIN_RESULT_ROLLED_BACK, Left: agentv1.DrainResult_DRAIN_RESULT_LEFT,
}

var reasons = map[Reason]agentv1.DrainReason{
	Changed: agentv1.DrainReason_DRAIN_REASON_CHANGED, Blocked: agentv1.DrainReason_DRAIN_REASON_BLOCKED,
	NotReady: agentv1.DrainReason_DRAIN_REASON_NOT_READY, NotRemoved: agentv1.DrainReason_DRAIN_REASON_NOT_REMOVED,
	Stopped: agentv1.DrainReason_DRAIN_REASON_STOPPED, Restarted: agentv1.DrainReason_DRAIN_REASON_RESTARTED,
	Disconnected: agentv1.DrainReason_DRAIN_REASON_DISCONNECTED, TakenOver: agentv1.DrainReason_DRAIN_REASON_TAKEN_OVER,
	Failed: agentv1.DrainReason_DRAIN_REASON_FAILED,
}

var podStates = map[PodState]agentv1.DrainedPodState{
	PodWaiting: agentv1.DrainedPodState_DRAINED_POD_STATE_WAITING, PodEvicting: agentv1.DrainedPodState_DRAINED_POD_STATE_EVICTING,
	PodGone: agentv1.DrainedPodState_DRAINED_POD_STATE_GONE, PodReady: agentv1.DrainedPodState_DRAINED_POD_STATE_READY,
}

func of[K comparable, V comparable](names map[K]V, v V) K {
	for k, o := range names {
		if o == v {
			return k
		}
	}
	return *new(K)
}

// RecordOf returns the drain in a message.
func RecordOf(m *agentv1.Drain) Record {
	r := Record{
		Drain: m.GetDrain(), Node: m.GetNode(), NodeUID: m.GetNodeUid(), Digest: m.GetDigest(), Message: m.GetMessage(),
		Phase: of(phases, m.GetPhase()), Result: of(results, m.GetResult()), Reason: of(reasons, m.GetReason()),
		StartedAt: m.GetStartedAt().AsTime(), UpdatedAt: m.GetUpdatedAt().AsTime(), CordonedAt: optional(m.GetCordonedAt()), EndedAt: optional(m.GetEndedAt()),
	}
	for _, p := range m.GetPods() {
		r.Pods = append(r.Pods, Pod{Namespace: p.GetNamespace(), Name: p.GetName(), UID: p.GetUid(), State: of(podStates, p.GetState())})
	}
	return r
}

func optional(t *timestamppb.Timestamp) *time.Time {
	if t == nil {
		return nil
	}
	at := t.AsTime()
	return &at
}

// Proto returns the message about the drain.
func (r *Record) Proto() *agentv1.Drain {
	stamp := func(t *time.Time) *timestamppb.Timestamp {
		if t == nil {
			return nil
		}
		return timestamppb.New(*t)
	}
	m := &agentv1.Drain{
		Drain: r.Drain, Node: r.Node, NodeUid: r.NodeUID, Digest: r.Digest, Phase: phases[r.Phase], Result: results[r.Result], Reason: reasons[r.Reason],
		Message: r.Message, StartedAt: timestamppb.New(r.StartedAt), CordonedAt: stamp(r.CordonedAt), UpdatedAt: timestamppb.New(r.UpdatedAt), EndedAt: stamp(r.EndedAt),
	}
	for _, p := range r.Pods {
		m.Pods = append(m.Pods, &agentv1.DrainedPod{Namespace: p.Namespace, Name: p.Name, Uid: p.UID, State: podStates[p.State]})
	}
	return m
}

func (s *state) report() *agentv1.DrainReport {
	r := &agentv1.DrainReport{}
	if s.Active != nil {
		r.Drains = append(r.Drains, s.Active.Proto())
	}
	for i := range s.Results {
		r.Drains = append(r.Drains, s.Results[i].Proto())
	}
	return r
}

// pausedSince returns when pods last didn't get ready, or the zero time.
func (s *state) pausedSince() time.Time {
	var last time.Time
	for _, r := range s.Results {
		if r.Reason == NotReady && r.EndedAt != nil && r.EndedAt.After(last) {
			last = *r.EndedAt
		}
	}
	return last
}

// cordonedSince counts the nodes that were cordoned after a time.
func (s *state) cordonedSince(t time.Time) int {
	n := 0
	for _, r := range s.Results {
		if r.CordonedAt != nil && r.CordonedAt.After(t) {
			n++
		}
	}
	return n
}

func (s *state) knows(drain string) bool {
	return s.Active != nil && s.Active.Drain == drain || slices.ContainsFunc(s.Results, func(r Record) bool { return r.Drain == drain })
}

func messageOf(b string, err error) string {
	if err == nil {
		return cut(b)
	}
	return cut(cmp.Or(b, "It failed") + ": " + err.Error())
}

var (
	ended = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sartor_agent_drains_total", Help: "Drains of nodes that ended.",
	}, []string{"result", "reason"})
	evictions = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sartor_agent_drain_evictions_total", Help: "Pods that Kubernetes has evicted for a drain.",
	})
)

func init() { metrics.Registry.MustRegister(ended, evictions) }
