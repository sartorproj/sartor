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
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

func TestRecordWriteBack_PullRequestFields(t *testing.T) {
	r := &Engine{}
	req := writeback.Request{Branch: "sartor/payments/api"}
	merged := func() *autoscalingv1alpha1.Tailoring {
		tl := wbTailoring("130m")
		tl.Status.PRNumber, tl.Status.PRUrl, tl.Status.PRState = 1, "https://github.example/pull/1", autoscalingv1alpha1.PRStateMerged
		tl.Status.MergedAt = &metav1.Time{Time: prMergedAt}
		tl.Status.Ignored = true
		setPRMerged(&tl.Status, metav1.ConditionTrue, ReasonPullRequestMerged, "merged")
		return tl
	}

	t.Run("a new pull request resets the outcome of the previous one", func(t *testing.T) {
		tl := merged()
		// No commit: the pull request was opened by a run whose status write was lost.
		r.RecordWriteBack(tl, req, &writeback.Result{Outcome: writeback.OutcomeUnchanged,
			PR: &provider.PullRequest{Number: 2, URL: "https://github.example/pull/2"}})
		assert.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)
		assert.Nil(t, tl.Status.MergedAt)
		assert.False(t, tl.Status.Ignored)
		assert.Nil(t, meta.FindStatusCondition(tl.Status.Conditions, ConditionTypePRMerged))
		assert.NotNil(t, tl.Status.LastPRUpdateTime, "the cooldown starts")
	})
	t.Run("nothing to write keeps the outcome", func(t *testing.T) {
		tl := merged()
		r.RecordWriteBack(tl, req, &writeback.Result{Outcome: writeback.OutcomeUnchanged})
		assert.Equal(t, autoscalingv1alpha1.PRStateMerged, tl.Status.PRState)
		assert.NotNil(t, tl.Status.MergedAt)
		assert.Nil(t, tl.Status.LastPRUpdateTime)
	})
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
