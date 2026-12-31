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

package policy

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// perPod returns what the percentile strategy recommends for container app:
// requests 300m/400Mi, limits 600m/800Mi (the P99 plus the limits buffer).
func perPod() []strategy.Recommendation {
	recs := []strategy.Recommendation{{
		ContainerName: "app",
		Requests:      strategy.ResourceValues{CPU: q("300m"), Memory: q("400Mi")},
		Limits:        strategy.ResourceValues{CPU: q("600m"), Memory: q("800Mi")},
	}}
	for _, v := range strategy.Values {
		recs[0].Explanation.Add(v, strategy.NewStep("p95", "source", autoscalingv1alpha1.StepBasisBusiestPod,
			strategy.QuantityValue("", v.Resource(), v.Get(&recs[0]))))
	}
	return recs
}

func values(r strategy.Recommendation) [4]string {
	return [4]string{quantityText(r.Requests.CPU), quantityText(r.Limits.CPU), quantityText(r.Requests.Memory), quantityText(r.Limits.Memory)}
}

func guardOf(t *testing.T, r *Result, g autoscalingv1alpha1.GuardKind, res string) autoscalingv1alpha1.AppliedGuard {
	t.Helper()
	for _, x := range r.Guards {
		if x.Guard == g && x.Resource == res {
			return x
		}
	}
	t.Fatalf("no %s guard on %s in %+v", g, res, r.Guards)
	return autoscalingv1alpha1.AppliedGuard{}
}

func hasGuard(r *Result, g autoscalingv1alpha1.GuardKind) bool {
	for _, x := range r.Guards {
		if x.Guard == g {
			return true
		}
	}
	return false
}

// lastStep returns the key and output of the last step of v; the output of
// the last step must be the recommended value.
func lastStep(t *testing.T, rec strategy.Recommendation, v strategy.Value) string {
	t.Helper()
	steps := rec.Explanation.Steps(v)
	require.NotEmpty(t, steps, v.String())
	last := steps[len(steps)-1]
	assert.Equal(t, strategy.QuantityValue("", v.Resource(), v.Get(&rec)).Value, last.Output.Value, "%s: the last step is the value", v.String())
	return last.Key
}

func nodeCap(mib int64) []runtimecap.Cap {
	return []runtimecap.Cap{{Runtime: runtimecap.NodeJS, Setting: "--max-old-space-size=" + itoa(mib), Source: "args", Bytes: mib << 20}}
}

func itoa(v int64) string { return resource.NewQuantity(v, resource.DecimalSI).String() }

func TestApply_DefaultPolicy(t *testing.T) {
	recs := perPod()
	res := Apply(recs, Input{Config: Default(), Containers: map[string]ContainerInput{"app": {PeakPodMemory: q("350Mi")}}})
	assert.Equal(t, [4]string{"300m", "none", "800Mi", "800Mi"}, values(recs[0]),
		"memory limit = request, covering the busiest pod's P99 plus buffer; no cpu limit")
	assert.Contains(t, recs[0].Explanation.Omitted(strategy.CPULimit), "cpu limit policy no-limit")
	assert.Empty(t, recs[0].Explanation.Steps(strategy.CPULimit))
	assert.Equal(t, "limitEqualsRequest", lastStep(t, recs[0], strategy.MemoryRequest))
	assert.Equal(t, "observedPeakFloor", lastStep(t, recs[0], strategy.MemoryLimit))

	r := res["app"]
	assert.False(t, guardOf(t, r, autoscalingv1alpha1.GuardPeakPodMemory, "memory").Clamped)
	og := guardOf(t, r, autoscalingv1alpha1.GuardObservedPeak, "memory")
	assert.True(t, og.Clamped)
	assert.Contains(t, og.Message, "under limit-equals-request the request follows")
	assert.False(t, hasGuard(r, autoscalingv1alpha1.GuardRuntimeMemoryCap))
	assert.False(t, hasGuard(r, autoscalingv1alpha1.GuardLimitRange))
	assert.Empty(t, r.Warnings)
}

func TestApply_MemoryRequestPlusHeadroom(t *testing.T) {
	cfg := Default()
	cfg.MemoryLimit, cfg.MemoryHeadroomPercent = autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom, 25
	recs := perPod()
	Apply(recs, Input{Config: cfg})
	assert.Equal(t, [4]string{"300m", "none", "400Mi", "800Mi"}, values(recs[0]), "400Mi+25% = 500Mi is below the observed peak")

	cfg.MemoryHeadroomPercent = 150
	recs = perPod()
	res := Apply(recs, Input{Config: cfg})
	assert.Equal(t, "1000Mi", recs[0].Limits.Memory.String())
	assert.Equal(t, "requestPlusHeadroom", lastStep(t, recs[0], strategy.MemoryLimit))
	assert.False(t, guardOf(t, res["app"], autoscalingv1alpha1.GuardObservedPeak, "memory").Clamped)

	cfg.MemoryHeadroomPercent = 0
	recs = perPod()
	recs[0].Limits.Memory = nil
	Apply(recs, Input{Config: cfg})
	assert.Equal(t, "400Mi", recs[0].Limits.Memory.String(), "without a P99 there is no observed-peak floor")
}

func TestApply_CPULimitRatio(t *testing.T) {
	cfg := Default()
	cfg.CPULimit, cfg.CPULimitRatio = autoscalingv1alpha1.CPULimitRatio, resource.MustParse("1.5")
	recs := perPod()
	Apply(recs, Input{Config: cfg})
	assert.Equal(t, "450m", recs[0].Limits.CPU.String())
	assert.Equal(t, "cpuLimitRatio", lastStep(t, recs[0], strategy.CPULimit))

	recs = perPod()
	Apply(recs, Input{Config: cfg, Rails: Rails{MaxCPU: q("400m")}})
	assert.Equal(t, "400m", recs[0].Limits.CPU.String(), "the MaxCPU rail bounds the limit")
	assert.Equal(t, "maxCPU", lastStep(t, recs[0], strategy.CPULimit))

	recs = perPod()
	Apply(recs, Input{Config: cfg, Rails: Rails{MaxCPU: q("200m")}})
	assert.Equal(t, "300m", recs[0].Limits.CPU.String(), "but never below the request")

	recs = perPod()
	recs[0].Requests.CPU = nil
	Apply(recs, Input{Config: cfg})
	assert.Equal(t, "600m", recs[0].Limits.CPU.String(), "no cpu request: the cpu values are left alone")
}

func TestApply_PeakPodFloor(t *testing.T) {
	cfg := Default()
	cfg.MemoryLimit, cfg.MemoryHeadroomPercent, cfg.MemoryRequestPercentile = autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom, 100, 99
	recs := perPod()
	recs[0].Requests.Memory = q("200Mi") // e.g. sized for an HPA memory target from the average pod
	res := Apply(recs, Input{Config: cfg, Containers: map[string]ContainerInput{"app": {PeakPodMemory: q("350Mi")}}})
	assert.Equal(t, "350Mi", recs[0].Requests.Memory.String())
	assert.Equal(t, "peakPodFloor", lastStep(t, recs[0], strategy.MemoryRequest))
	g := guardOf(t, res["app"], autoscalingv1alpha1.GuardPeakPodMemory, "memory")
	assert.True(t, g.Clamped)
	assert.Contains(t, g.Message, "P99 working set of the busiest pod")

	recs = perPod()
	recs[0].Requests.Memory = q("200Mi")
	Apply(recs, Input{Config: cfg, Rails: Rails{MaxMemory: q("300Mi")}, Containers: map[string]ContainerInput{"app": {PeakPodMemory: q("350Mi")}}})
	assert.Equal(t, "300Mi", recs[0].Requests.Memory.String(), "the MaxMemory rail bounds the floor")

	recs = perPod()
	recs[0].Requests.Memory = q("100Mi")
	res = Apply(recs, Input{Config: Default(), Containers: map[string]ContainerInput{"app": {PeakPodMemory: q("350Mi"), VPABaseline: true}}})
	assert.Equal(t, [4]string{"300m", "none", "100Mi", "800Mi"}, values(recs[0]),
		"a VPA baseline keeps its request, and the limit covers the peaks even under limit-equals-request")
	assert.False(t, guardOf(t, res["app"], autoscalingv1alpha1.GuardPeakPodMemory, "memory").Clamped)
	assert.Contains(t, guardOf(t, res["app"], autoscalingv1alpha1.GuardObservedPeak, "memory").Message, "VPA baseline")
}

func TestApply_RuntimeMemoryCap(t *testing.T) {
	t.Run("raises limit and request", func(t *testing.T) {
		recs := perPod()
		res := Apply(recs, Input{Config: Default(), Containers: map[string]ContainerInput{"app": {Caps: nodeCap(4096)}}})
		assert.Equal(t, [4]string{"300m", "none", "5Gi", "5Gi"}, values(recs[0]), "4Gi heap + 25% overhead")
		assert.Equal(t, "runtimeMemoryCap", lastStep(t, recs[0], strategy.MemoryLimit))
		assert.Equal(t, "limitEqualsRequest", lastStep(t, recs[0], strategy.MemoryRequest))
		r := res["app"]
		require.Len(t, r.Caps, 1)
		assert.Equal(t, "4Gi", r.Caps[0].Cap.String())
		assert.Equal(t, "5Gi", r.Caps[0].MinimumLimit.String())
		require.NotNil(t, r.MinimumMemoryLimit)
		assert.Equal(t, "5Gi", r.MinimumMemoryLimit.String())
		assert.True(t, guardOf(t, r, autoscalingv1alpha1.GuardRuntimeMemoryCap, "memory").Clamped)
		require.Len(t, r.Warnings, 1)
		assert.Contains(t, r.Warnings[0], "the limit was raised from 800Mi to 5Gi")
		assert.Contains(t, r.Warnings[0], "To lower the memory limit, lower --max-old-space-size=4096 together with it.")
	})
	t.Run("request-plus-headroom keeps the request", func(t *testing.T) {
		cfg := Default()
		cfg.MemoryLimit = autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom
		recs := perPod()
		Apply(recs, Input{Config: cfg, Containers: map[string]ContainerInput{"app": {Caps: nodeCap(4096)}}})
		assert.Equal(t, [4]string{"300m", "none", "400Mi", "5Gi"}, values(recs[0]))
	})
	t.Run("a limit that fits", func(t *testing.T) {
		recs := perPod()
		res := Apply(recs, Input{Config: Default(), Containers: map[string]ContainerInput{"app": {Caps: nodeCap(256)}}})
		assert.Equal(t, "800Mi", recs[0].Limits.Memory.String(), "256Mi + 64Mi minimum overhead fits")
		g := guardOf(t, res["app"], autoscalingv1alpha1.GuardRuntimeMemoryCap, "memory")
		assert.False(t, g.Clamped)
		assert.Contains(t, g.Message, "needs at least 320Mi")
		assert.Empty(t, res["app"].Warnings)
	})
	t.Run("the largest of several caps", func(t *testing.T) {
		recs := perPod()
		caps := append(nodeCap(512), runtimecap.Cap{Runtime: runtimecap.Go, Setting: "GOMEMLIMIT=2GiB", Source: "env GOMEMLIMIT", Bytes: 2 << 30})
		res := Apply(recs, Input{Config: Default(), Containers: map[string]ContainerInput{"app": {Caps: caps}}})
		assert.Equal(t, "2253Mi", recs[0].Limits.Memory.String(), "2GiB + 10% (rounded up to a MiB) beats 512Mi + 128Mi")
		assert.Len(t, res["app"].Caps, 2)
	})
	t.Run("custom overhead", func(t *testing.T) {
		cfg := Default()
		cfg.OverheadPercent, cfg.MinOverhead = i32(0), q("0")
		recs := perPod()
		Apply(recs, Input{Config: cfg, Containers: map[string]ContainerInput{"app": {Caps: nodeCap(1024)}}})
		assert.Equal(t, "1Gi", recs[0].Limits.Memory.String())
	})
	t.Run("disabled", func(t *testing.T) {
		cfg := Default()
		cfg.RuntimeCap = false
		recs := perPod()
		res := Apply(recs, Input{Config: cfg, Containers: map[string]ContainerInput{"app": {Caps: nodeCap(4096)}}})
		assert.Equal(t, "800Mi", recs[0].Limits.Memory.String())
		assert.Empty(t, res["app"].Caps)
	})
	t.Run("only the targeted container's caps count", func(t *testing.T) {
		recs := append(perPod(), strategy.Recommendation{ContainerName: "sidecar",
			Requests: strategy.ResourceValues{Memory: q("64Mi")}, Limits: strategy.ResourceValues{Memory: q("64Mi")}})
		res := Apply(recs, Input{Config: Default(), Containers: map[string]ContainerInput{"sidecar": {Caps: nodeCap(4096)}}})
		assert.Equal(t, "800Mi", recs[0].Limits.Memory.String())
		assert.Equal(t, "5Gi", recs[1].Limits.Memory.String())
		assert.Empty(t, res["app"].Caps)
	})
	t.Run("detection warnings pass through", func(t *testing.T) {
		recs := perPod()
		res := Apply(recs, Input{Config: Default(), Containers: map[string]ContainerInput{"app": {Warnings: []string{"NODE_OPTIONS is set from a reference"}}}})
		assert.Equal(t, []string{"NODE_OPTIONS is set from a reference"}, res["app"].Warnings)
	})
}

func TestApply_RuntimeCapAboveMaxMemoryRail(t *testing.T) {
	recs := perPod()
	res := Apply(recs, Input{Config: Default(), Rails: Rails{MaxMemory: q("2Gi")}, Containers: map[string]ContainerInput{"app": {Caps: nodeCap(4096)}}})
	assert.Equal(t, [4]string{"300m", "none", "2Gi", "5Gi"}, values(recs[0]), "the cap wins for the limit, the rail for the request")
	assert.Equal(t, "limitEqualsRequest", lastStep(t, recs[0], strategy.MemoryRequest), "follows the limit up to the rail")
	require.Len(t, res["app"].Warnings, 2)
	assert.Contains(t, res["app"].Warnings[1], "exceeds the MaxMemory safety rail 2Gi")
}

func TestApply_RuntimeCapLargerThanNode(t *testing.T) {
	recs := perPod()
	res := Apply(recs, Input{Config: Default(), NodeMemory: q("16Gi"), Containers: map[string]ContainerInput{"app": {Caps: nodeCap(32768)}}})
	assert.Equal(t, [4]string{"300m", "none", "16Gi", "40Gi"}, values(recs[0]))
	assert.Equal(t, "nodeAllocatable", lastStep(t, recs[0], strategy.MemoryRequest))
	r := res["app"]
	assert.True(t, guardOf(t, r, autoscalingv1alpha1.GuardNodeAllocatable, "memory").Clamped)
	joined := strings.Join(r.Warnings, "\n")
	assert.Contains(t, joined, "more than the largest node's allocatable memory 16Gi")
	assert.Contains(t, joined, "lower --max-old-space-size=32768 below 16Gi")
	assert.Contains(t, joined, "does not fit on any node")

	recs = perPod()
	res = Apply(recs, Input{Config: Default(), NodeMemory: q("15873732Ki")})
	assert.False(t, guardOf(t, res["app"], autoscalingv1alpha1.GuardNodeAllocatable, "memory").Clamped)

	recs = perPod()
	recs[0].Requests.Memory = q("20Gi")
	Apply(recs, Input{Config: Default(), NodeMemory: q("15873732Ki")})
	assert.Equal(t, "15501Mi", recs[0].Requests.Memory.String(), "rounded down to a MiB")
}

func TestApply_LimitRange(t *testing.T) {
	lr := func(items ...LimitRangeItem) *autoscalingv1alpha1.LimitRangeConstraints {
		c, _ := Combine(items)
		return c
	}
	t.Run("requires a cpu limit under no-limit", func(t *testing.T) {
		recs := perPod()
		res := Apply(recs, Input{Config: Default(), LimitRange: lr(LimitRangeItem{Name: "example-limits",
			MaxLimitRequestRatio: autoscalingv1alpha1.ResourceValues{CPU: q("4")}})})
		assert.Equal(t, "1200m", recs[0].Limits.CPU.String())
		assert.Equal(t, "limitRangeRequiresLimit", lastStep(t, recs[0], strategy.CPULimit))
		g := guardOf(t, res["app"], autoscalingv1alpha1.GuardLimitRange, "cpu")
		assert.True(t, g.Clamped)
		assert.Contains(t, g.Message, "example-limits")
		assert.Contains(t, strings.Join(res["app"].Warnings, " "), "regardless of the limit policy")
	})
	t.Run("a valid default limit needs nothing", func(t *testing.T) {
		recs := perPod()
		res := Apply(recs, Input{Config: Default(), LimitRange: lr(LimitRangeItem{Name: "example-limits",
			Default: autoscalingv1alpha1.ResourceValues{CPU: q("1")}})})
		assert.Nil(t, recs[0].Limits.CPU)
		assert.False(t, guardOf(t, res["app"], autoscalingv1alpha1.GuardLimitRange, "cpu").Clamped)
	})
	t.Run("ratio contradicts request-plus-headroom", func(t *testing.T) {
		cfg := Default()
		cfg.MemoryLimit, cfg.MemoryHeadroomPercent = autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom, 200
		recs := perPod()
		recs[0].Limits.Memory = q("500Mi")
		Apply(recs, Input{Config: cfg, LimitRange: lr(LimitRangeItem{Name: "example-limits",
			MaxLimitRequestRatio: autoscalingv1alpha1.ResourceValues{Memory: q("1500m")}})})
		assert.Equal(t, "400Mi", recs[0].Requests.Memory.String())
		assert.Equal(t, "600Mi", recs[0].Limits.Memory.String(), "1200Mi lowered to 1.5x the request")
	})
	t.Run("ratio with a runtime cap raises the request instead", func(t *testing.T) {
		cfg := Default()
		cfg.MemoryLimit = autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom
		recs := perPod()
		res := Apply(recs, Input{Config: cfg, Containers: map[string]ContainerInput{"app": {Caps: nodeCap(4096)}},
			LimitRange: lr(LimitRangeItem{Name: "example-limits", MaxLimitRequestRatio: autoscalingv1alpha1.ResourceValues{Memory: q("2")}})})
		assert.Equal(t, [4]string{"300m", "none", "2560Mi", "5Gi"}, values(recs[0]))
		assert.Equal(t, "limitRangeRatio", lastStep(t, recs[0], strategy.MemoryRequest))
		assert.True(t, guardOf(t, res["app"], autoscalingv1alpha1.GuardLimitRange, "memory").Clamped)
	})
	t.Run("maximum below the runtime cap", func(t *testing.T) {
		recs := perPod()
		res := Apply(recs, Input{Config: Default(), Containers: map[string]ContainerInput{"app": {Caps: nodeCap(4096)}},
			LimitRange: lr(LimitRangeItem{Name: "example-limits", Max: autoscalingv1alpha1.ResourceValues{Memory: q("4Gi")}})})
		assert.Equal(t, [4]string{"300m", "none", "4Gi", "4Gi"}, values(recs[0]), "nothing above the maximum is accepted")
		assert.Contains(t, strings.Join(res["app"].Warnings, " "), "The LimitRange maximum memory 4Gi")
	})
	t.Run("minimum above the policy", func(t *testing.T) {
		recs := perPod()
		Apply(recs, Input{Config: Default(), LimitRange: lr(LimitRangeItem{Name: "example-limits",
			Min: autoscalingv1alpha1.ResourceValues{CPU: q("500m"), Memory: q("1Gi")}})})
		assert.Equal(t, [4]string{"500m", "none", "1Gi", "1Gi"}, values(recs[0]))
	})
	t.Run("minimum above the largest node", func(t *testing.T) {
		recs := perPod()
		recs[0].Requests.Memory = q("64Gi")
		res := Apply(recs, Input{Config: Default(), NodeMemory: q("16Gi"), LimitRange: lr(LimitRangeItem{Name: "example-limits",
			Min: autoscalingv1alpha1.ResourceValues{Memory: q("32Gi")}})})
		assert.Equal(t, "64Gi", recs[0].Requests.Memory.String())
		assert.Contains(t, strings.Join(res["app"].Warnings, " "), "no pod of this workload can be scheduled")
	})
	t.Run("no memory measured", func(t *testing.T) {
		recs := perPod()
		recs[0].Requests.Memory, recs[0].Limits.Memory = nil, nil
		res := Apply(recs, Input{Config: Default(), NodeMemory: q("1Gi"), LimitRange: lr(LimitRangeItem{Name: "example-limits",
			Min: autoscalingv1alpha1.ResourceValues{Memory: q("1Gi")}})})
		assert.Nil(t, recs[0].Requests.Memory)
		assert.False(t, hasGuard(res["app"], autoscalingv1alpha1.GuardNodeAllocatable))
	})
}

// TestApply_Adversarial combines inputs that contradict each other; every
// case must keep a request at or below its limit, record its last step as
// the value, and never panic.
func TestApply_Adversarial(t *testing.T) {
	combine := func(items ...LimitRangeItem) *autoscalingv1alpha1.LimitRangeConstraints {
		c, _ := Combine(items)
		return c
	}
	consistent := func(t *testing.T, rec strategy.Recommendation) {
		t.Helper()
		for _, p := range [][2]*resource.Quantity{{rec.Requests.CPU, rec.Limits.CPU}, {rec.Requests.Memory, rec.Limits.Memory}} {
			if p[0] != nil && p[1] != nil {
				assert.LessOrEqual(t, p[0].Cmp(*p[1]), 0, "request %s above limit %s", p[0], p[1])
			}
		}
		for _, v := range strategy.Values {
			if v.Get(&rec) != nil {
				lastStep(t, rec, v)
			}
		}
	}

	t.Run("LimitRanges whose minimum is above their maximum, with a runtime cap", func(t *testing.T) {
		recs := perPod()
		res := Apply(recs, Input{Config: Default(), Containers: map[string]ContainerInput{"app": {Caps: nodeCap(2048)}},
			LimitRange: combine(
				LimitRangeItem{Name: "example-a", Min: autoscalingv1alpha1.ResourceValues{Memory: q("4Gi")}},
				LimitRangeItem{Name: "example-b", Max: autoscalingv1alpha1.ResourceValues{Memory: q("1Gi")}},
			)})
		consistent(t, recs[0])
		assert.Equal(t, "1Gi", recs[0].Limits.Memory.String(), "only the maximum is enforced")
		assert.Contains(t, strings.Join(res["app"].Warnings, " "), "can be OOM-killed")
	})
	t.Run("maxLimitRequestRatio below 1", func(t *testing.T) {
		recs := perPod()
		res := Apply(recs, Input{Config: Default(), LimitRange: combine(LimitRangeItem{Name: "example-limits",
			MaxLimitRequestRatio: autoscalingv1alpha1.ResourceValues{Memory: resource.NewMilliQuantity(500, resource.DecimalSI)}})})
		consistent(t, recs[0])
		assert.Equal(t, 0, recs[0].Limits.Memory.Cmp(*recs[0].Requests.Memory))
		assert.Contains(t, strings.Join(res["app"].Warnings, " "), "is below 1")
	})
	t.Run("MaxMemory rail below the busiest pod", func(t *testing.T) {
		recs := perPod()
		Apply(recs, Input{Config: Default(), Rails: Rails{MaxMemory: q("1Gi")},
			Containers: map[string]ContainerInput{"app": {PeakPodMemory: q("2Gi")}}})
		consistent(t, recs[0])
		assert.Equal(t, [4]string{"300m", "none", "1Gi", "1Gi"}, values(recs[0]))
	})
	t.Run("strategy limit above the MaxMemory rail", func(t *testing.T) {
		recs := perPod()
		recs[0].Limits.Memory = q("2Gi")
		Apply(recs, Input{Config: Default(), Rails: Rails{MaxMemory: q("1Gi")}})
		consistent(t, recs[0])
		assert.Equal(t, [4]string{"300m", "none", "1Gi", "1Gi"}, values(recs[0]), "the request follows the limit up to the rail")
	})
	t.Run("an enormous cap on a small node", func(t *testing.T) {
		recs := perPod()
		caps := []runtimecap.Cap{{Runtime: runtimecap.JVM, Setting: "-Xmx512t", Source: "args", Bytes: 512 << 40}}
		res := Apply(recs, Input{Config: Default(), NodeMemory: q("8Gi"), Containers: map[string]ContainerInput{"app": {Caps: caps}}})
		consistent(t, recs[0])
		assert.Equal(t, "8Gi", recs[0].Requests.Memory.String())
		assert.Equal(t, "640Ti", recs[0].Limits.Memory.String())
		assert.Contains(t, strings.Join(res["app"].Warnings, " "), "largest node")
	})
	t.Run("cpu limit-ratio above the LimitRange maximum", func(t *testing.T) {
		cfg := Default()
		cfg.CPULimit, cfg.CPULimitRatio = autoscalingv1alpha1.CPULimitRatio, resource.MustParse("10")
		recs := perPod()
		Apply(recs, Input{Config: cfg, LimitRange: combine(LimitRangeItem{Name: "example-limits",
			Max: autoscalingv1alpha1.ResourceValues{CPU: q("1")}})})
		consistent(t, recs[0])
		assert.Equal(t, "1", recs[0].Limits.CPU.String())
	})
	t.Run("no cpu measured while the LimitRange requires a cpu limit", func(t *testing.T) {
		recs := perPod()
		recs[0].Requests.CPU, recs[0].Limits.CPU = nil, nil
		Apply(recs, Input{Config: Default(), LimitRange: combine(LimitRangeItem{Name: "example-limits",
			MaxLimitRequestRatio: autoscalingv1alpha1.ResourceValues{CPU: q("2")}})})
		consistent(t, recs[0])
		assert.Nil(t, recs[0].Requests.CPU)
		assert.Nil(t, recs[0].Limits.CPU)
	})
	t.Run("runtime caps of two runtimes", func(t *testing.T) {
		recs := perPod()
		caps := append(nodeCap(1024), runtimecap.Cap{Runtime: runtimecap.Go, Setting: "GOMEMLIMIT=3GiB", Source: "env GOMEMLIMIT", Bytes: 3 << 30})
		res := Apply(recs, Input{Config: Default(), Containers: map[string]ContainerInput{"app": {Caps: caps}}})
		consistent(t, recs[0])
		assert.Equal(t, "3380Mi", recs[0].Limits.Memory.String(), "the larger floor: 3GiB + 10%")
		assert.Equal(t, "3380Mi", res["app"].MinimumMemoryLimit.String())
	})
}

func TestApply_ScalingTarget(t *testing.T) {
	floors := map[string]LimitFloor{
		"cpu":    {Limit: *q("840m"), Target: *q("700m"), Autoscaler: "HorizontalPodAutoscaler web"},
		"memory": {Limit: *q("960Mi"), Target: *q("800Mi"), Autoscaler: "HorizontalPodAutoscaler web"},
	}
	in := Input{Config: Default(), Containers: map[string]ContainerInput{"app": {LimitFloors: floors}}}

	recs := perPod()
	res := Apply(recs, in)["app"]
	assert.Equal(t, [4]string{"300m", "none", "960Mi", "960Mi"}, values(recs[0]), "no cpu limit is added, and the memory request follows its limit")
	g := guardOf(t, res, autoscalingv1alpha1.GuardScalingTarget, "memory")
	assert.True(t, g.Clamped)
	assert.Contains(t, g.Message, "HorizontalPodAutoscaler web adds pods at 800Mi")
	assert.Equal(t, "scalingTargetFloor", lastStep(t, recs[0], strategy.MemoryLimit))

	in.Config.CPULimit, in.Config.CPULimitRatio = autoscalingv1alpha1.CPULimitRatio, resource.MustParse("2")
	recs = perPod()
	Apply(recs, in)
	assert.Equal(t, [4]string{"300m", "840m", "960Mi", "960Mi"}, values(recs[0]), "the cpu request stays")

	in.Config.CPULimitRatio = resource.MustParse("3")
	recs = perPod()
	res = Apply(recs, in)["app"]
	assert.Equal(t, "900m", recs[0].Limits.CPU.String())
	assert.False(t, guardOf(t, res, autoscalingv1alpha1.GuardScalingTarget, "cpu").Clamped)

	in.Rails.MaxMemory = q("850Mi")
	recs = perPod()
	Apply(recs, in)
	assert.Equal(t, "850Mi", recs[0].Limits.Memory.String(), "a safety rail wins")

	in.Rails.MaxMemory = nil
	in.LimitRange, _ = Combine([]LimitRangeItem{{Name: "example", Max: autoscalingv1alpha1.ResourceValues{CPU: q("500m"), Memory: q("820Mi")}}})
	recs = perPod()
	res = Apply(recs, in)["app"]
	assert.Equal(t, [4]string{"300m", "500m", "820Mi", "820Mi"}, values(recs[0]), "a LimitRange wins")
	assert.Contains(t, strings.Join(res.Warnings, " "), "throttled before its autoscaler adds pods")
	assert.Contains(t, strings.Join(res.Warnings, " "), "OOM-killed")
}
