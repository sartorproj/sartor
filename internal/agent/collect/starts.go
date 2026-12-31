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

package collect

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// CapabilityPodStart is that of an agent that measures how long new pods take to be
// ready. It is off by default.
const CapabilityPodStart = "collector.pod-start/v1"

// maxStarts is how many of the last starts of a workload are sent. The server keeps
// the older ones.
const maxStarts = 50

// StartsOf adds a collector for the starts of pods. It watches all pods, but keeps
// only what it needs of them, and measures the workloads that one of collectors knows
// a ScaledObject for. It sends no pods.
func StartsOf(collectors []*Collector) *Collector {
	// It isn't called Pod, because the server would take that for a list of all pods.
	c := newCollector(targetkind.Object{Kind: agentlink.KindPodStarts, Resource: "pods", Versions: []string{"v1"}}, CapabilityPodStart, nil)
	s := &starts{Collector: c, pods: map[types.NamespacedName]*startingPod{}, measured: map[agentlink.Key][]agentlink.PodStart{}}
	for _, other := range collectors {
		if other.Capability == CapabilityScaledObject {
			s.scaled = other
		}
	}
	c.sink = s
	return c
}

// starts is the store of the reflector for pods.
type starts struct {
	*Collector
	scaled *Collector

	// Collector.mu guards these.
	pods     map[types.NamespacedName]*startingPod
	measured map[agentlink.Key][]agentlink.PodStart
}

// startingPod is what is kept of a pod.
type startingPod struct {
	metav1.ObjectMeta // for the store of the reflector

	kind, workload string
	// version is the hash of the pod template.
	version string
	// counts is true for a pod that was added to others of the same version.
	counts bool
	waited bool
	ready  *time.Time
	ending bool
}

var _ cache.TransformingStore = (*starts)(nil)

// Transformer implements cache.TransformingStore.
func (s *starts) Transformer() cache.TransformFunc {
	return func(obj any) (any, error) {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			return startingPodOf(u)
		}
		return obj, nil
	}
}

func startingPodOf(u *unstructured.Unstructured) (*startingPod, error) {
	var pod corev1.Pod
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &pod); err != nil {
		return nil, fmt.Errorf("pod %s/%s: %w", u.GetNamespace(), u.GetName(), err)
	}
	p := &startingPod{
		ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID, CreationTimestamp: pod.CreationTimestamp},
		ending:     pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed,
	}
	if owner := metav1.GetControllerOf(&pod); owner != nil {
		switch owner.Kind {
		case "ReplicaSet":
			p.version = pod.Labels["pod-template-hash"]
			if name, ok := strings.CutSuffix(owner.Name, "-"+p.version); ok && p.version != "" {
				p.kind, p.workload = "Deployment", name
			}
		case "StatefulSet":
			p.kind, p.workload, p.version = owner.Kind, owner.Name, pod.Labels["controller-revision-hash"]
		}
	}
	for _, c := range pod.Status.Conditions {
		switch {
		case c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable:
			p.waited = true
		case c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue:
			p.ready = &c.LastTransitionTime.Time
		}
	}
	return p, nil
}

// Add implements cache.Store.
func (s *starts) Add(obj any) error {
	v, err := s.Transformer()(obj)
	if err != nil {
		return err
	}
	pod := v.(*startingPod)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.see(pod)
}

// Update implements cache.Store.
func (s *starts) Update(obj any) error { return s.Add(obj) }

// see notes what is new about a pod. Only what the agent has seen itself counts: a pod
// that is ready already can have been so before.
func (s *starts) see(pod *startingPod) error {
	key := types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
	if pod.workload == "" {
		return nil
	}
	old := s.pods[key]
	if old != nil && old.UID != pod.UID {
		old = nil // A StatefulSet uses names again.
	}
	if old == nil {
		pod.counts = pod.ready == nil && !pod.ending && s.added(pod)
	} else {
		pod.counts, pod.waited = old.counts, old.waited || pod.waited
	}
	s.pods[key] = pod
	if !pod.counts || pod.ready == nil {
		return nil
	}
	pod.counts = false // Later it can only be ready again.
	took := pod.ready.Sub(pod.CreationTimestamp.Time)
	if took < 0 || !s.isScaled(pod) {
		return nil
	}
	return s.publish(pod, agentlink.PodStart{At: pod.CreationTimestamp.UTC(), Seconds: int64(took / time.Second), WaitedForNode: pod.waited})
}

// added reports whether a new pod makes a workload larger, or replaces a pod, but is
// no part of a rollout, whose pods can take longer: there is a ready one of the same
// version, and none of another.
func (s *starts) added(pod *startingPod) bool {
	same := false
	for _, p := range s.pods {
		if p.Namespace != pod.Namespace || p.kind != pod.kind || p.workload != pod.workload || p.ending || p.UID == pod.UID {
			continue
		}
		if p.version != pod.version {
			return false
		}
		same = same || p.ready != nil
	}
	return same
}

func (s *starts) isScaled(pod *startingPod) bool {
	found := false
	if s.scaled == nil {
		return false
	}
	s.scaled.Items(func(i *Item) {
		if found || i.Key.Namespace != pod.Namespace {
			return
		}
		var o struct {
			Spec struct {
				ScaleTargetRef struct{ Kind, Name string }
			}
		}
		if json.Unmarshal(i.Object.GetContent(), &o) == nil {
			ref := o.Spec.ScaleTargetRef
			found = ref.Name == pod.workload && (ref.Kind == pod.kind || ref.Kind == "" && pod.kind == "Deployment")
		}
	})
	return found
}

func (s *starts) publish(pod *startingPod, start agentlink.PodStart) error {
	key := agentlink.PodStartsKey(pod.Namespace, pod.kind, pod.workload)
	list := append(s.measured[key], start)
	list = slices.Clone(list[max(0, len(list)-maxStarts):])
	content, err := json.Marshal(agentlink.PodStarts{Starts: list})
	if err != nil {
		return err
	}
	item, err := itemWith(key, "v1alpha1", content)
	if err != nil {
		return err
	}
	s.measured[key], s.objects[key] = list, item
	return nil
}

// Delete implements cache.Store.
func (s *starts) Delete(obj any) error {
	o, ok := obj.(metav1.Object)
	if !ok {
		return fmt.Errorf("unexpected object %T", obj)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pods, types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()})
	return nil
}

// Replace implements cache.Store. What was measured stays.
func (s *starts) Replace(list []any, _ string) error {
	pods := make([]*startingPod, 0, len(list))
	there := make(map[types.NamespacedName]bool, len(list))
	for _, obj := range list {
		v, err := s.Transformer()(obj)
		if err != nil {
			return err
		}
		pod := v.(*startingPod)
		pods, there[types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}] = append(pods, pod), true
	}
	// Then those that others were added to come first.
	slices.SortStableFunc(pods, func(a, b *startingPod) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.pods {
		if !there[key] {
			delete(s.pods, key)
		}
	}
	for _, pod := range pods {
		if err := s.see(pod); err != nil {
			return err
		}
	}
	s.status.State, s.status.Message, s.status.Settled = active, "", true
	return nil
}

// Resync implements cache.Store.
func (s *starts) Resync() error { return nil }
