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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/pricing"
)

func TestForecastCost(t *testing.T) {
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	// A pod more in half of the time.
	replay := &forecast.Replay{From: at, To: at.Add(10 * time.Hour), PodHoursBefore: 20, PodHoursAfter: 25}
	container := func(role autoscalingv1alpha1.ContainerRole, cpu, memory string) autoscalingv1alpha1.ContainerRecommendation {
		return autoscalingv1alpha1.ContainerRecommendation{Name: "c", Role: role, Current: requests(cpu, memory)}
	}
	app := container("", "2", "4Gi")
	both := SavingsPricing{CPUPricePerCoreHour: new(0.04), MemPricePerGiBHour: new(0.005), Currency: "EUR"}
	for name, tt := range map[string]struct {
		containers []autoscalingv1alpha1.ContainerRecommendation
		prices     SavingsPricing
		want       float64
		none       bool
	}{
		"both":         {containers: []autoscalingv1alpha1.ContainerRecommendation{app}, prices: both, want: 0.5 * 0.1},
		"sidecar":      {containers: []autoscalingv1alpha1.ContainerRecommendation{app, container("", "1", "")}, prices: both, want: 0.5 * 0.14},
		"init":         {containers: []autoscalingv1alpha1.ContainerRecommendation{app, container(autoscalingv1alpha1.ContainerRoleInit, "9", "9Gi")}, prices: both, want: 0.5 * 0.1},
		"one price":    {containers: []autoscalingv1alpha1.ContainerRecommendation{app}, prices: SavingsPricing{CPUPricePerCoreHour: new(0.04), Currency: "EUR"}, want: 0.5 * 0.08},
		"no price":     {containers: []autoscalingv1alpha1.ContainerRecommendation{app}, none: true},
		"no requests":  {containers: []autoscalingv1alpha1.ContainerRecommendation{app, container("", "", "")}, prices: both, none: true},
		"not analyzed": {prices: both, none: true},
	} {
		t.Run(name, func(t *testing.T) {
			tl := &autoscalingv1alpha1.Tailoring{}
			if tt.containers != nil {
				tl.Status.LastAnalysis = &autoscalingv1alpha1.AnalysisResult{Containers: tt.containers}
			}
			got := ForecastCost(tl, replay, tt.prices)
			if tt.none {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.InDelta(t, tt.want*pricing.HoursPerMonth, got.PerMonth, 1e-6)
			assert.Equal(t, "EUR", got.Currency)
		})
	}
}
