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

package scan

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/sartorproj/sartor/internal/gpu"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/pricing"
)

// part is about cluster, the one that the rest of the report is about.
func (g *GPUReport) part(cluster string) *part {
	return &part{
		title: "GPUs", notesTitle: "Notes about GPUs",
		summary: g.summary(), remarks: g.remarks(cluster), tables: g.tables(), notes: g.notes(),
	}
}

// summary returns the headline figures as label and value. Savings and
// efficiency gains are never added up.
func (g *GPUReport) summary() [][2]string {
	if len(g.Workloads) == 0 {
		return nil
	}
	out := [][2]string{{"Savings", g.savingsText()}}
	if hours := g.Efficiency.GPUHoursPerMonth; hours > 0 {
		out = append(out, [2]string{"Efficiency gain",
			gpuHours(hours) + " a month become free on nodes that stay. This doesn't lower the bill."})
	}
	var low []string
	for _, a := range g.Savings.Amounts {
		if a.LowConfidencePerMonth > 0 {
			low = append(low, moneyIn(a.LowConfidencePerMonth, a.Currency)+" per month")
		}
	}
	if hours := g.Efficiency.LowConfidenceGPUHoursPerMonth; hours > 0 {
		low = append(low, gpuHours(hours)+" a month")
	}
	if len(low) > 0 {
		out = append(out, [2]string{"Low confidence", strings.Join(low, " and ") + " more, not counted above"})
	}
	return out
}

func gpuHours(hours float64) string {
	text := number(hours)
	if text == "1" {
		return "1 GPU hour"
	}
	return text + " GPU hours"
}

// unassessed counts the clusters whose metrics don't tell which nodes could go.
func (g *GPUReport) unassessed() int {
	n := 0
	for i := range g.Clusters {
		if slices.ContainsFunc(g.Clusters[i].Warnings, func(w GPUMessage) bool {
			return w.Code == GPUWarnReadFailed || slices.Contains(moneylessProblems, metricsapi.GPUProblemCode(w.Code))
		}) {
			n++
		}
	}
	return n
}

func (g *GPUReport) savingsText() string {
	var amounts []string
	for _, a := range g.Savings.Amounts {
		if a.PerMonth > 0 {
			amounts = append(amounts, moneyIn(a.PerMonth, a.Currency))
		}
	}
	freed, smaller := 0, 0
	for i := range g.Nodes {
		switch n := &g.Nodes[i]; {
		case n.PerMonth == nil:
		case n.Outcome == gpu.OutcomeFreed:
			freed++
		default:
			smaller++
		}
	}
	unpriced := g.Savings.NodesFreed - freed
	if len(amounts) == 0 {
		if unpriced > 0 {
			return count(unpriced, "node") + " without a price can be removed"
		}
		switch unknown := g.unassessed(); {
		case unknown == len(g.Clusters):
			return "unknown, because the metrics don't tell which nodes could be removed or replaced"
		case unknown > 0:
			return fmt.Sprintf("none in the clusters that could be assessed; %d could not", unknown)
		}
		return "none, because no node can be removed or replaced by a smaller one"
	}
	be := func(n int) string {
		if n == 1 {
			return " is "
		}
		return " are "
	}
	var once []string
	if freed > 0 {
		once = append(once, count(freed, "node")+be(freed)+"removed")
	}
	if smaller > 0 {
		once = append(once, count(smaller, "node")+be(smaller)+"replaced by a smaller type")
	}
	text := strings.Join(amounts, " and ") + " per month once " + strings.Join(once, " and ")
	if unpriced > 0 {
		text += "; " + count(unpriced, "more node") + " without a price can be removed"
	}
	return text
}

// remarks returns what limits the figures, one sentence each. cluster is the one
// the rest of the report is about.
func (g *GPUReport) remarks(cluster string) []string {
	var out []string
	if slices.ContainsFunc(g.Savings.Amounts, func(a GPUAmount) bool { return a.PerMonth > 0 || a.LowConfidencePerMonth > 0 }) {
		out = append(out, "The amounts are list or configured prices of whole nodes, with their CPU and memory, so don't add them to the net savings above. "+
			"Before you remove a node, check the minimum size of its pool, PodDisruptionBudgets, local storage, node selectors and volume zones: Sartor can't see them.")
	}
	if len(g.Clusters) > 1 {
		out = append(out, fmt.Sprintf("The GPUs are those of all %d clusters in the metrics. CPU and memory are only those of %s.", len(g.Clusters), cluster))
	}
	for _, w := range g.Warnings {
		out = append(out, "Warning: "+w.Message)
	}
	for _, c := range g.Clusters {
		prefix := ""
		if len(g.Clusters) > 1 {
			prefix = c.Name + ": "
		}
		for _, w := range c.Warnings {
			out = append(out, "Warning: "+prefix+w.Message)
		}
	}
	return out
}

func (g *GPUReport) tables() []partTable {
	var out []partTable
	rows := func(low bool) [][]string {
		var rows [][]string
		for i := range g.Workloads {
			if w := &g.Workloads[i]; w.lowConfidence() == low {
				rows = append(rows, g.workloadRow(w))
			}
		}
		return rows
	}
	header := g.withCluster("Cluster", "Workload", "Pods", "GPUs per pod", "GPU", "Busy", "Recommendation", "Confidence",
		"Saved per month", "Freed GPU hours")
	if r := rows(false); len(r) > 0 {
		out = append(out, partTable{title: "GPU workloads", header: header, rows: r, noun: "more workload"})
	}
	if r := rows(true); len(r) > 0 {
		out = append(out, partTable{title: "GPU workloads with low confidence, not in the savings", header: header, rows: r, noun: "more workload"})
	}

	nodes := partTable{title: "GPU nodes whose workloads need less", noun: "more node",
		header: g.withCluster("Cluster", "Node", "Pool", "GPUs", "Machine", "Result", "Saved per month")}
	for i := range g.Nodes {
		if n := &g.Nodes[i]; n.changes() {
			nodes.rows = append(nodes.rows, g.nodeRow(n))
		}
	}
	if len(nodes.rows) > 0 {
		out = append(out, nodes)
	}
	return out
}

func (n *GPUNode) changes() bool { return n.Outcome != gpu.OutcomeStays || len(n.BlockedBy) > 0 }

// withCluster leaves out the cluster when there is only one.
func (g *GPUReport) withCluster(cluster string, cells ...string) []string {
	if len(g.Clusters) < 2 {
		return cells
	}
	return append([]string{cluster}, cells...)
}

func (g *GPUReport) workloadRow(w *GPUWorkload) []string {
	perPod, model, busy, confidence := unknownText, unknownText, unknownText, "-"
	if w.GPUsPerPod > 0 {
		perPod = strconv.Itoa(int(w.GPUsPerPod))
	}
	if len(w.Models) > 0 {
		model = modelNames(w.Models)
	}
	if w.Usage != nil && w.Recommendation.Kind != gpu.KindNotMeasured {
		busy = percent(w.Usage.BusyShare)
	}
	if c := w.Recommendation.Confidence; c != nil {
		confidence = string(c.Level)
	}
	hours := "-"
	if w.GPUHoursPerMonth > 0 {
		hours = number(w.GPUHoursPerMonth)
	}
	pods := strconv.Itoa(int(w.Pods))
	if w.PendingPods > 0 {
		pods += fmt.Sprintf(" + %d pending", w.PendingPods)
	}
	return g.withCluster(w.Cluster, w.id(), pods, perPod, model, busy,
		w.Recommendation.short(), confidence, optionalMoney(w.PerMonth, w.Currency), hours)
}

func (g *GPUReport) nodeRow(n *GPUNode) []string {
	gpus := modelName(n.Model)
	if n.GPUs > 0 {
		gpus = strings.TrimSpace(fmt.Sprintf("%d x %s", n.GPUs, gpus))
	}
	machine := n.Machine
	switch {
	case machine == "":
		machine = unknownText
	case n.PriceBasis == pricing.BasisEstimated:
		machine += " (estimated)"
	}
	outcome := string(n.Outcome)
	if n.Target != nil {
		outcome = fmt.Sprintf("replace by %d x %s", n.TargetCount, n.Target.Machine)
	}
	saved := optionalMoney(n.PerMonth, n.Currency)
	if n.PerMonth == nil && n.Outcome != gpu.OutcomeStays {
		saved = "no price"
	}
	pool := n.NodePool
	if pool == "" {
		pool = "-"
	}
	return g.withCluster(n.Cluster, n.Name, pool, gpus, machine, outcome, saved)
}

func optionalMoney(v *float64, currency string) string {
	if v == nil {
		return "-"
	}
	return moneyIn(*v, currency)
}

// short is the recommendation for a table.
func (r *GPURecommendation) short() string {
	switch r.Kind {
	case gpu.KindNeverRan:
		return "never ran"
	case gpu.KindNotMeasured:
		return "not measured"
	case gpu.KindIdle:
		return "idle, remove the GPU"
	case gpu.KindMostlyIdle:
		return "mostly idle"
	case gpu.KindFewerGPUs:
		return strconv.Itoa(int(r.GPUsPerPod)) + " per pod"
	case gpu.KindSmallerGPU:
		return "smaller GPU, " + modelName(r.Model)
	case gpu.KindMIG:
		return "MIG " + r.MIGProfile
	case gpu.KindTimeSlicing:
		return fmt.Sprintf("time-slicing, %d pods per GPU", r.PodsPerGPU)
	}
	return noneText
}

func (g *GPUReport) notes() []partNote {
	var out []partNote
	id := func(cluster, name string) string {
		if len(g.Clusters) > 1 {
			return cluster + ": " + name
		}
		return name
	}
	for i := range g.Workloads {
		w := &g.Workloads[i]
		for _, text := range w.details() {
			out = append(out, partNote{id(w.Cluster, w.id()), text})
		}
	}
	for i := range g.Nodes {
		n := &g.Nodes[i]
		for _, b := range n.BlockedBy {
			out = append(out, partNote{id(n.Cluster, "node "+n.Name), b.Message})
		}
		for _, text := range n.Notes {
			out = append(out, partNote{id(n.Cluster, "node "+n.Name), text})
		}
	}
	return out
}

func (w *GPUWorkload) details() []string {
	r := &w.Recommendation
	var out []string
	if r.Kind != gpu.KindFits || r.Reason != "" {
		out = append(out, r.Message)
	}
	if w.lowConfidence() {
		out = append(out, r.lowConfidenceText())
	}
	out = append(out, r.Notes...)
	if len(w.Together) > 0 {
		names := make([]string, 0, len(w.Together))
		for _, t := range w.Together {
			names = append(names, t.id())
		}
		out = append(out, "The amount needs the changes of these workloads too: "+someOf(names)+".")
	}
	for i := range r.Alternatives {
		a := &r.Alternatives[i]
		text := "Or: " + a.Message
		if a.Confidence != nil {
			text += " Confidence: " + string(a.Confidence.Level) + "."
		}
		for _, note := range a.Notes {
			if !slices.Contains(r.Notes, note) {
				text += " " + note
			}
		}
		out = append(out, text)
	}
	return out
}

func (r *GPURecommendation) lowConfidenceText() string {
	text := fmt.Sprintf("Confidence is low (%d of 100).", r.Confidence.Score)
	for _, reason := range r.Confidence.Reasons {
		text += " " + reason.Message
	}
	return text
}
