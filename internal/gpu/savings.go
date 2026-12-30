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

package gpu

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"strings"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/pricing"
)

const (
	// roomShare is the part of the free room of a node that other pods may
	// take, because the scheduler doesn't always pack pods that tightly.
	roomShare = 0.9
	// machineMemory is the part of the nominal memory a machine reports.
	machineMemory = 0.95
)

// Outcome is what happens to a node once the recommendations are applied.
type Outcome string

const (
	// OutcomeFreed: no pod needs a GPU there, and all others have room elsewhere.
	OutcomeFreed Outcome = "freed"
	// OutcomeSmaller: what stays fits on one or more machines of one type that
	// cost at least 20% less in total.
	OutcomeSmaller Outcome = "smaller"
	// OutcomeStays: the node is still needed, so the bill doesn't change.
	OutcomeStays Outcome = "stays"
)

// Values of NodeResult.Blocked: why the node stays whatever is recommended.
const (
	BlockedUnclaimed       = "unclaimedGPU"
	BlockedNoController    = "podWithoutController"
	BlockedJob             = "job"
	BlockedHolder          = "usedInWindow"
	BlockedUnknownCapacity = "unknownCapacity"
	BlockedNoRoom          = "noRoomForOtherPods"
	// BlockedWaiting: a pod that is on none of the nodes needs a GPU, and would
	// take the free one.
	BlockedWaiting = "podsWaiting"
)

// Prices are what the nodes of a snapshot are priced with.
type Prices struct {
	// Own are the prices of spec.pricing.gpus.
	Own pricing.GPUPrices
	// Unit returns the CPU and memory prices for nodes with an own price; nil
	// when there are none.
	Unit func(provider, region string) pricing.Prices
	// Provider and Region are those of spec.pricing. They are used for nodes
	// that don't tell theirs.
	Provider, Region string
}

// NodeResult is the outcome for one node.
type NodeResult struct {
	Node    metrics.GPUNodeRef
	Outcome Outcome
	// Price is that of the node now; nil when it is unknown.
	Price *pricing.NodePrice
	// Target and Count are the machines that replace a node with
	// OutcomeSmaller, and TargetPrice the price of one.
	Target      *pricing.Machine
	TargetPrice *pricing.NodePrice
	Count       int
	// PerMonth is how much less the node costs; zero when it stays, or when its
	// price is unknown. Currency is empty when only own prices were used.
	PerMonth float64
	Currency string
	// Blocked names what keeps the node, sorted.
	Blocked []string
	// Workloads are those whose recommendations change the node. All of them
	// must be applied to get PerMonth.
	Workloads []metrics.GPUWorkloadRef
}

// WorkloadResult is the part of one workload.
type WorkloadResult struct {
	Workload metrics.GPUWorkloadRef
	// PerMonth is its part of the amounts of the nodes, by the GPUs it frees or
	// shrinks there.
	PerMonth float64
	Currency string
	// GPUHoursPerMonth become free on nodes that have no amount. That doesn't
	// lower the bill.
	GPUHoursPerMonth float64
	// Nodes are those it has a part of the amount of.
	Nodes []metrics.GPUNodeRef
}

// Savings is what the recommendations change together.
type Savings struct {
	Nodes     []NodeResult
	Workloads []WorkloadResult
	// PerMonth has the total by currency.
	PerMonth         map[string]float64
	GPUHoursPerMonth float64
}

// Assessment is the result for one cluster.
type Assessment struct {
	// Savings are those of recommendations with high and medium confidence.
	Savings
	// WithLow are the savings when those with low confidence are applied too.
	WithLow Savings
	// LowConfidence is how much WithLow is more, by currency, and never below
	// zero.
	LowConfidence         map[string]float64
	LowConfidenceGPUHours float64
}

// Assess applies the recommendations to the nodes of one snapshot. Only a node
// that is freed or replaced has an amount of money. Everything else is given in
// GPU hours.
func Assess(s *metrics.GPUSnapshot, recs []Recommendation, p Prices) Assessment {
	out := Assessment{
		Savings: assess(s, recs, p, false),
		WithLow: assess(s, recs, p, true),
	}
	for currency, total := range out.WithLow.PerMonth {
		if more := total - out.PerMonth[currency]; more > 0 {
			if out.LowConfidence == nil {
				out.LowConfidence = map[string]float64{}
			}
			out.LowConfidence[currency] = more
		}
	}
	out.LowConfidenceGPUHours = max(out.WithLow.GPUHoursPerMonth-out.GPUHoursPerMonth, 0)
	return out
}

// unit is what one GPU pod, or several that share a GPU, need afterwards. It
// can't be divided over machines.
type unit struct {
	name     string
	gpus     int32
	requests metrics.CPUMemory
	// models are the GPU models it can run on; empty for pods without GPUs.
	models []string
}

// nodeState is a node while the recommendations are applied.
type nodeState struct {
	node *metrics.GPUNode
	// staying need a GPU afterwards, other are the pods without GPUs that would
	// have to move, and perNode is what runs on every node.
	staying []unit
	other   []unit
	perNode metrics.CPUMemory
	blocked []string
	// change is the number of GPUs each workload frees or shrinks, and freed
	// how many of them become free.
	change, freed map[metrics.GPUWorkloadRef]float64
}

type assessment struct {
	s         *metrics.GPUSnapshot
	prices    Prices
	workloads map[metrics.GPUWorkloadRef]*metrics.GPUWorkload
	// applied are the recommendations that change what pods need.
	applied map[metrics.GPUWorkloadRef]*Recommendation
	nodes   []*nodeState
	// waiting is the smallest number of GPUs that a pod on none of the nodes
	// needs; zero when there is no such pod.
	waiting int32
}

func assess(s *metrics.GPUSnapshot, recs []Recommendation, p Prices, low bool) Savings {
	a := assessment{
		s: s, prices: p,
		workloads: map[metrics.GPUWorkloadRef]*metrics.GPUWorkload{},
		applied:   map[metrics.GPUWorkloadRef]*Recommendation{},
	}
	for i := range s.Workloads {
		a.workloads[s.Workloads[i].GPUWorkloadRef] = &s.Workloads[i]
	}
	var hours []*Recommendation
	for i := range recs {
		r := &recs[i]
		w := a.workloads[r.Workload]
		if w == nil || r.Confidence == nil || r.Confidence.Level == autoscalingv1alpha1.ConfidenceLow && !low {
			continue
		}
		if w.Completes || r.Kind == KindMostlyIdle {
			hours = append(hours, r)
			continue
		}
		switch r.Kind {
		case KindIdle, KindFewerGPUs, KindSmallerGPU, KindMIG, KindTimeSlicing:
			a.applied[r.Workload] = r
		}
	}
	for i := range s.Nodes {
		a.nodes = append(a.nodes, a.apply(&s.Nodes[i]))
	}
	a.share()
	a.findWaiting()

	return a.outcomes(hours)
}

// findWaiting looks for pods that are pending without a node, or running on a
// node that is not in the snapshot.
func (a *assessment) findWaiting() {
	placed := map[metrics.GPUWorkloadRef]int32{}
	for i := range a.s.Nodes {
		for _, p := range a.s.Nodes[i].Pods {
			if p.GPUs > 0 {
				placed[p.Workload]++
			}
		}
	}
	for ref, w := range a.workloads {
		if r := a.applied[ref]; r != nil && r.Kind == KindIdle || w.Running+w.Pending <= placed[ref] {
			continue
		}
		if perPod := max(w.PerPod, 1); a.waiting == 0 || perPod < a.waiting {
			a.waiting = perPod
		}
	}
}

// moneyless tells whether it is unknown what runs on the nodes, so that nobody
// can say that one isn't needed any more.
func (a *assessment) moneyless() bool {
	return slices.ContainsFunc([]metrics.GPUProblemCode{
		metrics.GPUProblemNoNodes, metrics.GPUProblemNoRequests, metrics.GPUProblemMixedClusters, metrics.GPUProblemUnmatchedGPUs,
	}, a.s.Has)
}

// sharing returns the number of pods per GPU when the pods of a workload move
// together, and zero otherwise.
func (a *assessment) sharing(ref metrics.GPUWorkloadRef) int32 {
	r := a.applied[ref]
	if r == nil || r.Kind != KindTimeSlicing && r.Kind != KindMIG || onMIG(a.workloads[ref]) {
		return 0
	}
	return r.PodsPerGPU
}

// block notes something that keeps the node.
func (st *nodeState) block(code string) {
	if !slices.Contains(st.blocked, code) {
		st.blocked = append(st.blocked, code)
	}
}

// apply sorts the pods of a node by what they need afterwards.
func (a *assessment) apply(n *metrics.GPUNode) *nodeState {
	st := &nodeState{node: n, change: map[metrics.GPUWorkloadRef]float64{}, freed: map[metrics.GPUWorkloadRef]float64{}}
	if n.UnclaimedBusy {
		st.block(BlockedUnclaimed)
	}
	if n.GPUs <= 0 || !known(n.Capacity) || !known(n.Allocatable) {
		st.block(BlockedUnknownCapacity)
	}
	here := map[metrics.GPUWorkloadRef]bool{}
	for i := range n.Pods {
		p := &n.Pods[i]
		if p.GPUs > 0 {
			here[p.Workload] = true
		}
		stays := true
		switch {
		case p.GPUs > 0:
			stays = a.applyGPUPod(st, p)
		case p.PerNode:
			st.perNode = plus(st.perNode, p.Requests)
			stays = false
		default:
			st.other = append(st.other, unit{name: p.Name, requests: p.Requests})
		}
		if stays && !p.PerNode && (p.Workload.Kind == "Pod" || p.Workload.Kind == "") {
			st.block(BlockedNoController)
		}
	}
	for _, ref := range n.Holders {
		if here[ref] {
			continue
		}
		if r := a.applied[ref]; r != nil && (r.Kind == KindIdle || a.sharing(ref) > 0) {
			continue
		}
		if w := a.workloads[ref]; w != nil && w.Completes {
			st.block(BlockedJob)
		} else {
			st.block(BlockedHolder)
		}
	}
	return st
}

// applyGPUPod applies the recommendation for a pod with GPUs. It returns false
// when the pod is gone afterwards, or still has to be placed by share.
func (a *assessment) applyGPUPod(st *nodeState, p *metrics.NodePod) bool {
	r, w := a.applied[p.Workload], a.workloads[p.Workload]
	switch {
	case r != nil && r.Kind == KindIdle:
		st.change[p.Workload] += float64(p.GPUs)
		st.freed[p.Workload] += float64(p.GPUs)
		return false
	case w == nil || p.PerNode:
		// The GPU pod of a DaemonSet is there because of the node, but it uses
		// the GPU.
		st.block(BlockedHolder)
	case w.Completes:
		st.block(BlockedJob)
	case a.sharing(p.Workload) > 0:
		return false
	}
	u := unit{name: p.Name, gpus: p.GPUs, requests: p.Requests, models: []string{ModelKey(st.node.Model)}}
	if r != nil && !p.PerNode {
		st.shrink(p, r, &u)
	}
	st.staying = append(st.staying, u)
	return true
}

// shrink applies a recommendation for fewer or smaller GPUs to a pod.
func (st *nodeState) shrink(p *metrics.NodePod, r *Recommendation, u *unit) {
	switch r.Kind {
	case KindFewerGPUs:
		if r.PerPod >= 1 && r.PerPod < p.GPUs {
			u.gpus = r.PerPod
			st.change[p.Workload] += float64(p.GPUs - r.PerPod)
			st.freed[p.Workload] += float64(p.GPUs - r.PerPod)
		}
	case KindSmallerGPU:
		u.models = append(u.models, r.Model)
		st.change[p.Workload] += float64(p.GPUs)
	}
}

// share moves the pods of workloads that can share GPUs together, onto GPUs
// they already have: first on nodes that stay anyway, then on those where they
// have most.
func (a *assessment) share() {
	refs := slices.SortedFunc(maps.Keys(a.applied), compareRefs)
	for _, ref := range refs {
		if perGPU := a.sharing(ref); perGPU > 0 {
			a.shareGPUs(ref, perGPU)
		}
	}
}

func (a *assessment) shareGPUs(ref metrics.GPUWorkloadRef, perGPU int32) {
	pods := map[*nodeState][]metrics.NodePod{}
	var all []metrics.NodePod
	var candidates []*nodeState
	for _, st := range a.nodes {
		for _, p := range st.node.Pods {
			if p.Workload == ref && p.GPUs > 0 && !p.PerNode {
				pods[st] = append(pods[st], p)
				all = append(all, p)
			}
		}
		if len(pods[st]) > 0 {
			candidates = append(candidates, st)
		}
	}
	stays := func(st *nodeState) int {
		if len(st.staying) > 0 || len(st.blocked) > 0 {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(candidates, func(x, y *nodeState) int {
		return cmp.Or(cmp.Compare(stays(x), stays(y)), cmp.Compare(len(pods[y]), len(pods[x])), strings.Compare(x.node.Name, y.node.Name))
	})
	largest := metrics.CPUMemory{}
	for _, p := range all {
		largest.CPUCores = max(largest.CPUCores, p.Requests.CPUCores)
		largest.MemoryBytes = max(largest.MemoryBytes, p.Requests.MemoryBytes)
	}

	placed := map[*nodeState]int32{}
	left := int32(len(all))
	for _, st := range candidates {
		free := st.free()
		for limit := perGPU * int32(len(pods[st])); left > 0 && placed[st] < limit && holds(free, largest); left-- {
			free = minus(free, largest)
			placed[st]++
		}
	}
	for _, st := range candidates {
		had := int32(len(pods[st]))
		if left > 0 {
			// Some pods have no room, so none is moved.
			for _, p := range pods[st] {
				st.staying = append(st.staying, unit{name: p.Name, gpus: p.GPUs, requests: p.Requests, models: []string{ModelKey(st.node.Model)}})
			}
			continue
		}
		for n := placed[st]; n > 0; n -= perGPU {
			together := min(n, perGPU)
			st.staying = append(st.staying, unit{
				name: ref.Name, gpus: 1, models: []string{ModelKey(st.node.Model)},
				requests: metrics.CPUMemory{
					CPUCores:    float64(together) * largest.CPUCores,
					MemoryBytes: int64(together) * largest.MemoryBytes,
				},
			})
		}
		if fewer := had - gpusFor(placed[st], perGPU); fewer > 0 {
			st.change[ref] += float64(fewer)
			st.freed[ref] += float64(fewer)
		}
	}
}

// free is the CPU and memory pods could still request on the node.
func (st *nodeState) free() metrics.CPUMemory {
	free := minus(st.node.Allocatable, st.perNode)
	for _, u := range slices.Concat(st.staying, st.other) {
		free = minus(free, u.requests)
	}
	return free
}

// outcomes decides about every node, the most expensive first, because freed
// nodes compete for the room on others.
func (a *assessment) outcomes(hours []*Recommendation) Savings {
	out := Savings{}
	type priced struct {
		st    *nodeState
		price *pricing.NodePrice
	}
	list := make([]priced, 0, len(a.nodes))
	for _, st := range a.nodes {
		list = append(list, priced{st, a.price(st.node)})
	}
	perHour := func(p priced) float64 {
		if p.price == nil {
			return 0
		}
		return p.price.PerHour
	}
	slices.SortStableFunc(list, func(x, y priced) int {
		return cmp.Or(cmp.Compare(perHour(y), perHour(x)), strings.Compare(x.st.node.Name, y.st.node.Name))
	})
	room := slices.Clone(a.s.Room)
	for i := range room {
		room[i].Free.CPUCores *= roomShare
		room[i].Free.MemoryBytes = int64(roomShare * float64(room[i].Free.MemoryBytes))
	}

	byWorkload := map[metrics.GPUWorkloadRef]*WorkloadResult{}
	for _, p := range list {
		r := NodeResult{Node: p.st.node.GPUNodeRef, Outcome: OutcomeStays, Price: p.price}
		if len(p.st.change) > 0 && !a.moneyless() {
			room = a.decide(p.st, &r, room)
		}
		slices.Sort(p.st.blocked)
		r.Blocked = p.st.blocked
		r.Workloads = slices.SortedFunc(maps.Keys(p.st.change), compareRefs)
		out.Nodes = append(out.Nodes, r)
		a.split(p.st, &r, byWorkload)
		if r.PerMonth > 0 {
			if out.PerMonth == nil {
				out.PerMonth = map[string]float64{}
			}
			out.PerMonth[r.Currency] += r.PerMonth
		}
	}
	for _, r := range hours {
		result(byWorkload, r.Workload).GPUHoursPerMonth += a.idleHours(r, out.Nodes)
	}
	if a.s.Has(metrics.GPUProblemNoNodes) {
		for ref, r := range a.applied {
			if byWorkload[ref] == nil {
				result(byWorkload, ref).GPUHoursPerMonth += a.hoursWithoutNodes(r)
			}
		}
	}
	for _, ref := range slices.SortedFunc(maps.Keys(byWorkload), compareRefs) {
		if w := byWorkload[ref]; w.PerMonth > 0 || w.GPUHoursPerMonth > 0 {
			out.Workloads = append(out.Workloads, *w)
			out.GPUHoursPerMonth += w.GPUHoursPerMonth
		}
	}
	return out
}

// Place returns the provider and region of a node. The region of spec.pricing
// is only used for a node of the same provider.
func (p *Prices) Place(n *metrics.GPUNode) (string, string) {
	provider, region := cmp.Or(n.Provider, p.Provider), n.Region
	if region == "" && strings.EqualFold(provider, p.Provider) {
		region = p.Region
	}
	return provider, region
}

func (p *Prices) node(n pricing.Node) (pricing.NodePrice, bool) {
	var unit pricing.Prices
	if p.Unit != nil {
		unit = p.Unit(n.Provider, n.Region)
	}
	return pricing.PriceNode(n, p.Own, unit)
}

// price is that of the node now; nil when it is unknown.
func (a *assessment) price(n *metrics.GPUNode) *pricing.NodePrice {
	provider, region := a.prices.Place(n)
	price, ok := a.prices.node(pricing.Node{
		Provider: provider, Region: region, InstanceType: n.InstanceType, Model: ModelKey(n.Model), GPUs: n.GPUs,
		VCPU: n.Capacity.CPUCores, MemoryGiB: float64(n.Capacity.MemoryBytes) / bytesPerGiB,
	})
	if !ok {
		return nil
	}
	return &price
}

// decide sets the outcome of a node that changes, and returns the room that is
// left on other nodes.
func (a *assessment) decide(st *nodeState, r *NodeResult, room []metrics.NodeRoom) []metrics.NodeRoom {
	if a.waiting > 0 && a.waiting <= st.node.GPUs {
		st.block(BlockedWaiting)
	}
	if len(st.blocked) > 0 {
		return room
	}
	if len(st.staying) > 0 {
		a.replace(st, r)
		return room
	}
	left, ok := move(st.other, room)
	if !ok {
		st.block(BlockedNoRoom)
		return room
	}
	r.Outcome = OutcomeFreed
	if r.Price != nil {
		r.PerMonth, r.Currency = r.Price.PerHour*pricing.HoursPerMonth, r.Price.Currency
	}
	return left
}

// move puts pods into the free room of other nodes.
func move(pods []unit, room []metrics.NodeRoom) ([]metrics.NodeRoom, bool) {
	room = slices.Clone(room)
	for _, u := range largestFirst(pods) {
		i := slices.IndexFunc(room, func(n metrics.NodeRoom) bool { return holds(n.Free, u.requests) })
		if i < 0 {
			return nil, false
		}
		room[i].Free = minus(room[i].Free, u.requests)
	}
	return room, true
}

func largestFirst(units []unit) []unit {
	return slices.SortedStableFunc(slices.Values(units), func(x, y unit) int {
		return cmp.Or(
			cmp.Compare(y.gpus, x.gpus), cmp.Compare(y.requests.MemoryBytes, x.requests.MemoryBytes),
			cmp.Compare(y.requests.CPUCores, x.requests.CPUCores), strings.Compare(x.name, y.name),
		)
	})
}

// replace looks for the cheapest machines of one type that can take the place
// of the node.
func (a *assessment) replace(st *nodeState, r *NodeResult) {
	n := st.node
	// The devices of a shared or split GPU are no whole GPUs.
	if r.Price == nil || n.Shared || n.MIG {
		return
	}
	// Every new machine reserves CPU and memory for the system too.
	reserved := plus(st.perNode, metrics.CPUMemory{
		CPUCores:    max(n.Capacity.CPUCores-n.Allocatable.CPUCores, 0),
		MemoryBytes: max(n.Capacity.MemoryBytes-n.Allocatable.MemoryBytes, 0),
	})
	units := largestFirst(slices.Concat(st.staying, st.other))
	provider, region := a.prices.Place(n)
	best := maxPriceShare * r.Price.PerHour
	for _, m := range pricing.Machines(provider, region) {
		price, ok := a.prices.node(pricing.Node{
			Provider: m.Provider, Region: m.Region, InstanceType: m.Type, Model: m.Model, GPUs: m.GPUs, VCPU: m.VCPU, MemoryGiB: m.MemoryGiB,
		})
		// An own price and a list price can't be compared.
		if !ok || (price.Basis == pricing.BasisOwn) != (r.Price.Basis == pricing.BasisOwn) || price.Currency != r.Price.Currency {
			continue
		}
		count := pack(units, &m, reserved)
		total := float64(count) * price.PerHour
		if count == 0 || total > best || total == best && r.Target != nil && count >= r.Count {
			continue
		}
		best = total
		r.Target, r.TargetPrice, r.Count = &m, &price, count
	}
	if r.Target != nil {
		r.Outcome = OutcomeSmaller
		r.PerMonth, r.Currency = (r.Price.PerHour-best)*pricing.HoursPerMonth, r.Price.Currency
	}
}

// pack returns how many machines the pods need, or zero when one doesn't fit
// even on an empty machine.
func pack(units []unit, m *pricing.Machine, reserved metrics.CPUMemory) int {
	type machine struct {
		gpus int32
		free metrics.CPUMemory
	}
	empty := machine{m.GPUs, minus(metrics.CPUMemory{
		CPUCores: m.VCPU, MemoryBytes: int64(machineMemory * m.MemoryGiB * bytesPerGiB),
	}, reserved)}
	var used []machine
	for _, u := range units {
		if u.gpus > 0 && !slices.Contains(u.models, m.Model) {
			return 0
		}
		fits := func(x machine) bool { return x.gpus >= u.gpus && holds(x.free, u.requests) }
		i := slices.IndexFunc(used, fits)
		if i < 0 {
			if !fits(empty) {
				return 0
			}
			used = append(used, empty)
			i = len(used) - 1
		}
		used[i].gpus -= u.gpus
		used[i].free = minus(used[i].free, u.requests)
	}
	return len(used)
}

func result(all map[metrics.GPUWorkloadRef]*WorkloadResult, ref metrics.GPUWorkloadRef) *WorkloadResult {
	if all[ref] == nil {
		all[ref] = &WorkloadResult{Workload: ref}
	}
	return all[ref]
}

// split divides the amount of a node over the workloads that change it, or
// gives them the GPU hours that become free.
func (a *assessment) split(st *nodeState, r *NodeResult, all map[metrics.GPUWorkloadRef]*WorkloadResult) {
	var total float64
	for _, gpus := range st.change {
		total += gpus
	}
	for ref, gpus := range st.change {
		w := result(all, ref)
		if r.PerMonth <= 0 {
			w.GPUHoursPerMonth += st.freed[ref] * a.deviceShare(ref) * pricing.HoursPerMonth
			continue
		}
		w.PerMonth += r.PerMonth * gpus / total
		w.Currency = r.Currency
		w.Nodes = append(w.Nodes, r.Node)
	}
}

// deviceShare is the part of a GPU that one device of the workload is; zero
// when that is not known.
func (a *assessment) deviceShare(ref metrics.GPUWorkloadRef) float64 {
	w := a.workloads[ref]
	if !onMIG(w) {
		return 1
	}
	if w.Usage == nil || len(w.Usage.Models) != 1 || len(w.Usage.MIGProfiles) != 1 {
		return 0
	}
	model, _ := ModelOf(w.Usage.Models[0])
	profile, ok := model.profile(w.Usage.MIGProfiles[0])
	if !ok {
		return 0
	}
	return 1 / float64(profile.PerGPU)
}

// idleHours are the hours a month in which the GPUs of a job or of a mostly
// idle workload do nothing, or of which a job needs fewer. Those on a node with
// an amount are left out.
func (a *assessment) idleHours(r *Recommendation, nodes []NodeResult) float64 {
	w := a.workloads[r.Workload]
	if w.Usage == nil {
		return 0
	}
	idle := min(max(1-w.Usage.BusyShare, 0), 1)
	if !w.Completes {
		return a.heldGPUs(w, nodes) * idle * a.deviceShare(r.Workload) * pricing.HoursPerMonth
	}
	if a.s.WindowSeconds <= 0 {
		return 0
	}
	perMonth := w.Usage.GPUHours * a.deviceShare(r.Workload) * pricing.HoursPerMonth * 3600 / float64(a.s.WindowSeconds)
	switch {
	case r.Kind == KindIdle || r.Kind == KindMostlyIdle:
		return perMonth * idle
	case r.Kind == KindFewerGPUs && w.PerPod > r.PerPod:
		return perMonth * float64(w.PerPod-r.PerPod) / float64(w.PerPod)
	}
	return 0
}

// heldGPUs are the GPUs of the workload on nodes without an amount.
func (a *assessment) heldGPUs(w *metrics.GPUWorkload, nodes []NodeResult) float64 {
	if a.s.Has(metrics.GPUProblemNoNodes) {
		return float64(w.Running) * float64(w.PerPod)
	}
	var gpus int32
	for i := range a.s.Nodes {
		n := &a.s.Nodes[i]
		if slices.ContainsFunc(nodes, func(r NodeResult) bool { return r.Node == n.GPUNodeRef && r.PerMonth > 0 }) {
			continue
		}
		for _, p := range n.Pods {
			if p.Workload == w.GPUWorkloadRef {
				gpus += p.GPUs
			}
		}
	}
	return float64(gpus)
}

// hoursWithoutNodes are the GPU hours a recommendation frees when it is not
// known which nodes the pods are on.
func (a *assessment) hoursWithoutNodes(r *Recommendation) float64 {
	w := a.workloads[r.Workload]
	pods, freed := float64(w.Running), 0.0
	switch {
	case r.Kind == KindIdle:
		freed = pods * float64(w.PerPod)
	case r.Kind == KindFewerGPUs:
		freed = pods * float64(max(w.PerPod-r.PerPod, 0))
	case a.sharing(r.Workload) > 0:
		freed = pods - float64(gpusFor(w.Running, r.PodsPerGPU))
	}
	return freed * a.deviceShare(r.Workload) * pricing.HoursPerMonth
}

func known(c metrics.CPUMemory) bool {
	return c.CPUCores > 0 && !math.IsInf(c.CPUCores, 0) && c.MemoryBytes > 0
}

// holds allows for the rounding of sums of CPU requests.
func holds(free, need metrics.CPUMemory) bool {
	return need.CPUCores <= free.CPUCores+1e-9 && need.MemoryBytes <= free.MemoryBytes
}

func plus(a, b metrics.CPUMemory) metrics.CPUMemory {
	return metrics.CPUMemory{CPUCores: a.CPUCores + b.CPUCores, MemoryBytes: a.MemoryBytes + b.MemoryBytes}
}

func minus(a, b metrics.CPUMemory) metrics.CPUMemory {
	return metrics.CPUMemory{CPUCores: a.CPUCores - b.CPUCores, MemoryBytes: a.MemoryBytes - b.MemoryBytes}
}
