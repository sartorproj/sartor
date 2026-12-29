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
	"math"

	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

const (
	paramRequestsBuffer = "requestsBufferPercent"
	paramLimitsBuffer   = "limitsBufferPercent"

	// bufferTolerance is in percentage points: half the distance between the
	// profiles.
	bufferTolerance = 5
)

// defaultBuffers are what the percentile strategy uses without parameters.
var defaultBuffers = strategy.NewPercentileStrategy().GetDefaultFitProfileSpec().ExampleParameters

// Profile is a strategy with its FitProfile parameters.
type Profile struct {
	Strategy   string
	Parameters map[string]interface{}
}

// Profile returns the strategy settings that suit p. Parameters it leaves out
// keep the strategy's defaults.
func (p Pattern) Profile() Profile {
	switch p {
	case Seasonal:
		// On seasonal series, dsp covers the next day with lower requests and
		// limits than arima, which can miss the return from a weekend.
		return Profile{Strategy: strategy.StrategyNameDSP, Parameters: map[string]interface{}{}}
	case Constrained:
		return percentileProfile(40, 50)
	case Bursty:
		return percentileProfile(20, 50)
	case Steady:
		return percentileProfile(10, 20)
	default:
		return percentileProfile(20, 30)
	}
}

func percentileProfile(requestsBuffer, limitsBuffer float64) Profile {
	return Profile{Strategy: strategy.StrategyNamePercentile, Parameters: map[string]interface{}{
		paramRequestsBuffer: requestsBuffer,
		paramLimitsBuffer:   limitsBuffer,
	}}
}

// Matches reports whether a FitProfile with this strategy and these
// parameters sizes a workload about like p: each buffer is within
// bufferTolerance. Parameters p says nothing about, such as maxChangePercent,
// are up to the user.
func (p Profile) Matches(strategyName string, parameters map[string]interface{}) bool {
	if strategyName != p.Strategy {
		return false
	}
	for key, want := range p.Parameters {
		got, ok := parameters[key]
		if !ok {
			got = defaultBuffers[key]
		}
		buffer, isNumber := got.(float64)
		if !isNumber || math.Abs(buffer-want.(float64)) > bufferTolerance {
			return false
		}
	}
	return true
}
