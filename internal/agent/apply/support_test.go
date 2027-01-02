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
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/podvalues"
)

// served is what an API says it has. A group that isn't there doesn't exist.
type served map[string][]string

func (s served) ServerResourcesForGroupVersionWithContext(_ context.Context, groupVersion string) (*metav1.APIResourceList, error) {
	names, ok := s[groupVersion]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{}, groupVersion)
	}
	if names == nil {
		return nil, errAway
	}
	list := &metav1.APIResourceList{}
	for _, n := range names {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: n})
	}
	return list, nil
}

const admissionGroup = "admissionregistration.k8s.io/v1"

var (
	noResize    = served{"v1": {"pods", "pods/log"}, admissionGroup: {"validatingadmissionpolicies"}}
	runningOnly = served{"v1": {"pods", "pods/resize"}, admissionGroup: {"validatingadmissionpolicies"}}
	all         = served{"v1": {"pods", "pods/resize"}, admissionGroup: {"mutatingadmissionpolicies"}}
)

func TestDiscover(t *testing.T) {
	for name, tt := range map[string]struct {
		api  served
		want Support
		says []string
		err  error
	}{
		"1.32":              {api: noResize, says: []string{"cluster.no-resize/v1"}},
		"1.33":              {api: runningOnly, want: Support{Resize: true}, says: []string{"cluster.resize/v1"}},
		"1.36":              {api: all, want: Support{Resize: true, NewPods: true}, says: []string{"cluster.resize/v1", "cluster.new-pods/v1"}},
		"no such group":     {api: served{"v1": {"pods/resize"}}, want: Support{Resize: true}, says: []string{"cluster.resize/v1"}},
		"no answer":         {api: served{"v1": nil}, err: errAway},
		"half of an answer": {api: served{"v1": {"pods/resize"}, admissionGroup: nil}, err: errAway},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Discover(t.Context(), tt.api)
			require.ErrorIs(t, err, tt.err)
			assert.Equal(t, tt.want, got)
			if err == nil {
				assert.Equal(t, tt.says, got.Capabilities())
			}
		})
	}
}

func TestApplier_CheckAPI(t *testing.T) {
	a := reading(t, nil)
	check := func(api served) *autoscalingv1alpha1.AppliedNotice {
		a.Discovery = api
		s, problem := a.checkAPI(t.Context())
		a.condition.support = s
		return problem
	}
	p := check(served{"v1": nil})
	require.NotNil(t, p, "nobody knows yet")
	assert.Equal(t, reasonUnknown, p.Reason)
	assert.Nil(t, check(runningOnly), "it doesn't need the policy")
	assert.True(t, a.onlyRunning())
	assert.Nil(t, check(served{"v1": nil}), "what it had before counts")
	assert.True(t, a.onlyRunning())
	assert.Equal(t, reasonNoResize, check(noResize).Reason)
	assert.NotEmpty(t, check(all), "an upgrade needs the policy")
	assert.False(t, a.onlyRunning())
}

func only(t *testing.T, pods int, to string) *sim {
	s := newSim(t, pods, "200m//256Mi/256Mi", to)
	s.onlyRunning = true
	return s
}

// grow starts a pod and gives it time to become one that counts.
func (s *sim) grow() {
	s.w.wanted++
	s.start("v1")
}

func TestStep_OnlyRunning(t *testing.T) {
	const git, to = "200m//256Mi/256Mi", "120m//256Mi/256Mi"
	s := only(t, 4, to)
	s.until(batches)
	assert.True(t, s.e.Active, "new pods get the values soon after they start")
	s.until(watching)
	assert.Equal(t, 4, s.count(to))
	assert.Equal(t, git, s.fresh(), "a new pod comes with what the workload has")
	s.newPod()
	s.run(3 * time.Minute)
	assert.Equal(t, 4, s.count(to))
	s.every = time.Minute
	s.until(done)
	s.every = 5 * time.Second

	// A long time after that, pods still come and go.
	s.now = s.now.Add(30 * 24 * time.Hour)
	for range 4 {
		s.newPod()
	}
	writes := s.writes
	s.run(time.Minute)
	assert.Equal(t, writes+1, s.writes, "not all at once")
	s.run(8 * time.Minute)
	assert.Equal(t, 4, s.count(to))
	assert.Equal(t, done, s.e.Phase)
	assert.EqualValues(t, 4, s.e.Live)

	s.paused = true
	s.grow()
	s.run(5 * time.Minute)
	assert.Equal(t, 1, s.count(git), "a pause counts here too")
	s.paused, s.w.rolling = false, true
	s.run(5 * time.Minute)
	assert.Equal(t, 1, s.count(git), "and a rollout")
	s.w.rolling, s.w.obstacle = false, &obstacle{final: true, reason: "OtherAutoscaler"}
	s.run(5 * time.Minute)
	assert.Equal(t, 1, s.count(git), "and another autoscaler")
	s.w.obstacle = nil
	s.run(5 * time.Minute)
	assert.Equal(t, 5, s.count(to))

	undo(&s.e, false, "", s.now)
	s.run(time.Minute)
	assert.Equal(t, undoneP, s.e.Phase)
	assert.Equal(t, 5, s.count(git))
	s.grow()
	s.run(time.Hour)
	assert.Equal(t, 6, s.count(git))
}

func TestStep_OnlyRunning_SomebodyElse(t *testing.T) {
	s := only(t, 3, "120m//256Mi/256Mi")
	s.every = time.Minute
	s.until(done)
	s.now = s.now.Add(time.Hour)
	s.resizeBy(&s.w.pods[0], "other", parsed("300m//256Mi/256Mi"))
	writes := s.writes
	s.run(time.Hour)
	assert.Equal(t, failed, s.e.Phase)
	assert.Equal(t, reasonOthers, s.e.Reason)
	assert.False(t, s.e.Active, "new pods are left alone as well")
	s.grow()
	s.run(time.Hour)
	assert.Equal(t, writes, s.writes)
}

func TestStep_OnlyRunning_Rollout(t *testing.T) {
	const git, to = "200m//256Mi/256Mi", "120m//256Mi/256Mi"
	s := only(t, 8, to)
	s.until(batches)
	s.run(3 * time.Minute)
	writes := s.writes
	s.w.rolling = true
	for range 8 {
		s.w.pods = s.w.pods[1:]
		s.start("v2")
		s.run(time.Minute)
	}
	assert.Equal(t, writes, s.writes, "nothing is changed during a rollout")
	assert.Equal(t, reasonRollout, s.e.Reason)
	s.w.rolling = false
	s.until(watching)
	assert.Equal(t, 8, s.count(to))
}

// A node that never has room ends the change with a result.
func TestStep_Stuck(t *testing.T) {
	const git, to = "200m//256Mi/256Mi", "400m//256Mi/256Mi"
	t.Run("no pod", func(t *testing.T) {
		s := only(t, 3, to)
		s.full = true
		s.run(2 * time.Hour)
		assert.Equal(t, failed, s.e.Phase)
		assert.Equal(t, notPossibleP, s.e.Reason)
		assert.False(t, s.e.Active, "nobody has seen a pod with the values")
		assert.Equal(t, 3, s.count(git))
	})
	t.Run("no pod, automatic", func(t *testing.T) {
		s := newSim(t, 3, git, to)
		s.e.Automatic, s.full, s.every = true, true, time.Minute
		s.run(2 * time.Hour)
		assert.Equal(t, failed, s.e.Phase)
		assert.Equal(t, notPossibleP, s.e.Reason)
		assert.False(t, s.e.Active, "new pods don't get what no pod has shown to be good")
		assert.Equal(t, git, s.fresh())
	})
	for name, set := range map[string]func(*sim){
		"only running": func(s *sim) { s.onlyRunning = true },
		"automatic":    func(s *sim) { s.e.Automatic = true },
	} {
		t.Run("some pods, "+name, func(t *testing.T) {
			s := newSim(t, 4, git, to)
			set(s)
			s.until(batches)
			s.full = true
			s.every = time.Minute
			s.run(23 * time.Hour)
			assert.Equal(t, waiting, s.e.Phase)
			s.run(2 * time.Hour)
			assert.Equal(t, failed, s.e.Phase)
			assert.Equal(t, reasonIncomplete, s.e.Reason)
			assert.Contains(t, s.e.Message, "1 of 4 pods have the values")
			assert.Contains(t, s.e.Message, "no room")
			assert.True(t, s.e.Active)
			writes := s.writes
			s.full = false
			s.run(3 * time.Hour)
			assert.Equal(t, writes, s.writes, "it has stopped trying")
			s.newPod()
			s.run(10 * time.Minute)
			assert.Equal(t, 1, s.count(to), "the one that had them is gone, and the new one has them")
		})
	}
	t.Run("approved by a person", func(t *testing.T) {
		s := newSim(t, 4, git, to)
		s.until(batches)
		s.full, s.every = true, time.Minute
		s.run(48 * time.Hour)
		assert.Equal(t, waiting, s.e.Phase, "as before")
	})
	t.Run("less memory isn't stuck", func(t *testing.T) {
		s := newSim(t, 4, git, "200m//160Mi/160Mi")
		s.e.Automatic, s.every = true, time.Minute
		s.run(72 * time.Hour)
		assert.Equal(t, waiting, s.e.Phase)
	})
}

// Kubernetes 1.33 refuses to take back a memory limit that waits for room.
func TestStep_RequestStays(t *testing.T) {
	s := newSim(t, 2, "200m//256Mi/256Mi", "200m//512Mi/512Mi")
	s.e.Automatic = true
	s.full = true
	s.until(first)
	s.run(5 * time.Second)
	require.Equal(t, 1, s.count("200m//512Mi/512Mi"))
	p := &s.w.pods[0]
	// It is refused each time, so the pod keeps the request.
	for range 200 {
		if d := s.look(); len(d.pods) > 0 && d.pods[0].back {
			s.m.block(p, reasonRefused, "refused", s.now.Add(defaultTiming.blocked))
			s.writes++
		}
		s.now = s.now.Add(5 * time.Second)
		s.settle()
	}
	assert.LessOrEqual(t, s.writes, 3, "it isn't asked every few seconds")
	assert.Contains(t, s.notices(), reasonStays)
	assert.False(t, s.e.Active, "no pod has shown how it does with the values")
}

// look is a step whose writes of pods don't happen.
func (s *sim) look() decision {
	d := step(defaultTiming, state{now: s.now, entry: s.e, workload: s.w, memory: s.m, slot: true, limits: s.limits, onlyRunning: s.onlyRunning})
	s.e = d.entry
	return d
}

func TestStep_NoAnswer(t *testing.T) {
	s := newSim(t, 2, "200m//256Mi/256Mi", "400m//256Mi/256Mi")
	s.until(first)
	s.run(5 * time.Second)
	require.Equal(t, 1, s.writes)
	// The kubelet doesn't say anything, as in Kubernetes 1.33 right after a change.
	p := &s.w.pods[0]
	p.Status.ObservedGeneration = 0
	p.Status.ContainerStatuses[0].Resources = new(resourcesOf("200m//256Mi/256Mi"))
	p.Status.ContainerStatuses[0].AllocatedResources = p.Status.ContainerStatuses[0].Resources.Requests
	for range 60 {
		d := s.look()
		assert.False(t, s.e.Active, "nothing shows that the pod has the values")
		if len(d.pods) > 0 {
			assert.True(t, d.pods[0].back)
			assert.Equal(t, "200m//256Mi/256Mi", brief(d.pods[0].next["app"]))
			return
		}
		s.now = s.now.Add(30 * time.Second)
	}
	t.Error("it was never taken back")
}

// The values are only checked against what one pod has, so a full quota can come later.
func TestStep_OnlyRunning_Quota(t *testing.T) {
	s := only(t, 3, "400m//256Mi/256Mi")
	s.until(watching)
	s.w.rejected, s.w.rejectedReason = s.now, "admission webhook: not today"
	s.run(5 * time.Minute)
	assert.Equal(t, watching, s.e.Phase, "new pods come with what the workload has, so it isn't because of the values")
	s.w.rejected, s.w.rejectedReason = s.now, "exceeded quota: small"
	s.run(5 * time.Minute)
	assert.Equal(t, undoneP, s.e.Phase)
	assert.Equal(t, 3, s.count("200m//256Mi/256Mi"))
}

func TestStep_OldNode(t *testing.T) {
	s := only(t, 2, "120m//256Mi/256Mi")
	for i := range s.w.pods {
		c := &s.w.pods[i].Status.ContainerStatuses[0]
		c.State.Running, c.Resources, c.AllocatedResources = &corev1.ContainerStateRunning{}, nil, nil
	}
	for range 1000 {
		assert.Empty(t, s.look().pods)
		s.now = s.now.Add(5 * time.Second)
	}
	assert.Equal(t, failed, s.e.Phase)
	assert.Equal(t, map[string]int32{reasonOldNode: 2}, s.notices())
}

// What the kubelet says right after a change, in Kubernetes 1.33.
func TestResizing_Status(t *testing.T) {
	pod := func(spec, reserved, status string) *corev1.Pod {
		r := resourcesOf(status)
		return &corev1.Pod{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: resourcesOf(spec)}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{
				{Name: "other"}, {Name: "app", Resources: &r, AllocatedResources: resourcesOf(reserved).Requests}}},
		}
	}
	for name, tt := range map[string]struct {
		spec, status string
		want         resize
		// reserved is spec when it is empty.
		reserved string
	}{
		"same":              {"200m/400m/256Mi/256Mi", "200m/400m/256Mi/256Mi", resizeDone, ""},
		"cpu request":       {"150m//256Mi/256Mi", "200m//256Mi/256Mi", resizeGoing, ""},
		"cpu limit":         {"200m/300m/256Mi/256Mi", "200m/400m/256Mi/256Mi", resizeGoing, ""},
		"memory limit":      {"200m//512Mi/512Mi", "200m//512Mi/256Mi", resizeGoing, ""},
		"memory request":    {"200m//512Mi/512Mi", "200m//256Mi/512Mi", resizeGoing, ""},
		"shares are coarse": {"151m//256Mi/256Mi", "150m//256Mi/256Mi", resizeDone, ""},
		"very little":       {"2m/5m/256Mi/256Mi", "3m/10m/256Mi/256Mi", resizeDone, ""},
		"from very little":  {"50m/5m/256Mi/256Mi", "3m/10m/256Mi/256Mi", resizeGoing, ""},
		"a page":            {"200m//256Mi/268435457", "200m//256Mi/256Mi", resizeDone, ""},
		"limits only":       {"200m/200m/256Mi/256Mi", "200m/200m/256Mi/256Mi", resizeDone, ""},
		"limit isn't named": {"200m/200m/256Mi/256Mi", "200m//256Mi/256Mi", resizeDone, ""},
		"not reserved yet":  {"5m//256Mi/256Mi", "5m//256Mi/256Mi", resizeGoing, "8m//256Mi/256Mi"},
		"nearly reserved":   {"200m//256Mi/256Mi", "200m//256Mi/256Mi", resizeGoing, "200m//268435455/256Mi"},
	} {
		t.Run(name, func(t *testing.T) {
			is, _ := resizing(pod(tt.spec, cmp.Or(tt.reserved, tt.spec), tt.status))
			assert.Equal(t, tt.want, is)
		})
	}
}

func TestWorkload_NeedsNewPods(t *testing.T) {
	restarts := []corev1.ContainerResizePolicy{{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.RestartContainer}}
	for name, tt := range map[string]struct {
		template, from, to string
		policy             []corev1.ContainerResizePolicy
		sidecar            string
		want               string
	}{
		"less cpu":             {template: "200m//256Mi/256Mi", to: "100m//256Mi/256Mi"},
		"more memory":          {template: "200m//256Mi/256Mi", to: "200m//512Mi/512Mi"},
		"less memory":          {template: "200m//256Mi/256Mi", to: "200m//128Mi/128Mi", want: podvalues.LessMemory},
		"less than before":     {template: "200m//256Mi/256Mi", from: "200m//512Mi/512Mi", to: "200m//300Mi/300Mi", want: podvalues.LessMemory},
		"restart":              {template: "200m//256Mi/256Mi", to: "100m//256Mi/256Mi", policy: restarts, want: podvalues.Restarts},
		"restart for the rest": {template: "200m//256Mi/256Mi", to: "200m//300Mi/300Mi", policy: restarts},
		"class":                {template: "200m/200m/256Mi/256Mi", to: "100m/200m/256Mi/256Mi", want: podvalues.OtherClass},
		"same class":           {template: "200m/200m/256Mi/256Mi", to: "100m/100m/256Mi/256Mi"},
		"with a sidecar":       {template: "200m/200m/256Mi/256Mi", to: "100m/200m/256Mi/256Mi", sidecar: "10m//10Mi/"},
		"requests only":        {template: "200m//256Mi/", to: "100m//300Mi/"},
		"limits only":          {template: "200m/200m//", to: "100m/100m//"},
	} {
		t.Run(name, func(t *testing.T) {
			w := &workload{template: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: resourcesOf(tt.template), ResizePolicy: tt.policy}}}}
			if tt.sidecar != "" {
				w.template.InitContainers = []corev1.Container{{Name: "proxy", RestartPolicy: new(corev1.ContainerRestartPolicyAlways), Resources: resourcesOf(tt.sidecar)}}
			}
			if tt.from == "" {
				tt.from = tt.template
			}
			cs := containers{"app": {Template: parsed(tt.template), From: parsed(tt.from), To: parsed(tt.to)}}
			if got := w.needsNewPods(cs); tt.want == "" {
				assert.Empty(t, got)
			} else {
				assert.Contains(t, got, tt.want)
			}
		})
	}
}

// TestWorkload_NeedsNewPods_Others has a container that the change doesn't name, and keeps its values.
func TestWorkload_NeedsNewPods_Others(t *testing.T) {
	w := &workload{template: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "app", Resources: resourcesOf("200m/200m/256Mi/256Mi")}, {Name: "proxy", Resources: resourcesOf("10m//10Mi/")},
	}}}
	change := containers{"app": {Template: parsed("200m/200m/256Mi/256Mi"), From: parsed("200m/200m/256Mi/256Mi"), To: parsed("100m/200m/256Mi/256Mi")}}
	assert.Empty(t, w.needsNewPods(change), "the pod is Burstable because of the other one")
	w.template.Containers[1].Resources = resourcesOf("10m/10m/10Mi/10Mi")
	assert.Contains(t, w.needsNewPods(change), podvalues.OtherClass)
}

func hpaOf(target string, m autoscalingv2.MetricSpec) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "scaler"},
		Spec:       autoscalingv2.HorizontalPodAutoscalerSpec{ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: kindDaemonSet, Name: target}, Metrics: []autoscalingv2.MetricSpec{m}},
	}
}

func TestReader_HorizontalPodAutoscaler(t *testing.T) {
	percent := autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: new(int32(70))}
	amount := autoscalingv2.MetricTarget{Type: autoscalingv2.AverageValueMetricType, AverageValue: new(resource.MustParse("1"))}
	pod := func(name corev1.ResourceName, t autoscalingv2.MetricTarget) autoscalingv2.MetricSpec {
		return autoscalingv2.MetricSpec{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: name, Target: t}}
	}
	container := func(name string) autoscalingv2.MetricSpec {
		return autoscalingv2.MetricSpec{Type: autoscalingv2.ContainerResourceMetricSourceType,
			ContainerResource: &autoscalingv2.ContainerResourceMetricSource{Name: corev1.ResourceCPU, Container: name, Target: percent}}
	}
	const lessCPU, moreMemory = "100m//256Mi/256Mi", "200m//512Mi/512Mi"
	for name, tt := range map[string]struct {
		hpa      client.Object
		to       string
		approved bool
		only     bool
		blocked  bool
	}{
		"cpu in percent":             {hpa: hpaOf("logs", pod("cpu", percent)), to: lessCPU, blocked: true},
		"cpu, but memory changes":    {hpa: hpaOf("logs", pod("cpu", percent)), to: moreMemory},
		"memory in percent":          {hpa: hpaOf("logs", pod("memory", percent)), to: moreMemory, blocked: true},
		"cpu as an amount":           {hpa: hpaOf("logs", pod("cpu", amount)), to: lessCPU},
		"cpu of the container":       {hpa: hpaOf("logs", container("app")), to: lessCPU, blocked: true},
		"cpu of another container":   {hpa: hpaOf("logs", container("proxy")), to: lessCPU},
		"of another workload":        {hpa: hpaOf("metrics", pod("cpu", percent)), to: lessCPU},
		"somebody has approved it":   {hpa: hpaOf("logs", pod("cpu", percent)), to: lessCPU, approved: true},
		"approved, but only running": {hpa: hpaOf("logs", pod("cpu", percent)), to: lessCPU, approved: true, only: true, blocked: true},
	} {
		t.Run(name, func(t *testing.T) {
			a := reading(t, nil, tt.hpa, daemonSet(), namespace())
			a.condition.support = &Support{Resize: true, NewPods: !tt.only}
			w, err := a.workload(t.Context(), kindDaemonSet, "shop", "logs")
			require.NoError(t, err)
			git := parsed("200m//256Mi/256Mi")
			o, err := a.readObstacle(t.Context(), w, &autoscalingv1alpha1.AppliedWorkload{
				Automatic: !tt.approved, Containers: containers{"app": {Template: git, From: git, To: parsed(tt.to)}}})
			require.NoError(t, err)
			if !tt.blocked {
				assert.Nil(t, o)
				return
			}
			require.NotNil(t, o)
			assert.Equal(t, "HorizontalPodAutoscaler", o.reason)
			assert.Contains(t, o.message, "scaler")
		})
	}
	a := reading(t, func(o any) error {
		if _, ok := o.(*autoscalingv2.HorizontalPodAutoscalerList); ok {
			return errAway
		}
		return nil
	}, daemonSet(), namespace())
	w, err := a.workload(t.Context(), kindDaemonSet, "shop", "logs")
	require.NoError(t, err)
	_, err = a.readObstacle(t.Context(), w, &autoscalingv1alpha1.AppliedWorkload{Automatic: true})
	assert.True(t, errors.Is(err, errAway), "nothing is decided without knowing")
}

// The same with a real API server. Nothing changes new pods, because there is no policy.
func TestApplier_OnlyRunning(t *testing.T) {
	w := newWorld(t)
	a := w.applier(w.client())
	a.Discovery = runningOnly
	policy, err := Policy()
	require.NoError(t, err)
	require.NoError(t, w.admin.Delete(t.Context(), policy))
	require.NoError(t, w.admin.Delete(t.Context(), Binding([]string{"shop"})))
	w.run(a)
	const after = "120m//300Mi/300Mi"
	d := w.deploy("shop", "cart", 3, before)
	assert.ErrorContains(t, a.Apply(t.Context(), change(d, 1, before, "200m//160Mi/160Mi")), "has to change in Git")
	require.NoError(t, a.Apply(t.Context(), change(d, 1, before, after)))
	w.until("cart", done)
	assert.Equal(t, []string{after, after, after}, w.values("cart"))

	w.kill(&w.pods("shop", "cart")[0])
	n := w.pod(d)
	assert.Equal(t, before, brief(valuesOf(n.Spec.Containers[0].Resources)))
	assert.Eventually(t, func() bool {
		for _, v := range w.values("cart") {
			if v != after {
				return false
			}
		}
		return true
	}, 10*time.Second, 50*time.Millisecond, "the new pod gets them too")
	require.NoError(t, a.Undo(t.Context(), undoOf(d, "c1")))
	w.until("cart", undoneP)
	assert.False(t, w.entry("cart").Active)
	for _, v := range w.values("cart") {
		assert.Equal(t, "200m//300Mi/300Mi", v, "memory isn't taken from a running pod")
	}
}

func TestApplier_NoResize(t *testing.T) {
	w := newWorld(t)
	a := w.applier(w.client())
	a.Discovery = noResize
	a.check(t.Context())
	d := w.deploy("shop", "cart", 1, before)
	err := a.Apply(t.Context(), change(d, 1, before, "120m//256Mi/256Mi"))
	assert.ErrorContains(t, err, "pods/resize")
	assert.True(t, Refused(err))
}

// A pod whose node Sartor is emptying stays as it is, and that counts neither for nor against a change.
func TestStep_Drained(t *testing.T) {
	const git, to = "200m//256Mi/256Mi", "400m//256Mi/256Mi"
	on := func(s *sim, pod int) {
		s.w.pods[pod].Spec.NodeName, s.m.drained = "drained", map[string]bool{"drained": true}
	}
	moved := func(s *sim) { s.newPod(); s.m.drained = nil }

	// The others don't get more either, because the pods of the node need the room.
	s := newSim(t, 3, git, to)
	on(s, 0)
	s.run(20 * time.Minute)
	assert.Equal(t, map[string]int32{reasonDrained: 3}, s.notices())
	assert.Equal(t, 3, s.count(git))
	assert.Zero(t, s.writes)
	moved(s)
	s.until(watching)
	assert.Equal(t, 3, s.count(to))

	s = newSim(t, 3, git, to)
	s.until(batches)
	had := s.count(to)
	on(s, 0)
	s.run(20 * time.Minute)
	assert.Equal(t, had, s.count(to))
	s.m.drained = nil // The drain was taken back.
	s.until(watching)
	assert.Equal(t, 3, s.count(to))

	// Limits take no room.
	s = newSim(t, 2, "200m/500m/256Mi/256Mi", "200m/1/256Mi/256Mi")
	on(s, 0)
	s.until(waiting)
	assert.Equal(t, []string{"200m/500m/256Mi/256Mi", "200m/1/256Mi/256Mi"}, s.have())

	// No other pod can show whether the values are good, so new ones don't get them yet.
	for _, running := range []bool{false, true} {
		s = newSim(t, 1, git, to)
		s.onlyRunning = running
		on(s, 0)
		s.run(20 * time.Minute)
		assert.Equal(t, first, s.e.Phase)
		assert.False(t, s.e.Active)
		assert.Zero(t, s.writes)
		moved(s)
		s.run(time.Minute)
		assert.Equal(t, 1, s.count(to))
		s.until(done)
	}

	// Waiting for a drain doesn't count, however long it is.
	s = newSim(t, 1, git, to)
	on(s, 0)
	s.run(3 * time.Hour)
	assert.Equal(t, first, s.e.Phase)
	moved(s)
	s.until(done)
	assert.Equal(t, 1, s.count(to))

	s = newSim(t, 1, git, to)
	on(s, 0)
	s.run(3 * time.Hour)
	moved(s)
	s.m.spared = time.Time{} // The agent has started again.
	s.until(done)
	assert.Equal(t, 1, s.count(to))

	// A pending replacement after an eviction is tried before new pods get the values.
	s = newSim(t, 1, git, to)
	on(s, 0)
	s.run(5 * time.Minute)
	p := s.newPod()
	p.Status.Phase = corev1.PodPending
	s.setReady(p, false)
	s.m.drained = nil
	s.run(10 * time.Minute)
	assert.Equal(t, first, s.e.Phase)
	assert.False(t, s.e.Active)
	p.Status.Phase = corev1.PodRunning
	s.setReady(p, true)
	s.until(done)
	assert.Equal(t, 1, s.count(to))

	// An automatic change doesn't give up because of a drain.
	s = newSim(t, 3, git, to)
	s.e.Automatic = true
	s.until(batches)
	s.paused, s.every = true, time.Minute
	s.run(25 * time.Hour)
	s.paused, s.every = false, 5*time.Second
	on(s, 2)
	s.run(10 * time.Minute)
	assert.Equal(t, waiting, s.e.Phase)
	s.m.drained = nil
	s.until(watching)
	assert.Equal(t, 3, s.count(to))

	// Undoing waits for it too.
	s = newSim(t, 2, git, to)
	s.until(watching)
	s.restart(&s.w.pods[1], reasonOOM)
	takeBack(&s.e, false, false, false)
	s.e.Phase, s.e.Since = undoing, metav1.NewTime(s.now)
	on(s, 0)
	s.run(30 * time.Minute)
	assert.Equal(t, undoing, s.e.Phase)
	assert.Equal(t, []string{to, git}, s.have())
	assert.Equal(t, map[string]int32{reasonDrained: 1}, s.notices())
	moved(s)
	s.until(undoneP)
	assert.Equal(t, 2, s.count(git))
}

// drainsOf says which nodes are emptied, each time somebody asks.
type drainsOf func() (map[string]bool, error)

func (d drainsOf) Spare(_ context.Context, fn func(map[string]bool) error) error {
	drained, err := d()
	if err != nil {
		return err
	}
	return fn(drained)
}

// A drain that begins after the agent has decided to change a pod comes first, and nothing is changed
// while it isn't known what is emptied.
func TestApplier_DrainedMeanwhile(t *testing.T) {
	w := newWorld(t)
	a := w.applier(w.client())
	var away, over atomic.Bool
	var node atomic.Value
	node.Store("n")
	away.Store(true)
	asked := 0
	a.Drains = drainsOf(func() (map[string]bool, error) {
		if away.Load() {
			return nil, errAway
		}
		asked++
		if over.Load() || asked%2 != 0 {
			return nil, nil
		}
		return map[string]bool{node.Load().(string): true}, nil
	})
	w.run(a)
	const git, to = "200m//256Mi/256Mi", "300m//256Mi/256Mi"
	d := w.deploy("shop", "cart", 2, git)
	require.NoError(t, a.Apply(t.Context(), change(d, 1, git, to)))
	time.Sleep(time.Second)
	assert.Equal(t, checking, w.entry("cart").Phase)
	away.Store(false)
	w.until("cart", first)
	time.Sleep(time.Second)
	assert.Equal(t, []string{git, git}, w.values("cart"))
	assert.Equal(t, first, w.entry("cart").Phase)
	node.Store("another") // Its pods need the room here.
	time.Sleep(time.Second)
	assert.Equal(t, []string{git, git}, w.values("cart"))
	over.Store(true)
	w.until("cart", done)
	assert.Equal(t, []string{to, to}, w.values("cart"))
}

func TestReplaced(t *testing.T) {
	entry := func(active string) autoscalingv1alpha1.AppliedWorkload {
		c := autoscalingv1alpha1.AppliedContainer{Template: parsed("200m//1Gi/1Gi"), From: parsed("200m//1Gi/1Gi"), To: parsed("100m//2Gi/2Gi")}
		if active != "" {
			c.NewPods = new(parsed(active))
		}
		return autoscalingv1alpha1.AppliedWorkload{Phase: done, Active: active != "", Containers: containers{"app": c}}
	}
	replaced := func(e autoscalingv1alpha1.AppliedWorkload) func(string, string, *corev1.Pod) *corev1.Pod {
		r := autoscalingv1alpha1.AppliedResources{ObjectMeta: metav1.ObjectMeta{Namespace: "shop"}}
		r.Workloads = map[string]autoscalingv1alpha1.AppliedWorkload{"StatefulSet/cart": e}
		return Replaced([]autoscalingv1alpha1.AppliedResources{r})
	}
	for _, r := range []struct{ active, have, want string }{
		{"", "100m//2Gi/2Gi", "200m//2Gi/2Gi"}, // It was changed in place, and a new one comes with what is in Git.
		{"", "300m//2Gi/2Gi", "300m//2Gi/2Gi"},
		{"100m//2Gi/2Gi", "100m//1Gi/1Gi", "200m//2Gi/1Gi"},
		{"", "///", "200m//1Gi/"},
	} {
		p := podOf("shop", "StatefulSet", "cart", "app="+r.have, "proxy=50m//64Mi/")
		if r.have == "///" {
			p.Spec.Containers[0].Resources.Requests = nil
		}
		before := p.DeepCopy()
		next := replaced(entry(r.active))("StatefulSet", "cart", p)
		require.NotNil(t, next)
		assert.Equal(t, r.want, brief(valuesOf(next.Spec.Containers[0].Resources)), r.have)
		assert.Equal(t, before.Spec.Containers[1].Resources, next.Spec.Containers[1].Resources)
		assert.Equal(t, before, p)
		p.Namespace = "other"
		assert.Nil(t, replaced(entry(""))("StatefulSet", "cart", p))
	}

	p := podOf("shop", "StatefulSet", "cart", "app=100m//1Gi/1Gi")
	asks := func(e autoscalingv1alpha1.AppliedWorkload, stopped bool) string {
		r := autoscalingv1alpha1.AppliedResources{ObjectMeta: metav1.ObjectMeta{Namespace: "shop"}, Stopped: stopped}
		r.Workloads = map[string]autoscalingv1alpha1.AppliedWorkload{"StatefulSet/cart": e}
		next := Replaced([]autoscalingv1alpha1.AppliedResources{r})("StatefulSet", "cart", p)
		if next == nil {
			return ""
		}
		return brief(valuesOf(next.Spec.Containers[0].Resources))
	}
	e := entry("100m//2Gi/2Gi")
	assert.Equal(t, "200m//1Gi/1Gi", asks(e, true), "nothing is given to new pods after a stop")
	assert.NotNil(t, e.Containers["app"].NewPods, "the record isn't ours")
	e = entry("")
	e.Phase = first
	assert.Equal(t, "200m//2Gi/1Gi", asks(e, false), "it can become what new pods get")
	e.Phase = undoing
	assert.Equal(t, "200m//1Gi/1Gi", asks(e, false))
	e.Phase, e.Live = superseded, 1
	assert.Equal(t, "200m//1Gi/1Gi", asks(e, false))
	e.Live = 0
	assert.Empty(t, asks(e, false), "the workload has other values now")
}

func TestReview_DrainThenNoPod(t *testing.T) {
	const git, to = "200m//256Mi/256Mi", "400m//256Mi/256Mi"
	for _, wait := range []time.Duration{30 * time.Minute, 90 * time.Minute} {
		s := newSim(t, 1, git, to)
		s.w.kind = kindStatefulSet
		s.w.pods[0].Spec.NodeName, s.m.drained = "drained", map[string]bool{"drained": true}
		s.run(wait)
		require.Equal(t, first, s.e.Phase)
		require.Equal(t, map[string]int32{reasonDrained: 1}, s.notices())
		s.w.pods = nil
		s.run(20 * time.Second)
		if assert.NotEqual(t, failed, s.e.Phase, "waited %s", wait) {
			s.start("v1")
			s.m.drained = nil
			s.until(done)
		}
	}
}

func TestReview_DrainThenRollout(t *testing.T) {
	const git, to = "200m//256Mi/256Mi", "400m//256Mi/256Mi"
	for _, paused := range []bool{true, false} {
		s := newSim(t, 3, git, to)
		s.until(first)
		if paused {
			s.paused = true
		} else {
			s.m.drained = map[string]bool{"another": true}
		}
		s.run(90 * time.Minute)
		s.paused, s.m.drained = false, nil
		s.w.rolling = true
		s.run(20 * time.Second)
		assert.Equal(t, checking, s.e.Phase, "paused=%v", paused)
	}
}

func TestReview_TakeBackOnDrainedNode(t *testing.T) {
	const git, to = "200m//256Mi/256Mi", "400m//256Mi/256Mi"
	s := newSim(t, 2, git, to)
	s.until(first)
	s.step()
	s.full = true
	s.settle()
	s.w.rolling = true
	s.now = s.now.Add(5 * time.Second)
	s.step()
	require.Equal(t, checking, s.e.Phase)
	s.w.obstacle = &obstacle{final: true, reason: "OptedOut", message: "x"}
	s.m.drained = map[string]bool{"n": true}
	d := step(defaultTiming, state{now: s.now, entry: s.e, workload: s.w, memory: s.m, slot: true, limits: s.limits})
	for _, w := range d.pods {
		assert.False(t, s.m.drained[w.pod.Spec.NodeName], "Applier.spare skips this write: %s", w.pod.Name)
	}
	s.e = d.entry
	d = step(defaultTiming, state{now: s.now.Add(5 * time.Second), entry: s.e, workload: s.w, memory: s.m, slot: true, limits: s.limits})
	assert.NotEqual(t, failed, d.entry.Phase)
}

func TestReview_ReplacementKeepsLess(t *testing.T) {
	const git, to = "200m//256Mi/256Mi", "200m//512Mi/512Mi"
	s := newSim(t, 2, git, to)
	s.onlyRunning = true
	s.until(done)
	require.Equal(t, 2, s.count(to))
	s.newPod()
	s.run(5 * time.Minute)
	s.m.drained = map[string]bool{"drained": true}
	s.newPod()
	s.run(90 * time.Minute)
	s.restart(&s.w.pods[1], reasonOOM)
	s.run(5 * time.Minute)
	assert.Equal(t, 2, s.count(to))
}
