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

package pattern

import (
	"testing"

	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

func TestProfile_Matches(t *testing.T) {
	buffers := func(requests, limits float64) map[string]interface{} {
		return map[string]interface{}{"requestsBufferPercent": requests, "limitsBufferPercent": limits}
	}
	tests := []struct {
		name       string
		pattern    Pattern
		strategy   string
		parameters map[string]interface{}
		want       bool
	}{
		{"same buffers", Steady, strategy.StrategyNamePercentile, buffers(10, 20), true},
		{"within the tolerance", Steady, strategy.StrategyNamePercentile, buffers(15, 15), true},
		{"requests too far off", Steady, strategy.StrategyNamePercentile, buffers(20, 20), false},
		{"limits too far off", Bursty, strategy.StrategyNamePercentile, buffers(20, 30), false},
		{"defaults", Irregular, strategy.StrategyNamePercentile, nil, true},
		{"defaults are not steady", Steady, strategy.StrategyNamePercentile, nil, false},
		{"one buffer set", Bursty, strategy.StrategyNamePercentile, map[string]interface{}{"limitsBufferPercent": 50.0}, true},
		{"other parameters do not count", Irregular, strategy.StrategyNamePercentile, map[string]interface{}{"maxChangePercent": 10.0}, true},
		{"not a number", Irregular, strategy.StrategyNamePercentile, map[string]interface{}{"limitsBufferPercent": "30"}, false},
		{"another strategy", Irregular, strategy.StrategyNameDSP, buffers(20, 30), false},
		{"any dsp settings", Seasonal, strategy.StrategyNameDSP, map[string]interface{}{"marginFraction": 0.4}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.pattern.Profile().Matches(tt.strategy, tt.parameters); got != tt.want {
				t.Errorf("Matches = %v, want %v", got, tt.want)
			}
		})
	}
}
