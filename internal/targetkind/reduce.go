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
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
)

// Reduce returns the fields of a resource that View reads, without the metadata.
// Everything else is left out, because it can be secret or large: environment
// variables, commands and the fields that the definition doesn't name. View
// returns the same for the result as for obj, except for what it takes from the
// containers of a PodSpec besides their resources.
func (k *Kind) Reduce(obj *unstructured.Unstructured) map[string]any {
	r := &reducer{src: obj.Object, dst: map[string]any{}}
	// Flags first, because a later path can lead through the same field.
	for _, pass := range []func(*Component, scope){r.flags, r.podSpec, r.fields} {
		for i := range k.Components {
			c := &k.Components[i]
			if c.ForEach.IsZero() {
				pass(c, scope{})
				continue
			}
			r.copy(c.ForEach, scope{}, placeholders)
			src, _ := c.ForEach.list(r.src)
			dst, _ := c.ForEach.list(r.dst)
			for i := range src {
				if item, ok := src[i].(map[string]any); ok {
					pass(c, scope{item, dst[i].(map[string]any)})
				}
			}
		}
	}
	return r.dst
}

// Reduce returns the list of pods of an object of the kind, without the metadata.
// Only the first pod has containers: all of them are the same.
func (i Intermediate) Reduce(obj *unstructured.Unstructured) map[string]any {
	r := &reducer{src: obj.Object, dst: map[string]any{}}
	r.copy(i.Pods, scope{}, func(v any) any {
		out := placeholders(v)
		list, ok := v.([]any)
		if !ok || len(list) == 0 {
			return out
		}
		if pod, ok := list[0].(map[string]any); ok {
			out.([]any)[0] = map[string]any{"spec": reducePodSpec(pod["spec"])}
		}
		return out
	})
	return r.dst
}

// ReducePodSpec returns the resources of a PodSpec, and its containers with their
// names, resources and restart policies.
func ReducePodSpec(spec map[string]any) map[string]any {
	return reducePodSpec(spec).(map[string]any)
}

// scope is an item of ForEach in both objects.
type scope struct{ src, dst map[string]any }

type reducer struct{ src, dst map[string]any }

func (r *reducer) flags(c *Component, at scope) {
	r.copy(c.When, at, flag)
	for i := range c.Containers {
		r.copy(c.Containers[i].When, at, flag)
	}
}

func (r *reducer) podSpec(c *Component, at scope) { r.copy(c.PodSpec, at, reducePodSpec) }

func (r *reducer) fields(c *Component, at scope) {
	r.copy(c.Replicas, at, number)
	r.copy(c.TemplateRef, at, only("apiVersion", "kind", "name"))
	for _, t := range []Template{c.Name, c.Pods.Name} {
		r.names(t, at)
	}
	for i := range c.Containers {
		ct := &c.Containers[i]
		r.names(ct.Name, at)
		for _, p := range []Path{ct.Resources, ct.OverriddenBy, ct.InheritsFrom} {
			r.copy(p, at, resources)
		}
		for _, m := range ct.MemorySettings {
			r.copy(m.Field, at, func(v any) any {
				if s, ok := v.(string); ok {
					return runtimecap.Relevant(runtimecap.Runtime(m.Runtime), s)
				}
				return number(v)
			})
		}
	}
}

func (r *reducer) names(t Template, at scope) {
	for _, p := range t.parts {
		r.copy(p.item, at, scalar)
	}
}

// copy adds the value at the path to the result, as reduce returns it. Lists on
// the way keep their length, so that items stay at their index.
func (r *reducer) copy(p Path, at scope, reduce func(any) any) {
	if p.IsZero() {
		return
	}
	src, dst := r.src, r.dst
	if p.item {
		src, dst = at.src, at.dst
	}
	for i, s := range p.steps {
		v := src[s.field]
		if v == nil {
			return
		}
		last := i == len(p.steps)-1
		if s.name == "" {
			if last {
				dst[s.field] = merge(dst[s.field], reduce(v))
				return
			}
			next, ok := v.(map[string]any)
			if !ok {
				dst[s.field] = merge(dst[s.field], neutral(v))
				return
			}
			dst[s.field] = merge(dst[s.field], map[string]any{})
			src, dst = next, dst[s.field].(map[string]any)
			continue
		}
		dst[s.field] = merge(dst[s.field], placeholders(v))
		list, ok := v.([]any)
		if !ok {
			return
		}
		found := indexNamed(list, s.name)
		if found < 0 {
			return
		}
		src, dst = list[found].(map[string]any), dst[s.field].([]any)[found].(map[string]any)
		dst["name"] = s.name
		if last {
			merge(dst, reduce(src))
			return
		}
	}
}

func indexNamed(list []any, name string) int {
	for i, v := range list {
		if m, ok := v.(map[string]any); ok && m["name"] == name {
			return i
		}
	}
	return -1
}

// merge adds the fields of b to those of a, which are the same value of the
// source reduced in two ways.
func merge(a, b any) any {
	switch a := a.(type) {
	case map[string]any:
		if b, ok := b.(map[string]any); ok {
			for k, v := range b {
				a[k] = merge(a[k], v)
			}
		}
		return a
	case []any:
		if b, ok := b.([]any); ok && len(a) == len(b) {
			for i, v := range b {
				a[i] = merge(a[i], v)
			}
		}
		return a
	}
	return b
}

// neutral returns a value of the same type without what was in it. A wrong type
// stays an error for View.
func neutral(v any) any {
	switch v.(type) {
	case map[string]any:
		return map[string]any{}
	case []any:
		return []any{}
	case string:
		return ""
	case bool:
		return v // Otherwise it could turn off what a component depends on.
	case nil:
		return nil
	}
	return int64(0)
}

// placeholders returns a list with a neutral value for each item.
func placeholders(v any) any {
	list, ok := v.([]any)
	if !ok {
		return neutral(v)
	}
	out := make([]any, len(list))
	for i := range list {
		out[i] = neutral(list[i])
	}
	return out
}

func flag(v any) any {
	switch v := v.(type) {
	case bool:
		return v
	case map[string]any, []any:
		return placeholders(v)
	}
	return true
}

func number(v any) any {
	switch v.(type) {
	case int64, float64:
		return v
	}
	return neutral(v)
}

// scalar keeps names, quantities and numbers.
func scalar(v any) any {
	if s, ok := v.(string); ok && len(s) <= 253 {
		return s
	}
	return number(v)
}

// only returns a function that keeps these fields of an object, if they are
// scalars.
func only(fields ...string) func(any) any {
	return func(v any) any {
		m, ok := v.(map[string]any)
		if !ok {
			return neutral(v)
		}
		out := map[string]any{}
		for _, f := range fields {
			if m[f] != nil {
				out[f] = scalar(m[f])
			}
		}
		return out
	}
}

// resources keeps the requests, limits and claims of a container.
func resources(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return neutral(v)
	}
	out := map[string]any{}
	for _, f := range []string{"requests", "limits"} {
		switch list := m[f].(type) {
		case nil:
		case map[string]any:
			values := make(map[string]any, len(list))
			for name, q := range list {
				values[name] = scalar(q)
			}
			out[f] = values
		default:
			out[f] = neutral(list)
		}
	}
	if m["claims"] != nil {
		out["claims"] = eachItem(m["claims"], only("name", "request"))
	}
	return out
}

func eachItem(v any, reduce func(any) any) any {
	out := placeholders(v)
	if list, ok := v.([]any); ok {
		for i := range list {
			out.([]any)[i] = reduce(list[i])
		}
	}
	return out
}

func reducePodSpec(v any) any {
	spec, ok := v.(map[string]any)
	if !ok {
		if v == nil {
			return map[string]any{}
		}
		return neutral(v)
	}
	out := map[string]any{}
	for _, f := range podContainers {
		if spec[f] != nil {
			out[f] = eachItem(spec[f], reduceContainer)
		}
	}
	if spec["resources"] != nil {
		out["resources"] = resources(spec["resources"])
	}
	return out
}

func reduceContainer(v any) any {
	c, ok := v.(map[string]any)
	if !ok {
		return neutral(v)
	}
	out := only("name", "restartPolicy")(c).(map[string]any)
	if c["resources"] != nil {
		out["resources"] = resources(c["resources"])
	}
	if c["resizePolicy"] != nil {
		out["resizePolicy"] = eachItem(c["resizePolicy"], only("resourceName", "restartPolicy"))
	}
	return out
}

// Variables returns the runtimes of the environment variables that definitions
// name for the memory of a container. Two definitions can use the same name.
func (r *Registry) Variables() map[string][]runtimecap.Runtime {
	out := map[string][]runtimecap.Runtime{}
	for _, d := range r.definitions {
		for _, c := range d.Components {
			for _, ct := range c.Containers {
				for _, m := range ct.MemorySettings {
					runtime := runtimecap.Runtime(m.Runtime)
					if m.Variable != "" && !slices.Contains(out[m.Variable], runtime) {
						out[m.Variable] = append(out[m.Variable], runtime)
					}
				}
			}
		}
	}
	for _, list := range out {
		slices.Sort(list)
	}
	return out
}

// Intermediates returns the intermediate kinds that have no definition of their
// own, sorted by group and kind.
func (r *Registry) Intermediates() []Intermediate {
	out := make([]Intermediate, 0, len(r.intermediates))
	for _, d := range sorted(maps.Values(r.intermediates)) {
		if r.Lookup(d.GroupKind()) == nil {
			out = append(out, Intermediate{Object: d.Object, Pods: r.podLists[d.GroupKind()]})
		}
	}
	return out
}
