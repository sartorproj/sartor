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

package service

import (
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// signalSummary is what the Tailoring list shows of the safety signals.
type signalSummary struct {
	// oomKills is the sum and maxThrottled the highest value of the
	// containers with a known one; nil when there is none.
	oomKills, maxThrottled *int32
	// oomKillsAtLeast is true when there can be more than oomKills.
	oomKillsAtLeast bool
	// noCPULimit is true when all containers are known to have no cpu limit.
	noCPULimit bool
	// unknown is true when the OOM kills or the throttling of a container are.
	unknown bool
}

func summarizeSignals(a *autoscalingv1alpha1.AnalysisResult) signalSummary {
	var out signalSummary
	known := make(map[string]autoscalingv1alpha1.ContainerSignals, len(a.Signals))
	for _, s := range a.Signals {
		known[s.Name] = s
		if s.OOMKills != nil {
			if out.oomKills == nil {
				out.oomKills = new(int32)
			}
			*out.oomKills += *s.OOMKills
			out.oomKillsAtLeast = out.oomKillsAtLeast || s.OOMKillsAtLeast
		}
		if p := s.CPUThrottledPercent; p != nil && (out.maxThrottled == nil || *p > *out.maxThrottled) {
			v := *p
			out.maxThrottled = &v
		}
	}
	// A container nothing is known about has no entry in Signals.
	out.noCPULimit = len(a.Containers) > 0
	for i := range a.Containers {
		s := known[a.Containers[i].Name]
		out.noCPULimit = out.noCPULimit && s.NoCPULimit
		out.unknown = out.unknown || s.OOMKills == nil || s.CPUThrottledPercent == nil
	}
	return out
}
