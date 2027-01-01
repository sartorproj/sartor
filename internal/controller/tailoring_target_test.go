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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

const (
	workerPath = "deploy/worker.yaml"
	mmBranch   = "sartor/" + mmTailoringNS + "/web"
)

// newRetargetFixture has the workloads web and worker and one Tailoring, which
// was analyzed for web and opened pull request #1 for it.
func newRetargetFixture(t *testing.T) *mmFixture {
	t.Helper()
	fx := newMetricsModeFixture(t, mmTailoring("web", func(tl *autoscalingv1alpha1.Tailoring) { tl.Generation = 1 }))
	fx.git.SetFile("main", workerPath, strings.ReplaceAll(mmManifest, "name: web", "name: worker"))
	_, tl := fx.reconcile(t, "web")
	require.NotNil(t, tl.Status.LastAnalysis)
	require.Len(t, tl.Status.Changes, 1)
	require.Equal(t, "web", tl.Status.Changes[0].Target.Name)
	return fx
}

func (fx *mmFixture) edit(t *testing.T, mutate func(*autoscalingv1alpha1.Tailoring)) {
	t.Helper()
	tl := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, fx.client.Get(fx.ctx, types.NamespacedName{Namespace: mmTailoringNS, Name: "web"}, tl))
	mutate(tl)
	tl.Generation++
	require.NoError(t, fx.client.Update(fx.ctx, tl))
}

func (fx *mmFixture) editStatus(t *testing.T, mutate func(*autoscalingv1alpha1.TailoringStatus)) {
	t.Helper()
	tl := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, fx.client.Get(fx.ctx, types.NamespacedName{Namespace: mmTailoringNS, Name: "web"}, tl))
	mutate(&tl.Status)
	require.NoError(t, fx.client.Status().Update(fx.ctx, tl))
}

// nextWriteBack analyzes again when the cooldown is over.
func (fx *mmFixture) nextWriteBack(t *testing.T) *autoscalingv1alpha1.Tailoring {
	t.Helper()
	fx.editStatus(t, func(s *autoscalingv1alpha1.TailoringStatus) {
		s.LastPRUpdateTime = &metav1.Time{Time: time.Now().Add(-8 * 24 * time.Hour)}
	})
	fx.now = fx.now.Add(7 * time.Hour)
	_, tl := fx.reconcile(t, "web")
	return tl
}

func toWorker(tl *autoscalingv1alpha1.Tailoring) {
	tl.Spec.Target.Name, tl.Spec.WriteBack.Path = "worker", workerPath
}

func toWeb(tl *autoscalingv1alpha1.Tailoring) {
	tl.Spec.Target.Name, tl.Spec.WriteBack.Path = "web", mmPath
}

func TestTargetChange_AnalyzesOnceAndKeepsPullRequestsApart(t *testing.T) {
	fx := newRetargetFixture(t)
	fx.editStatus(t, func(s *autoscalingv1alpha1.TailoringStatus) {
		s.RecommendationHistory[0].Time.Time = fx.now.Add(-48 * time.Hour)
		s.Provisioning = autoscalingv1alpha1.ProvisioningUnder
	})
	_, before := fx.reconcile(t, "web")
	fx.edit(t, toWorker)
	queries, commits := fx.backend.count(), fx.git.Commits()

	_, tl := fx.reconcile(t, "web")
	assert.Greater(t, fx.backend.count(), queries, "the new target is analyzed without waiting for the schedule")
	require.NotNil(t, tl.Status.LastAnalysis)
	assert.Equal(t, "worker", tl.Status.ObservedTarget.Name)
	assert.Equal(t, int64(2), tl.Status.ObservedGeneration)
	assert.Len(t, tl.Status.RecommendationHistory, 1, "without the point of the old target")
	assert.Equal(t, before.Status.PRNumber, tl.Status.PRNumber, "the pull request is still known")
	assert.Equal(t, "web", tl.Status.Changes[0].Target.Name)

	queries = fx.backend.count()
	res, _ := fx.reconcile(t, "web")
	assert.Equal(t, queries, fx.backend.count(), "one analysis per change of the target")
	assert.Positive(t, res.RequeueAfter)

	tl = fx.nextWriteBack(t)
	assert.Equal(t, ReasonOtherTargetPullRequest, reason(tl, ConditionTypeReady))
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, "pull request #1 changes Deployment apps/web: it was opened for another workload")
	assert.Equal(t, commits, fx.git.Commits(), "the open pull request is not touched")

	// Pull requests are not tracked here, so the record still says open.
	fx.git.SetPRState(1, provider.StateClosed, false)
	tl = fx.nextWriteBack(t)
	require.Len(t, tl.Status.Changes, 2)
	assert.Equal(t, "worker", tl.Status.Changes[0].Target.Name)
	assert.Equal(t, 2, tl.Status.PRNumber)
	web, _ := fx.git.File(mmBranch, mmPath)
	assert.Equal(t, mmManifest, web, "the new pull request has nothing of the old target")

	tl = fx.nextWriteBack(t)
	assert.Equal(t, "Ready", reason(tl, ConditionTypeReady), "the record of the closed one does not matter anymore")
}

func TestTargetChange_BackBeforeAnalysis(t *testing.T) {
	fx := newRetargetFixture(t)
	_, before := fx.reconcile(t, "web")
	queries := fx.backend.count()
	fx.edit(t, toWorker)
	fx.edit(t, toWeb)

	_, tl := fx.reconcile(t, "web")
	assert.Equal(t, queries, fx.backend.count())
	assert.Equal(t, before.Status, tl.Status, "the analysis applies again")
}

func TestTargetChange_ToMissingAndBack(t *testing.T) {
	fx := newRetargetFixture(t)
	fx.edit(t, toWorker)
	fx.backend.set(func(b *metricsBackend) {
		b.snapshots = map[string]workloadSnapshot{mmTailoringNS: {missing: true}}
	})
	_, tl := fx.reconcile(t, "web")
	assert.Equal(t, ReasonTargetNotReported, reason(tl, ConditionTypeReady))
	assert.Nil(t, tl.Status.LastAnalysis, "nothing of the old target is left to apply")
	assert.Empty(t, tl.Status.Provisioning)
	assert.Equal(t, "worker", tl.Status.ObservedTarget.Name)
	assert.Equal(t, int32(1), tl.Status.ConsecutiveFailures)

	fx.edit(t, toWeb)
	fx.backend.set(func(b *metricsBackend) { b.snapshots[mmTailoringNS] = agreeing() })
	_, tl = fx.reconcile(t, "web")
	require.NotNil(t, tl.Status.LastAnalysis, "a corrected target does not wait for the backoff")
	assert.Zero(t, tl.Status.ConsecutiveFailures)

	tl = fx.nextWriteBack(t)
	assert.NotEqual(t, ReasonOtherTargetPullRequest, reason(tl, ConditionTypeReady), "the open pull request is for this target")
}

func TestTargetChange_KindAndNamespace(t *testing.T) {
	for name, edit := range map[string]func(*autoscalingv1alpha1.Tailoring){
		"kind":      func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Target.Kind = "StatefulSet" },
		"namespace": func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Target.Namespace = "jobs" },
	} {
		t.Run(name, func(t *testing.T) {
			fx := newRetargetFixture(t)
			fx.edit(t, edit)
			fx.backend.set(func(b *metricsBackend) { b.fail = true })
			_, tl := fx.reconcile(t, "web")
			assert.Nil(t, tl.Status.LastAnalysis)
			assert.Equal(t, tl.TargetIdentity(), *tl.Status.ObservedTarget)
		})
	}
}

func TestTargetRecreated_KeepsAnalysis(t *testing.T) {
	fx := newRetargetFixture(t)
	fx.backend.set(func(b *metricsBackend) { b.snapshots = map[string]workloadSnapshot{mmTailoringNS: {missing: true}} })
	fx.now = fx.now.Add(7 * time.Hour)
	_, tl := fx.reconcile(t, "web")
	assert.Equal(t, ReasonTargetNotReported, reason(tl, ConditionTypeTargetFound))
	assert.NotNil(t, tl.Status.LastAnalysis, "the workload is the same one if it comes back")

	fx.backend.set(func(b *metricsBackend) { b.snapshots[mmTailoringNS] = agreeing() })
	fx.now = fx.now.Add(7 * time.Hour)
	_, tl = fx.reconcile(t, "web")
	assert.Equal(t, "TargetFound", reason(tl, ConditionTypeTargetFound))
	assert.Equal(t, fx.now.Unix(), tl.Status.LastAnalysis.Timestamp.Unix())
	assert.Len(t, tl.Status.Changes, 1)
}

func TestUpgrade_RecordsTheTarget(t *testing.T) {
	legacy := func(s *autoscalingv1alpha1.TailoringStatus) { s.ObservedTarget, s.Changes[0].Target = nil, nil }

	t.Run("spec as analyzed", func(t *testing.T) {
		fx := newRetargetFixture(t)
		fx.editStatus(t, legacy)
		queries := fx.backend.count()
		_, tl := fx.reconcile(t, "web")
		assert.Equal(t, queries, fx.backend.count(), "without an analysis")
		assert.NotNil(t, tl.Status.LastAnalysis)
		require.NotNil(t, tl.Status.ObservedTarget)
		assert.Equal(t, "web", tl.Status.ObservedTarget.Name)

		fx.edit(t, toWorker)
		_, tl = fx.reconcile(t, "web")
		assert.Equal(t, "web", tl.Status.Changes[0].Target.Name, "the open pull request is for the target from before")
	})

	t.Run("spec edited since", func(t *testing.T) {
		fx := newRetargetFixture(t)
		fx.editStatus(t, legacy)
		fx.edit(t, toWorker)
		_, tl := fx.reconcile(t, "web")
		assert.Nil(t, tl.Status.ObservedTarget, "it is not known whose analysis this is")
		assert.True(t, AnalysisTargetUnknown(tl))

		commits := fx.git.Commits()
		tl = fx.nextWriteBack(t)
		assert.Equal(t, "worker", tl.Status.ObservedTarget.Name)
		assert.False(t, AnalysisTargetUnknown(tl))
		assert.Equal(t, ReasonOtherTargetPullRequest, reason(tl, ConditionTypeReady), "the description names the workload")
		assert.Equal(t, commits, fx.git.Commits())
	})
}

func TestTargetChange_DuringAnalysis(t *testing.T) {
	fx := newMetricsModeFixture(t, mmTailoring("web", func(tl *autoscalingv1alpha1.Tailoring) { tl.Generation = 1 }))
	fx.git.SetFile("main", workerPath, strings.ReplaceAll(mmManifest, "name: web", "name: worker"))
	edited := false
	fx.backend.set(func(b *metricsBackend) {
		b.onQuery = func() {
			if !edited {
				edited = true
				fx.edit(t, toWorker)
			}
		}
	})
	res, tl := fx.reconcile(t, "web")
	assert.Equal(t, time.Second, res.RequeueAfter)
	assert.Empty(t, fx.git.Calls, "nothing is written for a target that is no longer meant")
	assert.Nil(t, tl.Status.LastAnalysis)

	_, tl = fx.reconcile(t, "web")
	require.Len(t, tl.Status.Changes, 1)
	assert.Equal(t, "worker", tl.Status.Changes[0].Target.Name)
	web, _ := fx.git.File(mmBranch, mmPath)
	assert.Equal(t, mmManifest, web)
}

func TestTargetChange_DuringTheGitWrite(t *testing.T) {
	fx := newMetricsModeFixture(t, mmTailoring("web", func(tl *autoscalingv1alpha1.Tailoring) { tl.Generation = 1 }))
	newProvider := fx.reconciler.NewGitProvider
	fx.reconciler.NewGitProvider = func(cfg provider.Config) (provider.Provider, error) {
		if fx.factoryN == 0 {
			fx.edit(t, toWorker)
		}
		return newProvider(cfg)
	}
	_, tl := fx.reconcile(t, "web")
	require.Len(t, tl.Status.Changes, 1, "the pull request is recorded although the spec was edited")
	assert.Equal(t, "web", tl.Status.Changes[0].Target.Name)
	assert.Equal(t, int64(1), tl.Status.ObservedGeneration)
	assert.True(t, tl.TargetChanged())
	assert.Equal(t, "worker", tl.Spec.Target.Name, "the edit is not undone")

	_, tl = fx.reconcile(t, "web")
	assert.Equal(t, "worker", tl.Status.ObservedTarget.Name)
	assert.Equal(t, 1, fx.git.Commits())
}

func TestRecreatedTailoring_DoesNotReuseThePullRequestOfAnotherTarget(t *testing.T) {
	fx := newRetargetFixture(t)
	commits := fx.git.Commits()
	require.NoError(t, fx.client.Delete(fx.ctx, mmTailoring("web")))
	require.NoError(t, fx.client.Create(fx.ctx, mmTailoring("web", toWorker)))

	_, tl := fx.reconcile(t, "web")
	assert.Equal(t, ReasonOtherTargetPullRequest, reason(tl, ConditionTypeReady))
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, "pull request #1 changes `Deployment/web` in namespace `apps`")
	assert.Equal(t, commits, fx.git.Commits())
}

func TestVerification_OfAnEarlierTarget(t *testing.T) {
	f := newVerification(t)
	f.merge()
	retarget := func(name string) {
		tl := &autoscalingv1alpha1.Tailoring{}
		require.NoError(t, f.client.Get(f.ctx, client.ObjectKey{Namespace: mmTailoringNS, Name: "web"}, tl))
		tl.Spec.Target.Name = name
		tl.Generation++
		require.NoError(t, f.client.Update(f.ctx, tl))
	}

	// The new target happens to have the values that were written.
	retarget("worker")
	f.rollOut()
	c, _ := f.after(time.Hour)
	assert.Equal(t, autoscalingv1alpha1.VerificationAwaitingRollout, c.Verification.Phase, "it is not taken for the changed one")
	assert.Equal(t, "The Tailoring no longer targets Deployment apps/web, so the change is not checked.", c.Verification.Message)

	retarget("web")
	c, _ = f.after(time.Hour)
	assert.Equal(t, autoscalingv1alpha1.VerificationObserving, c.Verification.Phase, "changed back in time")

	retarget("worker")
	f.signals(map[string]float64{"throttled_percent": 90, "cpu_limit": 1, "restarts": 5})
	c, _ = f.after(7 * time.Hour)
	assert.Equal(t, autoscalingv1alpha1.VerificationObserving, c.Verification.Phase, "signals of the new target do not count")
	c, _ = f.after(30 * 24 * time.Hour)
	assert.Equal(t, autoscalingv1alpha1.VerificationInconclusive, c.Verification.Phase)
}
