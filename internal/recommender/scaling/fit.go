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

package scaling

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// FitRuleNoChange is the rule of an AutoscalingFit when no rule suggests a change.
const FitRuleNoChange = "noChange"

// fitFacts are what the fit rules decide on.
type fitFacts struct {
	daemonSet   bool
	horizontals int
	vpas        int
	current     map[string]autoscalingv1alpha1.ControllerRef
	evidence    map[string]autoscalingv1alpha1.FitEvidence
	spikeRatio  float64
}

// fitCondition is one condition of a rule, with the reason no change is
// suggested when it does not hold.
type fitCondition struct {
	holds     func(*fitFacts) bool
	otherwise func(*fitFacts) string
}

// fitRule suggests controllers when all its conditions hold. Rules are
// tried in order; the first whose conditions all hold applies.
type fitRule struct {
	name       string
	conditions []fitCondition
	// suggest returns the suggested controller and reason per resource;
	// a resource it leaves out keeps its current controller.
	suggest func(*fitFacts) map[string]fitSuggestion
}

type fitSuggestion struct {
	controller autoscalingv1alpha1.ControllerRef
	reason     string
}

func horizontalKind(k autoscalingv1alpha1.ControllerKind) bool {
	return k == autoscalingv1alpha1.ControllerKindHPA || k == autoscalingv1alpha1.ControllerKindKEDA
}

// fitRules are the autoscaling fit rules, most specific first.
var fitRules = []fitRule{
	{
		name: "hpaCPUWithSteadyMemory",
		conditions: []fitCondition{
			{
				holds:     func(f *fitFacts) bool { return !f.daemonSet },
				otherwise: func(*fitFacts) string { return "a DaemonSet cannot be scaled horizontally" },
			},
			{
				holds:     func(f *fitFacts) bool { return horizontalKind(f.current[ResourceCPU].Kind) },
				otherwise: func(*fitFacts) string { return "no HPA or KEDA ScaledObject scales the workload on cpu" },
			},
			{
				holds: func(f *fitFacts) bool { return f.horizontals == 1 },
				otherwise: func(f *fitFacts) string {
					return fmt.Sprintf("%d horizontal autoscalers target the workload and compete for its replica count", f.horizontals)
				},
			},
			{
				holds: func(f *fitFacts) bool {
					return f.current[ResourceMemory].Kind == autoscalingv1alpha1.ControllerKindNone
				},
				otherwise: func(f *fitFacts) string {
					return "memory is already controlled by " + describe(f.current[ResourceMemory])
				},
			},
			{
				holds:     func(f *fitFacts) bool { return f.vpas == 0 },
				otherwise: func(*fitFacts) string { return "a VPA already targets the workload, and a workload must not have two" },
			},
			{
				holds: func(f *fitFacts) bool { return f.evidence[ResourceMemory].Steady != nil },
				otherwise: func(*fitFacts) string {
					return "memory variability is unknown because no usage baseline was measured"
				},
			},
			{
				holds: func(f *fitFacts) bool { return *f.evidence[ResourceMemory].Steady },
				otherwise: func(f *fitFacts) string {
					return "memory usage is spiky" + ratioClause(f.evidence[ResourceMemory])
				},
			},
		},
		suggest: func(f *fitFacts) map[string]fitSuggestion {
			cpu := f.current[ResourceCPU]
			return map[string]fitSuggestion{
				ResourceCPU: {cpu, fmt.Sprintf("Keep %s scaling on %s; a VPA must not also control cpu, because it would change the requests the HPA utilization is relative to.",
					describe(cpu), cpu.Metric)},
				ResourceMemory: {
					autoscalingv1alpha1.ControllerRef{Kind: autoscalingv1alpha1.ControllerKindVPA, ControlledResources: []string{ResourceMemory}},
					fmt.Sprintf("Memory has no autoscaler and is steady%s: a VPA with controlledResources [memory] can size the memory requests alongside %s, which keeps scaling on cpu.",
						ratioClause(f.evidence[ResourceMemory]), describe(cpu)),
				},
			}
		},
	},
}

// Fit returns advice on which autoscaler suits the cpu and memory of the
// workload, from the autoscalers in in and the usage pattern in s. It is
// advice only. It returns nil when no container was analysed.
func Fit(in Input, s *autoscalingv1alpha1.ScalingSummary) *autoscalingv1alpha1.AutoscalingFit {
	containers := make([]string, 0, len(in.Metrics))
	for _, m := range in.Metrics {
		containers = append(containers, m.ContainerName)
	}
	if len(containers) == 0 {
		return nil
	}
	sort.Strings(containers)
	if in.SpikeRatio <= 0 || math.IsNaN(in.SpikeRatio) || math.IsInf(in.SpikeRatio, 0) {
		in.SpikeRatio = DefaultSpikeRatio
	}
	f := &fitFacts{
		daemonSet:  in.WorkloadKind == kindDaemonSet,
		vpas:       len(in.VPAs),
		current:    map[string]autoscalingv1alpha1.ControllerRef{},
		evidence:   map[string]autoscalingv1alpha1.FitEvidence{},
		spikeRatio: in.SpikeRatio,
	}
	hpas := in.HPAs
	if f.daemonSet {
		hpas = nil
	}
	f.horizontals = len(hpas)
	for _, res := range []string{ResourceCPU, ResourceMemory} {
		f.current[res] = currentController(hpas, in.VPAs, containers, res)
		f.evidence[res] = fitEvidence(s, res, in.SpikeRatio)
	}
	return applyFitRules(f, fitRules)
}

func applyFitRules(f *fitFacts, rules []fitRule) *autoscalingv1alpha1.AutoscalingFit {
	out := &autoscalingv1alpha1.AutoscalingFit{Rule: FitRuleNoChange}
	why := "no rule applies"
	var suggestions map[string]fitSuggestion
	for i, r := range rules {
		failed := ""
		for _, c := range r.conditions {
			if !c.holds(f) {
				failed = c.otherwise(f)
				break
			}
		}
		if failed == "" {
			out.Rule, suggestions = r.name, r.suggest(f)
			break
		}
		if i == 0 {
			why = failed
		}
	}
	for _, res := range []string{ResourceCPU, ResourceMemory} {
		rf := autoscalingv1alpha1.ResourceFit{
			CurrentController:   f.current[res],
			SuggestedController: f.current[res],
			Reason:              "No change suggested: " + why + ".",
			Evidence:            f.evidence[res],
		}
		if s, ok := suggestions[res]; ok {
			rf.SuggestedController, rf.Reason = s.controller, s.reason
		}
		// A VPA on cpu would fight a horizontal autoscaler that scales on cpu.
		if res == ResourceCPU && rf.SuggestedController.Kind == autoscalingv1alpha1.ControllerKindVPA && horizontalKind(rf.CurrentController.Kind) {
			rf.SuggestedController = rf.CurrentController
			rf.Reason = "No change suggested: a VPA must not control cpu while " + describe(rf.CurrentController) + " scales on it."
		}
		rf.Change = !sameController(rf.CurrentController, rf.SuggestedController)
		if res == ResourceCPU {
			out.CPU = rf
		} else {
			out.Memory = rf
		}
	}
	if !out.CPU.Change && !out.Memory.Change {
		out.Rule = FitRuleNoChange
	}
	return out
}

// currentController returns the autoscaler that acts on res: a horizontal
// autoscaler that scales on it, else a VPA that controls it for at least one
// container (in any update mode), else none.
func currentController(hpas []HPA, vpas []VPA, containers []string, res string) autoscalingv1alpha1.ControllerRef {
	for _, h := range hpas {
		if ref, ok := horizontalController(h, res); ok {
			return ref
		}
	}
	for i := range vpas {
		v := &vpas[i]
		var controlled []string
		resources := map[string]bool{}
		for _, c := range containers {
			for _, r := range []string{ResourceCPU, ResourceMemory} {
				if policyFor(v, c, r) != nil {
					resources[r] = true
					if r == res {
						controlled = append(controlled, c)
					}
				}
			}
		}
		if len(controlled) == 0 {
			continue
		}
		ref := autoscalingv1alpha1.ControllerRef{Kind: autoscalingv1alpha1.ControllerKindVPA, Name: v.Name, UpdateMode: v.UpdateMode}
		for _, r := range []string{ResourceCPU, ResourceMemory} {
			if resources[r] {
				ref.ControlledResources = append(ref.ControlledResources, r)
			}
		}
		if len(controlled) < len(containers) {
			ref.Containers = controlled
		}
		return ref
	}
	return autoscalingv1alpha1.ControllerRef{Kind: autoscalingv1alpha1.ControllerKindNone}
}

// horizontalController describes h as the controller of res when h scales
// on res: a Utilization target (the lowest when several apply), else
// another target type such as AverageValue.
func horizontalController(h HPA, res string) (autoscalingv1alpha1.ControllerRef, bool) {
	ref := autoscalingv1alpha1.ControllerRef{Kind: autoscalingv1alpha1.ControllerKindHPA, Name: h.Name}
	if h.Kind == autoscalingv1alpha1.AutoscalerKindScaledObject || h.ManagedBy != "" {
		ref.Kind = autoscalingv1alpha1.ControllerKindKEDA
		if h.ManagedBy != "" {
			ref.Name = h.ManagedBy
		}
	}
	for _, t := range h.Targets {
		if t.Resource != res || t.AverageUtilization <= 0 {
			continue
		}
		if ref.TargetUtilization == nil || t.AverageUtilization < *ref.TargetUtilization {
			pct := t.AverageUtilization
			ref.TargetUtilization = &pct
		}
	}
	if ref.TargetUtilization != nil {
		ref.Metric = res + " Utilization"
		return ref, true
	}
	for _, m := range h.OtherMetrics {
		if fields := strings.Fields(m); len(fields) > 0 && fields[0] == res {
			ref.Metric = m
			return ref, true
		}
	}
	return autoscalingv1alpha1.ControllerRef{}, false
}

// fitEvidence summarizes the peak to baseline ratios of res over the
// containers of s. Usage is steady when every container has a known ratio
// below the spike ratio.
func fitEvidence(s *autoscalingv1alpha1.ScalingSummary, res string, spikeRatio float64) autoscalingv1alpha1.FitEvidence {
	ev := autoscalingv1alpha1.FitEvidence{SpikeThreshold: fmt.Sprintf("%.2f", spikeRatio)}
	if s == nil {
		return ev
	}
	known, highest := true, math.Inf(-1)
	seen := false
	for _, c := range s.Containers {
		rs := c.CPU
		if res == ResourceMemory {
			rs = c.Memory
		}
		if rs == nil {
			continue
		}
		seen = true
		if rs.Spiky && rs.PeakToBaseline == "" {
			// The baseline is zero while the peak is not: spiky without a ratio.
			f := false
			ev.Steady, ev.Container, ev.PeakToBaseline = &f, c.Name, ""
			return ev
		}
		ratio, err := strconv.ParseFloat(rs.PeakToBaseline, 64)
		if err != nil {
			known = false
			continue
		}
		if ratio > highest {
			highest, ev.PeakToBaseline, ev.Container = ratio, rs.PeakToBaseline, c.Name
		}
	}
	switch {
	case ev.PeakToBaseline != "" && highest >= spikeRatio:
		f := false
		ev.Steady = &f
	case seen && known:
		t := true
		ev.Steady = &t
	}
	return ev
}

func describe(c autoscalingv1alpha1.ControllerRef) string {
	switch c.Kind {
	case autoscalingv1alpha1.ControllerKindHPA:
		return "HPA " + c.Name
	case autoscalingv1alpha1.ControllerKindKEDA:
		return "KEDA ScaledObject " + c.Name
	case autoscalingv1alpha1.ControllerKindVPA:
		return fmt.Sprintf("VPA %s (updateMode %s)", c.Name, c.UpdateMode)
	}
	return "no autoscaler"
}

func ratioClause(ev autoscalingv1alpha1.FitEvidence) string {
	if ev.PeakToBaseline == "" {
		return ""
	}
	return fmt.Sprintf(" (P99/P50 %s, spiky from %s)", ev.PeakToBaseline, ev.SpikeThreshold)
}

func sameController(a, b autoscalingv1alpha1.ControllerRef) bool {
	return a.Kind == b.Kind && a.Name == b.Name && a.Metric == b.Metric &&
		strings.Join(a.ControlledResources, ",") == strings.Join(b.ControlledResources, ",")
}
