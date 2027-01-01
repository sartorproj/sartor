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
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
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
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/service"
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
	assert.Equal(t, ReasonWriteBackFailed, reason(helm, ConditionTypeReady), "a Helm values path holds one container")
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
	fx.backend.set(func(b *metricsBackend) {
		b.cpuUsage, b.memUsage = 0.1, 200*mi
		b.snapshots[mmTailoringNS] = cpuLimit(agreeing())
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
	assert.Contains(t, ready.Message, "Pull request #1 was updated, because the workload needs more now: it raises the memory limit of container app from 512Mi to 1Gi")
	assert.Contains(t, ready.Message, "because the container was OOM-killed")
	assert.True(t, before.Status.LastPRUpdateTime.Equal(tl.Status.LastPRUpdateTime), "the cooldown is not started again")

	file, _ := fx.git.File("sartor/apps/web", mmPath)
	assert.Contains(t, file, "memory: 1Gi")
	require.Len(t, tl.Status.Changes, 1)
	now, was := tl.Status.Changes[0].Written[0], before.Status.Changes[0].Written[0]
	assert.Equal(t, "1Gi", now.Limits.Memory.String())
	assert.Equal(t, was.Requests.CPU.String(), now.Requests.CPU.String(), "the container was not throttled")
	assert.Equal(t, before.Status.Changes[0].Before, tl.Status.Changes[0].Before)
	assert.Contains(t, fx.git.Body(1), "**Raised, because the workload needs more now")
	assert.Contains(t, fx.git.Body(1), "| Memory | 1Gi | 1Gi | 0.0% |")

	calls := len(fx.git.Calls)
	fx.now = fx.now.Add(7 * time.Hour)
	_, tl = fx.reconcile(t, "web")
	assert.Equal(t, "CooldownActive", reason(tl, ConditionTypeReady))
	assert.Empty(t, notCompared(fx.git.Calls[calls:]), "the change record shows there is nothing left to correct")
}

// notCompared returns the calls that do more than read the base branch.
func notCompared(calls []string) []string {
	return slices.DeleteFunc(slices.Clone(calls), func(c string) bool { return c == "GetFileContent main:"+mmPath })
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
		assert.Contains(t, condition(tl, ConditionTypeReady).Message, "Check pull request #1 before merging it: it sets the memory limit of container app to 300Mi, but 1Gi is recommended, because the container was OOM-killed")
	})

	t.Run("Git fails", func(t *testing.T) {
		fx := shrinkThenRunShort(t, oomSignals)
		fx.reconciler.NewGitProvider = func(provider.Config) (provider.Provider, error) {
			return nil, errors.New("bad credentials")
		}
		_, tl := fx.reconcile(t, "web")
		ready := condition(tl, ConditionTypeReady)
		assert.Equal(t, metav1.ConditionFalse, ready.Status)
		assert.Equal(t, ReasonWriteBackFailed, ready.Reason)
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
			assert.Empty(t, notCompared(fx.git.Calls[calls:]))
		})
	}
}

// openTooLow opens a pull request that halves the memory request of now, in Mi, and
// lets the workload use more then. The next analysis is during the cooldown.
func openTooLow(t *testing.T, now int, usage float64) *mmFixture {
	t.Helper()
	fx := newMetricsModeFixture(t, mmTailoring("web"))
	manifest := strings.Replace(mmManifest, "memory: 512Mi\n            limits:\n              memory: 1Gi", fmt.Sprintf("memory: %dMi", now), 1)
	require.NotContains(t, manifest, "limits:")
	fx.git.SetFile("main", mmPath, manifest)
	fx.backend.set(func(b *metricsBackend) {
		b.cpuUsage, b.memUsage = 0.2, 60*mi
		b.snapshots[mmTailoringNS] = workloadSnapshot{pods: 3, cpu: 0.25, memory: float64(now) * mi}
	})
	_, tl := fx.reconcile(t, "web")
	require.Len(t, fx.git.PullRequests(), 1, "%+v", tl.Status.Conditions)
	require.Contains(t, fx.openFile(), fmt.Sprintf("memory: %dMi", now/2))
	fx.backend.set(func(b *metricsBackend) { b.memUsage = usage * mi })
	fx.now = fx.now.Add(7 * time.Hour)
	return fx
}

func (fx *mmFixture) openFile() string {
	content, _ := fx.git.File(mmBranch, mmPath)
	return content
}

func TestReconcile_RaisesTheOpenPullRequest(t *testing.T) {
	for name, tt := range map[string]struct {
		// now is the live request in Mi, 256 by default.
		now          int
		usage        float64
		cooldownOver bool
		want         string
		// worthIt is whether the pull request still changes something by 20% or more.
		worthIt bool
	}{
		"during the cooldown":                {usage: 180, want: "234Mi"},
		"below the threshold":                {usage: 180, cooldownOver: true, want: "234Mi"},
		"as much as now":                     {now: 260, usage: 200, cooldownOver: true, want: "260Mi"},
		"as much as now, in the cooldown":    {now: 260, usage: 200, want: "260Mi"},
		"a little more than now":             {usage: 210, cooldownOver: true, want: "273Mi"},
		"far more than now, in the cooldown": {usage: 280, want: "364Mi", worthIt: true},
		"as far as one change goes":          {usage: 600, want: "384Mi", worthIt: true},
	} {
		t.Run(name, func(t *testing.T) {
			now := cmp.Or(tt.now, 256)
			fx, was := openTooLow(t, now, tt.usage), fmt.Sprintf("%dMi", now/2)
			before := fx.openFile()
			if tt.cooldownOver {
				fx.editStatus(t, func(s *autoscalingv1alpha1.TailoringStatus) { s.LastPRUpdateTime = nil })
			}
			var started *metav1.Time
			fx.editStatus(t, func(s *autoscalingv1alpha1.TailoringStatus) { started = s.LastPRUpdateTime })

			_, tl := fx.reconcile(t, "web")
			assert.Equal(t, strings.Replace(before, "memory: "+was, "memory: "+tt.want, 1), fx.openFile(), "nothing else changes")
			assert.Equal(t, tt.want, tl.Status.Changes[0].Written[0].Requests.Memory.String())
			assert.True(t, started.Equal(tl.Status.LastPRUpdateTime), "the cooldown is not started again")
			ready := condition(tl, ConditionTypeReady)
			assert.Equal(t, map[bool]string{true: "BelowThreshold", false: "CooldownActive"}[tt.cooldownOver], ready.Reason)
			assert.Contains(t, ready.Message, "it raises the memory request of container app from "+was+" to "+tt.want)
			assert.Contains(t, fx.git.Body(1), "the memory request of container app from "+was+" to "+tt.want)
			assert.Contains(t, fx.git.Body(1), fmt.Sprintf("| Memory | %dMi | %s |", now, tt.want))
			assert.Equal(t, !tt.worthIt, strings.Contains(fx.git.Body(1), "still changes is less than 20%, so it can be closed"))
			assert.Equal(t, !tt.worthIt, strings.Contains(ready.Message, "so it can be closed"))

			commits, calls := fx.git.Commits(), len(fx.git.Calls)
			for range 2 {
				fx.now = fx.now.Add(7 * time.Hour)
				fx.reconcile(t, "web")
			}
			assert.Equal(t, commits, fx.git.Commits())
			assert.Empty(t, notCompared(fx.git.Calls[calls:]), "the pull request isn't even read")
			require.Len(t, fx.git.PullRequests(), 1)
			assert.Equal(t, "open", fx.git.PullRequests()[0].State)
		})
	}
}

// TestReconcile_RaisesOnlyWhatIsClearlyTooLow: each commit is a notification, and the
// usage moves by some percent all the time.
func TestReconcile_RaisesOnlyWhatIsClearlyTooLow(t *testing.T) {
	fx := openTooLow(t, 256, 180)
	fx.reconcile(t, "web")
	commits := fx.git.Commits()
	for _, usage := range []float64{185, 175, 192, 180, 197} {
		fx.backend.set(func(b *metricsBackend) { b.memUsage = usage * mi })
		fx.now = fx.now.Add(7 * time.Hour)
		fx.reconcile(t, "web")
	}
	assert.Equal(t, commits, fx.git.Commits())
	assert.Contains(t, fx.openFile(), "memory: 234Mi")
	fx.backend.set(func(b *metricsBackend) { b.memUsage = 200 * mi })
	fx.now = fx.now.Add(7 * time.Hour)
	fx.reconcile(t, "web")
	assert.Equal(t, commits+1, fx.git.Commits())
	assert.Contains(t, fx.openFile(), "memory: 260Mi", "more than 10% above 234Mi")
}

func TestReconcile_KeepsWhatAPersonSet(t *testing.T) {
	fx := openTooLow(t, 256, 180)
	edited := strings.Replace(fx.openFile(), "memory: 128Mi", "memory: 150Mi", 1)
	fx.git.SetFile(mmBranch, mmPath, edited)
	commits := fx.git.Commits()
	for range 2 {
		_, tl := fx.reconcile(t, "web")
		assert.Equal(t, commits, fx.git.Commits())
		assert.Equal(t, edited, fx.openFile())
		assert.Contains(t, condition(tl, ConditionTypeReady).Message, "Check pull request #1 before merging it: it sets the memory request of container app to 150Mi, "+
			"but 234Mi is recommended. Somebody else changed this, so Sartor left it as it is")
		assert.Contains(t, service.PullRequestOf(tl).Warning, "it sets the memory request of container app to 150Mi, but 234Mi is recommended")
		fx.now = fx.now.Add(7 * time.Hour)
	}

	fx.git.SetFile(mmBranch, mmPath, strings.Replace(edited, "memory: 150Mi", "memory: 240Mi", 1))
	_, tl := fx.reconcile(t, "web")
	assert.Empty(t, service.PullRequestOf(tl).Warning)
}

// TestReconcile_RaisedButNotSaved loses the status after the commit, as when the
// process is killed.
func TestReconcile_RaisedButNotSaved(t *testing.T) {
	fx := openTooLow(t, 256, 180)
	var before autoscalingv1alpha1.TailoringStatus
	fx.editStatus(t, func(s *autoscalingv1alpha1.TailoringStatus) { before = *s.DeepCopy() })
	fx.reconcile(t, "web")
	require.Contains(t, fx.openFile(), "memory: 234Mi")
	commits := fx.git.Commits()
	fx.editStatus(t, func(s *autoscalingv1alpha1.TailoringStatus) { *s = before })
	_, tl := fx.reconcile(t, "web")
	assert.Equal(t, commits, fx.git.Commits())
	assert.Equal(t, "234Mi", tl.Status.Changes[0].Written[0].Requests.Memory.String())
	assert.NotContains(t, condition(tl, ConditionTypeReady).Message, "Somebody else")

	fx.now = fx.now.Add(7 * time.Hour)
	fx.backend.set(func(b *metricsBackend) { b.memUsage = 250 * mi })
	fx.reconcile(t, "web")
	assert.Contains(t, fx.openFile(), "memory: 325Mi", "it still counts as written by Sartor")
}

func TestReconcile_DoesNotRaiseTheOpenPullRequest(t *testing.T) {
	for name, change := range map[string]func(*mmFixture){
		"paused": func(fx *mmFixture) { fx.edit(t, func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Paused = true }) },
		"ignored": func(fx *mmFixture) {
			fx.editStatus(t, func(s *autoscalingv1alpha1.TailoringStatus) { s.Ignored = true })
		},
		"write-back off": func(fx *mmFixture) { fx.reconciler.EnableGitWriteBack = false },
		"excluded": func(fx *mmFixture) {
			fx.edit(t, func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.ExcludeContainers = []string{"app"} })
		},
		"high enough": func(fx *mmFixture) { fx.backend.set(func(b *metricsBackend) { b.memUsage = 98 * mi }) },
	} {
		t.Run(name, func(t *testing.T) {
			fx := openTooLow(t, 256, 180)
			change(fx)
			calls := len(fx.git.Calls)
			fx.reconcile(t, "web")
			assert.Empty(t, notCompared(fx.git.Calls[calls:]))
		})
	}
}

// One failed query doesn't tell that the workload needs more, so what the open pull
// request writes must not change and then change back.
func TestReconcile_LeavesTheOpenPullRequestWhenOOMKillsAreUnread(t *testing.T) {
	quiet := map[string]float64{"restarts": 0, "termination_reasons": 900, "throttled_percent": 0, "cpu_limit": 1}
	possible := map[string]float64{"oom_possible": 1, "restarts": 1, "termination_reasons": 900, "throttled_percent": 0, "cpu_limit": 1}
	for name, tt := range map[string]struct {
		signals map[string]float64
		failing string
	}{
		"nothing is known":   {quiet, "sartor_signal"},
		"a kill is possible": {possible, `"oom_kills"`},
	} {
		for when, cooldown := range map[string]bool{"during the cooldown": true, "after the cooldown": false} {
			t.Run(name+" "+when, func(t *testing.T) {
				fx := shrinkThenRunShort(t, tt.signals)
				tl := &autoscalingv1alpha1.Tailoring{}
				require.NoError(t, fx.client.Get(fx.ctx, types.NamespacedName{Namespace: mmTailoringNS, Name: "web"}, tl))
				if !cooldown {
					tl.Status.LastPRUpdateTime = nil
					require.NoError(t, fx.client.Status().Update(fx.ctx, tl))
				}
				commits, file, changes := fx.git.Commits(), fx.openFile(), tl.Status.Changes
				fx.backend.set(func(b *metricsBackend) { b.failing = tt.failing })
				_, tl = fx.reconcile(t, "web")
				require.Equal(t, "1Gi", tl.Status.LastAnalysis.Containers[0].Recommended.Limits.Memory.String(), "the memory isn't lowered")
				assert.Equal(t, file, fx.openFile())
				assert.Equal(t, commits, fx.git.Commits())
				assert.Equal(t, changes[0].Written, tl.Status.Changes[0].Written)
				assert.Equal(t, ReasonSignalsUnavailable, reason(tl, ConditionTypeReady))

				fx.backend.set(func(b *metricsBackend) { b.failing, b.safety = "", safetySamples(quiet) })
				fx.now = fx.now.Add(7 * time.Hour)
				_, tl = fx.reconcile(t, "web")
				assert.Equal(t, file, fx.openFile())
				assert.Equal(t, commits, fx.git.Commits())
				assert.Equal(t, changes[0].Written, tl.Status.Changes[0].Written)
			})
		}
	}

	t.Run("a known kill is corrected", func(t *testing.T) {
		fx := shrinkThenRunShort(t, oomSignals)
		fx.backend.set(func(b *metricsBackend) { b.failing = `"oom_memory"` })
		_, tl := fx.reconcile(t, "web")
		assert.Contains(t, fx.openFile(), "memory: 1Gi")
		assert.Equal(t, "CooldownActive", reason(tl, ConditionTypeReady))
	})
}
