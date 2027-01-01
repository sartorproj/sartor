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
	"math/rand"
	"reflect"
	"strings"
	"testing"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

const mib = 1 << 20

func ptr[T any](v T) *T { return &v }

// healthy is a container without OOM kills or throttling.
func healthy(name string, cpu, memory []prometheus.TimeSeriesPoint) Container {
	return Container{Name: name, CPU: cpu, Memory: memory, OOMKills: ptr(int32(0)), ThrottledPercent: ptr(0.0)}
}

func constant(days int, value float64) []prometheus.TimeSeriesPoint {
	return history(float64(days), func(int) float64 { return value })
}

func hpa(targets ...autoscalingv1alpha1.UtilizationTarget) scaling.HPA {
	return scaling.HPA{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "example-api", MinReplicas: ptr(int32(2)), MaxReplicas: ptr(int32(10)), Targets: targets}
}

func evidence(r Result, key string) string {
	for _, e := range r.Evidence {
		if e.Key == key {
			return e.Value
		}
	}
	return ""
}

func TestClassify(t *testing.T) {
	const days = 7
	memory := constant(days, 512*mib)
	steady := healthy("app", constant(days, 1), memory)
	// Peaks at 3.1x its low.
	daily := healthy("app", history(days, func(i int) float64 { return 1.025 + 0.53*sine(i) }), memory)
	hourlyJob := func(low, high float64) []prometheus.TimeSeriesPoint {
		return history(days, func(i int) float64 {
			if i%perHour == 0 {
				return high
			}
			return low
		})
	}
	with := func(c Container, change func(*Container)) Container {
		change(&c)
		return c
	}
	cpu70 := autoscalingv1alpha1.UtilizationTarget{Resource: "cpu", AverageUtilization: 70}

	tests := []struct {
		name string
		in   Input
		want Pattern
		// minConfidence and maxConfidence are inclusive; maxConfidence
		// defaults to 100.
		minConfidence, maxConfidence int32
		reason                       string
		evidence                     map[string]string
	}{
		{
			name: "OOM kills", in: Input{Containers: []Container{with(steady, func(c *Container) { c.OOMKills = ptr(int32(2)) })}},
			want: Constrained, minConfidence: 95,
			reason: "Container app was OOM killed 2 times, so measured usage understates the need: " +
				"size with large buffers until the limits no longer hold it back.",
			evidence: map[string]string{EvidenceOOMKills: "2"},
		},
		{
			name: "at least one OOM kill", in: Input{Containers: []Container{with(steady, func(c *Container) { c.OOMKills, c.OOMKillsAtLeast = ptr(int32(1)), true })}},
			want: Constrained, minConfidence: 95,
			reason: "Container app was OOM killed at least once, so measured usage understates the need: " +
				"size with large buffers until the limits no longer hold it back.",
			evidence: map[string]string{EvidenceOOMKills: "at least 1"},
		},
		{
			name: "OOM kill and throttling of a sidecar of an autoscaled seasonal workload",
			in: Input{
				Containers: []Container{daily, with(steady, func(c *Container) {
					c.Name, c.OOMKills, c.ThrottledPercent = "agent", ptr(int32(1)), ptr(40.0)
				})},
				HPAs: []scaling.HPA{hpa(cpu70)},
			},
			want: Constrained, minConfidence: 95,
			reason: "Container agent was OOM killed once and throttled in 40% of its CPU periods, so measured usage understates the need: " +
				"size with large buffers until the limits no longer hold it back.",
			evidence: map[string]string{EvidenceOOMKills: "1", EvidenceCPUThrottledPercent: "40%"},
		},
		{
			name: "OOM kills without usage history",
			in:   Input{Containers: []Container{{Name: "app", OOMKills: ptr(int32(1))}}},
			want: Constrained, minConfidence: 95,
		},
		{
			name: "some throttling", in: Input{Containers: []Container{with(steady, func(c *Container) { c.ThrottledPercent = ptr(24.9) })}},
			want: Steady, minConfidence: 95,
		},

		{
			name: "HPA", in: Input{Containers: []Container{daily}, HPAs: []scaling.HPA{hpa(cpu70)}},
			want: HPADriven, minConfidence: 95,
			reason: "HorizontalPodAutoscaler example-api adds and removes pods to keep them at 70% CPU utilization, " +
				"so a percentile profile is enough: requests are sized to that target.",
			evidence: map[string]string{EvidenceUtilizationTarget: "70% CPU"},
		},
		{
			name: "HPA without usage history",
			in:   Input{Containers: []Container{healthy("app", nil, nil)}, HPAs: []scaling.HPA{hpa(cpu70)}},
			want: HPADriven, minConfidence: 95,
		},
		{
			name: "HPA on memory of one container",
			in: Input{Containers: []Container{steady}, HPAs: []scaling.HPA{
				hpa(autoscalingv1alpha1.UtilizationTarget{Resource: "memory", Container: "app", AverageUtilization: 80}),
			}},
			want: HPADriven, minConfidence: 95, evidence: map[string]string{EvidenceUtilizationTarget: "80% memory"},
		},
		{
			name: "HPA on an excluded container",
			in: Input{Containers: []Container{steady}, HPAs: []scaling.HPA{
				hpa(autoscalingv1alpha1.UtilizationTarget{Resource: "cpu", Container: "proxy", AverageUtilization: 80}),
			}},
			want: Steady, minConfidence: 95,
		},
		{
			name: "HPA without a utilization target", in: Input{Containers: []Container{steady}, HPAs: []scaling.HPA{hpa()}},
			want: Steady, minConfidence: 95,
		},
		{
			name: "HPA with a fixed replica count",
			in: Input{Containers: []Container{steady}, HPAs: []scaling.HPA{func() scaling.HPA {
				h := hpa(cpu70)
				h.MaxReplicas = h.MinReplicas
				return h
			}()}},
			want: Steady, minConfidence: 95,
		},
		{
			name: "competing HPAs", in: Input{Containers: []Container{steady}, HPAs: []scaling.HPA{hpa(cpu70), hpa(cpu70)}},
			want: Steady, minConfidence: 95,
		},

		{
			name: "daily cycle", in: Input{Containers: []Container{daily}},
			want: Seasonal, minConfidence: 95,
			reason: "CPU usage of container app repeats daily (24h autocorrelation 1.00) and peaks at 3.1x its daily low, " +
				"so a seasonal profile fits better than a flat percentile.",
			evidence: map[string]string{EvidenceHistory: "7.0 days", EvidenceAutocorrelation24h: "1.00", EvidenceDailySwingRatio: "3.1"},
		},
		{
			name: "weekly cycle",
			in: Input{Containers: []Container{healthy("app", history(28, func(i int) float64 {
				if hour := hourOfDay(i); isWeekday(i) && hour >= 9 && hour < 17 {
					return 3
				}
				return 1
			}), constant(28, 512*mib))}},
			want: Seasonal, minConfidence: 95,
			reason: "CPU usage of container app repeats weekly (7d autocorrelation 1.00) and peaks at 3.0x its weekly low, " +
				"so a seasonal profile fits better than a flat percentile.",
			evidence: map[string]string{EvidenceAutocorrelation7d: "1.00", EvidenceWeeklySwingRatio: "3.0"},
		},
		{
			name: "daily cycle of memory only",
			in: Input{Containers: []Container{healthy("app", constant(days, 1),
				history(days, func(i int) float64 { return (600 + 300*sine(i)) * mib }))}},
			want: Seasonal, minConfidence: 95,
		},
		{
			name: "two daily cycles are too few",
			in: Input{Containers: []Container{healthy("app", history(2, func(i int) float64 { return 1 + 0.5*sine(i) }),
				constant(2, 512*mib))}},
			want: Irregular, maxConfidence: 67,
		},
		{
			name: "busy last hour of a steady week",
			in: Input{Containers: []Container{healthy("app", history(days, func(i int) float64 {
				if i >= days*perDay-perHour {
					return 5
				}
				return 1
			}), memory)}},
			want: Irregular, reason: "CPU usage of container app is mostly steady but has rare peaks of up to 5.0x its median, so balanced buffers fit best.",
		},

		{
			name: "job every hour", in: Input{Containers: []Container{healthy("app", hourlyJob(1, 6), memory)}},
			want: Bursty, minConfidence: 95,
			reason:   "CPU usage of container app is bursty: its P99 is 6.0x its median, so limits need more headroom than requests.",
			evidence: map[string]string{EvidencePeakToMedianRatio: "6.0"},
		},
		{
			name: "idle between bursts", in: Input{Containers: []Container{healthy("app", hourlyJob(0, 0.5), memory)}},
			want: Bursty, minConfidence: 95,
		},
		{
			name: "health checks of an idle container", in: Input{Containers: []Container{healthy("app", hourlyJob(0.001, 0.009), memory)}},
			want: Steady, minConfidence: 95,
		},
		{
			name: "bursty small sidecar", in: Input{Containers: []Container{steady, healthy("agent", hourlyJob(0.01, 0.1), constant(days, 20*mib))}},
			want: Steady, minConfidence: 95,
		},
		{
			name: "bursty second container", in: Input{Containers: []Container{steady, healthy("worker", hourlyJob(0.1, 1), memory)}},
			want: Bursty, minConfidence: 95,
			reason: "CPU usage of container worker is bursty: its P99 is 10.0x its median, so limits need more headroom than requests.",
		},

		{
			name: "steady", in: Input{Containers: []Container{steady}},
			want: Steady, minConfidence: 100,
			reason: "Usage is steady: CPU usage of container app varies the most, and its P99 is only 1.0x its median, so small buffers are enough.",
		},
		{
			name: "no usage at all", in: Input{Containers: []Container{healthy("app", constant(days, 0), constant(days, 0))}},
			want: Steady, minConfidence: 95,
		},
		{
			name: "steady for two days",
			in:   Input{Containers: []Container{healthy("app", constant(2, 1), constant(2, 512*mib))}},
			want: Steady, minConfidence: 60, maxConfidence: 67,
		},
		{
			name: "memory leak",
			in: Input{Containers: []Container{healthy("app", constant(days, 1),
				history(days, func(i int) float64 { return (500 + 300*float64(i)/(days*perDay)) * mib }))}},
			want: Irregular, minConfidence: 80,
			reason: "Memory usage of container app rose by 35% of its median over the history and does not repeat, so balanced buffers fit best.",
		},
		{
			name: "varying usage",
			in: Input{Containers: []Container{healthy("app", func() []prometheus.TimeSeriesPoint {
				r := rand.New(rand.NewSource(1))
				return history(days, func(int) float64 { return 1 + 0.4*r.NormFloat64() })
			}(), memory)}},
			want: Irregular, minConfidence: 80,
			reason: "CPU usage of container app varies without repeating (P99 is 2.0x its median), so balanced buffers fit best.",
		},

		{
			name: "unknown OOM kills", in: Input{Containers: []Container{with(steady, func(c *Container) { c.OOMKills = nil })}},
			want: Steady, minConfidence: 85, maxConfidence: 85, evidence: map[string]string{EvidenceOOMKills: "unknown", EvidenceCPUThrottledPercent: ""},
		},
		{
			name: "unknown safety signals of an autoscaled workload",
			in: Input{
				Containers: []Container{steady, {Name: "worker", CPU: constant(days, 1), Memory: memory}},
				HPAs:       []scaling.HPA{hpa(cpu70)},
			},
			want: HPADriven, minConfidence: 65, maxConfidence: 65,
			evidence: map[string]string{EvidenceOOMKills: "unknown", EvidenceCPUThrottledPercent: "unknown"},
		},
		{
			name: "no memory history", in: Input{Containers: []Container{healthy("app", constant(days, 1), nil)}},
			want: Steady, minConfidence: 85, maxConfidence: 85,
			evidence: map[string]string{EvidenceMissingHistory: "memory usage of container app: no history"},
		},
		{
			name: "no containers", want: Unknown, reason: "The usage pattern is not known yet: there are no containers.",
		},
		{
			name: "no history", in: Input{Containers: []Container{healthy("app", nil, nil)}},
			want: Unknown, reason: "The usage pattern is not known yet: CPU usage of container app: no history.",
		},
		{
			name: "ten hours of history",
			in: Input{Containers: []Container{healthy("app", history(10.0/24, func(int) float64 { return 1 }),
				history(10.0/24, func(int) float64 { return mib }))}},
			want: Unknown, reason: "The usage pattern is not known yet: CPU usage of container app: history too short: 10 hours, need 24.",
		},
		{
			name: "unknown throttling is part of every reason",
			in: Input{Containers: []Container{
				{Name: "app", OOMKills: ptr(int32(1)), ThrottledPercent: ptr(0.0)}, {Name: "proxy"}, {Name: "shipper"},
			}},
			want: Constrained, minConfidence: 95, maxConfidence: 95,
			reason: "Container app was OOM killed once, so measured usage understates the need: size with large buffers until the limits no longer hold it back. " +
				"CPU throttling was not detected due to lack of signal for containers proxy, shipper.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Classify(tt.in)
			if tt.maxConfidence == 0 {
				tt.maxConfidence = 100
			}
			if tt.want == Unknown {
				tt.maxConfidence = 0
			}
			if got.Pattern != tt.want || got.Confidence < tt.minConfidence || got.Confidence > tt.maxConfidence {
				t.Errorf("got %s with confidence %d, want %s with %d to %d\n%s\n%v",
					got.Pattern, got.Confidence, tt.want, tt.minConfidence, tt.maxConfidence, got.Reason, got.Evidence)
			}
			if tt.reason != "" && got.Reason != tt.reason {
				t.Errorf("reason:\n got %s\nwant %s", got.Reason, tt.reason)
			}
			for key, want := range tt.evidence {
				if value := evidence(got, key); value != want {
					t.Errorf("evidence %s = %q, want %q", key, value, want)
				}
			}
		})
	}
}

// Any history must give a finite result, and the same one every time.
func TestClassify_AnyHistory(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	extreme := []float64{0, -1, 1e-12, 1, 1e18, math.NaN(), math.Inf(1), math.Inf(-1)}
	random := func() []prometheus.TimeSeriesPoint {
		points := history(r.Float64()*10, func(int) float64 { return r.ExpFloat64() })
		share := r.Float64() * 0.3
		for i := range points {
			if r.Float64() < share {
				points[i].Value = extreme[r.Intn(len(extreme))]
			}
			if r.Float64() < share {
				points[i].Timestamp = start + r.Int63n(864000)
			}
		}
		return points
	}
	for range 50 {
		in := Input{Containers: []Container{
			{Name: "app", CPU: random(), Memory: random()},
			healthy("agent", random(), random()),
		}}
		got := Classify(in)
		if got.Confidence < 0 || got.Confidence > 100 || got.Pattern == "" || !strings.HasSuffix(got.Reason, ".") {
			t.Fatalf("invalid result %+v", got)
		}
		for _, text := range append(got.Evidence, Evidence{Value: got.Reason}) {
			if strings.Contains(text.Value, "NaN") || strings.Contains(text.Value, "Inf") {
				t.Fatalf("not finite: %+v", got)
			}
		}
		if again := Classify(in); !reflect.DeepEqual(got, again) {
			t.Fatalf("got %+v, then %+v", got, again)
		}
	}
}

func TestProfile(t *testing.T) {
	strategies := map[string]strategy.Strategy{
		strategy.StrategyNamePercentile: strategy.NewPercentileStrategy(),
		strategy.StrategyNameDSP:        strategy.NewDSPStrategy(0),
	}
	want := map[Pattern]string{
		Constrained: strategy.StrategyNamePercentile, HPADriven: strategy.StrategyNamePercentile,
		Seasonal: strategy.StrategyNameDSP, Bursty: strategy.StrategyNamePercentile,
		Steady: strategy.StrategyNamePercentile, Irregular: strategy.StrategyNamePercentile, Unknown: strategy.StrategyNamePercentile,
	}
	for p, name := range want {
		profile := p.Profile()
		if profile.Strategy != name {
			t.Errorf("%s: strategy %s, want %s", p, profile.Strategy, name)
			continue
		}
		if err := strategies[name].ValidateFitProfileParameters(profile.Parameters); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func BenchmarkClassify_28Days(b *testing.B) {
	in := Input{Containers: []Container{healthy("app", scenarios[0].random(1, 28), scenarios[0].random(2, 28))}}
	for b.Loop() {
		Classify(in)
	}
}
