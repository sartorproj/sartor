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

package analysis

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

var testNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// testInput is a Deployment with one container, requesting 1 core and 1Gi.
func testInput() Input {
	return Input{
		Namespace: "apps",
		Workload:  metricsapi.Workload{Kind: "Deployment", Name: "example-api"},
		View: WorkloadView{Current: map[string]autoscalingv1alpha1.ResourceRequirements{
			"app": {Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("1"), Memory: q("1Gi")}},
		}},
		Window:   DefaultWindow,
		Strategy: strategy.StrategyNamePercentile,
		Policy:   policy.Resolve(nil, nil),
		Now:      func() time.Time { return testNow },
	}
}

// testSource reports 200m of CPU and 400Mi of memory for app and sidecar,
// and supports nothing else.
func testSource() *metricstest.Source {
	return &metricstest.Source{
		GetContainerMetricsFunc: func(context.Context, string, metricsapi.Workload, time.Duration) ([]metricsapi.ContainerMetrics, error) {
			usage := func(name string) metricsapi.ContainerMetrics {
				return metricsapi.ContainerMetrics{ContainerName: name, P95CPU: q("200m"), P99CPU: q("200m"), P95Memory: q("400Mi"), P99Memory: q("400Mi")}
			}
			return []metricsapi.ContainerMetrics{usage("app"), usage("sidecar")}, nil
		},
	}
}

func TestAnalyze(t *testing.T) {
	src, in := testSource(), testInput()
	in.ExcludeContainers = []string{"sidecar"}
	res, err := Analyze(context.Background(), src, in)
	require.NoError(t, err)

	assert.Equal(t, testNow, res.Analysis.Timestamp.Time)
	assert.Equal(t, DefaultWindow, res.Analysis.AnalysisWindow.Duration)
	require.Len(t, res.Analysis.Containers, 1)
	c := res.Analysis.Containers[0]
	assert.Equal(t, "app", c.Name)
	assert.Equal(t, "1", c.Current.Requests.CPU.String())
	assert.Equal(t, res.Recommendations[0].Requests.CPU, c.Recommended.Requests.CPU)
	assert.Equal(t, -1, c.Recommended.Requests.CPU.Cmp(*q("1")))
	require.Len(t, res.Analysis.Explanation.Containers, 1)
	assert.NotNil(t, res.Scaling)
	assert.Contains(t, res.Policy, "app")

	for _, call := range src.Calls() {
		assert.Equal(t, "apps", call.Namespace)
		assert.Equal(t, in.Workload, call.Workload)
	}
}

func TestAnalyze_ReadInParts(t *testing.T) {
	src := testSource()
	whole := src.GetContainerMetricsFunc
	src.GetContainerMetricsFunc = func(ctx context.Context, ns string, w metricsapi.Workload, window time.Duration) ([]metricsapi.ContainerMetrics, error) {
		got, err := whole(ctx, ns, w, window)
		got[0].InParts = true
		return got, err
	}
	res, err := Analyze(context.Background(), src, testInput())
	require.NoError(t, err)
	notes := map[string]string{}
	for _, c := range res.Analysis.Explanation.Containers {
		notes[c.Name] = strings.Join(c.Warnings, "\n")
	}
	assert.Contains(t, notes["app"], "read in parts")
	assert.NotContains(t, notes["sidecar"], "read in parts")
}

func TestAnalyze_Errors(t *testing.T) {
	ctx := context.Background()

	src := testSource()
	down := errors.New("backend down")
	src.GetContainerMetricsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) ([]metricsapi.ContainerMetrics, error) {
		return nil, down
	}
	_, err := Analyze(ctx, src, testInput())
	assert.Equal(t, down, err)

	in := testInput()
	in.ExcludeContainers = []string{"app", "sidecar"}
	_, err = Analyze(ctx, testSource(), in)
	assert.ErrorIs(t, err, ErrNoMetrics)

	in = testInput()
	in.Strategy, in.Parameters = "arima", map[string]interface{}{"confidenceLevel": 0.9}
	_, err = Analyze(ctx, testSource(), in)
	var calcErr *CalculationError
	require.ErrorAs(t, err, &calcErr)
	assert.Equal(t, calcErr.Err.Error(), err.Error())
}

func TestUnsupportedQueriesDegrade(t *testing.T) {
	ctx := context.Background()
	src, in := &metricstest.Source{}, testInput()
	in.Policy.MemoryRequestPercentile = 98

	containers := []metricsapi.ContainerMetrics{{ContainerName: "app", P95Memory: resource.NewQuantity(512<<20, resource.BinarySI)}}
	history := &historyReader{src: src, in: &in}
	addUsageHistory(containers, history.read(ctx, time.Hour, time.Minute, logr.Discard()))
	assert.Empty(t, containers[0].CPUHistory, "unsupported history leaves the percentiles")
	notes := setPeakPodMemory(ctx, src, &in, containers, logr.Discard())
	assert.Len(t, notes["app"], 1, "unsupported peak memory falls back to P95 and says so")
	assert.Equal(t, int32(95), containers[0].MemoryRequestPercentile)

	assert.Equal(t, []metricstest.Call{
		{Method: "GetContainerHistory", Namespace: "apps", Workload: in.Workload},
		{Method: "GetPeakPodMemory", Namespace: "apps", Workload: in.Workload},
	}, src.Calls())
}
