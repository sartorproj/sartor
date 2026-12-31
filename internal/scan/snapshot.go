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

	"github.com/sartorproj/sartor/internal/targetkind"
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
	// kinds are the definitions whose resources are part of the snapshot.
	kinds *targetkind.Registry
	// absent has the error for reading each of their kinds without objects.
	absent map[schema.GroupKind]error
	// memory has the memory settings if the objects don't, or is nil.
	memory workload.MemoryReader
}

var (
	_ client.Reader         = (*snapshot)(nil)
	_ workload.MemoryReader = (*snapshot)(nil)
)

// takeSnapshot lists everything workload.Reader reads in the namespaces, or in
// the whole cluster when there are none. It fails when the workloads
// themselves cannot be listed; other kinds only leave a warning.
func takeSnapshot(ctx context.Context, reader client.Reader, namespaces []string, kinds *targetkind.Registry) (*snapshot, error) {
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
	s := &snapshot{items: map[schema.GroupVersionKind]map[string][]runtime.Object{}, kinds: kinds, absent: map[schema.GroupKind]error{}}
	s.memory, _ = reader.(workload.MemoryReader)
	lists = append(lists, s.availableKinds(ctx, reader, namespaces)...)

	results := make([]map[string][]runtime.Object, len(lists))
	errs := make([]error, len(lists))
	var wg sync.WaitGroup
	for i, list := range lists {
		wg.Go(func() { results[i], errs[i] = listAll(ctx, reader, list, namespaces) })
	}
	wg.Wait()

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

// availableKinds returns lists of the resources with a definition that can be
// read, and of the kinds between them and their pods. It records why the
// others can't.
func (s *snapshot) availableKinds(ctx context.Context, reader client.Reader, namespaces []string) []client.ObjectList {
	withMapper, ok := reader.(interface{ RESTMapper() meta.RESTMapper })
	if s.kinds == nil || !ok {
		s.kinds = nil
		return nil
	}
	var lists []client.ObjectList
	for _, a := range s.kinds.Check(ctx, reader, withMapper.RESTMapper(), namespaces...) {
		gk := a.GroupKind()
		// Without an intermediate kind, only the owner of a pod is unknown.
		if a.NeedsAttention() && s.kinds.Lookup(gk) != nil {
			s.warnings = append(s.warnings, fmt.Sprintf("%ss are not part of the report: %s", a.Kind.Kind, a.Message))
		}
		switch a.State {
		case targetkind.StateActive:
			u := &unstructured.UnstructuredList{}
			u.SetGroupVersionKind(gk.WithVersion(a.Version).GroupVersion().WithKind(gk.Kind + "List"))
			lists = append(lists, u)
		case targetkind.StateForbidden:
			forbidden := apierrors.NewForbidden(schema.GroupResource{}, "", nil)
			forbidden.ErrStatus.Message = a.Message
			s.absent[gk] = forbidden
		default:
			s.absent[gk] = &meta.NoKindMatchError{GroupKind: gk, SearchedVersions: a.Versions}
		}
	}
	return lists
}

// missing returns the error for reading a kind that the snapshot has no list of.
func (s *snapshot) missing(gvk schema.GroupVersionKind) error {
	if err := s.absent[gvk.GroupKind()]; err != nil {
		return err
	}
	if s.kinds != nil && s.kinds.Lookup(gvk.GroupKind()) != nil {
		// It has a list in another version.
		return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
	}
	return fmt.Errorf("%s is not part of the scan", gvk.Kind)
}

// reader returns a reader of the workloads in the snapshot.
func (s *snapshot) reader() workload.Reader { return workload.Reader{Reader: s, TargetKinds: s.kinds} }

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

// Memory implements workload.MemoryReader.
func (s *snapshot) Memory(ctx context.Context, gk schema.GroupKind, key client.ObjectKey) (workload.Memory, error) {
	if s.memory == nil {
		return nil, nil
	}
	return s.memory.Memory(ctx, gk, key)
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
		return s.missing(gvk.GroupVersion().WithKind(strings.TrimSuffix(gvk.Kind, "List")))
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
	byNamespace, ok := s.items[gvk.GroupVersion().WithKind(gvk.Kind+"List")]
	if !ok {
		return s.missing(gvk)
	}
	for _, item := range byNamespace[key.Namespace] {
		if item.(client.Object).GetName() == key.Name {
			reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(item).Elem())
			return nil
		}
	}
	return apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, key.Name)
}
