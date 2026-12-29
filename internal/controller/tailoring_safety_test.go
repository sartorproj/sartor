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
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// guarded adds a guard for container api to the last analysis.
func guarded(tl *autoscalingv1alpha1.Tailoring, kind autoscalingv1alpha1.GuardKind) {
	tl.Status.LastAnalysis.Explanation = &autoscalingv1alpha1.RecommendationExplanation{
		Containers: []autoscalingv1alpha1.ContainerExplanation{{Name: "api", Guards: []autoscalingv1alpha1.AppliedGuard{{Guard: kind}}}},
	}
}

func TestWriteBack_SkipsContainersThatRanShort(t *testing.T) {
	ctx := context.Background()
	atelier := wbAtelier("http://unused", wbControllerNS)
	atelier.Spec.SafetyRails = &autoscalingv1alpha1.SafetyRailsConfig{MaxCPU: q("80m")}
	f := newWBFixture(t, true, atelier)
	tl := wbTailoring("100m")
	guarded(tl, autoscalingv1alpha1.GuardCPUThrottling)
	tl.Status.PRNumber, tl.Status.PRState = 7, autoscalingv1alpha1.PRStateOpen

	f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
	assert.Zero(t, f.git.Commits(), "no open pull request on the branch: nothing to correct")
	ready := meta.FindStatusCondition(tl.Status.Conditions, ConditionTypeReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, ReasonWriteBackSkipped, ready.Reason)
	assert.Equal(t, "Recommendations calculated, but container api was not written: a safety rail or LimitRange would lower the cpu request "+
		"from 100m to 80m, but the container was throttled", ready.Message)

	// The same rail lowers a container that did not run short.
	guarded(tl, autoscalingv1alpha1.GuardOOMHistory)
	f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
	content, _ := f.git.File("sartor/payments/api", wbValuesPath)
	assert.Contains(t, content, "cpu: 80m")
}

func TestWriteBack_WritesTheOtherContainers(t *testing.T) {
	atelier := wbAtelier("http://unused", wbControllerNS)
	atelier.Spec.SafetyRails = &autoscalingv1alpha1.SafetyRailsConfig{MaxMemory: q("256Mi")}
	f := newWBFixture(t, true, atelier)
	tl, live := wbTailoring("130m"), wbLive()
	live["sidecar"] = autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("512Mi")}}
	tl.Status.LastAnalysis.Containers = append(tl.Status.LastAnalysis.Containers, autoscalingv1alpha1.ContainerRecommendation{
		Name: "sidecar", Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("512Mi")}},
	})
	guarded(tl, autoscalingv1alpha1.GuardOOMHistory)
	tl.Status.LastAnalysis.Explanation.Containers[0].Name = "sidecar"

	helm := tl.DeepCopy()
	f.reconciler.reconcileGitOps(context.Background(), helm, atelier, live, logr.Discard())
	assert.Equal(t, reasonWriteBackFailed, reason(helm, ConditionTypeReady), "a Helm values path holds one container")
	assert.Empty(t, f.git.PullRequests())

	const path = "apps/api/deployment.yaml"
	const manifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
        - name: api
          resources:
            requests:
              cpu: 100m
        - name: sidecar
          resources:
            requests:
              memory: 512Mi
`
	f.git.SetFile("main", path, manifest)
	tl.Spec.WriteBack = autoscalingv1alpha1.WriteBackConfig{Repository: "acme/gitops", Path: path, Type: autoscalingv1alpha1.WriteBackTypeRaw}
	f.reconciler.reconcileGitOps(context.Background(), tl, atelier, live, logr.Discard())
	content, _ := f.git.File("sartor/payments/api", path)
	assert.Equal(t, strings.Replace(manifest, "cpu: 100m", "cpu: 130m", 1), content)
	require.Len(t, f.git.PullRequests(), 1)
	assert.Contains(t, f.git.Body(1), "**Not changed:**\n\n- `sidecar`: a safety rail or LimitRange would lower the memory request from 512Mi to 256Mi, but the container was OOM-killed\n")
	ready := meta.FindStatusCondition(tl.Status.Conditions, ConditionTypeReady)
	require.NotNil(t, ready)
	assert.Equal(t, "Ready", ready.Reason)
	assert.Contains(t, ready.Message, "container sidecar was not written")
	require.Len(t, tl.Status.Changes, 1)
	for _, w := range tl.Status.Changes[0].Written {
		assert.NotEqual(t, "sidecar", w.Name, "the change record holds only written containers")
	}
}

func TestSetProvisioning(t *testing.T) {
	yes, no := true, false
	for under, want := range map[*bool]metav1.ConditionStatus{nil: metav1.ConditionUnknown, &no: metav1.ConditionFalse, &yes: metav1.ConditionTrue} {
		tl := &autoscalingv1alpha1.Tailoring{}
		(&TailoringReconciler{}).setProvisioning(tl, analysis.Provisioning{
			State: autoscalingv1alpha1.ProvisioningOver, Under: under, Reason: "Example", Message: "example",
		})
		assert.Equal(t, autoscalingv1alpha1.ProvisioningOver, tl.Status.Provisioning)
		c := meta.FindStatusCondition(tl.Status.Conditions, ConditionTypeUnderProvisioned)
		require.NotNil(t, c)
		assert.Equal(t, want, c.Status)
	}
}

// TestReconcile_WritesOnlyAHigherLimit: the requests of a throttled container
// already fit, so only its cpu limit is worth a pull request. Once the higher
// limit is live, the same throttling does not raise it again.
func TestReconcile_WritesOnlyAHigherLimit(t *testing.T) {
	fx := newMetricsModeFixture(t, mmTailoring("web"))
	snapshot := func(cpuLimit float64) workloadSnapshot {
		snap := workloadSnapshot{pods: 3, cpu: 0.25, memory: 512 * mi, memLimit: 512 * mi}
		for _, agg := range []string{"max", "min", "count"} {
			v := cpuLimit
			if agg == "count" {
				v = 3
			}
			snap.extra = append(snap.extra, promSample{value: v, labels: map[string]string{
				"sartor_source": "limits", "sartor_agg": agg, "container": "app", "resource": "cpu",
			}})
		}
		return snap
	}
	fx.backend.set(func(b *metricsBackend) {
		b.cpuUsage, b.memUsage = 0.2, 420*mi
		b.snapshots[mmTailoringNS] = snapshot(0.3)
	})
	fx.git.SetFile("main", mmPath, strings.Replace(mmManifest, "memory: 1Gi", "cpu: 300m\n              memory: 512Mi", 1))

	_, tl := fx.reconcile(t, "web")
	assert.Equal(t, "BelowThreshold", reason(tl, ConditionTypeReady))
	assert.Empty(t, fx.git.PullRequests())

	fx.now = fx.now.Add(7 * time.Hour)
	fx.backend.set(func(b *metricsBackend) {
		b.safety = safetySamples(map[string]float64{"throttled_percent": 60, "cpu_limit": 0.3, "restarts": 0})
	})
	_, tl = fx.reconcile(t, "web")
	assert.Equal(t, "CPUThrottled", reason(tl, ConditionTypeUnderProvisioned))
	require.Len(t, fx.git.PullRequests(), 1)
	file, _ := fx.git.File("sartor/apps/web", mmPath)
	assert.Contains(t, file, "cpu: 250m")
	assert.Contains(t, file, "cpu: 450m", "150% of the limit it was throttled at")

	fx.backend.set(func(b *metricsBackend) { b.snapshots[mmTailoringNS] = snapshot(0.45) })
	tl.Status.LastPRUpdateTime = nil // the cooldown is over
	require.NoError(t, fx.client.Status().Update(fx.ctx, tl))
	fx.now = fx.now.Add(7 * time.Hour)
	_, tl = fx.reconcile(t, "web")
	assert.Equal(t, "BelowThreshold", reason(tl, ConditionTypeReady))
	assert.Equal(t, "450m", tl.Status.LastAnalysis.Containers[0].Recommended.Limits.CPU.String())
}

// shrinkThenRunShort opens a pull request that lowers the cpu request and the
// memory limit of container app, and has the next analysis see what signals report.
func shrinkThenRunShort(t *testing.T, signals map[string]float64) *mmFixture {
	t.Helper()
	fx := newMetricsModeFixture(t, mmTailoring("web"))
	snap := agreeing()
	for agg, v := range map[string]float64{"max": 1, "min": 1, "count": 3} {
		snap.extra = append(snap.extra, promSample{value: v, labels: map[string]string{
			"sartor_source": "limits", "sartor_agg": agg, "container": "app", "resource": "cpu",
		}})
	}
	fx.backend.set(func(b *metricsBackend) {
		b.cpuUsage, b.memUsage = 0.1, 200*mi
		b.snapshots[mmTailoringNS] = snap
	})
	_, tl := fx.reconcile(t, "web")
	require.Len(t, fx.git.PullRequests(), 1)
	require.Len(t, tl.Status.Changes, 1)
	written := tl.Status.Changes[0].Written[0]
	require.Negative(t, written.Requests.CPU.Cmp(*q("250m")))
	require.Negative(t, written.Limits.Memory.Cmp(*q("1Gi")))
	assert.Contains(t, fx.git.Body(1), "| Memory | 1Gi | 512Mi | -50.0% |", "the pull request shows the shrinking limit")
	fx.backend.set(func(b *metricsBackend) { b.safety = safetySamples(signals) })
	fx.now = fx.now.Add(7 * time.Hour)
	return fx
}

var (
	oomSignals      = map[string]float64{"oom_kills": 2, "restarts": 2, "termination_reasons": 900, "throttled_percent": 0, "cpu_limit": 1}
	throttleSignals = map[string]float64{"throttled_percent": 60, "cpu_limit": 0.3, "restarts": 0}
)

func TestReconcile_CorrectsTheOpenPullRequestDuringTheCooldown(t *testing.T) {
	fx := shrinkThenRunShort(t, oomSignals)
	before := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, fx.client.Get(fx.ctx, types.NamespacedName{Namespace: mmTailoringNS, Name: "web"}, before))

	_, tl := fx.reconcile(t, "web")
	ready := condition(tl, ConditionTypeReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, "CooldownActive", ready.Reason)
	assert.Contains(t, ready.Message, "Pull request #1 was corrected: it no longer lowers the memory limit of container app from 1Gi to 512Mi")
	assert.Contains(t, ready.Message, "because the container was OOM-killed")
	assert.True(t, before.Status.LastPRUpdateTime.Equal(tl.Status.LastPRUpdateTime), "the cooldown is not started again")

	file, _ := fx.git.File("sartor/apps/web", mmPath)
	assert.Contains(t, file, "memory: 1Gi")
	require.Len(t, tl.Status.Changes, 1)
	now, was := tl.Status.Changes[0].Written[0], before.Status.Changes[0].Written[0]
	assert.Equal(t, "1Gi", now.Limits.Memory.String())
	assert.Equal(t, was.Requests.CPU.String(), now.Requests.CPU.String(), "the container was not throttled")
	assert.Equal(t, before.Status.Changes[0].Before, tl.Status.Changes[0].Before)
	assert.Contains(t, fx.git.Body(1), "no longer lowers")
	assert.Contains(t, fx.git.Body(1), "| Memory | 1Gi | 1Gi | 0.0% |")

	calls := len(fx.git.Calls)
	fx.now = fx.now.Add(7 * time.Hour)
	_, tl = fx.reconcile(t, "web")
	assert.Equal(t, "CooldownActive", reason(tl, ConditionTypeReady))
	assert.Len(t, fx.git.Calls, calls, "the change record shows there is nothing left to correct")
}

func TestReconcile_CorrectsTheOpenPullRequestBelowTheThreshold(t *testing.T) {
	fx := shrinkThenRunShort(t, throttleSignals)
	fx.backend.set(func(b *metricsBackend) { b.memUsage = 420 * mi })
	tl := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, fx.client.Get(fx.ctx, types.NamespacedName{Namespace: mmTailoringNS, Name: "web"}, tl))
	tl.Status.LastPRUpdateTime = nil // the cooldown is over
	require.NoError(t, fx.client.Status().Update(fx.ctx, tl))

	_, tl = fx.reconcile(t, "web")
	ready := condition(tl, ConditionTypeReady)
	require.NotNil(t, ready)
	assert.Equal(t, "BelowThreshold", ready.Reason, ready.Message)
	assert.Contains(t, ready.Message, "Pull request #1 was corrected: it no longer lowers the cpu request")
	assert.Nil(t, tl.Status.LastPRUpdateTime)
	file, _ := fx.git.File("sartor/apps/web", mmPath)
	assert.Contains(t, file, "cpu: 250m")
}

func TestReconcile_ReportsAnOpenPullRequestItCannotCorrect(t *testing.T) {
	t.Run("someone else changed the value", func(t *testing.T) {
		fx := shrinkThenRunShort(t, oomSignals)
		file, _ := fx.git.File("sartor/apps/web", mmPath)
		edited := regexp.MustCompile(`memory: \S+`).ReplaceAllString(file, "memory: 300Mi")
		fx.git.SetFile("sartor/apps/web", mmPath, edited)
		commits := fx.git.Commits()
		_, tl := fx.reconcile(t, "web")
		assert.Equal(t, commits, fx.git.Commits())
		after, _ := fx.git.File("sartor/apps/web", mmPath)
		assert.Equal(t, edited, after)
		assert.Contains(t, condition(tl, ConditionTypeReady).Message, "Check pull request #1 before merging it: it lowers the memory")
	})

	t.Run("Git fails", func(t *testing.T) {
		fx := shrinkThenRunShort(t, oomSignals)
		fx.reconciler.NewGitProvider = func(provider.Config) (provider.Provider, error) {
			return nil, errors.New("bad credentials")
		}
		_, tl := fx.reconcile(t, "web")
		ready := condition(tl, ConditionTypeReady)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, reasonWriteBackFailed, ready.Reason)
		assert.Contains(t, ready.Message, "Check pull request #1 before merging it")
	})
}

func TestReconcile_LeavesTheOpenPullRequestAlone(t *testing.T) {
	for name, change := range map[string]func(*mmFixture, *autoscalingv1alpha1.Tailoring){
		"paused":  func(_ *mmFixture, tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Paused = true },
		"ignored": func(_ *mmFixture, tl *autoscalingv1alpha1.Tailoring) { tl.Status.Ignored = true },
		"merged": func(_ *mmFixture, tl *autoscalingv1alpha1.Tailoring) {
			tl.Status.PRState = autoscalingv1alpha1.PRStateMerged
		},
		"write-back off": func(fx *mmFixture, _ *autoscalingv1alpha1.Tailoring) { fx.reconciler.EnableGitWriteBack = false },
		"not short": func(fx *mmFixture, _ *autoscalingv1alpha1.Tailoring) {
			fx.backend.set(func(b *metricsBackend) { b.safety = nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := shrinkThenRunShort(t, oomSignals)
			tl := &autoscalingv1alpha1.Tailoring{}
			require.NoError(t, fx.client.Get(fx.ctx, types.NamespacedName{Namespace: mmTailoringNS, Name: "web"}, tl))
			change(fx, tl)
			status := tl.Status.DeepCopy()
			require.NoError(t, fx.client.Update(fx.ctx, tl))
			tl.Status = *status
			require.NoError(t, fx.client.Status().Update(fx.ctx, tl))
			calls := len(fx.git.Calls)
			fx.reconcile(t, "web")
			assert.Len(t, fx.git.Calls, calls)
		})
	}
}
