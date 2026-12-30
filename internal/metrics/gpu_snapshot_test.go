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

package metrics

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The clickhouse package tests the snapshots of whole clusters, with the queries
// of every source. The tests here are for what those clusters don't show.

var gpuTestNow = time.Unix(1_800_000_000, 0).UTC()

type gpuTestParts map[GPUPart][]GPUSample

func gpuSampleOf(v float64, labels ...string) GPUSample {
	s := GPUSample{Labels: map[string]string{}, Value: v}
	for i := 0; i < len(labels); i += 2 {
		s.Labels[labels[i]] = labels[i+1]
	}
	return s
}

// gpuParts is a pod with two GPUs on one node, measured all day.
func gpuParts() gpuTestParts {
	parts := gpuTestParts{
		GPUPartRequests: {gpuSampleOf(2, "namespace", "ml", "pod", "model-0", "container", "app", "resource", "nvidia_com_gpu", "node", "node-1")},
		GPUPartNodes: {
			gpuSampleOf(2, GPULabelMetric, metricNodeCapacity, "node", "node-1", "resource", "nvidia_com_gpu"),
			gpuSampleOf(1, GPULabelMetric, metricNodeLabels, "node", "node-1", labelInstanceType, "g5.12xlarge"),
		},
		GPUPartNodePods: {gpuSampleOf(1, GPULabelMetric, metricPodInfo, "namespace", "ml", "pod", "model-0", "node", "node-1")},
		GPUPartOwners:   {gpuSampleOf(1, GPULabelMetric, metricPodOwner, "namespace", "ml", "pod", "model-0", "owner_kind", "StatefulSet", "owner_name", "model")},
		GPUPartStates: {
			gpuSampleOf(1, GPULabelMetric, metricPodPhase, "namespace", "ml", "pod", "model-0", "phase", phaseRunning),
			gpuSampleOf(288, GPULabelStat, GPUStatSteps, "namespace", "ml", "pod", "model-0"),
			gpuSampleOf(float64(gpuTestNow.Unix()), GPULabelStat, GPUStatLast, "namespace", "ml", "pod", "model-0"),
		},
		GPUPartPods:   {gpuSampleOf(1, GPULabelStat, GPUStatUsed, GPULabelNamespace, "ml", GPULabelPod, "model-0")},
		GPUPartLonger: {},
	}
	for _, uuid := range []string{"GPU-0", "GPU-1"} {
		device := func(v float64, more ...string) GPUSample {
			return gpuSampleOf(v, append(more, GPULabelNamespace, "ml", GPULabelPod, "model-0", GPULabelContainer, "app", GPULabelUUID, uuid)...)
		}
		for _, metric := range []string{"DCGM_FI_PROF_GR_ENGINE_ACTIVE", "DCGM_FI_DEV_FB_USED"} {
			parts[GPUPartDevices] = append(parts[GPUPartDevices],
				device(float64(gpuTestNow.Add(-23*time.Hour).Unix()), GPULabelMetric, metric, GPULabelStat, GPUStatFirst),
				device(float64(gpuTestNow.Unix()), GPULabelMetric, metric, GPULabelStat, GPUStatLast))
		}
		parts[GPUPartUsage] = append(parts[GPUPartUsage],
			device(288, GPULabelStat, GPUStatSteps), device(72, GPULabelStat, GPUStatBusy), device(0.5, GPULabelStat, GPUStatP99),
			device(1e9, GPULabelStat, GPUStatMemory), device(24e9, GPULabelStat, GPUStatMemoryTotal))
		parts[GPUPartLonger] = append(parts[GPUPartLonger], device(700, GPULabelStat, GPUStatSteps), device(350, GPULabelStat, GPUStatBusy))
	}
	return parts
}

func gpuSnapshot(t *testing.T, parts gpuTestParts, failing ...GPUPart) (*GPUSnapshot, []GPUPart, error) {
	t.Helper()
	var asked []GPUPart
	s, err := ReadGPUSnapshot(t.Context(), GPUQuery{Now: gpuTestNow, Window: 24 * time.Hour, Longer: 30 * 24 * time.Hour},
		func(_ context.Context, part GPUPart, _ GPUScope) ([]GPUSample, error) {
			asked = append(asked, part)
			if slices.Contains(failing, part) {
				return nil, fmt.Errorf("%s timed out", part)
			}
			return parts[part], nil
		})
	return s, asked, err
}

func TestReadGPUSnapshot(t *testing.T) {
	s, asked, err := gpuSnapshot(t, gpuParts())
	require.NoError(t, err)
	assert.Empty(t, s.Problems)
	assert.ElementsMatch(t, slices.Collect(maps.Keys(gpuParts())), slices.DeleteFunc(asked, func(p GPUPart) bool { return p == GPUPartRoom }))
	require.Len(t, s.Workloads, 1)
	u := s.Workloads[0].Usage
	require.NotNil(t, u)
	assert.Equal(t, int32(1), u.UsedPerPod)
	assert.InDelta(t, 0.25, u.BusyShare, 1e-9)
	assert.InDelta(t, 0.5, *u.LongerBusyShare, 1e-9)
	assert.InDelta(t, 48, u.GPUHours, 1e-9)

	t.Run("no GPUs", func(t *testing.T) {
		s, asked, err := gpuSnapshot(t, nil)
		require.NoError(t, err)
		assert.Equal(t, []GPUPart{GPUPartRequests, GPUPartDevices, GPUPartNodes}, asked)
		assert.Empty(t, s.Problems)
		assert.NotNil(t, s.Nodes)
		assert.NotNil(t, s.Room)
		assert.NotNil(t, s.Workloads)
	})
}

// A query that fails is never taken for metrics that are missing or zero.
func TestReadGPUSnapshotFailures(t *testing.T) {
	for part, code := range map[GPUPart]GPUProblemCode{
		GPUPartRequests: GPUProblemNoRequests,
		GPUPartDevices:  GPUProblemNoUsage,
		GPUPartUsage:    GPUProblemNoUsage,
		GPUPartPods:     GPUProblemNoUsage,
		GPUPartNodes:    GPUProblemNoNodes,
		GPUPartNodePods: GPUProblemNoNodes,
		GPUPartRoom:     GPUProblemNoNodes,
		GPUPartStates:   GPUProblemNoNodes,
		GPUPartOwners:   GPUProblemNoOwners,
	} {
		s, _, err := gpuSnapshot(t, gpuParts(), part)
		require.NoError(t, err, part)
		assert.Contains(t, s.Problems, GPUProblem{Code: code, Detail: GPUReadFailed + string(part) + " timed out"}, part)
		require.Len(t, s.Workloads, 1, part)
		switch part {
		case GPUPartDevices, GPUPartUsage:
			assert.Nil(t, s.Workloads[0].Usage, part)
		case GPUPartPods:
			assert.Equal(t, int32(2), s.Workloads[0].Usage.UsedPerPod, "every GPU may be in use")
		}
	}

	s, _, err := gpuSnapshot(t, gpuParts(), GPUPartLonger)
	require.NoError(t, err)
	assert.Empty(t, s.Problems)
	assert.Nil(t, s.Workloads[0].Usage.LongerBusyShare)

	_, _, err = gpuSnapshot(t, nil, GPUPartRequests)
	assert.EqualError(t, err, "failed to read the GPUs: requests timed out")

	ctx, cancel := context.WithCancel(t.Context())
	_, err = ReadGPUSnapshot(ctx, GPUQuery{Now: gpuTestNow, Window: time.Hour}, func(context.Context, GPUPart, GPUScope) ([]GPUSample, error) {
		cancel()
		return nil, errors.New("interrupted")
	})
	assert.ErrorIs(t, err, context.Canceled)
}

func TestGPUQueryValidate(t *testing.T) {
	valid := GPUQuery{Now: gpuTestNow, Window: time.Hour}
	require.NoError(t, valid.Validate())
	for want, change := range map[string]func(*GPUQuery){
		"the end of the period is required":                              func(q *GPUQuery) { q.Now = time.Time{} },
		"window 1m0s must be at least 5m0s":                              func(q *GPUQuery) { q.Window = time.Minute },
		"the longer period 1h0m0s must be longer than the window 1h0m0s": func(q *GPUQuery) { q.Longer = time.Hour },
	} {
		q := valid
		change(&q)
		assert.EqualError(t, q.Validate(), want)
	}
}

func TestGPUResourceName(t *testing.T) {
	for label, want := range map[string]string{
		"nvidia_com_gpu":                   "nvidia.com/gpu",
		"nvidia_com_gpu_shared":            "nvidia.com/gpu.shared",
		"nvidia_com_mig_1g_10gb":           "nvidia.com/mig-1g.10gb",
		"nvidia_com_mig_1g_10gb_me":        "nvidia.com/mig-1g.10gb.me",
		"nvidia_com_mig_3g_40gb_shared":    "nvidia.com/mig-3g.40gb.shared",
		"nvidia_com_gpu_count":             "",
		"nvidia_com_mig_":                  "",
		"amd_com_gpu":                      "",
		"example_com_nvidia_com_mig_1g_5g": "",
	} {
		assert.Equal(t, want, gpuResourceName(label), label)
	}
}

func TestProviderOf(t *testing.T) {
	for id, want := range map[string][2]string{
		"aws:///eu-west-1b/i-0abc":                             {"aws", "eu-west-1"},
		"aws:///us-west-2-lax-1a/i-0abc":                       {"aws", "us-west-2"},
		"aws:///us-gov-west-1a/i-0abc":                         {"aws", "us-gov-west-1"},
		"gce://example/us-central1-a/node-1":                   {"gcp", "us-central1"},
		"gce://example/northamerica-northeast2-b/node-1":       {"gcp", "northamerica-northeast2"},
		"azure:///subscriptions/x/resourceGroups/y/providers/": {"azure", ""},
		"kind://docker/kind/kind-control-plane":                {"", ""},
		"4c4c4544-0043-3510-8052-b4c04f4e4d32":                 {"", ""},
		"":                                                     {"", ""},
	} {
		provider, region := providerOf(id)
		assert.Equal(t, want, [2]string{provider, region}, id)
	}
}

func TestGPURoomIsBounded(t *testing.T) {
	parts := gpuParts()
	for i := range MaxNodeRoom + 50 {
		node := fmt.Sprintf("cpu-%03d", i)
		parts[GPUPartRoom] = append(parts[GPUPartRoom],
			gpuSampleOf(float64(i)*1e9, "node", node, "resource", "memory"), gpuSampleOf(-1, "node", node, "resource", "cpu"))
	}
	s, _, err := gpuSnapshot(t, parts)
	require.NoError(t, err)
	require.Len(t, s.Room, MaxNodeRoom)
	assert.Equal(t, NodeRoom{Node: "cpu-249", Free: CPUMemory{MemoryBytes: 249e9}}, s.Room[0])
	assert.Equal(t, "cpu-050", s.Room[MaxNodeRoom-1].Node)
}

// A pod that moved between nodes under one name had one GPU at a time.
func TestGPUPodsOfOneName(t *testing.T) {
	parts := gpuParts()
	parts[GPUPartRequests] = []GPUSample{
		gpuSampleOf(1, "namespace", "ml", "pod", "model-0", "container", "app", "resource", "nvidia_com_gpu", "node", "node-0"),
		gpuSampleOf(1, "namespace", "ml", "pod", "model-0", "container", "app", "resource", "nvidia_com_gpu", "node", "node-1"),
	}
	for i := range parts[GPUPartUsage] {
		if parts[GPUPartUsage][i].Labels[GPULabelStat] == GPUStatSteps {
			parts[GPUPartUsage][i].Value = 144
		}
	}
	s, _, err := gpuSnapshot(t, parts)
	require.NoError(t, err)
	w := s.Workloads[0]
	assert.Equal(t, int32(1), w.PerPod)
	assert.InDelta(t, 1, w.Usage.Coverage, 1e-9)
	assert.InDelta(t, 24, w.Usage.GPUHours, 1e-9)
	assert.Equal(t, int32(1), w.Usage.UsedPerPod)
}
