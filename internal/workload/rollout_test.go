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

package workload

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	metricsapi "github.com/sartorproj/sartor/internal/metrics"
)

func TestGetContainers_RollingOut(t *testing.T) {
	meta := metav1.ObjectMeta{Name: "example-api", Namespace: "apps", Generation: 2}
	for name, tt := range map[string]struct {
		kind   string
		object client.Object
		want   bool
	}{
		"deployment done": {"Deployment", &appsv1.Deployment{ObjectMeta: meta,
			Status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 3, UpdatedReplicas: 3}}, false},
		"deployment with old pods": {"Deployment", &appsv1.Deployment{ObjectMeta: meta,
			Status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 4, UpdatedReplicas: 1}}, true},
		"deployment not seen yet": {"Deployment", &appsv1.Deployment{ObjectMeta: meta,
			Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 3, UpdatedReplicas: 3}}, true},
		"stateful set done": {"StatefulSet", &appsv1.StatefulSet{ObjectMeta: meta,
			Status: appsv1.StatefulSetStatus{ObservedGeneration: 2, CurrentRevision: "b", UpdateRevision: "b"}}, false},
		"stateful set with old pods": {"StatefulSet", &appsv1.StatefulSet{ObjectMeta: meta,
			Status: appsv1.StatefulSetStatus{ObservedGeneration: 2, CurrentRevision: "a", UpdateRevision: "b"}}, true},
		"daemon set done": {"DaemonSet", &appsv1.DaemonSet{ObjectMeta: meta,
			Status: appsv1.DaemonSetStatus{ObservedGeneration: 2, DesiredNumberScheduled: 5, UpdatedNumberScheduled: 5}}, false},
		"daemon set with old pods": {"DaemonSet", &appsv1.DaemonSet{ObjectMeta: meta,
			Status: appsv1.DaemonSetStatus{ObservedGeneration: 2, DesiredNumberScheduled: 5, UpdatedNumberScheduled: 4}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := Reader{Reader: fake.NewClientBuilder().WithScheme(autoscalerScheme(t, false)).WithObjects(tt.object).Build()}
			_, _, got, err := r.getPodSpec(context.Background(), "apps", metricsapi.Workload{Kind: tt.kind, Name: "example-api"})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
