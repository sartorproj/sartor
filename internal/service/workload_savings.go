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

// Directions of a workload's recommended request change: over-provisioned
// workloads get lower requests, under-provisioned ones higher requests.
const (
	DirectionOver      = "over"
	DirectionUnder     = "under"
	DirectionUnchanged = "unchanged"
	DirectionMixed     = "mixed"
)

// Autoscaler kinds of a workload. An HPA owned by a KEDA ScaledObject counts
// as KEDA, not HPA.
const (
	autoscalerHPA  = "HPA"
	autoscalerKEDA = "KEDA"
	autoscalerVPA  = "VPA"
)

// WorkloadCPU is the CPU request change of one workload in cores.
type WorkloadCPU struct {
	// CurrentPerPodCores sums the current requests of one pod.
	CurrentPerPodCores float64 `json:"currentPerPodCores"`
	// RecommendedPerPodCores is CurrentPerPodCores with the recommendation
	// applied; a container without both requests keeps its current request.
	RecommendedPerPodCores float64 `json:"recommendedPerPodCores"`
	// TotalRequestedCores and TotalRecommendedCores are the per-pod figures
	// x replicas.
	TotalRequestedCores   float64  `json:"totalRequestedCores"`
	TotalRecommendedCores float64  `json:"totalRecommendedCores"`
	ReclaimableCores      float64  `json:"reclaimableCores"`
	IncreaseCores         float64  `json:"increaseCores"`
	NetCores              float64  `json:"netCores"`
	NetPercent            *float64 `json:"netPercent"`
}

// WorkloadMemory is the memory request change of one workload in GiB.
type WorkloadMemory struct {
	CurrentPerPodGiB     float64  `json:"currentPerPodGiB"`
	RecommendedPerPodGiB float64  `json:"recommendedPerPodGiB"`
	TotalRequestedGiB    float64  `json:"totalRequestedGiB"`
	TotalRecommendedGiB  float64  `json:"totalRecommendedGiB"`
	ReclaimableGiB       float64  `json:"reclaimableGiB"`
	IncreaseGiB          float64  `json:"increaseGiB"`
	NetGiB               float64  `json:"netGiB"`
	NetPercent           *float64 `json:"netPercent"`
}

// WorkloadSavings is the request change of the workload of one Tailoring.
type WorkloadSavings struct {
	Cluster string `json:"cluster"`
	// Namespace and Tailoring name the Tailoring.
	Namespace    string `json:"namespace"`
	Tailoring    string `json:"tailoring"`
	WorkloadKind string `json:"workloadKind"`
	// WorkloadGroup is the API group of the kind, unless that is apps, and
	// WorkloadComponent the part of the workload that is sized, for kinds with
	// several.
	WorkloadGroup     string `json:"workloadGroup,omitempty"`
	WorkloadComponent string `json:"workloadComponent,omitempty"`
	WorkloadName      string `json:"workloadName"`
	WorkloadNamespace string `json:"workloadNamespace"`
	// Included tells whether the Tailoring counts in the savings totals.
	Included bool `json:"included"`
	// ExcludedReason is noAnalysis, targetNotFound, noReplicas or noCurrentRequest; null
	// when included.
	ExcludedReason *string `json:"excludedReason"`
	// Replicas is status.lastAnalysis.replicas; null when unknown.
	Replicas *int32 `json:"replicas"`
	// PodSecondsPerDay is status.lastAnalysis.podSecondsPerDay, for pods that
	// run to completion. The totals count the average number of pods.
	PodSecondsPerDay *int64 `json:"podSecondsPerDay,omitempty"`
	// Direction, CPU and Memory are null when the Tailoring is excluded.
	Direction *string         `json:"direction"`
	CPU       *WorkloadCPU    `json:"cpu"`
	Memory    *WorkloadMemory `json:"memory"`
	// Cost is only present for included Tailorings when a price or a pricing
	// provider is given.
	Cost *CostSavings `json:"cost,omitempty"`
	// AutoscalerKinds lists HPA, KEDA and VPA, in this order, when detected.
	AutoscalerKinds []string `json:"autoscalerKinds"`
	// AutoscalerConflicts is the number of entries in status.scaling.conflicts.
	AutoscalerConflicts int `json:"autoscalerConflicts"`
}

// autoscalerSummary returns the autoscaler kinds detected for a workload and
// the number of autoscaler conflicts. Unknown autoscaler kinds are ignored.
func autoscalerSummary(status *autoscalingv1alpha1.TailoringStatus) ([]string, int) {
	found := map[string]bool{autoscalerVPA: status.VPADetected}
	for _, a := range status.Autoscalers {
		switch {
		case a.Kind == autoscalingv1alpha1.AutoscalerKindScaledObject,
			a.Kind == autoscalingv1alpha1.AutoscalerKindHPA && a.ManagedBy != "":
			found[autoscalerKEDA] = true
		case a.Kind == autoscalingv1alpha1.AutoscalerKindHPA:
			found[autoscalerHPA] = true
		case a.Kind == autoscalingv1alpha1.AutoscalerKindVPA:
			found[autoscalerVPA] = true
		}
	}
	kinds := make([]string, 0, 3)
	for _, k := range []string{autoscalerHPA, autoscalerKEDA, autoscalerVPA} {
		if found[k] {
			kinds = append(kinds, k)
		}
	}
	conflicts := 0
	if status.Scaling != nil {
		conflicts = len(status.Scaling.Conflicts)
	}
	return kinds, conflicts
}

// workloadDirection classifies a workload by the sign of its per-pod net
// CPU and memory change (current - recommended).
func workloadDirection(netMilli, netBytes float64) string {
	switch {
	case netMilli > 0 && netBytes < 0, netMilli < 0 && netBytes > 0:
		return DirectionMixed
	case netMilli > 0 || netBytes > 0:
		return DirectionOver
	case netMilli < 0 || netBytes < 0:
		return DirectionUnder
	default:
		return DirectionUnchanged
	}
}

// SavingsOf returns what the last analysis of t would save.
func SavingsOf(t *autoscalingv1alpha1.Tailoring, prices SavingsPricing) WorkloadSavings {
	ts, reason := evaluateSavings(t)
	return buildWorkloadRow(t, ts, reason, prices)
}

// buildWorkloadRow builds the row of Tailoring t from the result of
// evaluateSavings.
func buildWorkloadRow(t *autoscalingv1alpha1.Tailoring, ts tailoringSavings, reason string, prices SavingsPricing) WorkloadSavings {
	kinds, conflicts := autoscalerSummary(&t.Status)
	row := WorkloadSavings{
		Cluster:             t.Spec.Target.Cluster,
		Namespace:           t.Namespace,
		Tailoring:           t.Name,
		WorkloadKind:        t.Spec.Target.Kind,
		WorkloadGroup:       targetGroup(t),
		WorkloadComponent:   t.Spec.Target.Component,
		WorkloadName:        t.Spec.Target.Name,
		WorkloadNamespace:   t.TargetNamespace(),
		Included:            reason == "",
		AutoscalerKinds:     kinds,
		AutoscalerConflicts: conflicts,
	}
	if a := t.Status.LastAnalysis; a != nil && a.Replicas != nil && *a.Replicas >= 0 && reason != ExcludedTargetNotFound {
		replicas := *a.Replicas
		row.Replicas = &replicas
	}
	if a := t.Status.LastAnalysis; a != nil && a.PodSecondsPerDay != nil && reason != ExcludedTargetNotFound {
		seconds := *a.PodSecondsPerDay
		row.PodSecondsPerDay = &seconds
	}
	if reason != "" {
		row.ExcludedReason = &reason
		return row
	}

	var acc savingsAccumulator
	acc.add(ts)
	amounts := acc.amounts(prices)
	direction := workloadDirection(ts.perPodNetMilli, ts.perPodNetBytes)
	row.Direction = &direction
	row.CPU = &WorkloadCPU{
		CurrentPerPodCores:     ts.perPodRequestedMilli / 1000,
		RecommendedPerPodCores: (ts.perPodRequestedMilli - ts.perPodNetMilli) / 1000,
		TotalRequestedCores:    amounts.CPU.TotalRequestedCores,
		TotalRecommendedCores:  (acc.requestedMilli - acc.reclaimMilli + acc.increaseMilli) / 1000,
		ReclaimableCores:       amounts.CPU.ReclaimableCores,
		IncreaseCores:          amounts.CPU.IncreaseCores,
		NetCores:               amounts.CPU.NetCores,
		NetPercent:             amounts.CPU.NetPercent,
	}
	row.Memory = &WorkloadMemory{
		CurrentPerPodGiB:     ts.perPodRequestedBytes / bytesPerGiB,
		RecommendedPerPodGiB: (ts.perPodRequestedBytes - ts.perPodNetBytes) / bytesPerGiB,
		TotalRequestedGiB:    amounts.Memory.TotalRequestedGiB,
		TotalRecommendedGiB:  (acc.requestedBytes - acc.reclaimBytes + acc.increaseBytes) / bytesPerGiB,
		ReclaimableGiB:       amounts.Memory.ReclaimableGiB,
		IncreaseGiB:          amounts.Memory.IncreaseGiB,
		NetGiB:               amounts.Memory.NetGiB,
		NetPercent:           amounts.Memory.NetPercent,
	}
	row.Cost = amounts.Cost
	return row
}
