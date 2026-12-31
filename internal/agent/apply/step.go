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
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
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
	missing: 2 * time.Minute, healthy: time.Hour, keep: 7 * 24 * time.Hour,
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
	// slot is true when another change can begin.
	slot bool
}

// podWrite is a change of one running pod. The record is written before.
type podWrite struct {
	pod  *corev1.Pod
	next map[string]values
	// back is true for a change that is taken back.
	back bool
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
	x.run()
	return x.decision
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

func (s *stepper) run() {
	e := &s.decision.entry
	if final(e.Phase) && !e.Active {
		return
	}
	if s.workload == nil || string(s.workload.uid) != e.UID {
		s.supersede(reasonWorkloadGone, "The workload doesn't exist any more.")
		return
	}
	for name, c := range e.Containers {
		if v, ok := s.workload.effective(name); !ok || !equal(v, c.Template) {
			s.supersede(reasonTemplate, fmt.Sprintf("The workload has other values for the container %s now.", name))
			return
		}
	}
	switch e.Phase {
	case autoscalingv1alpha1.AppliedChecking:
		s.checking()
	case autoscalingv1alpha1.AppliedUndoing:
		s.undoing()
	case autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWaiting, autoscalingv1alpha1.AppliedWatching:
		s.forward()
	default:
		if g := s.worse(true); g != nil {
			s.undo(g)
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
	e.Notices = nil
	s.set(autoscalingv1alpha1.AppliedSuperseded, reason, message)
}

// fail leaves everything as it is. New pods still get what they got before.
func (s *stepper) fail(reason, message string) {
	s.set(autoscalingv1alpha1.AppliedFailed, reason, message)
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
	o := s.obstacle()
	switch {
	case o != nil && o.final:
		s.fail(o.reason, o.message)
	case o != nil:
		s.set(e.Phase, o.reason, o.message)
	case s.paused:
		s.set(e.Phase, reasonPaused, "Changes are paused.")
	case !s.slot:
		s.set(e.Phase, reasonBusy, "Other changes are made first.")
	default:
		e.PodRevision = s.workload.revision()
		if e.StartedAt == nil {
			now := metav1.NewTime(s.now)
			e.StartedAt = &now
		}
		s.set(autoscalingv1alpha1.AppliedFirst, "", "")
	}
}

func (s *stepper) obstacle() *obstacle {
	w := s.workload
	if w.obstacle != nil {
		return w.obstacle
	}
	if o := s.outsideRange(); o != nil {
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
	if less, _ := lowers(s.decision.entry.Containers); less {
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
	for name := range s.decision.entry.Containers {
		if !seen[name] {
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

// outsideRange compares the values with the LimitRanges, which would reject new pods.
func (s *stepper) outsideRange() *obstacle {
	for name, c := range s.decision.entry.Containers {
		to := requirements(c.To)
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
	live  int
	busy  bool
	notes notes
}

// forward gives running pods the values, and watches them.
func (s *stepper) forward() {
	e := &s.decision.entry
	if e.Phase == autoscalingv1alpha1.AppliedFirst && (s.workload.rolling || s.workload.revision() != e.PodRevision) {
		s.set(autoscalingv1alpha1.AppliedChecking, reasonRollout, "A new version of the workload is being rolled out.")
		return
	}
	if name := s.changedByOthers(); name != "" {
		s.fail(reasonOthers, fmt.Sprintf(
			"Somebody else has changed the resources of the pod %s. Sartor leaves all running pods as they are.", name))
		return
	}
	if g := s.worse(false); g != nil {
		s.undo(g)
		return
	}
	p := s.progress()
	s.soon = p.busy || len(p.can) > 0
	e.Wanted, e.Live, e.Notices = max(s.workload.wanted, 0), int32(p.live), p.notes.list()
	if s.paused {
		s.set(e.Phase, reasonPaused, "Changes are paused.")
		return
	}
	s.set(e.Phase, "", "")
	if len(s.decision.pods) > 0 {
		return // Something has to be taken back first.
	}
	if e.Phase == autoscalingv1alpha1.AppliedFirst {
		s.first(&p)
		return
	}
	if len(p.can) > 0 {
		if !p.busy && s.now.Sub(e.Since.Time) >= s.batch {
			n := min(max((int(s.workload.wanted)+3)/4, 1), maxBatch, len(p.can))
			s.decision.pods, e.Since = p.can[:n], metav1.NewTime(s.now)
		}
		return
	}
	if p.busy {
		return
	}
	all := p.live == len(s.workload.pods) && p.live >= int(s.workload.wanted)
	switch {
	case e.Phase == autoscalingv1alpha1.AppliedWatching:
		if s.now.Sub(e.RolledOutAt.Time) >= s.watch {
			s.set(autoscalingv1alpha1.AppliedDone, "", "")
		}
	case all:
		now := metav1.NewTime(s.now)
		e.RolledOutAt = &now
		s.set(autoscalingv1alpha1.AppliedWatching, "", "")
	default:
		s.set(autoscalingv1alpha1.AppliedWaiting, "", "")
	}
}

// first changes one pod, and lets new ones have the values when that went well.
func (s *stepper) first(p *progress) {
	e := &s.decision.entry
	switch {
	case p.busy:
	case len(p.tried) > 0:
		at, _ := resizedAt(p.tried[0])
		if s.now.Sub(latest(at, e.Since.Time)) >= s.timing.first {
			s.activate()
		}
	case s.now.Sub(e.StartedAt.Time) >= s.firstMost && len(p.can) > 0:
		s.fail(reasonFirstPodUnclear, "No pod lasted long enough to see how it does with the values.")
	case len(p.can) > 0:
		s.decision.pods = p.can[:1]
	default:
		s.activate() // No running pod can be changed, so there is nothing to try.
	}
}

func (s *stepper) activate() {
	e := &s.decision.entry
	now := metav1.NewTime(s.now)
	e.Active, e.ActiveAt = true, &now
	for name, c := range e.Containers {
		c.NewPods = c.To.DeepCopy()
		e.Containers[name] = c
	}
	s.set(autoscalingv1alpha1.AppliedBatches, "", "")
}

func (s *stepper) progress() progress {
	var out progress
	less, _ := lowers(s.decision.entry.Containers)
	goals := s.goals()
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		own, _ := resizedAt(p)
		mine := !own.IsZero() && s.got(p)
		if mine {
			out.tried = append(out.tried, p)
		}
		next, reasons := plan(p, goals)
		is, since := resizing(p)
		switch {
		case !mine || is == resizeDone:
			if is == resizeDone && len(next) == 0 && len(reasons) == 0 {
				out.live++
				continue
			}
		case is == resizeImpossible, is == resizeDeferred && s.now.Sub(since) >= s.deferred, is == resizeFailed && s.now.Sub(since) >= s.unready:
			s.takeBack(p)
			reasons, next = append(reasons, reasonNoRoom), nil
		case is == resizeGoing && s.now.Sub(own) >= s.starting:
			reasons, next = append(reasons, reasonNoAnswer), nil
		default:
			out.busy, next = true, nil
		}
		if b, ok := s.memory.blocked[p.UID]; ok && s.now.Before(b.until) && len(next) > 0 {
			out.notes.add(b.reason, b.message, p.Name)
			next = nil
		}
		for _, r := range reasons {
			out.notes.add(r, "", p.Name)
		}
		if len(next) > 0 && (ready(p) || !less) {
			out.can = append(out.can, podWrite{pod: p, next: next})
		}
	}
	return out
}

// takeBack asks for what the pod has, so that a change doesn't happen later.
func (s *stepper) takeBack(p *corev1.Pod) {
	if back := actual(p, s.decision.entry.Containers); len(back) > 0 {
		s.decision.pods = append(s.decision.pods, podWrite{pod: p, next: back, back: true})
	}
	s.memory.block(p, reasonNoRoom, "", s.now.Add(s.timing.blocked))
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
		case len(next) > 0 && blocked && b.reason == reasonRefused && s.now.Before(b.until):
			n.add(reasonRefused, b.message, p.Name)
		case len(next) > 0:
			can = append(can, podWrite{pod: p, next: next})
		case is == resizeGoing && s.now.Sub(latest(e.Since.Time, own)) < s.starting:
			busy = true
		case is != resizeDone || !reached(p, goals):
			n.add(reasonUndoRestart, "", p.Name)
		default:
			live++
		}
	}
	e.Wanted, e.Live, e.Notices = max(s.workload.wanted, 0), int32(live), n.list()
	s.decision.pods = can[:min(len(can), maxBatch)]
	if len(can) == 0 && !busy {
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

// signal is a sign that a change did harm.
type signal struct {
	reason, message string
	// rejected is true when new pods can't start with the values.
	rejected bool
}

// undo takes a change back that nobody asked it to. Running pods only get more by it.
func (s *stepper) undo(g *signal) {
	takeBack(&s.decision.entry, true, g.rejected)
	s.set(autoscalingv1alpha1.AppliedUndoing, g.reason, g.message)
	s.undone = true
}

// takeBack changes the values of an entry to those from before. New pods get what the
// workload has if a person asked for it, or if they can't start with anything else.
func takeBack(e *autoscalingv1alpha1.AppliedWorkload, onlyMore, inactive bool) {
	differs := false
	for name, c := range e.Containers {
		c.Earlier = remember(c.Earlier, c.From, c.To)
		if onlyMore {
			c.To = more(c.To, c.From)
		} else {
			c.To = c.Template
		}
		if e.ActiveAt != nil {
			c.NewPods = c.To.DeepCopy()
		}
		differs = differs || c.NewPods != nil && !equal(*c.NewPods, c.Template)
		e.Containers[name] = c
	}
	e.OnlyMore, e.Notices = onlyMore, nil
	if !onlyMore || inactive || !differs {
		deactivate(e)
	}
}

// worse looks for signs that the change did harm, in pods that have its values. Without
// anything taken away, only pods that can't be created count. When a change is over,
// only memory counts that ran out.
func (s *stepper) worse(over bool) *signal {
	e := &s.decision.entry
	less, lessMemory := lowers(e.Containers)
	if over && !lessMemory {
		return nil
	}
	if !over && e.Active && e.ActiveAt != nil {
		if g := s.rejection(); g != nil {
			return g
		}
	}
	if !less {
		return nil
	}
	for i := range s.workload.pods {
		p := &s.workload.pods[i]
		own, _ := resizedAt(p)
		made := p.Annotations[AnnotationChange] == e.Change
		since := own
		if made {
			since = latest(own, p.CreationTimestamp.Time)
		}
		if since.IsZero() || !s.got(p) {
			continue
		}
		if g := s.podWorse(p, since, made && own.IsZero(), over); g != nil {
			return g
		}
	}
	return nil
}

// podWorse looks at one pod. created is true when it had the values from the start.
func (s *stepper) podWorse(p *corev1.Pod, since time.Time, created, over bool) *signal {
	old := podRevision(p) == s.decision.entry.PodRevision
	for _, c := range p.Status.ContainerStatuses {
		change, ok := s.decision.entry.Containers[c.Name]
		t := terminated(&c)
		if !ok || t == nil || t.FinishedAt.Time.Before(since) {
			continue
		}
		if t.Reason == "OOMKilled" && (!over || memoryOf(change.To).lower(memoryOf(change.From))) {
			return &signal{reason: reasonOOM, message: fmt.Sprintf("The container %s of the pod %s ran out of memory.", c.Name, p.Name)}
		}
		if !over && old && (!created || c.RestartCount >= restartsMost) {
			return &signal{reason: reasonRestarts, message: fmt.Sprintf("The container %s of the pod %s was restarted.", c.Name, p.Name)}
		}
	}
	if over || !old || s.workload.failing[p.Spec.NodeName] {
		return nil
	}
	if is, at := resizing(p); is == resizeFailed && s.now.Sub(at) >= s.unready {
		return &signal{reason: reasonResizeError, message: fmt.Sprintf("The node can't change the resources of the pod %s.", p.Name)}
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
		return &signal{reason: reasonNotReady, message: fmt.Sprintf("The pod %s isn't ready.", p.Name)}
	}
	return nil
}

// rejection looks for pods that can't start with the values.
func (s *stepper) rejection() *signal {
	w, at := s.workload, s.decision.entry.ActiveAt.Time
	if !w.rejected.IsZero() && s.now.Sub(latest(w.rejected, at)) >= s.timing.missing {
		return &signal{rejected: true, reason: reasonRejected, message: "Kubernetes doesn't create new pods: " + w.rejectedReason}
	}
	switch {
	case !w.missing:
		s.memory.missing = time.Time{}
	case s.memory.missing.IsZero():
		s.memory.missing = s.now
	case s.now.Sub(s.memory.missing) >= s.timing.missing:
		return &signal{rejected: true, reason: reasonRejected,
			message: fmt.Sprintf("There are fewer pods than the %d there should be, and Kubernetes doesn't create new ones.", w.wanted)}
	}
	if !raises(s.decision.entry.Containers) {
		return nil
	}
	for i := range w.pods {
		p := &w.pods[i]
		c := condition(p, corev1.PodScheduled)
		if p.Annotations[AnnotationChange] == s.decision.entry.Change && p.Spec.NodeName == "" && c != nil &&
			c.Reason == corev1.PodReasonUnschedulable && s.now.Sub(p.CreationTimestamp.Time) >= s.starting {
			return &signal{rejected: true, reason: reasonUnschedulable, message: fmt.Sprintf("No node has room for the pod %s.", p.Name)}
		}
	}
	return nil
}

// notes collects the pods that don't have the values, by reason.
type notes struct {
	all []autoscalingv1alpha1.AppliedNotice
}

const reasonUndoRestart = "UndoNeedsRestart"

var noteTexts = map[string]string{
	reasonNextPod:      "Less memory comes with the next new pod, because taking it from a running one can end it.",
	reasonNeedsRestart: "These values can't be changed without a restart. They come with the next new pod.",
	reasonNoRoom:       "The node has no room for more. The values come with the next new pod, or when there is room.",
	reasonNoAnswer:     "The node hasn't made the change yet.",
	reasonNotRunning:   "The pod isn't running, so it can't be changed.",
	reasonOthers:       "Somebody else has changed the resources of the pod, so Sartor leaves it as it is.",
	reasonUndoRestart:  "The pod can't get back all it had while it runs. It gets it when it is restarted.",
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

func (n *notes) list() []autoscalingv1alpha1.AppliedNotice {
	slices.SortFunc(n.all, func(a, b autoscalingv1alpha1.AppliedNotice) int { return cmp.Compare(a.Reason, b.Reason) })
	return n.all
}
