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
	"cmp"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/savings"
)

const (
	// maxRecommendationAge is how many days a recommendation is carried
	// forward when no newer one was recorded.
	maxRecommendationAge = 2

	fleetEventMerged   = "merged"
	fleetBasisVerified = "verified"
	fleetRecommended   = "recommended"
)

// FleetChanges is what the merged pull and merge requests of Sartor changed,
// from the change records of the Tailorings.
type FleetChanges struct {
	// EventsFrom is since when changes are recorded (RFC 3339), which can be
	// before the window; absent when there are no records.
	EventsFrom string `json:"eventsFrom,omitempty"`
	// Events are the merges since the start of the window, oldest first.
	Events []FleetEvent `json:"events"`
	// Savings is absent when there are no records.
	Savings *FleetSavings `json:"savings,omitempty"`
}

// FleetEvent is a merged pull or merge request of one Tailoring.
type FleetEvent struct {
	// Time is the merge time (RFC 3339). The requests change later, when the
	// merge is rolled out.
	Time string `json:"time"`
	// Type is merged.
	Type string `json:"type"`
	// ApplyWith is as in VerifiedChange. Without a pull request, Number is 0.
	ApplyWith policies.ApplyWith `json:"applyWith"`
	ChangeID  string             `json:"changeId,omitempty"`
	Provider  string             `json:"provider,omitempty"`
	Number    int                `json:"number"`
	URL       string             `json:"url,omitempty"`
	Cluster   string             `json:"cluster"`
	// Namespace and Tailoring name the Tailoring. Without one, Namespace is that of
	// the workload, and Workload is set.
	Namespace string           `json:"namespace"`
	Tailoring string           `json:"tailoring,omitempty"`
	Workload  *ChangedWorkload `json:"workload,omitempty"`
	// CPUCores and MemoryGiB are the change of the requests, times the
	// replicas: negative when they shrink. Absent when unknown.
	CPUCores  *float64 `json:"cpuCores,omitempty"`
	MemoryGiB *float64 `json:"memoryGiB,omitempty"`
	// Verification is the phase of the verification after the merge.
	Verification autoscalingv1alpha1.VerificationPhase `json:"verification"`
	// RolledOutAt is when the new requests were first seen live (RFC 3339);
	// absent before.
	RolledOutAt string `json:"rolledOutAt,omitempty"`
}

// FleetSavings is the running total of the request decreases of the verified
// events, one value per timestamp: null before EventsFrom, negative when the
// requests grew.
type FleetSavings struct {
	CPUCores  []*float64 `json:"cpuCores"`
	MemoryGiB []*float64 `json:"memoryGiB"`
	// CostPerMonth is what CPUCores and MemoryGiB cost in a month at the
	// prices of Pricing: today's, for every timestamp. Absent without a price.
	CostPerMonth []*float64 `json:"costPerMonth,omitempty"`
	// Basis is verified: verified changes count from their merge.
	Basis string `json:"basis"`
	// Pricing is the default pricing of the Atelier; absent when it sets none.
	// Without CostPerMonth, its note says why there is no price.
	Pricing *SavingsPricing `json:"pricing,omitempty"`
}

// addCost prices the savings.
func (s *FleetSavings) addCost(p SavingsPricing) {
	if !p.Priced() {
		if p.Note != "" {
			s.Pricing = &p
		}
		return
	}
	s.Pricing = &p
	price := func(v *float64) float64 {
		if v == nil {
			return 0
		}
		return *v
	}
	cpu, memory := price(p.CPUPricePerCoreHour), price(p.MemPricePerGiBHour)
	s.CostPerMonth = make([]*float64, len(s.CPUCores))
	for i, cores := range s.CPUCores {
		if gib := s.MemoryGiB[i]; cores != nil && gib != nil {
			v := (*cores*cpu + *gib*memory) * pricing.HoursPerMonth
			s.CostPerMonth[i] = &v
		}
	}
}

// fleetChanges returns the changes of workloads that match q merged since start, and the savings at
// each of timestamps.
func fleetChanges(items []autoscalingv1alpha1.Tailoring, q FleetQuery, start time.Time, timestamps []int64) FleetChanges {
	type merge struct {
		at    time.Time
		event FleetEvent
		saved changeSaving
	}
	var merges []merge
	var from, completeFrom time.Time
	for i := range items {
		t := &items[i]
		var oldest time.Time
		saved := verifiedSavings(t)
		for i := range t.Status.Changes {
			c := &t.Status.Changes[i]
			target := changeTarget(t, c)
			if !q.matches(target) {
				continue
			}
			// One without values was opened before changes were recorded.
			if at := c.CreatedAt.Time; len(c.Written) > 0 && (oldest.IsZero() || at.Before(oldest)) {
				oldest = at
			}
			if c.State != provider.StateMerged || c.OnlyTrigger() || c.MergedAt == nil || c.MergedAt.Time.Before(start) {
				continue
			}
			e := FleetEvent{
				Time: c.MergedAt.UTC().Format(time.RFC3339), Type: fleetEventMerged, ApplyWith: applyWithOf(c), ChangeID: c.ID,
				Provider: c.Provider, Number: c.PRNumber, URL: c.PRUrl,
				Cluster: q.cluster(target), Namespace: t.Namespace, Tailoring: nameOf(t), Workload: changedWorkload(t, target),
				Verification: verificationPhase(c), RolledOutAt: timeText(c.RolledOutAt),
			}
			if e.Workload != nil {
				e.Workload.Cluster = e.Cluster
			}
			e.CPUCores, e.MemoryGiB = changeSize(c)
			merges = append(merges, merge{c.MergedAt.Time, e, saved[i]})
		}
		if !oldest.IsZero() && (from.IsZero() || oldest.Before(from)) {
			from = oldest
		}
		// A full list may have dropped older changes.
		if len(t.Status.Changes) >= autoscalingv1alpha1.MaxChangeRecords && oldest.After(completeFrom) {
			completeFrom = oldest
		}
	}
	slices.SortFunc(merges, func(a, b merge) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.event.Namespace, b.event.Namespace),
			cmp.Compare(a.event.Tailoring, b.event.Tailoring), cmp.Compare(a.event.Number, b.event.Number))
	})

	out := FleetChanges{Events: make([]FleetEvent, 0, len(merges))}
	for _, m := range merges {
		out.Events = append(out.Events, m.event)
	}
	if from.IsZero() {
		return out
	}
	if completeFrom.After(from) {
		from = completeFrom
	}
	out.EventsFrom = from.UTC().Format(time.RFC3339)
	if len(timestamps) == 0 {
		return out
	}

	out.Savings = &FleetSavings{
		CPUCores: make([]*float64, len(timestamps)), MemoryGiB: make([]*float64, len(timestamps)), Basis: fleetBasisVerified,
	}
	var cores, gib float64
	next := 0
	for i, ts := range timestamps {
		for ; next < len(merges) && merges[next].at.Unix() <= ts; next++ {
			if saved := merges[next].saved; saved.cores != nil {
				cores += *saved.cores
				gib += *saved.gib
			}
		}
		if ts >= from.Unix() {
			c, g := cores, gib
			out.Savings.CPUCores[i], out.Savings.MemoryGiB[i] = &c, &g
		}
	}
	return out
}

// changeSize returns by how much c changed the total requests in cores and
// GiB, or nil when its values or the replicas are unknown.
func changeSize(c *autoscalingv1alpha1.ChangeRecord) (cores, gib *float64) {
	pods := savings.Pods(c.Replicas, c.PodSecondsPerDay)
	if pods == nil || len(c.Written) == 0 {
		return nil, nil
	}
	var milli, bytes int64
	for _, w := range c.Written {
		before := recordOf(c.Before, w.Name)
		milli += requestChange(before, w.ResourceRequirements, cpuRequest, true)
		bytes += requestChange(before, w.ResourceRequirements, memoryRequest, false)
	}
	cpu, memory := float64(milli)**pods/1000, float64(bytes)**pods/bytesPerGiB
	return &cpu, &memory
}

// requestChange returns by how much writing written changed a request of one
// pod. A value that was not written did not change.
func requestChange(
	before, written autoscalingv1alpha1.ResourceRequirements,
	request func(autoscalingv1alpha1.ResourceRequirements) *resource.Quantity, milli bool,
) int64 {
	after, ok := savings.RequestValue(request(written), milli)
	if !ok {
		return 0
	}
	return after - effectiveRequest(before, request, milli)
}

// effectiveRequest returns a request of a container. Kubernetes requests the
// limit when there is only a limit. Without either, nothing is requested.
func effectiveRequest(
	r autoscalingv1alpha1.ResourceRequirements,
	request func(autoscalingv1alpha1.ResourceRequirements) *resource.Quantity, milli bool,
) int64 {
	v, ok := savings.RequestValue(request(r), milli)
	if !ok {
		v, _ = savings.RequestValue(request(autoscalingv1alpha1.ResourceRequirements{Requests: r.Limits}), milli)
	}
	return v
}

// dayRecommendation is what the Tailorings recommended on one day.
type dayRecommendation struct {
	// recorded are the workloads with a recommendation for the day. cores and
	// bytes are what it asks for, times the replicas of that day.
	recorded     []metrics.WorkloadRef
	cores, bytes float64
	// others are the workloads without one.
	others []metrics.WorkloadRef
	// part holds what the counterpart workloads requested.
	part *fleetPart
}

// recommendationOn returns the recommendations for the UTC day that starts at
// day. A workload without one on the day counts with that of up to
// maxRecommendationAge days before.
func recommendationOn(day time.Time, workloads []managedWorkload) dayRecommendation {
	var r dayRecommendation
	for _, w := range workloads {
		var latest *autoscalingv1alpha1.RecommendationPoint
		for i := range w.history {
			p := &w.history[i]
			age := day.Sub(p.Time.UTC().Truncate(fleetDay))
			// Without one of the values it is not known what is recommended.
			if age < 0 || age > maxRecommendationAge*fleetDay ||
				savings.Pods(p.Replicas, p.PodSecondsPerDay) == nil || p.CPURequestMilli == nil || p.MemoryRequestMiB == nil {
				continue
			}
			if latest == nil || p.Time.After(latest.Time.Time) {
				latest = p
			}
		}
		if latest == nil {
			r.others = append(r.others, w.WorkloadRef)
			continue
		}
		r.recorded = append(r.recorded, w.WorkloadRef)
		pods := *savings.Pods(latest.Replicas, latest.PodSecondsPerDay)
		r.cores += float64(*latest.CPURequestMilli) / 1000 * pods
		r.bytes += float64(*latest.MemoryRequestMiB) * bytesPerMiB * pods
	}
	return r
}

// counterpart returns the workloads whose requests are needed to turn the
// recommendations into a total comparable to Requested. For the managed
// workloads those without a recommendation are added at their requests. For
// all pods the requests of those with one are replaced. It is empty when
// nothing is recommended or nothing else is needed.
func (r dayRecommendation) counterpart(scope string) []metrics.WorkloadRef {
	switch {
	case len(r.recorded) == 0:
		return nil
	case scope == FleetScopeAll:
		return r.recorded
	default:
		return r.others
	}
}

func (r dayRecommendation) ready(scope string) bool {
	return len(r.counterpart(scope)) == 0 || r.part.ready()
}

// addRecommendation sets the recommended totals at the steps of a day. They
// stay null when some of the requests they consist of are unknown.
func (t *fleetTotal) addRecommendation(steps []int64, r dayRecommendation, scope string) {
	if len(r.recorded) == 0 {
		return
	}
	for _, x := range []struct {
		Name        string
		total       *resourceTotal
		recommended float64
		counterpart func(*metrics.FleetSeries) []*float64
	}{
		{metrics.ResourceTypeCPU, &t.cpu, r.cores, func(s *metrics.FleetSeries) []*float64 { return s.CPU.Requested }},
		{metrics.ResourceTypeMemory, &t.memory, r.bytes, func(s *metrics.FleetSeries) []*float64 { return s.Memory.Requested }},
	} {
		if x.total.recommended == nil {
			x.total.recommended = make([]*float64, len(x.total.Requested))
		}
		var counterpart []*float64
		if len(r.counterpart(scope)) > 0 {
			if !r.ready(scope) {
				continue
			}
			i := slices.IndexFunc(r.part.series.Errors, func(e metrics.FleetSeriesError) bool {
				return e.Resource == x.Name && e.Series == metrics.FleetRequested
			})
			if i >= 0 {
				t.addError(x.Name, fleetRecommended, r.part.series.Errors[i].Err)
				continue
			}
			counterpart = x.counterpart(r.part.series)
		}
		for i, ts := range steps {
			at, ok := t.index[ts]
			if !ok {
				continue
			}
			requested, other := x.total.Requested[at], 0.0
			if i < len(counterpart) && counterpart[i] != nil {
				other = *counterpart[i]
			} else if requested == nil && (counterpart != nil || scope == FleetScopeAll) {
				// There is no data at all. With data, workloads that are not
				// in it had no pods.
				continue
			}
			v := x.recommended + other
			if scope == FleetScopeAll {
				if requested == nil {
					continue
				}
				v = x.recommended + max(0, *requested-other)
			}
			x.total.recommended[at] = &v
		}
	}
}
