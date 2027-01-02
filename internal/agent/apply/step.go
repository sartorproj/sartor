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

package apply

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/podvalues"
)

// The reasons why a change is in its phase.
const (
	reasonPaused          = "Paused"
	reasonExpired         = "Expired"
	reasonWorkloadGone    = "WorkloadGone"
	reasonTemplate        = "TemplateChanged"
	reasonRollout         = "Rollout"
	reasonNoPods          = "NoPods"
	reasonNotHealthy      = "NotHealthy"
	reasonOtherValues     = "OtherValues"
	reasonQuota           = "Quota"
	reasonLimitRange      = "LimitRange"
	reasonLimits          = "AgentLimits"
	reasonBusy            = "OtherChanges"
	reasonPersonUndo      = "UndoneByPerson"
	reasonServerUndo      = "UndoneByServer"
	reasonOOM             = "OOMKilled"
	reasonRestarts        = "Restarts"
	reasonNotReady        = "NotReady"
	reasonResizeError     = "ResizeError"
	reasonRejected        = "PodsRejected"
	reasonUnschedulable   = "PodsUnschedulable"
	reasonFirstPodUnclear = "NoPodStayed"
	reasonNeedsNewPods    = "NeedsNewPods"
	reasonIncomplete      = "Incomplete"
)

// timing is how long the steps take.
type timing struct {
	// first is how long the first pod is watched, and firstMost how long it can take to
	// find one that stays.
	first, firstMost time.Duration
	// batch is the time between two groups of pods.
	batch time.Duration
	// watch is how long all pods are watched.
	watch time.Duration
	// deferred is how long the kubelet has to find room.
	deferred time.Duration
	// blocked is after how long a pod is tried again.
	blocked time.Duration
	// unready is how long a pod can be not ready, and starting how long a new one.
	unready, starting time.Duration
	// stuck is how long a change that nobody watches waits for pods that can't get it.
	stuck time.Duration
	// missing is how long there can be too few pods.
	missing time.Duration
	// healthy is how long pods must have been without a problem.
	healthy time.Duration
	// keep is how long a change that has no effect any more stays in the record.
	keep time.Duration
	// busy, idle and check are how often changes that go on, others, and the policy are
	// looked at.
	busy, idle, check time.Duration
}

var defaultTiming = timing{
	first: 10 * time.Minute, firstMost: time.Hour, batch: 2 * time.Minute, watch: 72 * time.Hour,
	deferred: 10 * time.Second, blocked: 30 * time.Minute, unready: 2 * time.Minute, starting: 10 * time.Minute,
	stuck: 24 * time.Hour, missing: 2 * time.Minute, healthy: time.Hour, keep: 7 * 24 * time.Hour,
	busy: 5 * time.Second, idle: 30 * time.Second, check: time.Minute,
}

const (
	maxBatch     = 20
	maxNotePods  = 10
	restartsMost = 2
)

// memory is what the agent knows about a change besides the record. Nothing is lost
// without it but some time.
type memory struct {
	change string
	// missing is since when there are too few pods.
	missing time.Time
	blocked map[types.UID]block
	// drained are the nodes that this agent empties now.
	drained map[string]bool
	// spared is when a change last waited for that before its first pod.
	spared time.Time
	// batch is when pods of a change that is over got its values last.
	batch time.Time
	// shown is since when a pod is first seen running with all values that a running pod can get.
	shown map[types.UID]time.Time
	// triedLate is true when a pod was already asked after the hour of the trial went by.
	triedLate bool
}

// block is why a pod isn't tried again until some time.
type block struct {
	reason, message string
	until           time.Time
}

// state is everything a step depends on.
type state struct {
	now   time.Time
	entry autoscalingv1alpha1.AppliedWorkload
	// workload is nil when there is none any more.
	workload *workload
	memory   *memory
	paused   bool
	// problem is why nothing may go on, although nobody has paused it.
	problem *autoscalingv1alpha1.AppliedNotice
	// slot is true when another change can begin.
	slot bool
	// limits are what the agent allows. They can be other ones than when it got the change.
	limits podvalues.Limits
	// onlyRunning is true when new pods come with what the workload has.
	onlyRunning bool
}

// podWrite is a change of one running pod. The record is written before.
type podWrite struct {
	pod  *corev1.Pod
	next map[string]values
	// back is true for a change that is taken back.
	back bool
	// promised is true for a new pod that only gets what new pods get.
	promised bool
}

// decision is what a step wants. undone is true when it takes a change back that nobody
// asked it to.
type decision struct {
	entry  autoscalingv1alpha1.AppliedWorkload
	pods   []podWrite
	undone bool
	// soon is true when the kubelet is busy with a pod.
	soon bool
}

// stepper makes one step of one change. It changes nothing itself.
type stepper struct {
	timing
	state
	decision
}

func step(t timing, s state) decision {
	x := &stepper{timing: t, state: s, decision: decision{entry: *s.entry.DeepCopy()}}
	x.accountHeld()
	x.run()
	return x.decision
}

// accountHeld notes how long a begun change may not go on, so that it doesn't count towards its
// hour. A rollout does count: one that never ends would keep the change forever.
func (s *stepper) accountHeld() {
	e := &s.decision.entry
	if s.workload == nil || e.StartedAt == nil || final(e.Phase) {
		return
	}
	if s.held() != nil || e.Phase == autoscalingv1alpha1.AppliedChecking && e.Reason == reasonBusy {
		hold(e, s.now)
	} else if e.HeldSince != nil {
		e.HeldSeconds += int64(s.now.Sub(e.HeldSince.Time).Seconds())
		e.HeldSince = nil
	}
}

func hold(e *autoscalingv1alpha1.AppliedWorkload, now time.Time) {
	if e.HeldSince == nil {
		at := metav1.NewTime(now)
		e.HeldSince = &at
	}
}

// trialElapsed is how long a begun change has had to find a pod that does well, without held time.
func (s *stepper) trialElapsed(e *autoscalingv1alpha1.AppliedWorkload) time.Duration {
	if e.StartedAt == nil {
		return 0
	}
	held := time.Duration(e.HeldSeconds) * time.Second
	if e.HeldSince != nil {
		held += s.now.Sub(e.HeldSince.Time)
	}
	return max(s.now.Sub(e.StartedAt.Time)-held, 0)
}

func final(p autoscalingv1alpha1.AppliedPhase) bool {
	switch p {
	case autoscalingv1alpha1.AppliedDone, autoscalingv1alpha1.AppliedUndone, autoscalingv1alpha1.AppliedFailed, autoscalingv1alpha1.AppliedSuperseded:
		return true
	}
	return false
}

// working reports whether a change is between two states that can stay.
func working(p autoscalingv1alpha1.AppliedPhase) bool {
	switch p {
	case autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedUndoing:
		return true
	}
	return false
}

// idles reports whether no pod can have the values of a change any more, so that nobody has
// to look at it.
func (t *timing) idles(e *autoscalingv1alpha1.AppliedWorkload, now time.Time) bool {
	switch {
	case !final(e.Phase) || e.Active:
		return false
	case e.Phase == autoscalingv1alpha1.AppliedSuperseded:
		return e.Live == 0
	case e.Phase == autoscalingv1alpha1.AppliedFailed:
		return e.StartedAt == nil || now.Sub(e.Since.Time) >= t.watch
	}
	return true
}

func (s *stepper) run() {
	e := &s.decision.entry
	if s.idles(e, s.now) {
		return
	}
	if s.workload == nil || string(s.workload.uid) != e.UID {
		s.supersede(reasonWorkloadGone, "The workload doesn't exist any more.")
		return
	}
	if e.Phase == autoscalingv1alpha1.AppliedSuperseded {
		s.replaced()
		return
	}
	if s.workload.podResources() {
		s.supersede(reasonTemplate, "The workload has resources for the whole pod now.")
		return
	}
	for name, c := range e.Containers {
		if v, ok := s.workload.effective(name); !ok || !equal(v, c.Template) {
			s.supersede(reasonTemplate, fmt.Sprintf("The workload has other values for the container %s now.", name))
			return
		}
	}
	s.noteRan()
	g := s.worse()
	if g != nil {
		s.undo(g)
	}
	if s.onlyRunning && e.Active && (e.Phase == autoscalingv1alpha1.AppliedUndoing || e.Phase == autoscalingv1alpha1.AppliedUndone) {
		deactivate(e) // New pods have what the workload has without that.
	}
	if g != nil {
		return
	}
	switch e.Phase {
	case autoscalingv1alpha1.AppliedChecking:
		s.checking()
	case autoscalingv1alpha1.AppliedUndoing:
		s.undoing()
	case autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWaiting, autoscalingv1alpha1.AppliedWatching:
		s.forward()
	case autoscalingv1alpha1.AppliedDone, autoscalingv1alpha1.AppliedFailed:
		if e.ActiveAt != nil && e.TriedAt == nil {
			s.prove(&progress{full: s.fullPods(s.goals())})
		}
		if s.onlyRunning && e.Active {
			s.upkeep()
		}
	}
}

func (s *stepper) set(phase autoscalingv1alpha1.AppliedPhase, reason, message string) {
	e := &s.decision.entry
	if e.Phase != phase {
		e.Phase, e.Since = phase, metav1.NewTime(s.now)
	}
	e.Reason, e.Message = reason, message
}

// supersede stops new pods from getting other values than those of the workload.
func (s *stepper) supersede(reason, message string) {
	e := &s.decision.entry
	deactivate(e)
	e.Notices, e.Wanted, e.Live = nil, 0, s.left()
	s.set(autoscalingv1alpha1.AppliedSuperseded, reason, message)
}

// left counts the pods that still have values of Sartor and not those of the workload.
func (s *stepper) left() (n int32) {
	if s.workload == nil || string(s.workload.uid) != s.decision.entry.UID {
		return 0
	}
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		if s.changedAt(p).IsZero() {
			continue
		}
		have := podValues(p)
		for name := range s.decision.entry.Containers {
			if v, ok := s.workload.effective(name); ok && !equal(have[name], v) {
				n++
				break
			}
		}
	}
	return n
}

// replaced looks after pods with values of a change that is over, until they are replaced.
// When one of them runs out of memory, all of them get what the workload has now.
func (s *stepper) replaced() {
	e := &s.decision.entry
	e.Live = s.left()
	now := containers{}
	for name, c := range e.Containers {
		if v, ok := s.workload.effective(name); ok {
			c.Template = v
			now[name] = c
		}
	}
	if s.workload.podResources() || len(now) == 0 {
		return
	}
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		since := s.changedAt(p)
		if since.IsZero() || s.othersAt(p) {
			continue
		}
		if g := outOfMemory(p, since, now); g != nil {
			e.Containers = now
			s.undo(g)
			return
		}
	}
}

// fail leaves everything as it is. New pods still get what they got before.
func (s *stepper) fail(reason, message string) {
	s.set(autoscalingv1alpha1.AppliedFailed, reason, message)
	if s.decision.entry.Active {
		return
	}
	s.decision.entry.Notices = slices.DeleteFunc(s.decision.entry.Notices, func(n autoscalingv1alpha1.AppliedNotice) bool {
		return n.Reason == reasonNextPod || n.Reason == reasonNeedsRestart // New pods don't get them now.
	})
}

// fullPods are the running pods that have all values of goals and are done resizing.
func (s *stepper) fullPods(goals map[string]values) (out []*corev1.Pod) {
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		if is, _ := resizing(p); p.Status.Phase == corev1.PodRunning && is == resizeDone && reached(p, goals) {
			s.recordShown(p)
			out = append(out, p)
		}
	}
	return out
}

// recordShown notes since when a pod is seen running with the values.
func (s *stepper) recordShown(p *corev1.Pod) {
	if s.memory == nil {
		return
	}
	if s.memory.shown == nil {
		s.memory.shown = map[types.UID]time.Time{}
	}
	if _, ok := s.memory.shown[p.UID]; !ok {
		s.memory.shown[p.UID] = s.now
	}
}

// noteShown records since when a pod that runs with the values is seen, and forgets pods that don't.
func (s *stepper) noteShown(p *corev1.Pod, mine bool, is resize, next map[string]values, goals map[string]values) {
	if s.memory == nil {
		return
	}
	if p.Status.Phase == corev1.PodRunning && is == resizeDone && len(next) == 0 && (mine || reached(p, goals)) {
		s.recordShown(p)
	} else {
		delete(s.memory.shown, p.UID)
	}
}

// shownSince is since when a pod is seen running with the values, if it counts.
func (s *stepper) shownSince(p *corev1.Pod) (time.Time, bool) {
	if s.memory == nil {
		return time.Time{}, false
	}
	at, ok := s.memory.shown[p.UID]
	return at, ok
}

func deactivate(e *autoscalingv1alpha1.AppliedWorkload) {
	e.Active = false
	for name, c := range e.Containers {
		c.NewPods = nil
		e.Containers[name] = c
	}
}

// checking waits until a change can begin.
func (s *stepper) checking() {
	e := &s.decision.entry
	if e.StartedAt == nil && !s.now.Before(e.StartBefore.Time) {
		message := "The change couldn't begin in time."
		if e.Message != "" {
			message += " Last reason: " + e.Message
		}
		s.fail(reasonExpired, message)
		return
	}
	for _, name := range slices.Sorted(maps.Keys(e.Containers)) {
		if err := s.limits.Check(e.Containers[name].From, e.Containers[name].To); err != nil {
			message := fmt.Sprintf("The agent doesn't allow this for the container %s any more: %v", name, err)
			if s.takePending() {
				s.set(e.Phase, reasonLimits, message)
			} else {
				s.fail(reasonLimits, message)
			}
			return
		}
	}
	o := s.obstacle()
	if why := s.workload.needsNewPods(e.Containers); why != "" && s.onlyRunning {
		o = &obstacle{final: true, reason: reasonNeedsNewPods, message: why}
	}
	switch {
	case o != nil && o.final:
		if s.takePending() {
			s.set(e.Phase, o.reason, o.message)
		} else {
			s.fail(o.reason, o.message)
		}
	case o != nil && s.held() == nil && s.trialOver(e):
		if s.takePending() {
			s.set(e.Phase, o.reason, o.message)
		} else {
			s.fail(reasonIncomplete, noneTried(e, o.message))
		}
	case o != nil:
		s.set(e.Phase, o.reason, o.message)
	case s.held() != nil:
		s.set(e.Phase, s.held().reason, s.held().message)
	case !s.slot:
		s.set(e.Phase, reasonBusy, "Other changes are made first.")
	default:
		e.PodRevision = s.workload.revision()
		if e.StartedAt == nil {
			now := metav1.NewTime(s.now)
			e.StartedAt, e.Untried = &now, true
		}
		s.set(autoscalingv1alpha1.AppliedFirst, "", "")
	}
}

// takePending takes back requests that are still pending on pods this change asked, so that a
// change that ends in Checking doesn't leave one behind. It reports whether it took one back.
func (s *stepper) takePending() bool {
	if s.memory == nil {
		return false
	}
	took := false
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		if own, _ := resizedAt(p); own.IsZero() {
			continue
		}
		is, _ := resizing(p)
		if is != resizeDone && s.memory.drained[p.Spec.NodeName] {
			took = true // It waits until the pod is gone, or its node isn't emptied any more.
			continue
		}
		if b, known := s.memory.blocked[p.UID]; known && s.now.Before(b.until) {
			continue
		}
		if is != resizeDone {
			reason, message := notDone(p, is)
			s.takeBack(p, reason, message)
			took = true
		}
	}
	return took
}

// held returns why nothing may go on now. What has to be undone still is.
func (s *stepper) held() *obstacle {
	switch {
	case s.paused:
		return &obstacle{reason: reasonPaused, message: "Changes are paused."}
	case s.problem != nil:
		return &obstacle{reason: s.problem.Reason, message: s.problem.Message}
	}
	return s.workload.obstacle
}

func (s *stepper) obstacle() *obstacle {
	w := s.workload
	if w.obstacle != nil {
		return w.obstacle
	}
	if o := s.outsideRange(func(c autoscalingv1alpha1.AppliedContainer) values { return c.To }); o != nil {
		return o
	}
	switch {
	case w.rolling || len(w.pods) > 0 && w.revision() == "":
		return &obstacle{reason: reasonRollout, message: "A new version of the workload is being rolled out."}
	case len(w.pods) == 0:
		return &obstacle{reason: reasonNoPods, message: "The workload has no pods."}
	case !w.rejected.IsZero():
		return &obstacle{reason: reasonRejected, message: "Kubernetes doesn't create all pods of the workload: " + w.rejectedReason}
	}
	if o := s.unexpected(); o != nil {
		return o
	}
	if lowers(s.decision.entry.Containers) {
		if name := s.unhealthy(); name != "" {
			return &obstacle{reason: reasonNotHealthy, message: fmt.Sprintf(
				"The pod %s isn't ready, or a container in it was restarted in the last %s.", name, s.healthy)}
		}
	}
	return s.quota()
}

// unexpected makes sure that running pods have what the approval says.
func (s *stepper) unexpected() *obstacle {
	seen := map[string]bool{}
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		have := podValues(p)
		for name, c := range s.decision.entry.Containers {
			v, ok := have[name]
			if !ok || !known(c, v) {
				return &obstacle{final: true, reason: reasonOtherValues,
					message: fmt.Sprintf("The container %s of the pod %s has other values than expected: %s.", name, p.Name, text(v))}
			}
			seen[name] = seen[name] || equal(v, c.From) || equal(v, c.To)
		}
	}
	for name, c := range s.decision.entry.Containers {
		// The change before can still wait for the first new pod.
		if !seen[name] && (c.NewPods == nil || !equal(*c.NewPods, c.From)) {
			return &obstacle{final: true, reason: reasonOtherValues, message: fmt.Sprintf("No pod has the values for the container %s that the change is based on.", name)}
		}
	}
	return nil
}

func (s *stepper) unhealthy() string {
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		if !ready(p) {
			return p.Name
		}
		for _, c := range p.Status.ContainerStatuses {
			if t := terminated(&c); t != nil && s.now.Sub(t.FinishedAt.Time) < s.healthy {
				return p.Name
			}
		}
	}
	return ""
}

func terminated(c *corev1.ContainerStatus) *corev1.ContainerStateTerminated {
	if c.State.Terminated != nil {
		return c.State.Terminated
	}
	return c.LastTerminationState.Terminated
}

// outsideRange compares values with the LimitRanges, which would reject new pods.
func (s *stepper) outsideRange(of func(autoscalingv1alpha1.AppliedContainer) values) *obstacle {
	for name, c := range s.decision.entry.Containers {
		to := requirements(of(c))
		for _, r := range s.workload.ranges {
			for _, l := range r.Spec.Limits {
				if l.Type != corev1.LimitTypeContainer {
					continue
				}
				if what := outside(&l, to); what != "" {
					return &obstacle{final: true, reason: reasonLimitRange,
						message: fmt.Sprintf("The LimitRange %s doesn't allow the %s of the container %s.", r.Name, what, name)}
				}
			}
		}
	}
	return nil
}

func outside(l *corev1.LimitRangeItem, to corev1.ResourceRequirements) string {
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		request, hasRequest := to.Requests[name]
		limit, hasLimit := to.Limits[name]
		if least, ok := l.Min[name]; ok && (!hasRequest || request.Cmp(least) < 0 || hasLimit && limit.Cmp(least) < 0) {
			return string(name)
		}
		if most, ok := l.Max[name]; ok && (!hasLimit || limit.Cmp(most) > 0 || hasRequest && request.Cmp(most) > 0) {
			return string(name)
		}
		if ratio, ok := l.MaxLimitRequestRatio[name]; ok &&
			(!hasRequest || !hasLimit || limit.AsApproximateFloat64() > request.AsApproximateFloat64()*ratio.AsApproximateFloat64()) {
			return string(name)
		}
	}
	return ""
}

// quota makes sure that all pods fit into the quotas with the new values. Otherwise pods
// would be missing later.
func (s *stepper) quota() *obstacle {
	more := map[corev1.ResourceName]float64{}
	add := func(p pair, from pair, names ...corev1.ResourceName) {
		d := number(p.request) - number(from.request)
		more[names[0]] += d
		more[names[1]] += d
		more[names[2]] += number(p.limit) - number(from.limit)
	}
	count := max(int(s.workload.wanted), len(s.workload.pods))
	for i := range count {
		have := map[string]values{}
		if i < len(s.workload.pods) {
			have = podValues(&s.workload.pods[i])
		}
		for name, c := range s.decision.entry.Containers {
			v := have[name] // Nothing for a pod that doesn't exist yet.
			add(cpuOf(c.To), cpuOf(v), corev1.ResourceCPU, corev1.ResourceRequestsCPU, corev1.ResourceLimitsCPU)
			add(memoryOf(c.To), memoryOf(v), corev1.ResourceMemory, corev1.ResourceRequestsMemory, corev1.ResourceLimitsMemory)
		}
	}
	for _, q := range s.workload.quotas {
		for name, hard := range q.Status.Hard {
			used := q.Status.Used[name]
			if d := more[name]; d > 0 && used.AsApproximateFloat64()+d > hard.AsApproximateFloat64() {
				return &obstacle{reason: reasonQuota, message: fmt.Sprintf("The ResourceQuota %s has no room for the %s of all pods.", q.Name, name)}
			}
		}
	}
	return nil
}

func number(q *resource.Quantity) float64 {
	if q == nil {
		return 0
	}
	return q.AsApproximateFloat64()
}

func (s *stepper) goals() map[string]values {
	out := map[string]values{}
	for name, c := range s.decision.entry.Containers {
		out[name] = c.To
	}
	return out
}

// progress is where the pods are on the way to the values.
type progress struct {
	// can are the pods that can be changed now.
	can []podWrite
	// tried are pods that the agent has changed.
	tried []*corev1.Pod
	// full are pods that have all values.
	full []*corev1.Pod
	live int
	busy bool
	// drained is true when pods have to wait because a node is being emptied.
	drained bool
	// coming says which pod is missing or isn't ready yet, so that it can perhaps be changed soon.
	coming string
	// open is true when a pod is missing, or isn't ready and could perhaps get the values later.
	open bool
	// unasked is true when a pod can be asked now and hasn't been tried before.
	unasked bool
	notes   notes
	// before are the reasons of pods that can be tried again.
	before notes
}

// forward gives running pods the values, and watches them.
func (s *stepper) forward() {
	e := &s.decision.entry
	if e.Phase == autoscalingv1alpha1.AppliedFirst && (s.workload.rolling || s.workload.revision() != e.PodRevision) {
		s.set(autoscalingv1alpha1.AppliedChecking, reasonRollout, "A new version of the workload is being rolled out.")
		return
	}
	if s.leave() {
		return
	}
	p := s.progress(s.goals())
	s.soon = p.busy || len(p.can) > 0
	e.Wanted, e.Live, e.Notices = max(s.workload.wanted, 0), int32(p.live), p.notes.list()
	defer func() { s.prove(&p) }()
	if h := s.held(); h != nil {
		s.set(e.Phase, h.reason, h.message)
		return
	}
	s.set(e.Phase, "", "")
	if len(s.pods) > 0 {
		return // Something has to be taken back first.
	}
	if s.onlyRunning && s.workload.rolling {
		s.set(e.Phase, reasonRollout, "A new version of the workload is being rolled out.")
		return
	}
	if e.Phase == autoscalingv1alpha1.AppliedFirst {
		s.first(&p)
		return
	}
	if len(p.can) > 0 {
		if !p.busy && s.now.Sub(e.Since.Time) >= s.batch {
			s.pods, e.Since = s.group(p.can), metav1.NewTime(s.now)
		}
		return
	}
	if p.busy {
		return
	}
	all := p.live > 0 && p.live == len(s.workload.pods) && p.live >= int(s.workload.wanted)
	switch {
	case e.Phase == autoscalingv1alpha1.AppliedWatching:
		if s.prove(&p); e.TriedAt != nil && s.now.Sub(e.RolledOutAt.Time) >= s.watch {
			s.set(autoscalingv1alpha1.AppliedDone, "", "")
		}
	case all:
		now := metav1.NewTime(s.now)
		e.RolledOutAt = &now
		s.set(autoscalingv1alpha1.AppliedWatching, "", "")
	case e.Phase == autoscalingv1alpha1.AppliedWaiting && (e.Automatic || s.onlyRunning) && p.notes.stuck() && s.now.Sub(e.ActiveAt.Time) >= s.stuck:
		s.fail(reasonIncomplete, fmt.Sprintf("%d of %d pods have the values. Sartor has stopped waiting for the others. %s", p.live, max(len(s.workload.pods), int(s.workload.wanted)), p.notes.first()))
	default:
		s.set(autoscalingv1alpha1.AppliedWaiting, "", "")
	}
}

// leave ends a change when somebody else changes the pods too.
func (s *stepper) leave() bool {
	name := s.changedByOthers()
	if name == "" {
		return false
	}
	s.fail(reasonOthers, fmt.Sprintf("Somebody else has changed the resources of the pod %s. Sartor leaves all running pods as they are.", name))
	if s.onlyRunning {
		deactivate(&s.decision.entry)
	}
	return true
}

// upkeep gives the values of a change that is over to pods that have started since, when nothing
// else does.
func (s *stepper) upkeep() {
	e := &s.decision.entry
	if s.leave() {
		return
	}
	goals := map[string]values{}
	for name, c := range e.Containers {
		goals[name] = *cmp.Or(c.NewPods, &c.Template)
	}
	p := s.progress(goals)
	if e.Phase == autoscalingv1alpha1.AppliedFailed {
		// It has stopped waiting for those that it has tried.
		p.can = slices.DeleteFunc(p.can, func(w podWrite) bool { own, _ := resizedAt(w.pod); return !own.IsZero() })
	}
	s.soon = p.busy || len(p.can) > 0
	e.Wanted, e.Live, e.Notices = max(s.workload.wanted, 0), int32(p.live), p.notes.list()
	if len(s.pods) > 0 || p.busy || len(p.can) == 0 || s.held() != nil || s.workload.rolling || s.now.Sub(s.memory.batch) < s.batch {
		return
	}
	s.pods, s.memory.batch = s.group(p.can), s.now
}

// group returns the pods that are changed at once.
func (s *stepper) group(can []podWrite) []podWrite {
	return can[:min(max((int(s.workload.wanted)+3)/4, 1), maxBatch, len(can))]
}

// first changes one pod, and lets new ones have the values when that went well.
func (s *stepper) first(p *progress) {
	e := &s.decision.entry
	over := s.trialOver(e)
	switch {
	case p.busy:
	case len(p.tried) > 0:
		waited := slices.DeleteFunc(slices.Clone(p.tried), func(pod *corev1.Pod) bool {
			at, ok := s.shownSince(pod)
			return !ok || s.now.Sub(at) < s.timing.first
		})
		switch {
		case slices.ContainsFunc(waited, ready):
			s.activate()
		case over && len(waited) > 0:
			s.fail(reasonNotReady, fmt.Sprintf("The pod %s has the values, but isn't ready. New pods don't get them.", waited[0].Name))
		}
	case over && len(p.can) > 0 && (p.notes.stuck() || e.Untried && p.before.stuck()):
		s.untried(p)
	case over && len(p.can) > 0 && (!e.Untried || len(s.memory.blocked) > 0):
		s.fail(reasonFirstPodUnclear, "No pod lasted long enough to see how it does with the values.")
	case over && len(p.can) > 0 && s.memory != nil && s.memory.triedLate:
		s.untried(p)
	case len(p.can) > 0:
		if over && s.memory != nil {
			s.memory.triedLate = true
		}
		s.pods = []podWrite{s.pick(p)}
		e.AskedPod = string(s.pods[0].pod.UID)
	case !s.onlyRunning && !p.drained && p.coming == "" && len(p.notes.all) > 0 && !p.notes.stuck():
		s.activate() // A running pod can never get these values, so there is nothing to try.
	case over:
		s.untried(p)
	}
}

// pick returns a pod that can be tried now, preferring one that hasn't been tried before and is ready.
func (s *stepper) pick(p *progress) podWrite {
	for _, wantReady := range []bool{true, false} {
		for _, c := range p.can {
			if _, seen := s.memory.blocked[c.pod.UID]; !seen && (!wantReady || ready(c.pod)) {
				return c
			}
		}
	}
	for _, c := range p.can {
		if ready(c.pod) {
			return c
		}
	}
	return p.can[0]
}

// untried ends a change that no pod could try.
func (s *stepper) untried(p *progress) {
	all := notes{all: slices.Concat(p.notes.all, p.before.all)}
	reason := reasonIncomplete
	// Only when every pod has been asked is it known that a resize isn't possible. While an
	// unasked pod can still be tried, Sartor doesn't know that, so there is no pull request for it.
	if s.decision.entry.Untried && !p.open && !p.unasked && all.onlyNotPossible() {
		reason = autoscalingv1alpha1.AppliedResizeNotPossible
	}
	s.fail(reason, noneTried(&s.decision.entry, cmp.Or(all.cause(), p.coming, all.first(), "The change couldn't be tried in time.")))
}

// noneTried begins a message about a change that, unless the entry says otherwise, no pod tried.
func noneTried(e *autoscalingv1alpha1.AppliedWorkload, cause string) string {
	if e.Untried {
		return autoscalingv1alpha1.AppliedNoneTried + cause
	}
	return cause
}

// prove notes when a pod of this change has run with all values for long enough. A pod that
// another change let new pods have the values is not one of this change.
func (s *stepper) prove(p *progress) {
	e := &s.decision.entry
	if e.TriedAt != nil || e.ActiveAt == nil {
		return
	}
	for _, pod := range p.full {
		if ready(pod) && pod.Status.Phase == corev1.PodRunning {
			if at, ok := s.shownSince(pod); ok && s.now.Sub(at) >= s.timing.first {
				now := metav1.NewTime(s.now)
				e.TriedAt, e.Untried = &now, false
				return
			}
		}
	}
}

func (s *stepper) activate() {
	e := &s.decision.entry
	now := metav1.NewTime(s.now)
	e.Active, e.ActiveAt, e.EarlierChange = true, &now, ""
	for name, c := range e.Containers {
		c.NewPods = c.To.DeepCopy()
		e.Containers[name] = c
	}
	s.set(autoscalingv1alpha1.AppliedBatches, "", "")
}

func (s *stepper) progress(goals map[string]values) progress {
	var out progress
	s.checkAskedGone()
	if have := len(s.workload.pods); have < int(s.workload.wanted) {
		out.coming, out.open = fmt.Sprintf("The workload has %d of %d pods.", have, s.workload.wanted), true
	}
	less := lowers(s.decision.entry.Containers)
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		own, _ := resizedAt(p)
		mine := !own.IsZero() && s.got(p)
		next, reasons := plan(p, goals)
		is, since := resizing(p)
		if mine && is == resizeDone && len(next) == 0 {
			out.tried = append(out.tried, p)
			s.decision.entry.Untried, s.decision.entry.AskedPod = false, ""
		}
		s.noteShown(p, mine, is, next, goals)
		if s.onDrainedNode(p, is, next) {
			out.drained = true
			out.notes.add(reasonDrained, "", p.Name)
			continue
		}
		b, known := s.memory.blocked[p.UID]
		blocked := known && s.now.Before(b.until)
		switch {
		case !mine || is == resizeDone:
			s.clearAsked(p, mine, known, b)
			if is == resizeDone && len(next) == 0 && len(reasons) == 0 {
				out.live++
				out.full = append(out.full, p)
				s.noteCreated(p)
				continue
			}
		case is == resizeImpossible, is == resizeDeferred && s.now.Sub(since) >= s.deferred, is == resizeFailed && s.now.Sub(since) >= s.unready:
			next = nil
			if blocked && b.reason == reasonRefused {
				b = block{reason: reasonStays}
			} else {
				b.reason, b.message = notDone(p, is)
				s.takeBack(p, b.reason, b.message)
			}
			out.notes.add(b.reason, b.message, p.Name)
		case is == resizeGoing && s.now.Sub(own) >= s.starting:
			reasons, next = append(reasons, reasonNoAnswer), nil
			if !blocked {
				s.takeBack(p, reasonNoAnswer, "")
			}
		default:
			out.busy, next = true, nil
		}
		if known && len(next) > 0 {
			next = out.hold(b, blocked, p.Name, next)
		}
		out.notes.addAll(reasons, p.Name)
		s.classifyPod(&out, p, next, reasons, b, known, less)
	}
	s.spare(&out)
	return out
}

func (s *stepper) classifyPod(out *progress, p *corev1.Pod, next map[string]values, reasons []string, b block, known, less bool) {
	switch {
	case s.sparedByDrain(p, next):
		out.drained = true
		out.notes.add(reasonDrained, "", p.Name)
	case len(next) > 0 && (ready(p) || !less):
		out.can = append(out.can, podWrite{pod: p, next: next, promised: s.promised(p)})
		out.unasked = out.unasked || !known
	case !ready(p):
		out.coming = fmt.Sprintf("The pod %s isn't ready.", p.Name)
		out.open = out.open || !anyNotPossible(append(reasons, b.reason))
	}
}

// spare remembers until when a change had to wait for a drain. The notice is in the record, so that an
// agent that has started since gives it time too.
func (s *stepper) spare(p *progress) {
	told := s.memory.spared.IsZero() && slices.ContainsFunc(s.decision.entry.Notices, func(n autoscalingv1alpha1.AppliedNotice) bool { return n.Reason == reasonDrained })
	if p.drained || told {
		s.memory.spared = s.now
	}
}

func (s *stepper) trialOver(e *autoscalingv1alpha1.AppliedWorkload) bool {
	if e.StartedAt == nil || s.trialElapsed(e) < s.firstMost {
		return false
	}
	return s.memory == nil || s.now.Sub(s.memory.spared) >= s.firstMost
}

func (s *stepper) onDrainedNode(p *corev1.Pod, is resize, next map[string]values) bool {
	return s.memory.drained[p.Spec.NodeName] && (is != resizeDone || len(next) > 0)
}

func (s *stepper) sparedByDrain(p *corev1.Pod, next map[string]values) bool {
	return len(next) > 0 && len(s.memory.drained) > 0 && !s.promised(p) && grows(p, next)
}

// promised reports whether a pod is new and only waits for what new pods get. The plan of a drain has
// made room for that.
func (s *stepper) promised(p *corev1.Pod) bool {
	return s.onlyRunning && s.decision.entry.Active && s.changedAt(p).IsZero()
}

// grows reports whether a pod would ask for more.
func grows(p *corev1.Pod, next map[string]values) bool {
	have := podValues(p)
	for name, v := range next {
		before := requirements(have[name]).Requests
		for name, q := range requirements(v).Requests {
			if was := before[name]; q.Cmp(was) > 0 {
				return true
			}
		}
	}
	return false
}

// noteRan clears Untried when a pod is known to have the values, in every phase. Checking never
// asks progress(), so without this a rollout right after the ask would hide that a pod ran.
func (s *stepper) noteRan() {
	s.checkAskedGone()
	e := &s.decision.entry
	if !e.Untried {
		return
	}
	goals := s.goals()
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		own, _ := resizedAt(p)
		if own.IsZero() || !s.got(p) {
			if s.memory != nil {
				b, known := s.memory.blocked[p.UID]
				s.clearAsked(p, false, known, b)
			}
			continue
		}
		if is, _ := resizing(p); is == resizeDone && reached(p, goals) {
			e.Untried = false
			if e.AskedPod == string(p.UID) {
				e.AskedPod = ""
			}
			return
		}
	}
}

func (s *stepper) checkAskedGone() {
	if asked := s.decision.entry.AskedPod; asked != "" &&
		!slices.ContainsFunc(s.workload.pods, func(p corev1.Pod) bool { return string(p.UID) == asked }) {
		s.decision.entry.Untried, s.decision.entry.AskedPod = false, ""
	}
}

func (s *stepper) clearAsked(p *corev1.Pod, mine, known bool, b block) {
	if !mine && s.decision.entry.AskedPod == string(p.UID) && (!known || b.reason != reasonResizeAskFailed) {
		s.decision.entry.AskedPod = ""
	}
}

func (s *stepper) noteCreated(p *corev1.Pod) {
	if p.Annotations[AnnotationChange] == s.decision.entry.Change {
		s.decision.entry.Untried = false
	}
}

// hold notes why a pod couldn't get the values. It returns what it still can get now.
func (p *progress) hold(b block, blocked bool, pod string, next map[string]values) map[string]values {
	if blocked {
		p.notes.add(b.reason, b.message, pod)
		return nil
	}
	p.before.add(b.reason, b.message, pod)
	return next
}

// notPossible are the reasons of nodes and of Kubernetes against a change of a running pod. Others, like
// a node that doesn't answer, can be over the next time.
var notPossible = map[string]bool{
	reasonNoRoom: true, reasonInfeasible: true, reasonResizeError: true, reasonStays: true, reasonRefused: true,
	reasonOldNode: true, reasonNodesHidden: true,
}

func anyNotPossible(reasons []string) bool {
	return slices.ContainsFunc(reasons, func(r string) bool { return notPossible[r] })
}

// notDone returns why the kubelet hasn't made a change.
func notDone(p *corev1.Pod, is resize) (reason, message string) {
	switch reason = reasonNoRoom; is {
	case resizeImpossible:
		reason = reasonInfeasible
	case resizeFailed:
		reason = reasonResizeError
	}
	if said := resizeMessage(p); said != "" {
		message = noteTexts[reason] + " It says: " + said
	}
	return reason, message
}

// takeBack asks for what the pod has, so that a change doesn't happen later.
func (s *stepper) takeBack(p *corev1.Pod, reason, message string) {
	if back := actual(p, s.decision.entry.Containers); len(back) > 0 {
		s.pods = append(s.pods, podWrite{pod: p, next: back, back: true})
	}
	s.memory.block(p, reason, message, s.now.Add(s.blocked))
}

func (m *memory) block(p *corev1.Pod, reason, message string, until time.Time) {
	if m.blocked == nil {
		m.blocked = map[types.UID]block{}
	}
	m.blocked[p.UID] = block{reason, message, until}
}

// got reports whether a pod has something that it didn't have before the change.
func (s *stepper) got(p *corev1.Pod) bool {
	have := podValues(p)
	for name, c := range s.decision.entry.Containers {
		v, ok := have[name]
		for _, r := range []func(values) pair{cpuOf, memoryOf} {
			if ok && r(v).equal(r(c.To)) && !r(v).equal(r(c.From)) {
				return true
			}
		}
	}
	return false
}

func (s *stepper) othersAt(p *corev1.Pod) bool {
	_, others := resizedAt(p)
	if at := s.decision.entry.StartedAt; at != nil && !others.IsZero() && !others.Before(at.Truncate(time.Second)) {
		return true
	}
	have := podValues(p)
	for name, c := range s.decision.entry.Containers {
		if v, ok := have[name]; ok && !known(c, v) {
			return true
		}
	}
	return false
}

func (s *stepper) changedByOthers() string {
	for i := range s.workload.pods {
		if p := &s.workload.pods[i]; s.othersAt(p) {
			return p.Name
		}
	}
	return ""
}

// undoing gives running pods back what they had. It goes on in a pause.
func (s *stepper) undoing() {
	e := &s.decision.entry
	var n notes
	var can []podWrite
	live, busy := 0, false
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		if s.othersAt(p) {
			n.add(reasonOthers, "", p.Name)
			continue
		}
		goals := s.goals()
		if e.OnlyMore {
			have := podValues(p)
			for name, c := range e.Containers {
				goals[name] = more(have[name], c.From)
			}
		}
		next, _ := plan(p, goals)
		b, blocked := s.memory.blocked[p.UID]
		is, _ := resizing(p)
		own, _ := resizedAt(p)
		switch {
		case s.memory.drained[p.Spec.NodeName] && (is != resizeDone || len(next) > 0):
			n.add(reasonDrained, "", p.Name)
			busy = true // Until the pod is gone, or its node isn't emptied any more.
		case len(next) > 0 && blocked && b.reason == reasonRefused && s.now.Before(b.until):
			n.add(reasonRefused, b.message, p.Name)
		case len(next) > 0:
			can = append(can, podWrite{pod: p, next: next})
		case (is == resizeGoing || is == resizeDeferred) && s.now.Sub(latest(e.Since.Time, own)) < s.starting:
			busy = true
		case is == resizeDeferred && reached(p, goals):
			n.add(reasonUndoNoRoom, "", p.Name)
		case is != resizeDone || !reached(p, goals):
			n.add(reasonUndoRestart, "", p.Name)
		default:
			live++
		}
	}
	e.Wanted, e.Live, e.Notices = max(s.workload.wanted, 0), int32(live), n.list()
	s.pods = can[:min(len(can), maxBatch)]
	// Without a permission it isn't over: the pods get it once the agent has that again.
	if len(can) == 0 && !busy && (s.problem == nil || int(e.Live) == len(s.workload.pods)) {
		s.set(autoscalingv1alpha1.AppliedUndone, e.Reason, e.Message)
	}
}

func reached(p *corev1.Pod, goals map[string]values) bool {
	for name, v := range podValues(p) {
		if goal, ok := goals[name]; ok && !equal(v, goal) {
			return false
		}
	}
	return true
}

// signal is a sign that values did harm.
type signal struct {
	reason, message string
	// template is true when it takes the values of the workload to end it, because those from
	// before the change aren't better.
	template bool
	// rejected is true when new pods can't start with the values.
	rejected bool
	// full is true when running pods use up what new ones need, so that they have to give it back.
	full bool
}

// undo takes values back that nobody asked it to. Running pods only get more by it, unless they keep
// others from starting.
func (s *stepper) undo(g *signal) {
	e := &s.decision.entry
	again := e.Phase == autoscalingv1alpha1.AppliedUndoing || e.Phase == autoscalingv1alpha1.AppliedUndone
	takeBack(e, !g.full, g.template || g.rejected, g.rejected)
	s.set(autoscalingv1alpha1.AppliedUndoing, g.reason, g.message)
	e.Since = metav1.NewTime(s.now)
	s.undone = !again
}

// takeBack changes the values of an entry to those of the workload, or to those from before
// the change. New pods get what the workload has if a person asked for it, or if they can't
// start with anything else.
func takeBack(e *autoscalingv1alpha1.AppliedWorkload, onlyMore, template, inactive bool) {
	differs := false
	for name, c := range e.Containers {
		c.Earlier = remember(c.Earlier, c.From, c.To)
		to := c.To
		if e.StartedAt == nil {
			to = c.From // Nobody has got the new values.
		}
		if template {
			c.From = c.Template
		}
		if onlyMore {
			c.To = more(to, c.From)
		} else {
			c.To = c.Template
		}
		if c.NewPods != nil {
			c.NewPods = new(more(*c.NewPods, c.From))
			differs = differs || !equal(*c.NewPods, c.Template)
		}
		e.Containers[name] = c
	}
	e.OnlyMore, e.Notices = onlyMore, nil
	if template {
		e.EarlierChange = ""
	}
	if !onlyMore || inactive || !differs {
		deactivate(e)
	}
}

// worse looks for signs that values of Sartor do harm. It doesn't matter which change they
// are from: a later one, or one that didn't work, must not hide what an earlier one did.
func (s *stepper) worse() *signal {
	e := &s.decision.entry
	undo := e.Phase == autoscalingv1alpha1.AppliedUndoing || e.Phase == autoscalingv1alpha1.AppliedUndone
	if e.Active {
		if g := s.rejection(); g != nil {
			return g
		}
	} else if undo {
		return nil // There is nothing left to undo.
	}
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		since := s.changedAt(p)
		if since.IsZero() || s.othersAt(p) {
			continue
		}
		if undo {
			// It has to be from after the undo, and the pod must have what that gave.
			if since = latest(since, e.Since.Add(time.Second)); s.waitsForMore(p) {
				continue
			}
		}
		if g := s.podWorse(p, since); g != nil {
			return g
		}
	}
	return nil
}

// changedAt is since when a pod has values of Sartor, or zero.
func (s *stepper) changedAt(p *corev1.Pod) time.Time {
	own, _ := resizedAt(p)
	if p.Annotations[AnnotationChange] != "" {
		return latest(own, p.CreationTimestamp.Time)
	}
	return own
}

func (s *stepper) waitsForMore(p *corev1.Pod) bool {
	have := podValues(p)
	for name, c := range s.decision.entry.Containers {
		if v, ok := have[name]; ok && c.NewPods != nil && lower(v, *c.NewPods) {
			return true
		}
	}
	return false
}

// outOfMemory looks for a container that ran out of memory with less than its workload has.
// That counts for as long as it has less.
func outOfMemory(p *corev1.Pod, since time.Time, cs containers) *signal {
	have := podValues(p)
	for _, c := range p.Status.ContainerStatuses {
		change, ok := cs[c.Name]
		if t := killed(&c, since); ok && t != nil && t.Reason == reasonOOM && memoryOf(have[c.Name]).lower(memoryOf(change.Template)) {
			return &signal{template: true, reason: reasonOOM, message: ranOut(p, c.Name)}
		}
	}
	return nil
}

func killed(c *corev1.ContainerStatus, since time.Time) *corev1.ContainerStateTerminated {
	if t := terminated(c); t != nil && !t.FinishedAt.Time.Before(since) {
		return t
	}
	return nil
}

func ranOut(p *corev1.Pod, container string) string {
	return fmt.Sprintf("The container %s of the pod %s ran out of memory.", container, p.Name)
}

// blame says whether anything that goes wrong in a pod counts against the values it has.
type blame int

const (
	// nothing means that only memory counts that ran out.
	nothing blame = iota
	// thisChange means that this change took something away a short time ago.
	thisChange
	// earlierChange means that one before did.
	earlierChange
)

func (s *stepper) blame(p *corev1.Pod) blame {
	e := &s.decision.entry
	fresh := e.StartedAt != nil && !final(e.Phase) || e.Phase == autoscalingv1alpha1.AppliedFailed && s.now.Sub(e.Since.Time) < s.watch
	if fresh && lowers(e.Containers) && s.got(p) {
		return thisChange
	}
	if e.EarlierUntil == nil || !s.now.Before(e.EarlierUntil.Time) {
		return nothing
	}
	have := podValues(p)
	for name, c := range e.Containers {
		if v, ok := have[name]; ok && lower(v, c.Template) {
			return earlierChange
		}
	}
	return nothing
}

// podWorse looks at one pod that has had values of Sartor since some time.
func (s *stepper) podWorse(p *corev1.Pod, since time.Time) *signal {
	e := &s.decision.entry
	have, blame := podValues(p), s.blame(p)
	began := e.StartedAt != nil
	for _, c := range p.Status.ContainerStatuses {
		change, ok := e.Containers[c.Name]
		t := killed(&c, since)
		if ok && t != nil && t.Reason == reasonOOM && (blame == thisChange || began && memoryOf(have[c.Name]).lower(memoryOf(change.From))) {
			// The values from before don't help if they have no more memory either.
			memory := memoryOf(have[c.Name])
			return &signal{
				template: !memory.lower(memoryOf(change.From)) && memory.lower(memoryOf(change.Template)),
				reason:   reasonOOM, message: ranOut(p, c.Name),
			}
		}
	}
	if g := outOfMemory(p, since, e.Containers); g != nil {
		return g
	}
	if blame == nothing || podRevision(p) != e.PodRevision {
		return nil
	}
	own, _ := resizedAt(p)
	created := own.IsZero()
	bad := func(reason, message string) *signal {
		return &signal{template: blame == earlierChange, reason: reason, message: message}
	}
	for _, c := range p.Status.ContainerStatuses {
		if _, ok := e.Containers[c.Name]; ok && killed(&c, since) != nil && (!created || c.RestartCount >= restartsMost) {
			return bad(reasonRestarts, fmt.Sprintf("The container %s of the pod %s was restarted.", c.Name, p.Name))
		}
	}
	if s.workload.failing[p.Spec.NodeName] {
		return nil
	}
	// While no pod is known to have the values, the pod doesn't have them then, so there is only
	// the request to take back. That also holds when a rollout took the change back to Checking.
	if is, at := resizing(p); is == resizeFailed && s.now.Sub(at) >= s.unready && !e.Untried {
		return bad(reasonResizeError, fmt.Sprintf("The node can't change the resources of the pod %s.", p.Name))
	}
	c := condition(p, corev1.PodReady)
	if p.Spec.NodeName == "" || c == nil || c.Status == corev1.ConditionTrue {
		return nil
	}
	wait := s.unready
	if created && c.LastTransitionTime.Sub(p.CreationTimestamp.Time) < s.unready {
		wait = s.starting // It hasn't been ready yet.
	}
	if s.now.Sub(latest(since, c.LastTransitionTime.Time)) >= wait {
		return bad(reasonNotReady, fmt.Sprintf("The pod %s isn't ready.", p.Name))
	}
	return nil
}

// otherCauses are in messages about pods that Kubernetes would refuse with any values.
var otherCauses = []string{"failed calling webhook", "error looking up service account"}

// rejection looks for new pods that can't start with the values they get. That can begin at
// any time, for example with a new rule in the namespace.
func (s *stepper) rejection() *signal {
	w, e := s.workload, &s.decision.entry
	if s.onlyRunning && !strings.Contains(w.rejectedReason, "exceeded quota") {
		return nil // New pods come with what the workload has. Only a quota can be full because of the others.
	}
	newPods := func(c autoscalingv1alpha1.AppliedContainer) values { return *cmp.Or(c.NewPods, &c.Template) }
	template := func(c autoscalingv1alpha1.AppliedContainer) values { return c.Template }
	if o := s.outsideRange(newPods); o != nil && s.outsideRange(template) == nil {
		return &signal{rejected: true, reason: o.reason, message: o.message}
	}
	raised := false
	for _, c := range e.Containers {
		raised = raised || lower(c.Template, newPods(c))
	}
	// With less than the workload has, a quota isn't full because of the values. When nothing was
	// refused as far as anybody knows, they are only suspected if they are more.
	other := !raised && (strings.Contains(w.rejectedReason, "exceeded quota") || w.missing && w.rejectedReason == "") ||
		slices.ContainsFunc(otherCauses, func(m string) bool { return strings.Contains(w.rejectedReason, m) })
	since := w.rejected
	if e.ActiveAt != nil {
		since = latest(since, e.ActiveAt.Time)
	}
	if !w.rejected.IsZero() && !other && s.now.Sub(since) >= s.missing {
		return &signal{rejected: true, full: s.onlyRunning, reason: reasonRejected, message: "Kubernetes doesn't create new pods: " + w.rejectedReason}
	}
	switch {
	case !w.missing || other:
		s.memory.missing = time.Time{}
	case s.memory.missing.IsZero():
		s.memory.missing = s.now
	case s.now.Sub(s.memory.missing) >= s.missing:
		message := fmt.Sprintf("There are fewer pods than the %d there should be, and Kubernetes doesn't create new ones", w.wanted)
		if w.rejectedReason != "" {
			message += ": " + w.rejectedReason
		}
		return &signal{rejected: true, full: s.onlyRunning, reason: reasonRejected, message: message}
	}
	for i := range w.pods {
		p := &w.pods[i]
		c := condition(p, corev1.PodScheduled)
		if p.Annotations[AnnotationChange] != "" && p.Spec.NodeName == "" && c != nil && c.Reason == corev1.PodReasonUnschedulable &&
			s.now.Sub(p.CreationTimestamp.Time) >= s.starting && s.asksForMore(p) {
			return &signal{rejected: true, reason: reasonUnschedulable, message: fmt.Sprintf("No node has room for the pod %s.", p.Name)}
		}
	}
	return nil
}

// asksForMore reports whether a pod needs more room than the workload would.
func (s *stepper) asksForMore(p *corev1.Pod) bool {
	have := podValues(p)
	for name, c := range s.decision.entry.Containers {
		v := have[name]
		if lessRequest(c.Template.CPURequest, v.CPURequest) || lessRequest(c.Template.MemoryRequest, v.MemoryRequest) {
			return true
		}
	}
	return false
}

// notes collects the pods that don't have the values, by reason.
type notes struct {
	all []autoscalingv1alpha1.AppliedNotice
}

const (
	reasonUndoRestart = "UndoNeedsRestart"
	reasonUndoNoRoom  = "UndoNeedsRoom"
)

var noteTexts = map[string]string{
	reasonNextPod:         "Less memory comes with the next new pod, because taking it from a running one can end it.",
	reasonNeedsRestart:    "These values can't be changed without a restart. They come with the next new pod.",
	reasonNoRoom:          "The node has no room for more.",
	reasonInfeasible:      "The node can never give the pod the values.",
	reasonNodeGone:        "The node of the pod doesn't exist any more.",
	reasonResizeAskFailed: "The agent couldn't change the pod.",
	reasonRefused:         "Kubernetes refused the values.", reasonResizeError: "The node couldn't change the pod.",
	reasonNoAnswer:    "The node hasn't made the change in time.",
	reasonOldNode:     "The node can't change a running pod.",
	reasonDrained:     "Sartor is emptying a node. Until that is over, the pods there stay as they are, and no other pod gets more, because those from that node need the room.",
	reasonStays:       "The node has no room for more, and Kubernetes doesn't let Sartor withdraw the request. The pod gets the values if there is room later.",
	reasonNotRunning:  "The pod isn't running, so it can't be changed.",
	reasonOthers:      "Somebody else has changed the resources of the pod, so Sartor leaves it as it is.",
	reasonUndoNoRoom:  "The node has no room to give the pod back what it had. The pod gets it when there is room, or when it is replaced.",
	reasonUndoRestart: "The pod can't get back all it had while it runs. It gets it when it is restarted.",
}

func (n *notes) add(reason, message, pod string) {
	i := slices.IndexFunc(n.all, func(x autoscalingv1alpha1.AppliedNotice) bool { return x.Reason == reason })
	if i < 0 {
		i = len(n.all)
		n.all = append(n.all, autoscalingv1alpha1.AppliedNotice{Reason: reason, Message: cmp.Or(message, noteTexts[reason])})
	}
	n.all[i].Count++
	if len(n.all[i].Pods) < maxNotePods {
		n.all[i].Pods = append(n.all[i].Pods, pod)
	}
}

func (n *notes) addAll(reasons []string, pod string) {
	for _, r := range reasons {
		n.add(r, "", pod)
	}
}

func (n *notes) list() []autoscalingv1alpha1.AppliedNotice {
	slices.SortFunc(n.all, func(a, b autoscalingv1alpha1.AppliedNotice) int { return cmp.Compare(a.Reason, b.Reason) })
	return n.all
}

// stuck reports whether pods lack the values for another reason than that they wait for a restart,
// which is how memory is taken away, or for a node that is being emptied.
func (n *notes) stuck() bool {
	return slices.ContainsFunc(n.all, func(x autoscalingv1alpha1.AppliedNotice) bool {
		return x.Reason != reasonNextPod && x.Reason != reasonNeedsRestart && x.Reason != reasonDrained
	})
}

// onlyNotPossible reports whether pods lack the values only because nodes or Kubernetes don't allow it.
func (n *notes) onlyNotPossible() bool {
	return n.stuck() && !slices.ContainsFunc(n.all, func(x autoscalingv1alpha1.AppliedNotice) bool {
		return !notPossible[x.Reason] && x.Reason != reasonNextPod && x.Reason != reasonNeedsRestart
	})
}

// cause returns why pods can't try the values, if it isn't that they wait for a restart.
func (n *notes) cause() string {
	stuck := notes{all: slices.DeleteFunc(slices.Clone(n.all), func(x autoscalingv1alpha1.AppliedNotice) bool {
		return !(&notes{all: []autoscalingv1alpha1.AppliedNotice{x}}).stuck()
	})}
	return stuck.first()
}

// first returns the message about the most pods.
func (n *notes) first() string {
	if len(n.all) == 0 {
		return ""
	}
	return slices.MaxFunc(n.all, func(a, b autoscalingv1alpha1.AppliedNotice) int { return cmp.Compare(a.Count, b.Count) }).Message
}
