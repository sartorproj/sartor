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
	"maps"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
)

// cpuLimit adds a cpu limit of one core to container app of the snapshot.
func cpuLimit(snap workloadSnapshot) workloadSnapshot {
	for agg, v := range map[string]float64{"max": 1, "min": 1, "count": 3} {
		snap.extra = append(snap.extra, promSample{value: v, labels: map[string]string{
			"sartor_source": "limits", "sartor_agg": agg, "container": "app", "resource": "cpu",
		}})
	}
	return snap
}

// TestReconcile_ThrottlingNotDetected follows one pull request while the
// throttling counters come and go. The values stay the same.
func TestReconcile_ThrottlingNotDetected(t *testing.T) {
	const warning = "**CPU throttling was not detected due to lack of signal** for container `app`"
	for _, mode := range []autoscalingv1alpha1.FitProfileMode{autoscalingv1alpha1.FitProfileModeRecommend, autoscalingv1alpha1.FitProfileModeAuto} {
		t.Run(string(mode), func(t *testing.T) {
			auto := mode == autoscalingv1alpha1.FitProfileModeAuto
			fx := newMetricsModeFixture(t, mmTailoring("web", func(tl *autoscalingv1alpha1.Tailoring) {
				tl.Spec.FitProfileMode, tl.Spec.FitProfileMinConfidence = mode, ptrTo(int32(50))
			}))
			set := func(safety []promSample) {
				fx.backend.set(func(b *metricsBackend) { b.safety = safety })
			}
			check := func(warned bool) *autoscalingv1alpha1.Tailoring {
				t.Helper()
				_, tl := fx.reconcile(t, "web")
				fx.now = fx.now.Add(7 * time.Hour)
				require.Len(t, fx.git.PullRequests(), 1)
				body := fx.git.Body(1)
				n := 0
				if warned {
					n = 1
				}
				assert.Equal(t, n, strings.Count(body, warning), body)
				assert.Equal(t, n, strings.Count(body, "not detected"), "said once: %s", body)
				ex := tl.Status.LastAnalysis.Explanation.Containers[0]
				assert.Equal(t, n, strings.Count(strings.Join(ex.Warnings, "\n"), analysis.ThrottlingNotDetected))
				assert.Equal(t, n, strings.Count(tl.Status.ProfileRecommendation.Reason, pattern.ThrottlingNotDetected+" for container app."))
				tl.Status.LastPRUpdateTime = nil // the cooldown is over
				require.NoError(t, fx.client.Status().Update(fx.ctx, tl))
				return tl
			}
			fx.backend.set(func(b *metricsBackend) {
				b.cpuUsage, b.memUsage = 0.1, 200*mi
				b.snapshots[mmTailoringNS] = cpuLimit(agreeing())
				b.history = func(ts float64, memory bool) float64 {
					if memory {
						return 200 * mi
					}
					return 0.1 + 0.05*math.Sin(2*math.Pi*ts/86400)
				}
			})

			tl := check(true)
			assert.Negative(t, tl.Status.Changes[0].Written[0].Requests.CPU.Cmp(*q("250m")), "the cpu is still lowered")
			tl = check(true)
			assert.Equal(t, auto, tl.Status.ProfileRecommendation.Applied)
			assert.Equal(t, auto, strings.Contains(fx.git.Body(1), "- Sized with the dsp strategy"))
			commits := fx.git.Commits()

			set(healthySignals())
			check(false)
			set(nil)
			check(true)
			assert.Equal(t, commits, fx.git.Commits(), "only the description changes")

			set(healthySignals())
			check(false)
			fx.backend.set(func(b *metricsBackend) { b.safety, b.snapshots[mmTailoringNS] = nil, agreeing() })
			check(false) // no cpu limit anymore
		})
	}
}

// TestReconcile_ThrottlingNotDetected_Correction: a correction during the
// cooldown rewrites the description and keeps the warning.
func TestReconcile_ThrottlingNotDetected_Correction(t *testing.T) {
	for _, known := range []bool{false, true} {
		signals := maps.Clone(oomSignals)
		if !known {
			delete(signals, "throttled_percent")
		}
		fx := shrinkThenRunShort(t, signals)
		commits := fx.git.Commits()
		fx.reconcile(t, "web")
		require.Equal(t, commits+1, fx.git.Commits(), "the pull request is corrected")
		assert.Equal(t, !known, strings.Contains(fx.git.Body(1), "was not detected due to lack of signal** for container `app`"))
	}
}

func TestUndetectedThrottling(t *testing.T) {
	names := []string{"counted", "skipped", "unknown", "written"}
	tl := wbTailoring("100m")
	ex := &autoscalingv1alpha1.RecommendationExplanation{}
	for _, name := range names {
		c := autoscalingv1alpha1.ContainerExplanation{Name: name, Warnings: []string{"another warning"}}
		if name != "counted" {
			c.Warnings = append(c.Warnings, analysis.ThrottlingNotDetected)
		}
		ex.Containers = append(ex.Containers, c)
	}
	tl.Status.LastAnalysis.Explanation = ex
	tl.Status.PRNumber, tl.Status.PRUrl = 7, "https://github.example/acme/gitops/pull/7"
	tl.Status.Changes = []autoscalingv1alpha1.ChangeRecord{{
		PRNumber: 7, PRUrl: tl.Status.PRUrl, Written: []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "written"}},
	}}
	plan := writeback.Plan{
		Updates: []writer.ResourceUpdate{{ContainerName: "counted"}, {ContainerName: "unknown"}},
		Skipped: map[string]string{"skipped": "it ran short"},
	}

	tl.Status.PRState = autoscalingv1alpha1.PRStateOpen
	assert.Equal(t, []string{"unknown", "written"}, undetectedThrottling(tl, plan), "the open pull request still changes container written")
	tl.Status.PRState = autoscalingv1alpha1.PRStateMerged
	assert.Equal(t, []string{"unknown"}, undetectedThrottling(tl, plan))
}
