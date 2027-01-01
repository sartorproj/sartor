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

package strategy

import (
	"math"
	"strconv"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// Value identifies one recommended value of a container.
type Value int

// The recommended values of a container, in calculation order.
const (
	CPURequest Value = iota
	CPULimit
	MemoryRequest
	MemoryLimit
	numValues
)

// Values lists every Value in calculation order.
var Values = [numValues]Value{CPURequest, CPULimit, MemoryRequest, MemoryLimit}

// Resource returns cpu or memory.
func (v Value) Resource() string {
	if v == MemoryRequest || v == MemoryLimit {
		return resourceTypeMemory
	}
	return resourceTypeCPU
}

// IsLimit reports whether v is a limit.
func (v Value) IsLimit() bool {
	return v == CPULimit || v == MemoryLimit
}

// String returns for example "cpu request".
func (v Value) String() string {
	if v.IsLimit() {
		return v.Resource() + " limit"
	}
	return v.Resource() + " request"
}

// Get returns the value v of rec.
func (v Value) Get(rec *Recommendation) *resource.Quantity {
	return *v.field(rec)
}

func (v Value) field(rec *Recommendation) **resource.Quantity {
	switch v {
	case CPURequest:
		return &rec.Requests.CPU
	case CPULimit:
		return &rec.Limits.CPU
	case MemoryRequest:
		return &rec.Requests.Memory
	default:
		return &rec.Limits.Memory
	}
}

// Explanation records the calculation steps of each value of a
// recommendation in the order they ran. Every code path that sets a value
// records the step that set it, so the output of the last step is the
// recommended value.
type Explanation struct {
	steps   [numValues][]autoscalingv1alpha1.CalculationStep
	omitted [numValues]string
}

// Omit records why v is deliberately not recommended and drops its steps.
func (e *Explanation) Omit(v Value, reason string) {
	e.steps[v] = nil
	e.omitted[v] = reason
}

// Omitted returns the reason v is deliberately not recommended, if any.
func (e *Explanation) Omitted(v Value) string {
	return e.omitted[v]
}

// Add appends a step to the steps of v.
func (e *Explanation) Add(v Value, s autoscalingv1alpha1.CalculationStep) {
	cur := e.steps[v]
	// The full slice expression makes copies of a Recommendation independent.
	e.steps[v] = append(cur[:len(cur):len(cur)], s)
}

// Reset replaces the steps of v, when a later stage recalculates the value
// from other inputs.
func (e *Explanation) Reset(v Value, steps ...autoscalingv1alpha1.CalculationStep) {
	e.steps[v] = append([]autoscalingv1alpha1.CalculationStep(nil), steps...)
	e.omitted[v] = ""
}

// Steps returns the steps of v.
func (e *Explanation) Steps(v Value) []autoscalingv1alpha1.CalculationStep {
	return e.steps[v]
}

// NewStep returns a calculation step.
func NewStep(key, label string, basis autoscalingv1alpha1.StepBasis, out autoscalingv1alpha1.StepValue, in ...autoscalingv1alpha1.StepValue) autoscalingv1alpha1.CalculationStep {
	out.Name = ""
	return autoscalingv1alpha1.CalculationStep{Key: key, Label: label, Basis: basis, Inputs: in, Output: out}
}

// QuantityValue returns q as a step value: millicores for cpu, bytes for memory.
func QuantityValue(name, res string, q *resource.Quantity) autoscalingv1alpha1.StepValue {
	if q == nil {
		return autoscalingv1alpha1.StepValue{Name: name, Unit: unitOf(res)}
	}
	if res == resourceTypeCPU {
		return autoscalingv1alpha1.StepValue{Name: name, Value: strconv.FormatInt(q.MilliValue(), 10), Unit: autoscalingv1alpha1.StepUnitMillicores}
	}
	return autoscalingv1alpha1.StepValue{Name: name, Value: strconv.FormatInt(q.Value(), 10), Unit: autoscalingv1alpha1.StepUnitBytes}
}

// AmountValue returns v (cores for cpu, bytes for memory) as a step value
// in millicores or bytes, rounded to three decimals.
func AmountValue(name, res string, v float64) autoscalingv1alpha1.StepValue {
	if res == resourceTypeCPU {
		v *= 1000
	}
	return autoscalingv1alpha1.StepValue{Name: name, Value: formatDecimal(v), Unit: unitOf(res)}
}

// PercentValue returns a percentage as a step value.
func PercentValue(name string, pct float64) autoscalingv1alpha1.StepValue {
	return autoscalingv1alpha1.StepValue{Name: name, Value: formatDecimal(pct), Unit: autoscalingv1alpha1.StepUnitPercent}
}

// ReplicasValue returns a replica count as a step value.
func ReplicasValue(name string, n int32) autoscalingv1alpha1.StepValue {
	return autoscalingv1alpha1.StepValue{Name: name, Value: strconv.FormatInt(int64(n), 10), Unit: autoscalingv1alpha1.StepUnitReplicas}
}

func unitOf(res string) string {
	if res == resourceTypeCPU {
		return autoscalingv1alpha1.StepUnitMillicores
	}
	return autoscalingv1alpha1.StepUnitBytes
}

func formatDecimal(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "0"
	}
	return strconv.FormatFloat(math.Round(v*1000)/1000, 'f', -1, 64)
}

// RequestValue returns the request Value of resource res (cpu or memory).
func RequestValue(res string) Value {
	if res == resourceTypeMemory {
		return MemoryRequest
	}
	return CPURequest
}

// RuleStep returns a rule step that changed v from before to after because
// of bound (a rail, quota, current value, ...) named name.
func RuleStep(v Value, key, label string, before, after *resource.Quantity, name string, bound *resource.Quantity) autoscalingv1alpha1.CalculationStep {
	res := v.Resource()
	return NewStep(key, label, autoscalingv1alpha1.StepBasisRule, QuantityValue("", res, after),
		QuantityValue("value", res, before), QuantityValue(name, res, bound))
}

// RailStep returns the step of a safety rail that changed v. kind is min or max.
func RailStep(v Value, kind string, before, rail *resource.Quantity) autoscalingv1alpha1.CalculationStep {
	field := "CPU"
	if v.Resource() == resourceTypeMemory {
		field = "Memory"
	}
	key, label := "min"+field, "Raised to the Min"+field+" safety rail"
	if kind == "max" {
		key, label = "max"+field, "Lowered to the Max"+field+" safety rail"
	}
	return RuleStep(v, key, label, before, rail, "rail", rail)
}

// OOMFloorStep returns the step that raised the memory value v of an
// OOM-killed container to its current value.
// maybe is true when its OOM kills could not be read.
func OOMFloorStep(v Value, before, current *resource.Quantity, maybe bool) autoscalingv1alpha1.CalculationStep {
	return RuleStep(v, "oomFloor", "Kept at the current "+v.String()+" because the container "+OOMText(maybe),
		before, current, "current", current)
}

// OOMText says that a container was OOM-killed, or may have been.
func OOMText(maybe bool) string {
	if maybe {
		return "may have been OOM-killed (its OOM kills could not be read)"
	}
	return "was OOM-killed"
}

// ThrottleFloorStep returns the step that raised the cpu request of a
// throttled container to its current value.
func ThrottleFloorStep(before, current *resource.Quantity) autoscalingv1alpha1.CalculationStep {
	return RuleStep(CPURequest, "throttleFloor", "Kept at the current cpu request because the container was throttled",
		before, current, "current", current)
}

func (e *Explanation) recordRule(v Value, key, label string, before, after *resource.Quantity, name string, bound *resource.Quantity) {
	e.Add(v, RuleStep(v, key, label, before, after, name, bound))
}

// RecordRail records a safety rail that changed v. kind is min or max.
func (e *Explanation) RecordRail(v Value, kind string, before, rail *resource.Quantity) {
	e.Add(v, RailStep(v, kind, before, rail))
}
