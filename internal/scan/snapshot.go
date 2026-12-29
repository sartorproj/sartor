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
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/sartorproj/sartor/internal/workload"
)

// listPageSize bounds one response of the Kubernetes API.
const listPageSize = 500

// snapshot is a client.Reader over objects that were listed once, so that
// reading hundreds of workloads takes a handful of requests. The returned
// objects are shared and must not be modified.
type snapshot struct {
	// items holds the objects by the kind of their list and by namespace.
	items map[schema.GroupVersionKind]map[string][]runtime.Object
	// warnings name the kinds that could not be read.
	warnings []string
}

var _ client.Reader = (*snapshot)(nil)

// takeSnapshot lists everything workload.Reader reads in the namespaces, or in
// the whole cluster when there are none. It fails when the workloads
// themselves cannot be listed; other kinds only leave a warning.
func takeSnapshot(ctx context.Context, reader client.Reader, namespaces []string) (*snapshot, error) {
	required := []client.ObjectList{&appsv1.DeploymentList{}, &appsv1.StatefulSetList{}, &appsv1.DaemonSetList{}}
	lists := append(slices.Clone(required),
		&corev1.ResourceQuotaList{}, &corev1.LimitRangeList{}, &autoscalingv2.HorizontalPodAutoscalerList{})
	for _, gvk := range []schema.GroupVersionKind{workload.VPAListKind, workload.ScaledObjectListKind} {
		u := &unstructured.UnstructuredList{}
		u.SetGroupVersionKind(gvk)
		lists = append(lists, u)
	}
	if len(namespaces) == 0 {
		namespaces = []string{""}
	}

	results := make([]map[string][]runtime.Object, len(lists))
	errs := make([]error, len(lists))
	var wg sync.WaitGroup
	for i, list := range lists {
		wg.Go(func() { results[i], errs[i] = listAll(ctx, reader, list, namespaces) })
	}
	wg.Wait()

	s := &snapshot{items: map[schema.GroupVersionKind]map[string][]runtime.Object{}}
	for i, list := range lists {
		gvk, err := apiutil.GVKForObject(list, clientgoscheme.Scheme)
		if err != nil {
			return nil, err
		}
		s.items[gvk] = results[i]
		kind := strings.TrimSuffix(gvk.Kind, "List")
		switch err := errs[i]; {
		case err == nil:
		case i < len(required):
			return nil, fmt.Errorf("list %ss: %w", kind, err)
		case meta.IsNoMatchError(err) || apierrors.IsNotFound(err):
			// The CRD is not installed.
		default:
			s.warnings = append(s.warnings, fmt.Sprintf("%ss could not be read and are not taken into account: %v", kind, err))
		}
	}
	return s, nil
}

// listAll returns the objects of list's kind by namespace.
func listAll(ctx context.Context, reader client.Reader, list client.ObjectList, namespaces []string) (map[string][]runtime.Object, error) {
	out := map[string][]runtime.Object{}
	for _, ns := range namespaces {
		next := ""
		for {
			page := list.DeepCopyObject().(client.ObjectList)
			if err := reader.List(ctx, page, client.InNamespace(ns), client.Limit(listPageSize), client.Continue(next)); err != nil {
				return nil, err
			}
			err := meta.EachListItemWithAlloc(page, func(obj runtime.Object) error {
				o, err := meta.Accessor(obj)
				if err != nil {
					return err
				}
				out[o.GetNamespace()] = append(out[o.GetNamespace()], obj)
				return nil
			})
			if err != nil {
				return nil, err
			}
			if next = page.GetContinue(); next == "" {
				break
			}
		}
	}
	return out, nil
}

// List implements client.Reader for the kinds of the snapshot. Of the options
// only the namespace is supported.
func (s *snapshot) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	gvk, err := apiutil.GVKForObject(list, clientgoscheme.Scheme)
	if err != nil {
		return err
	}
	byNamespace, ok := s.items[gvk]
	if !ok {
		return fmt.Errorf("%s is not part of the scan", gvk.Kind)
	}
	var o client.ListOptions
	o.ApplyOptions(opts)
	return meta.SetList(list, byNamespace[o.Namespace])
}

// Get implements client.Reader for the kinds of the snapshot.
func (s *snapshot) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	gvk, err := apiutil.GVKForObject(obj, clientgoscheme.Scheme)
	if err != nil {
		return err
	}
	for _, item := range s.items[gvk.GroupVersion().WithKind(gvk.Kind+"List")][key.Namespace] {
		if item.(client.Object).GetName() == key.Name {
			reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(item).Elem())
			return nil
		}
	}
	return apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, key.Name)
}

// target is a workload to analyze.
type target struct {
	namespace, kind, name string
	replicas              int32
	// weight orders the targets by the size of their requests.
	weight float64
}

// targets returns the workloads of the snapshot, those with the largest
// requests first, so that a scan that runs out of time covers most of the
// cluster's cost.
func (s *snapshot) targets() []target {
	var out []target
	for _, byNamespace := range s.items {
		for _, objs := range byNamespace {
			for _, obj := range objs {
				if t, ok := newTarget(obj); ok {
					out = append(out, t)
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b target) int {
		switch {
		case a.weight > b.weight:
			return -1
		case a.weight < b.weight:
			return 1
		}
		return strings.Compare(a.id(), b.id())
	})
	return out
}

func (t target) id() string { return t.namespace + "/" + t.kind + "/" + t.name }

func newTarget(obj runtime.Object) (target, bool) {
	var t target
	var pod *corev1.PodSpec
	switch o := obj.(type) {
	case *appsv1.Deployment:
		t = target{namespace: o.Namespace, kind: "Deployment", name: o.Name, replicas: specReplicas(o.Spec.Replicas)}
		pod = &o.Spec.Template.Spec
	case *appsv1.StatefulSet:
		t = target{namespace: o.Namespace, kind: "StatefulSet", name: o.Name, replicas: specReplicas(o.Spec.Replicas)}
		pod = &o.Spec.Template.Spec
	case *appsv1.DaemonSet:
		t = target{namespace: o.Namespace, kind: "DaemonSet", name: o.Name, replicas: o.Status.DesiredNumberScheduled}
		pod = &o.Spec.Template.Spec
	default:
		return t, false
	}
	// A core costs roughly as much as 8 GiB of memory on every provider.
	const gibPerCore = 8
	for _, c := range pod.Containers {
		t.weight += c.Resources.Requests.Cpu().AsApproximateFloat64()
		t.weight += c.Resources.Requests.Memory().AsApproximateFloat64() / bytesPerGiB / gibPerCore
	}
	t.weight *= float64(t.replicas)
	return t, true
}

// specReplicas is spec.replicas with the default of the Kubernetes API.
func specReplicas(n *int32) int32 {
	if n == nil {
		return 1
	}
	return *n
}
