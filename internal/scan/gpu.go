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
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gpu"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/pricing"
)

// buildGPUReport builds the report from what was read. It returns nil when no
// listed workload has GPUs and nothing hides one.
func buildGPUReport(data *gpuData, opts Options) *GPUReport {
	r := &GPUReport{Clusters: []GPUCluster{}, Warnings: []GPUMessage{}, Nodes: []GPUNode{}, Workloads: []GPUWorkload{}}
	b := &gpuReportBuilder{opts: opts, report: r, amounts: map[string]*GPUAmount{}}
	if opts.GPU.Prices != nil {
		b.prices = *opts.GPU.Prices
	}
	for i := range data.clusters {
		b.add(&data.clusters[i])
	}
	if len(r.Clusters) == 0 && len(data.unlabelled) == 0 {
		return nil
	}
	b.finish(data.unlabelled)
	return r
}

type gpuReportBuilder struct {
	opts    Options
	prices  gpu.Prices
	report  *GPUReport
	amounts map[string]*GPUAmount
}

// add adds the result of one cluster. Its snapshot is never merged with those of
// others, because names are only unique within a cluster.
func (b *gpuReportBuilder) add(data *gpuClusterData) {
	if data.err != nil {
		b.report.Clusters = append(b.report.Clusters, GPUCluster{
			Name: data.name, Machines: MachinesUnknown,
			Warnings: []GPUMessage{gpuMessage(GPUWarnReadFailed, "The GPU use could not be read: %v.", data.err)},
		})
		return
	}
	c := &gpuCluster{gpuReportBuilder: b, s: b.priceable(data.snapshot), fromAPI: data.fromAPI}
	c.recommend()
	if len(c.listed) == 0 && !hidesGPUs(c.s) {
		return
	}
	c.assess()
	out := GPUCluster{Name: data.name, Machines: c.machines(), Warnings: c.warnings()}
	if data.nodesErr != nil {
		out.Warnings = append(out.Warnings, gpuMessage(GPUWarnNodesUnreadable,
			"The nodes can't be read from the Kubernetes API (%v). Only the metrics are used.", data.nodesErr))
	}
	b.report.Clusters = append(b.report.Clusters, out)
}

// priceable returns the snapshot. Without prices it is one whose nodes don't
// tell their provider, so that no list price applies either.
func (b *gpuReportBuilder) priceable(s *metricsapi.GPUSnapshot) *metricsapi.GPUSnapshot {
	if b.opts.GPU.Prices != nil {
		return s
	}
	c := *s
	c.Nodes = slices.Clone(s.Nodes)
	for i := range c.Nodes {
		c.Nodes[i].Provider, c.Nodes[i].Region = "", ""
	}
	return &c
}

// hidesGPUs tells whether workloads with GPUs may be missing in the snapshot.
func hidesGPUs(s *metricsapi.GPUSnapshot) bool {
	return s.Has(metricsapi.GPUProblemNoPodLabels) || slices.ContainsFunc(s.Problems, func(p metricsapi.GPUProblem) bool {
		return strings.HasPrefix(p.Detail, metricsapi.GPUReadFailed)
	})
}

// gpuCluster builds the part of one cluster.
type gpuCluster struct {
	*gpuReportBuilder
	s       *metricsapi.GPUSnapshot
	fromAPI bool
	// listed are the workloads of the report, by their recommendation.
	listed []*metricsapi.GPUWorkload
	recs   []gpu.Recommendation
	// notCompared tells for which of them smaller GPUs could not be looked at.
	notCompared []bool
	result      gpu.Assessment
	nodes       map[metricsapi.GPUNodeRef]*metricsapi.GPUNode
}

// recommend decides about the workloads that are listed. Those of other
// namespaces get no recommendation, so they keep their nodes.
func (c *gpuCluster) recommend() {
	in := gpu.Input{Now: c.s.CollectedAt, Window: time.Duration(c.s.WindowSeconds) * time.Second}
	for i := range c.s.Workloads {
		w := &c.s.Workloads[i]
		if len(c.opts.Namespaces) > 0 && !slices.Contains(c.opts.Namespaces, w.Namespace) {
			continue
		}
		market, requests := c.market(w)
		in.Requests, in.Own = requests, nil
		if len(market) > 0 || requests != (metricsapi.CPUMemory{}) {
			in.Own = c.prices.Own
		}
		r := gpu.Recommend(*w, market, in)
		if r.Reason == gpu.ReasonNotRunning {
			continue
		}
		c.listed = append(c.listed, w)
		c.recs = append(c.recs, r)
		c.notCompared = append(c.notCompared, len(market) == 0 && len(in.Own) == 0)
	}
}

// market returns the machines the workload could move to, and the CPU and
// memory of its largest pod. Both are empty when the pod or the place it runs in
// isn't known, because a machine that is too small must not be recommended.
func (c *gpuCluster) market(w *metricsapi.GPUWorkload) ([]pricing.Machine, metricsapi.CPUMemory) {
	type place struct{ provider, region string }
	var requests metricsapi.CPUMemory
	places := map[place]bool{}
	for i := range c.s.Nodes {
		n := &c.s.Nodes[i]
		for _, p := range n.Pods {
			if p.GPUs <= 0 || p.Workload != w.GPUWorkloadRef {
				continue
			}
			requests.CPUCores = max(requests.CPUCores, p.Requests.CPUCores)
			requests.MemoryBytes = max(requests.MemoryBytes, p.Requests.MemoryBytes)
			provider, region := c.prices.Place(n)
			places[place{provider, region}] = true
		}
	}
	if c.opts.GPU.Prices == nil || requests.CPUCores <= 0 || requests.MemoryBytes <= 0 {
		return nil, metricsapi.CPUMemory{}
	}
	if len(places) > 1 {
		return nil, requests
	}
	for p := range places {
		return pricing.Machines(p.provider, p.region), requests
	}
	return nil, metricsapi.CPUMemory{}
}

// assess adds the nodes, workloads and totals to the report.
func (c *gpuCluster) assess() {
	c.result = gpu.Assess(c.s, c.recs, c.prices)
	c.nodes = make(map[metricsapi.GPUNodeRef]*metricsapi.GPUNode, len(c.s.Nodes))
	for i := range c.s.Nodes {
		c.nodes[c.s.Nodes[i].GPUNodeRef] = &c.s.Nodes[i]
	}

	total := func(currency string) *GPUAmount {
		if c.amounts[currency] == nil {
			c.amounts[currency] = &GPUAmount{Currency: currency}
		}
		return c.amounts[currency]
	}
	for currency, v := range c.result.PerMonth {
		total(currency).PerMonth += v
	}
	for currency, v := range c.result.LowConfidence {
		total(currency).LowConfidencePerMonth += v
	}
	c.report.Efficiency.GPUHoursPerMonth += c.result.GPUHoursPerMonth
	c.report.Efficiency.LowConfidenceGPUHoursPerMonth += c.result.LowConfidenceGPUHours

	c.addNodes()
	for i := range c.listed {
		c.report.Workloads = append(c.report.Workloads, c.workload(i))
	}
}

// addNodes adds the nodes on which a listed workload has GPUs.
func (c *gpuCluster) addNodes() {
	listed := map[metricsapi.GPUWorkloadRef]bool{}
	for _, w := range c.listed {
		listed[w.GPUWorkloadRef] = true
	}
	emptied := c.emptiedPools()
	for i := range c.result.Nodes {
		r := &c.result.Nodes[i]
		n := c.nodes[r.Node]
		if len(r.Workloads) == 0 && !slices.ContainsFunc(n.Pods, func(p metricsapi.NodePod) bool { return p.GPUs > 0 && listed[p.Workload] }) {
			continue
		}
		switch r.Outcome {
		case gpu.OutcomeFreed:
			c.report.Savings.NodesFreed++
		case gpu.OutcomeSmaller:
			c.report.Savings.NodesSmaller++
		}
		c.report.Nodes = append(c.report.Nodes, c.node(r, n, emptied))
	}
}

// emptiedPools are the pools of which every GPU node becomes free.
func (c *gpuCluster) emptiedPools() map[string]bool {
	out := map[string]bool{}
	for i := range c.result.Nodes {
		if pool := c.nodes[c.result.Nodes[i].Node].NodePool; pool != "" {
			empty, seen := out[pool]
			out[pool] = (empty || !seen) && c.result.Nodes[i].Outcome == gpu.OutcomeFreed
		}
	}
	return out
}

func (c *gpuCluster) node(r *gpu.NodeResult, n *metricsapi.GPUNode, emptied map[string]bool) GPUNode {
	out := GPUNode{
		Cluster: n.Cluster, Name: n.Name, NodePool: n.NodePool, Model: n.Model, GPUs: n.GPUs, Machine: n.InstanceType,
		Outcome: r.Outcome, BlockedBy: []GPUMessage{}, Notes: []string{},
	}
	if r.Price != nil {
		out.PriceBasis = r.Price.Basis
		out.Machine = cmp.Or(out.Machine, r.Price.Machine.Type)
	}
	if r.Target != nil {
		out.Target = &GPUMachine{Machine: r.Target.Type, Model: modelName(r.Target.Model), GPUs: r.Target.GPUs}
		out.TargetCount = r.Count
	}
	if r.PerMonth > 0 {
		out.PerMonth, out.Currency = &r.PerMonth, r.Currency
	}
	if r.Outcome == gpu.OutcomeFreed && emptied[n.NodePool] {
		out.Notes = append(out.Notes, "This leaves no GPU node in node pool "+n.NodePool+"; check the minimum size of the pool.")
	}
	if r.Outcome != gpu.OutcomeStays || len(r.Workloads) == 0 {
		return out
	}
	blocked := r.Blocked
	switch {
	case c.moneyless():
		blocked = []string{GPUBlockedIncomplete}
	case len(blocked) == 0:
		blocked = []string{GPUBlockedStillNeeded}
	}
	for _, code := range blocked {
		out.BlockedBy = append(out.BlockedBy, GPUMessage{Code: code, Message: gpuBlockedTexts[code]})
	}
	return out
}

// moneylessProblems are those with which gpu.Assess gives no amounts.
var moneylessProblems = []metricsapi.GPUProblemCode{
	metricsapi.GPUProblemNoNodes, metricsapi.GPUProblemNoRequests,
	metricsapi.GPUProblemMixedClusters, metricsapi.GPUProblemUnmatchedGPUs,
}

func (c *gpuCluster) moneyless() bool { return slices.ContainsFunc(moneylessProblems, c.s.Has) }

func (c *gpuCluster) workload(i int) GPUWorkload {
	w, rec := c.listed[i], &c.recs[i]
	out := GPUWorkload{
		Cluster: w.Cluster, Namespace: w.Namespace, Kind: w.Kind, Name: w.Name,
		Containers: append([]string{}, w.Containers...), Resource: w.Resource, GPUsPerPod: w.PerPod,
		Pods: w.Running, PendingPods: w.Pending, Models: []string{}, Usage: w.Usage,
		Recommendation: gpuRecommendation(w, rec), Nodes: []string{}, Together: []GPUWorkloadRef{},
	}
	if w.Usage != nil {
		out.Models = append(out.Models, w.Usage.Models...)
	}
	if rec.Kind == gpu.KindFits && rec.Reason == "" && c.notCompared[i] && w.PerPod == 1 {
		out.Recommendation.Notes = append(out.Recommendation.Notes,
			"Smaller GPUs were not looked at, because the prices or the CPU and memory requests of its pods are not known.")
	}

	savings := &c.result.Savings
	if out.lowConfidence() {
		savings = &c.result.WithLow
	}
	j := slices.IndexFunc(savings.Workloads, func(r gpu.WorkloadResult) bool { return r.Workload == w.GPUWorkloadRef })
	if j < 0 {
		return out
	}
	part := &savings.Workloads[j]
	out.GPUHoursPerMonth = part.GPUHoursPerMonth
	if part.PerMonth <= 0 {
		return out
	}
	currencies, together := map[string]bool{}, map[metricsapi.GPUWorkloadRef]bool{}
	for k := range savings.Nodes {
		n := &savings.Nodes[k]
		if !slices.Contains(part.Nodes, n.Node) {
			continue
		}
		out.Nodes = append(out.Nodes, n.Node.Name)
		currencies[n.Currency] = true
		for _, other := range n.Workloads {
			if other != w.GPUWorkloadRef {
				together[other] = true
			}
		}
	}
	for ref := range together {
		out.Together = append(out.Together, GPUWorkloadRef{Namespace: ref.Namespace, Kind: ref.Kind, Name: ref.Name})
	}
	slices.SortFunc(out.Together, func(a, b GPUWorkloadRef) int { return strings.Compare(a.id(), b.id()) })
	slices.Sort(out.Nodes)
	if len(currencies) > 1 {
		out.Recommendation.Notes = append(out.Recommendation.Notes,
			"Its nodes have prices in different currencies, so there is only an amount for each node.")
		return out
	}
	out.PerMonth, out.Currency = &part.PerMonth, part.Currency
	return out
}

func (r GPUWorkloadRef) id() string { return workloadID(r.Namespace, r.Kind, r.Name, "") }

func gpuRecommendation(w *metricsapi.GPUWorkload, r *gpu.Recommendation) GPURecommendation {
	out := GPURecommendation{
		Kind: r.Kind, Reason: r.Reason, Message: gpuRecommendationText(w, r), GPUsPerPod: r.PerPod, Model: r.Model,
		MIGProfile: r.MIGProfile, PodsPerGPU: r.PodsPerGPU, Confidence: r.Confidence, Notes: append([]string{}, r.Notes...),
	}
	for i := range r.Alternatives {
		out.Alternatives = append(out.Alternatives, gpuRecommendation(w, &r.Alternatives[i]))
	}
	return out
}

// machines tells where the machine types of the nodes come from.
func (c *gpuCluster) machines() string {
	switch {
	case len(c.s.Nodes) == 0:
		return MachinesUnknown
	case needsMachines(c.s):
		if slices.ContainsFunc(c.result.Nodes, func(r gpu.NodeResult) bool { return r.Price != nil && r.Price.Basis == pricing.BasisEstimated }) {
			return MachinesEstimated
		}
		return MachinesUnknown
	case c.fromAPI:
		return MachinesFromAPI
	}
	return MachinesFromLabels
}

func (c *gpuCluster) warnings() []GPUMessage {
	out := []GPUMessage{}
	for _, p := range c.s.Problems {
		if m, ok := gpuProblemMessage(p, c.opts.GPU.ClusterLabel, c.s.Cluster); ok {
			out = append(out, m)
		}
	}
	if c.opts.GPU.Prices == nil || c.moneyless() {
		return out
	}
	prices := map[metricsapi.GPUNodeRef]*pricing.NodePrice{}
	var unpriced []string
	for i := range c.result.Nodes {
		r := &c.result.Nodes[i]
		prices[r.Node] = r.Price
		if r.Price == nil && len(r.Workloads) > 0 && c.nodes[r.Node].InstanceType != "" {
			unpriced = append(unpriced, r.Node.Name)
		}
	}
	out = append(out, machineWarnings(c.s, prices)...)
	if len(unpriced) > 0 {
		slices.Sort(unpriced)
		out = append(out, gpuMessage(GPUWarnUnpricedNodes,
			"There is no price for %s, so their savings are only shown as GPU hours. "+
				"Prices for GPU models can be set in spec.pricing.gpus of the Atelier.", someOf(unpriced)))
	}
	return out
}

// finish sums up and sorts.
func (b *gpuReportBuilder) finish(unlabelled []string) {
	r := b.report
	r.Efficiency.GPUs = r.Efficiency.GPUHoursPerMonth / pricing.HoursPerMonth
	r.Savings.Amounts = []GPUAmount{}
	for _, currency := range slices.Sorted(maps.Keys(b.amounts)) {
		r.Savings.Amounts = append(r.Savings.Amounts, *b.amounts[currency])
	}
	if len(unlabelled) > 0 {
		r.Warnings = append(r.Warnings, gpuMessage(GPUWarnUnlabelled, "Series without the cluster label %s are ignored: %s.",
			b.opts.GPU.ClusterLabel, strings.Join(unlabelled, ", ")))
	}
	if b.opts.GPU.Prices == nil && len(r.Workloads) > 0 {
		r.Warnings = append(r.Warnings, gpuMessage(GPUWarnNoPricing,
			"There are no amounts, only GPU hours, because no prices are configured. Set spec.pricing in the Atelier."))
	}
	for _, note := range b.opts.GPU.PriceNotes {
		r.Warnings = append(r.Warnings, GPUMessage{Code: GPUWarnPrices, Message: note + "."})
	}

	slices.SortStableFunc(r.Nodes, func(x, y GPUNode) int {
		return cmp.Or(cmp.Compare(value(y.PerMonth), value(x.PerMonth)), strings.Compare(x.Cluster, y.Cluster), strings.Compare(x.Name, y.Name))
	})
	slices.SortStableFunc(r.Workloads, func(x, y GPUWorkload) int {
		return cmp.Or(
			cmp.Compare(x.rank(), y.rank()), cmp.Compare(value(y.PerMonth), value(x.PerMonth)),
			cmp.Compare(y.GPUHoursPerMonth, x.GPUHoursPerMonth),
			strings.Compare(x.Cluster, y.Cluster), strings.Compare(x.id(), y.id()),
		)
	})
}

func value(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func (w *GPUWorkload) id() string { return workloadID(w.Namespace, w.Kind, w.Name, "") }

// rank sorts what counts first, then low confidence, then what needs no change.
func (w *GPUWorkload) rank() int {
	switch {
	case w.Recommendation.Confidence == nil:
		return 2
	case w.lowConfidence():
		return 1
	}
	return 0
}

func (w *GPUWorkload) lowConfidence() bool {
	c := w.Recommendation.Confidence
	return c != nil && c.Level == autoscalingv1alpha1.ConfidenceLow
}
