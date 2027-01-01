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
	"reflect"
	"strings"
	"testing"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

// assertExplained checks that every value of rec has steps, that the output
// of the last step is the value and that values without a recommendation
// have no steps.
func assertExplained(t *testing.T, rec Recommendation) {
	t.Helper()
	for _, v := range Values {
		val := v.Get(&rec)
		steps := rec.Explanation.Steps(v)
		if val == nil {
			if len(steps) > 0 {
				t.Errorf("%s is not recommended but has steps %+v", v, steps)
			}
			continue
		}
		if len(steps) == 0 {
			t.Errorf("%s = %s has no steps", v, val)
			continue
		}
		if want, got := QuantityValue("", v.Resource(), val), steps[len(steps)-1].Output; got != want {
			t.Errorf("last step of %s = %+v, want the value %+v", v, got, want)
		}
		for _, s := range steps {
			if s.Key == "" || s.Label == "" || s.Basis == "" {
				t.Errorf("incomplete step of %s: %+v", v, s)
			}
		}
	}
}

func stepKeys(steps []autoscalingv1alpha1.CalculationStep) string {
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		out = append(out, s.Key+"="+s.Output.Value+":"+string(s.Basis))
	}
	return strings.Join(out, " ")
}

func calculatePercentile(t *testing.T, m prometheus.ContainerMetrics, current autoscalingv1alpha1.ResourceRequirements, config StrategyConfig) Recommendation {
	t.Helper()
	recs, err := NewPercentileStrategy().Calculate(context.Background(), []prometheus.ContainerMetrics{m},
		map[string]autoscalingv1alpha1.ResourceRequirements{m.ContainerName: current}, config)
	if err != nil || len(recs) != 1 {
		t.Fatalf("Calculate: %v %+v", err, recs)
	}
	assertExplained(t, recs[0])
	return recs[0]
}

func TestExplain_Percentile(t *testing.T) {
	tests := []struct {
		name    string
		metrics prometheus.ContainerMetrics
		current autoscalingv1alpha1.ResourceRequirements
		config  StrategyConfig
		want    map[Value]string
	}{
		{
			name:    "buffers",
			metrics: sampleMetrics(),
			want: map[Value]string{
				CPURequest:    "p95=100:busiestPod requestsBuffer=120:busiestPod",
				CPULimit:      "p99=200:busiestPod limitsBuffer=260:busiestPod",
				MemoryRequest: "p95=104857600:busiestPod requestsBuffer=125829120:busiestPod",
				MemoryLimit:   "p99=209715200:busiestPod limitsBuffer=272629760:busiestPod",
			},
		},
		{
			name:    "max change from the current value",
			metrics: sampleMetrics(),
			current: autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: qty("1")}},
			want: map[Value]string{
				CPURequest: "p95=100:busiestPod requestsBuffer=120:busiestPod maxChange=500:rule",
				CPULimit:   "p99=200:busiestPod limitsBuffer=260:busiestPod limitCoversRequest=500:rule",
			},
		},
		{
			name:    "min rails",
			metrics: sampleMetrics(),
			config:  StrategyConfig{SafetyRails: SafetyRailsConfig{MinCPU: qty("500m"), MinMemory: qty("512Mi")}},
			want: map[Value]string{
				CPURequest:  "p95=100:busiestPod requestsBuffer=120:busiestPod minCPU=500:rule",
				CPULimit:    "p99=200:busiestPod limitsBuffer=260:busiestPod minCPU=500:rule",
				MemoryLimit: "p99=209715200:busiestPod limitsBuffer=272629760:busiestPod minMemory=536870912:rule",
			},
		},
		{
			name:    "max rails",
			metrics: sampleMetrics(),
			config:  StrategyConfig{SafetyRails: SafetyRailsConfig{MaxCPU: qty("150m")}},
			want: map[Value]string{
				CPURequest: "p95=100:busiestPod requestsBuffer=120:busiestPod",
				CPULimit:   "p99=200:busiestPod limitsBuffer=260:busiestPod maxCPU=150:rule",
			},
		},
		{
			name:    "quota",
			metrics: sampleMetrics(),
			config:  StrategyConfig{ResourceQuota: &ResourceQuotaConfig{CPULimit: qty("100m")}},
			want: map[Value]string{
				CPURequest: "p95=100:busiestPod requestsBuffer=120:busiestPod resourceQuota=100:rule",
				CPULimit:   "p99=200:busiestPod limitsBuffer=260:busiestPod resourceQuota=100:rule",
			},
		},
		{
			name:    "limit raised to the request",
			metrics: prometheus.ContainerMetrics{ContainerName: "app", P95CPU: qty("100m"), P99CPU: qty("100m")},
			config: StrategyConfig{Parameters: map[string]interface{}{
				"requestsBufferPercent": 50.0, "limitsBufferPercent": 0.0, "maxChangePercent": 100.0,
			}},
			want: map[Value]string{
				CPURequest:    "p95=100:busiestPod requestsBuffer=150:busiestPod",
				CPULimit:      "p99=100:busiestPod limitsBuffer=100:busiestPod limitCoversRequest=150:rule",
				MemoryRequest: "",
				MemoryLimit:   "",
			},
		},
		{
			name: "memory only",
			metrics: prometheus.ContainerMetrics{ContainerName: "app",
				P95Memory: qty("100Mi"), P99Memory: qty("100Mi")},
			want: map[Value]string{CPURequest: "", CPULimit: "", MemoryRequest: "p95=104857600:busiestPod requestsBuffer=125829120:busiestPod"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := calculatePercentile(t, tt.metrics, tt.current, tt.config)
			for v, want := range tt.want {
				if got := stepKeys(rec.Explanation.Steps(v)); got != want {
					t.Errorf("%s steps:\n got %s\nwant %s", v, got, want)
				}
			}
		})
	}
}

func TestExplain_PercentileInputs(t *testing.T) {
	rec := calculatePercentile(t, sampleMetrics(), autoscalingv1alpha1.ResourceRequirements{
		Requests: &autoscalingv1alpha1.ResourceValues{CPU: qty("1")},
	}, StrategyConfig{})
	steps := rec.Explanation.Steps(CPURequest)
	if len(steps) != 3 {
		t.Fatalf("steps = %+v", steps)
	}
	if !strings.Contains(steps[0].Label, "P95 CPU usage of the busiest pod") {
		t.Errorf("source label = %q", steps[0].Label)
	}
	wantBuffer := []autoscalingv1alpha1.StepValue{
		{Name: "usage", Value: "100", Unit: autoscalingv1alpha1.StepUnitMillicores},
		{Name: "buffer", Value: "20", Unit: autoscalingv1alpha1.StepUnitPercent},
	}
	if !reflect.DeepEqual(steps[1].Inputs, wantBuffer) {
		t.Errorf("buffer inputs = %+v", steps[1].Inputs)
	}
	if steps[1].Label != "Added the 20% requests buffer" {
		t.Errorf("buffer label = %q", steps[1].Label)
	}
	wantChange := []autoscalingv1alpha1.StepValue{
		{Name: "value", Value: "120", Unit: autoscalingv1alpha1.StepUnitMillicores},
		{Name: "current", Value: "1000", Unit: autoscalingv1alpha1.StepUnitMillicores},
		{Name: "maxChange", Value: "50", Unit: autoscalingv1alpha1.StepUnitPercent},
	}
	if !reflect.DeepEqual(steps[2].Inputs, wantChange) {
		t.Errorf("max change inputs = %+v", steps[2].Inputs)
	}
}

func TestExplain_DSP(t *testing.T) {
	m := historyMetrics(dailySeries, nil)
	rec := calculateDSP(t, m, autoscalingv1alpha1.ResourceRequirements{},
		StrategyConfig{SafetyRails: SafetyRailsConfig{MinCPU: qty("20")}})
	steps := rec.Explanation.Steps(CPURequest)
	if len(steps) != 3 || steps[0].Key != "dspPrediction" || steps[1].Key != "requestsBuffer" || steps[2].Key != "minCPU" {
		t.Fatalf("steps = %s", stepKeys(steps))
	}
	if steps[0].Basis != autoscalingv1alpha1.StepBasisBusiestPod || !strings.Contains(steps[0].Label, "P95 of the next cycle of 24 hours") {
		t.Errorf("first step = %+v", steps[0])
	}
	if steps[1].Label != "Added the 20% margin" {
		t.Errorf("margin label = %q", steps[1].Label)
	}
	if last := steps[2]; last.Output.Value != "20000" {
		t.Errorf("last step = %+v", last)
	}
	if first := rec.Explanation.Steps(CPULimit)[0]; first.Key != "dspPredictionMax" || !strings.HasPrefix(first.Label, "Maximum of") {
		t.Errorf("first limit step = %+v", first)
	}
	first := rec.Explanation.Steps(MemoryRequest)[0]
	if first.Key != "p95" || !strings.HasSuffix(first.Label, "because the dsp strategy cannot predict from the usage history: no usage history") {
		t.Errorf("fallback step = %+v", first)
	}
}

func TestExplain_ARIMA(t *testing.T) {
	rec := calculateARIMA(t, historyMetrics(dailySeries, dailySeries), autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{})
	steps := rec.Explanation.Steps(CPURequest)
	if len(steps) < 2 || steps[0].Key != "forecastUpperBound" || steps[0].Basis != autoscalingv1alpha1.StepBasisBusiestPod {
		t.Fatalf("steps = %+v", steps)
	}
	if !strings.Contains(steps[0].Label, "prediction interval") || !strings.Contains(steps[0].Label, "busiest pod") {
		t.Errorf("label = %q", steps[0].Label)
	}

	fallback := calculateARIMA(t, historyMetrics(nil, nil), autoscalingv1alpha1.ResourceRequirements{}, StrategyConfig{})
	if got := fallback.Explanation.Steps(CPURequest)[0].Key; got != "p95" {
		t.Errorf("the percentile fallback starts from P95, got %s", got)
	}
}
