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
	"context"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/gpu"
	"github.com/sartorproj/sartor/internal/pricing"
)

// NodePrices returns what whole nodes are priced with. atelier can be nil. Other than
// for savings, the list prices don't need a provider and region in the Atelier: each
// node says where it runs.
func (s *Service) NodePrices(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) consolidation.Prices {
	if atelier == nil || atelier.Spec.Pricing == nil {
		return consolidation.Prices{Source: consolidation.PriceList}
	}
	cfg := atelier.Spec.Pricing
	var openCost error
	units := pricing.Prices{}
	units.FillFromConfig(cfg, func() (pricing.UnitPrice, error) {
		price, err := s.openCostPrice(ctx, atelier)
		openCost = err
		return price, err
	})
	out := consolidation.Prices{Source: consolidation.PriceList}
	out.GPUs, _, _ = gpu.OwnPrices(cfg)
	switch {
	case units.Source == pricing.SourceOverride && units.CPUPricePerCoreHour != nil && units.MemPricePerGiBHour != nil:
		out.Source, out.Units = consolidation.PriceOwn, units
	case units.Source == pricing.SourceOpenCost:
		out.Source, out.Units = consolidation.PriceOpenCost, units
	case openCost != nil:
		out.Note = "OpenCost prices are not available, so these are list prices: " + WithoutCredentials(openCost.Error())
	case units.Source == pricing.SourceOverride || cfg.CPUPerCoreHour != "" || cfg.MemoryPerGiBHour != "":
		out.Note = onePrice
	}
	if out.Source != consolidation.PriceList {
		out.Currency = units.Currency
	}
	return out
}

const onePrice = "cpuPerCoreHour and memoryPerGiBHour of spec.pricing are only used for nodes when both are set, so these are list prices"
