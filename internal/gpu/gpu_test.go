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
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/pricing"
)

const (
	day = 24 * time.Hour
	gib = int64(1) << 30
)

var now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

// workload is a busy inference server with one A100 of 80 GB per pod, to which
// no rule applies.
func workload(changes ...func(*metrics.GPUWorkload)) metrics.GPUWorkload {
	w := metrics.GPUWorkload{
		GPUWorkloadRef: metrics.GPUWorkloadRef{Namespace: "ai", Kind: "Deployment", Name: "server"},
		Resource:       "nvidia.com/gpu", PerPod: 1, Replicas: ptr(int32(1)), Running: 1, Changed: ptr(now.Add(-60 * day)),
		Usage: &metrics.GPUUsage{
			Models: []string{"NVIDIA A100-SXM4-80GB"}, EngineMetric: true,
			First: now.Add(-7 * day), Coverage: 1, GPUHours: 168, BusyShare: 0.6, ActivityP99: 0.95,
			MemoryPeakBytes: 60 * gib, MemoryTotalBytes: 80 * gib, UsedPerPod: 1, LongerBusyShare: ptr(0.6),
		},
	}
	for _, change := range changes {
		change(&w)
	}
	return w
}

func usage(change func(*metrics.GPUUsage)) func(*metrics.GPUWorkload) {
	return func(w *metrics.GPUWorkload) { change(w.Usage) }
}

// quiet makes a workload that fits a GPU with less memory and speed.
func quiet(memoryGiB int64, p99 float64) func(*metrics.GPUWorkload) {
	return usage(func(u *metrics.GPUUsage) { u.MemoryPeakBytes, u.ActivityP99 = memoryGiB*gib, p99 })
}

func onModel(name string) func(*metrics.GPUWorkload) {
	return usage(func(u *metrics.GPUUsage) { u.Models = []string{name} })
}

func input() Input { return Input{Now: now, Window: 7 * day} }

func recommend(changes ...func(*metrics.GPUWorkload)) Recommendation {
	return Recommend(workload(changes...), pricing.Machines("aws", "us-east-1"), input())
}

// kinds are the result and its alternatives.
func kinds(r Recommendation) string {
	all := append(make([]string, 0, 1+len(r.Alternatives)), string(r.Kind))
	for _, a := range r.Alternatives {
		all = append(all, string(a.Kind))
	}
	return strings.Join(all, " ")
}

// recommends tells whether anything is recommended.
func recommends(r Recommendation) bool {
	return r.Confidence != nil || len(r.Alternatives) > 0 || r.Kind != KindFits && r.Kind != KindNotMeasured && r.Kind != KindNeverRan
}

func TestRecommend_Fits(t *testing.T) {
	r := recommend()
	assert.Equal(t, Recommendation{
		Workload: metrics.GPUWorkloadRef{Namespace: "ai", Kind: "Deployment", Name: "server"},
		Kind:     KindFits, PerPod: 1, Model: "a100-80gb",
	}, r)

	r = recommend(usage(func(u *metrics.GPUUsage) { u.MemoryPeakBytes = 64 * gib }))
	assert.Equal(t, []string{NoteReservedMemory}, r.Notes, "80% of the memory")
	r = recommend(usage(func(u *metrics.GPUUsage) { u.MemoryPeakBytes = 64*gib - 1 }))
	assert.Empty(t, r.Notes)
	r = recommend(usage(func(u *metrics.GPUUsage) { u.MemoryPeakBytes, u.MemoryTotalBytes = 0, 0 }))
	assert.Empty(t, r.Notes)
}

func TestRecommend_Idle(t *testing.T) {
	busy := func(share float64) func(*metrics.GPUWorkload) {
		return usage(func(u *metrics.GPUUsage) { u.BusyShare, u.LongerBusyShare = share, ptr(share) })
	}
	for _, tt := range []struct {
		share float64
		want  Kind
	}{
		{0, KindIdle}, {0.01, KindIdle}, {0.0101, KindMostlyIdle}, {0.1, KindMostlyIdle}, {0.1001, KindFits},
	} {
		assert.Equal(t, tt.want, recommend(busy(tt.share)).Kind, "%v", tt.share)
	}

	r := recommend(busy(0), quiet(1, 0.01))
	assert.Equal(t, "idle", kinds(r), "nothing else is worth doing for an idle workload")
	assert.Zero(t, r.PerPod)
	assert.Equal(t, []string{NoteStandby}, r.Notes)
	assert.Equal(t, autoscalingv1alpha1.ConfidenceHigh, r.Confidence.Level)
	assert.EqualValues(t, 100, r.Confidence.Score)

	r = recommend(busy(0.05))
	assert.EqualValues(t, 1, r.PerPod, "it still needs its GPU at times")
	assert.Equal(t, autoscalingv1alpha1.ConfidenceMedium, r.Confidence.Level)

	// A server that keeps its model in memory, and one whose model is unknown.
	assert.Equal(t, KindIdle, recommend(busy(0), usage(func(u *metrics.GPUUsage) { u.MemoryPeakBytes = 79 * gib })).Kind)
	assert.Equal(t, KindIdle, recommend(busy(0), onModel("NVIDIA A40")).Kind)
	assert.Equal(t, KindIdle, recommend(busy(0), func(w *metrics.GPUWorkload) { w.PerPod = 0 }).Kind)
}

func TestRecommend_NeverRan(t *testing.T) {
	waiting := func(since time.Duration) func(*metrics.GPUWorkload) {
		return func(w *metrics.GPUWorkload) {
			w.Running, w.Pending, w.PendingSince, w.Usage, w.Changed = 0, 1, ptr(now.Add(-since)), nil, nil
		}
	}
	r := recommend(waiting(time.Hour + time.Second))
	assert.Equal(t, KindNeverRan, r.Kind)
	assert.Nil(t, r.Confidence)
	assert.Equal(t, KindNeverRan, recommend(waiting(2*day), func(w *metrics.GPUWorkload) { w.Completes = true }).Kind, "a job")

	for name, change := range map[string]func(*metrics.GPUWorkload){
		"not for long yet": waiting(time.Hour),
		"since when":       func(w *metrics.GPUWorkload) { waiting(day)(w); w.PendingSince = nil },
		"zero time":        func(w *metrics.GPUWorkload) { waiting(day)(w); w.PendingSince = &time.Time{} },
	} {
		r := recommend(change)
		assert.Equal(t, []any{KindNotMeasured, ReasonPending}, []any{r.Kind, r.Reason}, name)
	}
	for name, change := range map[string]func(*metrics.GPUWorkload){
		"another pod runs": func(w *metrics.GPUWorkload) { w.Running = 1 },
		"a run finished":   func(w *metrics.GPUWorkload) { w.Finished = 1 },
	} {
		r := recommend(waiting(2*day), change)
		assert.Equal(t, []any{KindNotMeasured, ReasonNoSamples}, []any{r.Kind, r.Reason}, name)
	}
	pendingAgain := func(w *metrics.GPUWorkload) { w.Running, w.Pending, w.PendingSince = 0, 1, ptr(now.Add(-2*day)) }
	assert.Equal(t, KindFits, recommend(pendingAgain).Kind, "it ran earlier in the window")
}

// TestRecommend_NotMeasured has a workload that would be idle, and could use a
// smaller GPU, if its data could be trusted.
func TestRecommend_NotMeasured(t *testing.T) {
	idle := func(w *metrics.GPUWorkload) {
		w.Usage.BusyShare, w.Usage.ActivityP99, w.Usage.MemoryPeakBytes, w.Usage.UsedPerPod = 0, 0.01, gib, 1
	}
	require.Equal(t, KindIdle, recommend(idle).Kind)
	job := func(finished int32) func(*metrics.GPUWorkload) {
		return func(w *metrics.GPUWorkload) {
			w.Completes, w.Finished, w.Running, w.Usage.GPUHours, w.Usage.First = true, finished, 0, 0.5, now.Add(-2*day)
		}
	}
	mig := func(w *metrics.GPUWorkload) { w.Usage.MIGProfiles = []string{"1g.10gb"} }
	for _, tt := range []struct {
		name   string
		reason string // empty when it is measured
		change func(*metrics.GPUWorkload)
	}{
		{"no metrics", ReasonNoSamples, func(w *metrics.GPUWorkload) { w.Usage = nil }},
		{"empty usage", ReasonNoSamples, func(w *metrics.GPUWorkload) { w.Usage = &metrics.GPUUsage{} }},
		{"busy is NaN", ReasonNoSamples, func(w *metrics.GPUWorkload) { w.Usage.BusyShare = math.NaN() }},
		{"busy is negative", ReasonNoSamples, func(w *metrics.GPUWorkload) { w.Usage.BusyShare = -0.1 }},
		{"activity in percent", ReasonNoSamples, func(w *metrics.GPUWorkload) { w.Usage.ActivityP99 = 40 }},
		{"coverage is NaN", ReasonNoSamples, func(w *metrics.GPUWorkload) { w.Usage.Coverage = math.NaN() }},
		{"hours are NaN", ReasonNoSamples, func(w *metrics.GPUWorkload) { w.Usage.GPUHours = math.NaN() }},
		{"hours are infinite", ReasonNoSamples, func(w *metrics.GPUWorkload) { w.Usage.GPUHours = math.Inf(1) }},
		{"negative memory", ReasonNoSamples, func(w *metrics.GPUWorkload) { w.Usage.MemoryPeakBytes = -1 }},
		{"rounding above 1", "", func(w *metrics.GPUWorkload) { w.Usage.Coverage = 1.004 }},

		{"shared", ReasonSharedGPU, func(w *metrics.GPUWorkload) { w.Usage.Shared = true }},
		{"shared resource", ReasonSharedGPU, func(w *metrics.GPUWorkload) { w.Resource = "nvidia.com/gpu.shared" }},

		{"MIG without the engine metric", ReasonMIGWithoutEngineMetric, func(w *metrics.GPUWorkload) { mig(w); w.Usage.EngineMetric = false }},
		{"MIG by its resource", ReasonMIGWithoutEngineMetric, func(w *metrics.GPUWorkload) {
			w.Resource, w.Usage.EngineMetric = "nvidia.com/mig-1g.10gb", false
		}},
		{"MIG with the engine metric", "", mig},
		{"whole GPU without the engine metric", "", func(w *metrics.GPUWorkload) { w.Usage.EngineMetric = false }},

		{"coverage of 90%", "", func(w *metrics.GPUWorkload) { w.Usage.Coverage = 0.9 }},
		{"coverage below 90%", ReasonLowCoverage, func(w *metrics.GPUWorkload) { w.Usage.Coverage = 0.8999 }},
		{"no coverage", ReasonLowCoverage, func(w *metrics.GPUWorkload) { w.Usage.Coverage = 0 }},

		{"first sample two steps late", "", func(w *metrics.GPUWorkload) { w.Usage.First = now.Add(-7*day + 10*time.Minute) }},
		{"first sample later", ReasonShortHistory, func(w *metrics.GPUWorkload) { w.Usage.First = now.Add(-7*day + 10*time.Minute + time.Second) }},
		{"first sample unknown", ReasonShortHistory, func(w *metrics.GPUWorkload) { w.Usage.First = time.Time{} }},
		{"24 hours", "", func(w *metrics.GPUWorkload) { w.Usage.GPUHours = 24 }},
		{"less than 24 hours", ReasonShortHistory, func(w *metrics.GPUWorkload) { w.Usage.GPUHours = 23.9 }},
		{"24 hours with two GPUs", ReasonShortHistory, func(w *metrics.GPUWorkload) { w.Usage.GPUHours, w.PerPod = 47.9, 2 }},

		{"job with three runs", "", job(3)},
		{"job with two runs", ReasonShortHistory, job(2)},
		{"job that is not running", ReasonShortHistory, job(0)},
		{"scaled to zero", ReasonNotRunning, func(w *metrics.GPUWorkload) { w.Running = 0 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := recommend(idle, tt.change)
			if tt.reason == "" {
				assert.Equal(t, KindIdle, r.Kind, r.Reason)
				return
			}
			assert.Equal(t, KindNotMeasured, r.Kind)
			assert.Equal(t, tt.reason, r.Reason)
			assert.Nil(t, r.Confidence)
			assert.Empty(t, r.Alternatives)
		})
	}

	w := workload(idle)
	for window, want := range map[time.Duration]Kind{7 * day: KindIdle, 7*day - time.Second: KindNotMeasured, 0: KindNotMeasured} {
		in := input()
		in.Window = window
		assert.Equal(t, want, Recommend(w, nil, in).Kind, "a window of %s", window)
	}
}

// TestRecommend_MissingData removes one thing at a time from a workload to
// which every rule applies. No rule may gain from it.
func TestRecommend_MissingData(t *testing.T) {
	base := func(w *metrics.GPUWorkload) {
		w.Running = 3
		w.Usage.BusyShare, w.Usage.GPUHours = 0.05, 500
		quiet(4, 0.05)(w)
	}
	require.Equal(t, "mostlyIdle smallerGPU mig", kinds(recommend(base)))
	require.Equal(t, "mostlyIdle timeSlicing", kinds(recommend(base, onModel("Tesla T4"))))
	for name, tt := range map[string]struct {
		change func(*metrics.GPUWorkload)
		want   string
	}{
		"memory peak":    {usage(func(u *metrics.GPUUsage) { u.MemoryPeakBytes = 0 }), "mostlyIdle"},
		"activity":       {usage(func(u *metrics.GPUUsage) { u.ActivityP99 = 0 }), "mostlyIdle"},
		"model":          {usage(func(u *metrics.GPUUsage) { u.Models = nil }), "mostlyIdle"},
		"unknown model":  {onModel("NVIDIA A40"), "mostlyIdle"},
		"mixed models":   {usage(func(u *metrics.GPUUsage) { u.Models = []string{"NVIDIA A100-SXM4-80GB", "NVIDIA L4"} }), "mostlyIdle"},
		"GPUs per pod":   {func(w *metrics.GPUWorkload) { w.PerPod = 0 }, "mostlyIdle"},
		"used GPUs":      {usage(func(u *metrics.GPUUsage) { u.UsedPerPod = 0 }), "mostlyIdle smallerGPU mig"},
		"model speed":    {onModel("NVIDIA B300"), "mostlyIdle mig"},
		"usage":          {func(w *metrics.GPUWorkload) { w.Usage = nil }, "notMeasured"},
		"coverage":       {usage(func(u *metrics.GPUUsage) { u.Coverage = 0 }), "notMeasured"},
		"oldest sample":  {usage(func(u *metrics.GPUUsage) { u.First = time.Time{} }), "notMeasured"},
		"held GPU hours": {usage(func(u *metrics.GPUUsage) { u.GPUHours = 0 }), "notMeasured"},
	} {
		assert.Equal(t, tt.want, kinds(recommend(base, tt.change)), name)
	}
	assert.Equal(t, "mostlyIdle mig", kinds(Recommend(workload(base), nil, input())), "no machines with a price")

	for name, tt := range map[string]struct {
		change func(*metrics.GPUWorkload)
		want   string
	}{
		"unknown": {onModel("NVIDIA A40"), ReasonUnknownModel},
		"none":    {usage(func(u *metrics.GPUUsage) { u.Models = nil }), ReasonUnknownModel},
		"mixed":   {usage(func(u *metrics.GPUUsage) { u.Models = []string{"NVIDIA L4", "Tesla T4"} }), ReasonMixedModels},
	} {
		r := recommend(tt.change)
		assert.Equal(t, []any{KindFits, tt.want}, []any{r.Kind, r.Reason}, name)
		assert.False(t, recommends(r))
	}
}

func TestRecommend_FewerGPUs(t *testing.T) {
	gpus := func(perPod, used int32) func(*metrics.GPUWorkload) {
		return func(w *metrics.GPUWorkload) {
			w.PerPod, w.Usage.UsedPerPod, w.Usage.GPUHours = perPod, used, 168*float64(perPod)
		}
	}
	r := recommend(gpus(4, 3))
	assert.Equal(t, KindFewerGPUs, r.Kind)
	assert.EqualValues(t, 3, r.PerPod)
	assert.Equal(t, autoscalingv1alpha1.ConfidenceMedium, r.Confidence.Level)
	assert.Equal(t, KindFits, recommend(gpus(4, 4)).Kind)
	assert.Equal(t, KindFits, recommend(gpus(4, 5)).Kind)
	assert.Equal(t, KindFits, recommend(gpus(4, 0)).Kind, "not known")
	assert.Equal(t, KindFewerGPUs, recommend(gpus(4, 1), onModel("NVIDIA A40")).Kind)

	assert.Equal(t, "fewerGPUs", kinds(recommend(gpus(2, 1), quiet(4, 0.05), func(w *metrics.GPUWorkload) { w.Running = 3 })),
		"a pod with several GPUs gets no smaller GPU and doesn't share")
	assert.Equal(t, "mostlyIdle fewerGPUs", kinds(recommend(gpus(4, 1), usage(func(u *metrics.GPUUsage) { u.BusyShare = 0.05 }))))
	assert.Equal(t, KindIdle, recommend(gpus(4, 0), usage(func(u *metrics.GPUUsage) { u.BusyShare = 0 })).Kind)
	assert.Equal(t, KindFits, recommend(gpus(4, 2), usage(func(u *metrics.GPUUsage) { u.MIGProfiles = []string{"1g.10gb"} })).Kind)
}

func TestRecommend_SmallerGPU(t *testing.T) {
	// The largest peak for an L4 is 24 GiB x 0.93 / 1.2 = 18.6 GiB, and the
	// highest activity 0.8 x 300 / 2039 = 0.1177.
	peak := func(gibs, p99 float64) func(*metrics.GPUWorkload) {
		return usage(func(u *metrics.GPUUsage) { u.MemoryPeakBytes, u.ActivityP99 = int64(gibs*float64(gib)), p99 })
	}
	machine := func(model string, gpus int32, perHour float64) pricing.Machine {
		return pricing.Machine{Type: model, Model: model, GPUs: gpus, VCPU: 8 * float64(gpus), MemoryGiB: 100 * float64(gpus), PerHour: perHour}
	}
	market := []pricing.Machine{machine("l4", 1, 0.8), machine("a100-80gb", 8, 27.2)}
	run := func(market []pricing.Machine, in Input, changes ...func(*metrics.GPUWorkload)) Recommendation {
		return Recommend(workload(changes...), market, in)
	}

	r := run(market, input(), peak(18.59, 0.1177))
	require.Equal(t, KindSmallerGPU, r.Kind)
	assert.Equal(t, "l4", r.Model)
	assert.EqualValues(t, 1, r.PerPod)
	assert.Equal(t, []string{NoteTestFirst}, r.Notes)
	assert.Equal(t, autoscalingv1alpha1.ConfidenceMedium, r.Confidence.Level, "never high")

	assert.Equal(t, KindFits, run(market, input(), peak(18.61, 0.1177)).Kind, "too much memory")
	assert.Equal(t, KindFits, run(market, input(), peak(18.59, 0.1178)).Kind, "too busy")
	assert.Equal(t, KindFits, run(market, input(), peak(5, 0.95)).Kind, "bursty training")

	t.Run("price", func(t *testing.T) {
		for perHour, want := range map[float64]Kind{2.72: KindSmallerGPU, 2.721: KindFits, 3.4: KindFits, 9: KindFits} {
			assert.Equal(t, want, run([]pricing.Machine{machine("l4", 1, perHour), market[1]}, input(), peak(5, 0.05)).Kind,
				"%v a GPU instead of 3.40", perHour)
		}
		assert.Equal(t, KindFits, run(nil, input(), peak(5, 0.05)).Kind)
		assert.Equal(t, KindFits, run(market[:1], input(), peak(5, 0.05)).Kind, "the current model has no price")
		assert.Equal(t, KindFits, run(market[1:], input(), peak(5, 0.05)).Kind, "no other model has a price")
		assert.Equal(t, KindFits, run([]pricing.Machine{machine("l4", 1, 0), market[1]}, input(), peak(5, 0.05)).Kind, "a price of zero")
		assert.Equal(t, KindFits, run([]pricing.Machine{machine("l4", 0, 1), market[1]}, input(), peak(5, 0.05)).Kind)
		assert.Equal(t, KindFits, run([]pricing.Machine{machine("a40", 1, 0.1), market[1]}, input(), peak(5, 0.05)).Kind, "an unknown model")
	})
	t.Run("cheapest", func(t *testing.T) {
		all := append([]pricing.Machine{machine("a10g", 1, 1), machine("t4", 1, 0.5)}, market...)
		assert.Equal(t, "t4", run(all, input(), peak(5, 0.05)).Model)
		assert.Equal(t, "l4", run(all, input(), peak(15, 0.05)).Model, "a T4 has too little memory")
	})
	t.Run("requests", func(t *testing.T) {
		for _, tt := range []struct {
			cpu    float64
			memory int64
			want   Kind
		}{
			{8, 95, KindSmallerGPU}, {8.1, 95, KindFits}, {8, 96, KindFits},
		} {
			in := input()
			in.Requests = metrics.CPUMemory{CPUCores: tt.cpu, MemoryBytes: tt.memory * gib}
			big := machine("a100-80gb", 8, 27.2)
			big.VCPU, big.MemoryGiB = 1000, 10000
			assert.Equal(t, tt.want, run([]pricing.Machine{market[0], big}, in, peak(5, 0.05)).Kind, "%v CPUs, %v GiB", tt.cpu, tt.memory)
		}
	})
	t.Run("own prices", func(t *testing.T) {
		for _, tt := range []struct {
			name string
			own  pricing.GPUPrices
			want Kind
		}{
			{"both", pricing.GPUPrices{"a100-80gb": 1, "l4": 0.8}, KindSmallerGPU},
			{"less than 20% cheaper", pricing.GPUPrices{"a100-80gb": 1, "l4": 0.81}, KindFits},
			{"only the current model", pricing.GPUPrices{"a100-80gb": 0.1}, KindSmallerGPU}, // by the machines
			{"only the other model", pricing.GPUPrices{"l4": 100}, KindSmallerGPU},
			{"zero", pricing.GPUPrices{"a100-80gb": 1, "l4": 0}, KindSmallerGPU},
			{"NaN", pricing.GPUPrices{"a100-80gb": math.NaN(), "l4": 1}, KindSmallerGPU},
		} {
			in := input()
			in.Own = tt.own
			assert.Equal(t, tt.want, run(market, in, peak(5, 0.05)).Kind, tt.name)
		}
		in := input()
		in.Own = pricing.GPUPrices{"a100-80gb": 2, "l4": 0.5}
		in.Requests = metrics.CPUMemory{CPUCores: 500}
		assert.Equal(t, "l4", run(nil, in, peak(5, 0.05)).Model, "without machines, such as on-premises")
		in.Own = pricing.GPUPrices{"a100-80gb": 2}
		assert.Equal(t, KindFits, run(nil, in, peak(5, 0.05)).Kind)
	})

	// With the prices of a region, and the example of the documentation.
	r = recommend(quiet(13, 0.1))
	assert.Equal(t, []any{KindSmallerGPU, "l4"}, []any{r.Kind, r.Model})
}

func TestRecommend_MIG(t *testing.T) {
	pods := func(n int32) func(*metrics.GPUWorkload) { return func(w *metrics.GPUWorkload) { w.Running = n } }
	run := func(changes ...func(*metrics.GPUWorkload)) Recommendation {
		return Recommend(workload(changes...), nil, input())
	}
	// 1g.10gb: 10 GiB x 0.9 / 1.2 = 7.5 GiB, and 0.8 x 10 / 80 = 0.1.
	at := func(gibs, p99 float64) func(*metrics.GPUWorkload) {
		return usage(func(u *metrics.GPUUsage) { u.MemoryPeakBytes, u.ActivityP99 = int64(gibs*float64(gib)), p99 })
	}
	for _, tt := range []struct {
		name    string
		profile string
		perGPU  int32
		changes []func(*metrics.GPUWorkload)
	}{
		{"smallest", "1g.10gb", 7, []func(*metrics.GPUWorkload){pods(2), at(7.5, 0.1)}},
		{"more memory", "1g.20gb", 4, []func(*metrics.GPUWorkload){pods(2), at(7.51, 0.1)}},
		{"more activity", "1g.20gb", 4, []func(*metrics.GPUWorkload){pods(2), at(7.5, 0.101)}},
		{"more compute", "2g.20gb", 3, []func(*metrics.GPUWorkload){pods(2), at(7.5, 0.15)}},
		{"largest", "3g.40gb", 2, []func(*metrics.GPUWorkload){pods(2), at(29.9, 0.3)}},
		{"largest activity", "3g.40gb", 2, []func(*metrics.GPUWorkload){pods(2), at(5, 0.342)}},
		{"too much activity", "", 0, []func(*metrics.GPUWorkload){pods(2), at(5, 0.343)}},
		{"too much memory", "", 0, []func(*metrics.GPUWorkload){pods(2), at(30.1, 0.01)}},
		{"one pod needs a GPU anyway", "", 0, []func(*metrics.GPUWorkload){pods(1), at(5, 0.05)}},
		{"no MIG", "", 0, []func(*metrics.GPUWorkload){pods(9), at(5, 0.5), onModel("NVIDIA L4")}},
		{"job", "", 0, []func(*metrics.GPUWorkload){pods(2), at(5, 0.05), func(w *metrics.GPUWorkload) { w.Completes, w.Finished = true, 9 }}},
		{"bursty training", "", 0, []func(*metrics.GPUWorkload){pods(4), at(5, 1)}},
		{"several GPUs", "", 0, []func(*metrics.GPUWorkload){pods(4), at(5, 0.05), func(w *metrics.GPUWorkload) {
			w.PerPod, w.Usage.UsedPerPod, w.Usage.GPUHours = 2, 2, 999
		}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := run(tt.changes...)
			if tt.profile == "" {
				assert.Equal(t, KindFits, r.Kind)
				return
			}
			require.Equal(t, KindMIG, r.Kind)
			assert.Equal(t, []any{tt.profile, tt.perGPU, int32(1), "a100-80gb"}, []any{r.MIGProfile, r.PodsPerGPU, r.PerPod, r.Model})
			assert.Equal(t, autoscalingv1alpha1.ConfidenceMedium, r.Confidence.Level)
			assert.Equal(t, []string{NoteTestFirst, NoteMIGMode}, r.Notes)
		})
	}

	t.Run("already on MIG", func(t *testing.T) {
		on := func(profiles ...string) func(*metrics.GPUWorkload) {
			return func(w *metrics.GPUWorkload) {
				w.Resource, w.Usage.MIGProfiles = "nvidia.com/mig-"+profiles[0], profiles
			}
		}
		// Activity is that of the instance: 0.8 x (1/8) / (3/7) = 0.233.
		r := run(on("3g.40gb"), at(7.5, 0.233))
		require.Equal(t, KindMIG, r.Kind)
		assert.Equal(t, "1g.10gb", r.MIGProfile)
		assert.Equal(t, []string{NoteTestFirst}, r.Notes)
		assert.Equal(t, "1g.20gb", run(on("3g.40gb"), at(7.5, 0.234)).MIGProfile)
		assert.Equal(t, KindFits, run(on("3g.40gb"), at(7.5, 0.9)).Kind)
		assert.Equal(t, KindFits, run(on("1g.10gb"), at(1, 0.01), pods(5)).Kind, "it has the smallest instance")
		assert.Equal(t, KindFits, run(on("1g.10gb", "3g.40gb"), at(1, 0.01)).Kind, "several profiles")
		assert.Equal(t, KindFits, run(on("9g.99gb"), at(1, 0.01)).Kind, "an unknown profile")
		assert.Equal(t, KindFits, run(on("3g.40gb"), usage(func(u *metrics.GPUUsage) { u.MIGProfiles = nil }), at(1, 0.01)).Kind)
		assert.Equal(t, KindFits, recommend(on("1g.10gb"), at(1, 0.01)).Kind, "no smaller GPU either")
		assert.Equal(t, KindIdle, run(on("3g.40gb"), usage(func(u *metrics.GPUUsage) { u.BusyShare = 0 })).Kind)
	})
}

func TestRecommend_TimeSlicing(t *testing.T) {
	run := func(pods int32, gibs, p99 float64, changes ...func(*metrics.GPUWorkload)) Recommendation {
		changes = append([]func(*metrics.GPUWorkload){onModel("NVIDIA L4"), func(w *metrics.GPUWorkload) { w.Running = pods },
			usage(func(u *metrics.GPUUsage) { u.MemoryPeakBytes, u.ActivityP99 = int64(gibs*float64(gib)), p99 })}, changes...)
		return Recommend(workload(changes...), nil, input())
	}
	// Two pods fit with 24 GiB x 0.93 / 1.2 / 2 = 9.3 GiB and 0.4 each.
	r := run(2, 9.29, 0.4)
	require.Equal(t, KindTimeSlicing, r.Kind)
	assert.EqualValues(t, 2, r.PodsPerGPU)
	assert.Equal(t, []string{NoteNotIsolated}, r.Notes)
	assert.Equal(t, autoscalingv1alpha1.ConfidenceLow, r.Confidence.Level)
	assert.Equal(t, KindFits, run(2, 9.31, 0.4).Kind)
	assert.Equal(t, KindFits, run(2, 9.29, 0.401).Kind)
	assert.Equal(t, KindFits, run(1, 1, 0.01).Kind)
	assert.EqualValues(t, 2, run(3, 9.29, 0.4).PodsPerGPU, "three pods don't fit on one GPU, but two do")
	assert.EqualValues(t, 4, run(4, 4.6, 0.2).PodsPerGPU)
	assert.EqualValues(t, 4, run(9, 0.1, 0.01).PodsPerGPU, "never more than four")
	assert.Equal(t, KindFits, run(4, 1, 0.01, func(w *metrics.GPUWorkload) { w.Completes, w.Finished = true, 5 }).Kind)
	assert.NotEqual(t, KindTimeSlicing, run(4, 1, 0.01, onModel("NVIDIA A100-SXM4-80GB")).Kind, "MIG isolates the pods")
}

func TestRecommend_Jobs(t *testing.T) {
	job := func(w *metrics.GPUWorkload) {
		w.Kind, w.Completes, w.Finished, w.Running, w.Usage.GPUHours = "CronJob", true, 5, 0, 10
		w.Usage.First, w.Changed = now.Add(-2*day), nil
	}
	assert.Equal(t, KindFits, recommend(job).Kind, "busy while it runs")
	r := recommend(job, usage(func(u *metrics.GPUUsage) { u.BusyShare, u.LongerBusyShare = 0.01, ptr(0.01) }))
	assert.Equal(t, KindIdle, r.Kind)
	assert.EqualValues(t, 100, r.Confidence.Score)
	r = recommend(job, usage(func(u *metrics.GPUUsage) { u.BusyShare, u.LongerBusyShare = 0.01, ptr(0.01) }), func(w *metrics.GPUWorkload) { w.Finished = 4 })
	assert.Equal(t, autoscalingv1alpha1.ConfidenceMedium, r.Confidence.Level, "few runs")
	assert.Equal(t, KindSmallerGPU, recommend(job, quiet(5, 0.05)).Kind)
}

func TestConfidence(t *testing.T) {
	idle := usage(func(u *metrics.GPUUsage) { u.BusyShare, u.LongerBusyShare = 0, ptr(0.0) })
	for _, tt := range []struct {
		name   string
		change func(*metrics.GPUWorkload)
		window time.Duration
		score  int32
		codes  []string
	}{
		{"nothing", idle, 7 * day, 100, nil},
		{"short history", usage(func(u *metrics.GPUUsage) { u.First = now.Add(-15 * day) }), 30 * day, 70, []string{"ShortHistory"}},
		{"history of 90%", usage(func(u *metrics.GPUUsage) { u.First = now.Add(-27 * day) }), 30 * day, 100, nil},
		{"rollout yesterday", func(w *metrics.GPUWorkload) { w.Changed = ptr(now.Add(-day)) }, 7 * day, 79, []string{"RecentRollout"}},
		{"rollout unknown", func(w *metrics.GPUWorkload) { w.Changed = nil }, 7 * day, 100, nil},
		{"coverage", usage(func(u *metrics.GPUUsage) { u.Coverage = 0.92 }), 7 * day, 92, []string{"MissingSignals"}},
		{"no engine metric", usage(func(u *metrics.GPUUsage) { u.EngineMetric = false }), 7 * day, 85, []string{"MissingSignals"}},
		{"no longer window", usage(func(u *metrics.GPUUsage) { u.LongerBusyShare = nil }), 7 * day, 90, []string{"MissingSignals"}},
		{"longer window is NaN", usage(func(u *metrics.GPUUsage) { u.LongerBusyShare = ptr(math.NaN()) }), 7 * day, 90, []string{"MissingSignals"}},
		{"idle for longer", usage(func(u *metrics.GPUUsage) { u.LongerBusyShare = ptr(0.01) }), 7 * day, 98, []string{"QuietWindow"}},
		{"not idle before", usage(func(u *metrics.GPUUsage) { u.LongerBusyShare = ptr(0.011) }), 7 * day, 75, []string{"QuietWindow"}},
		{"busy before", usage(func(u *metrics.GPUUsage) { u.LongerBusyShare = ptr(0.9) }), 7 * day, 45, []string{"QuietWindow"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := input()
			in.Window = tt.window
			w := workload(idle, usage(func(u *metrics.GPUUsage) { u.First = now.Add(-tt.window) }), tt.change)
			r := Recommend(w, nil, in)
			require.Equal(t, KindIdle, r.Kind, r.Reason)
			assert.Equal(t, tt.score, r.Confidence.Score)
			var codes []string
			for _, reason := range r.Confidence.Reasons {
				codes = append(codes, reason.Code)
			}
			assert.Equal(t, tt.codes, codes)
		})
	}

	t.Run("limits", func(t *testing.T) {
		sum := func(c *autoscalingv1alpha1.AnalysisConfidence) int32 {
			total := c.Score
			for _, reason := range c.Reasons {
				total += reason.Impact
			}
			return total
		}
		r := recommend(quiet(12, 0.1))
		assert.EqualValues(t, 79, r.Confidence.Score)
		assert.EqualValues(t, 100, sum(r.Confidence), "the reasons explain the score")
		assert.Equal(t, ConfidenceLimited, r.Confidence.Reasons[0].Code)

		r = recommend(quiet(12, 0.1), usage(func(u *metrics.GPUUsage) { u.LongerBusyShare = ptr(0.8) }))
		assert.EqualValues(t, 60, r.Confidence.Score, "no limit is needed below it")
		assert.Len(t, r.Confidence.Reasons, 1)
	})
}
