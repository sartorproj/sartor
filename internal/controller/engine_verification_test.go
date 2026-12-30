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
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
)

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
	RecordPullRequestState(s, merged, "github")
	require.Len(t, s.Changes[0].Baseline, 1, "only the written containers")
	assert.Equal(t, ptr.To[int32](3), s.Changes[0].Baseline[0].OOMKills)
	assert.Equal(t, 24*time.Hour, s.Changes[0].BaselineWindow.Duration)
	assert.Equal(t, autoscalingv1alpha1.VerificationAwaitingRollout, s.Changes[0].Verification.Phase)

	s = status(at.Add(time.Hour))
	RecordPullRequestState(s, merged, "github")
	assert.Equal(t, ptr.To[int32](1), s.Changes[0].Baseline[0].OOMKills, "an analysis after the merge may see the new values")

	s.Changes[0].Verification.Phase = autoscalingv1alpha1.VerificationVerified
	RecordPullRequestState(s, merged, "github")
	assert.Equal(t, autoscalingv1alpha1.VerificationVerified, s.Changes[0].Verification.Phase, "a later check does not start again")
}

// A CronJob can have its next run long after the observation.
func TestVerifyChanges_WaitsForARun(t *testing.T) {
	rolledOut := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := rolledOut
	r := &Engine{Now: func() time.Time { return now }}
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
		LastRuns: 10, Now: r.Now, View: analysis.WorkloadView{Current: map[string]autoscalingv1alpha1.ResourceRequirements{"app": values}},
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
