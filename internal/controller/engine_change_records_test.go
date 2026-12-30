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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

func TestRecordWrittenChange_Containers(t *testing.T) {
	s := &autoscalingv1alpha1.TailoringStatus{}
	pr := &provider.PullRequest{Number: 4, URL: "https://git.example/pull/4"}
	live := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app":     {Requests: values("1", "1Gi"), Limits: values("", "2Gi")},
		"sidecar": {Requests: values("100m", "")},
		"proxy":   {},
	}
	workload := autoscalingv1alpha1.TargetIdentity{Group: "apps", Kind: "Deployment", Namespace: "apps", Name: "example-api"}
	record := func(result writeback.Result, updates ...writer.ResourceUpdate) {
		result.PR = pr
		recordWrittenChange(s, writeback.Request{Workload: workload, Live: live, Updates: updates}, &result, time.Now())
	}

	record(writeback.Result{Skipped: []string{"proxy"}},
		writer.ResourceUpdate{ContainerName: "app",
			Requests: &writer.ResourceValues{CPU: q("500m"), Memory: q("512Mi")}, Limits: &writer.ResourceValues{Memory: q("1Gi")}},
		writer.ResourceUpdate{ContainerName: "proxy", Requests: &writer.ResourceValues{CPU: q("50m")}})
	record(writeback.Result{},
		writer.ResourceUpdate{ContainerName: "app", Requests: &writer.ResourceValues{CPU: q("400m")}},
		writer.ResourceUpdate{ContainerName: "sidecar", Requests: &writer.ResourceValues{CPU: q("50m")}})

	require.Len(t, s.Changes, 1)
	assertChange(t, autoscalingv1alpha1.ChangeRecord{
		Target: &workload, PRNumber: 4, PRUrl: pr.URL, State: "open", CreatedAt: s.Changes[0].CreatedAt,
		Before: []autoscalingv1alpha1.ContainerResourcesRecord{
			containerValues("app", values("1", "1Gi"), values("", "2Gi")), containerValues("sidecar", values("100m", ""), nil),
		},
		Written: []autoscalingv1alpha1.ContainerResourcesRecord{
			// 512Mi and the limit come from the first commit, which the second one kept.
			containerValues("app", values("400m", "512Mi"), values("", "1Gi")), containerValues("sidecar", values("50m", ""), nil),
		},
	}, s.Changes[0])

	live["app"].Requests.CPU.SetMilli(7)
	assert.Equal(t, "1", s.Changes[0].Before[0].Requests.CPU.String(), "the record shares no memory with the live values")

	recordWrittenChange(s, writeback.Request{}, &writeback.Result{Outcome: writeback.OutcomeUnchanged}, time.Now())
	assert.Len(t, s.Changes, 1, "nothing to write adds no record")
}

func TestChangeRecords_Bounded(t *testing.T) {
	s := &autoscalingv1alpha1.TailoringStatus{}
	for i := 1; i <= autoscalingv1alpha1.MaxChangeRecords+3; i++ {
		// The same number in another repository is another pull request.
		recordWrittenChange(s, writeback.Request{}, &writeback.Result{
			PR: &provider.PullRequest{Number: 1, URL: fmt.Sprintf("https://git.example/repo-%d/pull/1", i)},
		}, time.Now())
	}
	require.Len(t, s.Changes, autoscalingv1alpha1.MaxChangeRecords)
	assert.Equal(t, "https://git.example/repo-13/pull/1", s.Changes[0].PRUrl, "newest first")
	assert.Equal(t, "https://git.example/repo-4/pull/1", s.Changes[autoscalingv1alpha1.MaxChangeRecords-1].PRUrl)
}
