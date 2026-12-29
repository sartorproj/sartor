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

package controller

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/sartorproj/sartor/internal/workload"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestParseWorkloadSource(t *testing.T) {
	for _, v := range []string{"kubernetes", "metrics"} {
		got, err := ParseWorkloadSource(v)
		require.NoError(t, err)
		assert.Equal(t, WorkloadSource(v), got)
	}
	_, err := ParseWorkloadSource("Metrics")
	assert.Error(t, err)
	_, err = ParseWorkloadSource("")
	assert.Error(t, err)
}

// TestReadWorkload_KubernetesTargetNamespace: the workload is read from
// spec.target.namespace when set, from the Tailoring's namespace otherwise.
func TestReadWorkload_KubernetesTargetNamespace(t *testing.T) {
	deploy := func(ns, cpu string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "app", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}},
			}}}}},
		}
	}
	c := fake.NewClientBuilder().WithScheme(wbScheme(t)).
		WithObjects(deploy("apps", "100m"), deploy("blue", "300m")).Build()
	r := &TailoringReconciler{Client: c}
	tl := mmTailoring("web")

	_, view, err := r.readWorkload(context.Background(), tl, nil, logr.Discard())
	require.NoError(t, err)
	assert.Equal(t, "100m", view.Current["app"].Requests.CPU.String())

	tl.Spec.Target.Namespace = "blue"
	_, view, err = r.readWorkload(context.Background(), tl, nil, logr.Discard())
	require.NoError(t, err)
	assert.Equal(t, "300m", view.Current["app"].Requests.CPU.String())

	tl.Spec.Target.Namespace = "green"
	_, _, err = r.readWorkload(context.Background(), tl, nil, logr.Discard())
	assert.ErrorIs(t, err, workload.ErrNotFound)
}
