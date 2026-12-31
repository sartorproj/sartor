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
	"time"

	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/pricing"
)

// ForecastCost returns what the extra pods in the replay of a forecast cost in a month,
// or nil without prices or requests.
func ForecastCost(t *autoscalingv1alpha1.Tailoring, r *forecast.Replay, prices SavingsPricing) *forecast.Cost {
	if t.Status.LastAnalysis == nil || !r.To.After(r.From) || !prices.Priced() {
		return nil
	}
	perPodHour := 0.0
	for _, c := range t.Status.LastAnalysis.Containers {
		if c.Role == autoscalingv1alpha1.ContainerRoleInit {
			continue
		}
		requests := ptr.Deref(c.Current.Requests, autoscalingv1alpha1.ResourceValues{})
		cpu, memory := requests.CPU, requests.Memory
		if cpu == nil && memory == nil {
			return nil
		}
		if price := prices.CPUPricePerCoreHour; cpu != nil && price != nil {
			perPodHour += cpu.AsApproximateFloat64() * *price
		}
		if price := prices.MemPricePerGiBHour; memory != nil && price != nil {
			perPodHour += memory.AsApproximateFloat64() / (1 << 30) * *price
		}
	}
	perHour := (r.PodHoursAfter - r.PodHoursBefore) / (float64(r.To.Sub(r.From)) / float64(time.Hour)) * perPodHour
	return &forecast.Cost{PerMonth: perHour * pricing.HoursPerMonth, Currency: prices.Currency}
}
