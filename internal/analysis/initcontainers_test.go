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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
)

// initInput is testInput with a native sidecar, which has usage, and an init
// container without.
func initInput() Input {
	in := testInput()
	in.View.InitContainers = []corev1.Container{
		{Name: "migrate", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: *q("50m")}}},
		{Name: "sidecar", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: *q("1Gi")}}},
	}
	return in
}

func TestAnalyze_InitContainers(t *testing.T) {
	plain, err := Analyze(context.Background(), testSource(), testInput())
	require.NoError(t, err)
	res, err := Analyze(context.Background(), testSource(), initInput())
	require.NoError(t, err)

	require.Len(t, res.Analysis.Containers, 2)
	app, sidecar := res.Analysis.Containers[0], res.Analysis.Containers[1]
	assert.Empty(t, app.Role)
	assert.Equal(t, autoscalingv1alpha1.ContainerRoleSidecar, sidecar.Role)
	assert.Equal(t, "1Gi", sidecar.Current.Limits.Memory.String(), "reported, although it is not sized")
	assert.Equal(t, plain.Recommendations, res.Recommendations, "reporting them changes no recommendation")
	assert.Equal(t, plain.Provisioning, res.Provisioning)

	require.Len(t, res.Analysis.Explanation.Containers, 3)
	migrate := res.Analysis.Explanation.Containers[1]
	assert.Equal(t, "migrate", migrate.Name)
	assert.Equal(t, autoscalingv1alpha1.ContainerRoleInit, migrate.Role)
	assert.Contains(t, migrate.CPU.Request.Reason, "No usage samples were found")
	assert.Equal(t, autoscalingv1alpha1.ContainerRoleSidecar, res.Analysis.Explanation.Containers[2].Role)
}

func TestAnalyze_ExcludedInitContainer(t *testing.T) {
	in := initInput()
	in.ExcludeContainers = []string{"sidecar"}
	res, err := Analyze(context.Background(), testSource(), in)
	require.NoError(t, err)
	assert.Len(t, res.Analysis.Containers, 1)
	assert.Contains(t, res.Analysis.Explanation.Containers[2].CPU.Request.Reason, "excluded by spec.excludeContainers")
}

func TestIncludeSidecars(t *testing.T) {
	in := initInput()
	in.View.Containers = []corev1.Container{{Name: "app"}}
	in.View.IncludeSidecars()
	assert.Contains(t, in.View.Current, "sidecar")
	assert.NotContains(t, in.View.Current, "migrate", "its usage isn't measured per run")
	assert.Len(t, in.View.Containers, 2)

	// Included, it is protected like any other container.
	src := testSource()
	src.GetSafetySignalsFunc = func(context.Context, string, metricsapi.Workload, time.Duration) (map[string]metricsapi.SafetySignals, error) {
		return map[string]metricsapi.SafetySignals{"sidecar": {OOMKills: ptr.To(int32(1)), OOMKillMemory: ptr.To(float64(1 << 30))}}, nil
	}
	res, err := Analyze(context.Background(), src, in)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, res.Analysis.Containers[1].Recommended.Limits.Memory.Cmp(*q("1Gi")), 0, "not lowered after an OOM kill")

	for name, want := range map[string]bool{"app": true, "sidecar": true, "migrate": true, "other": false} {
		_, ok := in.View.Resources(name)
		assert.Equal(t, want, ok, name)
	}
}
