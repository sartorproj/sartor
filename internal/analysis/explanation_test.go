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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

func q(s string) *resource.Quantity {
	v := resource.MustParse(s)
	return &v
}

func sourceStep(v strategy.Value, val string) autoscalingv1alpha1.CalculationStep {
	return strategy.NewStep("p95", "P95", autoscalingv1alpha1.StepBasisBusiestPod, strategy.QuantityValue("", v.Resource(), q(val)))
}

func TestBuildExplanation(t *testing.T) {
	app := strategy.Recommendation{ContainerName: "app", Requests: strategy.ResourceValues{CPU: q("120m")}}
	app.Explanation.Add(strategy.CPURequest, sourceStep(strategy.CPURequest, "120m"))
	recs := []strategy.Recommendation{app}
	current := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app": {}, "sidecar": {}, "debug": {},
	}
	summary := &autoscalingv1alpha1.ScalingSummary{Containers: []autoscalingv1alpha1.ContainerScaling{{
		Name: "app", CPU: &autoscalingv1alpha1.ResourceScaling{Reason: "sized per pod"},
	}}}
	fit := &autoscalingv1alpha1.AutoscalingFit{Rule: "noChange"}

	ex := buildExplanation("percentile", recs, current, []string{"debug"}, summary, fit)
	assert.Equal(t, "percentile", ex.Strategy)
	assert.Same(t, fit, ex.AutoscalingFit)
	require.Len(t, ex.Containers, 3)
	assert.Equal(t, []string{"app", "debug", "sidecar"}, []string{ex.Containers[0].Name, ex.Containers[1].Name, ex.Containers[2].Name}, "sorted")

	a := ex.Containers[0]
	assert.Equal(t, "120m", a.CPU.Request.Value.String())
	require.Len(t, a.CPU.Request.Steps, 1)
	assert.Empty(t, a.CPU.Request.Reason)
	assert.Equal(t, "sized per pod", a.CPU.Reason)
	assert.Nil(t, a.CPU.Limit.Value)
	assert.Equal(t, "No cpu usage was measured for this container in the analysis window, so no cpu limit is recommended.", a.CPU.Limit.Reason)
	assert.Nil(t, a.Memory.Request.Value)
	assert.Contains(t, a.Memory.Request.Reason, "No memory usage")
	assert.Empty(t, a.Memory.Reason)

	assert.Contains(t, ex.Containers[1].CPU.Request.Reason, "excluded by spec.excludeContainers")
	assert.Contains(t, ex.Containers[2].Memory.Limit.Reason, "No usage samples were found for this container")
	assert.Nil(t, ex.Containers[2].Memory.Limit.Value)

	recs[0].Requests.CPU.Set(1)
	assert.Equal(t, "120m", a.CPU.Request.Value.String(), "the status does not alias the recommendation")
}
