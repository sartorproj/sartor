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

package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// inPhase is mergedChange with the verification in the given phase.
func inPhase(phase autoscalingv1alpha1.VerificationPhase, number int, at time.Time) autoscalingv1alpha1.ChangeRecord {
	c := mergedChange(number, at)
	c.Verification = &autoscalingv1alpha1.ChangeVerification{Phase: phase, Message: string(phase) + "."}
	return c
}

func verifiedChange(number int, at time.Time) autoscalingv1alpha1.ChangeRecord {
	return inPhase(autoscalingv1alpha1.VerificationVerified, number, at)
}

// TestVerifiedSavings: what counts is what the verified changes still save.
func TestVerifiedSavings(t *testing.T) {
	// change is a cpu request in one replica.
	type change struct {
		before, written string
		phase           autoscalingv1alpha1.VerificationPhase
	}
	const verified, regressed = autoscalingv1alpha1.VerificationVerified, autoscalingv1alpha1.VerificationRegressed
	for name, tt := range map[string]struct {
		oldestFirst []change
		live        string
		want        []float64 // oldest first; -1000 is unknown
	}{
		"in place":              {[]change{{"2", "1", verified}}, "1", []float64{1}},
		"not analyzed":          {[]change{{"2", "1", verified}}, "", []float64{1}},
		"lowered by hand later": {[]change{{"2", "1", verified}}, "500m", []float64{1}},
		"partly reverted":       {[]change{{"2", "1", verified}}, "1500m", []float64{0.5}},
		"raised above before":   {[]change{{"2", "1", verified}}, "3", []float64{0}},
		"two steps":             {[]change{{"2", "1", verified}, {"1", "500m", verified}}, "500m", []float64{1, 0.5}},
		"reverted and again":    {[]change{{"2", "1", verified}, {"2", "1", verified}}, "1", []float64{0, 1}},
		"two steps reverted":    {[]change{{"2", "1", verified}, {"1", "500m", verified}}, "2", []float64{0, 0}},
		"last step reverted":    {[]change{{"2", "1", verified}, {"1", "500m", verified}}, "1", []float64{1, 0}},
		"increase":              {[]change{{"1", "2", verified}}, "2", []float64{-1}},
		"increase and back":     {[]change{{"1", "2", verified}, {"2", "1", verified}}, "1", []float64{-1, 1}},
		"increase reverted":     {[]change{{"1", "2", verified}}, "1", []float64{0}},
		"second one regressed":  {[]change{{"2", "1", verified}, {"1", "500m", regressed}}, "500m", []float64{1, -1000}},
	} {
		t.Run(name, func(t *testing.T) {
			tl := fleetTailoring("example-api", "app")
			tl.Status.LastAnalysis.Containers[0].Current = resourceRecord("app", tt.live, "", "").ResourceRequirements
			if tt.live == "" {
				tl.Status.LastAnalysis = nil
			}
			for i, c := range tt.oldestFirst {
				r := inPhase(c.phase, i+1, time.Now())
				*r.Replicas = 1
				r.Before = []autoscalingv1alpha1.ContainerResourcesRecord{resourceRecord("app", c.before, "1Gi", "")}
				r.Written = []autoscalingv1alpha1.ContainerResourcesRecord{resourceRecord("app", c.written, "", "")}
				tl.Status.Changes = append([]autoscalingv1alpha1.ChangeRecord{r}, tl.Status.Changes...)
			}
			savings := verifiedSavings(&tl)
			for i, want := range tt.want {
				got := savings[len(savings)-1-i]
				if want == -1000 {
					assert.Nil(t, got.cores)
					continue
				}
				require.NotNil(t, got.cores)
				assert.InDelta(t, want, *got.cores, 1e-9, "change %d", i+1)
				assert.Zero(t, *got.gib, "memory was not written")
			}
		})
	}
}

func TestVerifiedSavings_Runs(t *testing.T) {
	tl := fleetTailoring("example-job", "app")
	tl.Status.LastAnalysis = nil
	c := verifiedChange(1, time.Now())
	c.Replicas, c.PodSecondsPerDay = nil, ptr.To[int64](21600)
	tl.Status.Changes = []autoscalingv1alpha1.ChangeRecord{c}
	got := verifiedSavings(&tl)
	require.Len(t, got, 1)
	assert.InDelta(t, 1.5/4, *got[0].cores, 1e-9, "a quarter of the day")
	assert.InDelta(t, 2.0/4, *got[0].gib, 1e-9)
}

// Nothing was saved or lost by a change of only the trigger for the forecast.
func TestVerifiedSavings_OnlyTrigger(t *testing.T) {
	tl := fleetTailoring("example-api", "app")
	only := inPhase(autoscalingv1alpha1.VerificationAwaitingRollout, 2, time.Now())
	only.Written, only.Verification = nil, nil
	only.Trigger = &autoscalingv1alpha1.ChangeTrigger{ScaledObject: "example-api", Action: autoscalingv1alpha1.ChangeTriggerAdded}
	old := inPhase(autoscalingv1alpha1.VerificationInconclusive, 1, time.Now())
	old.Written = nil
	tl.Status.Changes = []autoscalingv1alpha1.ChangeRecord{only, old}
	got := BuildVerifiedSavings([]autoscalingv1alpha1.Tailoring{tl}, SavingsPricing{})
	assert.Equal(t, VerificationCounts{Inconclusive: 1}, got.Counts)
	require.Len(t, got.Changes, 1)
	assert.Equal(t, 1, got.Changes[0].PRNumber)
}

// TestBuildVerifiedSavings_Phases counts every merged change, but adds up only verified ones.
func TestBuildVerifiedSavings_Phases(t *testing.T) {
	now := time.Now()
	tl := fleetTailoring("example-api", "app")
	for i, phase := range []autoscalingv1alpha1.VerificationPhase{
		autoscalingv1alpha1.VerificationVerified, autoscalingv1alpha1.VerificationRegressed, autoscalingv1alpha1.VerificationInconclusive,
		autoscalingv1alpha1.VerificationObserving, autoscalingv1alpha1.VerificationAwaitingRollout,
	} {
		tl.Status.Changes = append(tl.Status.Changes, inPhase(phase, 10-i, now.Add(-time.Duration(i)*time.Hour)))
	}
	report := BuildVerifiedSavings([]autoscalingv1alpha1.Tailoring{tl}, SavingsPricing{})
	counts := report.Counts
	assert.Equal(t, []int{1, 1, 1, 1, 1}, []int{counts.Verified, counts.Regressed, counts.Inconclusive, counts.Observing, counts.AwaitingRollout})
	require.Len(t, report.Changes, 5)
	assert.InDelta(t, *report.Changes[0].CPUCores, report.Totals.CPUCores, delta)
	assert.NotZero(t, report.Totals.CPUCores)
	for _, c := range report.Changes {
		assert.NotNil(t, c.CPUCores, "what was written is known in every phase")
	}
}
