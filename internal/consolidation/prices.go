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

package consolidation

import (
	"cmp"
	"math"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/sartorproj/sartor/internal/gpu"
	"github.com/sartorproj/sartor/internal/pricing"
)

// Prices are what the nodes of a cluster are priced with.
type Prices struct {
	Source PriceSource
	// Units are the own or OpenCost prices of CPU and memory. They aren't used with
	// PriceList.
	Units pricing.Prices
	// GPUs are own prices of GPUs.
	GPUs pricing.GPUPrices
	// Currency is the only one that amounts are in. Empty means that of the first
	// list price.
	Currency string
	Note     string
}

var providers = map[string]string{"aws": "aws", providerGCE: "gcp", providerAzure: "azure"}

// of returns the price of a node, or why it has none.
func (p *Prices) of(n *node) (*NodePrice, NoPriceReason) {
	if n.perPod {
		return nil, NoPricePerPod
	}
	if n.Unknown {
		return nil, NoPriceUnknown
	}
	cpus, memory := float64(n.allocatable[resCPU])/1000, float64(n.allocatable[resMemory])/(1<<30)
	model, _ := gpu.ModelOf(n.Labels["nvidia.com/gpu.product"])
	var gpus int64
	for name, count := range n.Allocatable {
		if strings.HasPrefix(name, "nvidia.com/") {
			gpus += count
		}
	}
	perGPU, ownGPU := p.GPUs.Of(model.Key)
	if p.Source == PriceOwn || p.Source == PriceOpenCost {
		if p.Units.CPUPricePerCoreHour == nil || p.Units.MemPricePerGiBHour == nil {
			return nil, NoPriceUnknown
		}
		perHour := cpus**p.Units.CPUPricePerCoreHour + memory**p.Units.MemPricePerGiBHour
		if gpus > 0 {
			if !ownGPU {
				return nil, NoPriceUnknown
			}
			perHour += float64(gpus) * perGPU
		}
		return monthly(perHour, BasisUnits, p.Units.Currency, p.Units.AsOf)
	}
	if n.spot {
		return nil, NoPriceSpot
	}
	provider := providers[n.Provider]
	region := label(n.Labels, corev1.LabelTopologyRegion, corev1.LabelFailureDomainBetaRegion)
	machine := label(n.Labels, corev1.LabelInstanceTypeStable, corev1.LabelInstanceType)
	if m, ok := pricing.PriceMachine(provider, region, machine); ok {
		return p.inCurrency(monthly(m.PerHour, BasisMachineType, m.Currency, m.AsOf))
	}
	if gpus > 0 || provider == "" || region == "" {
		return nil, NoPriceUnknown
	}
	u, err := pricing.Lookup(provider, region)
	if err != nil {
		return nil, NoPriceUnknown
	}
	return p.inCurrency(monthly(cpus*u.CPUPerCoreHour+memory*u.MemoryPerGiBHour, BasisEstimated, u.Currency, u.AsOf))
}

func monthly(perHour float64, basis PriceBasis, currency, asOf string) (*NodePrice, NoPriceReason) {
	if !(perHour > 0) || math.IsInf(perHour, 0) {
		return nil, NoPriceUnknown
	}
	return &NodePrice{PerMonth: perHour * pricing.HoursPerMonth, Basis: basis, Currency: currency, AsOf: asOf}, ""
}

// inCurrency leaves out the price of a node that isn't in the currency of the
// others, because it can't be added to them.
func (p *Prices) inCurrency(price *NodePrice, reason NoPriceReason) (*NodePrice, NoPriceReason) {
	if price == nil {
		return nil, reason
	}
	p.Currency = cmp.Or(p.Currency, price.Currency)
	if price.Currency != p.Currency {
		return nil, NoPriceUnknown
	}
	return price, ""
}

func (p *Prices) describe(states []*state) Pricing {
	out := Pricing{Source: cmp.Or(p.Source, PriceList), Currency: p.Currency, Note: p.Note}
	for _, s := range states {
		if s.price != nil && s.price.AsOf != "" && (out.AsOf == "" || s.price.AsOf < out.AsOf) {
			out.AsOf = s.price.AsOf
		}
	}
	return out
}
