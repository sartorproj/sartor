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

package pricing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/opencost"
)

const (
	// openCostWindow is the period the effective OpenCost prices average over.
	openCostWindow = "7d"

	bytesPerGiB = 1 << 30
)

// AllocationReader reads cost allocations; *opencost.Client implements it.
type AllocationReader interface {
	GetAllocations(ctx context.Context, req opencost.AllocationRequest) (*opencost.AllocationResponse, error)
}

// FromOpenCost returns the effective prices of the last 7 days: the CPU and
// memory cost OpenCost allocated to workloads, with its adjustments (such as
// discounts), divided by the allocated core-hours and GiB-hours. OpenCost does
// not report its currency, so Currency is empty.
func FromOpenCost(ctx context.Context, r AllocationReader, now time.Time) (UnitPrice, error) {
	resp, err := r.GetAllocations(ctx, opencost.AllocationRequest{Window: openCostWindow, Aggregate: "cluster"})
	if err != nil {
		return UnitPrice{}, err
	}
	var cpuCost, coreHours, memCost, gibHours float64
	for _, set := range resp.Data {
		for name, a := range set {
			// Idle capacity is not allocated to a workload.
			if a == nil || strings.Contains(name, "__idle__") {
				continue
			}
			cpuCost += a.CPUCost + a.CPUCostAdjustment
			coreHours += a.CPUCoreHours
			memCost += a.RAMCost + a.RAMCostAdjustment
			gibHours += a.RAMByteHours / bytesPerGiB
		}
	}
	if coreHours <= 0 || gibHours <= 0 {
		return UnitPrice{}, errors.New("it has no CPU and memory allocations of the last 7 days")
	}
	price := UnitPrice{
		CPUPerCoreHour:   cpuCost / coreHours,
		MemoryPerGiBHour: memCost / gibHours,
		Source:           SourceOpenCost,
		Reference:        "OpenCost allocations of the last 7 days",
		AsOf:             now.UTC().Format(time.DateOnly),
	}
	if !valid(price.CPUPerCoreHour) || !valid(price.MemoryPerGiBHour) ||
		price.CPUPerCoreHour == 0 || price.MemoryPerGiBHour == 0 {
		return UnitPrice{}, fmt.Errorf("its costs give no usable price (%g per core-hour, %g per GiB-hour)",
			price.CPUPerCoreHour, price.MemoryPerGiBHour)
	}
	return price, nil
}
