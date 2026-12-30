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

package apiv2

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/sartorproj/sartor/internal/opencost"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/server/auth"
)

const (
	bytesPerGiB = 1 << 30
	// topContainers is how many containers with the most CPU or memory are listed.
	topContainers = 10
)

var costWindow = regexp.MustCompile(`^([1-9][0-9]{0,4}[mhd]|today|yesterday|week|month|lastweek|lastmonth)$`)

// openCost returns the client of OpenCost for callers that may see all clusters.
func (h *handler) openCost(ctx context.Context) (*opencost.Client, error) {
	if auth.CallerOf(ctx).Clusters != nil {
		return nil, notForYou("the costs of OpenCost, which can be of any cluster")
	}
	atelier, err := h.Service.Atelier(ctx)
	if err != nil {
		return nil, err
	}
	client, err := h.Service.OpenCost(atelier)
	if err != nil {
		return nil, &auth.Problem{Status: http.StatusNotFound, Code: auth.CodeOpenCostNotFound, Detail: err.Error()}
	}
	return client, nil
}

// costSum adds up allocations.
type costSum struct {
	CostAmounts
	// used and usedCPU, usedMemory are the efficiencies times their cost.
	used, usedCPU, usedMemory float64
}

func (s *costSum) add(a *opencost.AllocationEntry) {
	cpu, memory := a.CPUCost+a.CPUCostAdjustment, a.RAMCost+a.RAMCostAdjustment
	s.Total += a.TotalCost
	s.CPU += cpu
	s.Memory += memory
	s.Gpu += a.GPUCost + a.GPUCostAdjustment
	s.Storage += a.PVCost + a.PVCostAdjustment
	s.Network += a.NetworkCost + a.NetworkCostAdjustment
	s.LoadBalancer += a.LoadBalancerCost + a.LoadBalancerCostAdjustment
	s.Shared += a.SharedCost
	s.External += a.ExternalCost
	s.CPUCores += a.CPUCores
	s.MemoryGiB += a.RAMBytes / bytesPerGiB
	s.usedCPU += a.CPUEfficiency * cpu
	s.usedMemory += a.RAMEfficiency * memory
	s.used += a.TotalEfficiency * (cpu + memory)
}

func (s *costSum) amounts() CostAmounts {
	out := s.CostAmounts
	ratio := func(used, cost float64) *float64 {
		if cost <= 0 {
			return nil
		}
		r := used / cost
		return &r
	}
	out.CPUEfficiency, out.MemoryEfficiency = ratio(s.usedCPU, s.CPU), ratio(s.usedMemory, s.Memory)
	out.Efficiency = ratio(s.used, s.CPU+s.Memory)
	return out
}

func (h *handler) GetCosts(ctx context.Context, r GetCostsRequestObject) (GetCostsResponseObject, error) {
	client, err := h.openCost(ctx)
	if err != nil {
		return nil, err
	}
	window := value(r.Params.Window, "7d")
	if !costWindow.MatchString(window) {
		return nil, invalid(fmt.Sprintf("window: %q is not one of its values", window))
	}
	byController := value(r.Params.GroupBy, Namespace) == Controller
	// Namespaces and controllers with the same name are different ones.
	aggregate := "cluster,namespace"
	if byController {
		aggregate = "cluster,namespace,controllerKind,controller"
	}
	resp, err := client.GetAllocations(ctx, opencost.AllocationRequest{Window: window, Aggregate: aggregate})
	if err != nil {
		return nil, fmt.Errorf("asking OpenCost: %w", err)
	}
	if len(resp.Data) > 1 {
		return nil, fmt.Errorf("OpenCost split the window into %d parts", len(resp.Data))
	}
	out := GetCosts200JSONResponse{Window: window, Items: []CostItem{}}
	namespaces := value(r.Params.Namespace, nil)
	var totals costSum
	for _, set := range resp.Data {
		for key, a := range set {
			if a == nil || (len(namespaces) > 0 && !slices.Contains(namespaces, a.Properties.Namespace)) {
				continue
			}
			p := a.Properties
			item := CostItem{OpenCostCluster: optional(p.Cluster), Namespace: optional(p.Namespace), Name: p.Namespace}
			if byController {
				item.Name, item.Kind = p.Controller, optional(p.ControllerKind)
			}
			if item.Name == "" {
				item.Name = key[strings.LastIndex(key, "/")+1:]
			}
			var sum costSum
			sum.add(a)
			totals.add(a)
			item.Costs = sum.amounts()
			out.Items = append(out.Items, item)
		}
	}
	out.Totals = totals.amounts()
	slices.SortFunc(out.Items, func(a, b CostItem) int {
		return cmp.Or(cmp.Compare(b.Costs.Total, a.Costs.Total),
			strings.Compare(value(a.OpenCostCluster, ""), value(b.OpenCostCluster, "")),
			strings.Compare(value(a.Namespace, ""), value(b.Namespace, "")),
			strings.Compare(a.Name, b.Name), strings.Compare(value(a.Kind, ""), value(b.Kind, "")))
	})
	return out, nil
}

func (h *handler) GetCurrentCosts(ctx context.Context, _ GetCurrentCostsRequestObject) (GetCurrentCostsResponseObject, error) {
	client, err := h.openCost(ctx)
	if err != nil {
		return nil, err
	}
	metrics, err := client.GetMetrics(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the metrics of OpenCost: %w", err)
	}
	return GetCurrentCosts200JSONResponse(currentCosts(metrics)), nil
}

// nodePrices are what one core, GiB or GPU of a node costs per hour.
type nodePrices struct{ cpu, memory, gpu, total float64 }

func currentCosts(m *opencost.MetricsResponse) CurrentCosts {
	prices := map[string]*nodePrices{}
	price := func(node string) *nodePrices {
		if prices[node] == nil {
			prices[node] = &nodePrices{}
		}
		return prices[node]
	}
	for _, c := range m.NodeCPUHourlyCosts {
		price(c.Node).cpu = c.Value
	}
	for _, c := range m.NodeRAMHourlyCosts {
		price(c.Node).memory = c.Value
	}
	for _, c := range m.NodeGPUHourlyCosts {
		price(c.Node).gpu = c.Value
	}
	for _, c := range m.NodeTotalHourlyCosts {
		price(c.Node).total = c.Value
	}
	for name := range m.Nodes {
		price(name)
	}
	gpus := map[string]float64{}
	for _, g := range m.NodeGPUCounts {
		gpus[g.Node] = float64(g.Count)
	}

	out := CurrentCosts{
		Nodes: []NodeCost{}, Namespaces: []NamespaceCost{},
		TopCPU: top(m.ContainerCPUAllocations, 1), TopMemory: top(m.ContainerMemoryAllocations, bytesPerGiB),
	}
	for name, p := range prices {
		node := NodeCost{Name: name}
		if n := m.Nodes[name]; n != nil {
			node.Capacity = ResourceAmounts{CPUCores: n.Capacity.CPUCores, MemoryGiB: n.Capacity.MemoryBytes / bytesPerGiB}
			out.Allocatable.CPUCores += n.Allocatable.CPUCores
			out.Allocatable.MemoryGiB += n.Allocatable.MemoryBytes / bytesPerGiB
		}
		node.Capacity.Gpus = optional(gpus[name])
		cpu, memory, gpu := p.cpu*node.Capacity.CPUCores, p.memory*node.Capacity.MemoryGiB, p.gpu*gpus[name]
		node.Hourly = cmp.Or(p.total, cpu+memory+gpu)
		out.Hourly.CPU += cpu
		out.Hourly.Memory += memory
		out.Hourly.Gpu += gpu
		out.Hourly.Total += node.Hourly
		addAmounts(&out.Capacity, node.Capacity)
		out.Nodes = append(out.Nodes, node)
	}
	slices.SortFunc(out.Nodes, func(a, b NodeCost) int {
		return cmp.Or(cmp.Compare(b.Hourly, a.Hourly), strings.Compare(a.Name, b.Name))
	})
	for _, v := range m.PVHourlyCosts {
		out.Hourly.Storage += v.HourlyCost
	}
	for _, l := range m.LoadBalancerCosts {
		out.Hourly.LoadBalancer += l.HourlyCost
	}
	out.Hourly.Management = m.ClusterManagementCost
	out.Hourly.Total += out.Hourly.Storage + out.Hourly.LoadBalancer + out.Hourly.Management
	out.PerMonth = out.Hourly.Total * pricing.HoursPerMonth

	namespaces := map[string]*NamespaceCost{}
	pods, containers := map[string]bool{}, map[string]bool{}
	each := func(list []opencost.ContainerAllocation, add func(*NamespaceCost, *nodePrices, float64)) {
		for _, a := range list {
			n := namespaces[a.Namespace]
			if n == nil {
				n = &NamespaceCost{Name: a.Namespace}
				namespaces[a.Namespace] = n
			}
			add(n, price(a.Node), a.Value)
			pod := a.Namespace + "/" + a.Pod
			pods[pod], containers[pod+"/"+a.Container] = true, true
		}
	}
	each(m.ContainerCPUAllocations, func(n *NamespaceCost, p *nodePrices, cores float64) {
		n.Allocated.CPUCores += cores
		n.Hourly += cores * p.cpu
	})
	each(m.ContainerMemoryAllocations, func(n *NamespaceCost, p *nodePrices, bytes float64) {
		n.Allocated.MemoryGiB += bytes / bytesPerGiB
		n.Hourly += bytes / bytesPerGiB * p.memory
	})
	each(m.ContainerGPUAllocations, func(n *NamespaceCost, p *nodePrices, count float64) {
		n.Allocated.Gpus = optional(value(n.Allocated.Gpus, 0) + count)
		n.Hourly += count * p.gpu
	})
	for _, name := range slices.Sorted(maps.Keys(namespaces)) {
		addAmounts(&out.Allocated, namespaces[name].Allocated)
		out.Namespaces = append(out.Namespaces, *namespaces[name])
	}
	slices.SortStableFunc(out.Namespaces, func(a, b NamespaceCost) int { return cmp.Compare(b.Hourly, a.Hourly) })
	out.Pods, out.Containers = len(pods), len(containers)
	return out
}

func addAmounts(to *ResourceAmounts, a ResourceAmounts) {
	to.CPUCores += a.CPUCores
	to.MemoryGiB += a.MemoryGiB
	to.Gpus = optional(value(to.Gpus, 0) + value(a.Gpus, 0))
}

// top returns the containers with the most of a resource, in units of unit.
func top(allocations []opencost.ContainerAllocation, unit float64) []ContainerAllocation {
	total := 0.0
	for _, a := range allocations {
		total += a.Value
	}
	sorted := slices.SortedFunc(slices.Values(allocations), func(a, b opencost.ContainerAllocation) int {
		return cmp.Or(cmp.Compare(b.Value, a.Value), strings.Compare(a.Namespace, b.Namespace),
			strings.Compare(a.Pod, b.Pod), strings.Compare(a.Container, b.Container))
	})
	out := make([]ContainerAllocation, 0, topContainers)
	for _, a := range sorted[:min(len(sorted), topContainers)] {
		c := ContainerAllocation{Namespace: a.Namespace, Pod: a.Pod, Container: a.Container, Amount: a.Value / unit}
		if total > 0 {
			c.Percent = a.Value / total * 100
		}
		out = append(out, c)
	}
	return out
}
