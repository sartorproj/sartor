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
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
)

// ErrSeveralItems means that a resource has several of what only one is
// supported of, because its pods don't tell them apart.
var ErrSeveralItems = errors.New("can't tell which pods belong to which item")

// ComponentView is a component of one resource.
type ComponentView struct {
	Name string
	// CreatedBy is the kind of the object that creates the pods, empty for the
	// resource itself. CreatorName is its name, where * stands for one or more
	// characters; it is empty when the name is generated.
	CreatedBy   string
	CreatorName string
	// Replicas is nil when the resource doesn't say.
	Replicas *int64
	// Template is the workload that has the pod template instead of the
	// resource. Containers is empty then.
	Template *TemplateRef
	// Containers are the containers whose resources can be set.
	Containers []ContainerView
}

// TemplateRef refers to a workload in the namespace of the resource.
type TemplateRef struct {
	APIVersion, Kind, Name string
}

// ContainerView is a container with the requests and limits the resource gives
// it. A container that is not in a PodSpec only has a name and resources.
type ContainerView struct {
	corev1.Container
	// Init is true for an init container that runs to completion, Sidecar for
	// one that keeps running next to the other containers.
	Init    bool
	Sidecar bool
	// Memory are its memory settings: those of the resource with their value.
	Memory []MemoryValue
	// Fields are where the resource has the requests and limits.
	Fields Fields
}

// MemoryValue is a memory setting. Value is only known for a field of the
// resource; Variable names an environment variable of the generated container.
type MemoryValue struct {
	Runtime, Field, Value, Variable string
}

// Fields are the places of a container's requests and limits in a resource.
type Fields struct {
	// Resources is where new values go. The other two are empty when the
	// definition doesn't have them.
	Resources Place
	// OverriddenBy has values that win over those in Resources.
	OverriddenBy Place
	// InheritsFrom is used while Resources is not set.
	InheritsFrom Place
	// AddToList is Container.AddToList.
	AddToList bool
	// Operator is true for a container the definition names. The operator runs
	// it, and can have defaults for values the resource doesn't set.
	Operator bool
}

// Place is one place in a resource.
type Place []PlaceStep

// PlaceStep is a field of an object, or an item of a list.
type PlaceStep struct {
	Field string
	// Item is true for an item of a list: the one called Name, or the one at
	// Index when Name is empty.
	Item  bool
	Name  string
	Index int
}

func (p Place) String() string {
	var sb strings.Builder
	for _, s := range p {
		switch {
		case !s.Item:
			sb.WriteString("." + s.Field)
		case s.Name != "":
			sb.WriteString("[name=" + s.Name + "]")
		default:
			sb.WriteString("[" + strconv.Itoa(s.Index) + "]")
		}
	}
	return strings.TrimPrefix(sb.String(), ".")
}

// ParsePlace reads a place written like the paths of a definition.
func ParsePlace(raw string) (Place, error) {
	p := parsePath(raw)
	if p.err != nil {
		return nil, p.err
	}
	return p.place(nil), nil
}

// place returns where the path leads; item is the place of the current item of
// ForEach.
func (p Path) place(item Place) Place {
	var out Place
	if p.item {
		out = slices.Clone(item)
	}
	for _, s := range p.steps {
		out = append(out, PlaceStep{Field: s.field})
		if s.name != "" {
			out = append(out, PlaceStep{Item: true, Name: s.name})
		}
	}
	return out
}

// View returns the components of a resource, in the order of the definition.
// Operators can add defaults the resource doesn't show.
func (k *Kind) View(obj *unstructured.Unstructured) ([]ComponentView, error) {
	return k.view(obj, true)
}

// ViewManifest is View for a manifest or a patch of the resource, which can lack
// what the cluster or a later step adds, such as labels. It leaves out Replicas
// and CreatorName.
func (k *Kind) ViewManifest(obj *unstructured.Unstructured) ([]ComponentView, error) {
	return k.view(obj, false)
}

func (k *Kind) view(obj *unstructured.Unstructured, pods bool) ([]ComponentView, error) {
	var out []ComponentView
	names := map[string]bool{}
	for i := range k.Components {
		views, err := k.Components[i].views(obj, pods)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", k.Kind, obj.GetName(), err)
		}
		for _, v := range views {
			if names[v.Name] {
				return nil, fmt.Errorf("%s %s: there are several components called %q", k.Kind, obj.GetName(), v.Name)
			}
			names[v.Name] = true
			out = append(out, v)
		}
	}
	return out, nil
}

func (c *Component) views(obj *unstructured.Unstructured, pods bool) ([]ComponentView, error) {
	if c.ForEach.IsZero() {
		v, err := c.view(obj, listItem{}, pods)
		if err != nil || v == nil {
			return nil, err
		}
		return []ComponentView{*v}, nil
	}
	items, err := c.ForEach.list(obj.Object)
	if err != nil {
		return nil, err
	}
	if c.Single && len(items) > 1 {
		return nil, fmt.Errorf("%w: %s has %d items", ErrSeveralItems, c.ForEach, len(items))
	}
	var out []ComponentView
	for i, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: %w: item %d is not an object", c.ForEach, errWrongType, i)
		}
		v, err := c.view(obj, listItem{item, slices.Concat(c.ForEach.place(nil), Place{{Item: true, Index: i}})}, pods)
		if err != nil {
			return nil, err
		}
		if v != nil {
			out = append(out, *v)
		}
	}
	return out, nil
}

// listItem is the current item of ForEach.
type listItem struct {
	value map[string]any
	place Place
}

// view returns nil when the resource doesn't have the component.
func (c *Component) view(obj *unstructured.Unstructured, at listItem, pods bool) (*ComponentView, error) {
	item := at.value
	if !c.When.IsZero() {
		if ok, err := c.When.enabled(obj.Object, item); err != nil || !ok {
			return nil, err
		}
	}
	name, labels := obj.GetName(), obj.GetLabels()
	v := &ComponentView{CreatedBy: c.Pods.CreatedBy}
	var err error
	if v.Name, err = c.Name.expand(name, labels, item); err != nil {
		return nil, err
	}
	if pods {
		if v.CreatorName, err = c.Pods.Name.expand(name, labels, item); err != nil {
			return nil, err
		}
		if v.Replicas, err = c.Replicas.integer(obj.Object, item); err != nil {
			return nil, err
		}
	}
	if v.Template, err = c.templateRef(obj.Object, item); err != nil || v.Template != nil {
		return v, err
	}
	if v.Containers, err = c.containers(obj, at); err != nil {
		return nil, err
	}
	return v, nil
}

func (c *Component) templateRef(root, item map[string]any) (*TemplateRef, error) {
	ref, err := c.TemplateRef.object(root, item)
	if err != nil || ref == nil {
		return nil, err
	}
	var out TemplateRef
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(map[string]any{
		"APIVersion": ref["apiVersion"], "Kind": ref["kind"], "Name": ref["name"],
	}, &out); err != nil || out.Kind == "" || out.Name == "" {
		return nil, fmt.Errorf("%s: %w: want a reference with kind and name", c.TemplateRef, errWrongType)
	}
	return &out, nil
}

// containers returns the containers of the PodSpec, followed by those of
// c.Containers that are not in it.
func (c *Component) containers(obj *unstructured.Unstructured, at listItem) ([]ContainerView, error) {
	item := at.value
	spec, err := c.PodSpec.object(obj.Object, item)
	if err != nil {
		return nil, err
	}
	out, err := podSpecContainers(c.PodSpec, at.place, spec)
	if err != nil {
		return nil, err
	}
	for _, ct := range c.Containers {
		if !ct.When.IsZero() {
			if ok, err := ct.When.enabled(obj.Object, item); err != nil {
				return nil, err
			} else if !ok {
				continue
			}
		}
		name, err := ct.Name.expand(obj.GetName(), obj.GetLabels(), item)
		if err != nil {
			return nil, err
		}
		resources, err := ct.effective(obj.Object, item)
		if err != nil {
			return nil, err
		}
		memory, err := ct.memory(obj.Object, item)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(out, func(v ContainerView) bool { return v.Name == name })
		if i < 0 {
			i = len(out)
			out = append(out, ContainerView{Container: corev1.Container{Name: name}})
		}
		out[i].Fields = Fields{
			Resources: ct.Resources.place(at.place), OverriddenBy: ct.OverriddenBy.place(at.place),
			InheritsFrom: ct.InheritsFrom.place(at.place), AddToList: ct.AddToList, Operator: true,
		}
		out[i].Resources, out[i].Memory = *resources, memory
	}
	return out, nil
}

const initContainers = "initContainers"

// podContainers are the fields of a PodSpec with containers.
var podContainers = []string{"containers", initContainers}

func podSpecContainers(p Path, base Place, spec map[string]any) ([]ContainerView, error) {
	var out []ContainerView
	for _, field := range podContainers {
		raw := spec[field]
		if raw == nil {
			continue
		}
		list, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("%s.%s: %w: want a list", p, field, errWrongType)
		}
		for i, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s.%s: %w: item %d is not an object", p, field, errWrongType, i)
			}
			var v ContainerView
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(m, &v.Container); err != nil {
				return nil, fmt.Errorf("%s.%s: item %d: %w", p, field, i, err)
			}
			if v.Name == "" {
				return nil, fmt.Errorf("%s.%s: item %d has no name", p, field, i)
			}
			if field == initContainers {
				v.Sidecar = ptr.Deref(v.RestartPolicy, "") == corev1.ContainerRestartPolicyAlways
				v.Init = !v.Sidecar
			}
			v.Fields.Resources = slices.Concat(p.place(base), Place{{Field: field}, {Item: true, Name: v.Name}, {Field: "resources"}})
			out = append(out, v)
		}
	}
	return out, nil
}

// memory returns the memory settings that are set, and the variables to look for.
func (c *Container) memory(root, item map[string]any) ([]MemoryValue, error) {
	var out []MemoryValue
	for _, m := range c.MemorySettings {
		v := MemoryValue{Runtime: m.Runtime, Field: m.Field.String(), Variable: m.Variable}
		if m.Variable == "" {
			value, err := m.Field.lookup(root, item)
			if err != nil {
				return nil, err
			}
			if value == nil {
				continue
			}
			v.Value = fmt.Sprint(value)
		}
		out = append(out, v)
	}
	return out, nil
}

// effective returns the requests and limits the operator applies.
func (c *Container) effective(root, item map[string]any) (*corev1.ResourceRequirements, error) {
	out, err := readResources(c.Resources, root, item)
	if err != nil {
		return nil, err
	}
	if out == nil {
		if out, err = readResources(c.InheritsFrom, root, item); err != nil {
			return nil, err
		}
	}
	if out == nil {
		out = &corev1.ResourceRequirements{}
	}
	override, err := readResources(c.OverriddenBy, root, item)
	if err != nil || override == nil {
		return out, err
	}
	out.Requests = overlay(out.Requests, override.Requests)
	out.Limits = overlay(out.Limits, override.Limits)
	return out, nil
}

func overlay(base, over corev1.ResourceList) corev1.ResourceList {
	for name, q := range over {
		if base == nil {
			base = corev1.ResourceList{}
		}
		base[name] = q
	}
	return base
}

// readResources returns nil when the field is not set. An empty object is set.
func readResources(p Path, root, item map[string]any) (*corev1.ResourceRequirements, error) {
	m, err := p.object(root, item)
	if err != nil || m == nil {
		return nil, err
	}
	out := &corev1.ResourceRequirements{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(m, out); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return out, nil
}
