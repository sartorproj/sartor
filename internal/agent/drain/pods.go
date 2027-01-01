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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/nodes/collect"
)

// counted are the workloads that say how many pods they want.
var counted = map[schema.GroupKind]string{
	{Group: "apps", Kind: "Deployment"}:     "v1",
	{Group: "apps", Kind: "StatefulSet"}:    "v1",
	{Group: "argoproj.io", Kind: "Rollout"}: "v1alpha1",
}

// workload is what is known about the pods of a workload.
type workload struct {
	// ready are the pods that are ready and stay.
	ready int
	// pod is the one that was asked for, or nil if it is gone.
	pod *corev1.Pod
}

func (d *Drainer) workload(ctx context.Context, of consolidation.DrainPod) (*workload, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	w, next := &workload{}, ""
	for {
		var list corev1.PodList
		if err := d.Client.List(ctx, &list, client.InNamespace(of.Namespace), client.Limit(500), client.Continue(next)); err != nil {
			return nil, fmt.Errorf("reading the pods in %s: %w", of.Namespace, err)
		}
		for i := range list.Items {
			p := &list.Items[i]
			if string(p.UID) == of.UID {
				w.pod = p.DeepCopy()
			}
			group, kind, name := collect.WorkloadOf(p)
			if group == of.Workload.Group && kind == of.Workload.Kind && name == of.Workload.Name && p.DeletionTimestamp == nil && isReady(p) {
				w.ready++
			}
		}
		if next = list.Continue; next == "" {
			return w, nil
		}
	}
}

func isReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// wanted returns how many pods a workload should have, at most this many. It can have been
// scaled down since.
func (d *Drainer) wanted(ctx context.Context, of consolidation.Object, most int) (int, error) {
	version, ok := counted[schema.GroupKind{Group: of.Group, Kind: of.Kind}]
	if !ok {
		return most, nil
	}
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: of.Group, Version: version, Kind: of.Kind + "List"})
	if err := d.Client.List(ctx, &list, client.InNamespace(of.Namespace), client.MatchingFields{"metadata.name": of.Name}); err != nil {
		return 0, fmt.Errorf("reading %s: %w", of, err)
	}
	for _, o := range list.Items {
		if o.GetName() != of.Name {
			continue
		}
		replicas, found, err := unstructured.NestedInt64(o.Object, "spec", "replicas")
		if err != nil || !found {
			return min(most, 1), nil // The default.
		}
		return min(most, int(replicas)), nil
	}
	return 0, nil // It was deleted.
}

// evict asks Kubernetes to evict the pod that was checked, which respects every
// PodDisruptionBudget. Nothing else here makes a pod go.
func (d *Drainer) evict(ctx context.Context, p consolidation.DrainPod) error {
	ctx, cancel, err := d.lock.safe(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	ctx, done := context.WithTimeout(ctx, requestTime)
	defer done()
	uid := types.UID(p.UID)
	return d.Client.SubResource("eviction").Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name}}, &policyv1.Eviction{
		ObjectMeta:    metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name},
		DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &p.Version}},
	})
}

// gracePeriod is how long a pod has to stop.
func gracePeriod(p *corev1.Pod) time.Duration {
	seconds := int64(30)
	if s := p.Spec.TerminationGracePeriodSeconds; s != nil {
		seconds = *s
	}
	if s := p.DeletionGracePeriodSeconds; s != nil {
		seconds = *s
	}
	return time.Duration(seconds) * time.Second
}
