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

package targetkind

import (
	"context"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// maxOwners bounds the walk along owner references.
const maxOwners = 10

// Getter reads one object. It returns the errors of the Kubernetes API.
type Getter func(ctx context.Context, gvk schema.GroupVersionKind, key types.NamespacedName) (*unstructured.Unstructured, error)

// FromReader returns a Getter for a reader, which should not be cached: a
// cached one starts a watch for every kind it reads.
func FromReader(r client.Reader) Getter {
	return func(ctx context.Context, gvk schema.GroupVersionKind, key types.NamespacedName) (*unstructured.Unstructured, error) {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		if err := r.Get(ctx, key, u); err != nil {
			return nil, err
		}
		return u, nil
	}
}

// Ref names an object.
type Ref struct {
	schema.GroupKind
	Namespace, Name string
}

func (r Ref) String() string { return fmt.Sprintf("%s %s/%s", r.Kind, r.Namespace, r.Name) }

// Owner is what Sartor targets to size a pod or workload.
type Owner struct {
	// Target is the resource whose requests and limits to change. It is the
	// object itself when nothing that Sartor knows owns it, and nil when
	// neither the object nor an owner can be sized.
	Target *Ref
	// Definition is nil for a Deployment, StatefulSet or DaemonSet.
	Definition *Definition
	// Component is the component of Target the object belongs to. It is empty
	// without a definition, and when the definition doesn't cover the object.
	Component string
	// Generated is true when Target is not the object itself, so a change of
	// the object would be reverted.
	Generated bool
	// Unreadable is why Target could not be read. Target is then only known
	// from the owner reference, and it can have an owner itself.
	Unreadable error
	// Unknown is an owner of Target that manages it and has no definition. It
	// may revert a change of Target.
	Unknown *Ref
	// Ambiguous are several owners of which none is the one that manages the
	// last object that was read, so none was followed.
	Ambiguous []Ref
}

// Resolver finds the resource to target for a pod or a workload.
type Resolver struct {
	Registry *Registry
	Get      Getter
}

// Resolve follows the owner references of obj to the highest resource that can
// be sized. Missing owners, and those that were replaced by another object of
// the same name, are ignored. Missing permissions are part of the result;
// other failures are errors, because the target would be a guess.
func (r *Resolver) Resolve(ctx context.Context, obj *unstructured.Unstructured) (*Owner, error) {
	out := &Owner{}
	cur := obj
	child := refTo(obj)
	if d := r.Registry.Lookup(child.GroupKind); d != nil || builtin(child.GroupKind) {
		self := child
		out.Target, out.Definition = &self, d
		if d != nil {
			out.Component = componentOf(d, obj, nil)
		}
	}
	seen := map[types.UID]bool{obj.GetUID(): true}
	for range maxOwners {
		next, err := r.owner(ctx, cur, child, out)
		if err != nil {
			return nil, fmt.Errorf("find the owner of %s: %w", child, err)
		}
		if next == nil {
			return out, nil
		}
		if seen[next.ref.UID] {
			return nil, fmt.Errorf("the owner references of %s form a loop", refTo(obj))
		}
		seen[next.ref.UID] = true
		target := Ref{GroupKind: next.gk, Namespace: obj.GetNamespace(), Name: next.ref.Name}
		if d := r.Registry.Lookup(next.gk); d != nil || builtin(next.gk) {
			t := target
			out.Target, out.Definition, out.Component, out.Generated = &t, d, "", true
			if d != nil && next.obj != nil {
				out.Component = componentOf(d, next.obj, &child)
			}
		}
		if next.obj == nil {
			if out.Target != nil && *out.Target == target {
				out.Unreadable = next.err
				return out, nil
			}
			// Without the object in between, the owner stays unknown.
			return nil, fmt.Errorf("read %s, which owns %s: %w", target, child, next.err)
		}
		cur, child = next.obj, target
	}
	return nil, fmt.Errorf("%s has more than %d levels of owners", refTo(obj), maxOwners)
}

// candidate is an owner to follow.
type candidate struct {
	ref metav1.OwnerReference
	gk  schema.GroupKind
	// obj is nil when it could not be read because of err.
	obj *unstructured.Unstructured
	err error
}

// owner returns the owner of obj to follow, or nil. It records in out why it
// followed none.
func (r *Resolver) owner(ctx context.Context, obj *unstructured.Unstructured, child Ref, out *Owner) (*candidate, error) {
	refs := obj.GetOwnerReferences()
	for _, ref := range refs {
		if ref.Controller == nil || !*ref.Controller {
			continue
		}
		c, err := r.read(ctx, obj.GetNamespace(), ref)
		if err != nil {
			return nil, err
		}
		if c != nil && c.obj == nil && c.err == nil {
			out.Unknown = &Ref{GroupKind: c.gk, Namespace: obj.GetNamespace(), Name: ref.Name}
			return nil, nil
		}
		return c, nil
	}

	// Some operators don't mark themselves as the controller. Such references
	// are also used only for garbage collection, so the definition has to
	// confirm that the resource creates the object.
	var found []candidate
	for _, ref := range refs {
		gk := refGroupKind(ref)
		d := r.Registry.Lookup(gk)
		if d == nil {
			continue
		}
		possible, certain := r.Registry.creates(d, ref.Name, child)
		if !possible {
			continue
		}
		c, err := r.read(ctx, obj.GetNamespace(), ref)
		if err != nil {
			return nil, err
		}
		if c == nil || c.obj == nil && !certain || c.obj != nil && componentOf(d, c.obj, &child) == "" {
			continue
		}
		found = append(found, *c)
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return &found[0], nil
	}
	for _, c := range found {
		out.Ambiguous = append(out.Ambiguous, Ref{GroupKind: c.gk, Namespace: obj.GetNamespace(), Name: c.ref.Name})
	}
	return nil, nil
}

// read returns nil when the reference is stale, and a candidate without obj and
// err when its kind is not known.
func (r *Resolver) read(ctx context.Context, namespace string, ref metav1.OwnerReference) (*candidate, error) {
	c := &candidate{ref: ref, gk: refGroupKind(ref)}
	object, ok := r.Registry.object(c.gk)
	if !ok {
		return c, nil
	}
	obj, err := object.Read(ctx, r.Get, types.NamespacedName{Namespace: namespace, Name: ref.Name})
	switch {
	case err == nil && obj.GetUID() != ref.UID, apierrors.IsNotFound(err):
		return nil, nil
	case err == nil || Unreadable(err):
		c.obj, c.err = obj, err
		return c, nil
	}
	return nil, err
}

// Unreadable reports whether an error of Object.Read means that the cluster
// doesn't serve the kind, or that the permission to read it is missing.
func Unreadable(err error) bool { return meta.IsNoMatchError(err) || Forbidden(err) }

// Forbidden reports whether an error means that a permission is missing.
func Forbidden(err error) bool { return apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) }

// Read returns the object in the first version that can be read.
func (o Object) Read(ctx context.Context, get Getter, key types.NamespacedName) (*unstructured.Unstructured, error) {
	var errs []error
	for _, version := range o.Versions {
		obj, err := get(ctx, o.GroupKind().WithVersion(version), key)
		if err == nil || !Unreadable(err) {
			return obj, err
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

// List returns the objects of a namespace in the first version that can be read.
func (o Object) List(ctx context.Context, r client.Reader, namespace string) ([]unstructured.Unstructured, error) {
	var errs []error
	for _, version := range o.Versions {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(o.GroupKind().WithVersion(version).GroupVersion().WithKind(o.Kind + "List"))
		err := r.List(ctx, list, client.InNamespace(namespace))
		if err == nil || !Unreadable(err) {
			return list.Items, err
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

// object returns how to read a kind that can be part of a chain of owners.
func (r *Registry) object(gk schema.GroupKind) (Object, bool) {
	if d := r.definitions[gk]; d != nil {
		return d.Object, true
	}
	o, ok := r.between[gk]
	return o, ok
}

// creates reports whether the resource called name can create child, and
// whether that is certain without reading the resource. It is when the name of
// child only depends on that of the resource, or when only operators create
// objects of its kind.
func (r *Registry) creates(d *Definition, name string, child Ref) (possible, certain bool) {
	for _, c := range d.Components {
		if !createdBy(c.Pods.CreatedBy, child) {
			continue
		}
		if r.intermediates[child.GroupKind] != nil {
			return true, true
		}
		pattern, err := c.Pods.Name.expand(name, nil, nil)
		switch {
		case err != nil:
			possible = true
		case pattern != "" && matchName(pattern, child.Name):
			return true, true
		}
	}
	return possible, false
}

// createdBy reports whether child is of the kind that a PodSource names. An
// intermediate is compared without its API group, which a PodSource doesn't have.
func createdBy(kind string, child Ref) bool {
	switch kind {
	case "":
		return child.Group == "" && child.Kind == kindPod
	case kindDeployment, kindStatefulSet, kindDaemonSet, kindReplicaSet:
		return child.Group == groupApps && child.Kind == kind
	case kindJob:
		return child.Group == groupBatch && child.Kind == kind
	}
	return child.Kind == kind
}

// componentOf returns the component of obj that child belongs to, or the only
// component when child is nil. It is empty when there is no single one, which
// includes a resource that can't be read as defined.
func componentOf(d *Definition, obj *unstructured.Unstructured, child *Ref) string {
	views, err := d.View(obj)
	if err != nil {
		return ""
	}
	name := ""
	for _, v := range views {
		if child != nil && !v.creates(*child) {
			continue
		}
		if name != "" {
			return ""
		}
		name = v.Name
	}
	return name
}

// creates reports whether child is the object that creates the component's
// pods, or one of the pods when the resource creates them itself.
func (v *ComponentView) creates(child Ref) bool {
	return createdBy(v.CreatedBy, child) && (v.CreatorName == "" || matchName(v.CreatorName, child.Name))
}

// MatchCreator reports whether an object of this name can create the pods.
func (v *ComponentView) MatchCreator(name string) bool { return matchName(v.CreatorName, name) }

// ExactCreator reports whether CreatorName is the name of one object.
func (v *ComponentView) ExactCreator() bool {
	return v.CreatorName != "" && !strings.Contains(v.CreatorName, wildcard)
}

func refTo(obj *unstructured.Unstructured) Ref {
	return Ref{GroupKind: obj.GroupVersionKind().GroupKind(), Namespace: obj.GetNamespace(), Name: obj.GetName()}
}

func refGroupKind(ref metav1.OwnerReference) schema.GroupKind {
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil {
		return schema.GroupKind{Kind: ref.Kind}
	}
	return schema.GroupKind{Group: gv.Group, Kind: ref.Kind}
}
