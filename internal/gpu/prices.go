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
	"fmt"
	"strconv"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/pricing"
)

// OwnPrices reads spec.pricing.gpus. unused says which entries are not used and
// why, and unknown which are for a model that Sartor doesn't know, so that they
// only match GPUs with exactly that name.
func OwnPrices(cfg *autoscalingv1alpha1.PricingConfig) (prices pricing.GPUPrices, unused, unknown []string) {
	if cfg == nil || len(cfg.GPUs) == 0 {
		return nil, nil, nil
	}
	prices = pricing.GPUPrices{}
	twice := map[string]bool{}
	for _, g := range cfg.GPUs {
		v, err := strconv.ParseFloat(g.PerHour, 64)
		if err != nil || !(v > 0 && v <= pricing.MaxPrice) {
			unused = append(unused, fmt.Sprintf("spec.pricing.gpus: %q is not a price above zero for %s, so it is not used", g.PerHour, g.Model))
			continue
		}
		key := ModelKey(g.Model)
		if _, ok := prices[key]; ok {
			twice[key] = true
			unused = append(unused, fmt.Sprintf("spec.pricing.gpus: %s has more than one price, so none is used", key))
			continue
		}
		if _, ok := ModelOf(g.Model); !ok {
			unknown = append(unknown, fmt.Sprintf("spec.pricing.gpus: the model %s is not known, so its price is only used for GPUs with that name", g.Model))
		}
		prices[key] = v
	}
	for key := range twice {
		delete(prices, key)
	}
	return prices, unused, unknown
}
