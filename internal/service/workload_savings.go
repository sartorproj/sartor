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
	"strings"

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
	// autoscalerNone selects workloads without autoscalers in a filter.
	autoscalerNone = "none"
)

var (
	Directions        = []string{DirectionOver, DirectionUnder, DirectionUnchanged, DirectionMixed}
	AutoscalerFilters = []string{autoscalerHPA, autoscalerKEDA, autoscalerVPA, autoscalerNone}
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

// WorkloadSavingsReport is the data returned by GetWorkloadSavings.
type WorkloadSavingsReport struct {
	// Workloads is one page of the matching rows.
	Workloads []WorkloadSavings `json:"workloads"`
	// Total is the number of matching rows over all pages.
	Total  int `json:"total"`
	Offset int `json:"offset"`
	Limit  int `json:"limit"`
	// NextOffset is the offset of the next page; null on the last page.
	NextOffset *int   `json:"nextOffset"`
	Sort       string `json:"sort"`
	Order      string `json:"order"`
	// Totals and Tailorings cover the matching rows over all pages.
	Totals     SavingsAmounts  `json:"totals"`
	Tailorings SavingsCounts   `json:"tailorings"`
	Pricing    *SavingsPricing `json:"pricing,omitempty"`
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

// WorkloadSortKey is a sort parameter value: a text or a numeric row field.
type WorkloadSortKey struct {
	Name   string
	text   func(*WorkloadSavings) string
	number func(*WorkloadSavings) *float64
	// NeedsPrice keys are only valid with a price parameter.
	NeedsPrice bool
}

func textSortKey(name string, f func(*WorkloadSavings) string) WorkloadSortKey {
	return WorkloadSortKey{Name: name, text: f}
}

func cpuSortKey(name string, f func(*WorkloadCPU) *float64) WorkloadSortKey {
	return WorkloadSortKey{Name: "cpu." + name, number: func(w *WorkloadSavings) *float64 {
		if w.CPU == nil {
			return nil
		}
		return f(w.CPU)
	}}
}

func memorySortKey(name string, f func(*WorkloadMemory) *float64) WorkloadSortKey {
	return WorkloadSortKey{Name: "memory." + name, number: func(w *WorkloadSavings) *float64 {
		if w.Memory == nil {
			return nil
		}
		return f(w.Memory)
	}}
}

func costSortKey(name string, f func(*CostSavings) float64) WorkloadSortKey {
	return WorkloadSortKey{Name: "cost." + name, NeedsPrice: true, number: func(w *WorkloadSavings) *float64 {
		if w.Cost == nil {
			return nil
		}
		v := f(w.Cost)
		return &v
	}}
}

// WorkloadSortKeys lists the sort keys in the order of the row fields.
var WorkloadSortKeys = []WorkloadSortKey{
	textSortKey("cluster", func(w *WorkloadSavings) string { return w.Cluster }),
	textSortKey("namespace", func(w *WorkloadSavings) string { return w.Namespace }),
	textSortKey("tailoring", func(w *WorkloadSavings) string { return w.Tailoring }),
	textSortKey("workloadKind", func(w *WorkloadSavings) string { return w.WorkloadKind }),
	textSortKey("workloadName", func(w *WorkloadSavings) string { return w.WorkloadName }),
	textSortKey("workloadNamespace", func(w *WorkloadSavings) string { return w.WorkloadNamespace }),
	{Name: "replicas", number: func(w *WorkloadSavings) *float64 {
		if w.Replicas == nil {
			return nil
		}
		v := float64(*w.Replicas)
		return &v
	}},
	cpuSortKey("currentPerPodCores", func(c *WorkloadCPU) *float64 { return &c.CurrentPerPodCores }),
	cpuSortKey("recommendedPerPodCores", func(c *WorkloadCPU) *float64 { return &c.RecommendedPerPodCores }),
	cpuSortKey("totalRequestedCores", func(c *WorkloadCPU) *float64 { return &c.TotalRequestedCores }),
	cpuSortKey("totalRecommendedCores", func(c *WorkloadCPU) *float64 { return &c.TotalRecommendedCores }),
	cpuSortKey("reclaimableCores", func(c *WorkloadCPU) *float64 { return &c.ReclaimableCores }),
	cpuSortKey("increaseCores", func(c *WorkloadCPU) *float64 { return &c.IncreaseCores }),
	cpuSortKey("netCores", func(c *WorkloadCPU) *float64 { return &c.NetCores }),
	cpuSortKey("netPercent", func(c *WorkloadCPU) *float64 { return c.NetPercent }),
	memorySortKey("currentPerPodGiB", func(m *WorkloadMemory) *float64 { return &m.CurrentPerPodGiB }),
	memorySortKey("recommendedPerPodGiB", func(m *WorkloadMemory) *float64 { return &m.RecommendedPerPodGiB }),
	memorySortKey("totalRequestedGiB", func(m *WorkloadMemory) *float64 { return &m.TotalRequestedGiB }),
	memorySortKey("totalRecommendedGiB", func(m *WorkloadMemory) *float64 { return &m.TotalRecommendedGiB }),
	memorySortKey("reclaimableGiB", func(m *WorkloadMemory) *float64 { return &m.ReclaimableGiB }),
	memorySortKey("increaseGiB", func(m *WorkloadMemory) *float64 { return &m.IncreaseGiB }),
	memorySortKey("netGiB", func(m *WorkloadMemory) *float64 { return &m.NetGiB }),
	memorySortKey("netPercent", func(m *WorkloadMemory) *float64 { return m.NetPercent }),
	costSortKey("reclaimablePerHour", func(c *CostSavings) float64 { return c.ReclaimablePerHour }),
	costSortKey("increasePerHour", func(c *CostSavings) float64 { return c.IncreasePerHour }),
	costSortKey("netPerHour", func(c *CostSavings) float64 { return c.NetPerHour }),
	costSortKey("reclaimablePerMonth", func(c *CostSavings) float64 { return c.ReclaimablePerMonth }),
	costSortKey("increasePerMonth", func(c *CostSavings) float64 { return c.IncreasePerMonth }),
	costSortKey("netPerMonth", func(c *CostSavings) float64 { return c.NetPerMonth }),
	{Name: "autoscalerConflicts", number: func(w *WorkloadSavings) *float64 {
		v := float64(w.AutoscalerConflicts)
		return &v
	}},
}

func LookupWorkloadSortKey(name string) (WorkloadSortKey, bool) {
	i := slices.IndexFunc(WorkloadSortKeys, func(k WorkloadSortKey) bool { return strings.EqualFold(k.Name, name) })
	if i < 0 {
		return WorkloadSortKey{}, false
	}
	return WorkloadSortKeys[i], true
}

// compareWorkloads orders rows by key, nulls last in either order, then by
// cluster, workload namespace, Tailoring namespace and Tailoring name.
func compareWorkloads(a, b *WorkloadSavings, key WorkloadSortKey, desc bool) int {
	var c int
	if key.text != nil {
		c = strings.Compare(key.text(a), key.text(b))
	} else {
		va, vb := key.number(a), key.number(b)
		switch {
		case va == nil && vb != nil:
			return 1
		case va != nil && vb == nil:
			return -1
		case va != nil && vb != nil:
			c = cmp.Compare(*va, *vb)
		}
	}
	if desc {
		c = -c
	}
	if c != 0 {
		return c
	}
	return cmp.Or(
		strings.Compare(a.Cluster, b.Cluster),
		strings.Compare(a.WorkloadNamespace, b.WorkloadNamespace),
		strings.Compare(a.Namespace, b.Namespace),
		strings.Compare(a.Tailoring, b.Tailoring),
	)
}

// WorkloadQuery holds the parsed parameters of GetWorkloadSavings. A nil
// set or pointer does not filter.
type WorkloadQuery struct {
	Clusters, Namespaces, Kinds, Directions, Autoscalers map[string]bool
	Conflicts, Included                                  *bool
	Search                                               string
	Sort                                                 WorkloadSortKey
	Desc                                                 bool
	Limit, Offset                                        int
	Pricing                                              SavingsPricing
}

// matches tells whether a row passes every filter of the query.
func (q *WorkloadQuery) matches(w *WorkloadSavings) bool {
	switch {
	case q.Clusters != nil && !q.Clusters[w.Cluster],
		q.Namespaces != nil && !q.Namespaces[w.WorkloadNamespace],
		q.Kinds != nil && !q.Kinds[strings.ToLower(w.WorkloadKind)],
		q.Directions != nil && (w.Direction == nil || !q.Directions[*w.Direction]),
		q.Conflicts != nil && (w.AutoscalerConflicts > 0) != *q.Conflicts,
		q.Included != nil && w.Included != *q.Included:
		return false
	}
	if q.Autoscalers != nil {
		ok := len(w.AutoscalerKinds) == 0 && q.Autoscalers[autoscalerNone]
		for _, k := range w.AutoscalerKinds {
			ok = ok || q.Autoscalers[k]
		}
		if !ok {
			return false
		}
	}
	return q.Search == "" ||
		strings.Contains(strings.ToLower(w.Tailoring), q.Search) ||
		strings.Contains(strings.ToLower(w.WorkloadName), q.Search)
}

// BuildWorkloadSavings builds one row per Tailoring, keeps the rows
// that match the query, sorts them and returns the requested page with the
// totals of all matching rows.
func BuildWorkloadSavings(items []autoscalingv1alpha1.Tailoring, q WorkloadQuery) WorkloadSavingsReport {
	var acc savingsAccumulator
	var counts SavingsCounts
	rows := make([]WorkloadSavings, 0, len(items))
	for i := range items {
		t := &items[i]
		ts, reason := evaluateSavings(t)
		row := buildWorkloadRow(t, ts, reason, q.Pricing)
		if !q.matches(&row) {
			continue
		}
		counts.add(reason)
		if reason == "" {
			acc.add(ts)
		}
		rows = append(rows, row)
	}
	slices.SortStableFunc(rows, func(a, b WorkloadSavings) int { return compareWorkloads(&a, &b, q.Sort, q.Desc) })

	total := len(rows)
	start := min(q.Offset, total)
	end := start + min(q.Limit, total-start)
	report := WorkloadSavingsReport{
		Workloads:  rows[start:end],
		Total:      total,
		Offset:     q.Offset,
		Limit:      q.Limit,
		Sort:       q.Sort.Name,
		Order:      "asc",
		Totals:     acc.amounts(q.Pricing),
		Tailorings: counts,
	}
	if q.Desc {
		report.Order = "desc"
	}
	if end < total {
		report.NextOffset = &end
	}
	if q.Pricing.Priced() || q.Pricing.Note != "" {
		report.Pricing = &q.Pricing
	}
	return report
}
