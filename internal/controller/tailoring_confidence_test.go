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

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// quietSignals report a month in which container app used far more cpu than in
// the analysis window, and memory like in it.
func quietSignals(now time.Time) map[string]float64 {
	start := float64(now.Add(-7 * 24 * time.Hour).Unix())
	return map[string]float64{
		"throttled_percent": 0, "cpu_limit": 1, "restarts": 0, "oldest_sample": start,
		"longer_p95_cpu": 0.6, "longer_p99_cpu": 0.8, "longer_p95_memory": 200 * mi, "longer_p99_memory": 200 * mi,
		"longer_oldest_sample": start - 20*86400,
	}
}

func TestReconcile_LowConfidenceLowersNothing(t *testing.T) {
	fx := newMetricsModeFixture(t, mmTailoring("web"))
	fx.backend.set(func(b *metricsBackend) {
		b.cpuUsage, b.memUsage = 0.1, 200*mi
		b.safety = safetySamples(quietSignals(fx.now))
	})
	_, tl := fx.reconcile(t, "web")

	low := condition(tl, ConditionTypeLowConfidence)
	require.NotNil(t, low)
	assert.Equal(t, metav1.ConditionTrue, low.Status)
	assert.Equal(t, "LowConfidence", low.Reason)
	assert.Equal(t, "Confidence is low (45 of 100). Usage was lower than usual in the last 7 days: the P99 cpu usage of container app was 100m, "+
		"but 800m over the last 30 days, which is more than the recommendation covers. "+
		"Requests and limits are not lowered automatically until the score is at least 50.", low.Message)
	ready := condition(tl, ConditionTypeReady)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, ReasonWriteBackSkipped, ready.Reason)
	assert.Contains(t, ready.Message, "container app was not written: cpu request not lowered from 250m to ")
	assert.Contains(t, ready.Message, "because the confidence in the recommendation is low (45 of 100)")
	assert.Empty(t, fx.git.Calls, "nothing to write, so Git is not contacted")
	assert.Nil(t, tl.Status.LastPRUpdateTime, "no cooldown without a write")
	require.NotNil(t, tl.Status.LastAnalysis.Containers[0].Recommended.Requests.CPU, "the recommendation is still shown")

	// The next analysis sees a window like the month before it.
	fx.backend.set(func(b *metricsBackend) {
		signals := quietSignals(fx.now)
		signals["longer_p95_cpu"], signals["longer_p99_cpu"] = 0.1, 0.1
		b.safety = safetySamples(signals)
	})
	fx.now = fx.now.Add(7 * time.Hour)
	_, tl = fx.reconcile(t, "web")
	low = condition(tl, ConditionTypeLowConfidence)
	assert.Equal(t, metav1.ConditionFalse, low.Status)
	assert.Equal(t, "SufficientConfidence", low.Reason)
	require.Len(t, fx.git.PullRequests(), 1)
	assert.Contains(t, fx.git.Body(1), "- **Confidence:** high (")
}

func TestReconcile_LowConfidenceStillRaises(t *testing.T) {
	fx := newMetricsModeFixture(t, mmTailoring("web"))
	fx.backend.set(func(b *metricsBackend) {
		b.cpuUsage, b.memUsage = 0.1, 600*mi
		signals := quietSignals(fx.now)
		signals["longer_p95_memory"], signals["longer_p99_memory"] = 600*mi, 600*mi
		b.safety = safetySamples(signals)
	})
	_, tl := fx.reconcile(t, "web")
	assert.Equal(t, "LowConfidence", reason(tl, ConditionTypeLowConfidence))
	assert.Equal(t, "Ready", reason(tl, ConditionTypeReady))
	require.Len(t, fx.git.PullRequests(), 1)
	file, _ := fx.git.File("sartor/apps/web", mmPath)
	assert.Contains(t, file, "cpu: 250m", "the cpu request stays")
	written := tl.Status.Changes[0].Written[0]
	assert.Nil(t, written.Requests.CPU)
	assert.Positive(t, written.Requests.Memory.Cmp(*q("512Mi")))
	body := fx.git.Body(1)
	assert.Contains(t, body, "- **Confidence:** low (45 of 100)\n  - Usage was lower than usual in the last 7 days")
	assert.Contains(t, body, "- cpu request not lowered from 250m to ")
}

func TestReconcile_LowConfidenceKeepsTheOpenPullRequest(t *testing.T) {
	fx := shrinkThenRunShort(t, nil)
	before, _ := fx.git.File("sartor/apps/web", mmPath)
	commits, body := fx.git.Commits(), fx.git.Body(1)
	fx.backend.set(func(b *metricsBackend) {
		b.cpuUsage = 0.05
		b.safety = safetySamples(quietSignals(fx.now))
	})
	tl := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, fx.client.Get(fx.ctx, types.NamespacedName{Namespace: mmTailoringNS, Name: "web"}, tl))
	tl.Status.LastPRUpdateTime = nil // the cooldown is over
	require.NoError(t, fx.client.Status().Update(fx.ctx, tl))

	_, tl = fx.reconcile(t, "web")
	assert.Equal(t, "LowConfidence", reason(tl, ConditionTypeLowConfidence))
	assert.Equal(t, "Ready", reason(tl, ConditionTypeReady))
	after, _ := fx.git.File("sartor/apps/web", mmPath)
	assert.Equal(t, before, after, "neither lowered further nor taken back")
	assert.Equal(t, commits, fx.git.Commits())
	assert.Equal(t, body, fx.git.Body(1))
}

// TestPrepareWriteBack_LowConfidence: an explicit request writes what the
// controller holds back.
func TestPrepareWriteBack_LowConfidence(t *testing.T) {
	ctx := context.Background()
	atelier := wbAtelier("http://unused", wbControllerNS)
	f := newWBFixture(t, true, atelier)
	tl := wbTailoring("60m")
	tl.Status.LastAnalysis.Confidence = &autoscalingv1alpha1.AnalysisConfidence{Score: 40, Level: autoscalingv1alpha1.ConfidenceLow}

	_, plan, err := f.reconciler.PrepareWriteBack(ctx, tl, atelier, wbLive(), logr.Discard())
	require.NoError(t, err)
	assert.Len(t, plan.Updates, 1)
	assert.Empty(t, plan.Skipped)

	f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
	assert.Zero(t, f.git.Commits())
	assert.Equal(t, ReasonWriteBackSkipped, reason(tl, ConditionTypeReady))

	tl.Status.LastAnalysis.Confidence.Level = autoscalingv1alpha1.ConfidenceMedium
	assert.Nil(t, lowConfidenceHold(tl, atelier))
	tl.Status.LastAnalysis.Confidence = nil
	assert.Nil(t, lowConfidenceHold(tl, atelier), "analyzed before confidence was introduced")
}

func TestWithoutHeld(t *testing.T) {
	values := func() *writer.ResourceValues { return &writer.ResourceValues{CPU: q("1"), Memory: q("1Gi")} }
	got := withoutHeld(map[string]map[string]writer.VPABounds{"example": {
		"app": {MinAllowed: values(), MaxAllowed: values()}, "sidecar": {MinAllowed: values()},
	}}, map[string][]string{"app": {"cpu"}, "gone": {"cpu", "memory"}})
	memory := &writer.ResourceValues{Memory: q("1Gi")}
	assert.Equal(t, map[string]map[string]writer.VPABounds{"example": {
		"app": {MinAllowed: memory, MaxAllowed: memory}, "sidecar": {MinAllowed: values()},
	}}, got)
}
