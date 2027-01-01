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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/service"
)

// targetFixture runs the reconciler against a target that can be deleted and
// created again, read from the Kubernetes API or from metrics.
type targetFixture struct {
	*mmFixture
	source WorkloadSource
}

func newTargetFixture(t *testing.T, source WorkloadSource) *targetFixture {
	t.Helper()
	fx := &targetFixture{mmFixture: newMetricsModeFixture(t, mmTailoring("web")), source: source}
	fx.reconciler.WorkloadSource = source
	fx.create(t, "web")
	return fx
}

func (fx *targetFixture) deployment(name string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: mmTailoringNS},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			},
		}}}}},
	}
}

func (fx *targetFixture) create(t *testing.T, name string) {
	t.Helper()
	if fx.source == WorkloadSourceKubernetes {
		require.NoError(t, fx.client.Create(fx.ctx, fx.deployment(name)))
	}
	fx.backend.set(func(b *metricsBackend) { b.snapshots[mmTailoringNS] = agreeing() })
}

func (fx *targetFixture) remove(t *testing.T) {
	t.Helper()
	if fx.source == WorkloadSourceKubernetes {
		require.NoError(t, fx.client.Delete(fx.ctx, fx.deployment("web")))
	}
	fx.backend.set(func(b *metricsBackend) { b.snapshots[mmTailoringNS] = workloadSnapshot{missing: true} })
}

// next runs the next scheduled analysis.
func (fx *targetFixture) next(t *testing.T) *autoscalingv1alpha1.Tailoring {
	t.Helper()
	res, _ := fx.reconcile(t, "web")
	fx.now = fx.now.Add(res.RequeueAfter)
	_, tl := fx.reconcile(t, "web")
	return tl
}

func requireTargetMissing(t *testing.T, fx *targetFixture, tl *autoscalingv1alpha1.Tailoring) {
	t.Helper()
	assert.False(t, tl.Status.TargetFound)
	found, ready := condition(tl, ConditionTypeTargetFound), condition(tl, ConditionTypeReady)
	require.NotNil(t, found)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionFalse, found.Status)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	want := ReasonTargetNotFound
	if fx.source == WorkloadSourceMetrics {
		want = ReasonTargetNotReported
	}
	assert.Equal(t, want, found.Reason)
	assert.Equal(t, want, ready.Reason)
	assert.Equal(t, found.Message, ready.Message)
}

func requireReady(t *testing.T, tl *autoscalingv1alpha1.Tailoring) {
	t.Helper()
	assert.True(t, tl.Status.TargetFound)
	assert.Zero(t, tl.Status.ConsecutiveFailures)
	for _, c := range []string{ConditionTypeTargetFound, ConditionTypeAnalyzed, ConditionTypeReady} {
		got := condition(tl, c)
		require.NotNil(t, got, c)
		assert.Equal(t, metav1.ConditionTrue, got.Status, c)
	}
}

func forEachSource(t *testing.T, test func(*testing.T, *targetFixture)) {
	for _, source := range []WorkloadSource{WorkloadSourceKubernetes, WorkloadSourceMetrics} {
		t.Run(string(source), func(t *testing.T) { test(t, newTargetFixture(t, source)) })
	}
}

// TestMissingTarget_NotReady: a deleted target makes the Tailoring not ready,
// also while it stays missing, keeps the last recommendation and the pull
// request, and writes nothing. It recovers by itself once the target is back.
func TestMissingTarget_NotReady(t *testing.T) {
	forEachSource(t, func(t *testing.T, fx *targetFixture) {
		_, before := fx.reconcile(t, "web")
		requireReady(t, before)
		require.Equal(t, 1, before.Status.PRNumber)

		fx.remove(t)
		gitCalls := len(fx.git.Calls)
		first := fx.next(t)
		requireTargetMissing(t, fx, first)
		since := condition(first, ConditionTypeReady).LastTransitionTime
		for range 4 {
			tl := fx.next(t)
			requireTargetMissing(t, fx, tl)
			assert.Equal(t, since, condition(tl, ConditionTypeReady).LastTransitionTime)
			assert.Equal(t, before.Status.LastAnalysis, tl.Status.LastAnalysis)
			assert.Equal(t, before.Status.PRNumber, tl.Status.PRNumber)
			assert.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)
		}
		assert.Len(t, fx.git.Calls, gitCalls)

		fx.create(t, "web")
		requireReady(t, fx.next(t))
		assert.Len(t, fx.git.PullRequests(), 1)
	})
}

// TestMissingTarget_NeverAnalyzed: a target that never existed is reported the
// same way.
func TestMissingTarget_NeverAnalyzed(t *testing.T) {
	forEachSource(t, func(t *testing.T, fx *targetFixture) {
		fx.remove(t)
		_, tl := fx.reconcile(t, "web")
		requireTargetMissing(t, fx, tl)
		assert.Nil(t, tl.Status.LastAnalysis)

		fx.create(t, "web")
		requireReady(t, fx.next(t))
	})
}

// TestMissingTarget_Renamed: the old name is gone until the Tailoring points at
// the new one.
func TestMissingTarget_Renamed(t *testing.T) {
	fx := newTargetFixture(t, WorkloadSourceKubernetes)
	_, tl := fx.reconcile(t, "web")
	requireReady(t, tl)

	fx.remove(t)
	fx.create(t, "web-v2")
	tl = fx.next(t)
	requireTargetMissing(t, fx, tl)
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, `"web"`)

	tl.Spec.Target.Name = "web-v2"
	require.NoError(t, fx.client.Update(fx.ctx, tl))
	requireReady(t, fx.next(t))
}

// TestMissingTarget_BackWithoutAnalysis: a target that is found again but
// cannot be analyzed yet must not be reported as missing.
func TestMissingTarget_BackWithoutAnalysis(t *testing.T) {
	forEachSource(t, func(t *testing.T, fx *targetFixture) {
		_, tl := fx.reconcile(t, "web")
		requireReady(t, tl)
		fx.remove(t)
		requireTargetMissing(t, fx, fx.next(t))

		fx.create(t, "web")
		fx.backend.set(func(b *metricsBackend) { b.noUsage = true })
		tl = fx.next(t)
		assert.True(t, tl.Status.TargetFound)
		assert.Equal(t, metav1.ConditionTrue, condition(tl, ConditionTypeTargetFound).Status)
		assert.Nil(t, condition(tl, ConditionTypeReady), "neither ready nor missing")
		assert.Equal(t, "NoMetrics", reason(tl, ConditionTypeAnalyzed))

		fx.backend.set(func(b *metricsBackend) { b.noUsage = false })
		requireReady(t, fx.next(t))
	})
}

// TestReady_KeptWhenMetricsFail: a metrics outage does not make a Tailoring
// that was analyzed before not ready.
func TestReady_KeptWhenMetricsFail(t *testing.T) {
	forEachSource(t, func(t *testing.T, fx *targetFixture) {
		_, tl := fx.reconcile(t, "web")
		requireReady(t, tl)
		ready := *condition(tl, ConditionTypeReady)

		fx.backend.set(func(b *metricsBackend) { b.fail = true })
		tl = fx.next(t)
		assert.Equal(t, "MetricsQueryError", reason(tl, ConditionTypeAnalyzed))
		assert.True(t, tl.Status.TargetFound)
		assert.Equal(t, ready, *condition(tl, ConditionTypeReady))
	})
}

// TestReady_MissingAtelierResolved: once there is an Atelier, Ready no longer
// says that there is none, also when the analysis fails for another reason.
func TestReady_MissingAtelierResolved(t *testing.T) {
	fx := newTargetFixture(t, WorkloadSourceKubernetes)
	atelier := &autoscalingv1alpha1.Atelier{}
	require.NoError(t, fx.client.Get(fx.ctx, types.NamespacedName{Name: "default"}, atelier))
	require.NoError(t, fx.client.Delete(fx.ctx, atelier))
	_, tl := fx.reconcile(t, "web")
	assert.Equal(t, ReasonAtelierNotFound, reason(tl, ConditionTypeReady))

	atelier.ResourceVersion = ""
	require.NoError(t, fx.client.Create(fx.ctx, atelier))
	fx.backend.set(func(b *metricsBackend) { b.fail = true })
	tl = fx.next(t)
	assert.Nil(t, condition(tl, ConditionTypeReady))
	assert.Equal(t, "MetricsQueryError", reason(tl, ConditionTypeAnalyzed))

	fx.backend.set(func(b *metricsBackend) { b.fail = false })
	fx.now = fx.now.Add(time.Hour)
	_, tl = fx.reconcile(t, "web")
	requireReady(t, tl)
}

// TestUnreadableTarget: when the cluster doesn't answer, nobody is told that the workload is
// gone, and what was known about it stays.
func TestUnreadableTarget(t *testing.T) {
	fx := newTargetFixture(t, WorkloadSourceKubernetes)
	_, before := fx.reconcile(t, "web")
	requireReady(t, before)

	working := fx.reconciler.Client
	fx.reconciler.Client = interceptor.NewClient(fx.client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok {
				return apierrors.NewTooManyRequests("the server is overloaded", 1)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	tl := fx.next(t)
	assert.True(t, tl.Status.TargetFound)
	assert.Equal(t, condition(before, ConditionTypeTargetFound), condition(tl, ConditionTypeTargetFound))
	assert.False(t, service.TargetGone(tl))
	analyzed := condition(tl, ConditionTypeAnalyzed)
	assert.Equal(t, metav1.ConditionFalse, analyzed.Status)
	assert.Equal(t, ReasonTargetUnreadable, analyzed.Reason)
	assert.Equal(t, "the workload can't be read from the cluster: the server is overloaded", analyzed.Message)
	assert.Equal(t, before.Status.LastAnalysis, tl.Status.LastAnalysis)
	assert.Positive(t, tl.Status.ConsecutiveFailures)

	// One that is known to be gone stays gone.
	fx.reconciler.Client = working
	fx.remove(t)
	requireTargetMissing(t, fx, fx.next(t))
}
