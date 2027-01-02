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
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/podvalues"
)

// sim is a workload with its pods, and does what Kubernetes and the kubelet would do.
type sim struct {
	t      *testing.T
	now    time.Time
	w      *workload
	e      autoscalingv1alpha1.AppliedWorkload
	m      *memory
	paused bool
	busy   bool
	limits podvalues.Limits
	// problem is what the agent has found out about its policy and permissions.
	problem *autoscalingv1alpha1.AppliedNotice
	// full makes the kubelet put off every raise.
	full bool
	// kubelet is what it says about every change instead of making it.
	kubelet *corev1.PodCondition
	// refuse is why no change even gets to the kubelet.
	refuse string
	// onlyRunning is a cluster without the admission policy.
	onlyRunning bool
	next        int
	writes      int
	undone      int
	phases      []autoscalingv1alpha1.AppliedPhase
	// every is the time between two steps.
	every time.Duration
}

func newSim(t *testing.T, pods int, from, to string) *sim {
	t.Helper()
	s := &sim{t: t, every: 5 * time.Second, now: time.Date(2027, 1, 4, 8, 0, 0, 0, time.UTC), m: &memory{}, limits: podvalues.Unlimited}
	s.w = &workload{kind: kindDeployment, namespace: "shop", name: "cart", uid: "u", wanted: int32(pods),
		template: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: resourcesOf(from)}}}}
	s.e = autoscalingv1alpha1.AppliedWorkload{
		UID: "u", Change: "c1", Revision: 1, Phase: autoscalingv1alpha1.AppliedChecking, Since: metav1.NewTime(s.now),
		StartBefore: metav1.NewTime(s.now.Add(24 * time.Hour)),
		Containers:  containers{"app": {Template: parsed(from), From: parsed(from), To: parsed(to)}},
	}
	for range pods {
		s.start("v1")
	}
	s.now = s.now.Add(2 * time.Hour)
	s.settle()
	return s
}

// start makes a pod as the workload does, with the admission policy.
func (s *sim) start(revision string) *corev1.Pod {
	s.next++
	r := *s.w.template.Containers[0].Resources.DeepCopy()
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: fmt.Sprint("cart-", s.next), UID: types.UID(strconv.Itoa(s.next)), CreationTimestamp: metav1.NewTime(s.now), Generation: 1,
		Labels: map[string]string{"pod-template-hash": revision}, Annotations: map[string]string{},
	}}
	if c := s.e.Containers["app"]; !s.onlyRunning && s.e.Active && c.NewPods != nil && equal(valuesOf(r), c.Template) {
		r = requirements(*c.NewPods)
		p.Annotations[AnnotationChange] = s.e.Change
	}
	p.Spec = corev1.PodSpec{NodeName: "n", Containers: []corev1.Container{{Name: "app", Resources: r}}}
	p.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Resources: r.DeepCopy(), AllocatedResources: r.Requests}}}
	s.setReady(&p, true)
	s.w.pods = append(s.w.pods, p)
	return &s.w.pods[len(s.w.pods)-1]
}

func (s *sim) setReady(p *corev1.Pod, ok bool) {
	status := corev1.ConditionFalse
	if ok {
		status = corev1.ConditionTrue
	}
	setCondition(p, corev1.PodCondition{Type: corev1.PodReady, Status: status, LastTransitionTime: metav1.NewTime(s.now)})
}

func setCondition(p *corev1.Pod, c corev1.PodCondition) {
	if old := condition(p, c.Type); old != nil {
		if old.Status != c.Status || old.Reason != c.Reason {
			*old = c
		}
		return
	}
	p.Status.Conditions = append(p.Status.Conditions, c)
}

func dropCondition(p *corev1.Pod, t corev1.PodConditionType) {
	p.Status.Conditions = slices.DeleteFunc(p.Status.Conditions, func(c corev1.PodCondition) bool { return c.Type == t })
}

func (s *sim) restart(p *corev1.Pod, reason string) {
	c := &p.Status.ContainerStatuses[0]
	c.RestartCount++
	c.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: reason, FinishedAt: metav1.NewTime(s.now)}
}

// settle is the kubelet.
func (s *sim) settle() {
	for i := range s.w.pods {
		p := &s.w.pods[i]
		p.Status.ObservedGeneration = p.Generation
		if p.Status.ContainerStatuses[0].Resources == nil {
			continue // This one can't change running pods.
		}
		want, have := valuesOf(p.Spec.Containers[0].Resources), valuesOf(*p.Status.ContainerStatuses[0].Resources)
		if s.kubelet != nil {
			if !equal(want, have) {
				c := *s.kubelet
				c.Status, c.LastTransitionTime = corev1.ConditionTrue, metav1.NewTime(s.now)
				setCondition(p, c)
				continue
			}
			dropCondition(p, corev1.PodResizeInProgress)
		}
		if s.full && (lessRequest(have.CPURequest, want.CPURequest) || lessRequest(have.MemoryRequest, want.MemoryRequest)) {
			setCondition(p, corev1.PodCondition{Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: corev1.PodReasonDeferred, LastTransitionTime: metav1.NewTime(s.now)})
			continue
		}
		dropCondition(p, corev1.PodResizePending)
		p.Status.ContainerStatuses[0].Resources = p.Spec.Containers[0].Resources.DeepCopy()
		p.Status.ContainerStatuses[0].AllocatedResources = p.Spec.Containers[0].Resources.Requests
	}
}

// resizeBy changes a pod like the resize subresource.
func (s *sim) resizeBy(p *corev1.Pod, manager string, v values) {
	p.Spec.Containers[0].Resources = requirements(v)
	p.Generation++
	at := metav1.NewTime(s.now)
	// Whoever writes a field last owns it.
	p.ManagedFields = []metav1.ManagedFieldsEntry{{
		Manager: manager, Subresource: "resize", Time: &at, FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:containers":{"k:{\"name\":\"app\"}":{"f:resources":{}}}}}`),
	}}
}

func (s *sim) step() {
	s.t.Helper()
	d := step(defaultTiming, state{now: s.now, entry: s.e, workload: s.w, memory: s.m, paused: s.paused, problem: s.problem, slot: !s.busy, limits: s.limits, onlyRunning: s.onlyRunning})
	s.check(&d)
	if d.entry.Phase != s.e.Phase {
		s.phases = append(s.phases, d.entry.Phase)
	}
	s.e = d.entry
	if d.undone {
		s.undone++
	}
	for _, w := range d.pods {
		s.writes++
		if s.refuse != "" {
			s.m.block(w.pod, s.refuse, "", s.now.Add(defaultTiming.blocked))
			continue
		}
		s.resizeBy(w.pod, fieldManager, w.next["app"])
	}
}

// check has what must always be true.
func (s *sim) check(d *decision) {
	s.t.Helper()
	e := &d.entry
	for name, c := range e.Containers {
		assert.Equal(s.t, e.Active, c.NewPods != nil, "%s in %s", name, e.Phase)
		assert.LessOrEqual(s.t, len(c.Earlier), maxEarlier)
		if c.NewPods != nil {
			assert.False(s.t, c.NewPods.MemoryLimit != nil && c.NewPods.MemoryRequest.Cmp(*c.NewPods.MemoryLimit) > 0)
		}
	}
	if len(d.pods) > 0 {
		phases := []autoscalingv1alpha1.AppliedPhase{first, batches, waiting, watching, undoing}
		if s.onlyRunning && e.Active {
			phases = append(phases, done, failed)
		}
		if !slices.ContainsFunc(d.pods, func(w podWrite) bool { return !w.back }) {
			phases = append(phases, checking) // Taking a request back is always allowed.
		}
		assert.Contains(s.t, phases, e.Phase)
	}
	if s.onlyRunning {
		assert.False(s.t, e.Active && (e.Phase == undoing || e.Phase == undoneP), "nothing gives new pods these values")
	}
	if s.w == nil {
		assert.Empty(s.t, d.pods)
		return
	}
	assert.LessOrEqual(s.t, len(d.pods), max(maxBatch, len(s.w.pods)))
	for _, w := range d.pods {
		have, next := podValues(w.pod)["app"], w.next["app"]
		assert.False(s.t, equal(have, next), "a write that changes nothing")
		assert.Equal(s.t, qos(w.pod, nil), qos(w.pod, w.next), "another class")
		if !w.back {
			assert.False(s.t, memoryOf(next).lower(memoryOf(have)), "a running pod must never get less memory: %s, then %s", text(have), text(next))
			assert.False(s.t, s.paused && e.Phase != autoscalingv1alpha1.AppliedUndoing, "a write in a pause")
		}
		if e.Phase == autoscalingv1alpha1.AppliedUndoing && e.OnlyMore {
			assert.False(s.t, cpuOf(next).lower(cpuOf(have)), "undoing took something away")
		}
	}
}

// run lets time pass.
func (s *sim) run(d time.Duration) {
	s.t.Helper()
	for end := s.now.Add(d); s.now.Before(end); {
		s.step()
		s.now = s.now.Add(s.every)
		s.settle()
	}
}

func (s *sim) until(phase autoscalingv1alpha1.AppliedPhase) {
	s.t.Helper()
	for range 100_000 {
		if s.e.Phase == phase {
			return
		}
		s.run(5 * time.Second)
	}
	require.Equal(s.t, phase, s.e.Phase, "%s %s", s.e.Reason, s.e.Message)
}

func (s *sim) have() []string {
	out := make([]string, 0, len(s.w.pods))
	for i := range s.w.pods {
		out = append(out, brief(podValues(&s.w.pods[i])["app"]))
	}
	return out
}

func (s *sim) count(v string) int {
	n := 0
	for _, h := range s.have() {
		if equal(parsed(h), parsed(v)) {
			n++
		}
	}
	return n
}

func (s *sim) notices() map[string]int32 {
	out := map[string]int32{}
	for _, n := range s.e.Notices {
		out[n.Reason] = n.Count
	}
	return out
}

// second is another change, on top of the one that is there.
func (s *sim) second(from, to string) {
	s.t.Helper()
	next := autoscalingv1alpha1.AppliedWorkload{
		UID: "u", Change: "c2", Revision: 2, Phase: checking, Since: metav1.NewTime(s.now), StartBefore: metav1.NewTime(s.now.Add(time.Hour)),
		Containers: containers{"app": {Template: valuesOf(s.w.template.Containers[0].Resources), From: parsed(from), To: parsed(to)}},
	}
	require.NoError(s.t, replace(&s.e, &next, defaultTiming.watch))
	s.e, s.m = next, &memory{}
}

// newPod replaces the oldest pod.
func (s *sim) newPod() *corev1.Pod {
	s.w.pods = s.w.pods[1:]
	return s.start("v1")
}

// fresh is what a new pod gets.
func (s *sim) fresh() string {
	p := s.start("v1")
	s.w.pods = s.w.pods[:len(s.w.pods)-1]
	return brief(podValues(p)["app"])
}

const (
	checking   = autoscalingv1alpha1.AppliedChecking
	first      = autoscalingv1alpha1.AppliedFirst
	batches    = autoscalingv1alpha1.AppliedBatches
	waiting    = autoscalingv1alpha1.AppliedWaiting
	watching   = autoscalingv1alpha1.AppliedWatching
	done       = autoscalingv1alpha1.AppliedDone
	undoing    = autoscalingv1alpha1.AppliedUndoing
	undoneP    = autoscalingv1alpha1.AppliedUndone
	failed     = autoscalingv1alpha1.AppliedFailed
	superseded = autoscalingv1alpha1.AppliedSuperseded

	notPossibleP = autoscalingv1alpha1.AppliedResizeNotPossible
)

func TestStep_CPU(t *testing.T) {
	s := newSim(t, 10, "200m//256Mi/256Mi", "120m//256Mi/256Mi")
	began := s.now
	s.until(first)
	s.run(9 * time.Minute)
	assert.Equal(t, 1, s.writes, "one pod is tried first")
	assert.False(t, s.e.Active, "new pods have to wait for it")
	s.until(batches)
	s.run(3 * time.Minute)
	assert.Equal(t, 1+3, s.writes)
	s.until(watching)
	assert.Equal(t, 10, s.count("120m//256Mi/256Mi"))
	assert.Equal(t, 10, s.writes, "each pod is changed once")
	assert.EqualValues(t, 10, s.e.Live)
	assert.Less(t, s.now.Sub(began), 25*time.Minute)
	s.every = time.Minute
	s.until(done)
	assert.Greater(t, s.now.Sub(began), 72*time.Hour)
	assert.Equal(t, []autoscalingv1alpha1.AppliedPhase{first, batches, watching, done}, s.phases)
	assert.Equal(t, 10, s.writes)
}

func TestStep_LessMemoryWaitsForNewPods(t *testing.T) {
	s := newSim(t, 3, "200m//256Mi/256Mi", "120m//160Mi/160Mi")
	s.until(waiting)
	assert.Equal(t, 3, s.count("120m//256Mi/256Mi"), "the cpu doesn't have to wait")
	assert.Equal(t, map[string]int32{reasonNextPod: 3}, s.notices())
	assert.EqualValues(t, 0, s.e.Live)
	s.run(10 * 24 * time.Hour / 100)
	assert.Equal(t, waiting, s.e.Phase)
	for range 3 {
		s.w.pods = s.w.pods[1:]
		s.start("v1")
		s.run(time.Minute)
	}
	assert.Equal(t, watching, s.e.Phase)
	assert.EqualValues(t, 3, s.e.Live)
}

func TestStep_NothingInPlace(t *testing.T) {
	// The class of the pod would change, a limit would go, or the container would restart.
	for name, tt := range map[string]struct {
		from, to string
		policy   []corev1.ContainerResizePolicy
		reason   string
	}{
		"class":       {from: "200m/200m/256Mi/256Mi", to: "150m/200m/256Mi/256Mi", reason: reasonNeedsRestart},
		"restart":     {from: "200m//256Mi/256Mi", to: "150m//256Mi/256Mi", policy: []corev1.ContainerResizePolicy{{ResourceName: "cpu", RestartPolicy: corev1.RestartContainer}}, reason: reasonNeedsRestart},
		"less memory": {from: "200m//256Mi/256Mi", to: "200m//160Mi/160Mi", reason: reasonNextPod},
	} {
		t.Run(name, func(t *testing.T) {
			for _, automatic := range []bool{false, true} {
				s := newSim(t, 2, tt.from, tt.to)
				s.e.Automatic = automatic
				for i := range s.w.pods {
					s.w.pods[i].Spec.Containers[0].ResizePolicy = tt.policy
				}
				s.run(5 * time.Minute)
				assert.Equal(t, waiting, s.e.Phase, "there is nothing to try, so new pods get the values at once")
				assert.True(t, s.e.Active)
				assert.Zero(t, s.writes)
				assert.Equal(t, map[string]int32{tt.reason: 2}, s.notices())
			}
		})
	}
}

// The pod that replaces the first one is tried before new pods get the values,
// for both approved and automatic changes.
func TestStep_FirstPodEvicted(t *testing.T) {
	const git = "200m//256Mi/256Mi"
	for _, automatic := range []bool{false, true} {
		for _, to := range []string{"400m//256Mi/256Mi", "100m//256Mi/256Mi", "400m//128Mi/128Mi"} {
			for _, starts := range []corev1.PodPhase{corev1.PodPending, corev1.PodRunning} {
				evicted := func() (*sim, *corev1.Pod) {
					s := newSim(t, 1, git, to)
					s.e.Automatic = automatic
					s.until(first)
					s.run(time.Minute)
					require.NotEqual(t, []string{git}, s.have())
					p := s.newPod()
					p.Status.Phase = starts
					s.setReady(p, false)
					return s, p
				}
				s, p := evicted()
				if starts == corev1.PodPending || lowers(s.e.Containers) {
					s.run(20 * time.Minute)
					assert.Equal(t, first, s.e.Phase)
					assert.Equal(t, []string{git}, s.have())
				}
				assert.False(t, s.e.Active)
				p.Status.Phase = corev1.PodRunning
				s.setReady(p, true)
				s.run(time.Minute)
				assert.NotEqual(t, []string{git}, s.have())
				assert.False(t, s.e.Active)
				s.until(batches)
				assert.True(t, s.e.Active)

				if starts == corev1.PodPending || lowers(s.e.Containers) {
					s, _ = evicted()
					s.until(failed) // It doesn't wait forever.
					assert.False(t, s.e.Active)
					assert.Nil(t, s.e.ActiveAt)
					assert.Equal(t, reasonIncomplete, s.e.Reason)
					if starts == corev1.PodPending {
						assert.Contains(t, s.e.Message, "isn't running")
					} else {
						assert.Contains(t, s.e.Message, "isn't ready")
					}
				}
			}
		}
	}

	// Node drain while lowering: the tried pod is gone and the remaining pod isn't ready yet.
	for _, automatic := range []bool{false, true} {
		s := newSim(t, 2, "400m//256Mi/256Mi", "200m//256Mi/256Mi")
		s.e.Automatic = automatic
		s.until(first)
		s.run(time.Minute)
		s.w.pods = slices.DeleteFunc(s.w.pods, func(p corev1.Pod) bool { own, _ := resizedAt(&p); return !own.IsZero() })
		require.Len(t, s.w.pods, 1)
		s.setReady(&s.w.pods[0], false)
		s.run(15 * time.Minute)
		assert.Equal(t, first, s.e.Phase)
		assert.False(t, s.e.Active)
		assert.Nil(t, s.e.ActiveAt)
		s.setReady(&s.w.pods[0], true)
		s.run(time.Minute)
		assert.False(t, s.e.Active)
		s.until(batches)
		assert.True(t, s.e.Active)
	}

	// One can't be changed, and the other isn't there yet.
	s := newSim(t, 2, git, "400m//256Mi/256Mi")
	s.until(first)
	s.run(time.Minute)
	s.w.pods = slices.DeleteFunc(s.w.pods, func(p corev1.Pod) bool { own, _ := resizedAt(&p); return !own.IsZero() })
	require.Len(t, s.w.pods, 1)
	s.m.block(&s.w.pods[0], reasonNoRoom, "", s.now.Add(time.Hour))
	s.run(5 * time.Minute)
	assert.Equal(t, first, s.e.Phase)
	assert.False(t, s.e.Active)
	s.start("v1")
	s.run(time.Minute)
	assert.False(t, s.e.Active)
	assert.Equal(t, 1, s.count("400m//256Mi/256Mi"))
	s.until(batches)
}

// Less memory can only come with new pods, which running pods that are ready have to show. Nobody
// knows before a new one has run that it is good.
func TestStep_TriedByNewPod(t *testing.T) {
	for _, to := range []string{"200m//160Mi/160Mi", "400m//160Mi/160Mi"} {
		s := newSim(t, 2, "200m//256Mi/256Mi", to)
		s.e.Automatic = true
		s.until(first)
		if to == "200m//160Mi/160Mi" {
			s.e.Phase, s.e.Active, s.e.ActiveAt = first, false, nil
			for name, c := range s.e.Containers {
				c.NewPods = nil
				s.e.Containers[name] = c
			}
			s.setReady(&s.w.pods[0], false)
			s.run(5 * time.Minute)
			assert.Equal(t, first, s.e.Phase, "only pods that are ready show it")
			assert.False(t, s.e.Active)
			s.setReady(&s.w.pods[0], true)
		}
		s.until(waiting)
		s.run(time.Hour)
		assert.True(t, s.e.Active)
		assert.Nil(t, s.e.TriedAt, "no pod has had the lower memory")
		p := s.newPod()
		began := s.now
		s.run(8 * time.Minute)
		s.setReady(p, false)
		s.run(time.Minute)
		s.setReady(p, true)
		assert.Nil(t, s.e.TriedAt)
		s.run(2 * time.Minute)
		require.NotNil(t, s.e.TriedAt)
		assert.GreaterOrEqual(t, s.e.TriedAt.Sub(began), defaultTiming.first)
	}
}

// Without a pod, nothing has shown that the values are good, and the change isn't over.
func TestStep_NoPodsLater(t *testing.T) {
	s := newSim(t, 2, "200m//256Mi/256Mi", "200m//160Mi/160Mi")
	s.until(waiting)
	s.w.pods, s.w.wanted = nil, 0
	s.run(100 * time.Hour)
	assert.Equal(t, waiting, s.e.Phase)
	assert.Nil(t, s.e.RolledOutAt)
	assert.Nil(t, s.e.TriedAt)
	s.w.wanted = 1
	s.start("v1")
	s.until(watching)
	s.until(autoscalingv1alpha1.AppliedDone)
	assert.NotNil(t, s.e.TriedAt)
}

// When the workload has nothing that could try a change that has begun, it ends as well.
func TestStep_NothingLeftToTry(t *testing.T) {
	s := newSim(t, 1, "400m//256Mi/256Mi", "200m//256Mi/256Mi")
	s.until(first)
	s.run(time.Minute)
	s.w.pods = nil
	s.run(50 * time.Minute)
	assert.Equal(t, checking, s.e.Phase)
	s.paused = true
	s.run(20 * time.Minute)
	assert.Equal(t, checking, s.e.Phase, "a pause isn't the fault of the change")
	s.paused = false
	s.until(failed)
	assert.Equal(t, reasonIncomplete, s.e.Reason)
	assert.Contains(t, s.e.Message, "has no pods")
	assert.False(t, s.e.Active)
}

// Another agent goes on with what is in the record and in the pods.
func TestStep_AgentUpdated(t *testing.T) {
	const from, to = "200m//256Mi/256Mi", "400m//256Mi/256Mi"
	s := newSim(t, 2, from, to)
	s.until(first)
	began := s.now
	s.run(5 * time.Minute)
	s.m = &memory{}
	s.run(4 * time.Minute)
	assert.Equal(t, first, s.e.Phase)
	assert.Equal(t, 1, s.count(to), "no second pod is tried")
	s.until(batches)
	assert.GreaterOrEqual(t, s.now.Sub(began), defaultTiming.first)
	assert.NotNil(t, s.e.TriedAt)

	// One of an earlier version has let new pods have the values, and none has shown that they are good.
	s = newSim(t, 2, from, to)
	s.full = true
	s.until(first)
	now := metav1.NewTime(s.now)
	s.e.Phase, s.e.Active, s.e.ActiveAt = batches, true, &now
	for name, c := range s.e.Containers {
		c.NewPods = c.To.DeepCopy()
		s.e.Containers[name] = c
	}
	s.run(20 * time.Minute)
	assert.True(t, s.e.Active)
	assert.Nil(t, s.e.TriedAt)
	s.newPod()
	s.run(11 * time.Minute)
	assert.NotNil(t, s.e.TriedAt)
}

// The first pod must be ready when its trial ends.
func TestStep_FirstPodNotReady(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		for _, onlyRunning := range []bool{false, true} {
			s := newSim(t, 2, "200m//256Mi/256Mi", "400m//256Mi/256Mi")
			s.e.Automatic, s.onlyRunning = automatic, onlyRunning
			s.until(first)
			s.run(9 * time.Minute)
			s.setReady(&s.w.pods[0], false)
			s.run(5 * time.Minute)
			assert.Equal(t, first, s.e.Phase)
			assert.False(t, s.e.Active)
			assert.Nil(t, s.e.ActiveAt)

			// Becoming ready lets it activate.
			s.setReady(&s.w.pods[0], true)
			s.run(time.Minute)
			assert.Equal(t, batches, s.e.Phase)
			assert.True(t, s.e.Active)

			// Staying not ready until firstMost fails without activating.
			s = newSim(t, 2, "200m//256Mi/256Mi", "400m//256Mi/256Mi")
			s.e.Automatic, s.onlyRunning = automatic, onlyRunning
			s.until(first)
			s.run(9 * time.Minute)
			s.setReady(&s.w.pods[0], false)
			s.until(failed)
			assert.Equal(t, reasonNotReady, s.e.Reason)
			assert.False(t, s.e.Active)
			assert.Nil(t, s.e.ActiveAt)
		}
	}
}

func TestStep_Checking(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(s *sim)
		phase  autoscalingv1alpha1.AppliedPhase
		reason string
	}{
		"rollout":       {func(s *sim) { s.w.rolling = true }, checking, reasonRollout},
		"two versions":  {func(s *sim) { s.start("v2") }, checking, reasonRollout},
		"no pods":       {func(s *sim) { s.w.pods = nil }, checking, reasonNoPods},
		"pods rejected": {func(s *sim) { s.w.rejected = s.now }, checking, reasonRejected},
		"not ready":     {func(s *sim) { s.setReady(&s.w.pods[0], false) }, checking, reasonNotHealthy},
		"restarted":     {func(s *sim) { s.restart(&s.w.pods[0], "Error") }, checking, reasonNotHealthy},
		"other values":  {func(s *sim) { s.w.pods[0].Spec.Containers[0].Resources = resourcesOf("1//256Mi/256Mi") }, failed, reasonOtherValues},
		"other from": {func(s *sim) {
			c := s.e.Containers["app"]
			c.From = parsed("180m//256Mi/256Mi")
			s.e.Containers["app"] = c
		}, failed, reasonOtherValues},
		"changed in git":  {func(s *sim) { s.w.template.Containers[0].Resources = resourcesOf("300m//256Mi/256Mi") }, superseded, reasonTemplate},
		"same in git":     {func(s *sim) { s.w.template.Containers[0].Resources = resourcesOf("120m//256Mi/256Mi") }, superseded, reasonTemplate},
		"container gone":  {func(s *sim) { s.w.template.Containers[0].Name = "other" }, superseded, reasonTemplate},
		"another one":     {func(s *sim) { s.w.uid = "v" }, superseded, reasonWorkloadGone},
		"gone":            {func(s *sim) { s.w = nil }, superseded, reasonWorkloadGone},
		"paused":          {func(s *sim) { s.paused = true }, checking, reasonPaused},
		"others first":    {func(s *sim) { s.busy = true }, checking, reasonBusy},
		"too late":        {func(s *sim) { s.now = s.now.Add(24 * time.Hour) }, failed, reasonExpired},
		"forbidden":       {func(s *sim) { s.w.obstacle = &obstacle{final: true, reason: "OptedOut"} }, failed, "OptedOut"},
		"limit range":     {func(s *sim) { s.w.ranges = []corev1.LimitRange{rangeOf("min", "150m//0/0")} }, failed, reasonLimitRange},
		"stricter limits": {func(s *sim) { s.limits.Floor = resourcesOf("150m//0/0").Requests }, failed, reasonLimits},
		"less at once":    {func(s *sim) { s.limits.MaxDecreasePercent = 30 }, failed, reasonLimits},
		"limit range max": {func(s *sim) { s.w.ranges = []corev1.LimitRange{rangeOf("max", "///200Mi")} }, failed, reasonLimitRange},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSim(t, 3, "200m//256Mi/256Mi", "120m//256Mi/256Mi")
			tt.change(s)
			d := step(defaultTiming, state{now: s.now, entry: s.e, workload: s.w, memory: s.m, paused: s.paused, slot: !s.busy, limits: s.limits, onlyRunning: s.onlyRunning})
			assert.Equal(t, tt.phase, d.entry.Phase, d.entry.Message)
			assert.Equal(t, tt.reason, d.entry.Reason)
			assert.False(t, d.entry.Active)
			assert.Empty(t, d.pods)
		})
	}
}

func rangeOf(what, v string) corev1.LimitRange {
	l := corev1.LimitRangeItem{Type: corev1.LimitTypeContainer}
	r := resourcesOf(v)
	switch what {
	case "min":
		l.Min = r.Requests
	case "max":
		l.Max = r.Limits
	}
	return corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: "r"}, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{l}}}
}

func TestStep_Quota(t *testing.T) {
	quota := func(name, used, hard string) []corev1.ResourceQuota {
		return []corev1.ResourceQuota{{Status: corev1.ResourceQuotaStatus{
			Hard: corev1.ResourceList{corev1.ResourceName(name): resource.MustParse(hard)}, Used: corev1.ResourceList{corev1.ResourceName(name): resource.MustParse(used)},
		}}}
	}
	for name, tt := range map[string]struct {
		quotas []corev1.ResourceQuota
		wanted int32
		ok     bool
	}{
		"room":         {quota("requests.cpu", "600m", "900m"), 3, true},
		"no room":      {quota("requests.cpu", "600m", "899m"), 3, false},
		"short name":   {quota("cpu", "600m", "899m"), 3, false},
		"missing pods": {quota("requests.cpu", "600m", "1100m"), 4, false},
		"less":         {quota("limits.memory", "2Gi", "1Gi"), 3, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSim(t, 3, "200m//256Mi/256Mi", "300m//256Mi/256Mi")
			s.w.quotas, s.w.wanted = tt.quotas, tt.wanted
			s.step()
			assert.Equal(t, tt.ok, s.e.Phase == first, s.e.Message)
		})
	}
}

// The numbers of the plan: what was taken away comes back within seconds, in running pods
// too, and new ones get it first.
func TestStep_OutOfMemory(t *testing.T) {
	s := newSim(t, 4, "200m//256Mi/256Mi", "120m//160Mi/160Mi")
	s.until(waiting)
	for range 2 {
		s.w.pods = s.w.pods[1:]
		s.start("v1")
	}
	s.run(time.Minute)
	assert.Equal(t, 2, s.count("120m//160Mi/160Mi"))

	s.now = s.now.Add(time.Minute)
	s.restart(&s.w.pods[3], "OOMKilled")
	s.step()
	assert.Equal(t, undoing, s.e.Phase)
	assert.Equal(t, reasonOOM, s.e.Reason)
	assert.False(t, s.e.Active)
	s.settle()
	s.run(time.Minute)
	assert.Equal(t, undoneP, s.e.Phase)
	assert.Equal(t, 4, s.count("200m//256Mi/256Mi"), "%v", s.have())
	assert.Equal(t, 1, s.undone)
	assert.Equal(t, "200m//256Mi/256Mi", brief(podValues(s.start("v1"))["app"]))
}

func TestStep_OutOfMemoryLater(t *testing.T) {
	s := newSim(t, 1, "200m//256Mi/256Mi", "200m//160Mi/160Mi")
	s.until(waiting)
	s.w.pods = nil
	s.start("v1")
	s.every = time.Minute
	s.until(done)
	s.every = 5 * time.Second
	s.now = s.now.Add(30 * 24 * time.Hour)
	s.restart(&s.w.pods[0], "Error")
	s.run(time.Minute)
	assert.Equal(t, done, s.e.Phase, "other problems have nothing to do with it any more")
	s.restart(&s.w.pods[0], "OOMKilled")
	s.run(time.Minute)
	assert.Equal(t, undoneP, s.e.Phase)
	assert.Equal(t, 1, s.count("200m//256Mi/256Mi"))
}

// What was raised stays when something else is given back.
func TestStep_UndoOnlyGives(t *testing.T) {
	s := newSim(t, 2, "200m//256Mi/256Mi", "120m//512Mi/512Mi")
	s.until(watching)
	s.restart(&s.w.pods[0], "Error")
	s.run(time.Minute)
	assert.Equal(t, undoneP, s.e.Phase)
	assert.Equal(t, 2, s.count("200m//512Mi/512Mi"), "%v", s.have())
	assert.True(t, s.e.Active)
	assert.Equal(t, "200m//512Mi/512Mi", brief(podValues(s.start("v1"))["app"]))
}

func TestStep_Worse(t *testing.T) {
	for name, tt := range map[string]struct {
		happens func(s *sim, p *corev1.Pod)
		after   time.Duration
		reason  string
	}{
		"restart":        {func(s *sim, p *corev1.Pod) { s.restart(p, "Error") }, time.Second, reasonRestarts},
		"liveness probe": {func(s *sim, p *corev1.Pod) { s.restart(p, "Completed") }, time.Second, reasonRestarts},
		"not ready":      {func(s *sim, p *corev1.Pod) { s.setReady(p, false) }, 2*time.Minute + 5*time.Second, reasonNotReady},
		"resize error": {func(s *sim, p *corev1.Pod) {
			setCondition(p, corev1.PodCondition{Type: corev1.PodResizeInProgress, Status: corev1.ConditionTrue, Reason: corev1.PodReasonError, LastTransitionTime: metav1.NewTime(s.now)})
		}, 2*time.Minute + 5*time.Second, reasonResizeError},
		"no new pods": {func(s *sim, _ *corev1.Pod) { s.w.missing, s.w.rejectedReason = true, "minimum cpu usage is 150m" }, 2*time.Minute + 5*time.Second, reasonRejected},
		"rejected": {func(s *sim, _ *corev1.Pod) {
			s.w.rejected, s.w.rejectedReason = s.now, "minimum cpu usage per Container is 150m"
		}, 2*time.Minute + 5*time.Second, reasonRejected},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSim(t, 4, "200m//256Mi/256Mi", "120m//256Mi/256Mi")
			s.until(watching)
			tt.happens(s, &s.w.pods[1])
			if tt.after > time.Minute {
				s.run(tt.after - time.Minute)
				assert.Equal(t, watching, s.e.Phase, "it can go away by itself")
			}
			for s.e.Phase == watching {
				s.now = s.now.Add(5 * time.Second)
				s.step()
			}
			assert.Equal(t, tt.reason, s.e.Reason, s.e.Message)
			assert.False(t, s.e.Active)
			dropCondition(&s.w.pods[1], corev1.PodResizeInProgress)
			s.settle()
			s.until(undoneP)
			assert.Equal(t, 4, s.count("200m//256Mi/256Mi"))
		})
	}
	t.Run("node is down", func(t *testing.T) {
		s := newSim(t, 4, "200m//256Mi/256Mi", "120m//256Mi/256Mi")
		s.until(watching)
		s.setReady(&s.w.pods[1], false)
		s.w.failing = map[string]bool{"n": true}
		s.run(time.Hour)
		assert.Equal(t, watching, s.e.Phase)
	})
	t.Run("another version is broken", func(t *testing.T) {
		s := newSim(t, 2, "200m//256Mi/256Mi", "120m//256Mi/256Mi")
		s.until(watching)
		p := s.start("v2")
		s.setReady(p, false)
		s.restart(p, "Error")
		s.restart(p, "Error")
		s.w.rolling = true
		s.run(time.Hour)
		assert.Equal(t, watching, s.e.Phase)
	})
	t.Run("a new pod starts slowly", func(t *testing.T) {
		s := newSim(t, 2, "200m//256Mi/256Mi", "120m//256Mi/256Mi")
		s.until(watching)
		p := s.start("v1")
		s.setReady(p, false)
		p.Status.Conditions[0].Status = corev1.ConditionFalse
		s.restart(p, "Error")
		s.run(9 * time.Minute)
		assert.Equal(t, watching, s.e.Phase)
		s.run(2 * time.Minute)
		assert.Equal(t, undoneP, s.e.Phase)
		assert.Equal(t, reasonNotReady, s.e.Reason)
	})
	t.Run("only more was given", func(t *testing.T) {
		s := newSim(t, 2, "200m//256Mi/256Mi", "200m//512Mi/512Mi")
		s.until(watching)
		s.restart(&s.w.pods[0], "OOMKilled")
		s.setReady(&s.w.pods[0], false)
		s.run(time.Hour)
		assert.Equal(t, watching, s.e.Phase)
		assert.Zero(t, s.undone)
	})
}

// New pods that need more than the cluster allows get what the workload has. Running ones
// keep it.
func TestStep_RaiseRejected(t *testing.T) {
	s := newSim(t, 2, "200m//256Mi/256Mi", "400m//256Mi/256Mi")
	s.until(watching)
	s.w.pods = s.w.pods[1:]
	s.w.rejected = s.now
	s.run(3 * time.Minute)
	assert.Equal(t, undoneP, s.e.Phase)
	assert.False(t, s.e.Active)
	assert.Equal(t, []string{"400m//256Mi/256Mi"}, s.have())
}

func TestStep_NoRoom(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		// When no pod has room during the trial, it waits without activating and retries when room opens.
		s := newSim(t, 3, "200m//256Mi/256Mi", "400m//256Mi/256Mi")
		s.e.Automatic = automatic
		s.full = true
		s.run(2 * time.Minute)
		assert.Equal(t, 3, s.count("200m//256Mi/256Mi"), "what can't be given is taken back: %v", s.have())
		assert.Equal(t, first, s.e.Phase)
		assert.False(t, s.e.Active)
		assert.Equal(t, map[string]int32{reasonNoRoom: 3}, s.notices())
		writes := s.writes
		s.run(10 * time.Minute)
		assert.Equal(t, writes, s.writes, "it isn't tried again all the time")
		assert.False(t, s.e.Active)
		s.full = false
		s.run(40 * time.Minute)
		assert.Equal(t, watching, s.e.Phase)
		assert.Equal(t, 3, s.count("400m//256Mi/256Mi"))

		// If the node stays full past firstMost, it fails with a clear reason without activating.
		s = newSim(t, 3, "200m//256Mi/256Mi", "400m//256Mi/256Mi")
		s.e.Automatic = automatic
		s.full = true
		s.until(failed)
		assert.Equal(t, notPossibleP, s.e.Reason)
		assert.Contains(t, s.e.Message, "no room")
		assert.False(t, s.e.Active)
		assert.Nil(t, s.e.ActiveAt)
	}
}

func TestStep_UndoWithoutRoom(t *testing.T) {
	s := newSim(t, 2, "400m//256Mi/256Mi", "200m//256Mi/256Mi")
	s.until(watching)
	s.full = true
	s.restart(&s.w.pods[0], "Error")
	s.run(time.Minute)
	assert.Equal(t, undoing, s.e.Phase, "there can be room soon")
	s.run(10 * time.Minute)
	assert.Equal(t, undoneP, s.e.Phase)
	assert.Equal(t, map[string]int32{reasonUndoNoRoom: 2}, s.notices())
	assert.Equal(t, 2, s.count("400m//256Mi/256Mi"), "the request stays, so it is given when there is room")
}

// Two that want different values must not take turns.
func TestStep_ChangedByOthers(t *testing.T) {
	for name, v := range map[string]string{"other values": "300m//256Mi/256Mi", "back again": "200m//256Mi/256Mi"} {
		for phase, at := range map[string]autoscalingv1alpha1.AppliedPhase{"first": first, "batches": batches, "watching": watching} {
			t.Run(name+" in "+phase, func(t *testing.T) {
				s := newSim(t, 6, "200m//256Mi/256Mi", "120m//256Mi/256Mi")
				s.until(at)
				s.run(3 * time.Minute)
				var p *corev1.Pod
				for i := range s.w.pods {
					if own, _ := resizedAt(&s.w.pods[i]); !own.IsZero() {
						p = &s.w.pods[i]
					}
				}
				require.NotNil(t, p)
				s.resizeBy(p, "other", parsed(v))
				writes, active := s.writes, s.e.Active
				for range 100 {
					s.run(time.Minute)
					s.resizeBy(p, "other", parsed(v))
				}
				assert.Equal(t, failed, s.e.Phase)
				assert.Equal(t, reasonOthers, s.e.Reason)
				assert.Equal(t, writes, s.writes)
				assert.Equal(t, active, s.e.Active)
			})
		}
	}
	t.Run("while undoing", func(t *testing.T) {
		s := newSim(t, 3, "200m//256Mi/256Mi", "120m//256Mi/256Mi")
		s.until(watching)
		s.resizeBy(&s.w.pods[0], "other", parsed("50m//256Mi/256Mi"))
		undo(&s.e, false, "", s.now)
		s.run(time.Minute)
		assert.Equal(t, undoneP, s.e.Phase)
		assert.Equal(t, []string{"50m//256Mi/256Mi", "200m//256Mi/256Mi", "200m//256Mi/256Mi"}, s.have())
		assert.Equal(t, map[string]int32{reasonOthers: 1}, s.notices())
	})
}

// A rollout, more and fewer pods, and new values in Git, in every phase.
func TestStep_WorkloadChanges(t *testing.T) {
	for _, phase := range []autoscalingv1alpha1.AppliedPhase{first, batches, waiting, watching} {
		at := func(t *testing.T) *sim {
			t.Helper()
			to := "120m//256Mi/256Mi"
			if phase == waiting {
				to = "120m//160Mi/160Mi"
			}
			s := newSim(t, 6, "200m//256Mi/256Mi", to)
			s.until(phase)
			s.run(time.Minute)
			return s
		}
		end := func(t *testing.T, s *sim) {
			t.Helper()
			s.run(2 * time.Hour)
			for i := range s.w.pods { // What still waits for a new pod.
				if s.e.Phase == waiting && i < len(s.w.pods) {
					s.w.pods = s.w.pods[1:]
					s.start("v9")
				}
			}
			s.run(time.Hour)
			assert.Equal(t, watching, s.e.Phase, "%s %s", s.e.Reason, s.e.Message)
			assert.Equal(t, len(s.w.pods), s.count(brief(s.e.Containers["app"].To)), "%v", s.have())
			assert.Zero(t, s.undone)
		}
		t.Run("rollout in "+string(phase), func(t *testing.T) {
			s := at(t)
			s.w.rolling = true
			for range 6 {
				s.w.pods = s.w.pods[1:]
				s.start("v2")
				s.run(20 * time.Second)
			}
			s.w.rolling = false
			end(t, s)
		})
		t.Run("more pods in "+string(phase), func(t *testing.T) {
			s := at(t)
			s.w.wanted = 12
			for range 6 {
				s.start("v1")
			}
			end(t, s)
		})
		t.Run("fewer pods in "+string(phase), func(t *testing.T) {
			s := at(t)
			s.w.wanted, s.w.pods = 2, s.w.pods[4:]
			end(t, s)
		})
		t.Run("git in "+string(phase), func(t *testing.T) {
			s := at(t)
			writes := s.writes
			s.w.template.Containers[0].Resources = resourcesOf("300m//300Mi/300Mi")
			s.run(time.Hour)
			assert.Equal(t, superseded, s.e.Phase)
			assert.Equal(t, writes, s.writes)
			// The old values must not come back with a revert.
			s.w.template.Containers[0].Resources = resourcesOf("200m//256Mi/256Mi")
			assert.Equal(t, "200m//256Mi/256Mi", brief(podValues(s.start("v3"))["app"]))
			s.run(time.Hour)
			assert.Equal(t, superseded, s.e.Phase)
		})
		t.Run("made again in "+string(phase), func(t *testing.T) {
			s := at(t)
			s.w.uid = "v"
			s.step()
			assert.Equal(t, superseded, s.e.Phase)
			assert.False(t, s.e.Active)
		})
		t.Run("pause in "+string(phase), func(t *testing.T) {
			s := at(t)
			s.paused = true
			writes := s.writes
			s.run(3 * time.Hour)
			assert.Equal(t, writes, s.writes)
			assert.Equal(t, phase, s.e.Phase)
			assert.Equal(t, reasonPaused, s.e.Reason)
			s.paused = false
			end(t, s)
		})
		t.Run("undo by a person in "+string(phase), func(t *testing.T) {
			s := at(t)
			s.paused = true // It works in a pause too.
			undo(&s.e, false, "", s.now)
			undo(&s.e, false, "", s.now)
			assert.False(t, s.e.Active)
			s.run(time.Minute)
			assert.Equal(t, undoneP, s.e.Phase)
			assert.Equal(t, 6, s.count("200m//256Mi/256Mi"), "%v", s.have())
			assert.Zero(t, s.undone, "it wasn't the agent")
		})
	}
}

// A second change starts from the values of the first one, which aren't in the workload.
func TestStep_SecondChange(t *testing.T) {
	const git, one, two = "400m//512Mi/512Mi", "300m//400Mi/400Mi", "200m//300Mi/300Mi"
	second := func(t *testing.T) *sim {
		t.Helper()
		s := newSim(t, 3, git, one)
		s.until(waiting)
		s.w.pods = s.w.pods[2:]
		s.start("v1")
		s.start("v1")
		s.run(time.Minute)
		require.Equal(t, 2, s.count(one))
		s.now = s.now.Add(2 * time.Hour)
		s.second(one, two)
		assert.Equal(t, one, brief(podValues(s.start("v1"))["app"]), "new pods get what was approved before")
		s.w.wanted = 4
		return s
	}
	t.Run("goes on", func(t *testing.T) {
		s := second(t)
		s.until(waiting)
		assert.Equal(t, []string{"200m//512Mi/512Mi", "200m//400Mi/400Mi", "200m//400Mi/400Mi", "200m//400Mi/400Mi"}, s.have())
		assert.Equal(t, two, brief(podValues(s.start("v1"))["app"]))
	})
	t.Run("undone by the agent", func(t *testing.T) {
		s := second(t)
		s.until(waiting)
		s.restart(&s.w.pods[1], "Error")
		s.run(time.Minute)
		assert.Equal(t, undoneP, s.e.Phase)
		assert.True(t, s.e.Active)
		assert.Equal(t, one, brief(podValues(s.start("v1"))["app"]), "back to the change before, not to the workload")
		assert.Equal(t, 5, s.count(one)+s.count("300m//512Mi/512Mi"), "%v", s.have())
	})
	t.Run("undone by a person", func(t *testing.T) {
		s := second(t)
		s.until(first)
		undo(&s.e, false, "", s.now)
		s.run(time.Minute)
		assert.Equal(t, undoneP, s.e.Phase)
		assert.Equal(t, 4, s.count(git), "%v", s.have())
	})
	t.Run("too late", func(t *testing.T) {
		s := second(t)
		s.w.rolling = true
		s.run(2 * time.Hour)
		assert.Equal(t, failed, s.e.Phase)
		assert.Equal(t, one, brief(podValues(s.start("v1"))["app"]))
	})
}

// A pod that runs out of memory because Sartor gave it less gets it back, whatever has come
// after the change that did it.
func TestStep_OutOfMemoryAfterLaterChanges(t *testing.T) {
	const git, one, two = "200m//256Mi/256Mi", "200m//160Mi/160Mi", "150m//160Mi/160Mi"
	for name, tt := range map[string]struct {
		to string
		// later is what happens after the second change was stored.
		later func(s *sim)
		phase autoscalingv1alpha1.AppliedPhase
	}{
		"checks":             {two, func(s *sim) { s.busy = true; s.run(time.Minute) }, checking},
		"checks in a pause":  {two, func(s *sim) { s.paused = true; s.run(time.Minute) }, checking},
		"without the policy": {two, func(s *sim) { s.problem = notice(reasonPolicyDiffers, "x"); s.run(time.Minute) }, checking},
		"expired":            {two, func(s *sim) { s.busy = true; s.run(2 * time.Hour) }, failed},
		"began":              {two, func(s *sim) { s.until(first); s.run(time.Minute) }, first},
		"waits":              {two, func(s *sim) { s.until(waiting) }, waiting},
		"is done": {two, func(s *sim) {
			s.until(waiting)
			for range 3 {
				s.newPod()
			}
			s.every = time.Minute
			s.until(done)
			s.every = 5 * time.Second
			s.now = s.now.Add(30 * 24 * time.Hour)
		}, done},
		"changed by others": {two, func(s *sim) {
			s.until(waiting)
			s.resizeBy(&s.w.pods[0], "other", parsed("300m//256Mi/256Mi"))
			s.run(time.Minute)
		}, failed},
		"gives it back": {"200m//256Mi/256Mi", func(s *sim) { s.busy = true; s.run(time.Minute) }, checking},
	} {
		for _, replaced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, %t", name, replaced), func(t *testing.T) {
				s := newSim(t, 3, git, one)
				s.until(waiting)
				if replaced {
					s.newPod()
					s.run(time.Minute)
				}
				s.now = s.now.Add(2 * time.Hour)
				s.second(one, tt.to)
				tt.later(s)
				require.Equal(t, tt.phase, s.e.Phase, "%s %s", s.e.Reason, s.e.Message)
				require.True(t, s.e.Active)

				s.restart(s.newPod(), "OOMKilled")
				s.run(time.Minute)
				assert.Equal(t, undoneP, s.e.Phase, "%s %s", s.e.Reason, s.e.Message)
				assert.Equal(t, reasonOOM, s.e.Reason)
				assert.Equal(t, git, s.fresh())
				assert.Empty(t, s.e.EarlierChange)
				for _, v := range s.have() {
					assert.Contains(t, []string{git, "300m//256Mi/256Mi"}, v)
				}
				assert.Equal(t, 1, s.undone)
			})
		}
	}
	t.Run("the change before isn't enough", func(t *testing.T) {
		s := newSim(t, 3, git, one)
		s.until(waiting)
		s.now = s.now.Add(2 * time.Hour)
		s.second(one, "200m//128Mi/128Mi")
		s.until(waiting)
		s.restart(s.newPod(), "OOMKilled")
		s.run(time.Minute)
		assert.Equal(t, undoneP, s.e.Phase)
		assert.Equal(t, one, s.fresh())
		assert.Equal(t, 1, s.count(one))
		s.run(30 * 24 * time.Hour / 100)
		assert.Equal(t, one, s.fresh(), "it isn't undone again because of the same")

		s.restart(&s.w.pods[2], "OOMKilled")
		s.run(time.Minute)
		assert.Equal(t, undoneP, s.e.Phase)
		assert.False(t, s.e.Active)
		assert.Equal(t, 3, s.count(git), "%v", s.have())
		assert.Equal(t, 1, s.undone, "it counts once")
	})
	t.Run("the workload has other values", func(t *testing.T) {
		s := newSim(t, 2, git, one)
		s.until(waiting)
		p := s.newPod()
		s.newPod()
		s.run(time.Minute)
		s.w.template.Containers[0].Resources = resourcesOf("200m//300Mi/300Mi")
		s.run(time.Hour)
		assert.Equal(t, superseded, s.e.Phase)
		assert.EqualValues(t, 2, s.e.Live, "they aren't replaced yet")
		s.restart(p, "Error")
		s.run(time.Hour)
		assert.Equal(t, superseded, s.e.Phase)
		s.restart(&s.w.pods[0], "OOMKilled")
		s.run(time.Minute)
		assert.Equal(t, undoneP, s.e.Phase)
		assert.Equal(t, 2, s.count("200m//300Mi/300Mi"), "%v", s.have())
	})
	t.Run("replaced", func(t *testing.T) {
		s := newSim(t, 2, git, one)
		s.until(waiting)
		s.newPod()
		s.run(time.Minute)
		s.w.template.Containers[0].Resources = resourcesOf("200m//300Mi/300Mi")
		s.step()
		assert.EqualValues(t, 1, s.e.Live)
		s.newPod()
		s.newPod()
		s.step()
		assert.EqualValues(t, 0, s.e.Live)
		s.restart(&s.w.pods[0], "OOMKilled")
		s.run(time.Hour)
		assert.Equal(t, superseded, s.e.Phase, "it isn't from Sartor")
	})
}

// Whatever else goes wrong counts for 72 hours, also when another change comes.
func TestStep_RestartsAfterLaterChange(t *testing.T) {
	const git, one, two = "200m//256Mi/256Mi", "120m//256Mi/256Mi", "150m//256Mi/256Mi"
	second := func(t *testing.T, after time.Duration) *sim {
		t.Helper()
		s := newSim(t, 3, git, one)
		s.until(watching)
		s.every = time.Minute
		s.run(after)
		s.every = 5 * time.Second
		s.second(one, two)
		s.busy = true
		s.run(time.Minute)
		return s
	}
	t.Run("in time", func(t *testing.T) {
		s := second(t, 71*time.Hour)
		s.restart(&s.w.pods[0], "Error")
		s.run(time.Minute)
		assert.Equal(t, undoneP, s.e.Phase)
		assert.Equal(t, reasonRestarts, s.e.Reason)
		assert.Equal(t, 3, s.count(git), "%v", s.have())
		assert.False(t, s.e.Active)
	})
	t.Run("later", func(t *testing.T) {
		s := second(t, 73*time.Hour)
		s.restart(&s.w.pods[0], "Error")
		s.run(time.Minute)
		assert.Equal(t, checking, s.e.Phase)
		assert.Equal(t, one, s.fresh())
	})
}

// The change before can still wait for the first new pod.
func TestStep_SecondWhileFirstWaits(t *testing.T) {
	s := newSim(t, 3, "200m//256Mi/256Mi", "200m//160Mi/160Mi")
	s.until(waiting)
	s.second("200m//160Mi/160Mi", "150m//160Mi/160Mi")
	assert.Equal(t, "c1", s.e.EarlierChange)
	s.until(first)
	assert.Equal(t, "200m//160Mi/160Mi", s.fresh())
	s.until(waiting)
	assert.Empty(t, s.e.EarlierChange)
	assert.Equal(t, []string{"150m//256Mi/256Mi", "150m//256Mi/256Mi", "150m//256Mi/256Mi"}, s.have())
	assert.Equal(t, "150m//160Mi/160Mi", s.fresh())
}

// Pods get what the workload has, also when only the change before had begun.
func TestStep_UndoSecondBeforeItBegins(t *testing.T) {
	const git = "200m//256Mi/256Mi"
	s := newSim(t, 3, git, "120m//256Mi/256Mi")
	s.until(watching)
	s.second("120m//256Mi/256Mi", "100m//256Mi/256Mi")
	s.busy = true
	s.run(time.Minute)
	undo(&s.e, false, "", s.now)
	s.run(time.Minute)
	assert.Equal(t, undoneP, s.e.Phase)
	assert.Equal(t, 3, s.count(git), "%v", s.have())
	assert.Equal(t, git, s.fresh())

	s = newSim(t, 3, git, "120m//256Mi/256Mi")
	undo(&s.e, false, "", s.now)
	assert.Equal(t, undoneP, s.e.Phase, "nothing has happened yet")
}

// A rule that comes long after a change can keep new pods from starting.
func TestStep_RejectedLater(t *testing.T) {
	const git = "200m//256Mi/256Mi"
	at := func(t *testing.T, to string, phase autoscalingv1alpha1.AppliedPhase) *sim {
		t.Helper()
		s := newSim(t, 3, git, to)
		s.until(watching)
		switch phase {
		case done:
			s.every = time.Minute
			s.until(done)
			s.every = 5 * time.Second
			s.now = s.now.Add(60 * 24 * time.Hour)
		case failed:
			s.resizeBy(&s.w.pods[0], "other", parsed(git))
			s.run(time.Minute)
		case checking:
			s.second(to, "110m//256Mi/256Mi")
			s.busy = true
			s.run(time.Minute)
		}
		require.Equal(t, phase, s.e.Phase)
		return s
	}
	for _, phase := range []autoscalingv1alpha1.AppliedPhase{checking, watching, done, failed} {
		for name, tt := range map[string]struct {
			to      string
			happens func(s *sim)
			reason  string
		}{
			"rejected":                   {"120m//256Mi/256Mi", func(s *sim) { s.w.rejected, s.w.rejectedReason = s.now, "minimum cpu usage is 150m" }, reasonRejected},
			"missing":                    {"120m//256Mi/256Mi", func(s *sim) { s.w.missing, s.w.rejectedReason = true, "minimum cpu usage is 150m" }, reasonRejected},
			"quota":                      {"300m//256Mi/256Mi", func(s *sim) { s.w.rejected, s.w.rejectedReason = s.now, "exceeded quota" }, reasonRejected},
			"missing for a quota":        {"300m//256Mi/256Mi", func(s *sim) { s.w.missing, s.w.rejectedReason = true, "exceeded quota" }, reasonRejected},
			"missing for no known cause": {"300m//256Mi/256Mi", func(s *sim) { s.w.missing = true }, reasonRejected},
			"limit range": {"120m//256Mi/256Mi", func(s *sim) {
				s.w.ranges = []corev1.LimitRange{rangeOf("min", "150m//0/0")}
			}, reasonLimitRange},
			"no node": {"300m//256Mi/256Mi", func(s *sim) {
				p := s.start("v1")
				p.Spec.NodeName = ""
				setCondition(p, corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable})
				s.run(10 * time.Minute)
			}, reasonUnschedulable},
		} {
			t.Run(name+" in "+string(phase), func(t *testing.T) {
				s := at(t, tt.to, phase)
				tt.happens(s)
				s.run(3 * time.Minute)
				assert.Equal(t, undoneP, s.e.Phase, "%s %s", s.e.Reason, s.e.Message)
				assert.Equal(t, tt.reason, s.e.Reason)
				assert.False(t, s.e.Active)
				assert.Equal(t, git, s.fresh())
			})
		}
	}
	for name, tt := range map[string]struct {
		to      string
		happens func(s *sim)
	}{
		"a quota that less doesn't fill":             {"120m//256Mi/256Mi", func(s *sim) { s.w.rejected, s.w.rejectedReason = s.now, "exceeded quota" }},
		"missing for a quota that less doesn't fill": {"120m//256Mi/256Mi", func(s *sim) { s.w.missing, s.w.rejectedReason = true, "exceeded quota" }},
		"missing for a webhook":                      {"300m//256Mi/256Mi", func(s *sim) { s.w.missing, s.w.rejectedReason = true, `failed calling webhook "x"` }},
		"missing for no known cause":                 {"120m//256Mi/256Mi", func(s *sim) { s.w.missing = true }},
		"a webhook":                                  {"300m//256Mi/256Mi", func(s *sim) { s.w.rejected, s.w.rejectedReason = s.now, `failed calling webhook "x"` }},
		"a rule that the workload breaks too": {"120m//256Mi/256Mi", func(s *sim) {
			s.w.ranges = []corev1.LimitRange{rangeOf("min", "250m//0/0")}
		}},
		"no node for less": {"120m//256Mi/256Mi", func(s *sim) {
			p := s.start("v1")
			p.Spec.NodeName = ""
			setCondition(p, corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := at(t, tt.to, done)
			tt.happens(s)
			s.run(time.Hour)
			assert.Equal(t, done, s.e.Phase, "the values of the workload wouldn't help: %s", s.e.Message)
			assert.Equal(t, tt.to, s.fresh())
		})
	}
	t.Run("resources for the pod", func(t *testing.T) {
		s := at(t, "120m//256Mi/256Mi", done)
		s.w.template.Resources = new(resourcesOf("150m//200Mi/200Mi"))
		s.step()
		assert.Equal(t, superseded, s.e.Phase)
		assert.False(t, s.e.Active)
	})
}

// Whatever holds a change up, no other pod is changed, but what does harm is undone.
func TestStep_Held(t *testing.T) {
	const git, to = "200m//256Mi/256Mi", "120m//256Mi/256Mi"
	for name, tt := range map[string]struct {
		hold func(s *sim, on bool)
		// ends is true when a change that hasn't begun doesn't wait for it.
		ends   bool
		reason string
	}{
		"annotation": {func(s *sim, on bool) {
			s.w.obstacle = nil
			if on {
				s.w.obstacle = &obstacle{final: true, reason: "OptedOut", message: "The workload has the annotation."}
			}
		}, true, "OptedOut"},
		"policy": {func(s *sim, on bool) {
			s.problem = nil
			if on {
				s.problem = notice(reasonPolicyDiffers, "The policy isn't the one.")
			}
		}, false, reasonPolicyDiffers},
	} {
		for _, phase := range []autoscalingv1alpha1.AppliedPhase{checking, first, batches} {
			t.Run(name+" in "+string(phase), func(t *testing.T) {
				s := newSim(t, 8, git, to)
				s.until(phase)
				if phase != checking {
					s.run(30 * time.Second)
				}
				active, writes := s.e.Active, s.writes
				tt.hold(s, true)
				s.run(3 * time.Hour)
				assert.Equal(t, writes, s.writes)
				assert.Equal(t, active, s.e.Active, "new pods get what they did")
				assert.Equal(t, tt.reason, s.e.Reason)
				if phase == checking && tt.ends {
					assert.Equal(t, failed, s.e.Phase)
					return
				}
				assert.Equal(t, phase, s.e.Phase)
				tt.hold(s, false)
				s.until(watching)
				assert.Equal(t, 8, s.count(to))
			})
		}
		t.Run(name+" and harm", func(t *testing.T) {
			s := newSim(t, 8, git, to)
			s.until(batches)
			s.run(3 * time.Minute)
			tt.hold(s, true)
			s.run(time.Minute)
			s.restart(&s.w.pods[0], "Error")
			s.run(time.Minute)
			assert.Equal(t, undoneP, s.e.Phase)
			assert.Equal(t, 8, s.count(git), "%v", s.have())
		})
		t.Run(name+" and undo by a person", func(t *testing.T) {
			s := newSim(t, 8, git, to)
			s.until(batches)
			tt.hold(s, true)
			s.run(time.Minute)
			undo(&s.e, false, "", s.now)
			s.run(time.Minute)
			assert.Equal(t, undoneP, s.e.Phase)
			assert.Equal(t, 8, s.count(git), "%v", s.have())
		})
	}
}

// Everything can happen at any time. What must never happen is in check.
func TestStep_Random(t *testing.T) {
	sizes := []string{"200m//256Mi/256Mi", "120m//160Mi/160Mi", "300m//512Mi/512Mi", "120m//512Mi/512Mi", "300m//160Mi/160Mi", "200m/1/256Mi/300Mi", "200m/500m/256Mi/400Mi"}
	for seed := range uint64(400) {
		r := rand.New(rand.NewPCG(seed, 1))
		pick := func() string { return sizes[r.IntN(len(sizes))] }
		s := newSim(t, 1+r.IntN(30), pick(), pick())
		s.every, s.onlyRunning, s.e.Automatic = 15*time.Second, seed%2 == 1, seed%4 > 1
		events := []func(p *corev1.Pod){
			func(p *corev1.Pod) { s.restart(p, "OOMKilled") },
			func(p *corev1.Pod) { s.restart(p, "Error") },
			func(p *corev1.Pod) { s.setReady(p, !ready(p)) },
			func(p *corev1.Pod) { s.resizeBy(p, "other", parsed(pick())) },
			func(*corev1.Pod) { s.full = !s.full },
			func(*corev1.Pod) { s.paused = !s.paused },
			func(*corev1.Pod) { s.w.rolling = !s.w.rolling },
			func(*corev1.Pod) {
				s.w.missing = !s.w.missing
				s.w.rejectedReason = []string{"", "minimum cpu usage is 150m", "exceeded quota", `failed calling webhook "x"`}[r.IntN(4)]
			},
			func(*corev1.Pod) { s.m = &memory{} }, // The agent starts again.
			func(*corev1.Pod) { // Another change, if there can be one now.
				c := s.e.Containers["app"]
				next := autoscalingv1alpha1.AppliedWorkload{
					UID: "u", Change: fmt.Sprint("c", s.e.Revision+1), Revision: s.e.Revision + 1, Phase: checking, Since: metav1.NewTime(s.now),
					StartBefore: metav1.NewTime(s.now.Add(24 * time.Hour)),
					Containers: containers{"app": {
						Template: valuesOf(s.w.template.Containers[0].Resources), From: *cmp.Or(c.NewPods, &c.Template), To: parsed(pick()),
					}},
				}
				if replace(&s.e, &next, defaultTiming.watch) == nil {
					s.e, s.m = next, &memory{}
				}
			},
			func(*corev1.Pod) {
				if s.problem = notice("x", "y"); r.IntN(2) == 0 {
					s.problem = nil
				}
			},
			func(*corev1.Pod) { undo(&s.e, r.IntN(2) == 0, "", s.now) },
			func(*corev1.Pod) { s.w.template.Containers[0].Resources = resourcesOf(pick()) },
			func(*corev1.Pod) { s.start([]string{"v1", "v2"}[r.IntN(2)]) },
			func(*corev1.Pod) { s.w.pods = s.w.pods[1:] },
			func(*corev1.Pod) { s.now = s.now.Add(time.Duration(r.IntN(48)) * time.Hour) },
		}
		for range 60 {
			if len(s.w.pods) == 0 {
				s.start("v1")
			}
			if r.IntN(3) == 0 {
				events[r.IntN(len(events))](&s.w.pods[r.IntN(len(s.w.pods))])
			}
			s.run(time.Duration(1+r.IntN(20)) * 15 * time.Second)
		}
		// Without more trouble it comes to an end.
		s.paused, s.full, s.w.rolling, s.w.missing, s.problem = false, false, false, false, nil
		s.w.pods = nil
		for range max(1, int(s.w.wanted)) {
			s.start("v3")
		}
		s.now, s.every = s.now.Add(2*time.Hour), time.Minute
		s.run(12 * time.Hour)
		if s.e.Phase == waiting { // Another change has begun after these pods.
			for range len(s.w.pods) {
				s.newPod()
			}
			s.run(time.Hour)
		}
		if !final(s.e.Phase) {
			assert.Equal(t, watching, s.e.Phase, "seed %d: %s %s", seed, s.e.Reason, s.e.Message)
		}
		// Whatever has happened, new pods don't stay in a loop.
		if p := s.newPod(); s.e.Active && memoryOf(podValues(p)["app"]).lower(memoryOf(s.e.Containers["app"].Template)) {
			for range 3 {
				s.restart(&s.w.pods[len(s.w.pods)-1], "OOMKilled")
				s.run(2 * time.Minute)
				s.newPod()
			}
			assert.False(t, memoryOf(parsed(s.fresh())).lower(memoryOf(s.e.Containers["app"].Template)), "seed %d: %s in %s", seed, s.fresh(), s.e.Phase)
		}
		if t.Failed() {
			t.Fatalf("seed %d: %v", seed, slices.Collect(maps.Keys(s.notices())))
		}
	}
}

const trialFrom = "200m//256Mi/256Mi"

// A new pod waits for a node, and has run for some seconds only.
func TestStep_PendingNoTrial(t *testing.T) {
	s := newSim(t, 1, trialFrom, "200m//160Mi/160Mi")
	s.e.Automatic = true
	s.until(waiting)
	p := s.newPod()
	p.Status.Phase, p.Spec.NodeName = corev1.PodPending, ""
	s.setReady(p, false)
	s.run(11 * time.Minute)
	p.Status.Phase, p.Spec.NodeName = corev1.PodRunning, "n"
	s.setReady(p, true)
	s.run(5 * time.Second)
	assert.Nil(t, s.e.TriedAt, "it has run for 5 seconds")
}

// The kubelet is done with the change 9:50 after the request.
func TestStep_SlowResize(t *testing.T) {
	s := newSim(t, 1, trialFrom, "400m//256Mi/256Mi")
	s.until(first)
	s.step()
	p := &s.w.pods[0]
	for began := s.now; s.now.Sub(began) < 9*time.Minute+50*time.Second; s.now = s.now.Add(s.every) {
		setCondition(p, corev1.PodCondition{Type: corev1.PodResizeInProgress, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(s.now)})
		s.step()
	}
	dropCondition(p, corev1.PodResizeInProgress)
	s.settle()
	s.run(15 * time.Second)
	assert.False(t, s.e.Active, "the pod has had the values for 15 seconds")
	assert.Nil(t, s.e.TriedAt)
}

// A request that can't be taken back is granted after 20 minutes.
func TestStep_LateGrant(t *testing.T) {
	s := newSim(t, 1, trialFrom, "400m//256Mi/256Mi")
	s.until(first)
	s.full = true
	s.step()
	s.settle()
	p := &s.w.pods[0]
	s.m.block(p, reasonRefused, "", s.now.Add(time.Hour))
	s.run(20 * time.Minute)
	require.Contains(t, s.notices(), reasonStays)
	s.full = false
	s.settle()
	s.run(5 * time.Second)
	assert.False(t, s.e.Active, "the pod has had the values for 5 seconds")
	assert.Nil(t, s.e.TriedAt)
}

// A failed change left a pod with the cpu of the next one, but not with its memory.
func TestStep_PartTried(t *testing.T) {
	s := newSim(t, 2, trialFrom, "400m//256Mi/256Mi")
	s.until(first)
	s.run(9 * time.Minute)
	i := 0
	if own, _ := resizedAt(&s.w.pods[0]); own.IsZero() {
		i = 1
	}
	s.setReady(&s.w.pods[i], false)
	s.until(failed)
	s.setReady(&s.w.pods[i], true)
	s.run(2 * time.Hour)
	s.second(trialFrom, "400m//512Mi/512Mi")
	s.until(batches)
	assert.NotZero(t, s.count("400m//512Mi/512Mi"), "no pod has had all values: %v", s.have())
}

// The change before is active, and a pod still has what this one wants.
func TestStep_TriedOnlyWhenActive(t *testing.T) {
	s := newSim(t, 2, trialFrom, "200m//128Mi/128Mi")
	s.until(waiting)
	s.newPod()
	s.run(time.Hour)
	s.second("200m//128Mi/128Mi", trialFrom)
	s.e.Automatic = true
	s.full = true
	s.until(failed)
	assert.Nil(t, s.e.ActiveAt)
	assert.Nil(t, s.e.TriedAt, "AutomaticFailed is true with it, so a pull request opens after a failed trial")
}

// One pod isn't ready from the start. The other could be tried.
func TestStep_ReadyFirst(t *testing.T) {
	s := newSim(t, 2, trialFrom, "400m//256Mi/256Mi")
	s.setReady(&s.w.pods[0], false)
	s.run(75 * time.Minute)
	assert.NotEqual(t, failed, s.e.Phase, s.e.Message)
}

// The time in a pause, or while others are changed, isn't time of the trial.
func TestStep_HeldTime(t *testing.T) {
	s := newSim(t, 1, trialFrom, "400m//256Mi/256Mi")
	s.until(first)
	s.run(time.Minute)
	s.paused = true
	s.newPod()
	s.run(time.Hour)
	s.paused = false
	s.run(10 * time.Second)
	assert.Equal(t, first, s.e.Phase, s.e.Message)

	s = newSim(t, 1, trialFrom, "400m//256Mi/256Mi")
	s.until(first)
	s.run(time.Minute)
	s.w.pods = nil
	s.start("v2")
	s.busy = true
	s.run(65 * time.Minute)
	require.Equal(t, reasonBusy, s.e.Reason)
	s.busy = false
	s.run(20 * time.Second)
	assert.Equal(t, first, s.e.Phase, s.e.Message)
}

// The pause began before this agent did, and its time is in the record.
func TestStep_HeldBeforeRestart(t *testing.T) {
	s := newSim(t, 1, trialFrom, "400m//256Mi/256Mi")
	s.until(first)
	s.run(time.Minute)
	s.paused = true
	s.run(2 * time.Hour)
	s.m = &memory{}
	s.run(time.Hour)
	s.paused = false
	s.full = true
	s.newPod()
	s.run(50 * time.Minute)
	assert.Equal(t, first, s.e.Phase, s.e.Message)
	s.until(failed)
	assert.InDelta(t, 3*time.Hour.Seconds(), s.e.HeldSeconds, 30)
}

// A rollout that never ends doesn't keep the change, which would keep all later ones from coming.
func TestStep_RolloutForever(t *testing.T) {
	s := newSim(t, 2, trialFrom, "400m//256Mi/256Mi")
	s.e.Automatic = true
	s.until(first)
	s.w.rolling = true
	s.run(61 * time.Minute)
	assert.Equal(t, failed, s.e.Phase)
	assert.Equal(t, reasonIncomplete, s.e.Reason)
	assert.Contains(t, s.e.Message, "being rolled out")
}

// Somebody deletes the workload in any phase.
func TestStep_Gone(t *testing.T) {
	for _, phase := range []autoscalingv1alpha1.AppliedPhase{first, batches, watching, done} {
		t.Run(string(phase), func(t *testing.T) {
			s := newSim(t, 2, trialFrom, "400m//256Mi/256Mi")
			s.until(phase)
			s.w = nil
			s.step()
			assert.Equal(t, superseded, s.e.Phase)
			assert.Equal(t, reasonWorkloadGone, s.e.Reason)
			assert.False(t, s.e.Active)
		})
	}
}

// New pods still get less memory from a change that failed while it was active, and the record says so.
func TestStep_FailedActiveNotices(t *testing.T) {
	s := newSim(t, 3, trialFrom, "200m//160Mi/160Mi")
	s.until(waiting)
	s.run(time.Minute)
	require.Contains(t, s.notices(), reasonNextPod)
	s.resizeBy(&s.w.pods[0], "kubectl", parsed("250m//256Mi/256Mi"))
	s.settle()
	s.until(failed)
	require.True(t, s.e.Active)
	assert.Contains(t, s.notices(), reasonNextPod)
}

// The pod that was asked is gone before this agent saw it with the values, so it may have had
// them, and nodes are full now. That is no pull request, and the message doesn't say otherwise.
func TestStep_AskedPodGone(t *testing.T) {
	s := newSim(t, 2, trialFrom, "400m//256Mi/256Mi")
	s.until(first)
	s.step()
	require.NotEmpty(t, s.e.AskedPod)
	s.w.pods = s.w.pods[1:]
	s.full = true
	s.until(failed)
	assert.Equal(t, reasonIncomplete, s.e.Reason, s.e.Message)
	assert.False(t, s.e.Untried)
	assert.False(t, strings.HasPrefix(s.e.Message, autoscalingv1alpha1.AppliedNoneTried), s.e.Message)
}

// After the hour, a pod is asked once more. When that doesn't get through, the trial ends
// instead of asking for ever.
func TestStep_LateAskOnlyOnce(t *testing.T) {
	s := newSim(t, 1, trialFrom, "400m//256Mi/256Mi")
	s.until(first)
	s.now = s.e.StartedAt.Add(61 * time.Minute)
	s.step()
	require.Equal(t, first, s.e.Phase)
	p := &s.w.pods[0]
	p.Spec.Containers[0].Resources = requirements(parsed(trialFrom))
	p.Generation--
	s.settle()
	s.step()
	assert.Equal(t, failed, s.e.Phase, s.e.Message)
	assert.Equal(t, reasonIncomplete, s.e.Reason)
}

// After a restart past the hour, one blocked pod does not show that no pod can be tried.
func TestStep_OneBlockedLate(t *testing.T) {
	s := newSim(t, 10, trialFrom, "400m//256Mi/256Mi")
	s.until(first)
	s.now = s.e.StartedAt.Add(61 * time.Minute)
	s.m.block(&s.w.pods[0], reasonNoRoom, "", s.now.Add(time.Hour))
	s.step()
	assert.Equal(t, failed, s.e.Phase)
	assert.Equal(t, reasonIncomplete, s.e.Reason, s.e.Message)
}

// The node says no, and a rollout begins. The change ends with that reason, not undone.
func TestStep_KubeletErrorThenRollout(t *testing.T) {
	s := newSim(t, 2, trialFrom, "120m//256Mi/256Mi")
	s.until(first)
	s.step()
	s.kubelet = &corev1.PodCondition{Type: corev1.PodResizeInProgress, Reason: corev1.PodReasonError, Message: "runtime says no"}
	s.settle()
	s.w.rolling = true
	s.run(3 * time.Minute)
	assert.Equal(t, checking, s.e.Phase, s.e.Message)
	s.run(65 * time.Minute)
	assert.Equal(t, failed, s.e.Phase, s.e.Message)
	assert.Equal(t, reasonIncomplete, s.e.Reason)
	assert.Zero(t, s.undone)
	assert.True(t, s.e.Untried)
	assert.Equal(t, 2, s.count(trialFrom), "the pending request is taken back: %v", s.have())
}

// A pending request is taken back when a change ends in Checking with a final obstacle.
func TestStep_FinalObstacleTakesBack(t *testing.T) {
	s := newSim(t, 2, trialFrom, "400m//256Mi/256Mi")
	s.until(first)
	s.step()
	s.full = true
	s.settle()
	s.w.rolling = true
	s.run(time.Minute)
	require.Equal(t, checking, s.e.Phase, s.e.Message)
	s.w.obstacle = &obstacle{final: true, reason: "OptedOut", message: "The workload has the annotation."}
	s.run(time.Minute)
	assert.Equal(t, failed, s.e.Phase, s.e.Message)
	assert.Equal(t, "OptedOut", s.e.Reason)
	assert.Equal(t, 2, s.count(trialFrom), "the pending request is taken back: %v", s.have())
}

// A rollout begins after a pod was asked and got the values, before this agent saw it done.
func TestStep_RanBeforeRollout(t *testing.T) {
	s := newSim(t, 2, trialFrom, "120m//256Mi/256Mi")
	s.until(first)
	s.step()
	s.settle()
	s.restart(&s.w.pods[0], "Error")
	s.w.rolling = true
	s.run(time.Minute)
	assert.False(t, s.e.Untried)
	assert.Equal(t, undoneP, s.e.Phase, s.e.Message)
	assert.Equal(t, reasonRestarts, s.e.Reason)
}

// A pod that was never changed (no room before) doesn't clear Untried when it is replaced.
func TestStep_RefusedPodReplaced(t *testing.T) {
	s := newSim(t, 2, trialFrom, "400m//256Mi/256Mi")
	s.refuse = reasonNoRoom
	s.until(first)
	s.step()
	asked := s.e.AskedPod
	require.NotEmpty(t, asked)
	s.step()
	assert.NotEqual(t, asked, s.e.AskedPod)
	s.newPod()
	s.until(failed)
	assert.Equal(t, notPossibleP, s.e.Reason, s.e.Message)
}

// With many pods and Deferred on every node, expired blocks don't prevent ResizeNotPossible.
func TestStep_ManyPodsDeferred(t *testing.T) {
	s := newSim(t, 130, trialFrom, "400m//256Mi/256Mi")
	s.full = true
	s.until(failed)
	assert.Equal(t, notPossibleP, s.e.Reason, s.e.Message)
}

// With many pods, some can always be tried again.
func TestStep_ManyPodsCause(t *testing.T) {
	s := newSim(t, 130, trialFrom, "400m//256Mi/256Mi")
	s.full = true
	s.until(failed)
	assert.Contains(t, s.e.Message, "no room")
}

// The change ended while it was active, and all new pods do well.
func TestStep_TriedAfterFailed(t *testing.T) {
	s := newSim(t, 3, trialFrom, "200m//160Mi/160Mi")
	s.e.Automatic = true
	s.until(waiting)
	s.resizeBy(&s.w.pods[0], "kubectl", parsed("250m//256Mi/256Mi"))
	s.settle()
	s.until(failed)
	require.True(t, s.e.Active)
	for range 3 {
		s.newPod()
	}
	s.run(time.Hour)
	require.Equal(t, 3, s.count("200m//160Mi/160Mi"))
	assert.NotNil(t, s.e.TriedAt, "Git never gets the values that all pods have")
}

// Only what nodes and Kubernetes don't allow is a reason to propose untried values in Git.
func TestStep_NotPossible(t *testing.T) {
	const more, less = "400m//256Mi/256Mi", "100m//256Mi/256Mi"
	kubelet := func(kind corev1.PodConditionType, reason, message string) func(*sim) {
		return func(s *sim) { s.kubelet = &corev1.PodCondition{Type: kind, Reason: reason, Message: message} }
	}
	for name, tt := range map[string]struct {
		to    string
		set   func(*sim)
		cause string
	}{
		"deferred":              {more, kubelet(corev1.PodResizePending, corev1.PodReasonDeferred, "Node didn't have enough cpu"), "didn't have enough cpu"},
		"infeasible":            {more, kubelet(corev1.PodResizePending, corev1.PodReasonInfeasible, "static\npolicy"), "static policy"},
		"error":                 {more, kubelet(corev1.PodResizeInProgress, corev1.PodReasonError, "runtime says no"), "runtime says no"},
		"error with less":       {less, kubelet(corev1.PodResizeInProgress, corev1.PodReasonError, "runtime says no"), "runtime says no"},
		"refused by Kubernetes": {more, func(s *sim) { s.refuse = reasonRefused }, ""},
		"no room before":        {more, func(s *sim) { s.refuse = reasonNoRoom }, "no room"},
		"nodes can't be read":   {more, func(s *sim) { s.refuse = reasonNodesHidden }, ""},
		"node is too old": {more, func(s *sim) {
			for i := range s.w.pods {
				c := &s.w.pods[i].Status.ContainerStatuses[0]
				c.State.Running, c.Resources, c.AllocatedResources = &corev1.ContainerStateRunning{}, nil, nil
			}
		}, "can't change"},
		"the pod isn't ready either": {more, func(s *sim) { s.full = true; s.setReady(&s.w.pods[0], false) }, "no room"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSim(t, 2, trialFrom, tt.to)
			s.e.Automatic = true
			tt.set(s)
			s.until(failed)
			assert.Equal(t, notPossibleP, s.e.Reason, s.e.Message)
			assert.Contains(t, s.e.Message, tt.cause)
			assert.True(t, s.e.Untried)
			assert.Nil(t, s.e.ActiveAt)
			assert.Zero(t, s.undone)
			assert.Equal(t, 2, s.count(trialFrom), "%v", s.have())
		})
	}

	for name, tt := range map[string]struct {
		set    func(*sim)
		reason string
	}{
		"no answer": {func(s *sim) { s.kubelet = &corev1.PodCondition{Type: corev1.PodResizeInProgress} }, reasonIncomplete},
		"evicted, and no room later": {func(s *sim) {
			s.until(first)
			s.run(time.Minute)
			s.full = true
			s.newPod()
			s.newPod()
		}, reasonIncomplete},
		"one is pending": {func(s *sim) {
			s.full = true
			s.until(first)
			p := s.newPod()
			p.Status.Phase = corev1.PodPending
			s.setReady(p, false)
		}, reasonIncomplete},
		"one is missing": {func(s *sim) {
			s.full = true
			s.until(first)
			s.w.pods = s.w.pods[1:]
		}, reasonIncomplete},
		"not ready at the end": {func(s *sim) {
			s.until(first)
			s.run(time.Minute)
			for i := range s.w.pods {
				s.setReady(&s.w.pods[i], false)
			}
		}, reasonNotReady},
		"expired in a pause": {func(s *sim) { s.paused = true }, reasonExpired},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSim(t, 2, trialFrom, more)
			s.e.Automatic = true
			tt.set(s)
			s.until(failed)
			assert.Equal(t, tt.reason, s.e.Reason, s.e.Message)
			assert.Nil(t, s.e.TriedAt)
		})
	}

	t.Run("an earlier agent began it", func(t *testing.T) {
		s := newSim(t, 2, trialFrom, more)
		s.until(first)
		s.e.Untried, s.m, s.full = false, &memory{}, true
		s.w.pods = nil
		s.start("v1")
		s.start("v1")
		s.until(failed)
		assert.Equal(t, reasonIncomplete, s.e.Reason, "nobody knows whether a pod had them")
	})

	// What it knew about the pods is gone, and the hour is over.
	t.Run("another agent after an hour", func(t *testing.T) {
		s := newSim(t, 1, trialFrom, more)
		s.full = true
		s.until(first)
		s.run(59 * time.Minute)
		s.m, s.now = &memory{}, s.now.Add(5*time.Minute)
		s.until(failed)
		assert.Equal(t, notPossibleP, s.e.Reason, s.e.Message)
	})
}
