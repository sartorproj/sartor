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

package podvalues

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestDefaulted(t *testing.T) {
	q := func(s string) *resource.Quantity { return new(resource.MustParse(s)) }
	list := func(cpu, memory string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: *q(cpu), corev1.ResourceMemory: *q(memory)}
	}
	of := func(name string, items ...corev1.LimitRangeItem) corev1.LimitRange {
		return corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.LimitRangeSpec{Limits: items}}
	}
	ranges := []corev1.LimitRange{
		of("b", corev1.LimitRangeItem{Type: corev1.LimitTypeContainer, Default: list("9", "9Gi"), DefaultRequest: list("8", "8Gi")}),
		of("a", corev1.LimitRangeItem{Type: corev1.LimitTypePod, Default: list("7", "7Gi")},
			corev1.LimitRangeItem{Type: corev1.LimitTypeContainer, Default: list("2", "2Gi"), DefaultRequest: list("1", "1Gi")}),
	}
	all := autoscalingv1alpha1.AppliedValues{CPURequest: q("1"), CPULimit: q("2"), MemoryRequest: q("1Gi"), MemoryLimit: q("2Gi")}
	assert.Equal(t, all, Defaulted(autoscalingv1alpha1.AppliedValues{}, ranges))
	assert.Equal(t, all, Defaulted(all, ranges))
	assert.Equal(t, autoscalingv1alpha1.AppliedValues{}, Defaulted(autoscalingv1alpha1.AppliedValues{}, nil))

	limits := autoscalingv1alpha1.AppliedValues{CPULimit: q("4"), MemoryLimit: q("4Gi")}
	got := Defaulted(limits, ranges)
	assert.Equal(t, autoscalingv1alpha1.AppliedValues{CPURequest: q("4"), CPULimit: q("4"), MemoryRequest: q("4Gi"), MemoryLimit: q("4Gi")}, got)
	assert.Nil(t, limits.CPURequest, "the values passed in stay as they are")

	assert.Equal(t, []string{"cpu request", "memory request"}, Missing(limits, got))
	assert.Empty(t, Missing(got, limits))
}
