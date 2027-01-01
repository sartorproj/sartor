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
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

func TestHorizontalAndVerticalAutoscalers(t *testing.T) {
	int32p := func(v int32) *int32 { return &v }
	detected := []autoscalingv1alpha1.DetectedAutoscaler{
		{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "keda-hpa-web", ManagedBy: "web", MaxReplicas: int32p(9)},
		{Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: "web"},
		{Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: "lonely", MinReplicas: int32p(0)},
		{Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: "web", UpdateMode: "Auto"},
	}
	h := horizontalAutoscalers(&WorkloadView{Autoscalers: detected})
	require.Len(t, h, 2, "a ScaledObject whose HPA was detected is not counted twice")
	assert.Equal(t, "keda-hpa-web", h[0].Name)
	assert.Equal(t, int32(9), *h[0].MaxReplicas)
	assert.Equal(t, "lonely", h[1].Name)

	policies := map[string][]scaling.VPAPolicy{"web": {{ContainerName: "*"}}}
	v := verticalAutoscalers(detected, policies)
	require.Len(t, v, 1)
	assert.Equal(t, scaling.VPA{Name: "web", UpdateMode: "Auto", Policies: policies["web"]}, v[0])
}

type fakeSignals struct {
	signals *metricsapi.ScalingSignals
	err     error
	calls   int
}

func (f *fakeSignals) GetScalingSignals(context.Context, string, metricsapi.Workload, time.Duration) (*metricsapi.ScalingSignals, error) {
	f.calls++
	return f.signals, f.err
}

func fptr(v float64) *float64 { return &v }

func scalingRecs() []strategy.Recommendation {
	cpu, mem := resource.MustParse("300m"), resource.MustParse("400Mi")
	return []strategy.Recommendation{{ContainerName: "app", Requests: strategy.ResourceValues{CPU: &cpu, Memory: &mem}}}
}

func TestApplyScaling(t *testing.T) {
	ctx := context.Background()
	spiky := &metricsapi.ScalingSignals{
		Containers: map[string]metricsapi.UsageSignals{"app": {CPU: metricsapi.UsageStats{P50: fptr(0.1), Max: fptr(1)}}},
	}
	p99 := resource.MustParse("800m")
	metrics := []metricsapi.ContainerMetrics{{ContainerName: "app", P99CPU: &p99}}
	input := func(wb autoscalingv1alpha1.WriteBackType, view WorkloadView) *Input {
		return &Input{Workload: metricsapi.Workload{Kind: "Deployment", Name: "web"}, View: view, Window: time.Hour, WriteBackType: wb}
	}
	vpaView := WorkloadView{Autoscalers: []autoscalingv1alpha1.DetectedAutoscaler{{Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: "web", UpdateMode: "Auto"}}}

	t.Run("no autoscalers: no signal query", func(t *testing.T) {
		f := &fakeSignals{signals: spiky}
		s, _, err := applyScaling(ctx, f, input(autoscalingv1alpha1.WriteBackTypeRaw, WorkloadView{}), metrics, scalingRecs(), &safetyState{}, logr.Discard())
		require.NoError(t, err)
		assert.Zero(t, f.calls)
		assert.Empty(t, s.Autoscalers)
	})
	t.Run("raw write-back writes the VPA bounds", func(t *testing.T) {
		f := &fakeSignals{signals: spiky}
		recs := scalingRecs()
		s, _, err := applyScaling(ctx, f, input(autoscalingv1alpha1.WriteBackTypeRaw, vpaView), metrics, recs, &safetyState{}, logr.Discard())
		require.NoError(t, err)
		assert.Equal(t, 1, f.calls)
		require.Len(t, s.VPA, 1)
		assert.True(t, s.VPA[0].WriteBack)
		assert.Equal(t, "120m", recs[0].Requests.CPU.String())
	})
	t.Run("other write-back types only recommend the bounds", func(t *testing.T) {
		f := &fakeSignals{signals: spiky}
		s, _, err := applyScaling(ctx, f, input(autoscalingv1alpha1.WriteBackTypeHelm, vpaView), metrics, scalingRecs(), &safetyState{}, logr.Discard())
		require.NoError(t, err)
		limitVPA(s, autoscalingv1alpha1.WriteBackTypeHelm)
		require.Len(t, s.VPA, 1)
		assert.False(t, s.VPA[0].WriteBack)
		assert.Contains(t, s.VPA[0].Reason, "Only raw write-back edits VPA objects")
	})
	t.Run("signals that are too large even in parts stop the analysis", func(t *testing.T) {
		f := &fakeSignals{err: fmt.Errorf("failed to query CPU signals: %w", &metricsapi.TooLargeError{})}
		_, _, err := applyScaling(ctx, f, input(autoscalingv1alpha1.WriteBackTypeRaw, vpaView), metrics, scalingRecs(), &safetyState{}, logr.Discard())
		require.NoError(t, err, "the usage was read at once, so another source may have refused this for now")
		metrics := []metricsapi.ContainerMetrics{{ContainerName: "app", P99CPU: &p99, InParts: true}}
		_, _, err = applyScaling(ctx, f, input(autoscalingv1alpha1.WriteBackTypeRaw, vpaView), metrics, scalingRecs(), &safetyState{}, logr.Discard())
		require.EqualError(t, err, "failed to query CPU signals: the query needs more memory than the metrics backend allows")
		f.err = errors.New("backend down")
		_, _, err = applyScaling(ctx, f, input(autoscalingv1alpha1.WriteBackTypeRaw, vpaView), metrics, scalingRecs(), &safetyState{}, logr.Discard())
		require.NoError(t, err)
	})
	t.Run("signal errors keep per-pod sizing", func(t *testing.T) {
		f := &fakeSignals{err: errors.New("backend down")}
		recs := scalingRecs()
		s, _, err := applyScaling(ctx, f, input(autoscalingv1alpha1.WriteBackTypeRaw, vpaView), metrics, recs, &safetyState{}, logr.Discard())
		require.NoError(t, err)
		assert.Equal(t, "300m", recs[0].Requests.CPU.String())
		assert.Empty(t, s.VPA)
		assert.NotEmpty(t, s.Reason)
	})
}
