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

package scaling

import (
	"math"
	"sort"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// Details is what a conversion needs to know about an HPA or ScaledObject.
type Details struct {
	// Metrics are the cpu and memory targets, sorted with SortMetrics.
	Metrics []Metric
	// Tolerance is what the HPA sets for scaling up; 0 means the default.
	Tolerance float64
	Paused    bool
	// Owner is the controller of the object as Kind/name, or "".
	Owner string
}

// Metric is a cpu or memory target. Either Utilization or Value is set.
type Metric struct {
	Resource, Container string
	// Utilization is in percent of the requests.
	Utilization int32
	// Value is the usage per pod.
	Value *resource.Quantity
	// Current is what the HPA measured last; nil when it reported nothing.
	Current *MetricStatus
}

// MetricStatus is the average over the pods.
type MetricStatus struct {
	// Utilization is cut to a whole percent.
	Utilization int32
	Value       resource.Quantity
}

// DetailsKey returns the key of an autoscaler.
func DetailsKey(kind autoscalingv1alpha1.AutoscalerKind, name string) string {
	return string(kind) + "/" + name
}

// SortMetrics sorts by resource and container.
func SortMetrics(m []Metric) {
	sort.SliceStable(m, func(i, j int) bool {
		if m[i].Resource != m[j].Resource {
			return m[i].Resource < m[j].Resource
		}
		return m[i].Container < m[j].Container
	})
}

const (
	// limitRoom is how far a limit stays above the usage at which pods are
	// added: the HPA reacts above its tolerance, and single pods use more than
	// the average.
	limitRoom = 1.2
	// toleranceRoom is added to a tolerance above the default.
	toleranceRoom = 0.1
)

// LimitFactor returns how many times the usage at which pods are added a limit is
// at least.
func (d *Details) LimitFactor() float64 {
	if d.Tolerance > hpaTolerance {
		return 1 + d.Tolerance + toleranceRoom
	}
	return limitRoom
}

// PointOf returns the usage that a percentage of the request stands for, in whole
// millicores or MiB.
func PointOf(res string, percent int32, request *resource.Quantity) *resource.Quantity {
	v := request.AsApproximateFloat64() * float64(percent) / 100
	if res == ResourceCPU {
		return resource.NewMilliQuantity(max(int64(math.Round(math.Min(v, maxCores)*1000)), 1), resource.DecimalSI)
	}
	return resource.NewQuantity(max(int64(math.Round(math.Min(v, maxBytes)/(1<<20))), 1)<<20, resource.BinarySI)
}

// Quantity returns cores or bytes as a quantity, rounded up to whole millicores
// or MiB.
func Quantity(res string, v float64) *resource.Quantity { return quantity(res, v) }

// RequestRange returns the requests per pod with which the HPA would have
// reported these numbers, or nil when they don't say.
func (s *MetricStatus) RequestRange(res string) *autoscalingv1alpha1.QuantityRange {
	v := s.Value.AsApproximateFloat64()
	if s.Utilization <= 0 || v <= 0 || v > maxBytes {
		return nil
	}
	// The average is cut to a thousandth.
	low, high := 100*v/float64(s.Utilization+1), 100*(v+0.001)/float64(s.Utilization)
	if res == ResourceCPU {
		return &autoscalingv1alpha1.QuantityRange{
			Min: *resource.NewMilliQuantity(int64(math.Floor(low*1000)), resource.DecimalSI),
			Max: *resource.NewMilliQuantity(int64(math.Ceil(high*1000)), resource.DecimalSI),
		}
	}
	return &autoscalingv1alpha1.QuantityRange{
		Min: *resource.NewQuantity(int64(math.Floor(low)), resource.BinarySI),
		Max: *resource.NewQuantity(int64(math.Ceil(high)), resource.BinarySI),
	}
}

// TypicalUsage returns the usage per pod of a container that requests are sized
// from, in cores or bytes, or 0 when it is unknown.
func TypicalUsage(in Input, replicas *autoscalingv1alpha1.ReplicaRange, container, res string) float64 {
	return (&applier{in: in}).perPodUsage(container, res, replicas).usage
}

// Controls reports whether one of the VPAs changes the resource of the container.
func Controls(vpas []VPA, container, res string) (string, bool) {
	for i := range vpas {
		if vpas[i].UpdateMode != updateModeOff && policyFor(&vpas[i], container, res) != nil {
			return vpas[i].Name, true
		}
	}
	return "", false
}

// Share splits total by weight.
func Share(total float64, weights map[string]float64) map[string]float64 {
	sum := 0.0
	for _, w := range weights {
		sum += w
	}
	out := make(map[string]float64, len(weights))
	for name, w := range weights {
		if sum > 0 && total > 0 {
			out[name] = total * w / sum
		}
	}
	return out
}

// ShareWithin splits total by weight, and gives what is above the maximum of one
// to the others. Only when total is above all of them together, a part is left.
func ShareWithin(total float64, weights, maximum map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(weights))
	open := make(map[string]float64, len(weights))
	for name, w := range weights {
		// A weight of 0 still takes what the others can't.
		open[name] = math.Max(w, 1e-9)
	}
	for len(open) > 0 {
		shares, full := Share(total, open), false
		for name, s := range shares {
			if s >= maximum[name] {
				out[name], full = maximum[name], true
				delete(open, name)
			}
		}
		if !full {
			for name, s := range shares {
				out[name] = s
			}
			return out
		}
		for name := range shares {
			if _, ok := open[name]; !ok {
				total -= out[name]
			}
		}
	}
	return out
}
