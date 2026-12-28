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

// Package policy applies the recommendation policy to per-pod
// recommendations: the limit policy, the peak-pod memory floor, the runtime
// memory cap guard, the namespace LimitRanges and the node size.
package policy

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
)

// Values of AppliedPolicy.RuntimeMemoryCap.
const (
	RuntimeCapEnabled     = "enabled"
	RuntimeCapDisabled    = "disabled"
	RuntimeCapUnavailable = "unavailable"
)

// Config is the effective recommendation policy of a Tailoring.
type Config struct {
	MemoryLimit             autoscalingv1alpha1.MemoryLimitPolicy
	MemoryHeadroomPercent   int32
	CPULimit                autoscalingv1alpha1.CPULimitPolicy
	CPULimitRatio           resource.Quantity
	MemoryRequestPercentile int32
	RuntimeCap              bool
	OverheadPercent         *int32
	MinOverhead             *resource.Quantity
	// Source is default, Atelier, Tailoring or Atelier+Tailoring.
	Source string
	// Warnings are invalid settings that were replaced by defaults.
	Warnings []string
}

// Default returns the default policy.
func Default() Config {
	return Config{
		MemoryLimit:             autoscalingv1alpha1.DefaultMemoryLimitPolicy,
		MemoryHeadroomPercent:   autoscalingv1alpha1.DefaultMemoryHeadroomPercent,
		CPULimit:                autoscalingv1alpha1.DefaultCPULimitPolicy,
		CPULimitRatio:           resource.MustParse(autoscalingv1alpha1.DefaultCPULimitRatio),
		MemoryRequestPercentile: autoscalingv1alpha1.DefaultMemoryRequestPercentile,
		RuntimeCap:              true,
		Source:                  "default",
	}
}

// Resolve merges the Atelier policy and the Tailoring override, field by
// field, over the defaults.
func Resolve(atelier, tailoring *autoscalingv1alpha1.RecommendationPolicy) Config {
	c := Default()
	var sources []string
	if c.merge(atelier) {
		sources = append(sources, "Atelier")
	}
	if c.merge(tailoring) {
		sources = append(sources, "Tailoring")
	}
	switch len(sources) {
	case 1:
		c.Source = sources[0]
	case 2:
		c.Source = "Atelier+Tailoring"
	}
	return c
}

// merge applies the set fields of p and reports whether any was set.
func (c *Config) merge(p *autoscalingv1alpha1.RecommendationPolicy) bool {
	if p == nil {
		return false
	}
	set := false
	if l := p.Limits; l != nil {
		switch l.Memory {
		case "":
		case autoscalingv1alpha1.MemoryLimitEqualsRequest, autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom:
			c.MemoryLimit, set = l.Memory, true
		default:
			c.warn("unknown memory limit policy %q, using %s", l.Memory, c.MemoryLimit)
		}
		if h := l.MemoryHeadroomPercent; h != nil {
			set = true
			if *h < 0 || *h > 1000 {
				c.warn("memoryHeadroomPercent %d is outside 0-1000, using %d", *h, c.MemoryHeadroomPercent)
			} else {
				c.MemoryHeadroomPercent = *h
			}
		}
		switch l.CPU {
		case "":
		case autoscalingv1alpha1.CPUNoLimit, autoscalingv1alpha1.CPULimitRatio:
			c.CPULimit, set = l.CPU, true
		default:
			c.warn("unknown cpu limit policy %q, using %s", l.CPU, c.CPULimit)
		}
		if r := l.CPULimitRatio; r != nil {
			set = true
			if r.Cmp(resource.MustParse("1")) < 0 {
				c.warn("cpuLimitRatio %s is below 1, using 1: a limit below the request is rejected", r.String())
				c.CPULimitRatio = resource.MustParse("1")
			} else {
				c.CPULimitRatio = r.DeepCopy()
			}
		}
	}
	if pct := p.MemoryRequestPercentile; pct != nil {
		set = true
		if *pct < 50 || *pct > 100 {
			c.warn("memoryRequestPercentile %d is outside 50-100, using %d", *pct, c.MemoryRequestPercentile)
		} else {
			c.MemoryRequestPercentile = *pct
		}
	}
	if rc := p.RuntimeMemoryCap; rc != nil {
		if rc.Enabled != nil {
			c.RuntimeCap, set = *rc.Enabled, true
		}
		if rc.OverheadPercent != nil {
			set = true
			if *rc.OverheadPercent < 0 || *rc.OverheadPercent > 1000 {
				c.warn("runtimeMemoryCap.overheadPercent %d is outside 0-1000, using the runtime defaults", *rc.OverheadPercent)
			} else {
				v := *rc.OverheadPercent
				c.OverheadPercent = &v
			}
		}
		if rc.MinOverhead != nil {
			set = true
			if rc.MinOverhead.Sign() < 0 {
				c.warn("runtimeMemoryCap.minOverhead %s is negative, using the runtime defaults", rc.MinOverhead.String())
			} else {
				v := rc.MinOverhead.DeepCopy()
				c.MinOverhead = &v
			}
		}
	}
	return set
}

func (c *Config) warn(format string, args ...interface{}) {
	c.Warnings = append(c.Warnings, "Recommendation policy: "+fmt.Sprintf(format, args...))
}

// Overhead returns the overhead added to a cap of runtime r.
func (c Config) Overhead(r runtimecap.Runtime) runtimecap.Overhead {
	o := runtimecap.DefaultOverhead(r)
	if c.OverheadPercent != nil {
		o.Percent = int64(*c.OverheadPercent)
	}
	if c.MinOverhead != nil {
		o.Min = c.MinOverhead.Value()
	}
	return o
}

// Applied returns the policy for the explanation. capsReadable is false
// when the pod template is not read (metrics-only workload source).
func (c Config) Applied(capsReadable bool) *autoscalingv1alpha1.AppliedPolicy {
	out := &autoscalingv1alpha1.AppliedPolicy{
		MemoryLimit:             c.MemoryLimit,
		CPULimit:                c.CPULimit,
		MemoryRequestPercentile: c.MemoryRequestPercentile,
		RuntimeMemoryCap:        RuntimeCapDisabled,
		Source:                  c.Source,
	}
	if c.MemoryLimit == autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom {
		h := c.MemoryHeadroomPercent
		out.MemoryHeadroomPercent = &h
	}
	if c.CPULimit == autoscalingv1alpha1.CPULimitRatio {
		out.CPULimitRatio = c.CPULimitRatio.String()
	}
	switch {
	case c.RuntimeCap && capsReadable:
		out.RuntimeMemoryCap = RuntimeCapEnabled
	case c.RuntimeCap:
		out.RuntimeMemoryCap = RuntimeCapUnavailable
	}
	return out
}
