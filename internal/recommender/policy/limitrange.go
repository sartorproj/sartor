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

package policy

import (
	"fmt"
	"math"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// Resource names.
const (
	ResourceCPU    = "cpu"
	ResourceMemory = "memory"
)

// LimitRangeItem holds the Container constraints of one LimitRange on cpu
// and memory. Ratio values are plain numbers.
type LimitRangeItem struct {
	Name                 string
	Min, Max, Default    autoscalingv1alpha1.ResourceValues
	MaxLimitRequestRatio autoscalingv1alpha1.ResourceValues
}

// FromLimitRanges converts the Container constraints of LimitRanges.
func FromLimitRanges(items []corev1.LimitRange) []LimitRangeItem {
	out := make([]LimitRangeItem, 0, len(items))
	for _, lr := range items {
		item := LimitRangeItem{Name: lr.Name}
		found := false
		for _, l := range lr.Spec.Limits {
			if l.Type != corev1.LimitTypeContainer {
				continue
			}
			for _, p := range []struct {
				dst *autoscalingv1alpha1.ResourceValues
				src corev1.ResourceList
			}{{&item.Min, l.Min}, {&item.Max, l.Max}, {&item.Default, l.Default}, {&item.MaxLimitRequestRatio, l.MaxLimitRequestRatio}} {
				if v, ok := p.src[corev1.ResourceCPU]; ok {
					p.dst.CPU, found = copyQ(&v), true
				}
				if v, ok := p.src[corev1.ResourceMemory]; ok {
					p.dst.Memory, found = copyQ(&v), true
				}
			}
		}
		if found {
			out = append(out, item)
		}
	}
	return out
}

// Combine merges LimitRanges into the strictest constraint of each kind:
// admission checks a container against every LimitRange of the namespace.
// Defaults come from the first LimitRange by name that sets one (a missing
// default limit defaults to the maximum, as the API server does).
func Combine(items []LimitRangeItem) (*autoscalingv1alpha1.LimitRangeConstraints, []string) {
	if len(items) == 0 {
		return nil, nil
	}
	sorted := append([]LimitRangeItem(nil), items...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	out := &autoscalingv1alpha1.LimitRangeConstraints{
		Min: &autoscalingv1alpha1.ResourceValues{}, Max: &autoscalingv1alpha1.ResourceValues{},
		Default: &autoscalingv1alpha1.ResourceValues{}, MaxLimitRequestRatio: &autoscalingv1alpha1.ResourceValues{},
	}
	for _, it := range sorted {
		out.Names = append(out.Names, it.Name)
		for _, res := range []string{ResourceCPU, ResourceMemory} {
			setIf(out.Min, res, get(&it.Min, res), func(cur, v *resource.Quantity) bool { return v.Cmp(*cur) > 0 })
			setIf(out.Max, res, get(&it.Max, res), func(cur, v *resource.Quantity) bool { return v.Cmp(*cur) < 0 })
			setIf(out.MaxLimitRequestRatio, res, get(&it.MaxLimitRequestRatio, res), func(cur, v *resource.Quantity) bool { return v.Cmp(*cur) < 0 })
			def := get(&it.Default, res)
			if def == nil {
				def = get(&it.Max, res)
			}
			setIf(out.Default, res, def, func(*resource.Quantity, *resource.Quantity) bool { return false })
		}
	}
	var warnings []string
	for _, res := range []string{ResourceCPU, ResourceMemory} {
		mn, mx := get(out.Min, res), get(out.Max, res)
		if mn != nil && mx != nil && mn.Cmp(*mx) > 0 {
			warnings = append(warnings, fmt.Sprintf(
				"The %s contradict each other: the %s minimum %s is above the maximum %s, so no value is accepted; only the maximum is enforced",
				lrNames(out.Names), res, quantityText(mn), quantityText(mx)))
		}
	}
	for _, v := range []**autoscalingv1alpha1.ResourceValues{&out.Min, &out.Max, &out.Default, &out.MaxLimitRequestRatio} {
		if (*v).CPU == nil && (*v).Memory == nil {
			*v = nil
		}
	}
	return out, warnings
}

func setIf(dst *autoscalingv1alpha1.ResourceValues, res string, v *resource.Quantity, better func(cur, v *resource.Quantity) bool) {
	if v == nil {
		return
	}
	cur := get(dst, res)
	if cur != nil && !better(cur, v) {
		return
	}
	if res == ResourceCPU {
		dst.CPU = copyQ(v)
	} else {
		dst.Memory = copyQ(v)
	}
}

func get(v *autoscalingv1alpha1.ResourceValues, res string) *resource.Quantity {
	if v == nil {
		return nil
	}
	if res == ResourceCPU {
		return v.CPU
	}
	return v.Memory
}

// Bounds are the LimitRange constraints on one resource.
type Bounds struct {
	Names                []string
	Min, Max, Default    *resource.Quantity
	MaxLimitRequestRatio *resource.Quantity
	resourceName         string
}

// BoundsFor returns the constraints of c on res.
func BoundsFor(c *autoscalingv1alpha1.LimitRangeConstraints, res string) Bounds {
	if c == nil {
		return Bounds{resourceName: res}
	}
	b := Bounds{
		Names: c.Names, Min: get(c.Min, res), Max: get(c.Max, res), Default: get(c.Default, res),
		MaxLimitRequestRatio: get(c.MaxLimitRequestRatio, res), resourceName: res,
	}
	if b.Min != nil && b.Max != nil && b.Min.Cmp(*b.Max) > 0 {
		b.Min = nil
	}
	return b
}

// Empty reports whether b constrains nothing.
func (b Bounds) Empty() bool {
	return b.Min == nil && b.Max == nil && b.Default == nil && b.MaxLimitRequestRatio == nil
}

// Adjustment is one change made to satisfy a LimitRange.
type Adjustment struct {
	// Limit is true when the limit changed, else the request.
	Limit         bool
	Before, After *resource.Quantity
	Key, Label    string
	Bound         *resource.Quantity
	BoundName     string
}

// Enforced is the outcome of EnforceLimitRange.
type Enforced struct {
	Request, Limit *resource.Quantity
	Adjustments    []Adjustment
	Warnings       []string
}

// EnforceLimitRange returns request and limit adjusted so LimitRanger
// admission accepts them: the request and the limit within min and max, a
// limit where admission would otherwise apply a default limit below the
// request or break maxLimitRequestRatio, and the limit to request ratio
// within maxLimitRequestRatio. A nil limit means the container sets none.
// limitFloor is the lowest limit the container needs (a runtime memory cap
// plus overhead, its observed peak, or room above a scaling target): to keep the ratio, the request is
// raised rather than the limit lowered below it. A nil request is left
// alone.
func EnforceLimitRange(request, limit *resource.Quantity, b Bounds, limitFloor *resource.Quantity) Enforced {
	out := Enforced{Request: copyQ(request), Limit: copyQ(limit)}
	if request == nil || b.Empty() {
		return out
	}
	res := b.resourceName
	adjust := func(isLimit bool, to *resource.Quantity, key, label, boundName string, bound *resource.Quantity) {
		target := &out.Request
		if isLimit {
			target = &out.Limit
		}
		out.Adjustments = append(out.Adjustments, Adjustment{
			Limit: isLimit, Before: copyQ(*target), After: copyQ(to), Key: key, Label: label, Bound: copyQ(bound), BoundName: boundName,
		})
		*target = copyQ(to)
	}
	names := lrNames(b.Names)

	if b.Min != nil && out.Request.Cmp(*b.Min) < 0 {
		adjust(false, b.Min, "limitRangeMin", "Raised to the LimitRange minimum", "min", b.Min)
	}
	if b.Max != nil && out.Request.Cmp(*b.Max) > 0 {
		adjust(false, b.Max, "limitRangeMax", "Lowered to the LimitRange maximum", "max", b.Max)
		out.Warnings = append(out.Warnings, fmt.Sprintf(
			"The %s request was lowered to the LimitRange maximum %s (%s); usage needs more, so raise the maximum or expect contention",
			res, quantityText(b.Max), names))
	}

	if out.Limit == nil {
		out.requireLimit(b, adjust)
		return out
	}
	if b.Min != nil && out.Limit.Cmp(*b.Min) < 0 {
		adjust(true, b.Min, "limitRangeMin", "Raised to the LimitRange minimum", "min", b.Min)
	}
	if b.Max != nil && out.Limit.Cmp(*b.Max) > 0 {
		adjust(true, b.Max, "limitRangeMax", "Lowered to the LimitRange maximum", "max", b.Max)
		if limitFloor != nil && limitFloor.Cmp(*b.Max) > 0 {
			out.Warnings = append(out.Warnings, fmt.Sprintf(
				"The LimitRange maximum %s %s (%s) is below the %s limit the container needs (%s): %s",
				res, quantityText(b.Max), names, res, quantityText(limitFloor), belowFloor(res)))
		}
	}
	if out.Limit.Cmp(*out.Request) < 0 {
		adjust(true, out.Request, "limitCoversRequest", "Raised to the request, because Kubernetes rejects a limit below the request", "request", out.Request)
	}
	if r := b.MaxLimitRequestRatio; r != nil && ratio(out.Limit, out.Request) > r.AsApproximateFloat64() {
		out.fixRatio(res, b, limitFloor, adjust)
	}
	return out
}

type adjustFunc func(isLimit bool, to *resource.Quantity, key, label, boundName string, bound *resource.Quantity)

// requireLimit sets a limit when the container has none but admission
// would reject it: maxLimitRequestRatio requires a limit, and the default
// limit admission applies must cover the request and keep the ratio.
func (out *Enforced) requireLimit(b Bounds, adjust adjustFunc) {
	res := b.resourceName
	def := b.Default
	if def == nil {
		def = b.Max
	}
	r := b.MaxLimitRequestRatio
	why := ""
	switch {
	case def == nil && r == nil:
		return
	case def == nil:
		why = "its maxLimitRequestRatio requires a limit"
	case def.Cmp(*out.Request) < 0:
		why = fmt.Sprintf("without one, admission applies the default limit %s, which is below the request", quantityText(def))
	case r != nil && ratio(def, out.Request) > r.AsApproximateFloat64():
		why = fmt.Sprintf("without one, admission applies the default limit %s, which breaks the maxLimitRequestRatio %s",
			quantityText(def), quantityText(r))
	default:
		return
	}
	// The loosest limit admission accepts.
	limit := copyQ(out.Request)
	switch {
	case r != nil:
		limit = scaleDown(res, out.Request, r.AsApproximateFloat64())
	case b.Max != nil:
		limit = copyQ(b.Max)
	case def.Cmp(*out.Request) > 0:
		limit = copyQ(def)
	}
	if b.Max != nil && limit.Cmp(*b.Max) > 0 {
		limit = copyQ(b.Max)
	}
	if limit.Cmp(*out.Request) < 0 {
		limit = copyQ(out.Request)
	}
	adjust(true, limit, "limitRangeRequiresLimit", "Set to satisfy the LimitRange: "+why, "request", out.Request)
	out.Warnings = append(out.Warnings, fmt.Sprintf("A %s limit of %s is set regardless of the limit policy (%s): %s.",
		res, quantityText(limit), lrNames(b.Names), why))
}

// fixRatio brings limit/request within maxLimitRequestRatio: the limit is
// lowered, unless that breaks limitFloor; then the request is raised.
func (out *Enforced) fixRatio(res string, b Bounds, limitFloor *resource.Quantity, adjust adjustFunc) {
	r := b.MaxLimitRequestRatio.AsApproximateFloat64()
	label := fmt.Sprintf("the LimitRange maxLimitRequestRatio %s", quantityText(b.MaxLimitRequestRatio))
	if r < 1 {
		adjust(true, out.Request, "limitRangeRatio", "Lowered to the request, the closest to "+label, "request", out.Request)
		out.Warnings = append(out.Warnings, fmt.Sprintf(
			"%s (%s) is below 1, so no %s limit at or above the request is accepted", label, lrNames(b.Names), res))
		return
	}
	lowered := scaleDown(res, out.Request, r)
	if limitFloor == nil || lowered.Cmp(*limitFloor) >= 0 {
		adjust(true, lowered, "limitRangeRatio", "Lowered to keep the limit within "+label+" of the request", "maxLimitRequestRatio", b.MaxLimitRequestRatio)
		return
	}
	raised := scaleUp(res, out.Limit, 1/r)
	if b.Max == nil || raised.Cmp(*b.Max) <= 0 {
		adjust(false, raised, "limitRangeRatio", "Raised to keep the limit within "+label+" of the request", "maxLimitRequestRatio", b.MaxLimitRequestRatio)
		return
	}
	adjust(true, lowered, "limitRangeRatio", "Lowered to keep the limit within "+label+" of the request", "maxLimitRequestRatio", b.MaxLimitRequestRatio)
	out.Warnings = append(out.Warnings, fmt.Sprintf(
		"The %s limit was lowered to %s, below what the container needs (%s), because %s and the LimitRange maximum leave no room; it can be %s",
		res, quantityText(lowered), quantityText(limitFloor), label, outcomeOf(res)))
}

// outcomeOf names what a limit that is too low does to a container.
func outcomeOf(res string) string {
	if res == ResourceCPU {
		return "throttled"
	}
	return "OOM-killed"
}

func belowFloor(res string) string {
	if res == ResourceCPU {
		return "it can be throttled before its autoscaler adds pods; raise the maximum"
	}
	return "it can be OOM-killed; lower its runtime memory cap or raise the maximum"
}

func ratio(limit, request *resource.Quantity) float64 {
	r := request.AsApproximateFloat64()
	if r <= 0 {
		return math.Inf(1)
	}
	return limit.AsApproximateFloat64() / r
}

// scaleDown returns q*f rounded down to millicores or MiB (bytes when a
// MiB would drop below q), so the ratio it is derived from is never
// exceeded.
func scaleDown(res string, q *resource.Quantity, f float64) *resource.Quantity {
	if res == ResourceCPU {
		return resource.NewMilliQuantity(int64(math.Floor(float64(q.MilliValue())*f+1e-6)), resource.DecimalSI)
	}
	exact := int64(math.Floor(math.Min(float64(q.Value())*f, 1<<60) + 1e-6))
	if rounded := exact / mib * mib; rounded >= q.Value() {
		exact = rounded
	}
	return resource.NewQuantity(exact, resource.BinarySI)
}

// scaleUp returns q*f rounded up to millicores or MiB.
func scaleUp(res string, q *resource.Quantity, f float64) *resource.Quantity {
	if res == ResourceCPU {
		return resource.NewMilliQuantity(int64(math.Ceil(float64(q.MilliValue())*f-1e-6)), resource.DecimalSI)
	}
	return ceilMiB(float64(q.Value()) * f)
}

func copyQ(q *resource.Quantity) *resource.Quantity {
	if q == nil {
		return nil
	}
	c := q.DeepCopy()
	return &c
}

// lrNames names the LimitRanges for messages.
func lrNames(names []string) string {
	if len(names) == 1 {
		return "LimitRange " + names[0]
	}
	return "LimitRanges " + strings.Join(names, ", ")
}
