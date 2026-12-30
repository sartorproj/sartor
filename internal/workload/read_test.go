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
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	metricsapi "github.com/sartorproj/sartor/internal/metrics"
)

// TestRead_Object checks that a view has the metadata of the workload itself.
func TestRead_Object(t *testing.T) {
	meta := func(kind string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: "apps", Name: "web", Labels: map[string]string{"kind": kind}}
	}
	for kind, obj := range map[string]client.Object{
		"Deployment":  &appsv1.Deployment{ObjectMeta: meta("Deployment")},
		"StatefulSet": &appsv1.StatefulSet{ObjectMeta: meta("StatefulSet")},
		"DaemonSet":   &appsv1.DaemonSet{ObjectMeta: meta("DaemonSet")},
	} {
		wl := metricsapi.Workload{Kind: kind, Name: "web"}
		view, err := Reader{Reader: fake.NewClientBuilder().WithObjects(obj).Build()}.Read(t.Context(), nil, "apps", wl, logr.Discard())
		require.NoError(t, err, kind)
		assert.Equal(t, map[string]string{"kind": kind}, view.Object.GetLabels())

		_, err = Reader{Reader: fake.NewClientBuilder().Build()}.Read(t.Context(), nil, "apps", wl, logr.Discard())
		assert.ErrorIs(t, err, ErrNotFound, kind)
	}

	_, err := Reader{Reader: fake.NewClientBuilder().Build()}.Read(t.Context(), nil, "apps", metricsapi.Workload{Kind: "ReplicaSet", Name: "web"}, logr.Discard())
	require.ErrorContains(t, err, "unsupported target kind: ReplicaSet")
	assert.NotErrorIs(t, err, ErrNotFound)
}
