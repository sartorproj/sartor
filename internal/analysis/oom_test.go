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

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

func TestApplyOOMFloor(t *testing.T) {
	recs := []strategy.Recommendation{
		{ContainerName: "app", Requests: strategy.ResourceValues{Memory: q("100Mi")}, Limits: strategy.ResourceValues{Memory: q("2Gi")}},
		{ContainerName: "sidecar", Requests: strategy.ResourceValues{Memory: q("10Mi")}},
	}
	current := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app":     {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("512Mi")}, Limits: &autoscalingv1alpha1.ResourceValues{Memory: q("1Gi")}},
		"sidecar": {Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("64Mi")}},
	}
	applyOOMFloor(recs, current, []string{"app"})
	assert.Equal(t, "512Mi", recs[0].Requests.Memory.String(), "raised to the current request")
	assert.Equal(t, "2Gi", recs[0].Limits.Memory.String(), "a higher recommendation is kept")
	assert.Equal(t, "10Mi", recs[1].Requests.Memory.String(), "containers without OOM kills are unaffected")
	assert.Equal(t, "512Mi", current["app"].Requests.Memory.String(), "current values are not aliased")
}

func TestApplyOOMFloor_LimitsCoverRequests(t *testing.T) {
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
	applyOOMFloor(recs, current, []string{"app", "no-limit", "kept"})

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

func TestApplyOOMFloor_RecordsSteps(t *testing.T) {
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
	applyOOMFloor(recs, current, []string{"app", "unmeasured", "kept"})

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
