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

package agentlink

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScalingInputs(t *testing.T) {
	const scaled = `{"spec": {"minReplicaCount": 2, "triggers": [
		{"type": "cpu", "metricType": "Utilization", "metadata": {"value": "70"}}, {"type": "kafka"}]}}`
	const object = `{"spec": {"replicas": 3, "template": {"spec": {"containers": [
		{"name": "app", "resources": {"requests": {"cpu": "1", "memory": "1Gi"}}}, {"name": "proxy"}]}}}}`
	inputs := func(scaled, object string) string {
		t.Helper()
		v, err := ScalingInputs([]byte(scaled), []byte(object))
		require.NoError(t, err)
		return v
	}
	want := inputs(scaled, object)
	assert.Len(t, want, 32)
	for name, same := range map[string][2]string{
		"written differently": {scaled, `{"spec": {"template": {"spec": {"containers": [{"resources": {"requests": {"cpu": "1000m"}}, "name": "app"}, {"name": "proxy"}]}}}}`},
		"other replicas":      {`{"spec": {"minReplicaCount": 5, "triggers": [{"type": "cpu", "metricType": "Utilization", "metadata": {"value": "70"}}]}}`, object},
		"our own trigger": {`{"spec": {"triggers": [{"type": "cpu", "metricType": "Utilization", "metadata": {"value": "70"}},
			{"type": "metrics-api", "name": "sartor-forecast"}]}}`, object},
	} {
		assert.Equal(t, want, inputs(same[0], same[1]), name)
	}
	for name, other := range map[string][2]string{
		"target":       {`{"spec": {"triggers": [{"type": "cpu", "metricType": "Utilization", "metadata": {"value": "60"}}]}}`, object},
		"container":    {`{"spec": {"triggers": [{"type": "cpu", "metricType": "Utilization", "metadata": {"value": "70", "containerName": "app"}}]}}`, object},
		"no trigger":   {`{}`, object},
		"request":      {scaled, `{"spec": {"template": {"spec": {"containers": [{"name": "app", "resources": {"requests": {"cpu": "2"}}}]}}}}`},
		"other name":   {scaled, `{"spec": {"template": {"spec": {"containers": [{"name": "web", "resources": {"requests": {"cpu": "1"}}}]}}}}`},
		"second one":   {scaled, `{"spec": {"template": {"spec": {"containers": [{"name": "app", "resources": {"requests": {"cpu": "1"}}}, {"name": "proxy", "resources": {"limits": {"cpu": 0.1}}}]}}}}`},
		"another kind": {scaled, `{"spec": {"resources": {"requests": {"cpu": "1"}}}}`},
	} {
		assert.NotEqual(t, want, inputs(other[0], other[1]), name)
	}
	_, err := ScalingInputs([]byte("x"), []byte("{}"))
	require.Error(t, err)
	_, err = ScalingInputs([]byte("{}"), []byte("x"))
	assert.Error(t, err)
}
