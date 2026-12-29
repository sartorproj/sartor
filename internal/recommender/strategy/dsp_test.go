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

package strategy

import (
	"context"
	"encoding/json"
	"math"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

func calculateDSP(t *testing.T, m prometheus.ContainerMetrics, current autoscalingv1alpha1.ResourceRequirements, config StrategyConfig) Recommendation {
	t.Helper()
	recs, err := NewDSPStrategy(0).Calculate(context.Background(), []prometheus.ContainerMetrics{m},
		map[string]autoscalingv1alpha1.ResourceRequirements{m.ContainerName: current}, config)
	if err != nil {
		t.Fatalf("Calculate: %v", err)
	}
	if len(recs) != 1 || recs[0].ContainerName != m.ContainerName || recs[0].Method != StrategyNameDSP {
		t.Fatalf("unexpected recommendations: %+v", recs)
	}
	assertValidRecommendation(t, recs[0])
	return recs[0]
}

// assertCPUBetween checks a CPU quantity in cores.
func assertCPUBetween(t *testing.T, what string, got, lo, hi float64) {
	t.Helper()
	if got < lo || got > hi {
		t.Errorf("%s = %.3f, want between %.3f and %.3f", what, got, lo, hi)
	}
}

// The recommendation used to be computed from a synthetic series at the P95
// and P99, whatever the usage history was.
func TestDSPStrategy_UsesHistory(t *testing.T) {
	sine := usage(week5m, 1, func(i int, _ *rand.Rand) float64 { return 1 + dailyWave(i) })
	m := prometheus.ContainerMetrics{
		ContainerName: "app",
		P95CPU:        qty("400m"), P99CPU: qty("500m"),
		P95Memory: qty("512Mi"), P99Memory: qty("600Mi"),
		CPUHistory: sine, MemoryHistory: scaled(sine, 512*mib),
	}
	for _, method := range []string{methodFFT, methodMaxValue} {
		t.Run(method, func(t *testing.T) {
			rec := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{Parameters: map[string]interface{}{"method": method}})
			// The P95 of the sine is 1.99 and its maximum 2, plus the 20% margin.
			assertCPUBetween(t, "requests.cpu", rec.Requests.CPU.AsApproximateFloat64(), 2.35, 2.42)
			assertCPUBetween(t, "limits.cpu", rec.Limits.CPU.AsApproximateFloat64(), 2.38, 2.42)
			assertCPUBetween(t, "requests.memory in units of 512Mi", rec.Requests.Memory.AsApproximateFloat64()/(512*mib), 2.35, 2.42)
			assertCPUBetween(t, "limits.memory in units of 512Mi", rec.Limits.Memory.AsApproximateFloat64()/(512*mib), 2.38, 2.42)
			if rec.Metadata["cpu_period"] != "24h0m0s" || rec.Metadata["memory_period"] != "24h0m0s" || rec.Confidence < 0.9 {
				t.Errorf("metadata %v confidence %v", rec.Metadata, rec.Confidence)
			}
		})
	}
}

// The maxValue method used to read its P95 from the unsorted cycle, so a
// workload that is idle at that position got a request of zero.
func TestDSPStrategy_MaxValueSortsTheCycle(t *testing.T) {
	idleAtNight := usage(week5m, 1, func(i int, _ *rand.Rand) float64 {
		if i%samplesPerDay >= samplesPerDay/2 {
			return 0
		}
		return 0.4
	})
	m := historyMetrics(idleAtNight, scaled(idleAtNight, 1024*mib))
	rec := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{Parameters: map[string]interface{}{"method": methodMaxValue}})
	assertQty(t, "requests.cpu", rec.Requests.CPU, "480m")
	assertQty(t, "limits.cpu", rec.Limits.CPU, "480m")
	if rec.Metadata["cpu_period"] != "24h0m0s" {
		t.Errorf("metadata %v", rec.Metadata)
	}
}

func TestDSPStrategy_Predictions(t *testing.T) {
	gappy := append(append([]prometheus.TimeSeriesPoint{}, dailySeries[:900]...), dailySeries[930:]...)
	sparse := make([]prometheus.TimeSeriesPoint, 0, len(dailySeries))
	for i, p := range dailySeries {
		if i%10 == 3 {
			p.Value = math.NaN()
		}
		sparse = append(sparse, p)
	}
	shuffled := append([]prometheus.TimeSeriesPoint{}, dailySeries...)
	rand.New(rand.NewSource(1)).Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })

	tests := []struct {
		name    string
		history []prometheus.TimeSeriesPoint
		params  map[string]interface{}
		period  time.Duration
		// The range of the predicted P95 and maximum, without margin.
		p95, max [2]float64
	}{
		{name: "noisy daily", history: dailySeries, period: arimaDay, p95: [2]float64{1.45, 1.6}, max: [2]float64{1.5, 1.65}},
		{name: "weekly", history: weeklySeries, period: arimaWeek, p95: [2]float64{1.2, 1.4}, max: [2]float64{1.28, 1.45}},
		{name: "daily with a trend", history: trendDailySeries, period: arimaDay, p95: [2]float64{2.1, 2.5}, max: [2]float64{2.2, 2.6}},
		{name: "one gap", history: gappy, period: arimaDay, p95: [2]float64{1.45, 1.6}, max: [2]float64{1.5, 1.65}},
		{name: "scattered invalid samples", history: sparse, period: arimaDay, p95: [2]float64{1.45, 1.6}, max: [2]float64{1.5, 1.65}},
		{name: "unsorted", history: shuffled, period: arimaDay, p95: [2]float64{1.45, 1.6}, max: [2]float64{1.5, 1.65}},
		{name: "configured period", history: dailySeries, params: map[string]interface{}{"period": 2 * 86400.0}, period: 2 * arimaDay,
			p95: [2]float64{1.45, 1.6}, max: [2]float64{1.5, 1.65}},
		{name: "configured period without a pattern", history: noiseSeries, params: map[string]interface{}{"period": 86400.0}, period: arimaDay,
			p95: [2]float64{1, 1.3}, max: [2]float64{1, 1.4}},
	}
	for _, tt := range tests {
		for _, method := range []string{methodFFT, methodMaxValue} {
			t.Run(tt.name+" "+method, func(t *testing.T) {
				parameters := map[string]interface{}{"method": method}
				for k, v := range tt.params {
					parameters[k] = v
				}
				params, err := parseDSPParameters(parameters)
				if err != nil {
					t.Fatal(err)
				}
				p, err := NewDSPStrategy(0).predict(tt.history, params, StrategyConfig{})
				if err != nil {
					t.Fatal(err)
				}
				if p.period != tt.period || p.interval != 5*time.Minute || p.confidence <= 0 || p.confidence > 1 {
					t.Errorf("prediction %+v, want period %s", p, tt.period)
				}
				// Every cycle's noise counts for maxValue, so it is higher.
				slack := 0.0
				if method == methodMaxValue {
					slack = 0.1
				}
				assertCPUBetween(t, "P95", p.p95, tt.p95[0], tt.p95[1]+slack)
				assertCPUBetween(t, "maximum", p.max, tt.max[0], tt.max[1]+slack)
			})
		}
	}
}

// A window that ends on a weekend must not size a workload that is busy on
// weekdays for its idle days, even if only the daily cycle is detected.
func TestDSPStrategy_WeekendDoesNotShrinkWeekdays(t *testing.T) {
	office := usage(week5m, 1, func(i int, _ *rand.Rand) float64 {
		if hour := i % samplesPerDay / 12; i/samplesPerDay < 5 && hour >= 9 && hour < 17 {
			return 0.9
		}
		return 0.1
	})
	rec := calculateDSP(t, historyMetrics(office, nil), autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{})
	if rec.Metadata["cpu_period"] != "24h0m0s" {
		t.Fatalf("metadata %v", rec.Metadata)
	}
	assertCPUBetween(t, "requests.cpu", rec.Requests.CPU.AsApproximateFloat64(), 0.9, 1.4)
}

func TestDSPStrategy_MeasuredUsageIsTheFloor(t *testing.T) {
	m := historyMetrics(dailySeries, scaled(dailySeries, 512*mib))
	m.P95CPU, m.P99CPU = qty("5"), qty("10")
	rec := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{})
	assertQty(t, "requests.cpu", rec.Requests.CPU, "6")
	assertQty(t, "limits.cpu", rec.Limits.CPU, "12")
	first := rec.Explanation.Steps(CPURequest)[0]
	if first.Key != "p95" || !strings.Contains(first.Label, "above the") || !strings.Contains(first.Label, "predicted by the dsp strategy") {
		t.Errorf("first step = %+v", first)
	}
	if got := rec.Explanation.Steps(MemoryRequest)[0].Key; got != "dspPrediction" {
		t.Errorf("memory starts from %s, want the prediction", got)
	}
}

func TestDSPStrategy_Fallback(t *testing.T) {
	gappy := append(append([]prometheus.TimeSeriesPoint{}, dailySeries[:900]...), dailySeries[1500:]...)
	constant := func(v float64) []prometheus.TimeSeriesPoint {
		return usage(week5m, 0, func(int, *rand.Rand) float64 { return v })
	}
	tests := []struct {
		name    string
		history []prometheus.TimeSeriesPoint
		params  map[string]interface{}
		reason  string
	}{
		{name: "no history", reason: "no usage history"},
		{name: "too few samples", history: dailySeries[:10], reason: "history too short: 10 valid samples, need 48"},
		{name: "window of two days", history: dailySeries[:2*samplesPerDay], reason: "no pattern repeats at least 3 times in 48h0m0s of usage"},
		{name: "flat", history: constant(0.25), reason: "no pattern repeats"},
		{name: "all zero", history: constant(0), reason: "no pattern repeats"},
		{name: "all zero with a configured period", history: constant(0), params: map[string]interface{}{"period": 86400.0}, reason: "the predicted cycle has no usage"},
		{name: "trend", history: trendSeries, reason: "no pattern repeats"},
		{name: "noise", history: noiseSeries, reason: "no pattern repeats"},
		{name: "too many gaps", history: gappy, reason: "too many gaps"},
		{name: "only invalid samples", history: constant(math.NaN()), reason: "history too short: 0 valid samples"},
		{name: "out of range", history: scaled(dailySeries, 1e20), reason: "out of range"},
		{name: "configured period longer than half the history", history: dailySeries, params: map[string]interface{}{"period": 4 * 86400.0},
			reason: "history too short: 168h0m0s covers less than 2 cycles of the configured 96h0m0s period"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := historyMetrics(tt.history, tt.history)
			config := StrategyConfig{Intent: autoscalingv1alpha1.IntentCritical, Parameters: tt.params}
			assertPercentileFallback(t, m, config, config, tt.reason)
		})
	}

	t.Run("invalid parameters", func(t *testing.T) {
		m := historyMetrics(dailySeries, dailySeries)
		assertPercentileFallback(t, m,
			StrategyConfig{Parameters: map[string]interface{}{"method": "magic", "requestsBufferPercent": -10.0}},
			StrategyConfig{}, "invalid dsp parameters: method must be")
	})

	t.Run("per resource", func(t *testing.T) {
		rec := calculateDSP(t, historyMetrics(dailySeries, dailySeries[:10]), autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{})
		if _, ok := rec.Metadata["cpu_period"]; !ok || rec.Metadata["cpu_fallback"] != nil {
			t.Errorf("cpu should be predicted: %v", rec.Metadata)
		}
		if _, ok := rec.Metadata["memory_fallback"]; !ok || rec.Confidence != 0.8 {
			t.Errorf("memory should fall back: %v confidence %v", rec.Metadata, rec.Confidence)
		}
		assertQty(t, "requests.memory", rec.Requests.Memory, "120Mi")
		assertQty(t, "limits.memory", rec.Limits.Memory, "260Mi")
	})
}

// assertPercentileFallback checks that dsp recommends the same as the
// percentile strategy with its buffers, and explains why.
func assertPercentileFallback(t *testing.T, m prometheus.ContainerMetrics, config, percentileConfig StrategyConfig, reason string) {
	t.Helper()
	rec := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, config)
	want := calculatePercentile(t, m, autoscalingv1alpha1.ResourceRequirements{}, percentileConfig)
	assertQty(t, "requests.cpu", rec.Requests.CPU, want.Requests.CPU.String())
	assertQty(t, "limits.cpu", rec.Limits.CPU, want.Limits.CPU.String())
	assertQty(t, "requests.memory", rec.Requests.Memory, want.Requests.Memory.String())
	assertQty(t, "limits.memory", rec.Limits.Memory, want.Limits.Memory.String())
	for _, res := range []string{resourceTypeCPU, resourceTypeMemory} {
		if got, _ := rec.Metadata[res+"_fallback"].(string); !strings.HasPrefix(got, "percentile: ") || !strings.Contains(got, reason) {
			t.Errorf("%s_fallback = %q, want reason containing %q", res, got, reason)
		}
	}
	for v := Value(0); v < numValues; v++ {
		got, wanted := rec.Explanation.Steps(v), want.Explanation.Steps(v)
		if stepKeys(got) != stepKeys(wanted) {
			t.Errorf("value %d steps %s, want %s", v, stepKeys(got), stepKeys(wanted))
		}
		if !strings.Contains(got[0].Label, reason) {
			t.Errorf("value %d label %q does not explain the fallback", v, got[0].Label)
		}
	}
}

// A request must never be zero while the workload uses the resource,
// whatever the history, method and parameters are.
func TestDSPStrategy_RequestIsNeverZero(t *testing.T) {
	g := randomInputs{r: rand.New(rand.NewSource(7))}
	r := g.r
	predicted := 0
	const iterations = 400
	for i := 0; i < iterations; i++ {
		n := r.Intn(2500)
		period := 4 + r.Intn(500)
		busy := r.Float64()
		scale := math.Pow(10, float64(r.Intn(7)-4))
		noise := r.Float64() * 0.3
		invalid := r.Float64() * 0.1
		history := usage(n, int64(i), func(j int, r *rand.Rand) float64 {
			if r.Float64() < invalid {
				return []float64{math.NaN(), math.Inf(1), -1, 0}[r.Intn(4)]
			}
			if float64(j%period) >= busy*float64(period) {
				return 0
			}
			return math.Max(0, scale*(1+noise*r.NormFloat64()))
		})
		m := g.metrics()
		m.CPUHistory, m.MemoryHistory = history, scaled(history, 100*mib)
		config := StrategyConfig{Parameters: map[string]interface{}{
			"method":                 []string{methodFFT, methodMaxValue}[r.Intn(2)],
			"marginFraction":         float64(r.Intn(3)),
			"lowAmplitudeThreshold":  float64(r.Intn(100)),
			"highFrequencyThreshold": []float64{0, 0.00005, 0.0003, 0.05}[r.Intn(4)],
			"minNumOfSpectrumItems":  0.0,
			"maxNumOfSpectrumItems":  float64(r.Intn(30)),
		}, EnableOutlierRemoval: r.Intn(2) == 0, EnableNormalization: r.Intn(2) == 0}
		if r.Intn(3) == 0 {
			config.Parameters["period"] = float64(600 + r.Intn(200000))
		}
		rec := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, config)
		if _, ok := rec.Metadata["cpu_period"]; ok {
			predicted++
			if rec.Requests.CPU == nil || rec.Requests.CPU.Sign() <= 0 {
				t.Fatalf("iteration %d: predicted requests.cpu = %s: %v", i, rec.Requests.CPU, rec.Metadata)
			}
		}
		if m.P95CPU != nil && m.P95CPU.Sign() > 0 && rec.Requests.CPU.Cmp(*m.P95CPU) < 0 {
			t.Fatalf("iteration %d: requests.cpu = %s is below the P95 %s: %v", i, rec.Requests.CPU, m.P95CPU, rec.Metadata)
		}
		if m.P95Memory != nil && m.P95Memory.Sign() > 0 && rec.Requests.Memory.Cmp(*m.P95Memory) < 0 {
			t.Fatalf("iteration %d: requests.memory = %s is below the P95 %s: %v", i, rec.Requests.Memory, m.P95Memory, rec.Metadata)
		}
	}
	if predicted < iterations/4 {
		t.Errorf("only %d of %d inputs were predicted", predicted, iterations)
	}
}

func TestDSPStrategy_PostProcessing(t *testing.T) {
	m := historyMetrics(dailySeries, scaled(dailySeries, 512*mib))

	t.Run("gradual change from current resources", func(t *testing.T) {
		current := autoscalingv1alpha1.ResourceRequirements{
			Requests: &autoscalingv1alpha1.ResourceValues{CPU: qty("100m"), Memory: qty("100Mi")},
		}
		rec := calculateDSP(t, m, current, StrategyConfig{})
		assertQty(t, "requests.cpu", rec.Requests.CPU, "150m")
		assertQty(t, "requests.memory", rec.Requests.Memory, "150Mi")
	})
	t.Run("minimum safety rails", func(t *testing.T) {
		rec := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{SafetyRails: SafetyRailsConfig{
			MinCPU: qty("4"), MinMemory: qty("4Gi"),
		}})
		assertQty(t, "requests.cpu", rec.Requests.CPU, "4")
		assertQty(t, "limits.cpu", rec.Limits.CPU, "4")
		assertQty(t, "requests.memory", rec.Requests.Memory, "4Gi")
		assertQty(t, "limits.memory", rec.Limits.Memory, "4Gi")
	})
	t.Run("maximum safety rails", func(t *testing.T) {
		rec := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{SafetyRails: SafetyRailsConfig{
			MaxCPU: qty("1"), MaxMemory: qty("256Mi"),
		}})
		assertQty(t, "requests.cpu", rec.Requests.CPU, "1")
		assertQty(t, "limits.cpu", rec.Limits.CPU, "1")
		assertQty(t, "requests.memory", rec.Requests.Memory, "256Mi")
		assertQty(t, "limits.memory", rec.Limits.Memory, "256Mi")
		if !rec.Capped {
			t.Error("expected capped recommendation")
		}
	})
	t.Run("quota", func(t *testing.T) {
		rec := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{ResourceQuota: &ResourceQuotaConfig{
			CPULimit: qty("1m"), MemoryLimit: qty("1Ki"),
		}})
		assertQty(t, "limits.cpu", rec.Limits.CPU, "1m")
		assertQty(t, "limits.memory", rec.Limits.Memory, "1Ki")
		if rec.CappedReason != cappedAtQuotaMemory {
			t.Errorf("capped reason = %q", rec.CappedReason)
		}
	})
	t.Run("margin replaces the intent buffers", func(t *testing.T) {
		config := StrategyConfig{Intent: autoscalingv1alpha1.IntentCritical, Parameters: map[string]interface{}{"marginFraction": 0.0, "requestsBufferPercent": 80.0}}
		rec := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, config)
		assertCPUBetween(t, "requests.cpu", rec.Requests.CPU.AsApproximateFloat64(), 1.45, 1.6)
		if rec.Metadata["requests_buffer_percent"] != 0.0 {
			t.Errorf("metadata %v", rec.Metadata)
		}
	})
}

func TestDSPStrategy_Preprocessing(t *testing.T) {
	m := historyMetrics(dailySeries, scaled(dailySeries, 512*mib))
	plain := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{})
	if _, ok := plain.Metadata["cpu_peaks"]; ok {
		t.Error("peaks are only counted when peak detection is enabled")
	}
	// Normalized usage has no unit, so it cannot be recommended.
	all := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{EnablePeakDetection: true, EnableNormalization: true})
	if _, ok := all.Metadata["cpu_peaks"]; !ok {
		t.Error("peak detection metadata missing")
	}
	assertQty(t, "requests.cpu", all.Requests.CPU, plain.Requests.CPU.String())
	assertQty(t, "limits.memory", all.Limits.Memory, plain.Limits.Memory.String())

	spiky := append([]prometheus.TimeSeriesPoint{}, dailySeries...)
	spiky[700].Value = 50
	m.CPUHistory = spiky
	params := map[string]interface{}{"method": methodMaxValue}
	with := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{Parameters: params, EnableOutlierRemoval: true})
	if limit := with.Limits.CPU.AsApproximateFloat64(); limit > 10 {
		t.Errorf("limits.cpu = %v, want the single spike removed", limit)
	}
}

func TestDSPStrategy_Deterministic(t *testing.T) {
	m := historyMetrics(dailySeries, scaled(weeklySeries, 512*mib))
	first := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{})
	for i := 0; i < 5; i++ {
		again := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{})
		assertQty(t, "requests.cpu", again.Requests.CPU, first.Requests.CPU.String())
		assertQty(t, "limits.memory", again.Limits.Memory, first.Limits.Memory.String())
	}
}

func TestDSPStrategy_ParametersFromJSON(t *testing.T) {
	want := dspParams{method: methodMaxValue, marginFraction: 1, period: 12 * time.Hour}
	want.filter.MinAmplitude, want.filter.MaxFrequency = 2, 1
	want.filter.MinItems, want.filter.MaxItems = 3, 7

	// Every number is whole, so decoders may return integers for all of them.
	raw := `{"method":"maxValue","marginFraction":1,"period":43200,"lowAmplitudeThreshold":2,
		"highFrequencyThreshold":1,"minNumOfSpectrumItems":3,"maxNumOfSpectrumItems":7,"enablePeakDetection":true}`
	decoded := map[string]map[string]interface{}{"float64": {}, "json.Number": {}, "int64": {}, "int": {}}
	if err := json.Unmarshal([]byte(raw), ptr(decoded["float64"])); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(ptr(decoded["json.Number"])); err != nil {
		t.Fatal(err)
	}
	for key, value := range decoded["float64"] {
		if f, ok := value.(float64); ok {
			decoded["int64"][key], decoded["int"][key] = int64(f), int(f)
		} else {
			decoded["int64"][key], decoded["int"][key] = value, value
		}
	}
	for name, parameters := range decoded {
		got, err := parseDSPParameters(parameters)
		if err != nil || got != want {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, want)
		}
	}

	defaults, err := parseDSPParameters(nil)
	if err != nil || defaults.method != methodFFT || defaults.marginFraction != 0.2 || defaults.period != 0 ||
		defaults.filter.MinItems != 10 || defaults.filter.MaxItems != 20 {
		t.Errorf("defaults = %+v, %v", defaults, err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestDSPStrategy_ValidateFitProfileParameters(t *testing.T) {
	tests := []struct {
		name    string
		params  map[string]interface{}
		wantErr string
	}{
		{name: "nil"},
		{name: "valid fft", params: map[string]interface{}{"method": methodFFT, "marginFraction": 0.2, "minNumOfSpectrumItems": 5.0, "maxNumOfSpectrumItems": 10.0}},
		{name: "valid max value", params: map[string]interface{}{"method": methodMaxValue}},
		{name: "only the maximum below the default minimum", params: map[string]interface{}{"maxNumOfSpectrumItems": 5.0}},
		{name: "unknown parameters are ignored", params: map[string]interface{}{"enableNormalization": true, "windowSize": 3.0}},
		{name: "unknown method", params: map[string]interface{}{"method": "magic"}, wantErr: "method must be 'fft' or 'maxValue', got magic"},
		{name: "method not a string", params: map[string]interface{}{"method": 1.0}, wantErr: "method must be"},
		{name: "margin too large", params: map[string]interface{}{"marginFraction": 2.5}, wantErr: "marginFraction must be between 0 and 2"},
		{name: "margin as string", params: map[string]interface{}{"marginFraction": "0.2"}, wantErr: "marginFraction must be a number"},
		{name: "integer margin too large", params: map[string]interface{}{"marginFraction": int64(3)}, wantErr: "marginFraction must be between"},
		{name: "negative amplitude threshold", params: map[string]interface{}{"lowAmplitudeThreshold": -1.0}, wantErr: "lowAmplitudeThreshold"},
		{name: "frequency threshold above one", params: map[string]interface{}{"highFrequencyThreshold": 1.5}, wantErr: "highFrequencyThreshold"},
		{name: "min spectrum items out of range", params: map[string]interface{}{"minNumOfSpectrumItems": 101.0}, wantErr: "minNumOfSpectrumItems"},
		{name: "max spectrum items out of range", params: map[string]interface{}{"maxNumOfSpectrumItems": -1.0}, wantErr: "maxNumOfSpectrumItems"},
		{name: "fractional spectrum items", params: map[string]interface{}{"minNumOfSpectrumItems": 5.5}, wantErr: "minNumOfSpectrumItems must be a whole number"},
		{name: "min greater than max", params: map[string]interface{}{"minNumOfSpectrumItems": 20.0, "maxNumOfSpectrumItems": 10.0}, wantErr: "(20) must be <= maxNumOfSpectrumItems (10)"},
		{name: "period too short", params: map[string]interface{}{"period": 60.0}, wantErr: "period must be between 600"},
		{name: "period too long", params: map[string]interface{}{"period": 1e9}, wantErr: "period must be between"},
		{name: "negative buffer", params: map[string]interface{}{"limitsBufferPercent": -1.0}, wantErr: "limitsBufferPercent must be between"},
	}
	s := NewDSPStrategy(0)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.ValidateFitProfileParameters(tt.params)
			if (err != nil) != (tt.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
			if err := s.ValidateConfig(StrategyConfig{Parameters: tt.params}); err != nil {
				t.Errorf("invalid parameters must not fail an analysis: %v", err)
			}
		})
	}
}

func TestDSPStrategy_SampleFitProfile(t *testing.T) {
	raw, err := os.ReadFile("../../../config/samples/fitprofile-dsp-fft.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(raw), "\n---") {
		var profile autoscalingv1alpha1.FitProfile
		if err := yaml.Unmarshal([]byte(doc), &profile); err != nil {
			t.Fatal(err)
		}
		if profile.Spec.Strategy != StrategyNameDSP || profile.Spec.Parameters == nil {
			continue
		}
		var parameters map[string]interface{}
		if err := json.Unmarshal(profile.Spec.Parameters.Raw, &parameters); err != nil {
			t.Fatal(err)
		}
		if err := NewDSPStrategy(0).ValidateFitProfileParameters(parameters); err != nil {
			t.Errorf("%s: %v", profile.Name, err)
		}
	}
}

func TestDSPStrategy_DefaultSpecAndHistoryStep(t *testing.T) {
	s := NewDSPStrategy(0)
	if s.Name() != StrategyNameDSP || s.sampleInterval != DefaultDSPSampleInterval {
		t.Errorf("name %s interval %s", s.Name(), s.sampleInterval)
	}
	var _ HistoryStrategy = s

	spec := s.GetDefaultFitProfileSpec()
	properties, _ := spec.ParametersSchema["properties"].(map[string]interface{})
	if spec.Strategy != StrategyNameDSP || len(properties) != 10 {
		t.Errorf("unexpected spec: %+v", spec)
	}
	for key := range spec.ExampleParameters {
		if _, ok := properties[key]; !ok {
			t.Errorf("parameter %s missing from the schema", key)
		}
	}
	if err := s.ValidateFitProfileParameters(spec.ExampleParameters); err != nil {
		t.Errorf("example parameters must be valid: %v", err)
	}

	for window, want := range map[time.Duration]time.Duration{
		7 * 24 * time.Hour:  5 * time.Minute,
		28 * 24 * time.Hour: 5 * time.Minute,
		90 * 24 * time.Hour: 778 * time.Second,
	} {
		if got := s.HistoryStep(window); got != want || window/got > prometheus.MaxHistoryPoints {
			t.Errorf("HistoryStep(%s) = %s, want %s", window, got, want)
		}
	}
}

func TestDSPStrategy_GetChartLines(t *testing.T) {
	s := NewDSPStrategy(0)
	metrics := []prometheus.ContainerMetrics{historyMetrics(dailySeries, noiseSeries)}
	recs := []Recommendation{{ContainerName: "app"}, {ContainerName: "missing"}}
	lines, err := s.GetChartLines(context.Background(), metrics, nil, recs, StrategyConfig{})
	if err != nil {
		t.Fatal(err)
	}
	last := dailySeries[len(dailySeries)-1].Timestamp
	for _, name := range []string{"cpu_predicted_requests", "cpu_predicted_limits", "cpu_min", "cpu_max"} {
		if len(lines[name]) != 1 || lines[name][last] <= 0 {
			t.Errorf("line %s = %v, want one point at %d", name, lines[name], last)
		}
	}
	if lines["cpu_max"][last] != peakOf(dailySeries) {
		t.Errorf("cpu_max = %v", lines["cpu_max"])
	}
	if len(lines) != 4 {
		t.Errorf("memory has no prediction to chart: %v", lines)
	}
	if _, err := s.GetChartLines(context.Background(), metrics, nil, recs, StrategyConfig{Parameters: map[string]interface{}{"method": "magic"}}); err == nil {
		t.Error("expected an error for invalid parameters")
	}
}
