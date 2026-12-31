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
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestLiveOf(t *testing.T) {
	assert.Empty(t, liveOf(&metav1.ObjectMeta{}), "only the metrics know it")
	assert.Empty(t, liveOf(&unstructured.Unstructured{Object: map[string]any{}}))
	of := func(replicas int64, restarted, memory string) string {
		return liveOf(&unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"replicas": replicas, "template": map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{"restartedAt": restarted}}, "spec": map[string]any{"containers": []any{
				map[string]any{"name": "app", "resources": map[string]any{"limits": map[string]any{"memory": memory}}},
			}},
		}}}})
	}
	assert.NotEmpty(t, of(1, "", "1Gi"))
	assert.Equal(t, of(1, "", "1Gi"), of(3, "today", "1Gi"))
	assert.NotEqual(t, of(1, "", "1Gi"), of(1, "", "2Gi"))
}
