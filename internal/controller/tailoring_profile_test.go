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
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
)

func autoMode(tl *autoscalingv1alpha1.Tailoring) {
	tl.Spec.FitProfileMode = autoscalingv1alpha1.FitProfileModeAuto
}

// healthySignals are known signals without OOM kills and throttling. The
// injected container is not sized, so its OOM kills do not count.
func healthySignals() []promSample {
	return append(safetySamples(map[string]float64{"throttled_percent": 0, "cpu_limit": 1, "restarts": 0}),
		promSample{labels: map[string]string{"container": "injected", "sartor_signal": "termination_reasons"}, value: 900},
		promSample{labels: map[string]string{"container": "injected", "sartor_signal": "oom_kills"}, value: 4})
}

// TestReconcile_ProfileAuto follows a workload through auto mode: the first
// analysis only recommends, the second applies, and a pattern that becomes
// uncertain or changes brings the FitProfile back.
func TestReconcile_ProfileAuto(t *testing.T) {
	fx := newMetricsModeFixture(t, mmTailoring("web", autoMode, func(tl *autoscalingv1alpha1.Tailoring) {
		tl.Spec.FitProfileMinConfidence, tl.Spec.Paused = ptrTo(int32(90)), true
	}))
	daily := func(ts float64, memory bool) float64 {
		if memory {
			return 600 * mi
		}
		return 1 + 0.5*math.Sin(2*math.Pi*ts/86400)
	}
	fx.backend.set(func(b *metricsBackend) { b.safety, b.history = healthySignals(), daily })
	next := func() *autoscalingv1alpha1.Tailoring {
		_, tl := fx.reconcile(t, "web")
		fx.now = fx.now.Add(7 * time.Hour)
		return tl
	}
	strategyOf := func(tl *autoscalingv1alpha1.Tailoring) string { return tl.Status.LastAnalysis.Explanation.Strategy }

	tl := next()
	rec := tl.Status.ProfileRecommendation
	require.NotNil(t, rec)
	assert.Equal(t, "seasonal", rec.Pattern, rec.Reason)
	assert.False(t, rec.Applied, "one analysis is not enough")
	assert.False(t, rec.MatchesActive)
	assert.Nil(t, rec.FitProfileRef, "no FitProfile uses dsp")
	assert.Equal(t, "percentile", strategyOf(tl))
	assert.Equal(t, "FitProfileResolved", reason(tl, ConditionTypeFitProfileResolved))

	seasonal := fitProfile(mmTailoringNS, "dsp", `{"marginFraction": 0.3}`)
	require.NoError(t, fx.client.Create(fx.ctx, seasonal))
	tl.Spec.Paused = false
	require.NoError(t, fx.client.Update(fx.ctx, tl))

	tl = next()
	rec = tl.Status.ProfileRecommendation
	assert.True(t, rec.Applied, rec.Reason)
	assert.True(t, rec.MatchesActive)
	assert.Equal(t, &autoscalingv1alpha1.FitProfileRef{Name: "my-profile"}, rec.FitProfileRef)
	assert.Equal(t, "dsp", strategyOf(tl))
	cond := condition(tl, ConditionTypeFitProfileResolved)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, ReasonRecommendedProfileApplied, cond.Reason)
	assert.Equal(t, "Using the dsp strategy recommended for its usage pattern seasonal (confidence 100%) instead of FitProfile "+mmTailoringNS+"/balanced", cond.Message)
	assert.Contains(t, fx.git.Body(tl.Status.PRNumber),
		"- Sized with the dsp strategy recommended for its usage pattern seasonal (confidence 100%) instead of FitProfile balanced: CPU usage of container app repeats daily")

	fx.backend.set(func(b *metricsBackend) { b.safety = nil })
	tl = next()
	assert.Less(t, tl.Status.ProfileRecommendation.Confidence, int32(90), "unknown signals lower the confidence")
	assert.False(t, tl.Status.ProfileRecommendation.Applied)
	assert.Equal(t, "percentile", strategyOf(tl))
	assert.Equal(t, "FitProfileResolved", reason(tl, ConditionTypeFitProfileResolved))

	tl.Spec.FitProfileMinConfidence = ptrTo(int32(60))
	require.NoError(t, fx.client.Update(fx.ctx, tl))
	tl = next()
	assert.True(t, tl.Status.ProfileRecommendation.Applied, "the threshold is configurable")

	fx.backend.set(func(b *metricsBackend) { b.oomKill() })
	tl = next()
	assert.Equal(t, "constrained", tl.Status.ProfileRecommendation.Pattern)
	assert.False(t, tl.Status.ProfileRecommendation.Applied, "a new pattern has to be confirmed")
	assert.Equal(t, "percentile", strategyOf(tl))

	fx.backend.set(func(b *metricsBackend) { b.fail = true })
	tl = next()
	assert.Equal(t, "constrained", tl.Status.ProfileRecommendation.Pattern, "a failed analysis keeps the recommendation")
}

func (b *metricsBackend) oomKill() {
	b.safety = safetySamples(map[string]float64{
		"throttled_percent": 0, "cpu_limit": 1, "restarts": 1, "termination_reasons": 900, "oom_kills": 1, "oom_memory": 1024 * mi,
	})
}

// TestReconcile_ProfileAutoNeverShrinksWhatRanShort: with auto mode active, an
// OOM-killed container whose measured memory usage is low gets a pull request
// that lowers its cpu request only.
func TestReconcile_ProfileAutoNeverShrinksWhatRanShort(t *testing.T) {
	fx := newMetricsModeFixture(t, mmTailoring("web", autoMode, func(tl *autoscalingv1alpha1.Tailoring) {
		tl.Status.ProfileRecommendation = &autoscalingv1alpha1.ProfileRecommendation{Pattern: string(pattern.Constrained)}
	}))
	fx.backend.set(func(b *metricsBackend) {
		b.cpuUsage, b.memUsage = 0.02, 50*mi
		b.oomKill()
	})
	_, tl := fx.reconcile(t, "web")
	require.True(t, tl.Status.ProfileRecommendation.Applied)
	require.Len(t, fx.git.PullRequests(), 1)
	file, _ := fx.git.File("sartor/apps/web", mmPath)
	require.Len(t, tl.Status.Changes, 1)
	w := tl.Status.Changes[0].Written[0]
	assert.Equal(t, -1, w.Requests.CPU.Cmp(*q("250m")), "cpu was not short")
	assert.GreaterOrEqual(t, w.Requests.Memory.Cmp(*q("512Mi")), 0, file)
	assert.GreaterOrEqual(t, w.Limits.Memory.Cmp(*q("1Gi")), 0, file)
}

// TestReconcile_ProfileAutoSkipsWhatRanShort: a safety rail would take memory
// from an OOM-killed container after the analysis, so write-back skips it, also
// when auto mode chose the settings.
func TestReconcile_ProfileAutoSkipsWhatRanShort(t *testing.T) {
	fx := newMetricsModeFixture(t, mmTailoring("web", autoMode, func(tl *autoscalingv1alpha1.Tailoring) {
		tl.Status.ProfileRecommendation = &autoscalingv1alpha1.ProfileRecommendation{Pattern: string(pattern.Constrained)}
	}))
	fp := mmFitProfile()
	require.NoError(t, fx.client.Get(fx.ctx, client.ObjectKeyFromObject(fp), fp))
	fp.Spec.SafetyRailsOverride = &autoscalingv1alpha1.SafetyRailsConfig{MaxMemory: q("256Mi")}
	require.NoError(t, fx.client.Update(fx.ctx, fp))
	fx.backend.set(func(b *metricsBackend) {
		b.cpuUsage, b.memUsage = 0.02, 50*mi
		b.oomKill()
	})
	_, tl := fx.reconcile(t, "web")
	require.True(t, tl.Status.ProfileRecommendation.Applied)
	assert.Equal(t, ReasonWriteBackSkipped, reason(tl, ConditionTypeReady))
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, "to 256Mi, but the container was OOM-killed")
	assert.Empty(t, fx.git.Calls)
}

// steadyAuto has auto mode size container app, whose usage is steady and far
// below its requests, with the steady profile.
func steadyAuto(t *testing.T, month func(b *metricsBackend, now time.Time)) *mmFixture {
	t.Helper()
	fx := newMetricsModeFixture(t, mmTailoring("web", autoMode, func(tl *autoscalingv1alpha1.Tailoring) {
		tl.Status.ProfileRecommendation = &autoscalingv1alpha1.ProfileRecommendation{Pattern: string(pattern.Steady)}
	}))
	fx.backend.set(func(b *metricsBackend) {
		b.cpuUsage, b.memUsage = 0.1, 200*mi
		b.history = func(_ float64, memory bool) float64 {
			if memory {
				return 200 * mi
			}
			return 0.1
		}
		month(b, fx.now)
	})
	return fx
}

// setUsual reports a month like the analysis window.
func (b *metricsBackend) setUsual(now time.Time) {
	b.setQuiet(now)
	b.month.p95CPU, b.month.p99CPU = 0.1, 0.1
}

// TestReconcile_ProfileAutoLowConfidence: a certain pattern says nothing about
// whether the window is representative. While that confidence is low, the
// settings of auto mode lower nothing either.
func TestReconcile_ProfileAutoLowConfidence(t *testing.T) {
	fx := steadyAuto(t, (*metricsBackend).setQuiet)
	_, tl := fx.reconcile(t, "web")
	rec := tl.Status.ProfileRecommendation
	require.True(t, rec.Applied, rec.Reason)
	assert.GreaterOrEqual(t, rec.Confidence, int32(80))
	assert.Equal(t, autoscalingv1alpha1.ConfidenceLow, tl.Status.LastAnalysis.Confidence.Level)
	require.Negative(t, tl.Status.LastAnalysis.Containers[0].Recommended.Requests.CPU.Cmp(*q("250m")), "there is something to hold back")
	assert.Equal(t, "LowConfidence", reason(tl, ConditionTypeLowConfidence))
	assert.Equal(t, ReasonWriteBackSkipped, reason(tl, ConditionTypeReady))
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, "because the confidence in the recommendation is low")
	assert.Empty(t, fx.git.Calls)

	fx.backend.set(func(b *metricsBackend) { b.setUsual(fx.now) })
	fx.now = fx.now.Add(7 * time.Hour)
	_, tl = fx.reconcile(t, "web")
	require.True(t, tl.Status.ProfileRecommendation.Applied)
	assert.Equal(t, "SufficientConfidence", reason(tl, ConditionTypeLowConfidence))
	require.Len(t, fx.git.PullRequests(), 1)
	assert.Contains(t, fx.git.Body(1), "- **Confidence:** high (")
	assert.Contains(t, fx.git.Body(1), "- Sized with the percentile strategy recommended for its usage pattern steady (confidence ")
}

// TestReconcile_ProfileAutoCorrectsTheOpenPullRequest: a pull request sized by
// auto mode stops lowering memory once the container was OOM-killed.
func TestReconcile_ProfileAutoCorrectsTheOpenPullRequest(t *testing.T) {
	fx := steadyAuto(t, (*metricsBackend).setUsual)
	_, tl := fx.reconcile(t, "web")
	require.True(t, tl.Status.ProfileRecommendation.Applied)
	require.Len(t, fx.git.PullRequests(), 1)
	require.Negative(t, tl.Status.Changes[0].Written[0].Limits.Memory.Cmp(*q("1Gi")))

	fx.backend.set(func(b *metricsBackend) { b.oomKill() })
	for range 2 {
		fx.now = fx.now.Add(7 * time.Hour)
		_, tl = fx.reconcile(t, "web")
	}
	assert.True(t, tl.Status.ProfileRecommendation.Applied, "the second analysis confirms the constrained pattern")
	assert.Equal(t, "CooldownActive", reason(tl, ConditionTypeReady))
	require.Len(t, fx.git.PullRequests(), 1)
	assert.Equal(t, "1Gi", tl.Status.Changes[0].Written[0].Limits.Memory.String())
	file, _ := fx.git.File("sartor/apps/web", mmPath)
	assert.Contains(t, file, "memory: 1Gi")
}

// TestReconcile_ProfileAutoNeedsFitProfile: without a usable FitProfile its
// safety rails are unknown, so the recommendation is not applied.
func TestReconcile_ProfileAutoNeedsFitProfile(t *testing.T) {
	fx := newMetricsModeFixture(t, mmTailoring("web", autoMode, func(tl *autoscalingv1alpha1.Tailoring) {
		tl.Spec.FitProfileRef.Name = "missing"
		tl.Status.ProfileRecommendation = &autoscalingv1alpha1.ProfileRecommendation{Pattern: string(pattern.Constrained)}
	}))
	fx.backend.set(func(b *metricsBackend) { b.oomKill() })
	_, tl := fx.reconcile(t, "web")
	rec := tl.Status.ProfileRecommendation
	assert.Equal(t, "constrained", rec.Pattern)
	assert.False(t, rec.Applied)
	assert.Nil(t, rec.FitProfileRef)
	assert.Equal(t, ReasonFitProfileFallback, reason(tl, ConditionTypeFitProfileResolved))
}

func TestMatchingFitProfile(t *testing.T) {
	profile := func(namespace, name string, priority int32, strategyName, params string, mutate ...func(*autoscalingv1alpha1.FitProfile)) client.Object {
		fp := fitProfile(namespace, strategyName, params)
		fp.Name, fp.Spec.Priority = name, priority
		for _, m := range mutate {
			m(fp)
		}
		return fp
	}
	const steady = `{"requestsBufferPercent": 10, "limitsBufferPercent": 20}`
	rails := func(fp *autoscalingv1alpha1.FitProfile) {
		fp.Spec.SafetyRailsOverride = &autoscalingv1alpha1.SafetyRailsConfig{MinCPU: q("1")}
	}
	tests := []struct {
		name     string
		profiles []client.Object
		want     *autoscalingv1alpha1.FitProfileRef
	}{
		{name: "none"},
		{name: "own namespace first", want: &autoscalingv1alpha1.FitProfileRef{Name: "eco"}, profiles: []client.Object{
			profile("shared", "eco", 100, "percentile", steady), profile("apps", "eco", 0, "percentile", steady),
		}},
		{name: "namespace of the reference", want: &autoscalingv1alpha1.FitProfileRef{Name: "eco", Namespace: "shared"}, profiles: []client.Object{
			profile("shared", "eco", 0, "percentile", steady), profile("apps", "balanced", 0, "percentile", ""),
		}},
		{name: "other namespaces do not count", profiles: []client.Object{profile("other", "eco", 0, "percentile", steady)}},
		{name: "priority, then name", want: &autoscalingv1alpha1.FitProfileRef{Name: "b"}, profiles: []client.Object{
			profile("apps", "a", 0, "percentile", steady), profile("apps", "c", 5, "percentile", steady), profile("apps", "b", 5, "percentile", steady),
		}},
		{name: "unusable ones", profiles: []client.Object{
			profile("apps", "rails", 0, "percentile", steady, rails),
			profile("apps", "invalid", 0, "percentile", `{"requestsBufferPercent": 10, "limitsBufferPercent": 20, "maxChangePercent": -5}`),
			profile("apps", "array", 0, "percentile", `[1]`),
			profile("apps", "unknown", 0, "custom", steady),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &TailoringReconciler{Client: fake.NewClientBuilder().WithScheme(unitScheme(t)).WithObjects(tt.profiles...).Build()}
			tl := mmTailoring("web", func(tl *autoscalingv1alpha1.Tailoring) {
				tl.Namespace = "apps"
				tl.Spec.FitProfileRef = autoscalingv1alpha1.FitProfileRef{Name: "balanced", Namespace: "shared"}
			})
			got, err := r.matchingFitProfile(context.Background(), tl, pattern.Steady.Profile())
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestEnvtest_ProfileRecommendation checks the schema: the validation of the
// spec fields, and that the status keeps every field.
func TestEnvtest_ProfileRecommendation(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; envtest binaries unavailable")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: unitScheme(t)})
	require.NoError(t, err)
	ctx := context.Background()

	create := func(name string, mutate func(*autoscalingv1alpha1.TailoringSpec)) (*autoscalingv1alpha1.Tailoring, error) {
		tl := mmTailoring(name)
		tl.Namespace, tl.UID = "default", ""
		mutate(&tl.Spec)
		return tl, c.Create(ctx, tl)
	}
	for name, mutate := range map[string]func(*autoscalingv1alpha1.TailoringSpec){
		"mode":     func(s *autoscalingv1alpha1.TailoringSpec) { s.FitProfileMode = "always" },
		"negative": func(s *autoscalingv1alpha1.TailoringSpec) { s.FitProfileMinConfidence = ptrTo(int32(-1)) },
		"over-100": func(s *autoscalingv1alpha1.TailoringSpec) { s.FitProfileMinConfidence = ptrTo(int32(101)) },
	} {
		_, err := create("invalid-"+name, mutate)
		assert.True(t, apierrors.IsInvalid(err), "%s: %v", name, err)
	}
	old, err := create("unset", func(*autoscalingv1alpha1.TailoringSpec) {})
	require.NoError(t, err)
	assert.Empty(t, old.Spec.FitProfileMode, "no default is written into the object, which GitOps tools would report as drift")
	assert.Nil(t, old.Spec.FitProfileMinConfidence)

	tl, err := create("example-api", func(s *autoscalingv1alpha1.TailoringSpec) {
		s.FitProfileMode, s.FitProfileMinConfidence = autoscalingv1alpha1.FitProfileModeAuto, ptrTo(int32(0))
	})
	require.NoError(t, err)
	want := &autoscalingv1alpha1.ProfileRecommendation{
		Pattern: "steady", Strategy: "percentile", Confidence: 91, Reason: "Usage is steady.",
		Parameters:    &runtime.RawExtension{Raw: []byte(`{"limitsBufferPercent":20,"requestsBufferPercent":10}`)},
		FitProfileRef: &autoscalingv1alpha1.FitProfileRef{Name: "eco", Namespace: "shared"},
		Evidence:      []autoscalingv1alpha1.PatternEvidence{{Key: "history", Label: "Usage history", Value: "7.0 days"}},
		MatchesActive: true, Applied: true, EvaluatedAt: metav1.NewTime(goldenNow),
	}
	tl.Status.ProfileRecommendation = want.DeepCopy()
	require.NoError(t, c.Status().Update(ctx, tl))
	got := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(tl), got))
	assert.Equal(t, ptrTo(int32(0)), got.Spec.FitProfileMinConfidence)
	gotRec := got.Status.ProfileRecommendation
	assert.JSONEq(t, string(want.Parameters.Raw), strings.TrimSpace(string(gotRec.Parameters.Raw)))
	assert.True(t, want.EvaluatedAt.Equal(&gotRec.EvaluatedAt))
	gotRec.Parameters, gotRec.EvaluatedAt = want.Parameters, want.EvaluatedAt
	assert.Equal(t, want, gotRec)
}
