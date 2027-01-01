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
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// scaledContainer is a container of a scaled workload; empty values are unset.
// Its usage is what the sizing starts from.
type scaledContainer struct {
	name                                                                 string
	cpuRequest, cpuLimit, memoryRequest, memoryLimit, cpuUsage, memUsage string
	// native makes it a native sidecar, injected one that only the pods have.
	native, injected bool
}

func app() scaledContainer {
	return scaledContainer{name: "app", cpuRequest: "1", memoryRequest: "1Gi", memoryLimit: "1Gi", cpuUsage: "200m", memUsage: "400Mi"}
}

func percent(res string, v int32) scaling.Metric {
	return scaling.Metric{Resource: res, Utilization: v}
}

func fixed(res, v string) scaling.Metric { return scaling.Metric{Resource: res, Value: q(v)} }

// measured adds what an HPA reports for pods that request r and use half of it.
func measured(m scaling.Metric, r string) scaling.Metric {
	half := q(r).AsApproximateFloat64() / 2
	m.Current = &scaling.MetricStatus{Utilization: 50, Value: *resource.NewMilliQuantity(int64(half*1000), resource.DecimalSI)}
	return m
}

func scaledWorkload(metrics []scaling.Metric, containers ...scaledContainer) (*metricstest.Source, Input) {
	in := testInput()
	in.Conversion = &ConversionOptions{}
	in.View = WorkloadView{Current: map[string]autoscalingv1alpha1.ResourceRequirements{}, Replicas: ptr.To(int32(3))}
	pods := &metricsapi.PodRequests{Pods: 3, Sidecars: true, CPU: map[string]metricsapi.PodRequest{}, Memory: map[string]metricsapi.PodRequest{}}
	var usage []metricsapi.ContainerMetrics
	for _, sc := range containers {
		c := corev1.Container{Name: sc.name, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{}}}
		set := func(l corev1.ResourceList, name corev1.ResourceName, v string) {
			if v != "" {
				l[name] = resource.MustParse(v)
			}
		}
		set(c.Resources.Requests, corev1.ResourceCPU, sc.cpuRequest)
		set(c.Resources.Requests, corev1.ResourceMemory, sc.memoryRequest)
		set(c.Resources.Limits, corev1.ResourceCPU, sc.cpuLimit)
		set(c.Resources.Limits, corev1.ResourceMemory, sc.memoryLimit)
		if sc.cpuRequest != "" {
			pods.CPU[sc.name] = metricsapi.PodRequest{Min: *q(sc.cpuRequest), Max: *q(sc.cpuRequest), Pods: 3}
		}
		if sc.memoryRequest != "" {
			pods.Memory[sc.name] = metricsapi.PodRequest{Min: *q(sc.memoryRequest), Max: *q(sc.memoryRequest), Pods: 3}
		}
		if sc.injected {
			continue
		}
		if sc.native {
			c.RestartPolicy = ptr.To(corev1.ContainerRestartPolicyAlways)
			in.View.InitContainers = append(in.View.InitContainers, c)
		} else {
			in.View.Containers = append(in.View.Containers, c)
			in.View.Current[sc.name] = CurrentResources(&c)
		}
		if sc.cpuUsage != "" {
			usage = append(usage, metricsapi.ContainerMetrics{
				ContainerName: sc.name, P95CPU: q(sc.cpuUsage), P99CPU: q(sc.cpuUsage), P95Memory: q(sc.memUsage), P99Memory: q(sc.memUsage),
			})
		}
	}
	hpa := autoscalingv1alpha1.DetectedAutoscaler{
		Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", MinReplicas: ptr.To(int32(2)), MaxReplicas: ptr.To(int32(10)),
	}
	for _, m := range metrics {
		if m.Value == nil {
			hpa.UtilizationTargets = append(hpa.UtilizationTargets, autoscalingv1alpha1.UtilizationTarget{
				Resource: m.Resource, Container: m.Container, AverageUtilization: m.Utilization,
			})
		}
	}
	in.View.Autoscalers = []autoscalingv1alpha1.DetectedAutoscaler{hpa}
	setDetails(&in, scaling.Details{Metrics: metrics})
	src := &metricstest.Source{
		GetContainerMetricsFunc: func(context.Context, string, metricsapi.Workload, time.Duration) ([]metricsapi.ContainerMetrics, error) {
			return usage, nil
		},
		GetPodRequestsFunc:    func(context.Context, string, metricsapi.Workload) (*metricsapi.PodRequests, error) { return pods, nil },
		GetScalingSignalsFunc: noScalingHistory,
	}
	return src, in
}

func setDetails(in *Input, d scaling.Details) {
	in.View.AutoscalerDetails = map[string]scaling.Details{scaling.DetailsKey(autoscalingv1alpha1.AutoscalerKindHPA, "web"): d}
}

func changeDetails(in *Input, change func(*scaling.Details)) {
	d := in.View.AutoscalerDetails[scaling.DetailsKey(autoscalingv1alpha1.AutoscalerKindHPA, "web")]
	change(&d)
	setDetails(in, d)
}

func convertedOf(t *testing.T, src metricsapi.Source, in Input) (*autoscalingv1alpha1.TargetConversion, *Result) {
	t.Helper()
	res, err := Analyze(context.Background(), src, in)
	require.NoError(t, err)
	require.NotNil(t, res.Scaling.Conversion)
	return res.Scaling.Conversion, res
}

func recommended(c *autoscalingv1alpha1.TargetConversion) map[string]string {
	out := map[string]string{}
	for _, c := range c.Containers {
		for kind, v := range map[string]*autoscalingv1alpha1.ResourceValues{"request": c.Recommended.Requests, "limit": c.Recommended.Limits} {
			for _, res := range resources {
				if q := valueOf(v, res); q != nil {
					out[c.Name+" "+res+" "+kind] = q.String()
				}
			}
		}
	}
	return out
}

func TestConversion_CPU(t *testing.T) {
	src, in := scaledWorkload([]scaling.Metric{measured(percent("cpu", 70), "1")}, app())
	conv, _ := convertedOf(t, src, in)

	assert.Equal(t, autoscalingv1alpha1.UtilizationTargetsKeep, conv.UtilizationTargets)
	assert.Equal(t, autoscalingv1alpha1.CPURequestFloorScalingPoint, conv.CPURequestFloor)
	assert.Empty(t, conv.Message)
	require.Len(t, conv.Targets, 1)
	target := conv.Targets[0]
	assert.Equal(t, autoscalingv1alpha1.TargetConvertible, target.State, target.Message)
	assert.Equal(t, int32(70), *target.Before.AverageUtilization)
	assert.Equal(t, "700m", target.After.AverageValue.String())
	assert.Equal(t, "1", target.RequestBase.String())
	assert.Equal(t, map[string]string{"app cpu request": "700m"}, recommended(conv))

	in.Conversion = &ConversionOptions{CPURequestFloor: autoscalingv1alpha1.CPURequestFloorUsage}
	conv, _ = convertedOf(t, src, in)
	assert.Equal(t, "500m", recommended(conv)["app cpu request"], "sized like a workload that nothing scales: at most halved at once")
}

// TestConversion_CanBeHigherThanTheRecommendation: a nearly idle workload is
// sized below the usage at which it scales now, a converted one isn't.
func TestConversion_CanBeHigherThanTheRecommendation(t *testing.T) {
	idle := app()
	idle.cpuUsage = "100m"
	src, in := scaledWorkload([]scaling.Metric{measured(percent("cpu", 60), "1")}, idle)
	src.GetScalingSignalsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) (*metricsapi.ScalingSignals, error) {
		return &metricsapi.ScalingSignals{
			Containers: map[string]metricsapi.UsageSignals{"app": {CPU: metricsapi.UsageStats{TotalMedian: ptr.To(0.3618)}}},
			Replicas:   metricsapi.ReplicaHistory{Median: ptr.To(3.0)},
		}, nil
	}
	conv, res := convertedOf(t, src, in)
	assert.Equal(t, "201m", res.Recommendations[0].Requests.CPU.String(), "maxChangePercent doesn't limit it")
	assert.Equal(t, autoscalingv1alpha1.TargetConvertible, conv.Targets[0].State, conv.Targets[0].Message)
	assert.Equal(t, "600m", recommended(conv)["app cpu request"])

	in.Conversion.CPURequestFloor = autoscalingv1alpha1.CPURequestFloorUsage
	conv, _ = convertedOf(t, src, in)
	assert.Equal(t, "500m", recommended(conv)["app cpu request"], "sized from usage, so maxChangePercent limits it")
}

func TestConversion_Memory(t *testing.T) {
	src, in := scaledWorkload([]scaling.Metric{measured(percent("memory", 70), "1Gi")}, app())
	conv, _ := convertedOf(t, src, in)
	assert.Equal(t, autoscalingv1alpha1.TargetConvertible, conv.Targets[0].State, conv.Targets[0].Message)
	assert.Equal(t, "717Mi", conv.Targets[0].After.AverageValue.String())
	// 1.2 x 717Mi, and the request follows the limit.
	assert.Equal(t, map[string]string{"app memory request": "861Mi", "app memory limit": "861Mi"}, recommended(conv))

	changeDetails(&in, func(d *scaling.Details) { d.Tolerance = 0.2 })
	conv, _ = convertedOf(t, src, in)
	assert.Equal(t, "933Mi", recommended(conv)["app memory limit"], "a larger tolerance needs more room")
}

// TestConversion_ChangesNothing: without convert or a request floor that is
// set, and as long as nothing is written to Git, the settings only change what is
// shown.
func TestConversion_ChangesNothing(t *testing.T) {
	limited := app()
	limited.cpuLimit = "2"
	const convert, usage, point = autoscalingv1alpha1.UtilizationTargetsConvert, autoscalingv1alpha1.CPURequestFloorUsage, autoscalingv1alpha1.CPURequestFloorScalingPoint
	refused := func(context.Context, []autoscalingv1alpha1.ConversionTarget) TargetCheck {
		return TargetCheck{State: autoscalingv1alpha1.TargetNotConvertible, Reason: "AutoscalerNotInGit", Message: "The file has none."}
	}
	percentages := []ConversionOptions{
		{UtilizationTargets: convert, OnlyShown: "Off."},
		{UtilizationTargets: convert, CPURequestFloor: usage, OnlyShown: "Off."},
		{UtilizationTargets: convert, Check: refused},
		{CPURequestFloor: point},
	}
	for name, tc := range map[string]struct {
		metrics []scaling.Metric
		options []ConversionOptions
	}{
		"cpu percentage":    {[]scaling.Metric{measured(percent("cpu", 70), "1")}, percentages},
		"memory percentage": {[]scaling.Metric{measured(percent("memory", 70), "1Gi")}, percentages},
		"both":              {[]scaling.Metric{measured(percent("cpu", 70), "1"), measured(percent("memory", 70), "1Gi")}, percentages},
		"fixed cpu":         {[]scaling.Metric{fixed("cpu", "700m")}, []ConversionOptions{{UtilizationTargets: convert, CPURequestFloor: usage}}},
		"fixed memory":      {[]scaling.Metric{fixed("memory", "700Mi")}, []ConversionOptions{{UtilizationTargets: convert}, {CPURequestFloor: point}}},
	} {
		t.Run(name, func(t *testing.T) {
			var want string
			for _, o := range append([]ConversionOptions{
				{}, {UtilizationTargets: autoscalingv1alpha1.UtilizationTargetsKeep}, {CPURequestFloor: usage},
			}, tc.options...) {
				src, in := scaledWorkload(tc.metrics, limited)
				in.Conversion = &o
				conv, res := convertedOf(t, src, in)
				assert.Equal(t, o.OnlyShown, conv.Message, "%+v", o)
				res.Scaling.Conversion = nil
				got, err := json.Marshal(res)
				require.NoError(t, err)
				if want == "" {
					want = string(got)
				}
				assert.Equal(t, want, string(got), "%+v", o)
			}
		})
	}
}

func turnedOn(in *Input) {
	in.Conversion.UtilizationTargets = autoscalingv1alpha1.UtilizationTargetsConvert
}

func containerScaling(t *testing.T, res *Result) *autoscalingv1alpha1.ContainerScaling {
	t.Helper()
	require.NotEmpty(t, res.Scaling.Containers)
	return &res.Scaling.Containers[0]
}

func stepsOf(rec *strategy.Recommendation, v strategy.Value) (keys []string) {
	for _, s := range rec.Explanation.Steps(v) {
		keys = append(keys, s.Key)
	}
	return keys
}

func TestConversion_TurnedOn(t *testing.T) {
	src, in := scaledWorkload([]scaling.Metric{measured(percent("cpu", 70), "1")}, app())
	turnedOn(&in)
	var asked []autoscalingv1alpha1.ConversionTarget
	in.Conversion.Check = func(_ context.Context, targets []autoscalingv1alpha1.ConversionTarget) TargetCheck {
		asked = targets
		return TargetCheck{}
	}
	conv, res := convertedOf(t, src, in)
	require.Len(t, asked, 1)
	assert.Equal(t, "700m", asked[0].After.AverageValue.String())
	assert.Equal(t, autoscalingv1alpha1.TargetConverted, conv.Targets[0].State)
	assert.Empty(t, conv.Containers, "the recommendation has them")
	assert.Empty(t, conv.Message)
	assert.Equal(t, "700m", res.Recommendations[0].Requests.CPU.String())
	assert.Contains(t, stepsOf(&res.Recommendations[0], strategy.CPURequest), StepCPURequestFloor)
	assert.NotContains(t, res.Scaling.AlignedResources, "cpu")
	cs := containerScaling(t, res)
	assert.Equal(t, "The 70% cpu target of HorizontalPodAutoscaler web becomes 700m per pod, which doesn't depend on the request: sized from usage.", cs.CPU.Reason)
	assert.Equal(t, "700m", cs.CPU.Request.String())
	assert.Nil(t, cs.CPU.Impact, "the percentage has no effect any more")
	assert.Contains(t, res.Scaling.Reason, "The cpu target of HorizontalPodAutoscaler web becomes a fixed value.")

	in.Conversion.CPURequestFloor = autoscalingv1alpha1.CPURequestFloorUsage
	_, res = convertedOf(t, src, in)
	assert.Equal(t, "500m", res.Recommendations[0].Requests.CPU.String())
}

// TestConversion_TurnedOnForOneResource: a resource that isn't worth converting is
// sized for its percentage, as if the other one had none.
func TestConversion_TurnedOnForOneResource(t *testing.T) {
	src, in := scaledWorkload([]scaling.Metric{measured(percent("cpu", 70), "1"), measured(percent("memory", 150), "1Gi")}, app())
	turnedOn(&in)
	conv, res := convertedOf(t, src, in)
	assert.Equal(t, autoscalingv1alpha1.TargetConverted, conv.Targets[0].State)
	assert.Equal(t, ReasonNotLowered, conv.Targets[1].Reason)
	assert.Equal(t, "700m", res.Recommendations[0].Requests.CPU.String())
	assert.NotNil(t, containerScaling(t, res).Memory.TargetUtilization)
}

// TestConversion_Waiting: requests aren't lowered while a target can't be converted
// yet, because that would move the usage at which pods are added.
func TestConversion_Waiting(t *testing.T) {
	waits := func(reason string) func(context.Context, []autoscalingv1alpha1.ConversionTarget) TargetCheck {
		return func(context.Context, []autoscalingv1alpha1.ConversionTarget) TargetCheck {
			return TargetCheck{State: autoscalingv1alpha1.TargetWaiting, Reason: reason, Message: "Later."}
		}
	}
	src, in := scaledWorkload([]scaling.Metric{measured(percent("cpu", 70), "1")}, app())
	_, before := convertedOf(t, src, in)
	require.Equal(t, -1, before.Recommendations[0].Requests.CPU.Cmp(*q("1")))

	turnedOn(&in)
	in.Conversion.Check = waits(ReasonGitUnavailable)
	conv, res := convertedOf(t, src, in)
	assert.Equal(t, ReasonGitUnavailable, conv.Targets[0].Reason)
	assert.Equal(t, "1", res.Recommendations[0].Requests.CPU.String())
	assert.Contains(t, stepsOf(&res.Recommendations[0], strategy.CPURequest), StepTargetWaiting)
	assert.Equal(t, before.Recommendations[0].Requests.Memory.String(), res.Recommendations[0].Requests.Memory.String(), "memory doesn't wait")

	in.Conversion.Check = nil
	changeDetails(&in, func(d *scaling.Details) { d.Metrics[0].Current = nil })
	conv, res = convertedOf(t, src, in)
	assert.Equal(t, ReasonRequestNotConfirmed, conv.Targets[0].Reason)
	assert.Equal(t, "1", res.Recommendations[0].Requests.CPU.String())

	in.Conversion.OnlyShown = "Off."
	_, res = convertedOf(t, src, in)
	assert.Equal(t, before.Recommendations[0].Requests.CPU.String(), res.Recommendations[0].Requests.CPU.String(), "nothing is converted later")
}

func TestConversion_FixedTarget(t *testing.T) {
	limited := app()
	limited.cpuLimit = "2"
	src, in := scaledWorkload([]scaling.Metric{fixed("cpu", "700m"), fixed("memory", "700Mi")}, limited)
	in.Policy.CPULimit = autoscalingv1alpha1.CPULimitRatio
	in.Policy.CPULimitRatio = resource.MustParse("1")
	conv, res := convertedOf(t, src, in)
	require.Len(t, conv.Targets, 2)
	for _, target := range conv.Targets {
		assert.Equal(t, autoscalingv1alpha1.TargetFixed, target.State)
		assert.Empty(t, target.Message)
	}
	assert.Empty(t, conv.Containers)
	limits := res.Recommendations[0].Limits
	assert.Equal(t, "840Mi", limits.Memory.String(), "1.2 x 700Mi")
	require.NotNil(t, limits.CPU)
	assert.Equal(t, "840m", limits.CPU.String())

	for _, o := range []ConversionOptions{
		{UtilizationTargets: autoscalingv1alpha1.UtilizationTargetsConvert},
		{CPURequestFloor: autoscalingv1alpha1.CPURequestFloorScalingPoint},
	} {
		in.Conversion = &o
		conv, floored := convertedOf(t, src, in)
		assert.Equal(t, "Because of cpuRequestFloor scalingPoint, the cpu request stays higher than the usage needs: 700m for container app instead of 500m.", conv.Targets[0].Message)
		assert.Empty(t, conv.Containers, "it doesn't count as a saving")
		assert.Equal(t, "700m", floored.Recommendations[0].Requests.CPU.String())
		assert.Contains(t, stepsOf(&floored.Recommendations[0], strategy.CPURequest), StepCPURequestFloor)
	}
	in.Conversion = &ConversionOptions{}

	in.View.Current["app"].Limits.Memory = q("800Mi")
	_, res = convertedOf(t, src, in)
	assert.Equal(t, "800Mi", res.Recommendations[0].Limits.Memory.String(), "not above the current limit")

	in.View.Autoscalers[0].MinReplicas = ptr.To(int32(10))
	_, res = convertedOf(t, src, in)
	assert.Equal(t, -1, res.Recommendations[0].Limits.Memory.Cmp(*q("800Mi")), "nothing scales with fixed replicas")
}

// TestConversion_FixedTargetRaisesMemoryRequest: the request follows the limit,
// which has to leave room up to the target.
func TestConversion_FixedTargetRaisesMemoryRequest(t *testing.T) {
	cart := scaledContainer{name: "app", cpuRequest: "100m", memoryRequest: "1Gi", memoryLimit: "2Gi", cpuUsage: "50m", memUsage: "384Mi"}
	src, in := scaledWorkload([]scaling.Metric{fixed("memory", "1400Mi")}, cart)
	_, res := convertedOf(t, src, in)
	assert.Equal(t, "1680Mi", res.Recommendations[0].Limits.Memory.String())
	assert.Equal(t, "1680Mi", res.Recommendations[0].Requests.Memory.String())
}

func TestConversion_Containers(t *testing.T) {
	sidecar := scaledContainer{name: "proxy", cpuRequest: "200m", memoryRequest: "128Mi", memoryLimit: "128Mi", cpuUsage: "50m", memUsage: "50Mi"}

	t.Run("a target for the pod is shared by usage", func(t *testing.T) {
		src, in := scaledWorkload([]scaling.Metric{measured(percent("cpu", 70), "1200m")}, app(), sidecar)
		conv, _ := convertedOf(t, src, in)
		assert.Equal(t, "840m", conv.Targets[0].After.AverageValue.String())
		sum := int64(0)
		for _, c := range conv.Containers {
			sum += c.Recommended.Requests.CPU.MilliValue()
		}
		assert.InDelta(t, 840, sum, 2, "both together: %v", recommended(conv))
	})
	t.Run("an injected sidecar keeps its request", func(t *testing.T) {
		injected := sidecar
		injected.injected = true
		src, in := scaledWorkload([]scaling.Metric{measured(percent("cpu", 70), "1200m")}, app(), injected)
		conv, _ := convertedOf(t, src, in)
		assert.Equal(t, "1200m", conv.Targets[0].RequestBase.String(), "the whole running pod counts")
		assert.Equal(t, map[string]string{"app cpu request": "640m"}, recommended(conv), "840m less 200m")
	})
	t.Run("a native sidecar counts, also if the source doesn't know it", func(t *testing.T) {
		native := sidecar
		native.native, native.cpuUsage = true, ""
		src, in := scaledWorkload([]scaling.Metric{measured(percent("cpu", 70), "1200m")}, app(), native)
		pods, _ := src.GetPodRequestsFunc(context.Background(), "", in.Workload)
		pods.Sidecars = false
		delete(pods.CPU, "proxy")
		conv, _ := convertedOf(t, src, in)
		assert.Equal(t, "1200m", conv.Targets[0].RequestBase.String())
		assert.Equal(t, autoscalingv1alpha1.TargetConvertible, conv.Targets[0].State, conv.Targets[0].Message)
	})
	t.Run("a target for one container uses only that one", func(t *testing.T) {
		m := measured(percent("cpu", 50), "1")
		m.Container = "app"
		src, in := scaledWorkload([]scaling.Metric{m}, app(), sidecar)
		conv, _ := convertedOf(t, src, in)
		assert.Equal(t, "500m", conv.Targets[0].After.AverageValue.String())
		assert.Equal(t, "500m", recommended(conv)["app cpu request"])
	})
	t.Run("the lowest of several points counts", func(t *testing.T) {
		m := measured(percent("cpu", 50), "1")
		m.Container = "app"
		src, in := scaledWorkload([]scaling.Metric{measured(percent("cpu", 80), "1"), m}, app())
		conv, _ := convertedOf(t, src, in)
		assert.Equal(t, "500m", recommended(conv)["app cpu request"])
	})
}

func TestConversion_Reasons(t *testing.T) {
	cpu := func() []scaling.Metric { return []scaling.Metric{measured(percent("cpu", 70), "1")} }
	pods := func(src *metricstest.Source, change func(*metricsapi.PodRequests)) {
		p, _ := src.GetPodRequestsFunc(context.Background(), "", metricsapi.Workload{})
		change(p)
	}
	noRequest := scaledContainer{name: "proxy", cpuUsage: "50m", memUsage: "50Mi"}
	tight := app()
	tight.cpuUsage = "2"
	for _, tc := range []struct {
		name       string
		metrics    []scaling.Metric
		containers []scaledContainer
		change     func(*metricstest.Source, *Input)
		state      autoscalingv1alpha1.TargetConversionState
		reason     string
	}{
		{name: "above 100%", metrics: []scaling.Metric{measured(percent("cpu", 150), "1")}, state: "notConvertible", reason: ReasonNotLowered},
		{name: "request too small already", metrics: cpu(), containers: []scaledContainer{tight}, state: "notConvertible", reason: ReasonNotLowered},
		{name: "no usage yet", metrics: cpu(), state: "notConvertible", reason: ReasonNotLowered, change: func(src *metricstest.Source, _ *Input) {
			src.GetContainerMetricsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) ([]metricsapi.ContainerMetrics, error) {
				return []metricsapi.ContainerMetrics{{ContainerName: "app", P95Memory: q("400Mi"), P99Memory: q("400Mi")}}, nil
			}
		}},
		{name: "container without request", metrics: cpu(), containers: []scaledContainer{app(), noRequest}, state: "notConvertible", reason: ReasonContainerWithoutRequest},
		{name: "VPA", metrics: cpu(), state: "notConvertible", reason: ReasonVPAActive, change: func(_ *metricstest.Source, in *Input) {
			in.View.Autoscalers = append(in.View.Autoscalers, autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: "web", UpdateMode: "Auto"})
		}},
		{name: "VPA that is off", metrics: cpu(), state: "convertible", change: func(_ *metricstest.Source, in *Input) {
			in.View.Autoscalers = append(in.View.Autoscalers, autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: "web", UpdateMode: "Off"})
		}},
		{name: "two HPAs", metrics: cpu(), state: "notConvertible", reason: ReasonSeveralAutoscalers, change: func(_ *metricstest.Source, in *Input) {
			in.View.Autoscalers = append(in.View.Autoscalers, autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "other"})
		}},
		{name: "other tool", metrics: cpu(), state: "notConvertible", reason: ReasonOwnedByOtherTool, change: func(_ *metricstest.Source, in *Input) {
			changeDetails(in, func(d *scaling.Details) { d.Owner = "Example/web" })
		}},
		{name: "fixed replicas", metrics: cpu(), state: "notConvertible", reason: ReasonFixedReplicas, change: func(_ *metricstest.Source, in *Input) {
			in.View.Autoscalers[0].MinReplicas = ptr.To(int32(10))
		}},
		{name: "DaemonSet", metrics: cpu(), state: "notConvertible", reason: ReasonUnsupportedKind, change: func(_ *metricstest.Source, in *Input) {
			in.Workload.Kind = metricsapi.KindDaemonSet
		}},
		{name: "only known from metrics", metrics: cpu(), state: "notConvertible", reason: ReasonMetricsOnly, change: func(_ *metricstest.Source, in *Input) {
			in.View.AutoscalerDetails = nil
		}},
		{name: "LimitRange minimum below the current request", metrics: cpu(), state: "convertible", change: func(_ *metricstest.Source, in *Input) {
			in.View.LimitRanges = limitRanges(corev1.LimitRangeItem{Min: corev1.ResourceList{"cpu": resource.MustParse("900m")}})
		}},
		{name: "LimitRange maximum", metrics: cpu(), state: "notConvertible", reason: ReasonLimitTooLow, change: func(_ *metricstest.Source, in *Input) {
			in.View.LimitRanges = limitRanges(corev1.LimitRangeItem{Max: corev1.ResourceList{"cpu": resource.MustParse("500m")}})
		}},
		{name: "LimitRange maximum above the request but below the limit it needs", metrics: cpu(), state: "notConvertible", reason: ReasonLimitTooLow, change: func(_ *metricstest.Source, in *Input) {
			in.Policy.CPULimit, in.Policy.CPULimitRatio = autoscalingv1alpha1.CPULimitRatio, resource.MustParse("2")
			in.View.LimitRanges = limitRanges(corev1.LimitRangeItem{Max: corev1.ResourceList{"cpu": resource.MustParse("750m")}})
		}},
		{name: "request for the pod", metrics: cpu(), state: "notConvertible", reason: ReasonNotLowered, change: func(_ *metricstest.Source, in *Input) {
			in.View.PodResources.Requests = &autoscalingv1alpha1.ResourceValues{CPU: q("1")}
		}},
		{name: "request for the pod and an agent that doesn't know it", metrics: []scaling.Metric{measured(percent("cpu", 70), "2")}, state: "waiting", reason: ReasonRequestNotConfirmed},
		{name: "no numbers in the status", metrics: []scaling.Metric{percent("cpu", 70)}, state: "waiting", reason: ReasonRequestNotConfirmed},
		{name: "too little usage", metrics: []scaling.Metric{{Resource: "cpu", Utilization: 70, Current: &scaling.MetricStatus{Utilization: 1, Value: *q("15m")}}}, state: "waiting", reason: ReasonRequestNotConfirmed},
		{name: "paused", metrics: cpu(), state: "waiting", reason: ReasonPaused, change: func(_ *metricstest.Source, in *Input) {
			changeDetails(in, func(d *scaling.Details) { d.Paused = true })
		}},
		{name: "scaled to zero", metrics: cpu(), state: "waiting", reason: ReasonNoRunningPods, change: func(_ *metricstest.Source, in *Input) { in.View.Replicas = ptr.To(int32(0)) }},
		{name: "different pods", metrics: cpu(), state: "waiting", reason: ReasonRolloutInProgress, change: func(src *metricstest.Source, _ *Input) {
			pods(src, func(p *metricsapi.PodRequests) {
				p.CPU["app"] = metricsapi.PodRequest{Min: *q("500m"), Max: *q("1"), Pods: 3}
			})
		}},
		{name: "not all pods have the container", metrics: cpu(), state: "waiting", reason: ReasonRolloutInProgress, change: func(src *metricstest.Source, _ *Input) {
			pods(src, func(p *metricsapi.PodRequests) {
				p.CPU["app"] = metricsapi.PodRequest{Min: *q("1"), Max: *q("1"), Pods: 2}
			})
		}},
		{name: "a rollout that changes the request", metrics: cpu(), state: "waiting", reason: ReasonRolloutInProgress, change: func(src *metricstest.Source, in *Input) {
			in.View.RollingOut = true
			pods(src, func(p *metricsapi.PodRequests) {
				p.CPU["app"] = metricsapi.PodRequest{Min: *q("500m"), Max: *q("500m"), Pods: 3}
			})
		}},
		{name: "a rollout that keeps the request", metrics: cpu(), state: "convertible", change: func(_ *metricstest.Source, in *Input) { in.View.RollingOut = true }},
		{name: "a rollout without the pods", metrics: cpu(), state: "waiting", reason: ReasonRolloutInProgress, change: func(src *metricstest.Source, in *Input) {
			in.View.RollingOut, src.GetPodRequestsFunc = true, nil
		}},
		{name: "no source for the pods uses the template", metrics: cpu(), state: "convertible", change: func(src *metricstest.Source, _ *Input) { src.GetPodRequestsFunc = nil }},
		{name: "the query fails", metrics: cpu(), state: "waiting", reason: ReasonRequestNotConfirmed, change: func(src *metricstest.Source, _ *Input) {
			src.GetPodRequestsFunc = func(context.Context, string, metricsapi.Workload) (*metricsapi.PodRequests, error) {
				return nil, errors.New("down")
			}
		}},
		{name: "resized while running", metrics: []scaling.Metric{measured(percent("cpu", 70), "2")}, state: "convertible", change: func(src *metricstest.Source, _ *Input) {
			pods(src, func(p *metricsapi.PodRequests) {
				p.CPU["app"] = metricsapi.PodRequest{Min: *q("2"), Max: *q("2"), Pods: 3}
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			containers := tc.containers
			if containers == nil {
				containers = []scaledContainer{app()}
			}
			src, in := scaledWorkload(tc.metrics, containers...)
			if tc.change != nil {
				tc.change(src, &in)
			}
			conv, _ := convertedOf(t, src, in)
			target := conv.Targets[0]
			assert.Equal(t, tc.state, target.State, target.Message)
			assert.Equal(t, tc.reason, target.Reason, target.Message)
			assert.Equal(t, tc.reason != "", target.Message != "")
			assert.Equal(t, tc.state == "convertible", len(conv.Containers) > 0)
		})
	}
}

func limitRanges(item corev1.LimitRangeItem) []policy.LimitRangeItem {
	item.Type = corev1.LimitTypeContainer
	return policy.FromLimitRanges([]corev1.LimitRange{{Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{item}}}})
}

func TestConversion_OneTargetKeepsTheOthers(t *testing.T) {
	one := percent("cpu", 60)
	one.Container = "app" // The HPA hasn't reported it.
	src, in := scaledWorkload([]scaling.Metric{measured(percent("cpu", 70), "1"), one, measured(percent("memory", 70), "1Gi")}, app())
	conv, _ := convertedOf(t, src, in)
	require.Len(t, conv.Targets, 3)
	assert.Equal(t, ReasonRequestNotConfirmed, conv.Targets[0].Reason)
	assert.Contains(t, conv.Targets[0].Message, "Another cpu target")
	assert.Equal(t, autoscalingv1alpha1.TargetConvertible, conv.Targets[2].State, "memory doesn't depend on it")
	assert.Nil(t, conv.Containers[0].Recommended.Requests.CPU)
	assert.NotNil(t, conv.Containers[0].Recommended.Requests.Memory)
}

func TestConversion_ConfirmedRange(t *testing.T) {
	low := percent("cpu", 70)
	low.Current = &scaling.MetricStatus{Utilization: 5, Value: *q("52m")} // 867m to 1060m
	src, in := scaledWorkload([]scaling.Metric{low}, app())
	first, _ := convertedOf(t, src, in)
	require.Equal(t, autoscalingv1alpha1.TargetWaiting, first.Targets[0].State)
	require.NotNil(t, first.Targets[0].ConfirmedRange)

	changeDetails(&in, func(d *scaling.Details) {
		d.Metrics[0].Current = &scaling.MetricStatus{Utilization: 5, Value: *q("59m")} // 984m to 1200m
	})
	in.Conversion.Previous = first
	second, _ := convertedOf(t, src, in)
	assert.Equal(t, autoscalingv1alpha1.TargetConvertible, second.Targets[0].State, "both ranges together: %+v", second.Targets[0])

	changeDetails(&in, func(d *scaling.Details) { d.Metrics[0].Current = nil })
	in.Conversion.Previous = second
	third, _ := convertedOf(t, src, in)
	assert.Equal(t, autoscalingv1alpha1.TargetConvertible, third.Targets[0].State, "a short gap in the numbers doesn't matter")

	old := *second.DeepCopy()
	old.Targets[0].RequestBase = q("2")
	in.Conversion.Previous = &old
	fourth, _ := convertedOf(t, src, in)
	assert.Equal(t, ReasonRequestNotConfirmed, fourth.Targets[0].Reason, "numbers for another request don't count")
}

// TestConversion_SkippedWithoutTargets: other workloads need no query and get no
// new field.
func TestConversion_SkippedWithoutTargets(t *testing.T) {
	for name, change := range map[string]func(*Input){
		"no autoscaler": func(in *Input) { in.View.Autoscalers = nil },
		"only a queue":  func(in *Input) { in.View.Autoscalers[0].UtilizationTargets = nil; setDetails(in, scaling.Details{}) },
		"not asked for": func(in *Input) { in.Conversion = nil },
	} {
		t.Run(name, func(t *testing.T) {
			src, in := scaledWorkload([]scaling.Metric{measured(percent("cpu", 70), "1")}, app())
			change(&in)
			res, err := Analyze(context.Background(), src, in)
			require.NoError(t, err)
			assert.Nil(t, res.Scaling.Conversion)
			for _, c := range src.Calls() {
				assert.NotEqual(t, "GetPodRequests", c.Method)
			}
		})
	}
}

// TestConversion_Properties checks random workloads: a conversion never moves the
// usage at which pods are added, always lowers the requests, and leaves room
// between that usage and the limits.
func TestConversion_Properties(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	convertible := 0
	for i := 0; i < 2000; i++ {
		var containers []scaledContainer
		cpu, mem := int64(0), int64(0)
		for n := 0; n <= r.Intn(3); n++ {
			c, m := int64(10+r.Intn(4000)), int64(32+r.Intn(8000))
			cpu, mem = cpu+c, mem+m
			containers = append(containers, scaledContainer{
				name: fmt.Sprintf("c%d", n), injected: n > 0 && r.Intn(3) == 0,
				cpuRequest: fmt.Sprintf("%dm", c), memoryRequest: fmt.Sprintf("%dMi", m), memoryLimit: fmt.Sprintf("%dMi", m*int64(1+r.Intn(2))),
				cpuUsage: fmt.Sprintf("%dm", 1+r.Int63n(c)), memUsage: fmt.Sprintf("%dMi", 1+r.Int63n(m)),
			})
		}
		metrics := []scaling.Metric{
			measured(percent("cpu", int32(1+r.Intn(120))), fmt.Sprintf("%dm", cpu)),
			measured(percent("memory", int32(1+r.Intn(120))), fmt.Sprintf("%dMi", mem)),
		}
		src, in := scaledWorkload(metrics, containers...)
		conv, _ := convertedOf(t, src, in)
		assertAdopted(t, src, in, conv)
		for j, total := range []float64{float64(cpu) / 1000, float64(mem) * (1 << 20)} {
			target := conv.Targets[j]
			if target.State != autoscalingv1alpha1.TargetConvertible {
				continue
			}
			convertible++
			res, step := target.Resource, 0.001
			if res == "memory" {
				step = 1 << 20
			}
			point := target.After.AverageValue.AsApproximateFloat64()
			assert.InDelta(t, total*float64(metrics[j].Utilization)/100, point, max(step, 0), "%s of %+v", res, containers)

			before, after, limits, unlimited := 0.0, 0.0, 0.0, false
			for _, c := range conv.Containers {
				old := in.View.Current[c.Name]
				before += valueOf(old.Requests, res).AsApproximateFloat64()
				after += valueOf(c.Recommended.Requests, res).AsApproximateFloat64()
				if l := valueOf(c.Recommended.Limits, res); l != nil {
					limits += l.AsApproximateFloat64()
					unlimited = unlimited || l.Cmp(*valueOf(old.Limits, res)) == 0
				} else {
					unlimited = true
				}
			}
			assert.Less(t, after, before)
			injected := total - before
			assertNoLaterScaling(t, target, total, total-before+after)
			if !unlimited {
				assert.GreaterOrEqual(t, limits+step, 1.2*(point-injected), "%s of %+v: %v", res, containers, recommended(conv))
			}
			if res == "cpu" {
				assert.GreaterOrEqual(t, after+0.003, min(point-injected, before), "%+v: %v", containers, recommended(conv))
			}
		}
	}
	assert.Greater(t, convertible, 500, "the random workloads are useful")
}

// assertNoLaterScaling checks that pods aren't added at a higher usage than now
// when only the target or only the requests of a conversion are live. The
// requests of the pods go from old to new.
func assertNoLaterScaling(t *testing.T, target autoscalingv1alpha1.ConversionTarget, old, new float64) {
	t.Helper()
	share, fixed := float64(*target.Before.AverageUtilization)/100, target.After.AverageValue.AsApproximateFloat64()
	now, slack := share*old, 0.001
	if target.Resource == "memory" {
		slack = 1 << 20
	}
	assert.InDelta(t, now, fixed, slack, "with only the target, and with both")
	assert.LessOrEqual(t, share*new, now, "with only the requests")
}

// assertAdopted checks that turning the conversion on recommends what was shown
// before, and leaves the other resources alone.
func assertAdopted(t *testing.T, src metricsapi.Source, in Input, shown *autoscalingv1alpha1.TargetConversion) {
	t.Helper()
	_, before := convertedOf(t, src, in)
	turnedOn(&in)
	conv, res := convertedOf(t, src, in)
	for i, target := range shown.Targets {
		want, got := target.State, conv.Targets[i].State
		if want == autoscalingv1alpha1.TargetConvertible {
			want = autoscalingv1alpha1.TargetConverted
		}
		require.Equal(t, want, got)
		if want == autoscalingv1alpha1.TargetWaiting {
			continue
		}
		for j, rec := range res.Recommendations {
			old := &before.Recommendations[j]
			request, limit := requestOf(old.Requests, target.Resource), requestOf(old.Limits, target.Resource)
			for _, c := range shown.Containers {
				if want == autoscalingv1alpha1.TargetConverted && c.Name == rec.ContainerName {
					request, limit = valueOf(c.Recommended.Requests, target.Resource), valueOf(c.Recommended.Limits, target.Resource)
				}
			}
			require.Equal(t, request.String(), requestOf(rec.Requests, target.Resource).String())
			require.Equal(t, limit.String(), requestOf(rec.Limits, target.Resource).String())
		}
	}
}
