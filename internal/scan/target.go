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

package scan

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/workload"
)

const groupApps = "apps"

// target is a workload to analyze.
type target struct {
	*workload.Target
	id       autoscalingv1alpha1.TargetIdentity
	replicas int32
	// weight orders the targets by the size of their requests.
	weight float64
	// skip is the reason to skip it without an analysis, and note the message
	// for that. Without skip, note is shown with the result.
	skip, note string
}

// templates are the workloads that have the pod template of a resource.
type templates map[autoscalingv1alpha1.TargetIdentity]string

// targets returns the workloads of the snapshot, those with the largest
// requests first, so that a scan that runs out of time covers most of the
// cluster's cost. What a resource with a definition generated is left out,
// because the resource is there.
func (s *snapshot) targets(ctx context.Context, cluster string) []target {
	unreadable := map[autoscalingv1alpha1.TargetIdentity]error{}
	out, used := s.resources(ctx, cluster, unreadable)
	s.each(func(obj client.Object) {
		t, ok := newTarget(obj, cluster)
		if !ok {
			return
		}
		generated, note := s.owner(ctx, obj, t.id, unreadable)
		if generated {
			return
		}
		t.note = note
		if user := used[t.id]; user != "" {
			if t.replicas == 0 {
				return
			}
			t.note = user + " takes its pod template from this workload, so a change applies to both."
		}
		out = append(out, t)
	})
	for id, err := range unreadable {
		out = append(out, unread(id, err))
	}
	slices.SortFunc(out, func(a, b target) int {
		switch {
		case a.weight > b.weight:
			return -1
		case a.weight < b.weight:
			return 1
		}
		return strings.Compare(a.key(), b.key())
	})
	return out
}

// unread returns the entry for a resource that is not analyzed because of err.
func unread(id autoscalingv1alpha1.TargetIdentity, err error) target {
	t := target{id: id, skip: SkippedNotSupported, note: err.Error()}
	if errors.Is(err, workload.ErrForbidden) || targetkind.Forbidden(err) {
		t.skip = SkippedNoPermission
	}
	return t
}

func (t target) key() string {
	return workloadID(t.id.Namespace, t.id.Kind, t.id.Name, t.id.Component) + "/" + t.id.Group
}

// each calls f for every object of the snapshot.
func (s *snapshot) each(f func(client.Object)) {
	for _, byNamespace := range s.items {
		for _, objs := range byNamespace {
			for _, obj := range objs {
				if o, ok := obj.(client.Object); ok {
					f(o)
				}
			}
		}
	}
}

// resources returns the targets of the resources that have a definition.
func (s *snapshot) resources(ctx context.Context, cluster string, unreadable map[autoscalingv1alpha1.TargetIdentity]error) ([]target, templates) {
	var out []target
	used := templates{}
	if s.kinds == nil {
		return nil, used
	}
	s.each(func(o client.Object) {
		obj, ok := o.(*unstructured.Unstructured)
		if !ok {
			return
		}
		d := s.kinds.Lookup(obj.GroupVersionKind().GroupKind())
		if d == nil {
			return
		}
		id := autoscalingv1alpha1.TargetIdentity{Group: d.Group, Kind: d.Kind.Kind, Namespace: obj.GetNamespace(), Name: obj.GetName(), Cluster: cluster}
		if generated, _ := s.owner(ctx, obj, id, unreadable); generated {
			return
		}
		// Whatever creates Jobs has their pod template too.
		if gvk := obj.GroupVersionKind(); gvk.Group == "batch" && gvk.Kind == "Job" && metav1.GetControllerOf(obj) != nil {
			return
		}
		components, err := s.reader().Components(ctx, d, obj, cluster)
		if err != nil {
			out = append(out, unread(id, err))
			return
		}
		for _, c := range components {
			replicas := ptr.Deref(c.Replicas, 0)
			t := target{Target: c, id: c.ID, replicas: replicas, weight: weight(c.Containers, replicas)}
			switch {
			case c.Once:
				t.note = "The savings of this Job are not counted, because no other run of it is expected."
			case c.LastRuns() > 0:
				// How many pods run is only known from the metrics.
				t.weight = weight(c.Containers, 1)
			}
			out = append(out, t)
		}
		if !d.UsesTemplates() {
			return
		}
		views, err := d.View(obj)
		if err != nil {
			return
		}
		for _, v := range views {
			if v.Template != nil {
				used[autoscalingv1alpha1.TargetIdentity{
					Group: groupApps, Kind: v.Template.Kind, Namespace: id.Namespace, Name: v.Template.Name, Cluster: cluster,
				}] = d.Kind.Kind + " " + obj.GetName()
			}
		}
	})
	return out, used
}

// owner reports whether a resource with a definition generated the object. One
// that can't be read is added to unreadable. The note names an owner without a
// definition.
func (s *snapshot) owner(
	ctx context.Context, obj client.Object, id autoscalingv1alpha1.TargetIdentity, unreadable map[autoscalingv1alpha1.TargetIdentity]error,
) (generated bool, note string) {
	if s.kinds == nil || len(obj.GetOwnerReferences()) == 0 {
		return false, ""
	}
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(id.Group + "/v1")
	u.SetKind(id.Kind)
	u.SetNamespace(id.Namespace)
	u.SetName(id.Name)
	u.SetUID(obj.GetUID())
	u.SetOwnerReferences(obj.GetOwnerReferences())
	found, err := (&targetkind.Resolver{Registry: s.kinds, Get: targetkind.FromReader(s)}).Resolve(ctx, u)
	if err != nil {
		return false, fmt.Sprintf("It is not known what generated this workload: %v.", err)
	}
	if owner := workload.OwnerOf(found, id.Cluster); owner != nil {
		if owner.Unreadable != nil {
			owner.ID.Component = ""
			unreadable[owner.ID] = owner.Unreadable
		}
		return true, ""
	}
	if found.Unknown != nil {
		return false, fmt.Sprintf("%s %s manages this workload and can revert changes to it.", found.Unknown.Kind, found.Unknown.Name)
	}
	return false, ""
}

// newTarget returns the target for a Deployment, StatefulSet or DaemonSet.
func newTarget(obj runtime.Object, cluster string) (target, bool) {
	var kind string
	var replicas int32
	var pod *corev1.PodSpec
	switch o := obj.(type) {
	case *appsv1.Deployment:
		kind, replicas, pod = metricsapi.KindDeployment, ptr.Deref(o.Spec.Replicas, 1), &o.Spec.Template.Spec
	case *appsv1.StatefulSet:
		kind, replicas, pod = metricsapi.KindStatefulSet, ptr.Deref(o.Spec.Replicas, 1), &o.Spec.Template.Spec
	case *appsv1.DaemonSet:
		kind, replicas, pod = metricsapi.KindDaemonSet, o.Status.DesiredNumberScheduled, &o.Spec.Template.Spec
	default:
		return target{}, false
	}
	o := obj.(client.Object)
	id := autoscalingv1alpha1.TargetIdentity{Group: groupApps, Kind: kind, Namespace: o.GetNamespace(), Name: o.GetName(), Cluster: cluster}
	return target{
		Target: &workload.Target{ID: id, Metrics: metricsapi.Workload{Kind: kind, Name: id.Name, Cluster: cluster}},
		id:     id, replicas: replicas, weight: weight(pod.Containers, replicas),
	}, true
}

func weight(containers []corev1.Container, replicas int32) float64 {
	// A core costs roughly as much as 8 GiB of memory on every provider.
	const gibPerCore = 8
	total := 0.0
	for _, c := range containers {
		total += c.Resources.Requests.Cpu().AsApproximateFloat64()
		total += c.Resources.Requests.Memory().AsApproximateFloat64() / bytesPerGiB / gibPerCore
	}
	return total * float64(replicas)
}

// groupOf returns the API group of a workload for the report.
func groupOf(id autoscalingv1alpha1.TargetIdentity) string {
	if id.Group == groupApps {
		return ""
	}
	return id.Group
}
