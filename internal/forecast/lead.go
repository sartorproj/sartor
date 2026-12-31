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

package forecast

import (
	"math"
	"slices"
	"time"
)

// Start is how long a new pod took to be ready.
type Start struct {
	Took time.Duration
	// Waited is true when there was no node for the pod at first.
	Waited bool
}

const (
	// StartsKept is how long the start of a pod counts.
	StartsKept = 30 * day
	// minWaited and minStarts are how many starts are enough to measure.
	minWaited = 3
	minStarts = 5
	// defaultStart is assumed until then.
	defaultStart = 10 * time.Minute
	// reserve is for the autoscaler and KEDA to notice.
	reserve = time.Minute
	minLead = Step
	maxLead = time.Hour
)

// LeadOf returns how far ahead pods have to be started. It isn't ok when that is
// longer than a forecast can be used for.
func LeadOf(starts []Start) (lead Lead, ok bool) {
	lead = Lead{Source: LeadDefault, Pods: int32(len(starts))}
	all, waited := make([]time.Duration, 0, len(starts)), []time.Duration(nil)
	for _, s := range starts {
		all = append(all, s.Took)
		if s.Waited {
			waited = append(waited, s.Took)
		}
	}
	lead.WaitedForNode = int32(len(waited))
	took := defaultStart
	switch {
	case len(waited) >= minWaited:
		took, lead.Source = slow(waited), LeadMeasured
	case len(all) >= minStarts:
		took, lead.Source = slow(all), LeadMeasured
	}
	total := (took + reserve + Step - 1) / Step * Step
	total = max(total, minLead)
	lead.Minutes = int32(total / time.Minute)
	return lead, total <= maxLead
}

// slow returns the 95th percentile, the next longer start of those there are.
func slow(starts []time.Duration) time.Duration {
	slices.Sort(starts)
	return starts[int(math.Ceil(0.95*float64(len(starts))))-1]
}

func (l Lead) steps() int { return max(1, int(time.Duration(l.Minutes)*time.Minute/Step)) }
