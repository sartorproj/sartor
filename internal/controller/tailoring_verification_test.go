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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
)

// steadySignals report no OOM kills and 2% throttling.
var steadySignals = map[string]float64{"throttled_percent": 2, "cpu_limit": 1, "restarts": 0}

// verification follows pull request #1 of Tailoring web, which lowers the cpu
// request and the memory of container app.
type verification struct {
	*mmFixture
	t       *testing.T
	written autoscalingv1alpha1.ContainerResourcesRecord
}

func newVerification(t *testing.T) *verification {
	t.Helper()
	fx := newMetricsModeFixture(t, mmTailoring("web"))
	f := &verification{mmFixture: fx, t: t}
	f.live(0.25, 512*mi, 1024*mi)
	fx.backend.set(func(b *metricsBackend) { b.cpuUsage, b.memUsage = 0.1, 200*mi })
	f.signals(steadySignals)
	_, tl := fx.reconcile(t, "web")
	require.Len(t, tl.Status.Changes, 1)
	f.written = tl.Status.Changes[0].Written[0]
	require.Negative(t, f.written.Requests.CPU.Cmp(*q("250m")))
	return f
}

func (f *verification) signals(signals map[string]float64) {
	f.backend.set(func(b *metricsBackend) { b.safety = safetySamples(signals) })
}

func (f *verification) live(cpu, memory, memoryLimit float64) {
	snap := workloadSnapshot{pods: 3, cpu: cpu, memory: memory, memLimit: memoryLimit}
	for agg, v := range map[string]float64{"max": 1, "min": 1, "count": 3} {
		snap.extra = append(snap.extra, promSample{value: v, labels: map[string]string{
			"sartor_source": "limits", "sartor_agg": agg, "container": "app", "resource": "cpu",
		}})
	}
	f.backend.set(func(b *metricsBackend) { b.snapshots[mmTailoringNS] = snap })
}

func (f *verification) rollOut() {
	f.live(f.written.Requests.CPU.AsApproximateFloat64(), f.written.Requests.Memory.AsApproximateFloat64(), f.written.Limits.Memory.AsApproximateFloat64())
}

func (f *verification) update(mutate func(*autoscalingv1alpha1.Tailoring)) {
	f.t.Helper()
	tl := &autoscalingv1alpha1.Tailoring{}
	require.NoError(f.t, f.client.Get(f.ctx, types.NamespacedName{Namespace: mmTailoringNS, Name: "web"}, tl))
	mutate(tl)
	require.NoError(f.t, f.client.Status().Update(f.ctx, tl))
}

func (f *verification) merge() {
	f.t.Helper()
	f.now = f.now.Add(time.Hour)
	mergedAt := f.now
	f.update(func(tl *autoscalingv1alpha1.Tailoring) {
		recordPullRequestState(&tl.Status, &provider.PullRequest{
			Number: 1, URL: tl.Status.PRUrl, State: provider.StateMerged, MergedAt: &mergedAt,
		}, "github")
	})
}

// after analyzes again when d has passed.
func (f *verification) after(d time.Duration) (*autoscalingv1alpha1.ChangeRecord, *metav1.Condition) {
	f.t.Helper()
	f.now = f.now.Add(d)
	_, tl := f.reconcile(f.t, "web")
	require.Len(f.t, tl.Status.Changes, 1)
	c, cond := &tl.Status.Changes[0], condition(tl, ConditionTypeSavingsVerified)
	require.NotNil(f.t, c.Verification)
	require.NotNil(f.t, cond)
	assert.Equal(f.t, string(c.Verification.Phase), cond.Reason)
	assert.Equal(f.t, "Pull request #1: "+c.Verification.Message, cond.Message)
	return c, cond
}

func TestVerifyChanges_Verified(t *testing.T) {
	f := newVerification(t)
	_, tl := f.reconcile(t, "web")
	assert.Nil(t, condition(tl, ConditionTypeSavingsVerified), "nothing is merged")
	opened := tl.Status.Changes[0]
	require.Len(t, opened.Baseline, 1)
	assert.Equal(t, ptr.To[int32](2), opened.Baseline[0].CPUThrottledPercent)
	assert.Equal(t, 7*24*time.Hour, opened.BaselineWindow.Duration)

	f.merge()
	c, cond := f.after(7 * time.Hour)
	assert.Equal(t, autoscalingv1alpha1.VerificationAwaitingRollout, c.Verification.Phase)
	assert.Contains(t, c.Verification.Message, "Waiting for the rollout: container app has a cpu request of 250m, but ")
	assert.Equal(t, metav1.ConditionUnknown, cond.Status)
	assert.Nil(t, c.RolledOutAt)

	f.rollOut()
	c, cond = f.after(7 * time.Hour)
	assert.Equal(t, autoscalingv1alpha1.VerificationObserving, c.Verification.Phase)
	assert.Equal(t, metav1.ConditionUnknown, cond.Status)
	require.NotNil(t, c.RolledOutAt)
	assert.True(t, c.RolledOutAt.Time.Equal(f.now))
	assert.True(t, c.Verification.ObserveUntil.Time.Equal(f.now.Add(72*time.Hour)))
	rolledOutAt := *c.RolledOutAt

	// Throttling counts over the whole observation only.
	f.signals(map[string]float64{"throttled_percent": 40, "cpu_limit": 1, "restarts": 0})
	c, _ = f.after(7 * time.Hour)
	assert.Equal(t, autoscalingv1alpha1.VerificationObserving, c.Verification.Phase)
	assert.Equal(t, ptr.To[int32](40), c.Verification.After[0].CPUThrottledPercent)

	f.signals(steadySignals)
	c, cond = f.after(65 * time.Hour)
	assert.Equal(t, autoscalingv1alpha1.VerificationVerified, c.Verification.Phase)
	assert.Equal(t, "No OOM kills and no added cpu throttling in the 3 days after the rollout.", c.Verification.Message)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.True(t, c.RolledOutAt.Equal(&rolledOutAt))
	checkedAt := c.Verification.CheckedAt

	// The result is final.
	f.signals(oomSignals)
	c, _ = f.after(7 * time.Hour)
	assert.Equal(t, autoscalingv1alpha1.VerificationVerified, c.Verification.Phase)
	assert.True(t, c.Verification.CheckedAt.Equal(checkedAt))
}

func TestVerifyChanges_Regressed(t *testing.T) {
	observing := func(t *testing.T) *verification {
		f := newVerification(t)
		f.merge()
		f.rollOut()
		c, _ := f.after(7 * time.Hour)
		require.Equal(t, autoscalingv1alpha1.VerificationObserving, c.Verification.Phase)
		return f
	}
	t.Run("OOM kill", func(t *testing.T) {
		f := observing(t)
		f.signals(oomSignals)
		c, cond := f.after(7 * time.Hour)
		assert.Equal(t, autoscalingv1alpha1.VerificationRegressed, c.Verification.Phase)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, "Container app was OOM-killed 2 times in the 7 hours after the rollout and not at all in the 7 days before the change.", c.Verification.Message)
	})
	t.Run("throttling", func(t *testing.T) {
		f := observing(t)
		f.signals(map[string]float64{"throttled_percent": 40, "cpu_limit": 1, "restarts": 0})
		c, cond := f.after(73 * time.Hour)
		assert.Equal(t, autoscalingv1alpha1.VerificationRegressed, c.Verification.Phase)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Contains(t, c.Verification.Message, "throttled in 40% of its cpu periods after the rollout and in 2% before")
	})
}

func TestVerifyChanges_Inconclusive(t *testing.T) {
	for name, tt := range map[string]struct {
		run  func(f *verification) *autoscalingv1alpha1.ChangeRecord
		want string
	}{
		"never rolled out": {func(f *verification) *autoscalingv1alpha1.ChangeRecord {
			f.merge()
			c, _ := f.after(6 * 24 * time.Hour)
			assert.Equal(f.t, autoscalingv1alpha1.VerificationAwaitingRollout, c.Verification.Phase)
			c, _ = f.after(25 * time.Hour)
			return c
		}, "More than 7 days after the merge the written values are not live: container app has a cpu request of 250m, but "},
		"reverted while observing": {func(f *verification) *autoscalingv1alpha1.ChangeRecord {
			f.merge()
			f.rollOut()
			f.after(7 * time.Hour)
			f.live(0.25, 512*mi, 1024*mi)
			c, _ := f.after(7 * time.Hour)
			return c
		}, "The values were changed again before the observation was over: container app has a cpu request of 250m, but "},
		"no signals before": {func(f *verification) *autoscalingv1alpha1.ChangeRecord {
			f.update(func(tl *autoscalingv1alpha1.Tailoring) {
				tl.Status.Changes[0].Baseline, tl.Status.LastAnalysis.Signals = nil, nil
			})
			f.merge()
			f.rollOut()
			c, _ := f.after(7 * time.Hour)
			assert.NotNil(f.t, c.RolledOutAt)
			return c
		}, "The values are live, but OOM kills and cpu throttling from before the change are unknown."},
		"no signals after": {func(f *verification) *autoscalingv1alpha1.ChangeRecord {
			f.merge()
			f.rollOut()
			f.after(7 * time.Hour)
			f.signals(nil)
			c, _ := f.after(73 * time.Hour)
			return c
		}, "The metrics don't report the OOM kills of container app after the change, the cpu throttling of container app after the change."},
		"no recorded values": {func(f *verification) *autoscalingv1alpha1.ChangeRecord {
			f.update(func(tl *autoscalingv1alpha1.Tailoring) {
				tl.Status.Changes[0].Before = []autoscalingv1alpha1.ContainerResourcesRecord{}
				tl.Status.Changes[0].Written = []autoscalingv1alpha1.ContainerResourcesRecord{}
			})
			f.merge()
			c, _ := f.after(7 * time.Hour)
			return c
		}, "It was opened before Sartor recorded the values it changes."},
	} {
		t.Run(name, func(t *testing.T) {
			c := tt.run(newVerification(t))
			assert.Equal(t, autoscalingv1alpha1.VerificationInconclusive, c.Verification.Phase)
			assert.Contains(t, c.Verification.Message, tt.want)
		})
	}
}

// The condition is about the newest merged change; an older one that never
// became live is settled.
func TestVerifyChanges_Replaced(t *testing.T) {
	f := newVerification(t)
	f.merge()
	f.update(func(tl *autoscalingv1alpha1.Tailoring) {
		newer := tl.Status.Changes[0].DeepCopy()
		newer.PRNumber, newer.PRUrl, newer.Written[0].Requests.CPU = 2, "https://example.com/pull/2", q("200m")
		tl.Status.Changes = append([]autoscalingv1alpha1.ChangeRecord{*newer}, tl.Status.Changes...)
	})
	f.live(0.2, f.written.Requests.Memory.AsApproximateFloat64(), f.written.Limits.Memory.AsApproximateFloat64())
	f.now = f.now.Add(7 * time.Hour)
	_, tl := f.reconcile(t, "web")
	require.Len(t, tl.Status.Changes, 2)
	assert.Equal(t, autoscalingv1alpha1.VerificationObserving, tl.Status.Changes[0].Verification.Phase)
	assert.Equal(t, autoscalingv1alpha1.VerificationInconclusive, tl.Status.Changes[1].Verification.Phase)
	assert.Equal(t, "Pull request #2 replaced the values before they were seen live.", tl.Status.Changes[1].Verification.Message)
	assert.Contains(t, condition(tl, ConditionTypeSavingsVerified).Message, "Pull request #2: ")
}

func TestChangeRecords_Baseline(t *testing.T) {
	at := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	status := func(analyzedAt time.Time) *autoscalingv1alpha1.TailoringStatus {
		return &autoscalingv1alpha1.TailoringStatus{
			LastAnalysis: &autoscalingv1alpha1.AnalysisResult{
				Timestamp: metav1.NewTime(analyzedAt), AnalysisWindow: metav1.Duration{Duration: 24 * time.Hour},
				Signals: []autoscalingv1alpha1.ContainerSignals{{Name: "app", OOMKills: ptr.To[int32](3)}, {Name: "sidecar", OOMKills: ptr.To[int32](9)}},
			},
			Changes: []autoscalingv1alpha1.ChangeRecord{{
				PRNumber: 1, State: provider.StateOpen, Written: []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app"}},
				Baseline: []autoscalingv1alpha1.ContainerSignals{{Name: "app", OOMKills: ptr.To[int32](1)}},
			}},
		}
	}
	merged := &provider.PullRequest{Number: 1, State: provider.StateMerged, MergedAt: &at}

	s := status(at.Add(-time.Hour))
	recordPullRequestState(s, merged, "github")
	require.Len(t, s.Changes[0].Baseline, 1, "only the written containers")
	assert.Equal(t, ptr.To[int32](3), s.Changes[0].Baseline[0].OOMKills)
	assert.Equal(t, 24*time.Hour, s.Changes[0].BaselineWindow.Duration)
	assert.Equal(t, autoscalingv1alpha1.VerificationAwaitingRollout, s.Changes[0].Verification.Phase)

	s = status(at.Add(time.Hour))
	recordPullRequestState(s, merged, "github")
	assert.Equal(t, ptr.To[int32](1), s.Changes[0].Baseline[0].OOMKills, "an analysis after the merge may see the new values")

	s.Changes[0].Verification.Phase = autoscalingv1alpha1.VerificationVerified
	recordPullRequestState(s, merged, "github")
	assert.Equal(t, autoscalingv1alpha1.VerificationVerified, s.Changes[0].Verification.Phase, "a later check does not start again")
}

// A CronJob can have its next run long after the observation.
func TestVerifyChanges_WaitsForARun(t *testing.T) {
	rolledOut := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := rolledOut
	r := &TailoringReconciler{now: func() time.Time { return now }}
	usage := map[string]metrics.RunUsage{"app": {CPU: ptr.To(0.1), Memory: ptr.To(1e8)}}
	history := &metrics.RunHistory{Runs: []metrics.Run{{Name: "before", Start: rolledOut.Add(-time.Hour), State: metrics.RunSucceeded, Containers: usage}}}
	src := &metricstest.Source{
		GetRunsFunc: func(context.Context, string, metrics.Workload, time.Duration, int) (*metrics.RunHistory, error) {
			return history, nil
		},
		GetRunSignalsFunc: func(context.Context, string, metrics.Workload, time.Duration) (map[string]metrics.SafetySignals, error) {
			return map[string]metrics.SafetySignals{"app": {OOMKills: ptr.To[int32](0), ThrottledPercent: ptr.To[float64](0)}}, nil
		},
	}
	values := autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("1")}}
	in := analysis.Input{
		LastRuns: 10, Now: r.now, View: analysis.WorkloadView{Current: map[string]autoscalingv1alpha1.ResourceRequirements{"app": values}},
	}
	change := func() *autoscalingv1alpha1.ChangeRecord {
		return &autoscalingv1alpha1.ChangeRecord{
			Written:     []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: values}},
			Baseline:    []autoscalingv1alpha1.ContainerSignals{{Name: "app", OOMKills: ptr.To[int32](0), CPUThrottledPercent: ptr.To[int32](0)}},
			RolledOutAt: &metav1.Time{Time: rolledOut},
			Verification: &autoscalingv1alpha1.ChangeVerification{
				Phase: autoscalingv1alpha1.VerificationObserving, ObserveUntil: &metav1.Time{Time: rolledOut.Add(verificationPeriod)},
			},
		}
	}
	observe := func(c *autoscalingv1alpha1.ChangeRecord, after time.Duration) *autoscalingv1alpha1.ChangeVerification {
		now = rolledOut.Add(after)
		r.observe(t.Context(), src, c, in, logr.Discard())
		return c.Verification
	}

	waiting, never := change(), change()
	for _, c := range []*autoscalingv1alpha1.ChangeRecord{waiting, never} {
		v := observe(c, verificationPeriod+time.Hour)
		assert.Equal(t, autoscalingv1alpha1.VerificationObserving, v.Phase)
		assert.Equal(t, "The values are live. Waiting until a run with them has ended.", v.Message)
	}
	v := observe(never, verificationPeriod+runTimeout)
	assert.Equal(t, autoscalingv1alpha1.VerificationInconclusive, v.Phase)
	assert.Contains(t, v.Message, "No run with the values could be measured since 2026-01-01 12:00 UTC")

	history.Runs = append(history.Runs, metrics.Run{Name: "after", Start: rolledOut.Add(90 * time.Hour), State: metrics.RunSucceeded, Containers: usage})
	assert.Equal(t, autoscalingv1alpha1.VerificationVerified, observe(waiting, 91*time.Hour).Phase)
}
