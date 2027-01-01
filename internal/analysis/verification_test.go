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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
)

func TestCompareSignals(t *testing.T) {
	const week, observed = 7 * 24 * time.Hour, 72 * time.Hour
	signals := func(oom, throttled int32) autoscalingv1alpha1.ContainerSignals {
		return autoscalingv1alpha1.ContainerSignals{Name: "app", OOMKills: &oom, CPUThrottledPercent: &throttled}
	}
	atLeast := func(oom int32) autoscalingv1alpha1.ContainerSignals {
		s := signals(oom, 0)
		s.OOMKillsAtLeast = true
		return s
	}
	noThrottling := signals(0, 0)
	noThrottling.CPUThrottledPercent = nil
	for name, tt := range map[string]struct {
		before, after autoscalingv1alpha1.ContainerSignals
		phase         autoscalingv1alpha1.VerificationPhase
		message       string
	}{
		"quiet": {signals(0, 2), signals(0, 11), autoscalingv1alpha1.VerificationVerified,
			"No OOM kills and no added cpu throttling in the 3 days after the rollout."},
		"first OOM kill": {signals(0, 0), signals(1, 0), autoscalingv1alpha1.VerificationRegressed,
			"Container app was OOM-killed once in the 3 days after the rollout and not at all in the 7 days before the change."},
		"as many as in the same time before": {signals(5, 0), signals(3, 0), autoscalingv1alpha1.VerificationVerified,
			"OOM-killed 3 times in the 3 days after the rollout, not more often than before the change, and no added cpu throttling."},
		"more than in the same time before": {signals(5, 0), signals(4, 0), autoscalingv1alpha1.VerificationRegressed,
			"Container app was OOM-killed 4 times in the 3 days after the rollout and 5 times in the 7 days before the change."},
		"throttled more": {signals(0, 2), signals(0, 12), autoscalingv1alpha1.VerificationRegressed,
			"Container app was throttled in 12% of its cpu periods after the rollout and in 2% before the change."},
		"at least one OOM kill after none": {signals(0, 0), atLeast(1), autoscalingv1alpha1.VerificationRegressed,
			"Container app was OOM-killed at least once in the 3 days after the rollout and not at all in the 7 days before the change."},
		"at least more than before": {signals(5, 0), atLeast(4), autoscalingv1alpha1.VerificationRegressed,
			"Container app was OOM-killed at least 4 times in the 3 days after the rollout and 5 times in the 7 days before the change."},
		"at least as many as before": {signals(5, 0), atLeast(3), autoscalingv1alpha1.VerificationInconclusive,
			"The metrics don't report the exact number of OOM kills of container app after the change."},
		"more than at least so many before": {atLeast(1), signals(4, 0), autoscalingv1alpha1.VerificationInconclusive,
			"The metrics don't report the exact number of OOM kills of container app before the change."},
		"none after at least one": {atLeast(1), signals(0, 0), autoscalingv1alpha1.VerificationVerified,
			"No OOM kills and no added cpu throttling in the 3 days after the rollout."},
		"not more than at least so many before": {atLeast(5), signals(3, 0), autoscalingv1alpha1.VerificationVerified,
			"OOM-killed 3 times in the 3 days after the rollout, not more often than before the change, and no added cpu throttling."},
		"unknown before": {noThrottling, signals(0, 2), autoscalingv1alpha1.VerificationInconclusive,
			"The metrics don't report the cpu throttling of container app before the change."},
		"unknown on both sides": {autoscalingv1alpha1.ContainerSignals{Name: "sidecar"}, noThrottling, autoscalingv1alpha1.VerificationInconclusive,
			"The metrics don't report the OOM kills of container app before the change, the cpu throttling of container app before and after the change."},
		"a regression outweighs an unknown": {noThrottling, signals(2, 2), autoscalingv1alpha1.VerificationRegressed,
			"Container app was OOM-killed 2 times in the 3 days after the rollout and not at all in the 7 days before the change."},
	} {
		t.Run(name, func(t *testing.T) {
			c := CompareSignals([]string{"app"},
				SignalPeriod{Signals: []autoscalingv1alpha1.ContainerSignals{tt.before}, Length: week},
				SignalPeriod{Signals: []autoscalingv1alpha1.ContainerSignals{tt.after}, Length: observed})
			phase, message := c.Result(observed)
			assert.Equal(t, tt.phase, phase)
			assert.Equal(t, tt.message, message)
		})
	}
}

func TestReadSignals(t *testing.T) {
	src, in := testSource(), testInput()
	in.Window = 6 * time.Hour
	got, err := ReadSignals(context.Background(), src, in)
	require.NoError(t, err)
	assert.Empty(t, got, "the source has no signals")

	src.GetSafetySignalsFunc = func(_ context.Context, _ string, _ metricsapi.Workload, window time.Duration) (map[string]metricsapi.SafetySignals, error) {
		assert.Equal(t, 6*time.Hour, window)
		return map[string]metricsapi.SafetySignals{"app": {OOMKills: ptr.To[int32](2)}}, nil
	}
	got, err = ReadSignals(context.Background(), src, in)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, ptr.To[int32](2), got[0].OOMKills)
	assert.True(t, got[0].NoCPULimit)
	assert.Equal(t, ptr.To[int32](0), got[0].CPUThrottledPercent, "without a cpu limit there is no throttling")

	src.GetSafetySignalsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) (map[string]metricsapi.SafetySignals, error) {
		return map[string]metricsapi.SafetySignals{"app": {OOMKills: ptr.To[int32](1), OOMKillsAtLeast: true}}, errors.New("timeout")
	}
	got, err = ReadSignals(context.Background(), src, in)
	assert.EqualError(t, err, "timeout")
	require.Len(t, got, 1, "what is known comes with the error")
	assert.True(t, got[0].OOMKillsAtLeast)
}

func TestCompareSignals_AtLeastWithRestarts(t *testing.T) {
	signals := func(kills, restarts int32, atLeast bool) SignalPeriod {
		return SignalPeriod{Signals: []autoscalingv1alpha1.ContainerSignals{{
			Name: "app", OOMKills: &kills, Restarts: &restarts, OOMKillsAtLeast: atLeast, CPUThrottledPercent: ptr.To[int32](0),
		}}}
	}
	runs := func(kills, restarts int32, atLeast bool) SignalPeriod {
		p := signals(kills, restarts, atLeast)
		p.Runs = true
		return p
	}
	for name, tt := range map[string]struct {
		before, after SignalPeriod
		want          autoscalingv1alpha1.VerificationPhase
	}{
		"more than all restarts before":          {signals(1, 2, true), signals(50, 50, false), autoscalingv1alpha1.VerificationRegressed},
		"at least more than all restarts before": {signals(1, 2, true), signals(50, 60, true), autoscalingv1alpha1.VerificationRegressed},
		"can be as many as before":               {signals(1, 20, true), signals(5, 5, false), autoscalingv1alpha1.VerificationInconclusive},
		"no more restarts than kills before":     {signals(100, 100, false), signals(1, 2, true), autoscalingv1alpha1.VerificationVerified},
		"restarts can be more kills than before": {signals(1, 1, false), signals(1, 9, true), autoscalingv1alpha1.VerificationInconclusive},
		"runs can have more kills than restarts": {runs(1, 1, true), runs(1, 0, false), autoscalingv1alpha1.VerificationVerified},
		"a run's kills aren't its restarts":      {runs(3, 3, true), runs(3, 0, false), autoscalingv1alpha1.VerificationInconclusive},
		"more than kills and restarts of runs":   {runs(3, 3, true), runs(4, 0, false), autoscalingv1alpha1.VerificationRegressed},
		"more kills than restarts after runs":    {runs(2, 0, false), runs(1, 1, true), autoscalingv1alpha1.VerificationInconclusive},
	} {
		tt.before.Length, tt.after.Length = 7*24*time.Hour, 72*time.Hour
		phase, message := CompareSignals([]string{"app"}, tt.before, tt.after).Result(tt.after.Length)
		assert.Equal(t, tt.want, phase, "%s: %s", name, message)
	}
}
