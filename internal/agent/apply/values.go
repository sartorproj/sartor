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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

type values = autoscalingv1alpha1.AppliedValues

// pair is the request and the limit of one resource. One that is missing isn't set: a
// request is zero then, and a limit has no end.
type pair struct{ request, limit *resource.Quantity }

func cpuOf(v values) pair    { return pair{v.CPURequest, v.CPULimit} }
func memoryOf(v values) pair { return pair{v.MemoryRequest, v.MemoryLimit} }

func join(cpu, memory pair) values {
	return values{CPURequest: cpu.request, CPULimit: cpu.limit, MemoryRequest: memory.request, MemoryLimit: memory.limit}
}

func same(a, b *resource.Quantity) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Cmp(*b) == 0
}

func (p pair) equal(o pair) bool { return same(p.request, o.request) && same(p.limit, o.limit) }

func equal(a, b values) bool { return cpuOf(a).equal(cpuOf(b)) && memoryOf(a).equal(memoryOf(b)) }

func lessRequest(a, b *resource.Quantity) bool {
	switch {
	case b == nil || b.IsZero():
		return false
	case a == nil:
		return true
	}
	return a.Cmp(*b) < 0
}

func lessLimit(a, b *resource.Quantity) bool {
	if a == nil {
		return false
	}
	return b == nil || a.Cmp(*b) < 0
}

// lower reports whether p gives less than o in any way.
func (p pair) lower(o pair) bool {
	return lessRequest(p.request, o.request) || lessLimit(p.limit, o.limit)
}

// drops reports whether p has no value where o has one. Kubernetes doesn't allow that for
// a pod that exists.
func (p pair) drops(o pair) bool {
	return p.request == nil && o.request != nil || p.limit == nil && o.limit != nil
}

// more returns the larger request and the larger limit. The request can't get above the
// limit that way.
func (p pair) more(o pair) pair {
	if lessRequest(p.request, o.request) {
		p.request = o.request
	}
	if lessLimit(p.limit, o.limit) {
		p.limit = o.limit
	}
	return p
}

func more(a, b values) values {
	return join(cpuOf(a).more(cpuOf(b)), memoryOf(a).more(memoryOf(b)))
}

func valuesOf(r corev1.ResourceRequirements) values {
	get := func(l corev1.ResourceList, name corev1.ResourceName) *resource.Quantity {
		if q, ok := l[name]; ok {
			return &q
		}
		return nil
	}
	return values{
		CPURequest: get(r.Requests, corev1.ResourceCPU), CPULimit: get(r.Limits, corev1.ResourceCPU),
		MemoryRequest: get(r.Requests, corev1.ResourceMemory), MemoryLimit: get(r.Limits, corev1.ResourceMemory),
	}
}

func requirements(v values) corev1.ResourceRequirements {
	out := corev1.ResourceRequirements{Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{}}
	set := func(l corev1.ResourceList, name corev1.ResourceName, q *resource.Quantity) {
		if q != nil {
			l[name] = *q
		}
	}
	set(out.Requests, corev1.ResourceCPU, v.CPURequest)
	set(out.Requests, corev1.ResourceMemory, v.MemoryRequest)
	set(out.Limits, corev1.ResourceCPU, v.CPULimit)
	set(out.Limits, corev1.ResourceMemory, v.MemoryLimit)
	return out
}

// text shows values to people.
func text(v values) string {
	show := func(q *resource.Quantity) string {
		if q == nil {
			return "none"
		}
		return q.String()
	}
	return fmt.Sprintf("cpu request %s and limit %s, memory request %s and limit %s",
		show(v.CPURequest), show(v.CPULimit), show(v.MemoryRequest), show(v.MemoryLimit))
}

// templateValues are what the pod template itself says.
func templateValues(spec *corev1.PodSpec, name string) (values, bool) {
	i := slices.IndexFunc(spec.Containers, func(c corev1.Container) bool { return c.Name == name })
	if i < 0 {
		return values{}, false
	}
	return valuesOf(spec.Containers[i].Resources), true
}

// effective returns what a pod gets from the template when nobody changes anything:
// Kubernetes takes the limit for a missing request, and fills in the rest from the
// LimitRanges of the namespace.
func effective(v values, ranges []corev1.LimitRange) values {
	fill := func(to **resource.Quantity, l corev1.ResourceList, name corev1.ResourceName) {
		if q, ok := l[name]; ok && *to == nil {
			*to = &q
		}
	}
	own := requirements(v).Limits
	fill(&v.CPURequest, own, corev1.ResourceCPU)
	fill(&v.MemoryRequest, own, corev1.ResourceMemory)
	for _, r := range ranges {
		for _, l := range r.Spec.Limits {
			if l.Type != corev1.LimitTypeContainer {
				continue
			}
			fill(&v.CPURequest, l.DefaultRequest, corev1.ResourceCPU)
			fill(&v.MemoryRequest, l.DefaultRequest, corev1.ResourceMemory)
			fill(&v.CPULimit, l.Default, corev1.ResourceCPU)
			fill(&v.MemoryLimit, l.Default, corev1.ResourceMemory)
		}
	}
	return v
}

// parse reads values from a message. Kubernetes allows larger ones than any computer has.
func parse(v *agentv1.ResourceValues) (values, error) {
	var out values
	var errs []error
	read := func(name, s string) *resource.Quantity {
		if s == "" {
			return nil
		}
		q, err := resource.ParseQuantity(s)
		switch {
		case err != nil || len(s) > 64:
			errs = append(errs, fmt.Errorf("%s: %.64q is no quantity", name, s))
			return nil
		case q.Sign() <= 0:
			errs = append(errs, fmt.Errorf("%s has to be more than zero", name))
		case q.Cmp(largest) > 0:
			errs = append(errs, fmt.Errorf("%s is too large", name))
		}
		return &q
	}
	out.CPURequest, out.CPULimit = read("cpu request", v.GetCpuRequest()), read("cpu limit", v.GetCpuLimit())
	out.MemoryRequest, out.MemoryLimit = read("memory request", v.GetMemoryRequest()), read("memory limit", v.GetMemoryLimit())
	return out, errors.Join(errs...)
}

var largest = resource.MustParse("1Pi")

// filled returns v with what is missing in it from the template.
func filled(v, template values) values {
	take := func(q, t *resource.Quantity) *resource.Quantity {
		if q == nil {
			return t
		}
		return q
	}
	return values{
		CPURequest: take(v.CPURequest, template.CPURequest), CPULimit: take(v.CPULimit, template.CPULimit),
		MemoryRequest: take(v.MemoryRequest, template.MemoryRequest), MemoryLimit: take(v.MemoryLimit, template.MemoryLimit),
	}
}

// Limits are those of the agent. The server doesn't know them, and can't change them.
type Limits struct {
	// MaxDecreasePercent is how much less one change can give.
	MaxDecreasePercent int
	// Floor and Ceiling are for each container. They can miss a resource.
	Floor, Ceiling corev1.ResourceList
}

// ParseResources reads amounts such as cpu=10m,memory=32Mi.
func ParseResources(s string) (corev1.ResourceList, error) {
	out := corev1.ResourceList{}
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		name, amount, _ := strings.Cut(part, "=")
		q, err := resource.ParseQuantity(amount)
		if err != nil || q.Sign() <= 0 || name != string(corev1.ResourceCPU) && name != string(corev1.ResourceMemory) {
			return nil, fmt.Errorf("%q isn't like cpu=10m or memory=32Mi", part)
		}
		out[corev1.ResourceName(name)] = q
	}
	return out, nil
}

// check returns why values are not allowed. Only what changes is looked at.
func (l Limits) check(from, to values) error {
	var errs []error
	each := func(name corev1.ResourceName, from, to pair) {
		if lessLimit(to.limit, to.request) && to.request != nil {
			errs = append(errs, fmt.Errorf("the %s request is above the limit", name))
		}
		one := func(what string, from, to *resource.Quantity) {
			if to == nil || same(from, to) {
				return
			}
			if floor, ok := l.Floor[name]; ok && to.Cmp(floor) < 0 {
				errs = append(errs, fmt.Errorf("the %s %s %s is below %s, the least this agent gives", name, what, to, &floor))
			}
			if ceiling, ok := l.Ceiling[name]; ok && to.Cmp(ceiling) > 0 {
				errs = append(errs, fmt.Errorf("the %s %s %s is above %s, the most this agent gives", name, what, to, &ceiling))
			}
			if from != nil && to.AsApproximateFloat64() < from.AsApproximateFloat64()*float64(100-l.MaxDecreasePercent)/100 {
				errs = append(errs, fmt.Errorf("the %s %s %s is more than %d%% below %s, which is more than one change can take away",
					name, what, to, l.MaxDecreasePercent, from))
			}
		}
		one("request", from.request, to.request)
		one("limit", from.limit, to.limit)
	}
	each(corev1.ResourceCPU, cpuOf(from), cpuOf(to))
	each(corev1.ResourceMemory, memoryOf(from), memoryOf(to))
	return errors.Join(errs...)
}

type containers = map[string]autoscalingv1alpha1.AppliedContainer

// lowers reports whether a change takes anything away, and whether that is memory.
func lowers(cs containers) (anything, memory bool) {
	for _, c := range cs {
		m := memoryOf(c.To).lower(memoryOf(c.From))
		memory = memory || m
		anything = anything || m || cpuOf(c.To).lower(cpuOf(c.From))
	}
	return anything, memory
}

// raises reports whether a change gives more of anything.
func raises(cs containers) bool {
	for _, c := range cs {
		if cpuOf(c.From).lower(cpuOf(c.To)) || memoryOf(c.From).lower(memoryOf(c.To)) {
			return true
		}
	}
	return false
}

func sameContainers(a, b containers) bool {
	return maps.EqualFunc(a, b, func(x, y autoscalingv1alpha1.AppliedContainer) bool {
		return equal(x.Template, y.Template) && equal(x.From, y.From) && equal(x.To, y.To)
	})
}

// known reports whether a pair is one that Sartor or the template gave a container.
func known(c autoscalingv1alpha1.AppliedContainer, have values) bool {
	all := append([]values{c.From, c.To, c.Template}, c.Earlier...)
	return slices.ContainsFunc(all, func(v values) bool { return cpuOf(v).equal(cpuOf(have)) }) &&
		slices.ContainsFunc(all, func(v values) bool { return memoryOf(v).equal(memoryOf(have)) })
}

const maxEarlier = 10

// remember adds values that pods can still have.
func remember(earlier []values, more ...values) []values {
	earlier = slices.Clone(earlier)
	for _, v := range more {
		earlier = slices.DeleteFunc(earlier, func(e values) bool { return equal(e, v) })
		earlier = append(earlier, v)
	}
	return earlier[max(0, len(earlier)-maxEarlier):]
}
