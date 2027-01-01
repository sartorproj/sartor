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

package podvalues

import (
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// Limits are what an agent allows, whatever the server says. The server uses them too, so that
// nobody is asked for a change that the agent refuses.
type Limits struct {
	// MaxDecreasePercent is how much less one change can give.
	MaxDecreasePercent int `json:"maxDecreasePercent"`
	// Floor and Ceiling are for each container. They can miss a resource.
	Floor   corev1.ResourceList `json:"floor,omitempty"`
	Ceiling corev1.ResourceList `json:"ceiling,omitempty"`
}

// Unlimited is for an agent that hasn't said what it allows. Check still refuses what no agent does.
var Unlimited = Limits{MaxDecreasePercent: 100}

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

// Message returns l for the server.
func (l Limits) Message() *agentv1.ApplyLimits {
	amount := func(list corev1.ResourceList, name corev1.ResourceName) string {
		if q, ok := list[name]; ok {
			return q.String()
		}
		return ""
	}
	return &agentv1.ApplyLimits{
		MaxDecreasePercent: int32(l.MaxDecreasePercent), //nolint:gosec // It is from 0 to 100.
		CpuFloor:           amount(l.Floor, corev1.ResourceCPU), MemoryFloor: amount(l.Floor, corev1.ResourceMemory),
		CpuCeiling: amount(l.Ceiling, corev1.ResourceCPU), MemoryCeiling: amount(l.Ceiling, corev1.ResourceMemory),
	}
}

// LimitsOf reads what an agent says. It returns nil for one that says nothing.
func LimitsOf(m *agentv1.ApplyLimits) (*Limits, error) {
	if m == nil {
		return nil, nil
	}
	if p := m.GetMaxDecreasePercent(); p < 0 || p > 100 {
		return nil, fmt.Errorf("%d%% isn't from 0 to 100", p)
	}
	read := func(cpu, memory string) (corev1.ResourceList, error) {
		out := corev1.ResourceList{}
		for name, amount := range map[corev1.ResourceName]string{corev1.ResourceCPU: cpu, corev1.ResourceMemory: memory} {
			if amount == "" {
				continue
			}
			q, err := resource.ParseQuantity(amount)
			if err != nil || q.Sign() <= 0 {
				return nil, fmt.Errorf("%.64q is no amount of %s", amount, name)
			}
			out[name] = q
		}
		return out, nil
	}
	floor, err1 := read(m.GetCpuFloor(), m.GetMemoryFloor())
	ceiling, err2 := read(m.GetCpuCeiling(), m.GetMemoryCeiling())
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	return &Limits{MaxDecreasePercent: int(m.GetMaxDecreasePercent()), Floor: floor, Ceiling: ceiling}, nil
}

// Check returns why an agent doesn't give a container that has from the values to. Only what changes
// is looked at.
func (l Limits) Check(from, to autoscalingv1alpha1.AppliedValues) error {
	var errs []error
	each := func(name corev1.ResourceName, fromRequest, fromLimit, request, limit *resource.Quantity) {
		if request != nil && limit != nil && limit.Cmp(*request) < 0 {
			errs = append(errs, fmt.Errorf("the %s request is above the limit", name))
		}
		one := func(what string, from, to *resource.Quantity) {
			if from == nil && to == nil || from != nil && to != nil && from.Cmp(*to) == 0 {
				return
			}
			if to == nil {
				errs = append(errs, fmt.Errorf("the %s %s has to stay, because it can't be removed from a pod", name, what))
				return
			}
			if floor, ok := l.Floor[name]; ok && to.Cmp(floor) < 0 {
				errs = append(errs, fmt.Errorf("the %s %s %s is below %s, the least this agent gives", name, what, to, &floor))
			}
			if ceiling, ok := l.Ceiling[name]; ok && to.Cmp(ceiling) > 0 {
				errs = append(errs, fmt.Errorf("the %s %s %s is above %s, the most this agent gives", name, what, to, &ceiling))
			}
			// The factor absorbs float errors, such as 0.1*0.7 = 0.07000000000000001.
			if from != nil && to.AsApproximateFloat64()*(1+1e-9) < from.AsApproximateFloat64()*float64(100-l.MaxDecreasePercent)/100 {
				errs = append(errs, fmt.Errorf("the %s %s %s is more than %d%% below %s, which is more than one change can take away",
					name, what, to, l.MaxDecreasePercent, from))
			}
		}
		one("request", fromRequest, request)
		one("limit", fromLimit, limit)
		// Without a limit a container can use all of the node, so any limit takes away more than
		// can be measured.
		if fromLimit == nil && limit != nil {
			errs = append(errs, fmt.Errorf("the container has no %s limit now, and an agent doesn't add one", name))
		}
	}
	each(corev1.ResourceCPU, from.CPURequest, from.CPULimit, to.CPURequest, to.CPULimit)
	each(corev1.ResourceMemory, from.MemoryRequest, from.MemoryLimit, to.MemoryRequest, to.MemoryLimit)
	return errors.Join(errs...)
}
