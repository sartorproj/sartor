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

package engine

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/owner"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/workload"
)

// Whoever else writes to the files is only a hint, so a failure doesn't matter.
func TestSetGitOpsStatus_OtherWriters(t *testing.T) {
	other := autoscalingv1alpha1.GitOpsWarning{Reason: autoscalingv1alpha1.GitOpsOtherWriter, Message: "Another one writes there"}
	for _, failure := range []error{nil, errors.New("no database")} {
		r := &Engine{OtherWriters: func(_ context.Context, t *autoscalingv1alpha1.Tailoring, _ *autoscalingv1alpha1.Atelier) error {
			if failure == nil {
				t.Status.GitOps.Warnings = append(t.Status.GitOps.Warnings, other)
			}
			return failure
		}}
		tl := &autoscalingv1alpha1.Tailoring{}
		object := &metav1.ObjectMeta{Name: "web", Namespace: "example"}
		r.setGitOpsStatus(t.Context(), tl, &autoscalingv1alpha1.Atelier{}, &workload.Target{}, &analysis.WorkloadView{Object: object})
		require.NotNil(t, tl.Status.GitOps)
		assert.Equal(t, failure == nil, slices.Contains(tl.Status.GitOps.Warnings, other))
		assert.Equal(t, failure == nil, slices.Contains(owner.WriteBackWarnings(tl.Status.GitOps), other.Message), "in the pull request")
	}
}

// In metrics-only mode the Kubernetes API is not used, so nothing is known.
func TestSetGitOpsStatus_MetricsOnly(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(unitScheme(t)).Build()
	r := &Engine{Store: store.Kubernetes{Client: c}, Cluster: c, WorkloadSource: WorkloadSourceMetrics}
	tl := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "example"},
		Spec:       autoscalingv1alpha1.TailoringSpec{Target: autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"}},
		Status: autoscalingv1alpha1.TailoringStatus{
			GitOps: &autoscalingv1alpha1.GitOpsStatus{Owners: []autoscalingv1alpha1.GitOpsOwner{{Name: "before"}}}, ArgoCDApp: "before",
		},
	}
	source := &metricstest.Source{GetWorkloadStateFunc: func(context.Context, string, metricsapi.Workload) (*metricsapi.WorkloadState, error) {
		return &metricsapi.WorkloadState{Exists: true, Pods: 1, Containers: map[string]metricsapi.ContainerResources{"app": {}}}, nil
	}}
	target, view, err := r.readWorkload(t.Context(), tl, source, ctrl.Log)
	require.NoError(t, err)
	r.setGitOpsStatus(t.Context(), tl, &autoscalingv1alpha1.Atelier{}, target, view)
	assert.Nil(t, tl.Status.GitOps, "not checked")
	assert.Empty(t, tl.Status.ArgoCDApp)
}
