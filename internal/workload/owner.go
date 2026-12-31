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

package workload

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const appsGroup = "apps"

// Owner is the resource that a Deployment, StatefulSet, DaemonSet or Job belongs
// to.
type Owner struct {
	// ID is the resource to target instead.
	ID autoscalingv1alpha1.TargetIdentity
	// ComponentUnknown is true when the kind needs a component, but which one
	// the workload belongs to isn't known. That of ID is empty then.
	ComponentUnknown bool
	// UsesTemplate is true when the workload is not generated, but has the pod
	// template of the resource.
	UsesTemplate bool
	// Unreadable is why the resource could not be read.
	Unreadable error
}

// FindOwner returns the resource that created the workload or takes its pod
// template from it, or nil. Resources without a definition don't count.
func (r Reader) FindOwner(ctx context.Context, id autoscalingv1alpha1.TargetIdentity) (*Owner, error) {
	gk := schema.GroupKind{Group: id.Group, Kind: id.Kind}
	switch {
	case r.TargetKinds == nil:
		return nil, nil
	case gk == jobKind:
	case !targetkind.Builtin(id.Kind) || r.TargetKinds.Lookup(gk) != nil:
		return nil, nil
	default:
		gk.Group = appsGroup
	}
	get := targetkind.FromReader(r.autoscalerReader())
	obj, err := get(ctx, gk.WithVersion("v1"), types.NamespacedName{Namespace: id.Namespace, Name: id.Name})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	owner, err := (&targetkind.Resolver{Registry: r.TargetKinds, Get: get}).Resolve(ctx, obj)
	if err != nil {
		return nil, err
	}
	if out := OwnerOf(owner, id.Cluster); out != nil {
		return out, nil
	}
	if gk == jobKind {
		return nil, nil
	}
	return r.templateUser(ctx, id)
}

// OwnerOf converts what the resolver found, nil when nothing generated the
// workload.
func OwnerOf(o *targetkind.Owner, cluster string) *Owner {
	if o.Definition == nil || !o.Generated {
		return nil
	}
	out := &Owner{Unreadable: o.Unreadable, ID: autoscalingv1alpha1.TargetIdentity{
		Group: o.Target.Group, Kind: o.Target.Kind, Namespace: o.Target.Namespace, Name: o.Target.Name, Cluster: cluster,
	}}
	if o.Definition.NeedsComponent() {
		out.ID.Component, out.ComponentUnknown = o.Component, o.Component == ""
	}
	return out
}

// Targets reports whether a target is the resource, and the component the
// workload belongs to. Another component has other pods; when it isn't known,
// it can be any.
func (o *Owner) Targets(target autoscalingv1alpha1.TargetIdentity) bool {
	if o.ComponentUnknown {
		target.Component = ""
	}
	return target == o.ID
}

// templateUser returns the resource whose pod template is in the workload.
func (r Reader) templateUser(ctx context.Context, id autoscalingv1alpha1.TargetIdentity) (*Owner, error) {
	for _, d := range r.TargetKinds.Definitions() {
		if !d.UsesTemplates() {
			continue
		}
		items, err := d.List(ctx, r.autoscalerReader(), id.Namespace)
		if targetkind.Unreadable(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for i := range items {
			views, err := d.View(&items[i])
			if err != nil {
				continue
			}
			for _, v := range views {
				if v.Template == nil || v.Template.Kind != id.Kind || v.Template.Name != id.Name {
					continue
				}
				out := &Owner{UsesTemplate: true, ID: autoscalingv1alpha1.TargetIdentity{
					Group: d.Group, Kind: d.Kind.Kind, Namespace: id.Namespace, Name: items[i].GetName(), Cluster: id.Cluster,
				}}
				if d.NeedsComponent() {
					out.ID.Component = v.Name
				}
				return out, nil
			}
		}
	}
	return nil, nil
}
