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

func TestWithDefaults(t *testing.T) {
	list := func(cpu, memory string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
	}
	ranges := []corev1.LimitRange{{Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{Type: corev1.LimitTypeContainer, Default: list("200m", "1Gi")}}}}}
	pod := &corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "proxy", Resources: corev1.ResourceRequirements{Limits: list("1", "2Gi")}}},
		Containers:     []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Requests: list("200m", "1Gi")}}},
	}
	got := WithDefaults(pod, ranges)
	assert.Equal(t, corev1.ResourceRequirements{Requests: list("1", "2Gi"), Limits: list("1", "2Gi")}, got.InitContainers[0].Resources)
	assert.Equal(t, corev1.ResourceRequirements{Requests: list("200m", "1Gi"), Limits: list("200m", "1Gi")}, got.Containers[0].Resources)
	assert.Nil(t, pod.Containers[0].Resources.Limits, "the template stays as it is")
	assert.Equal(t, []corev1.PodQOSClass{corev1.PodQOSBurstable, corev1.PodQOSGuaranteed}, []corev1.PodQOSClass{QoS(pod, nil), QoS(got, nil)})
}

func TestQoS(t *testing.T) {
	list := func(cpu, memory string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
	}
	both := corev1.ResourceRequirements{Requests: list("1", "1Gi"), Limits: list("1", "1Gi")}
	for name, tt := range map[string]struct {
		containers []corev1.ResourceRequirements
		want       corev1.PodQOSClass
	}{
		"nothing":               {[]corev1.ResourceRequirements{{}, {}}, corev1.PodQOSBestEffort},
		"zero":                  {[]corev1.ResourceRequirements{{Requests: list("0", "0")}}, corev1.PodQOSBestEffort},
		"only limits":           {[]corev1.ResourceRequirements{{Limits: list("1", "1Gi")}}, corev1.PodQOSGuaranteed},
		"one container without": {[]corev1.ResourceRequirements{both, {}}, corev1.PodQOSBurstable},
		"the same":              {[]corev1.ResourceRequirements{both, both}, corev1.PodQOSGuaranteed},
	} {
		t.Run(name, func(t *testing.T) {
			pod := &corev1.PodSpec{}
			for _, r := range tt.containers {
				pod.Containers = append(pod.Containers, corev1.Container{Resources: r})
			}
			assert.Equal(t, tt.want, QoS(pod, nil))
		})
	}
}
