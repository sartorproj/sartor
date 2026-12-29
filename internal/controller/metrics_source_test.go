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
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
)

// TestTailoringReconcile_MetricsSourceErrors pins the condition reasons and
// messages of a source that cannot be created.
func TestTailoringReconcile_MetricsSourceErrors(t *testing.T) {
	tests := []struct {
		name        string
		mutate      func(*autoscalingv1alpha1.PrometheusConfig)
		wantReason  string
		wantMessage string
	}{
		{
			name:        "missing Secret",
			mutate:      func(p *autoscalingv1alpha1.PrometheusConfig) { p.SecretRef = &corev1.SecretReference{Name: "creds"} },
			wantReason:  "PrometheusConfigError",
			wantMessage: `failed to get Prometheus secret: secrets "creds" not found`,
		},
		{
			name: "Secret in another namespace",
			mutate: func(p *autoscalingv1alpha1.PrometheusConfig) {
				p.SecretRef = &corev1.SecretReference{Name: "creds", Namespace: "monitoring"}
			},
			wantReason: ReasonSecretNamespaceNotAllowed,
			wantMessage: "failed to get Prometheus secret: refusing to read Secret monitoring/creds: " +
				`secretRef.namespace must be empty or "sartor" (the controller namespace)`,
		},
		{
			name:        "invalid URL",
			mutate:      func(p *autoscalingv1alpha1.PrometheusConfig) { p.URL = "http://[::1" },
			wantReason:  "PrometheusClientError",
			wantMessage: `invalid Prometheus URL: parse "http://[::1": missing ']' in host`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := reconcileFixtures("http://127.0.0.1:1")
			tt.mutate(&objs[0].(*autoscalingv1alpha1.Atelier).Spec.Prometheus)
			c, _ := secretGetRecorder(t, objs...)
			r := &TailoringReconciler{Client: c, Scheme: c.Scheme(), ControllerNamespace: "sartor"}
			key := types.NamespacedName{Namespace: "example", Name: "web"}
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
			require.NoError(t, err)

			tl := &autoscalingv1alpha1.Tailoring{}
			require.NoError(t, c.Get(context.Background(), key, tl))
			cond := meta.FindStatusCondition(tl.Status.Conditions, ConditionTypeAnalyzed)
			require.NotNil(t, cond)
			assert.Equal(t, tt.wantReason, cond.Reason)
			assert.Equal(t, tt.wantMessage, cond.Message)
		})
	}
}

// TestMetricsSource_AnyBackend runs the controller's readers against a source
// that is not Prometheus and supports only part of the interface.
func TestMetricsSource_AnyBackend(t *testing.T) {
	ctx := context.Background()
	cpu := resource.MustParse("250m")
	src := &metricstest.Source{
		GetWorkloadStateFunc: func(context.Context, string, metricsapi.Workload) (*metricsapi.WorkloadState, error) {
			return &metricsapi.WorkloadState{Exists: true, Pods: 1, Containers: map[string]metricsapi.ContainerResources{
				"app": {Requests: metricsapi.ResourceValues{CPU: &cpu}},
			}}, nil
		},
	}
	tl := mmTailoring("web")

	r := &TailoringReconciler{WorkloadSource: WorkloadSourceMetrics}
	view, err := r.readWorkload(ctx, tl, src, logr.Discard())
	require.NoError(t, err)
	assert.Equal(t, "250m", view.current["app"].Requests.CPU.String())

	containers := []metricsapi.ContainerMetrics{{ContainerName: "app", P95Memory: resource.NewQuantity(512*mi, resource.BinarySI)}}
	addUsageHistory(ctx, src, tl, containers, time.Hour, time.Minute, logr.Discard())
	assert.Empty(t, containers[0].CPUHistory, "unsupported history leaves the percentiles")
	notes := setPeakPodMemory(ctx, src, tl, containers, time.Hour, 98, logr.Discard())
	assert.Len(t, notes["app"], 1, "unsupported peak memory falls back to P95 and says so")
	assert.Equal(t, int32(95), containers[0].MemoryRequestPercentile)

	want := metricsapi.Workload{Kind: "Deployment", Name: "web"}
	assert.Equal(t, []metricstest.Call{
		{Method: "GetWorkloadState", Namespace: tl.TargetNamespace(), Workload: want},
		{Method: "GetContainerHistory", Namespace: tl.TargetNamespace(), Workload: want},
		{Method: "GetPeakPodMemory", Namespace: tl.TargetNamespace(), Workload: want},
	}, src.Calls())
}
