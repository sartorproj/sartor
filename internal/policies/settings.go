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

// Package policies decides how each workload is sized and whether pull requests
// are opened for it: from its Tailoring, its override, the policies that select
// it and the Atelier.
package policies

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender"
)

// Settings say how to size a workload. What is nil isn't set.
type Settings struct {
	Strategy *string `json:"strategy,omitempty"`
	// StrategyParameters are for Strategy, and never for that of somebody else.
	StrategyParameters      map[string]any                      `json:"strategyParameters,omitempty"`
	FitProfileMode          *autoscalingv1alpha1.FitProfileMode `json:"fitProfileMode,omitempty"`
	FitProfileMinConfidence *int32                              `json:"fitProfileMinConfidence,omitempty"`
	AnalysisWindow          *string                             `json:"analysisWindow,omitempty"`
	ExcludeContainers       []string                            `json:"excludeContainers,omitempty"`
	RecommendationPolicy    RecommendationPolicy                `json:"recommendationPolicy,omitzero"`
	Autoscaling             Autoscaling                         `json:"autoscaling,omitzero"`
	KeepHigherGitValues     *bool                               `json:"keepHigherGitValues,omitempty"`
	MinChangePercent        *int32                              `json:"minChangePercent,omitempty"`
	CooldownPeriod          *string                             `json:"cooldownPeriod,omitempty"`
	// ApplyWith is how a change gets to the workload. Only a policy can choose the agent.
	ApplyWith *ApplyWith `json:"applyWith,omitempty"`
	// ApplyAutomatically lets the agent apply what Sartor recommends before anybody has looked at
	// it. It belongs to ApplyWith, and never counts for that of somebody else. An override can only
	// turn it off.
	ApplyAutomatically *bool `json:"applyAutomatically,omitempty"`
}

// ApplyWith is how a change gets to the workload.
type ApplyWith string

// The values of ApplyWith.
const (
	ApplyWithPullRequest ApplyWith = "pullRequest"
	// ApplyWithAgent lets the agent of the cluster give the values to the pods, without Git.
	ApplyWithAgent ApplyWith = "agent"
)

// Autoscaling is about workloads that an HPA or KEDA scales on cpu or memory.
type Autoscaling struct {
	UtilizationTargets *autoscalingv1alpha1.UtilizationTargetMode `json:"utilizationTargets,omitempty"`
	CPURequestFloor    *autoscalingv1alpha1.CPURequestFloor       `json:"cpuRequestFloor,omitempty"`
	Forecast           *autoscalingv1alpha1.ForecastMode          `json:"forecast,omitempty"`
}

func autoscalingOf(p *autoscalingv1alpha1.AutoscalingPolicy) (out Autoscaling) {
	if p != nil {
		out.UtilizationTargets, out.CPURequestFloor = set(p.UtilizationTargets), set(p.CPURequestFloor)
		out.Forecast = set(p.Forecast)
	}
	return out
}

// RecommendationPolicy is that of the API of Kubernetes, but tells what isn't set.
type RecommendationPolicy struct {
	Limits                  Limits           `json:"limits,omitzero"`
	MemoryRequestPercentile *int32           `json:"memoryRequestPercentile,omitempty"`
	RuntimeMemoryCap        RuntimeMemoryCap `json:"runtimeMemoryCap,omitzero"`
}

// Limits say how to get the limits from the requests.
type Limits struct {
	Memory                *autoscalingv1alpha1.MemoryLimitPolicy `json:"memory,omitempty"`
	MemoryHeadroomPercent *int32                                 `json:"memoryHeadroomPercent,omitempty"`
	CPU                   *autoscalingv1alpha1.CPULimitPolicy    `json:"cpu,omitempty"`
	CPULimitRatio         *string                                `json:"cpuLimitRatio,omitempty"`
}

// RuntimeMemoryCap is about the memory settings of language runtimes.
type RuntimeMemoryCap struct {
	Enabled         *bool              `json:"enabled,omitempty"`
	OverheadPercent *int32             `json:"overheadPercent,omitempty"`
	MinOverhead     *resource.Quantity `json:"minOverhead,omitempty"`
}

// Guardrails limit what is recommended and written. What is nil isn't limited.
type Guardrails struct {
	MinCPU           *resource.Quantity `json:"minCPU,omitempty"`
	MinMemory        *resource.Quantity `json:"minMemory,omitempty"`
	MaxCPU           *resource.Quantity `json:"maxCPU,omitempty"`
	MaxMemory        *resource.Quantity `json:"maxMemory,omitempty"`
	MaxChangePercent *int32             `json:"maxChangePercent,omitempty"`
	Approval         *ApprovalRule      `json:"approval,omitempty"`
	// PullRequestOnly keeps the agent from applying anything, whatever another policy says.
	PullRequestOnly *bool `json:"pullRequestOnly,omitempty"`
	// These are for the forecast of the cpu load. Without them its defaults apply.
	MaxForecastErrorPercent         *int32 `json:"maxForecastErrorPercent,omitempty"`
	MaxForecastExtraPodHoursPercent *int32 `json:"maxForecastExtraPodHoursPercent,omitempty"`
	MaxForecastAgeHours             *int32 `json:"maxForecastAgeHours,omitempty"`
}

// ApprovalRule says whether somebody has to approve what is written to Git. What the agent
// applies always needs that.
type ApprovalRule struct {
	Required bool `json:"required"`
	// AllowSelf lets people approve what they asked for.
	AllowSelf bool `json:"allowSelf,omitempty"`
	// ExpiresAfter is how long an approval can be used, or "" for DefaultApprovalTime.
	ExpiresAfter string `json:"expiresAfter,omitempty"`
}

// DefaultApprovalTime is how long an approval can be used.
const DefaultApprovalTime = "24h"

// maxAgentApproval is how long an approval can be used at most when the agent applies the change.
// Nobody looks at it again before the pods get it, as somebody who merges does.
const maxAgentApproval = day

func (a *ApprovalRule) check() error {
	switch {
	case a == nil:
		return nil
	case !a.Required && (a.AllowSelf || a.ExpiresAfter != ""):
		return invalidf("approval: allowSelf and expiresAfter are only for required")
	}
	return checkDuration("approval.expiresAfter", set(a.ExpiresAfter), time.Hour, 7*day)
}

// recommendationPolicyOf returns p with what is set in it.
func recommendationPolicyOf(p *autoscalingv1alpha1.RecommendationPolicy) (out RecommendationPolicy) {
	if p == nil {
		return out
	}
	out.MemoryRequestPercentile = p.MemoryRequestPercentile
	if l := p.Limits; l != nil {
		out.Limits.MemoryHeadroomPercent = l.MemoryHeadroomPercent
		out.Limits.Memory, out.Limits.CPU = set(l.Memory), set(l.CPU)
		if r := l.CPULimitRatio; r != nil {
			out.Limits.CPULimitRatio = new(strconv.FormatFloat(r.AsApproximateFloat64(), 'f', -1, 64))
		}
	}
	if c := p.RuntimeMemoryCap; c != nil {
		out.RuntimeMemoryCap = RuntimeMemoryCap(*c)
	}
	return out
}

// set returns nil for the zero value, which in Kubernetes means that nothing is set.
func set[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

const day = 24 * time.Hour

var daysRE = regexp.MustCompile(`^(\d{1,5})d`)

// ParseDuration reads a duration such as 36h or 7d.
func ParseDuration(s string) (time.Duration, error) {
	var days time.Duration
	rest := s
	if m := daysRE.FindStringSubmatch(s); m != nil {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return 0, err
		}
		days, rest = time.Duration(n)*day, s[len(m[0]):]
		if rest == "" {
			return days, nil
		}
	}
	d, err := time.ParseDuration(rest)
	if err != nil || days > 0 && d < 0 {
		return 0, fmt.Errorf("%q is not a duration such as 36h or 7d", s)
	}
	return days + d, nil
}

// InvalidError is a policy or an override that can't be used.
type InvalidError struct{ message string }

func (e *InvalidError) Error() string { return e.message }

func invalidf(format string, args ...any) error {
	return &InvalidError{message: fmt.Sprintf(format, args...)}
}

const (
	minWindow   = time.Hour
	maxWindow   = 90 * day
	maxCooldown = 365 * day
	maxNames    = 100
)

func checkRange[T int32 | time.Duration](name string, v *T, low, high T) error {
	if v != nil && (*v < low || *v > high) {
		return invalidf("%s must be from %v to %v", name, low, high)
	}
	return nil
}

func checkDuration(name string, text *string, low, high time.Duration) error {
	if text == nil {
		return nil
	}
	d, err := ParseDuration(*text)
	if err != nil {
		return invalidf("%s: %s", name, err)
	}
	if d < low || d > high {
		return invalidf("%s must be from %s to %dd", name, low, high/day)
	}
	return nil
}

func oneOf[T ~string](name string, v *T, values ...T) error {
	if v != nil && !slices.Contains(values, *v) {
		return invalidf("%s: %q is not one of its values", name, string(*v))
	}
	return nil
}

func first(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Settings) check() error {
	r := s.RecommendationPolicy
	return first(
		s.checkStrategy(),
		oneOf("fitProfileMode", s.FitProfileMode, autoscalingv1alpha1.FitProfileModeRecommend, autoscalingv1alpha1.FitProfileModeAuto),
		checkRange("fitProfileMinConfidence", s.FitProfileMinConfidence, 0, 100),
		checkDuration("analysisWindow", s.AnalysisWindow, minWindow, maxWindow),
		checkDuration("cooldownPeriod", s.CooldownPeriod, 0, maxCooldown),
		checkRange("minChangePercent", s.MinChangePercent, 1, 100),
		oneOf("applyWith", s.ApplyWith, ApplyWithPullRequest, ApplyWithAgent),
		oneOf("autoscaling.utilizationTargets", s.Autoscaling.UtilizationTargets,
			autoscalingv1alpha1.UtilizationTargetsKeep, autoscalingv1alpha1.UtilizationTargetsConvert),
		oneOf("autoscaling.cpuRequestFloor", s.Autoscaling.CPURequestFloor,
			autoscalingv1alpha1.CPURequestFloorScalingPoint, autoscalingv1alpha1.CPURequestFloorUsage),
		oneOf("autoscaling.forecast", s.Autoscaling.Forecast,
			autoscalingv1alpha1.ForecastOff, autoscalingv1alpha1.ForecastShow, autoscalingv1alpha1.ForecastWrite),
		checkNames("excludeContainers", s.ExcludeContainers, 64, 63),
		oneOf("recommendationPolicy.limits.memory", r.Limits.Memory,
			autoscalingv1alpha1.MemoryLimitEqualsRequest, autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom),
		oneOf("recommendationPolicy.limits.cpu", r.Limits.CPU, autoscalingv1alpha1.CPUNoLimit, autoscalingv1alpha1.CPULimitRatio),
		checkRange("recommendationPolicy.limits.memoryHeadroomPercent", r.Limits.MemoryHeadroomPercent, 0, 1000),
		checkRatio(r.Limits.CPULimitRatio),
		checkRange("recommendationPolicy.memoryRequestPercentile", r.MemoryRequestPercentile, 50, 100),
		checkRange("recommendationPolicy.runtimeMemoryCap.overheadPercent", r.RuntimeMemoryCap.OverheadPercent, 0, 1000),
		checkQuantity("recommendationPolicy.runtimeMemoryCap.minOverhead", r.RuntimeMemoryCap.MinOverhead, true),
	)
}

var registry = recommender.NewCalculator().GetRegistry()

func (s *Settings) checkStrategy() error {
	if s.Strategy == nil {
		if s.StrategyParameters != nil {
			return invalidf("strategyParameters needs a strategy")
		}
		return nil
	}
	known, ok := registry.Get(*s.Strategy)
	if !ok {
		return invalidf("strategy: there is no strategy %q", *s.Strategy)
	}
	if err := known.ValidateFitProfileParameters(s.StrategyParameters); err != nil {
		return invalidf("strategyParameters: %s", err)
	}
	return nil
}

func checkRatio(text *string) error {
	if text == nil {
		return nil
	}
	if q, err := resource.ParseQuantity(*text); err != nil || q.Cmp(resource.MustParse("1")) < 0 || q.Cmp(resource.MustParse("100")) > 0 {
		return invalidf("recommendationPolicy.limits.cpuLimitRatio must be a number from 1 to 100, such as 1.5")
	}
	return nil
}

func checkQuantity(name string, q *resource.Quantity, zero bool) error {
	if q != nil && (q.Sign() < 0 || q.Sign() == 0 && !zero) {
		return invalidf("%s must be more than 0", name)
	}
	return nil
}

func checkNames(what string, names []string, most, longest int) error {
	if names != nil && len(names) == 0 {
		return invalidf("%s is empty. Leave it out instead", what)
	}
	if len(names) > most {
		return invalidf("%s has more than %d names", what, most)
	}
	for _, name := range names {
		if name == "" || len(name) > longest {
			return invalidf("%s: names have from 1 to %d characters", what, longest)
		}
	}
	return nil
}

func (g *Guardrails) check() error {
	err := first(
		checkQuantity("minCPU", g.MinCPU, false), checkQuantity("maxCPU", g.MaxCPU, false),
		checkQuantity("minMemory", g.MinMemory, false), checkQuantity("maxMemory", g.MaxMemory, false),
		checkRange("maxChangePercent", g.MaxChangePercent, 1, 99),
		checkRange(railForecastError, g.MaxForecastErrorPercent, 1, 50),
		checkRange(railForecastExtra, g.MaxForecastExtraPodHoursPercent, 1, 100),
		checkRange(railForecastAge, g.MaxForecastAgeHours, 1, 24),
		g.Approval.check(),
	)
	if err != nil {
		return err
	}
	if g.MinCPU != nil && g.MaxCPU != nil && g.MinCPU.Cmp(*g.MaxCPU) > 0 {
		return invalidf("minCPU is more than maxCPU")
	}
	if g.MinMemory != nil && g.MaxMemory != nil && g.MinMemory.Cmp(*g.MaxMemory) > 0 {
		return invalidf("minMemory is more than maxMemory")
	}
	return nil
}

// decode reads JSON into out. It refuses what out doesn't have, because a
// guardrail with a typing error would be none, and null, which could mean several
// things.
func decode(data []byte, out any) error {
	var plain any
	if err := json.Unmarshal(data, &plain); err != nil {
		return err
	}
	if _, ok := plain.(map[string]any); !ok {
		return invalidf("an object is needed")
	}
	if err := checkPlain("", plain); err != nil {
		return err
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	return decoder.Decode(out)
}

func checkPlain(path string, v any) error {
	switch v := v.(type) {
	case nil:
		return invalidf("%s is null. Leave it out instead", path)
	case string:
		if strings.ContainsRune(v, 0) {
			return invalidf("%s has characters that can't be saved", path)
		}
	case []any:
		for i, item := range v {
			if err := checkPlain(fmt.Sprintf("%s[%d]", path, i), item); err != nil {
				return err
			}
		}
	case map[string]any:
		for name, item := range v {
			if strings.ContainsRune(name, 0) {
				return invalidf("%s has a name with characters that can't be saved", path)
			}
			if err := checkPlain(strings.TrimPrefix(path+"."+name, "."), item); err != nil {
				return err
			}
		}
	}
	return nil
}
