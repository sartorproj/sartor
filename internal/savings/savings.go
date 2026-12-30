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

// Package savings calculates what a change of the requests of a workload
// releases, in resources and in money.
package savings

import (
	"math"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/pricing"
)

const (
	// Requests above these bounds are treated as invalid, which keeps the
	// per-container products exact and the sums finite.
	maxRequestCores = 1 << 20
	maxRequestBytes = 1 << 50
)

// Pods returns how many pods request their resources: the replicas, or for pods
// that run to completion how many run on average. Nil means unknown.
func Pods(replicas *int32, podSecondsPerDay *int64) *float64 {
	var v float64
	switch {
	case podSecondsPerDay != nil && *podSecondsPerDay >= 0:
		v = float64(*podSecondsPerDay) / (24 * 60 * 60)
	case replicas != nil && *replicas >= 0:
		v = float64(*replicas)
	default:
		return nil
	}
	return &v
}

// RequestDelta returns (current - recommended) x pods in millicores
// (milli) or bytes, or nil when either request is missing, negative or
// implausibly large.
func RequestDelta(current, recommended *resource.Quantity, milli bool, pods float64) *float64 {
	cur, ok := RequestValue(current, milli)
	if !ok {
		return nil
	}
	rec, ok := RequestValue(recommended, milli)
	if !ok {
		return nil
	}
	d := float64(cur-rec) * pods
	return &d
}

// RequestValue returns a request in millicores (milli) or bytes, and false when
// it is missing, negative or implausibly large.
func RequestValue(q *resource.Quantity, milli bool) (int64, bool) {
	if q == nil {
		return 0, false
	}
	limit := float64(maxRequestBytes)
	if milli {
		limit = maxRequestCores
	}
	if f := q.AsApproximateFloat64(); math.IsNaN(f) || f < 0 || f > limit {
		return 0, false
	}
	if milli {
		return q.MilliValue(), true
	}
	return q.Value(), true
}

// Cost is the cost of a request change.
type Cost struct {
	ReclaimablePerHour float64 `json:"reclaimablePerHour"`
	IncreasePerHour    float64 `json:"increasePerHour"`
	NetPerHour         float64 `json:"netPerHour"`
	// The monthly figures are the hourly ones x 730.
	ReclaimablePerMonth float64 `json:"reclaimablePerMonth"`
	IncreasePerMonth    float64 `json:"increasePerMonth"`
	NetPerMonth         float64 `json:"netPerMonth"`
}

// NewCost returns the hourly and monthly cost of request decreases and
// increases that cost this much per hour.
func NewCost(reclaimablePerHour, increasePerHour float64) *Cost {
	netPerHour := reclaimablePerHour - increasePerHour
	return &Cost{
		ReclaimablePerHour:  reclaimablePerHour,
		IncreasePerHour:     increasePerHour,
		NetPerHour:          netPerHour,
		ReclaimablePerMonth: reclaimablePerHour * pricing.HoursPerMonth,
		IncreasePerMonth:    increasePerHour * pricing.HoursPerMonth,
		NetPerMonth:         netPerHour * pricing.HoursPerMonth,
	}
}
