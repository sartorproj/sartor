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

package controller

import (
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

const (
	// maxRecommendationHistory is how many daily points are kept: the 30-day
	// chart window plus a few days of margin.
	maxRecommendationHistory = 35

	bytesPerMiB = 1 << 20
)

// Requests above these are treated as missing, as in the savings API. They
// also keep the sums far from overflowing.
var (
	maxHistoryCPU    = resource.NewQuantity(1<<20, resource.DecimalSI)
	maxHistoryMemory = resource.NewQuantity(1<<50, resource.BinarySI)
)

// appendRecommendation returns history with the point of analysis at now: one
// point per UTC day, oldest first, at most maxRecommendationHistory. An
// existing point of the same day is replaced. When the clock moved backwards
// the point goes to its place in time and later points are kept. history is
// not modified.
func appendRecommendation(
	history []autoscalingv1alpha1.RecommendationPoint,
	analysis *autoscalingv1alpha1.AnalysisResult,
	now time.Time,
) []autoscalingv1alpha1.RecommendationPoint {
	if analysis == nil {
		return history
	}
	day := utcDay(now)
	out := make([]autoscalingv1alpha1.RecommendationPoint, 0, len(history)+1)
	for _, p := range history {
		if !utcDay(p.Time.Time).Equal(day) {
			out = append(out, p)
		}
	}
	out = append(out, recommendationPoint(analysis, now))
	slices.SortStableFunc(out, func(a, b autoscalingv1alpha1.RecommendationPoint) int {
		return a.Time.Compare(b.Time.Time)
	})
	return out[max(0, len(out)-maxRecommendationHistory):]
}

func utcDay(t time.Time) time.Time {
	return t.UTC().Truncate(24 * time.Hour)
}

// recommendationPoint sums the requests of one pod over the analyzed
// containers. A resource stays unset when one container has neither a
// recommended nor a current request, because the sum would understate it.
func recommendationPoint(analysis *autoscalingv1alpha1.AnalysisResult, now time.Time) autoscalingv1alpha1.RecommendationPoint {
	point := autoscalingv1alpha1.RecommendationPoint{Time: metav1.NewTime(now)}
	if analysis.Replicas != nil {
		replicas := *analysis.Replicas
		point.Replicas = &replicas
	}
	if analysis.PodSecondsPerDay != nil {
		seconds := *analysis.PodSecondsPerDay
		point.PodSecondsPerDay = &seconds
	}
	if len(analysis.Containers) == 0 {
		return point
	}

	var milli, bytes int64
	cpuKnown, memoryKnown := true, true
	for _, c := range analysis.Containers {
		recommended, current := requestsOrZero(c.Recommended), requestsOrZero(c.Current)
		if q := firstValidRequest(maxHistoryCPU, recommended.CPU, current.CPU); q != nil {
			milli += q.MilliValue()
		} else {
			cpuKnown = false
		}
		if q := firstValidRequest(maxHistoryMemory, recommended.Memory, current.Memory); q != nil {
			bytes += q.Value()
		} else {
			memoryKnown = false
		}
	}
	if cpuKnown {
		point.CPURequestMilli = &milli
	}
	if memoryKnown {
		mib := (bytes + bytesPerMiB - 1) / bytesPerMiB
		point.MemoryRequestMiB = &mib
	}
	return point
}

func requestsOrZero(r autoscalingv1alpha1.ResourceRequirements) autoscalingv1alpha1.ResourceValues {
	if r.Requests == nil {
		return autoscalingv1alpha1.ResourceValues{}
	}
	return *r.Requests
}

// firstValidRequest returns the first quantity that is set, not negative and
// at most limit, or nil.
func firstValidRequest(limit *resource.Quantity, quantities ...*resource.Quantity) *resource.Quantity {
	for _, q := range quantities {
		if q != nil && q.Sign() >= 0 && q.Cmp(*limit) <= 0 {
			return q
		}
	}
	return nil
}
