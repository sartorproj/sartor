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
	"testing"

	"github.com/stretchr/testify/assert"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/pricing"
)

func TestOwnPrices(t *testing.T) {
	config := func(modelAndPrice ...string) *autoscalingv1alpha1.PricingConfig {
		cfg := &autoscalingv1alpha1.PricingConfig{}
		for i := 0; i < len(modelAndPrice); i += 2 {
			cfg.GPUs = append(cfg.GPUs, autoscalingv1alpha1.GPUPrice{Model: modelAndPrice[i], PerHour: modelAndPrice[i+1]})
		}
		return cfg
	}
	for name, tt := range map[string]struct {
		cfg             *autoscalingv1alpha1.PricingConfig
		want            pricing.GPUPrices
		unused, unknown []string
	}{
		"no pricing": {},
		"no GPUs":    {cfg: &autoscalingv1alpha1.PricingConfig{Provider: "aws", CPUPerCoreHour: "0.03"}},
		"prices": {
			cfg:  config("a100-80gb", "1.80", "l4", "0.4"),
			want: pricing.GPUPrices{"a100-80gb": 1.8, "l4": 0.4},
		},
		"another name of the model": {cfg: config("a100-sxm4-80gb", "1.80"), want: pricing.GPUPrices{"a100-80gb": 1.8}},
		"unknown model": {
			cfg: config("a40", "0.9"), want: pricing.GPUPrices{"a40": 0.9},
			unknown: []string{"spec.pricing.gpus: the model a40 is not known, so its price is only used for GPUs with that name"},
		},
		"zero": {
			cfg: config("l4", "0.00", "t4", "0.2"), want: pricing.GPUPrices{"t4": 0.2},
			unused: []string{`spec.pricing.gpus: "0.00" is not a price above zero for l4, so it is not used`},
		},
		"twice": {
			cfg: config("a100-80gb", "1", "a100-sxm4-80gb", "2", "t4", "0.2"), want: pricing.GPUPrices{"t4": 0.2},
			unused: []string{"spec.pricing.gpus: a100-80gb has more than one price, so none is used"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			prices, unused, unknown := OwnPrices(tt.cfg)
			assert.Equal(t, tt.want, prices)
			assert.Equal(t, tt.unused, unused)
			assert.Equal(t, tt.unknown, unknown)
		})
	}
	for _, invalid := range []string{"", "-1", "NaN", "Inf", "free", "1,80", "1000000001"} {
		prices, unused, unknown := OwnPrices(config("l4", invalid))
		assert.Empty(t, prices, invalid)
		assert.Len(t, unused, 1, invalid)
		assert.Empty(t, unknown, invalid)
	}
}
