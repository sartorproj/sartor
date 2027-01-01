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

package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	sizing "github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
	"github.com/sartorproj/sartor/internal/policies"
)

const isLoadQuery = "sum(max by (namespace, pod, container)"

// officeHours is a made-up load that rises in 20 minutes on each working day.
func officeHours(t time.Time) float64 {
	t = t.UTC()
	if day := t.Weekday(); day == time.Saturday || day == time.Sunday {
		return 2
	}
	switch minutes := float64(t.Hour()*60 + t.Minute()); {
	case minutes < 8*60 || minutes >= 18*60:
		return 2
	case minutes < 8*60+20:
		return 2 + 28*(minutes-8*60)/20
	}
	return 30
}

func scaledObjectFor(name string, change ...func(*unstructured.Unstructured)) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject",
		"metadata": map[string]any{"namespace": appNamespace, "name": name},
		"spec": map[string]any{
			"scaleTargetRef":  map[string]any{"name": name},
			"minReplicaCount": int64(2), "maxReplicaCount": int64(100),
			"triggers": []any{map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "70"}}},
		},
	}}
	for _, c := range change {
		c(u)
	}
	return u
}

func set(value any, fields ...string) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		if err := unstructured.SetNestedField(u.Object, value, fields...); err != nil {
			panic(err)
		}
	}
}

// scaledByKEDA returns a Tailoring as an analysis leaves it: pods that request 1 core,
// and more of them at 70% of it.
func scaledByKEDA(name string, mode autoscalingv1alpha1.ForecastMode) *autoscalingv1alpha1.Tailoring {
	t := tailoring(name)
	t.Spec.Autoscaling = &autoscalingv1alpha1.AutoscalingPolicy{Forecast: mode}
	t.Status = autoscalingv1alpha1.TailoringStatus{
		LastAnalysis: &autoscalingv1alpha1.AnalysisResult{
			Timestamp:  metav1.Now(),
			Containers: []autoscalingv1alpha1.ContainerRecommendation{{Name: "app"}},
			Signals:    []autoscalingv1alpha1.ContainerSignals{{Name: "app", OOMKills: new(int32(0)), CPUThrottledPercent: new(int32(0))}},
		},
		Autoscalers: []autoscalingv1alpha1.DetectedAutoscaler{
			{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "keda-hpa-" + name, ManagedBy: name},
			{Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: name},
		},
		Scaling: &autoscalingv1alpha1.ScalingSummary{Conversion: &autoscalingv1alpha1.TargetConversion{
			Targets: []autoscalingv1alpha1.ConversionTarget{{
				Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: name, Resource: "cpu", State: autoscalingv1alpha1.TargetConvertible,
				Before:      autoscalingv1alpha1.TargetValue{AverageUtilization: new(int32(70))},
				After:       &autoscalingv1alpha1.TargetValue{AverageValue: new(resource.MustParse("700m"))},
				RequestBase: new(resource.MustParse("1")),
			}},
		}},
	}
	return t
}

func cpuTarget(t *autoscalingv1alpha1.Tailoring) *autoscalingv1alpha1.ConversionTarget {
	return &t.Status.Scaling.Conversion.Targets[0]
}

// forecaster is a server at a time that a test sets.
type forecaster struct {
	*fixture
	server *Fleet
	now    atomic.Int64
	// asked counts the queries for the load, and points how much they asked for.
	asked, points atomic.Int64
	all           atomic.Int64
	broken        atomic.Bool
	metrics       *fleettest.Prometheus
}

func newForecaster(t *testing.T) *forecaster {
	f := &forecaster{fixture: newFixture(t)}
	f.metrics = usage(0.1)
	f.metrics.Load = func(t time.Time) float64 { f.points.Add(1); return officeHours(t) }
	f.metrics.Before = func(w http.ResponseWriter, query string) bool {
		f.all.Add(1)
		if !strings.HasPrefix(query, isLoadQuery) {
			return false
		}
		f.asked.Add(1)
		if f.broken.Load() {
			http.Error(w, "too busy", http.StatusUnprocessableEntity)
			return true
		}
		return false
	}
	f.server = f.fixture.server(f.db)
	f.server.Now = func() time.Time { return time.Unix(f.now.Load(), 0).UTC() }
	f.at(time.Date(2026, 3, 11, 7, 30, 0, 0, time.UTC))
	return f
}

func (f *forecaster) at(now time.Time) { f.now.Store(now.Unix()) }

func (f *forecaster) later(d time.Duration) { f.now.Add(int64(d / time.Second)) }

// forecastAll does each job once.
func (f *forecaster) forecastAll() {
	f.t.Helper()
	require.NoError(f.t, f.server.selectWorkloads(f.t.Context(), f.server.DB.InTx))
	require.NoError(f.t, f.server.syncForecasts(f.t.Context()))
	f.exec("UPDATE jobs SET run_at = '-infinity' WHERE kind = 'forecast'")
	ctx, cancel := context.WithCancel(f.t.Context())
	var running sync.WaitGroup
	running.Go(func() {
		p := f.server.forecasts()
		p.Poll = 5 * time.Millisecond
		jobs.NewRunner(f.db, testr.New(f.t)).RunPool(ctx, p)
	})
	f.eventually(func() bool {
		return f.count("jobs WHERE kind = 'forecast' AND (run_at = '-infinity' OR leased_until IS NOT NULL)") == 0
	}, "the jobs didn't end")
	cancel()
	running.Wait()
	assert.Zero(f.t, f.count("jobs WHERE kind = 'forecast' AND failures > 0"), "a job failed")
}

func workloadNamed(name string) policies.Workload {
	return policies.Workload{Cluster: "east", Namespace: appNamespace, Group: groupApps, Kind: "Deployment", Name: name}
}

func (f *forecaster) report(name string) *forecast.Report {
	f.t.Helper()
	reports, err := f.server.Forecasts(f.t.Context(), []policies.Workload{workloadNamed(name)})
	require.NoError(f.t, err)
	if r, ok := reports[workloadNamed(name)]; ok {
		return &r
	}
	return nil
}

func (f *forecaster) series() *forecast.Series {
	f.t.Helper()
	s, err := f.server.ScalingForecast(f.t.Context(), workloadNamed("api"))
	require.NoError(f.t, err)
	return s
}

func codes(r *forecast.Report) (list []forecast.Code) {
	for _, reason := range r.Reasons {
		list = append(list, reason.Code)
	}
	return list
}

func TestForecast(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastShow)
	c := f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api"))
	c.Results(t, api)
	f.forecastAll()

	r := f.report("api")
	require.NotNil(t, r)
	assert.Equal(t, forecast.StateReady, r.State, "%+v", r)
	assert.Equal(t, []forecast.Reason{}, r.Reasons)
	assert.Equal(t, forecast.DefaultLimits, r.Limits)
	assert.Equal(t, forecast.Lead{Minutes: 15, Source: forecast.LeadDefault}, *r.Lead)
	assert.Less(t, r.Replay.BadMinutesAfter, r.Replay.BadMinutesBefore)
	assert.EqualValues(t, 3, *r.Pods, "the load rises at 8:00, which is not within the lead yet")
	assert.EqualValues(t, 3, f.asked.Load(), "three weeks, one by one")
	assert.EqualValues(t, forecast.CheckHistory/forecast.Step, f.points.Load())

	s := f.series()
	assert.InDelta(t, 0.7, *s.CPUPerPod, 1e-9)
	assert.EqualValues(t, 2, *s.MinReplicas)
	assert.EqualValues(t, 100, *s.MaxReplicas)
	require.Len(t, s.Measured, 288)
	require.Len(t, s.Forecast, 288)
	assert.Equal(t, f.server.Now(), s.Forecast[0].Time, "it begins where the load ends")
	assert.Nil(t, s.Measured[287].ForecastCPUCores)
	require.Len(t, s.Checks, 1)
	assert.Equal(t, "2026-03-11", s.Checks[0].Day)
	assert.Equal(t, forecast.StateReady, s.Checks[0].State)
	assert.Equal(t, r.Limits, s.Checks[0].Limits)

	// Ten minutes later the rise is within the lead, without another forecast.
	f.later(10 * time.Minute)
	assert.Greater(t, *f.report("api").Pods, int32(3))

	// An edit of something else needs no new forecast.
	f.asked.Store(0)
	f.forecastAll()
	assert.Zero(t, f.asked.Load())

	// An hour later it only reads what is new.
	f.later(50 * time.Minute)
	f.points.Store(0)
	f.forecastAll()
	assert.EqualValues(t, 1, f.asked.Load())
	assert.EqualValues(t, 14, f.points.Load())
	s = f.series()
	last := s.Measured[287]
	require.NotNil(t, last.ForecastCPUCores)
	assert.InDelta(t, last.CPUCores, *last.ForecastCPUCores, 3)
	assert.Nil(t, s.Measured[277].ForecastCPUCores, "too late for the first forecast")
	assert.Equal(t, r.CheckedAt, f.report("api").CheckedAt)

	// The next day it checks again.
	f.later(23 * time.Hour)
	f.forecastAll()
	require.Len(t, f.series().Checks, 2)
	assert.Equal(t, "2026-03-12", f.series().Checks[0].Day)
	assert.Equal(t, f.server.Now(), *f.report("api").CheckedAt)

	// Without metrics, the last forecast stays for a day.
	f.broken.Store(true)
	f.later(2 * time.Hour)
	f.forecastAll()
	assert.Equal(t, forecast.StateReady, f.report("api").State)
	f.later(23 * time.Hour)
	r = f.report("api")
	assert.Equal(t, forecast.StateWaiting, r.State)
	assert.Equal(t, []forecast.Code{forecast.MetricsUnavailable}, codes(r))
	assert.Nil(t, r.Pods)
	f.broken.Store(false)
	f.forecastAll()
	assert.Equal(t, forecast.StateReady, f.report("api").State)

	// Old checks are removed, and everything about the forecast once it is off.
	f.later(91 * 24 * time.Hour)
	f.forecastAll()
	require.Len(t, f.series().Checks, 1)
	c.Send(t, scaledByKEDA("api", autoscalingv1alpha1.ForecastOff), deployment("api"), scaledObjectFor("api"))
	require.NoError(t, f.server.syncForecasts(t.Context()))
	assert.Nil(t, f.report("api"))
	assert.Empty(t, f.series().Checks)
	assert.Zero(t, f.count("jobs WHERE kind = 'forecast'"))
}

// TestForecast_Off has nothing that turns it on.
func TestForecast_Off(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", "")
	f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api")).Results(t, api)
	f.policy("all", `{"priority": 1, "settings": {"autoscaling": {"utilizationTargets": "keep"}}}`)
	f.forecastAll()
	assert.Zero(t, f.count("jobs"))
	assert.Zero(t, f.count("forecasts"))
	assert.Zero(t, f.all.Load())
	assert.Nil(t, f.report("api"))
	assert.Equal(t, &forecast.Series{Measured: []forecast.MeasuredPoint{}, Forecast: []forecast.Point{}, Checks: []forecast.DayCheck{}}, f.series())
}

func TestForecast_NotCovered(t *testing.T) {
	type change = func(*unstructured.Unstructured)
	for name, test := range map[string]struct {
		status func(*autoscalingv1alpha1.Tailoring)
		object change
		state  forecast.State
		code   forecast.Code
	}{
		"no autoscaler": {code: forecast.NoKeda, status: func(t *autoscalingv1alpha1.Tailoring) { t.Status.Autoscalers = nil }},
		"plain HPA": {code: forecast.PlainHPA, status: func(t *autoscalingv1alpha1.Tailoring) {
			t.Status.Autoscalers = []autoscalingv1alpha1.DetectedAutoscaler{{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "api"}}
		}},
		"HPA besides": {code: forecast.SeveralAutoscalers, status: func(t *autoscalingv1alpha1.Tailoring) {
			t.Status.Autoscalers = append(t.Status.Autoscalers, autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "api"})
		}},
		"VPA besides": {state: forecast.StateReady, status: func(t *autoscalingv1alpha1.Tailoring) {
			t.Status.Autoscalers = append(t.Status.Autoscalers, autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: "api"})
		}},
		"gone":   {code: forecast.NoKeda, object: set("other", "metadata", "name")},
		"paused": {code: forecast.Paused, object: set(map[string]any{"autoscaling.keda.sh/paused": "true"}, "metadata", "annotations")},
		"no minimum": {code: forecast.ScalesToZero, object: func(u *unstructured.Unstructured) {
			unstructured.RemoveNestedField(u.Object, "spec", "minReplicaCount")
		}},
		"idle":           {code: forecast.ScalesToZero, object: set(int64(0), "spec", "idleReplicaCount")},
		"formula":        {code: forecast.HasFormula, object: set("a + b", "spec", "advanced", "scalingModifiers", "formula")},
		"fixed":          {code: forecast.FixedReplicas, object: set(int64(2), "spec", "maxReplicaCount")},
		"no cpu trigger": {code: forecast.NoCPUTrigger, status: func(t *autoscalingv1alpha1.Tailoring) { cpuTarget(t).Resource = "memory" }},
		"unknown request": {code: forecast.RequestNotConfirmed, state: forecast.StateWaiting, status: func(t *autoscalingv1alpha1.Tailoring) {
			cpuTarget(t).After, cpuTarget(t).State, cpuTarget(t).Reason = nil, autoscalingv1alpha1.TargetWaiting, sizing.ReasonRequestNotConfirmed
		}},
		"VPA changes the request": {code: forecast.RequestNotConfirmed, status: func(t *autoscalingv1alpha1.Tailoring) {
			cpuTarget(t).After, cpuTarget(t).State, cpuTarget(t).Reason = nil, autoscalingv1alpha1.TargetNotConvertible, sizing.ReasonVPAActive
		}},
		"fixed value": {state: forecast.StateReady, status: func(t *autoscalingv1alpha1.Tailoring) {
			cpuTarget(t).Before, cpuTarget(t).After = autoscalingv1alpha1.TargetValue{AverageValue: new(resource.MustParse("700m"))}, nil
			cpuTarget(t).State, cpuTarget(t).RequestBase = autoscalingv1alpha1.TargetFixed, nil
		}},
		"unreadable minimum": {code: forecast.ScalesToZero, object: set("two", "spec", "minReplicaCount")},
		"numbers with a point and a behavior": {state: forecast.StateReady, object: func(u *unstructured.Unstructured) {
			set(2.0, "spec", "minReplicaCount")(u)
			set(map[string]any{"scaleDown": map[string]any{"stabilizationWindowSeconds": int64(600)}},
				"spec", "advanced", "horizontalPodAutoscalerConfig", "behavior")(u)
		}},
		"out of memory": {code: forecast.Constrained, status: func(t *autoscalingv1alpha1.Tailoring) {
			t.Status.LastAnalysis.Signals[0].OOMKills = new(int32(50))
		}},
		"not analyzed": {state: forecast.StateChecking, status: func(t *autoscalingv1alpha1.Tailoring) { t.Status = autoscalingv1alpha1.TailoringStatus{} }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newForecaster(t)
			api := scaledByKEDA("api", autoscalingv1alpha1.ForecastShow)
			if test.status != nil {
				test.status(api)
			}
			object := scaledObjectFor("api")
			if test.object != nil {
				test.object(object)
			}
			f.cluster("east", f.metrics, api, deployment("api"), object).Results(t, api)
			f.forecastAll()
			r := f.report("api")
			require.NotNil(t, r)
			if test.state == "" {
				test.state = forecast.StateNotCovered
			}
			assert.Equal(t, test.state, r.State, "%+v", r.Reasons)
			if test.code == "" {
				assert.Empty(t, r.Reasons)
				return
			}
			assert.Equal(t, []forecast.Code{test.code}, codes(r))
			assert.Empty(t, f.series().Forecast)
			require.Len(t, f.series().Checks, 1)
			if test.code != forecast.Constrained {
				assert.Zero(t, f.asked.Load(), "it reads no load for nothing")
			}
		})
	}
}

// TestForecast_Interruptions has reasons that go away by themselves.
func TestForecast_Interruptions(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastShow)
	c := f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api"))
	c.Results(t, api)
	f.forecastAll()
	before := f.report("api")

	// During a rollout, the last known request still counts.
	target := *cpuTarget(api)
	cpuTarget(api).After, cpuTarget(api).State, cpuTarget(api).Reason = nil, autoscalingv1alpha1.TargetWaiting, sizing.ReasonRolloutInProgress
	c.Results(t, api)
	f.later(time.Hour)
	f.forecastAll()
	assert.Equal(t, forecast.StateReady, f.report("api").State)
	assert.InDelta(t, 0.7, *f.series().CPUPerPod, 1e-9)
	*cpuTarget(api) = target
	c.Results(t, api)

	// While it is paused there is no forecast, and afterwards the last check still counts.
	c.Send(t, api, deployment("api"), scaledObjectFor("api", set(map[string]any{"autoscaling.keda.sh/paused": "true"}, "metadata", "annotations")))
	f.later(time.Hour)
	f.forecastAll()
	assert.Equal(t, []forecast.Code{forecast.Paused}, codes(f.report("api")))
	assert.Equal(t, forecast.StateReady, f.series().Checks[0].State, "the test of that day stays")
	c.Send(t, api, deployment("api"), scaledObjectFor("api"))
	f.later(time.Hour)
	f.forecastAll()
	assert.Equal(t, forecast.StateReady, f.report("api").State)
	assert.Equal(t, before.CheckedAt, f.report("api").CheckedAt)

	// Another maximum is checked at once.
	c.Send(t, api, deployment("api"), scaledObjectFor("api", set(int64(60), "spec", "maxReplicaCount")))
	f.later(time.Hour)
	f.forecastAll()
	assert.Equal(t, f.server.Now(), *f.report("api").CheckedAt)
	assert.EqualValues(t, 60, *f.series().MaxReplicas)
}

func TestForecast_Settings(t *testing.T) {
	f := newForecaster(t)
	api, web := scaledByKEDA("api", ""), scaledByKEDA("web", "")
	c := f.cluster("east", f.metrics, api, web, deployment("api"), deployment("web"), scaledObjectFor("api"), scaledObjectFor("web"))
	c.Results(t, api, web)
	f.policy("api", `{"priority": 1, "scope": {"include": [{"names": ["api"]}]}, "settings": {"autoscaling": {"forecast": "show"}},
		"guardrails": {"maxForecastErrorPercent": 7}}`)
	f.forecastAll()
	require.NotNil(t, f.report("api"))
	assert.Equal(t, forecast.Limits{MaxErrorPercent: 7, MaxExtraPodHoursPercent: 15}, f.report("api").Limits)
	assert.Nil(t, f.report("web"), "the policy isn't for it")

	f.override(`{"settings": {"autoscaling": {"forecast": "off"}}}`)
	f.forecastAll()
	assert.Nil(t, f.report("api"))
	f.exec("DELETE FROM workload_overrides")
	f.forecastAll()
	assert.NotNil(t, f.report("api"))

	c.Send(t, api, annotated(deployment("api"), "disabled"), scaledObjectFor("api"))
	f.forecastAll()
	assert.Nil(t, f.report("api"), "the owner of the workload has opted out")
}

func TestForecast_Starts(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastShow)
	c := f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api"))
	c.Results(t, api)
	send := func(seconds int64, ages ...time.Duration) {
		t.Helper()
		var content agentlink.PodStarts
		for _, age := range ages {
			content.Starts = append(content.Starts, agentlink.PodStart{At: f.server.Now().Add(-age), Seconds: seconds})
		}
		data, err := json.Marshal(content)
		require.NoError(t, err)
		k := agentlink.PodStartsKey(appNamespace, "Deployment", "api")
		_, err = f.db.Exec(t.Context(), `INSERT INTO cluster_objects (cluster_id, api_group, kind, namespace, name, version, hash, memory, content)
			VALUES ($1, $2, $3, $4, $5, '', '', '{}', $6) ON CONFLICT (cluster_id, api_group, kind, namespace, name) DO UPDATE SET content = excluded.content`,
			c.ID, k.Group, k.Kind, k.Namespace, k.Name, string(data))
		require.NoError(t, err)
	}
	send(200, time.Hour, 2*time.Hour, 3*time.Hour)
	f.forecastAll()
	assert.Equal(t, forecast.Lead{Minutes: 15, Source: forecast.LeadDefault, Pods: 3}, *f.report("api").Lead)

	// The agent forgets old ones, but the server doesn't, and it counts none twice.
	f.later(time.Hour)
	send(200, 2*time.Hour, time.Minute, time.Minute)
	f.forecastAll()
	assert.Equal(t, forecast.Lead{Minutes: 5, Source: forecast.LeadMeasured, Pods: 5}, *f.report("api").Lead)

	f.later(time.Hour)
	send(2*60*60, 0)
	f.forecastAll()
	r := f.report("api")
	assert.Equal(t, []forecast.Code{forecast.StartsTooSlowly}, codes(r))
	assert.EqualValues(t, 6, r.Lead.Pods)

	f.later(31 * 24 * time.Hour)
	f.forecastAll()
	assert.Zero(t, f.report("api").Lead.Pods)
}

// TestForecast_Agents has clusters whose agent can't help.
func TestForecast_Agents(t *testing.T) {
	f := newForecaster(t)
	old := scaledByKEDA("api", autoscalingv1alpha1.ForecastShow)
	remote := scaledByKEDA("remote", autoscalingv1alpha1.ForecastShow)
	remote.Spec.Target.Cluster, remote.Spec.Target.Name = "elsewhere", "api"
	c := f.cluster("east", nil, old, remote, deployment("api"), scaledObjectFor("api"))
	c.Results(t, old, remote)
	c.Set(t, "capabilities = ARRAY['"+agentlink.CapabilitySnapshot+"', '"+agentlink.CapabilityClickHouse+"', '"+agentlink.CapabilityStatus+"']")
	f.agents.ConnectClickHouse("east", oldAgent{})
	f.forecastAll()
	assert.Equal(t, []forecast.Code{forecast.AgentTooOld}, codes(f.report("api")))

	w := workloadNamed("api")
	w.Cluster = "elsewhere"
	reports, err := f.server.Forecasts(t.Context(), []policies.Workload{w})
	require.NoError(t, err)
	assert.Equal(t, forecast.NoAgent, reports[w].Reasons[0].Code)
}

// oldAgent doesn't know the query for the load.
type oldAgent struct{}

func (oldAgent) RunQuery(context.Context, clickhouse.Query) (int, []byte, error) {
	return 0, nil, fmt.Errorf("unknown query: %w", metrics.ErrNotSupported)
}

// TestForecast_Missing has a workload that is gone, and an agent without metrics.
func TestForecast_Missing(t *testing.T) {
	f := newForecaster(t)
	gone, blind := scaledByKEDA("api", autoscalingv1alpha1.ForecastShow), scaledByKEDA("api", autoscalingv1alpha1.ForecastShow)
	f.cluster("east", f.metrics, gone, scaledObjectFor("api")).Results(t, gone)
	west := f.cluster("west", nil, blind, deployment("api"), scaledObjectFor("api"))
	west.Results(t, blind)
	west.Set(t, "metrics_source = 'agent', capabilities = ARRAY['"+agentlink.CapabilitySnapshot+"', '"+agentlink.CapabilityStatus+"']")
	f.forecastAll()
	assert.Nil(t, f.report("api"), "the analysis says that it is gone")
	w := workloadNamed("api")
	w.Cluster = "west"
	reports, err := f.server.Forecasts(t.Context(), []policies.Workload{w})
	require.NoError(t, err)
	require.Equal(t, forecast.StateWaiting, reports[w].State)
	assert.Contains(t, reports[w].Reasons[0].Message, "has no metrics backend")
}

// TestForecast_SameWorkload has two Tailorings for it. The older one counts.
func TestForecast_SameWorkload(t *testing.T) {
	f := newForecaster(t)
	first, second := scaledByKEDA("api", autoscalingv1alpha1.ForecastShow), scaledByKEDA("newer", autoscalingv1alpha1.ForecastShow)
	first.CreationTimestamp = metav1.NewTime(f.server.Now().Add(-time.Hour))
	second.CreationTimestamp = metav1.NewTime(f.server.Now())
	second.Spec.Target.Name = "api"
	c := f.cluster("east", f.metrics, first, second, deployment("api"), scaledObjectFor("api"))
	c.Results(t, first, second)
	f.forecastAll()
	assert.Equal(t, []string{"payments/api"}, f.texts("SELECT substr(job_key, strpos(job_key, '/') + 1) FROM forecasts"))
	assert.EqualValues(t, 3, f.asked.Load())

	c.Send(t, second, deployment("api"), scaledObjectFor("api"))
	c.Results(t, second)
	f.forecastAll()
	assert.Equal(t, []string{"payments/newer"}, f.texts("SELECT substr(job_key, strpos(job_key, '/') + 1) FROM forecasts"))
	assert.Len(t, f.series().Checks, 1)
}

// TestForecast_HistoryArrives looks every hour for what is missing, but only reads all of
// the load when that is there.
func TestForecast_HistoryArrives(t *testing.T) {
	const day = 24 * time.Hour
	f := newForecaster(t)
	start := time.Unix(f.now.Load(), 0)
	var since atomic.Pointer[time.Time]
	from := func(at time.Time) { since.Store(&at) }
	f.metrics.Load = func(at time.Time) float64 {
		f.points.Add(1)
		if at.Before(*since.Load()) {
			return math.NaN()
		}
		return officeHours(at)
	}
	from(start.Add(day))
	w := scaledByKEDA("api", autoscalingv1alpha1.ForecastShow)
	f.cluster("east", f.metrics, w, deployment("api"), scaledObjectFor("api")).Results(t, w)

	step := func(state forecast.State, message string, all bool) {
		t.Helper()
		points := f.points.Load()
		f.forecastAll()
		report := f.report("api")
		require.NotNil(t, report)
		require.Equal(t, state, report.State, "%+v", report.Reasons)
		if message != "" {
			assert.Contains(t, report.Reasons[0].Message, message)
			assert.Equal(t, forecast.NotEnoughHistory, report.Reasons[0].Code)
		}
		if got := f.points.Load() - points; all {
			assert.Greater(t, got, int64(6000))
		} else {
			assert.Less(t, got, int64(20))
		}
		f.later(forecast.Every)
	}
	step(forecast.StateWaiting, "There is no cpu usage", true)
	step(forecast.StateWaiting, "There is no cpu usage", false)

	from(start.Add(-10 * day)) // Somebody corrected the label of the cluster.
	step(forecast.StateWaiting, "There are 10 of the 14 days", true)
	step(forecast.StateWaiting, "There are 10 of the 14 days", false)
	f.broken.Store(true)
	step(forecast.StateWaiting, "", false)
	assert.Equal(t, forecast.MetricsUnavailable, f.report("api").Reasons[0].Code)
	f.broken.Store(false)
	step(forecast.StateWaiting, "There are 10 of the 14 days", false)

	f.later(4*day - 7*forecast.Every)
	step(forecast.StateWaiting, "There are 13 of the 14 days", true) // The daily check.
	step(forecast.StateReady, "", true)
	step(forecast.StateReady, "", false)
}

// TestForecast_Gap waits for the daily check, because nothing says when a gap is filled.
func TestForecast_Gap(t *testing.T) {
	f := newForecaster(t)
	now := time.Unix(f.now.Load(), 0)
	f.metrics.Load = func(at time.Time) float64 {
		f.points.Add(1)
		if at.After(now.Add(-10*24*time.Hour)) && at.Before(now.Add(-5*24*time.Hour)) {
			return math.NaN()
		}
		return officeHours(at)
	}
	w := scaledByKEDA("api", autoscalingv1alpha1.ForecastShow)
	f.cluster("east", f.metrics, w, deployment("api"), scaledObjectFor("api")).Results(t, w)
	for range 3 {
		f.forecastAll()
		require.Equal(t, forecast.NotEnoughHistory, f.report("api").Reasons[0].Code)
		f.later(forecast.Every)
	}
	assert.Less(t, f.points.Load(), int64(6100))
}

// served returns what the agent of the cluster east was sent, by ScaledObject.
func (f *forecaster) served() (list map[string]*agentv1.Forecast, complete bool) {
	f.t.Helper()
	require.NoError(f.t, f.server.sendForecasts(f.t.Context()))
	list = map[string]*agentv1.Forecast{}
	for _, m := range f.agents.Forecasts("east") {
		complete = complete || m.GetComplete()
		for _, one := range m.GetForecasts() {
			list[one.GetScaledObject()] = one
		}
	}
	return list, complete
}

func TestForecast_Sent(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastShow)
	c := f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api"))
	c.Results(t, api)
	f.forecastAll()
	list, complete := f.served()
	assert.Empty(t, list, "it is only shown")
	assert.True(t, complete, "the agent forgets what it had")

	// Turning it on needs no other forecast.
	f.asked.Store(0)
	api.Spec.Autoscaling.Forecast = autoscalingv1alpha1.ForecastWrite
	c.Send(t, api, deployment("api"), scaledObjectFor("api"))
	f.forecastAll()
	assert.Zero(t, f.asked.Load())
	list, _ = f.served()
	require.Len(t, list, 1)
	m := list["api"]
	assert.Equal(t, appNamespace, m.GetNamespace())
	assert.Equal(t, f.server.Now(), m.GetStart().AsTime())
	assert.Equal(t, forecast.Step, m.GetStep().AsDuration())
	assert.Equal(t, f.server.Now().Add(24*time.Hour), m.GetValidUntil().AsTime())
	assert.NotEmpty(t, m.GetInputs())
	steps, rise := int32(0), int32(-1)
	for _, r := range m.GetRuns() {
		if rise < 0 && r.GetPods() > 3 {
			rise = steps
		}
		steps += r.GetSteps()
	}
	assert.EqualValues(t, 288, steps)
	assert.EqualValues(t, 2, rise, "at 7:40, a step and 15 minutes of lead before 8:00")

	list, complete = f.served()
	assert.Empty(t, list, "nothing is new")
	assert.False(t, complete)
	f.agents.ConnectAgain("east")
	list, complete = f.served()
	assert.Len(t, list, 1)
	assert.True(t, complete)

	// Without metrics, the last one counts until it expires.
	f.broken.Store(true)
	f.later(2 * time.Hour)
	f.forecastAll()
	list, _ = f.served()
	assert.Empty(t, list)

	// Turning it off doesn't wait for them.
	api.Spec.Autoscaling.Forecast = autoscalingv1alpha1.ForecastShow
	c.Send(t, api, deployment("api"), scaledObjectFor("api"))
	f.forecastAll()
	list, _ = f.served()
	assert.Equal(t, agentv1.ForecastWithheld_FORECAST_WITHHELD_OFF, list["api"].GetWithheld())
	list, _ = f.served()
	assert.Empty(t, list)
}

func TestForecast_SentAge(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastWrite)
	f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api")).Results(t, api)
	f.policy("age", `{"priority": 1, "guardrails": {"maxForecastAgeHours": 3}}`)
	f.forecastAll()
	list, _ := f.served()
	assert.Equal(t, f.server.Now().Add(3*time.Hour), list["api"].GetValidUntil().AsTime())
}

func TestForecast_SentWithheld(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastWrite)
	c := f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api"))
	c.Results(t, api)
	f.forecastAll()
	f.served()
	c.Send(t, api, deployment("api"), scaledObjectFor("api", set(map[string]any{"autoscaling.keda.sh/paused": "true"}, "metadata", "annotations")))
	f.forecastAll()
	list, _ := f.served()
	assert.Equal(t, agentv1.ForecastWithheld_FORECAST_WITHHELD_OFF, list["api"].GetWithheld())

	c.Send(t, api, deployment("api"), scaledObjectFor("api"))
	f.metrics.Load = func(t time.Time) float64 { return 5 + 4*math.Mod(math.Sin(float64(t.Unix()))*43758.5453, 1) }
	f.later(25 * time.Hour)
	f.forecastAll()
	list, _ = f.served()
	assert.Equal(t, agentv1.ForecastWithheld_FORECAST_WITHHELD_NOT_ACCURATE, list["api"].GetWithheld(), "%+v", f.report("api"))
}

func TestForecast_Trigger(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastWrite)
	c := f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api"))
	c.Results(t, api)
	f.forecastAll()
	require.Equal(t, forecast.StateReady, f.report("api").State)

	trigger := f.report("api").Trigger
	require.NotNil(t, trigger)
	assert.Equal(t, forecast.TriggerNotAdded, trigger.State)
	assert.Equal(t, forecast.NoAddress, trigger.Reason.Code)

	address := "http://sartor-forecast.sartor-system.svc:8082"
	c.Set(t, "forecast_address = $2, capabilities = ARRAY['"+agentlink.CapabilityForecast+"']", address)
	trigger = f.report("api").Trigger
	assert.Equal(t, forecast.TriggerNotAdded, trigger.State)
	assert.Equal(t, forecast.NotAnalyzed, trigger.Reason.Code)
	assert.Equal(t, address+"/v1/"+appNamespace+"/api", trigger.URL)

	url := address + "/v1/" + appNamespace + "/api"
	api.Status.ForecastTrigger = &autoscalingv1alpha1.ForecastTrigger{
		ScaledObject: "api", URL: url, State: autoscalingv1alpha1.ForecastTriggerProposed, PRNumber: 7,
	}
	c.Results(t, api)
	trigger = f.report("api").Trigger
	assert.Equal(t, forecast.TriggerProposed, trigger.State)
	assert.Equal(t, url, trigger.URL)

	triggered := scaledObjectFor("api",
		set([]any{
			map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "70"}},
			map[string]any{"type": "metrics-api", "name": agentlink.ForecastTrigger, "metadata": map[string]any{"url": url}},
		}, "spec", "triggers"),
		set(map[string]any{"failureThreshold": int64(3), "replicas": int64(2)}, "spec", "fallback"))
	c.Send(t, api, deployment("api"), triggered)
	f.exec("UPDATE cluster_objects SET updated_at = '" + f.server.Now().Add(-time.Minute).Format(time.RFC3339Nano) +
		"' WHERE cluster_id = " + fmt.Sprint(c.ID) + " AND kind = 'ScaledObject'")
	trigger = f.report("api").Trigger
	assert.Equal(t, forecast.TriggerStarting, trigger.State, "%+v", trigger)
	require.NotNil(t, trigger.Fallback)
	assert.True(t, *trigger.Fallback)
	require.NotNil(t, trigger.Answer)
	assert.Equal(t, forecast.AnswerForecast, trigger.Answer.Reason)
	assert.EqualValues(t, 3, trigger.Answer.Pods)
	require.NotNil(t, trigger.Answer.ValidUntil)
	assert.Equal(t, f.server.Now().Add(24*time.Hour), *trigger.Answer.ValidUntil)

	answer := func(lastRead time.Time) {
		t.Helper()
		content, err := json.Marshal(agentlink.ForecastAnswer{
			Kind: "Deployment", Name: "api", Reason: "Forecast", LastReadAt: &lastRead,
		})
		require.NoError(t, err)
		k := agentlink.ForecastAnswerKey(appNamespace, "api")
		_, err = f.db.Exec(t.Context(), `INSERT INTO cluster_objects
			(cluster_id, api_group, kind, namespace, name, version, hash, memory, content, updated_at)
			VALUES ($1, $2, $3, $4, $5, '', '', '{}', $6, $7)
			ON CONFLICT (cluster_id, api_group, kind, namespace, name) DO UPDATE
				SET content = excluded.content, updated_at = excluded.updated_at`,
			c.ID, k.Group, k.Kind, k.Namespace, k.Name, string(content), f.server.Now())
		require.NoError(t, err)
	}
	answer(f.server.Now().Add(-time.Minute))
	seen, err := f.server.triggerSeen(t.Context(), workloadOf(api, "east"), "api")
	require.NoError(t, err)
	assert.Equal(t, engine.TriggerSeen{
		Has: true, URL: url, Fallback: new(int32(2)), LastReadAt: new(f.server.Now().Add(-time.Minute)),
	}, seen)
	seen, err = f.server.triggerSeen(t.Context(), workloadOf(api, "west"), "api")
	require.NoError(t, err)
	assert.Zero(t, seen, "another cluster has its own")
	trigger = f.report("api").Trigger
	assert.Equal(t, forecast.TriggerRead, trigger.State)
	require.NotNil(t, trigger.LastReadAt)
	assert.Equal(t, f.server.Now().Add(-time.Minute), *trigger.LastReadAt)
	api.Status.ForecastTrigger.Reason = string(forecast.SharedFile)
	api.Status.ForecastTrigger.Message = "the agent of the cluster west doesn't answer KEDA"
	c.Results(t, api)
	trigger = f.report("api").Trigger
	assert.Equal(t, forecast.TriggerRead, trigger.State)
	assert.Equal(t, &forecast.Reason{Code: forecast.SharedFile, Message: api.Status.ForecastTrigger.Message}, trigger.Reason)
	api.Status.ForecastTrigger.Reason, api.Status.ForecastTrigger.Message = "", ""
	c.Results(t, api)

	answer(f.server.Now().Add(-11 * time.Minute))
	f.exec("UPDATE cluster_objects SET updated_at = '" + f.server.Now().Add(-11*time.Minute).Format(time.RFC3339Nano) +
		"' WHERE cluster_id = " + fmt.Sprint(c.ID) + " AND kind = 'ScaledObject'")
	trigger = f.report("api").Trigger
	assert.Equal(t, forecast.TriggerNotRead, trigger.State)
	require.NotNil(t, trigger.Reason)
	assert.Equal(t, forecast.NotReadAnyMore, trigger.Reason.Code)

	f.exec("UPDATE cluster_objects SET updated_at = '" + f.server.Now().Format(time.RFC3339Nano) +
		"' WHERE cluster_id = " + fmt.Sprint(c.ID) + " AND kind = 'ScaledObject'")
	assert.Equal(t, forecast.TriggerNotRead, f.report("api").Trigger.State, "another edit doesn't start it again")

	api.Status.ForecastTrigger.State = autoscalingv1alpha1.ForecastTriggerInGit
	api.Status.ForecastTrigger.PRNumber = 0
	c.Results(t, api)
	c.Send(t, api, deployment("api"), scaledObjectFor("api"))
	f.exec("UPDATE cluster_objects SET updated_at = '" + f.server.Now().Add(-time.Hour).Format(time.RFC3339Nano) +
		"' WHERE cluster_id = " + fmt.Sprint(c.ID) + " AND kind = 'ScaledObject'")
	trigger = f.report("api").Trigger
	assert.Equal(t, forecast.TriggerStarting, trigger.State, "merged but not deployed, however long that takes")
	require.NotNil(t, trigger.Reason)
	assert.Equal(t, forecast.NotDeployed, trigger.Reason.Code)

	api.Status.ForecastTrigger = &autoscalingv1alpha1.ForecastTrigger{
		ScaledObject: "api", URL: url, State: autoscalingv1alpha1.ForecastTriggerRemoved, Reason: "RemovedByHand",
		Message: "taken out by hand",
	}
	c.Results(t, api)
	trigger = f.report("api").Trigger
	assert.Equal(t, forecast.TriggerRemoved, trigger.State)
	assert.Equal(t, "taken out by hand", trigger.Reason.Message)

	// In show mode a trigger that is still there is left over, and the agent has no forecast.
	api.Status.ForecastTrigger.State = autoscalingv1alpha1.ForecastTriggerProposed
	api.Spec.Autoscaling.Forecast = autoscalingv1alpha1.ForecastShow
	c.Send(t, api, deployment("api"), triggered)
	c.Results(t, api)
	f.forecastAll()
	trigger = f.report("api").Trigger
	require.NotNil(t, trigger)
	assert.Equal(t, forecast.TriggerLeftOver, trigger.State, "%+v", trigger)
	require.NotNil(t, trigger.Reason)
	require.NotNil(t, trigger.Answer)
	assert.Equal(t, forecast.AnswerOff, trigger.Answer.Reason)
	assert.EqualValues(t, forecast.NoForecastPods, trigger.Answer.Pods)
}

// KEDA before 2.17 scales to a fallback after one failed read, so there Sartor adds none,
// and no trigger next to one.
func TestForecast_TriggerOldKEDA(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastWrite)
	c := f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api"))
	c.Results(t, api)
	f.forecastAll()
	c.Set(t, "forecast_address = $2, capabilities = ARRAY['"+agentlink.CapabilityForecast+"']", "http://sartor-forecast.sartor-system.svc:8082")
	autoscaler := func(name, version string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "autoscaling/v2", "kind": "HorizontalPodAutoscaler",
			"metadata": map[string]any{"namespace": appNamespace, "name": name, "labels": map[string]any{"app.kubernetes.io/version": version}},
		}}
	}
	ownVersion := set("1.0", "metadata", "labels", "app.kubernetes.io/version")
	fallback := set(map[string]any{"failureThreshold": int64(3), "replicas": int64(5)}, "spec", "fallback")
	for name, tt := range map[string]struct {
		objects []client.Object
		want    engine.TriggerWant
		no      bool
		code    forecast.Code
	}{
		"old":               {[]client.Object{scaledObjectFor("api"), autoscaler("keda-hpa-api", "2.16.1")}, engine.TriggerAdd, true, forecast.NotAnalyzed},
		"new":               {[]client.Object{scaledObjectFor("api"), autoscaler("keda-hpa-api", "2.17.0")}, engine.TriggerAdd, false, forecast.NotAnalyzed},
		"unknown":           {[]client.Object{scaledObjectFor("api")}, engine.TriggerAdd, true, forecast.NotAnalyzed},
		"another name":      {[]client.Object{scaledObjectFor("api", set("mine", "status", "hpaName")), autoscaler("mine", "2.21.2")}, engine.TriggerAdd, false, forecast.NotAnalyzed},
		"own version":       {[]client.Object{scaledObjectFor("api", ownVersion), autoscaler("keda-hpa-api", "9.1.0")}, engine.TriggerAdd, true, forecast.NotAnalyzed},
		"version of others": {[]client.Object{scaledObjectFor("api", ownVersion), autoscaler("keda-hpa-api", "1.0"), scaledObjectFor("web"), autoscaler("keda-hpa-web", "2.17.2")}, engine.TriggerAdd, false, forecast.NotAnalyzed},
		"old with fallback": {[]client.Object{scaledObjectFor("api", fallback), autoscaler("keda-hpa-api", "2.14.0")}, engine.TriggerNothing, true, forecast.KedaTooOld},
		"new with fallback": {[]client.Object{scaledObjectFor("api", fallback), autoscaler("keda-hpa-api", "2.21.2")}, engine.TriggerAdd, false, forecast.NotAnalyzed},
	} {
		t.Run(name, func(t *testing.T) {
			c.Send(t, append([]client.Object{api, deployment("api")}, tt.objects...)...)
			wish, err := f.server.forecastWish(t.Context(), "east", api, autoscalingv1alpha1.ForecastWrite)
			require.NoError(t, err)
			assert.Equal(t, tt.want, wish.Want, wish.Message)
			assert.Equal(t, tt.no, wish.NoFallback)
			assert.Equal(t, strings.HasPrefix(name, "old"), wish.DropFallback)
			trigger := f.report("api").Trigger
			assert.Equal(t, tt.code, trigger.Reason.Code)
			switch {
			case wish.DropFallback:
				assert.Equal(t, new(false), trigger.FallbackSupported)
			case wish.NoFallback:
				assert.Nil(t, trigger.FallbackSupported, "nobody knows")
			default:
				assert.Equal(t, new(true), trigger.FallbackSupported)
			}
		})
	}
}

// Another request or target counts only after an analysis with it, which comes soon.
func TestForecast_OtherInputs(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastWrite)
	api.Status.LastAnalysis.Timestamp = metav1.NewTime(f.server.Now())
	c := f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api"))
	c.Results(t, api)
	f.sync(f.server)
	f.forecastAll()
	list, _ := f.served()
	before := list["api"].GetInputs()
	f.exec("UPDATE jobs SET run_at = now() + interval '5 hours' WHERE kind = 'analyze'")

	f.later(10 * time.Minute)
	other := scaledObjectFor("api", set([]any{
		map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "50"}},
	}, "spec", "triggers"))
	c.Send(t, api, deployment("api"), other)
	f.forecastAll()
	r := f.report("api")
	assert.Equal(t, forecast.StateWaiting, r.State)
	assert.Equal(t, []forecast.Code{forecast.RequestNotConfirmed}, codes(r))
	list, _ = f.served()
	assert.Equal(t, before, list["api"].GetInputs(), "the agent sees that it isn't for this target")
	assert.EqualValues(t, 1, f.count("jobs WHERE kind = 'analyze' AND run_at <= now()"))
	assert.EqualValues(t, 1, f.count("tailoring_status WHERE status->>'nextAnalysisTime' = '"+f.server.Now().Format(time.RFC3339)+"'"))

	f.later(time.Minute)
	api.Status.LastAnalysis.Timestamp = metav1.NewTime(f.server.Now())
	cpuTarget(api).After.AverageValue = new(resource.MustParse("500m"))
	c.Results(t, api)
	f.forecastAll()
	assert.Equal(t, forecast.StateReady, f.report("api").State)
	list, _ = f.served()
	assert.NotEqual(t, before, list["api"].GetInputs())
	assert.InDelta(t, 0.5, *f.series().CPUPerPod, 1e-9)
}

// The target went from 70% to 90% after the last analysis and before the first forecast.
func TestForecast_FirstWithOldAnalysis(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastWrite)
	api.Status.LastAnalysis.Timestamp = metav1.NewTime(f.server.Now().Add(-5 * time.Hour))
	other := scaledObjectFor("api", set([]any{
		map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "90"}},
	}, "spec", "triggers"))
	c := f.cluster("east", f.metrics, api, deployment("api"), other)
	c.Results(t, api)
	f.sync(f.server)
	f.forecastAll()
	assert.Equal(t, []forecast.Code{forecast.RequestNotConfirmed}, codes(f.report("api")))
	assert.EqualValues(t, 1, f.count("jobs WHERE kind = 'analyze' AND run_at <= now()"), "the next analysis comes soon")

	f.later(10 * time.Minute)
	api.Status.LastAnalysis.Timestamp = metav1.NewTime(f.server.Now())
	cpuTarget(api).After.AverageValue = new(resource.MustParse("900m"))
	c.Results(t, api)
	f.forecastAll()
	assert.Equal(t, forecast.StateReady, f.report("api").State)
	assert.InDelta(t, 0.9, *f.series().CPUPerPod, 1e-9)
}

// The Deployment of a ScaledObject was replaced by one with another name.
func TestForecast_SentForTheSameScaledObject(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastWrite)
	c := f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api"))
	c.Results(t, api)
	f.forecastAll()
	f.exec("INSERT INTO forecasts SELECT (jsonb_populate_record(f, '{\"name\": \"old\", \"job_key\": \"x\"}')).* FROM forecasts f WHERE name = 'api'")
	list, _ := f.served()
	require.NotEmpty(t, list["api"].GetRuns())
	f.exec("DELETE FROM forecasts WHERE name = 'old'")
	list, _ = f.served()
	assert.NotEmpty(t, list["api"].GetRuns(), "the agent gets the one that is left again")
	list, _ = f.served()
	assert.Empty(t, list)
	f.exec("DELETE FROM forecasts")
	list, _ = f.served()
	assert.Equal(t, agentv1.ForecastWithheld_FORECAST_WITHHELD_OFF, list["api"].GetWithheld())
}

// 2,000 forecasts take several messages, of which only the last one is complete.
func TestForecast_SentInParts(t *testing.T) {
	f := newForecaster(t)
	c := f.cluster("east", f.metrics)
	served := servedForecast{ScaledObject: "x", Start: f.server.Now(), ValidUntil: f.server.Now()}
	for i := range 288 {
		served.Runs = append(served.Runs, podRun{1, int32(i * 1000)})
	}
	content, err := json.Marshal(served)
	require.NoError(t, err)
	_, err = f.db.Exec(t.Context(), `INSERT INTO forecasts (cluster, namespace, kind, name, component, api_group, cluster_id, job_key, report, data, served)
		SELECT 'east', 'shop', 'Deployment', 'w' || i, '', 'apps', $1, i::text, '{}', '{}', ($2::jsonb || jsonb_build_object('scaledObject', 'w' || i))::json
		FROM generate_series(1, 2000) i`, c.ID, string(content))
	require.NoError(t, err)
	require.NoError(t, f.server.sendForecasts(t.Context()))
	messages, count := f.agents.Forecasts("east"), 0
	require.Greater(t, len(messages), 2)
	for i, m := range messages {
		count += len(m.GetForecasts())
		assert.LessOrEqual(t, proto.Size(m), maxForecastsSize+100)
		assert.Equal(t, i == len(messages)-1, m.GetComplete())
	}
	assert.Equal(t, 2000, count)
	started := time.Now()
	require.NoError(t, f.server.sendForecasts(t.Context()))
	t.Logf("nothing new in %s", time.Since(started))
}

// What an analysis wants, and what the API says while no analysis has said more.
func TestForecast_TriggerWish(t *testing.T) {
	f := newForecaster(t)
	const address = "http://sartor-forecast.sartor-system.svc:8082"
	api, web := scaledByKEDA("api", autoscalingv1alpha1.ForecastWrite), scaledByKEDA("web", autoscalingv1alpha1.ForecastShow)
	web.Status.Autoscalers = nil
	c := f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api"), web, deployment("web"))
	c.Results(t, api, web)
	f.forecastAll()
	reads := func(name string) *unstructured.Unstructured {
		return scaledObjectFor(name, set([]any{
			map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "70"}},
			map[string]any{"type": "metrics-api", "name": agentlink.ForecastTrigger, "metadata": map[string]any{"url": address + "/v1/" + appNamespace + "/" + name}},
		}, "spec", "triggers"))
	}
	write := autoscalingv1alpha1.ForecastWrite
	check := func(of *autoscalingv1alpha1.Tailoring, mode autoscalingv1alpha1.ForecastMode, want engine.TriggerWant, reason string) *engine.TriggerWish {
		t.Helper()
		wish, err := f.server.forecastWish(t.Context(), "east", of, mode)
		require.NoError(t, err)
		assert.Equal(t, want, wish.Want, wish.Message)
		assert.Equal(t, reason, wish.Reason)
		return wish
	}

	check(api, write, engine.TriggerNothing, "NoAddress")
	check(web, write, engine.TriggerNothing, "NoScaledObject")
	c.Send(t, api, deployment("api"), reads("api"))
	assert.Empty(t, check(api, write, engine.TriggerKeep, "").URL, "it stays as it is while the address isn't known")

	c.Set(t, "forecast_address = $2, capabilities = ARRAY['"+agentlink.CapabilityForecast+"']", address+"/")
	wish := check(api, write, engine.TriggerAdd, "")
	assert.Equal(t, address+"/v1/"+appNamespace+"/api", wish.URL)
	assert.EqualValues(t, 2, wish.MinReplicas)
	assert.EqualValues(t, 15, wish.LeadMinutes)
	assert.Positive(t, wish.PodHoursBefore)
	check(api, "", engine.TriggerAdd, "")
	check(api, autoscalingv1alpha1.ForecastShow, engine.TriggerRemove, "")

	c.Send(t, api, deployment("api"), scaledObjectFor("api"))
	check(api, autoscalingv1alpha1.ForecastShow, engine.TriggerNothing, "ModeOff")
	recorded := api.DeepCopy()
	recorded.Status.ForecastTrigger = &autoscalingv1alpha1.ForecastTrigger{ScaledObject: "api"}
	check(recorded, autoscalingv1alpha1.ForecastShow, engine.TriggerRemove, "")

	// Another cluster has the same names and the same file, and its own mode.
	west := api.DeepCopy()
	west.Spec.Target.Cluster = "west"
	check(west, "", engine.TriggerNothing, "ModeOff")
	f.exec("INSERT INTO forecasts SELECT (jsonb_populate_record(f, '{\"cluster\": \"west\", \"job_key\": \"x\"}')).* FROM forecasts f WHERE name = 'api'")
	check(west, "", engine.TriggerNothing, "ScaledObjectGone")

	f.later(25 * time.Hour)
	check(api, write, engine.TriggerNothing, string(forecast.MetricsUnavailable))
	assert.Equal(t, forecast.ForecastNotReady, f.report("api").Trigger.Reason.Code)
	c.Send(t, api, deployment("api"), reads("api"))
	check(api, write, engine.TriggerKeep, "")
	f.exec("DELETE FROM forecasts")
	check(api, write, engine.TriggerKeep, "")
	c.Send(t, api, deployment("api"))
	check(api, write, engine.TriggerNothing, "ScaledObjectGone")
}

func TestRecordReason(t *testing.T) {
	assert.Equal(t, &forecast.Reason{Code: "RemovedByHand", Message: "text"}, recordReason(nil, "RemovedByHand", "text"))
	for reason, want := range map[string]forecast.Code{
		"": "x", "NotReady": forecast.ForecastNotReady, "NoScaledObject": forecast.NoKeda, "ScaledObjectGone": forecast.NoKeda,
		"AutoscalerNotInGit": forecast.NotInGit, "ListNotInFile": forecast.NotEditable, "GitUnavailable": forecast.NotEditable,
		"GitPaused": forecast.WriteBackOff, "KedaTooOld": forecast.KedaTooOld,
	} {
		got := recordReason(&autoscalingv1alpha1.ForecastTrigger{Reason: reason, Message: "from the analysis"}, "x", "text")
		assert.Equal(t, &forecast.Reason{Code: want, Message: "from the analysis"}, got)
	}
}

// The server says the same as the agent, which has the same forecast.
func TestTriggerAnswer(t *testing.T) {
	start := time.Date(2026, 3, 11, 8, 0, 0, 0, time.UTC)
	made := &madeForecast{served: &servedForecast{
		ScaledObject: "api", Start: start, ValidUntil: start.Add(24 * time.Hour), Runs: []podRun{{2, 4}, {1, 60}},
	}}
	write := forecast.Report{Mode: autoscalingv1alpha1.ForecastWrite}
	for name, tt := range map[string]struct {
		made   *madeForecast
		report forecast.Report
		facts  triggerFacts
		after  time.Duration
		reason forecast.AnswerReason
		pods   int32
	}{
		"first step":            {made: made, report: write, reason: forecast.AnswerForecast, pods: 4},
		"another clock":         {made: made, report: write, after: -time.Minute, reason: forecast.AnswerForecast, pods: 4},
		"far too early":         {made: made, report: write, after: -time.Hour, reason: forecast.AnswerExpired},
		"third step":            {made: made, report: write, after: 10 * time.Minute, reason: forecast.AnswerForecast, pods: 60},
		"at most the maximum":   {made: made, report: write, after: 10 * time.Minute, facts: triggerFacts{scaled: &agentlink.Scaled{Max: 20}}, reason: forecast.AnswerForecast, pods: 20},
		"after the last":        {made: made, report: write, after: 15 * time.Minute, reason: forecast.AnswerExpired},
		"withheld":              {made: &madeForecast{served: &servedForecast{Withheld: forecast.AnswerNotAccurate}}, report: write, reason: forecast.AnswerNotAccurate},
		"what the agent says":   {made: made, report: write, facts: triggerFacts{answer: &agentlink.ForecastAnswer{Reason: "TargetChanged"}}, reason: "TargetChanged"},
		"turned off":            {made: &madeForecast{}, reason: forecast.AnswerOff},
		"nothing was sent yet":  {made: &madeForecast{}, report: write},
		"only the agent has it": {made: &madeForecast{}, report: write, facts: triggerFacts{answer: &agentlink.ForecastAnswer{Reason: "Forecast"}}},
	} {
		t.Run(name, func(t *testing.T) {
			got := tt.made.triggerAnswer(tt.report, tt.facts, "http://agent", start.Add(tt.after))
			if tt.reason == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tt.reason, got.Reason)
			assert.Equal(t, max(tt.pods, forecast.NoForecastPods), got.Pods)
			assert.Nil(t, tt.made.triggerAnswer(tt.report, tt.facts, "", start), "no address")
		})
	}
}

// What the API says about a trigger that is live.
func TestTrigger_LiveReasons(t *testing.T) {
	now := time.Date(2026, 3, 12, 8, 0, 0, 0, time.UTC)
	record := func(reason string) *autoscalingv1alpha1.ForecastTrigger {
		return &autoscalingv1alpha1.ForecastTrigger{ScaledObject: "api", PRNumber: 7, Reason: reason, Message: "from the analysis"}
	}
	for name, tt := range map[string]struct {
		mode     autoscalingv1alpha1.ForecastMode
		record   *autoscalingv1alpha1.ForecastTrigger
		pr       autoscalingv1alpha1.PRState
		keda     string
		fallback bool
		state    forecast.TriggerState
		code     forecast.Code
		msgHas   string
		unread   bool
	}{
		"fine":                              {mode: "write", keda: "2.21.2", fallback: true, state: forecast.TriggerRead},
		"old without a fallback":            {mode: "write", keda: "2.16.1", state: forecast.TriggerRead},
		"old with a fallback":               {mode: "write", keda: "2.16.1", fallback: true, state: forecast.TriggerRead, code: forecast.KedaTooOld},
		"old with fallback, needs approval": {mode: "write", record: record(engine.ReasonNeedsApproval), keda: "2.16.1", fallback: true, state: forecast.TriggerRead, code: forecast.KedaTooOld, msgHas: "doesn't take the fallback out itself"},
		"old in another cluster":            {mode: "write", record: record("KedaTooOld"), keda: "2.21.2", state: forecast.TriggerRead, code: forecast.KedaTooOld},
		"old, never read":                   {mode: "write", keda: "2.16.1", fallback: true, unread: true, state: forecast.TriggerNotRead, code: forecast.KedaTooOld},
		"old, needs approval, never read":   {mode: "write", record: record(engine.ReasonNeedsApproval), keda: "2.16.1", fallback: true, unread: true, state: forecast.TriggerNotRead, code: forecast.KedaTooOld, msgHas: "by hand"},
		"new, never read":                   {mode: "write", keda: "2.21.2", fallback: true, unread: true, state: forecast.TriggerNotRead, code: forecast.NeverRead},
		"shared file, never read":           {mode: "write", record: record("SharedFile"), keda: "2.21.2", unread: true, state: forecast.TriggerNotRead, code: forecast.NeverRead},
		"unknown with a fallback":           {mode: "write", fallback: true, state: forecast.TriggerRead},
		"left over, not analyzed":           {mode: "show", state: forecast.TriggerLeftOver, code: forecast.NotAnalyzed},
		"left over, proposed":               {mode: "show", record: record("RemovalProposed"), pr: autoscalingv1alpha1.PRStateOpen, state: forecast.TriggerLeftOver, code: forecast.RemovalProposed},
		"left over, merged":                 {mode: "show", record: record("RemovalProposed"), pr: autoscalingv1alpha1.PRStateMerged, state: forecast.TriggerLeftOver, code: forecast.NotDeployed},
		"left over, closed":                 {mode: "show", record: record("RemovalProposed"), pr: autoscalingv1alpha1.PRStateClosed, state: forecast.TriggerLeftOver, code: forecast.PullRequestClosed},
		"left over, only recommends":        {mode: "show", record: record("RecommendOnly"), state: forecast.TriggerLeftOver, code: "RecommendOnly"},
	} {
		t.Run(name, func(t *testing.T) {
			m := &madeForecast{}
			answer := &agentlink.ForecastAnswer{LastReadAt: &now}
			if tt.unread {
				answer.LastReadAt = nil
			}
			got := m.trigger(policies.Workload{Namespace: "shop"}, forecast.Report{Mode: tt.mode}, triggerFacts{
				record: tt.record, prState: tt.pr, keda: tt.keda, scaled: &agentlink.Scaled{Reads: true, Fallback: tt.fallback},
				answer: answer,
			}, now)
			assert.Equal(t, tt.state, got.State)
			if tt.code == "" {
				assert.Nil(t, got.Reason)
				return
			}
			require.NotNil(t, got.Reason)
			assert.Equal(t, tt.code, got.Reason.Code)
			assert.NotEmpty(t, got.Reason.Message)
			if tt.msgHas != "" {
				assert.Contains(t, got.Reason.Message, tt.msgHas)
			}
		})
	}
}

func TestTriggerFactsOf_Broken(t *testing.T) {
	broken := []byte("{")
	for _, contents := range [][3][]byte{{broken}, {nil, broken}, {nil, nil, broken}} {
		_, err := triggerFactsOf(workloadNamed("api"), contents[0], contents[1], contents[2], "", "", nil)
		require.Error(t, err)
	}
}

// Without the database, nothing is decided and nothing is sent as if there were none.
func TestForecast_NoDatabase(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastWrite)
	f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api")).Results(t, api)
	f.forecastAll()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.server.forecastWish(ctx, "east", api, autoscalingv1alpha1.ForecastWrite)
	require.Error(t, err)
	_, err = f.server.triggerSeen(ctx, workloadNamed("api"), "api")
	require.Error(t, err)
	_, err = f.server.Forecasts(ctx, []policies.Workload{workloadNamed("api")})
	require.Error(t, err)
	require.NoError(t, f.server.sendForecasts(ctx), "it only notes that")
	require.Error(t, f.server.sendForecastsTo(ctx, "east"))
	require.NoError(t, f.server.sendForecastsTo(t.Context(), "gone"), "it went away")

	// The next round sends what this one couldn't.
	list, complete := f.served()
	assert.Len(t, list, 1)
	assert.True(t, complete)

	// The workload is deleted, and the agent stops the forecast of it.
	f.exec("DELETE FROM forecasts")
	list, _ = f.served()
	assert.Equal(t, agentv1.ForecastWithheld_FORECAST_WITHHELD_OFF, list["api"].GetWithheld())
	list, _ = f.served()
	assert.Empty(t, list)
}

// What another version stored and this one can't read is an error, and never no pods.
func TestForecast_Unreadable(t *testing.T) {
	f := newForecaster(t)
	api := scaledByKEDA("api", autoscalingv1alpha1.ForecastWrite)
	c := f.cluster("east", f.metrics, api, deployment("api"), scaledObjectFor("api"))
	c.Results(t, api)
	f.forecastAll()
	read := func() error {
		_, err := f.server.Forecasts(t.Context(), []policies.Workload{workloadNamed("api")})
		return err
	}
	require.NoError(t, read())
	for column, value := range map[string]string{"report": `{"state": 1}`, "data": `{"scaledObject": 1}`, "served": `{"scaledObject": 1}`} {
		t.Run(column, func(t *testing.T) {
			f.exec("CREATE TABLE kept AS SELECT * FROM forecasts")
			f.exec("UPDATE forecasts SET " + column + " = '" + value + "', updated_at = now()")
			require.ErrorContains(t, read(), "a forecast can't be read")
			if column == "served" {
				require.NoError(t, f.server.sendForecasts(t.Context()), "other agents get theirs")
				assert.Empty(t, f.agents.Forecasts("east"))
			} else {
				_, err := f.server.forecastWish(t.Context(), "east", api, autoscalingv1alpha1.ForecastWrite)
				require.Error(t, err)
			}
			f.exec("DELETE FROM forecasts")
			f.exec("INSERT INTO forecasts SELECT * FROM kept")
			f.exec("DROP TABLE kept")
			require.NoError(t, read())
		})
	}
	for name, table := range map[string]string{"clusters": "agents", "objects": "cluster_objects"} {
		t.Run("without the "+name, func(t *testing.T) {
			f.failing("SELECT", table, func() {
				_, err := f.server.forecastWish(t.Context(), "east", api, autoscalingv1alpha1.ForecastWrite)
				require.Error(t, err)
			})
		})
	}

	f.exec(`UPDATE cluster_objects SET content = '{"spec": {"triggers": 1}}' WHERE kind = 'ScaledObject'`)
	require.Error(t, read())
	_, err := f.server.forecastWish(t.Context(), "east", api, autoscalingv1alpha1.ForecastWrite)
	require.Error(t, err)
	_, err = f.server.triggerSeen(t.Context(), workloadNamed("api"), "api")
	require.Error(t, err)
}
