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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

func TestApplySafetyFloors_OOM(t *testing.T) {
	recs := []strategy.Recommendation{
		{ContainerName: "app", Requests: strategy.ResourceValues{Memory: q("100Mi")}, Limits: strategy.ResourceValues{Memory: q("2Gi")}},
		{ContainerName: "sidecar", Requests: strategy.ResourceValues{Memory: q("10Mi")}},
	}
	current := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app":     {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("512Mi")}, Limits: &autoscalingv1alpha1.ResourceValues{Memory: q("1Gi")}},
		"sidecar": {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("64Mi")}},
	}
	applySafetyFloors(recs, current, &safetyState{oomKilled: []string{"app"}})
	assert.Equal(t, "512Mi", recs[0].Requests.Memory.String(), "raised to the current request")
	assert.Equal(t, "2Gi", recs[0].Limits.Memory.String(), "a higher recommendation is kept")
	assert.Equal(t, "10Mi", recs[1].Requests.Memory.String(), "containers without OOM kills are unaffected")
	assert.Equal(t, "512Mi", current["app"].Requests.Memory.String(), "current values are not aliased")
}

func TestApplySafetyFloors_OOM_LimitsCoverRequests(t *testing.T) {
	recs := []strategy.Recommendation{
		{ContainerName: "app", Requests: strategy.ResourceValues{Memory: q("100Mi")}, Limits: strategy.ResourceValues{Memory: q("300Mi")}},
		{ContainerName: "no-limit", Requests: strategy.ResourceValues{Memory: q("100Mi")}},
		{ContainerName: "kept", Requests: strategy.ResourceValues{Memory: q("100Mi")}, Limits: strategy.ResourceValues{Memory: q("1Gi")}},
	}
	current := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app":      {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("512Mi")}},
		"no-limit": {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("512Mi")}},
		"kept":     {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("512Mi")}},
	}
	applySafetyFloors(recs, current, &safetyState{oomKilled: []string{"app", "no-limit", "kept"}})

	assert.Equal(t, "512Mi", recs[0].Requests.Memory.String(), "raised to the current request")
	assert.Equal(t, "512Mi", recs[0].Limits.Memory.String(), "a limit below the floored request is raised to it")
	assert.Equal(t, true, recs[0].Metadata[strategy.MetadataMemoryLimitRaisedToRequest])
	assert.NotSame(t, recs[0].Requests.Memory, recs[0].Limits.Memory, "the raised limit does not alias the request")

	assert.Equal(t, "512Mi", recs[1].Requests.Memory.String())
	assert.Nil(t, recs[1].Limits.Memory, "a missing limit is not invented")
	assert.NotContains(t, recs[1].Metadata, strategy.MetadataMemoryLimitRaisedToRequest)

	assert.Equal(t, "1Gi", recs[2].Limits.Memory.String(), "a limit above the floored request is kept")
	assert.NotContains(t, recs[2].Metadata, strategy.MetadataMemoryLimitRaisedToRequest)
}

func TestApplySafetyFloors_OOM_RecordsSteps(t *testing.T) {
	recs := []strategy.Recommendation{
		{ContainerName: "app", Requests: strategy.ResourceValues{Memory: q("100Mi")}, Limits: strategy.ResourceValues{Memory: q("300Mi")}},
		{ContainerName: "unmeasured"},
		{ContainerName: "kept", Requests: strategy.ResourceValues{Memory: q("1Gi")}},
	}
	for i := range recs {
		for _, v := range strategy.Values {
			if val := v.Get(&recs[i]); val != nil {
				recs[i].Explanation.Add(v, sourceStep(v, val.String()))
			}
		}
	}
	current := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app":        {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("512Mi")}},
		"unmeasured": {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("64Mi")}},
		"kept":       {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("512Mi")}},
	}
	applySafetyFloors(recs, current, &safetyState{oomKilled: []string{"app", "unmeasured", "kept"}})

	keys := func(steps []autoscalingv1alpha1.CalculationStep) []string {
		out := make([]string, 0, len(steps))
		for _, s := range steps {
			out = append(out, s.Key+"="+s.Output.Value)
		}
		return out
	}
	assert.Equal(t, []string{"p95=104857600", "oomFloor=536870912"}, keys(recs[0].Explanation.Steps(strategy.MemoryRequest)))
	assert.Equal(t, []string{"p95=314572800", "limitCoversRequest=536870912"}, keys(recs[0].Explanation.Steps(strategy.MemoryLimit)))
	assert.Equal(t, []string{"oomFloor=67108864"}, keys(recs[1].Explanation.Steps(strategy.MemoryRequest)),
		"a request set from the current value alone is explained")
	assert.Equal(t, []string{"p95=1073741824"}, keys(recs[2].Explanation.Steps(strategy.MemoryRequest)), "a higher value is not floored")
}

func TestApplySafetyFloors_Throttled(t *testing.T) {
	recs := []strategy.Recommendation{
		{ContainerName: "app", Requests: strategy.ResourceValues{CPU: q("100m"), Memory: q("100Mi")}, Limits: strategy.ResourceValues{CPU: q("200m")}},
		{ContainerName: "unmeasured"},
		{ContainerName: "steady", Requests: strategy.ResourceValues{CPU: q("100m")}},
	}
	values := &autoscalingv1alpha1.ResourceValues{CPU: q("500m"), Memory: q("512Mi")}
	current := map[string]autoscalingv1alpha1.ResourceRequirements{"app": {Requests: values}, "unmeasured": {Requests: values}, "steady": {Requests: values}}
	applySafetyFloors(recs, current, &safetyState{throttled: []string{"app", "unmeasured", "gone"}})
	assert.Equal(t, "500m", recs[0].Requests.CPU.String())
	assert.Equal(t, "500m", recs[0].Limits.CPU.String(), "the limit covers the request")
	assert.Equal(t, "100Mi", recs[0].Requests.Memory.String(), "throttling says nothing about memory")
	assert.Equal(t, "500m", recs[1].Requests.CPU.String())
	assert.Equal(t, "100m", recs[2].Requests.CPU.String())
	for _, r := range recs[:2] {
		steps := r.Explanation.Steps(strategy.CPURequest)
		require.Len(t, steps, 1)
		assert.Equal(t, "throttleFloor", steps[0].Key)
		assert.Contains(t, steps[0].Label, "because the container was throttled")
	}
}

// analyzeSignals analyzes container app, which has a cpu limit of 1 unless
// noLimit is set, with the given safety signals.
func analyzeSignals(t *testing.T, sig metricsapi.SafetySignals, err error, mutate ...func(*Input)) *Result {
	t.Helper()
	src, in := testSource(), testInput()
	in.ExcludeContainers = []string{"sidecar"}
	in.View.Current["app"] = autoscalingv1alpha1.ResourceRequirements{
		Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("250m"), Memory: q("512Mi")},
		Limits:   &autoscalingv1alpha1.ResourceValues{CPU: q("1"), Memory: q("512Mi")},
	}
	for _, m := range mutate {
		m(&in)
	}
	src.GetSafetySignalsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) (map[string]metricsapi.SafetySignals, error) {
		return map[string]metricsapi.SafetySignals{"app": sig, "sidecar": {OOMKills: ptr.To[int32](9)}}, err
	}
	res, aerr := Analyze(context.Background(), src, in)
	require.NoError(t, aerr)
	return res
}

func withoutCPULimit(in *Input) { in.View.Current["app"].Limits.CPU = nil }

func TestAnalyze_Provisioning(t *testing.T) {
	known := metricsapi.SafetySignals{ThrottledPercent: ptr.To(3.0), OOMKills: ptr.To[int32](0), CPULimit: ptr.To(1.0)}
	with := func(f func(*metricsapi.SafetySignals)) metricsapi.SafetySignals { s := known; f(&s); return s }
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	low := func(in *Input) { in.View.Current["app"].Requests.Memory = q("256Mi") }
	high := func(in *Input) {
		in.View.Current["app"].Requests.CPU = q("2")
		in.View.Current["app"].Limits.CPU = q("2")
	}

	tests := []struct {
		name    string
		sig     metricsapi.SafetySignals
		err     error
		mutate  []func(*Input)
		state   autoscalingv1alpha1.ProvisioningState
		under   *bool
		reason  string
		message string
	}{
		{name: "fits", sig: known, state: autoscalingv1alpha1.ProvisioningOK, under: ptr.To(false), reason: ReasonSufficient,
			message: "No OOM kills and no relevant cpu throttling in the last 7 days, and no request or memory limit is too low."},
		{name: "no cpu limit is not unknown", sig: with(func(s *metricsapi.SafetySignals) { s.ThrottledPercent, s.CPULimit = nil, nil }),
			mutate: []func(*Input){withoutCPULimit}, state: autoscalingv1alpha1.ProvisioningOK, under: ptr.To(false), reason: ReasonSufficient},
		{name: "unknown throttling", sig: with(func(s *metricsapi.SafetySignals) { s.ThrottledPercent = nil }),
			state: autoscalingv1alpha1.ProvisioningUnknown, reason: ReasonSignalsUnavailable, message: "whether app ran out of memory or was throttled"},
		{name: "failed query", err: errors.New("backend down"), state: autoscalingv1alpha1.ProvisioningUnknown, reason: ReasonSignalsUnavailable},
		{name: "over", sig: known, mutate: []func(*Input){high}, state: autoscalingv1alpha1.ProvisioningOver, under: ptr.To(false), reason: ReasonSufficient},
		{name: "over with unknown signals", err: metricsapi.ErrNotSupported, mutate: []func(*Input){high},
			state: autoscalingv1alpha1.ProvisioningOver, reason: ReasonSignalsUnavailable},
		{name: "over with a higher threshold", sig: known, mutate: []func(*Input){high, func(in *Input) { in.MinChangePercent = 95 }},
			state: autoscalingv1alpha1.ProvisioningOK, under: ptr.To(false), reason: ReasonSufficient},
		{name: "requests too low", sig: known, mutate: []func(*Input){low}, state: autoscalingv1alpha1.ProvisioningUnder, under: ptr.To(true),
			reason: ReasonRequestsTooLow, message: "Container app needs a memory request of "},
		{name: "throttled", sig: with(func(s *metricsapi.SafetySignals) { s.ThrottledPercent = ptr.To(24.6) }), mutate: []func(*Input){high},
			state: autoscalingv1alpha1.ProvisioningUnder, under: ptr.To(true), reason: ReasonCPUThrottled,
			message: "Container app was throttled in 25% of its cpu periods in the last 7 days."},
		{name: "OOM-killed", sig: with(func(s *metricsapi.SafetySignals) {
			s.OOMKills, s.LastOOMKill, s.OOMKillMemory = ptr.To[int32](2), &at, ptr.To(512.0*(1<<20))
		}), state: autoscalingv1alpha1.ProvisioningUnder, under: ptr.To(true), reason: ReasonOOMKilled,
			message: "Container app was OOM-killed 2 times in the last 7 days (last at 2026-01-01 12:00 UTC)."},
		{name: "OOM-killed at least once", sig: with(func(s *metricsapi.SafetySignals) {
			s.OOMKills, s.OOMKillsAtLeast, s.LastOOMKill = ptr.To[int32](1), true, &at
		}), state: autoscalingv1alpha1.ProvisioningUnder, under: ptr.To(true), reason: ReasonOOMKilled,
			message: "Container app was OOM-killed at least once in the last 7 days (last at 2026-01-01 12:00 UTC)."},
		{name: "last termination", sig: known, mutate: []func(*Input){func(in *Input) { in.View.OOMKilled = []string{"app"} }},
			state: autoscalingv1alpha1.ProvisioningUnder, under: ptr.To(true), reason: ReasonOOMKilled, message: "was OOM-killed at its last termination"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := analyzeSignals(t, tt.sig, tt.err, tt.mutate...).Provisioning
			assert.Equal(t, tt.state, got.State, got.Message)
			assert.Equal(t, tt.under, got.Under)
			assert.Equal(t, tt.reason, got.Reason)
			assert.Contains(t, got.Message, tt.message)
		})
	}
}

func TestAnalyze_NoCPULimit(t *testing.T) {
	signals := func(r *Result) autoscalingv1alpha1.ContainerSignals {
		require.Len(t, r.Analysis.Signals, 1, "excluded containers are left out")
		return r.Analysis.Signals[0]
	}
	unlimited := autoscalingv1alpha1.ContainerSignals{Name: "app", CPUThrottledPercent: ptr.To[int32](0), NoCPULimit: true}

	t.Run("no series", func(t *testing.T) {
		res := analyzeSignals(t, metricsapi.SafetySignals{}, nil, withoutCPULimit)
		assert.Equal(t, unlimited, signals(res))
		assert.Equal(t, metricsapi.SafetySignals{ThrottledPercent: ptr.To(0.0), NoCPULimit: true}, res.Signals["app"])
	})
	t.Run("the limit was removed inside the window", func(t *testing.T) {
		res := analyzeSignals(t, metricsapi.SafetySignals{ThrottledPercent: ptr.To(60.0), CPULimit: ptr.To(1.0)}, nil, withoutCPULimit)
		assert.Equal(t, unlimited, signals(res), "it can't be throttled anymore")
		assert.Contains(t, res.Policy["app"].Warnings[0], "throttled in 60% of its cpu periods in the analysis window. It has no cpu limit anymore")
		assert.Nil(t, res.Recommendations[0].Limits.CPU)
	})
	t.Run("a LimitRange default is a limit", func(t *testing.T) {
		res := analyzeSignals(t, metricsapi.SafetySignals{Restarts: ptr.To[int32](1)}, nil, withoutCPULimit, func(in *Input) {
			in.View.LimitRanges = []policy.LimitRangeItem{{Name: "example", Default: autoscalingv1alpha1.ResourceValues{CPU: q("1")}}}
		})
		assert.Equal(t, autoscalingv1alpha1.ContainerSignals{Name: "app", Restarts: ptr.To[int32](1)}, signals(res), "unknown, not zero")
	})
	t.Run("a limit added after the last sample", func(t *testing.T) {
		res := analyzeSignals(t, metricsapi.SafetySignals{ThrottledPercent: ptr.To(0.0), NoCPULimit: true}, nil)
		assert.Empty(t, res.Analysis.Signals)
		assert.Nil(t, res.Signals["app"].ThrottledPercent)
	})
}

func TestAnalyze_ThrottlingNotDetected(t *testing.T) {
	defaultLimit := func(in *Input) {
		in.View.LimitRanges = []policy.LimitRangeItem{{Default: autoscalingv1alpha1.ResourceValues{CPU: q("1")}}}
	}
	percent := func(p float64) metricsapi.SafetySignals { return metricsapi.SafetySignals{ThrottledPercent: &p} }
	tests := []struct {
		name   string
		sig    metricsapi.SafetySignals
		err    error
		mutate []func(*Input)
		warn   bool
	}{
		{name: "no counters", warn: true},
		{name: "failed query", err: errors.New("backend down"), warn: true},
		{name: "not supported", err: metricsapi.ErrNotSupported, warn: true},
		{name: "the limit is newer than the counters", sig: metricsapi.SafetySignals{ThrottledPercent: ptr.To(0.0), NoCPULimit: true}, warn: true},
		{name: "the limit comes from a LimitRange", mutate: []func(*Input){withoutCPULimit, defaultLimit}, warn: true},
		{name: "never throttled", sig: percent(0)},
		{name: "throttled", sig: percent(60)},
		{name: "no cpu limit", mutate: []func(*Input){withoutCPULimit}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			classify := func(in *Input) { in.Profile = &ProfileOptions{} }
			r := analyzeSignals(t, tt.sig, tt.err, append(tt.mutate, classify)...)
			require.NotNil(t, r.Analysis.Explanation)
			require.Len(t, r.Analysis.Explanation.Containers, 1)
			got := slices.Contains(r.Analysis.Explanation.Containers[0].Warnings, ThrottlingNotDetected)
			assert.Equal(t, tt.warn, got, r.Analysis.Explanation.Containers[0].Warnings)
			require.NotNil(t, r.Profile)
			assert.Equal(t, tt.warn, strings.HasSuffix(r.Profile.Reason, " CPU throttling was not detected due to lack of signal for container app."), r.Profile.Reason)
		})
	}
}

func TestAnalyze_ThrottledLimit(t *testing.T) {
	sig := metricsapi.SafetySignals{ThrottledPercent: ptr.To(40.0), CPULimit: ptr.To(1.0), OOMKills: ptr.To[int32](0)}
	res := analyzeSignals(t, sig, nil)
	assert.Equal(t, "1500m", res.Recommendations[0].Limits.CPU.String())
	assert.True(t, res.NeedsHigherLimit, "a higher limit is worth writing although the requests barely change")
	assert.False(t, analyzeSignals(t, metricsapi.SafetySignals{}, nil).NeedsHigherLimit)
}

func TestWindowText(t *testing.T) {
	for d, want := range map[time.Duration]string{
		24 * time.Hour: "24 hours", 168 * time.Hour: "7 days", time.Hour: "hour", 36 * time.Hour: "36 hours", 90 * time.Minute: "1h30m0s",
	} {
		assert.Equal(t, want, windowText(d))
	}
}

// What the queries found before one failed must keep the memory up.
func TestAnalyze_KillsFoundBeforeAnError(t *testing.T) {
	kills := metricsapi.SafetySignals{ThrottledPercent: ptr.To(3.0), CPULimit: ptr.To(1.0), OOMKills: ptr.To[int32](2), OOMKillMemory: ptr.To(4.0 * (1 << 30))}
	res := analyzeSignals(t, kills, errors.New("timeout"), func(in *Input) {
		in.View.Current["app"].Requests.Memory, in.View.Current["app"].Limits.Memory = q("4Gi"), q("4Gi")
	})
	assert.GreaterOrEqual(t, res.Recommendations[0].Requests.Memory.Cmp(*q("4Gi")), 0, res.Recommendations[0].Requests.Memory)
}

// Without a number, a failed query must not lower the memory, and must not raise it.
func TestAnalyze_UnknownKillsAfterAnError(t *testing.T) {
	over := func(in *Input) {
		in.View.Current["app"].Requests.Memory, in.View.Current["app"].Limits.Memory = q("4Gi"), q("4Gi")
	}
	known := metricsapi.SafetySignals{ThrottledPercent: ptr.To(3.0), CPULimit: ptr.To(1.0), Restarts: ptr.To[int32](4)}
	for name, tt := range map[string]struct {
		sig  metricsapi.SafetySignals
		err  error
		kept bool
	}{
		"a kill is possible":       {known, errors.New("timeout"), true},
		"nothing could be read":    {metricsapi.SafetySignals{}, errors.New("timeout"), true},
		"signals aren't supported": {metricsapi.SafetySignals{}, metricsapi.ErrNotSupported, false},
		"the source doesn't know":  {known, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			res := analyzeSignals(t, tt.sig, tt.err, over)
			rec := res.Recommendations[0]
			if !tt.kept {
				assert.Negative(t, rec.Requests.Memory.Cmp(*q("4Gi")))
				return
			}
			assert.Equal(t, "4Gi", rec.Requests.Memory.String())
			assert.Equal(t, "4Gi", rec.Limits.Memory.String())
			assert.NotEqual(t, ReasonOOMKilled, res.Provisioning.Reason)
			var guard string
			for _, g := range res.Policy["app"].Guards {
				if g.Guard == autoscalingv1alpha1.GuardOOMHistory {
					guard = g.Message
				}
			}
			assert.Contains(t, guard, strategy.OOMText(true), "write-back reads this guard")
		})
	}
}

// A failed query is no evidence that a container needs more: its memory stays, and its cpu is
// what the same usage gives without OOM kills.
func TestAnalyze_FailedReadRaisesNothing(t *testing.T) {
	percent := int32(25)
	policies := map[string]*autoscalingv1alpha1.LimitPolicy{
		"limit-equals-request":  {Memory: autoscalingv1alpha1.MemoryLimitEqualsRequest, CPU: autoscalingv1alpha1.CPUNoLimit},
		"request-plus-headroom": {Memory: autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom, MemoryHeadroomPercent: &percent, CPU: autoscalingv1alpha1.CPULimitRatio},
	}
	autoscalers := map[string][]autoscalingv1alpha1.DetectedAutoscaler{
		"no autoscaler": nil,
		"HPA": {{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", MinReplicas: ptr.To[int32](2), MaxReplicas: ptr.To[int32](10),
			UtilizationResources: []string{"cpu", "memory"},
			UtilizationTargets:   []autoscalingv1alpha1.UtilizationTarget{{Resource: "cpu", AverageUtilization: 70}, {Resource: "memory", AverageUtilization: 80}}}},
		"VPA": {{Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: "web", UpdateMode: "Auto"}},
	}
	usage := metricsapi.UsageSignals{
		CPU:    metricsapi.UsageStats{P50: ptr.To(0.05), Max: ptr.To(0.6), TotalMedian: ptr.To(0.15)},
		Memory: metricsapi.UsageStats{P50: ptr.To(50.0 * (1 << 20)), Max: ptr.To(400.0 * (1 << 20)), TotalMedian: ptr.To(150.0 * (1 << 20))},
	}
	for policyName, limits := range policies {
		for scaler, detected := range autoscalers {
			for layout, limit := range map[string]string{"equal": "512Mi", "limit above": "1Gi", "limit far above": "2Gi", "no limit": ""} {
				t.Run(policyName+", "+scaler+", "+layout, func(t *testing.T) {
					analyze := func(sig metricsapi.SafetySignals, err error) *Result {
						src, in := testSource(), testInput()
						in.ExcludeContainers = []string{"sidecar"}
						in.Policy = policy.Resolve(nil, &autoscalingv1alpha1.RecommendationPolicy{Limits: limits})
						in.View.Autoscalers = detected
						now := autoscalingv1alpha1.ResourceRequirements{
							Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("250m"), Memory: q("512Mi")},
							Limits:   &autoscalingv1alpha1.ResourceValues{CPU: q("300m")},
						}
						if limit != "" {
							now.Limits.Memory = q(limit)
						}
						in.View.Current["app"] = now
						src.GetContainerMetricsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) ([]metricsapi.ContainerMetrics, error) {
							return []metricsapi.ContainerMetrics{{ContainerName: "app", P95CPU: q("100m"), P99CPU: q("100m"), P95Memory: q("100Mi"), P99Memory: q("100Mi")}}, nil
						}
						src.GetScalingSignalsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) (*metricsapi.ScalingSignals, error) {
							return &metricsapi.ScalingSignals{
								Containers: map[string]metricsapi.UsageSignals{"app": usage},
								Replicas:   metricsapi.ReplicaHistory{Min: ptr.To(2.0), Median: ptr.To(3.0), Max: ptr.To(4.0)},
							}, nil
						}
						src.GetSafetySignalsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) (map[string]metricsapi.SafetySignals, error) {
							return map[string]metricsapi.SafetySignals{"app": sig}, err
						}
						res, aerr := Analyze(context.Background(), src, in)
						require.NoError(t, aerr)
						return res
					}
					quiet := analyze(metricsapi.SafetySignals{ThrottledPercent: ptr.To(0.0), CPULimit: ptr.To(0.3), OOMKills: ptr.To[int32](0)}, nil)
					failed := analyze(metricsapi.SafetySignals{}, errors.New("timeout"))
					want, got := quiet.Recommendations[0], failed.Recommendations[0]
					assert.Equal(t, want.Requests.CPU, got.Requests.CPU)
					assert.Equal(t, want.Limits.CPU, got.Limits.CPU)
					assert.Equal(t, "512Mi", got.Requests.Memory.String(), "without OOM kills %s", want.Requests.Memory)
					if limit != "" {
						assert.Equal(t, limit, got.Limits.Memory.String(), "without OOM kills %s", want.Limits.Memory)
					}
				})
			}
		}
	}
}
