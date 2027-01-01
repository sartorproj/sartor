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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/savings"
	"github.com/sartorproj/sartor/internal/store"
)

// VerifiedSavingsReport is the data returned by GetVerifiedSavings.
type VerifiedSavingsReport struct {
	// Coverage is only set for callers that don't see everything.
	Coverage *Coverage `json:"coverage,omitempty"`
	// Totals sums the verified changes.
	Totals  VerifiedTotals  `json:"totals"`
	Pricing *SavingsPricing `json:"pricing,omitempty"`
	// Counts tells how many merged changes are in each phase.
	Counts VerificationCounts `json:"counts"`
	// Changes are the merged pull and merge requests, the newest first.
	Changes []VerifiedChange `json:"changes"`
}

// VerifiedTotals is a decrease of requests x replicas; negative when they
// grew.
type VerifiedTotals struct {
	CPUCores  float64 `json:"cpuCores"`
	MemoryGiB float64 `json:"memoryGiB"`
	// Cost is only present when a price is given.
	Cost *VerifiedCost `json:"cost,omitempty"`
}

// VerifiedCost prices the totals with the prices in SavingsPricing.
type VerifiedCost struct {
	NetPerMonth float64 `json:"netPerMonth"`
}

// ChangedWorkload is a workload without a Tailoring.
type ChangedWorkload struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	Group     string `json:"group"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Component string `json:"component,omitempty"`
}

// changedWorkload returns nil for one with a Tailoring.
func changedWorkload(t *autoscalingv1alpha1.Tailoring, target autoscalingv1alpha1.TargetIdentity) *ChangedWorkload {
	if !store.WithoutTailoring(t) {
		return nil
	}
	return &ChangedWorkload{target.Cluster, target.Namespace, target.Group, target.Kind, target.Name, target.Component}
}

// nameOf returns the name of the Tailoring, or "" without one.
func nameOf(t *autoscalingv1alpha1.Tailoring) string {
	if store.WithoutTailoring(t) {
		return ""
	}
	return t.Name
}

// VerificationCounts counts changes by verification phase.
type VerificationCounts struct {
	AwaitingRollout int `json:"awaitingRollout"`
	Observing       int `json:"observing"`
	Verified        int `json:"verified"`
	Regressed       int `json:"regressed"`
	Inconclusive    int `json:"inconclusive"`
}

// applyWithOf tells how c got to the workload.
func applyWithOf(c *autoscalingv1alpha1.ChangeRecord) policies.ApplyWith {
	if c.Applied != nil {
		return policies.ApplyWithAgent
	}
	return policies.ApplyWithPullRequest
}

// VerifiedChange is one merged pull or merge request, or a change that an agent applied.
type VerifiedChange struct {
	Cluster string `json:"cluster"`
	// Namespace and Tailoring name the Tailoring. Without one, Namespace is that of
	// the workload, and Workload is set.
	Namespace string           `json:"namespace"`
	Tailoring string           `json:"tailoring,omitempty"`
	Workload  *ChangedWorkload `json:"workload,omitempty"`
	// ApplyWith is pullRequest, or agent for a change without one.
	ApplyWith policies.ApplyWith                    `json:"applyWith"`
	ChangeID  string                                `json:"changeId,omitempty"`
	Provider  string                                `json:"provider,omitempty"`
	PRNumber  int                                   `json:"prNumber"`
	PRUrl     string                                `json:"prUrl,omitempty"`
	Phase     autoscalingv1alpha1.VerificationPhase `json:"phase"`
	Message   string                                `json:"message,omitempty"`
	// The times are RFC 3339, absent when unknown.
	MergedAt     string `json:"mergedAt,omitempty"`
	RolledOutAt  string `json:"rolledOutAt,omitempty"`
	ObserveUntil string `json:"observeUntil,omitempty"`
	// CPUCores and MemoryGiB are the decrease of the requests x replicas. Of a
	// verified change it is what is still in place, of the others what was
	// written. Absent when unknown.
	CPUCores  *float64 `json:"cpuCores,omitempty"`
	MemoryGiB *float64 `json:"memoryGiB,omitempty"`
}

// verificationPhase returns the phase of a merged change; the next analysis
// starts the verification of one without.
func verificationPhase(c *autoscalingv1alpha1.ChangeRecord) autoscalingv1alpha1.VerificationPhase {
	if c.Verification == nil {
		return autoscalingv1alpha1.VerificationAwaitingRollout
	}
	return c.Verification.Phase
}

func isVerified(c *autoscalingv1alpha1.ChangeRecord) bool {
	return c.State == provider.StateMerged && verificationPhase(c) == autoscalingv1alpha1.VerificationVerified
}

// changeSaving is a decrease of the requests x replicas; the fields are nil
// when it is unknown.
type changeSaving struct {
	cores, gib *float64
}

// verifiedSavings returns what each of t.Status.Changes saves that is still in
// place. It is unknown for the changes that are not verified.
func verifiedSavings(t *autoscalingv1alpha1.Tailoring) []changeSaving {
	out := make([]changeSaving, len(t.Status.Changes))
	milli := verifiedRequests(t, cpuRequest, true)
	bytes := verifiedRequests(t, memoryRequest, false)
	for i := range t.Status.Changes {
		c := &t.Status.Changes[i]
		pods := savings.Pods(c.Replicas, c.PodSecondsPerDay)
		if !isVerified(c) || pods == nil || len(c.Written) == 0 {
			continue
		}
		cores, gib := float64(milli[i])**pods/1000, float64(bytes[i])**pods/bytesPerGiB
		out[i] = changeSaving{&cores, &gib}
	}
	return out
}

// verifiedRequests is verifiedSavings for one request of one pod. A value that
// moved after a verified change, up to the next one or to the live value,
// undoes what the changes did, the newest first. The rest of such a move is
// not theirs. So a change that is reverted and made again counts once.
func verifiedRequests(
	t *autoscalingv1alpha1.Tailoring,
	request func(autoscalingv1alpha1.ResourceRequirements) *resource.Quantity, milli bool,
) []int64 {
	type step struct {
		change int
		saved  int64
	}
	type container struct {
		target autoscalingv1alpha1.TargetIdentity
		Name   string
	}
	type history struct {
		steps []step
		value int64
	}
	containers := map[container]*history{}
	moveTo := func(h *history, value int64) {
		moved := value - h.value
		for i := len(h.steps) - 1; i >= 0 && moved != 0; i-- {
			saved := h.steps[i].saved
			// An increase undoes savings, a decrease undoes their opposite.
			undone := max(0, min(saved, moved))
			if moved < 0 {
				undone = min(0, max(saved, moved))
			}
			h.steps[i].saved -= undone
			moved -= undone
		}
		h.value = value
	}
	for i := len(t.Status.Changes) - 1; i >= 0; i-- {
		c := &t.Status.Changes[i]
		if !isVerified(c) {
			continue
		}
		for _, w := range c.Written {
			written, ok := savings.RequestValue(request(w.ResourceRequirements), milli)
			if !ok {
				continue
			}
			before := effectiveRequest(recordOf(c.Before, w.Name), request, milli)
			key := container{changeTarget(t, c), w.Name}
			h := containers[key]
			if h == nil {
				h = &history{}
				containers[key] = h
			}
			moveTo(h, before)
			h.steps, h.value = append(h.steps, step{i, before - written}), written
		}
	}
	out := make([]int64, len(t.Status.Changes))
	// The live values say nothing about a workload targeted earlier, so what
	// was verified there stays.
	analyzed := changeTarget(t, &autoscalingv1alpha1.ChangeRecord{})
	for c, h := range containers {
		if live := liveResources(t, c.Name); live != nil && c.target == analyzed {
			moveTo(h, effectiveRequest(*live, request, milli))
		}
		for _, s := range h.steps {
			out[s.change] += s.saved
		}
	}
	return out
}

func recordOf(records []autoscalingv1alpha1.ContainerResourcesRecord, name string) autoscalingv1alpha1.ResourceRequirements {
	for i := range records {
		if records[i].Name == name {
			return records[i].ResourceRequirements
		}
	}
	return autoscalingv1alpha1.ResourceRequirements{}
}

// liveResources returns what the last analysis saw, or nil.
func liveResources(t *autoscalingv1alpha1.Tailoring, container string) *autoscalingv1alpha1.ResourceRequirements {
	if t.Status.LastAnalysis == nil {
		return nil
	}
	for i := range t.Status.LastAnalysis.Containers {
		if c := &t.Status.LastAnalysis.Containers[i]; c.Name == container {
			return &c.Current
		}
	}
	return nil
}

// BuildVerifiedSavings lists the merged changes of all Tailorings and
// sums the verified ones.
func BuildVerifiedSavings(items []autoscalingv1alpha1.Tailoring, prices SavingsPricing) VerifiedSavingsReport {
	report := VerifiedSavingsReport{Changes: []VerifiedChange{}}
	for i := range items {
		t := &items[i]
		saved := verifiedSavings(t)
		for j := range t.Status.Changes {
			c := &t.Status.Changes[j]
			if c.State != provider.StateMerged || c.OnlyTrigger() {
				continue
			}
			row := VerifiedChange{
				Cluster: changeTarget(t, c).Cluster, Namespace: t.Namespace, Tailoring: nameOf(t), Workload: changedWorkload(t, changeTarget(t, c)),
				ApplyWith: applyWithOf(c), ChangeID: c.ID, Provider: c.Provider, PRNumber: c.PRNumber, PRUrl: c.PRUrl, Phase: verificationPhase(c),
				MergedAt: timeText(c.MergedAt), RolledOutAt: timeText(c.RolledOutAt),
			}
			if v := c.Verification; v != nil {
				row.Message, row.ObserveUntil = v.Message, timeText(v.ObserveUntil)
			}
			switch row.Phase {
			case autoscalingv1alpha1.VerificationVerified:
				report.Counts.Verified++
				if row.CPUCores, row.MemoryGiB = saved[j].cores, saved[j].gib; row.CPUCores != nil {
					report.Totals.CPUCores += *row.CPUCores
					report.Totals.MemoryGiB += *row.MemoryGiB
				}
			case autoscalingv1alpha1.VerificationRegressed:
				report.Counts.Regressed++
			case autoscalingv1alpha1.VerificationInconclusive:
				report.Counts.Inconclusive++
			case autoscalingv1alpha1.VerificationObserving:
				report.Counts.Observing++
			default:
				report.Counts.AwaitingRollout++
			}
			if row.Phase != autoscalingv1alpha1.VerificationVerified {
				if cores, gib := changeSize(c); cores != nil {
					cpu, memory := 0-*cores, 0-*gib
					row.CPUCores, row.MemoryGiB = &cpu, &memory
				}
			}
			report.Changes = append(report.Changes, row)
		}
	}
	// RFC 3339 times in UTC sort like the times.
	slices.SortStableFunc(report.Changes, func(a, b VerifiedChange) int {
		return cmp.Or(cmp.Compare(b.MergedAt, a.MergedAt), cmp.Compare(a.Namespace, b.Namespace),
			cmp.Compare(a.Tailoring, b.Tailoring), cmp.Compare(b.PRNumber, a.PRNumber))
	})
	if prices.Priced() {
		perHour := 0.0
		if p := prices.CPUPricePerCoreHour; p != nil {
			perHour += report.Totals.CPUCores * *p
		}
		if p := prices.MemPricePerGiBHour; p != nil {
			perHour += report.Totals.MemoryGiB * *p
		}
		report.Totals.Cost = &VerifiedCost{NetPerMonth: perHour * pricing.HoursPerMonth}
	}
	if prices.Priced() || prices.Note != "" {
		report.Pricing = &prices
	}
	return report
}

func timeText(t *metav1.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
