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
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

func values(cpu, memory string) *autoscalingv1alpha1.ResourceValues {
	v := &autoscalingv1alpha1.ResourceValues{}
	if cpu != "" {
		v.CPU = q(cpu)
	}
	if memory != "" {
		v.Memory = q(memory)
	}
	return v
}

func containerValues(name string, requests, limits *autoscalingv1alpha1.ResourceValues) autoscalingv1alpha1.ContainerResourcesRecord {
	return autoscalingv1alpha1.ContainerResourcesRecord{
		Name: name, ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Requests: requests, Limits: limits},
	}
}

func TestChangeRecords_WriteBack(t *testing.T) {
	ctx := context.Background()
	atelier := wbAtelier("http://unused", wbControllerNS)
	f := newWBFixture(t, true, atelier)
	now := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	f.reconciler.now = func() time.Time { return now }
	tl := wbTailoring("130m")
	tl.Status.LastAnalysis.Replicas = ptr.To[int32](3)

	f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
	require.Len(t, tl.Status.Changes, 1)
	target := tl.TargetIdentity()
	want := autoscalingv1alpha1.ChangeRecord{
		Target: &target, Provider: "github", PRNumber: 1, PRUrl: tl.Status.PRUrl, State: "open",
		CreatedAt: metav1.NewTime(now), Replicas: ptr.To[int32](3),
		Before:  []autoscalingv1alpha1.ContainerResourcesRecord{containerValues("api", values("100m", "128Mi"), nil)},
		Written: []autoscalingv1alpha1.ContainerResourcesRecord{containerValues("api", values("130m", ""), nil)},
	}
	assertChange(t, want, tl.Status.Changes[0])

	// A later commit changes what was written only, even when the live values
	// moved in the meantime.
	now = now.Add(time.Hour)
	tl.Status.LastAnalysis.Containers[0].Recommended.Requests.CPU = q("140m")
	moved := map[string]autoscalingv1alpha1.ResourceRequirements{"api": {Requests: values("120m", "128Mi")}}
	f.reconciler.reconcileGitOps(ctx, tl, atelier, moved, logr.Discard())
	require.Equal(t, "Updated", reason(tl, ConditionTypePRCreated))
	require.Len(t, tl.Status.Changes, 1)
	want.Written[0].Requests.CPU = q("140m")
	assertChange(t, want, tl.Status.Changes[0])

	f.reconciler.reconcileGitOps(ctx, tl, atelier, moved, logr.Discard())
	require.Equal(t, "Unchanged", reason(tl, ConditionTypePRCreated))
	require.Len(t, tl.Status.Changes, 1)
	assertChange(t, want, tl.Status.Changes[0])

	// The status write of the first run was lost, or the pull request was
	// opened before records were kept: it is open, so before is still live.
	lost := wbTailoring("140m")
	f.reconciler.reconcileGitOps(ctx, lost, atelier, wbLive(), logr.Discard())
	require.Len(t, lost.Status.Changes, 1)
	assert.Equal(t, "100m", lost.Status.Changes[0].Before[0].Requests.CPU.String())
	assert.Equal(t, "140m", lost.Status.Changes[0].Written[0].Requests.CPU.String())
}

// assertChange compares records with quantities by value.
func assertChange(t *testing.T, want, got autoscalingv1alpha1.ChangeRecord) {
	t.Helper()
	flat := func(records []autoscalingv1alpha1.ContainerResourcesRecord) string {
		out := ""
		for _, r := range records {
			out += r.Name
			for _, v := range []*autoscalingv1alpha1.ResourceValues{r.Requests, r.Limits} {
				if v == nil {
					out += " -"
					continue
				}
				out += fmt.Sprintf(" cpu=%s,memory=%s", quantityString(v.CPU), quantityString(v.Memory))
			}
			out += "; "
		}
		return out
	}
	assert.Equal(t, flat(want.Before), flat(got.Before), "before")
	assert.Equal(t, flat(want.Written), flat(got.Written), "written")
	want.Before, want.Written, got.Before, got.Written = nil, nil, nil, nil
	assert.Equal(t, want, got)
}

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

func TestChangeRecords_Tracking(t *testing.T) {
	t.Run("merge", func(t *testing.T) {
		f := newPRFixture(t, func(tl *autoscalingv1alpha1.Tailoring) { tl.Status.LastAnalysis.Replicas = ptr.To[int32](5) })
		created := f.stored(t).Status.Changes[0]
		assert.Nil(t, created.Replicas)
		f.git.MergePR(1, prMergedAt.Add(300*time.Millisecond), "abc")
		_, tl := f.check(t)
		require.Len(t, tl.Status.Changes, 1)
		got := tl.Status.Changes[0]
		assert.Equal(t, "merged", got.State)
		assert.True(t, got.MergedAt.Time.Equal(prMergedAt))
		assert.Equal(t, "abc", got.MergeCommitSHA)
		assert.Equal(t, ptr.To[int32](5), got.Replicas, "the replica count at the merge")
		assert.Equal(t, created.Before, got.Before)
		assert.Equal(t, created.Written, got.Written)
		assert.Equal(t, created.CreatedAt, got.CreatedAt)
	})

	t.Run("close and reopen", func(t *testing.T) {
		f := newPRFixture(t)
		f.git.SetPRState(1, "closed", false)
		_, tl := f.check(t)
		assert.Equal(t, "closed", tl.Status.Changes[0].State)
		f.git.SetPRState(1, "open", false)
		_, tl = f.check(t)
		assert.Equal(t, "open", tl.Status.Changes[0].State)
	})

	withoutRecord := func(state autoscalingv1alpha1.PRState) func(*autoscalingv1alpha1.Tailoring) {
		return func(tl *autoscalingv1alpha1.Tailoring) { tl.Status.Changes, tl.Status.PRState = nil, state }
	}
	for _, state := range []autoscalingv1alpha1.PRState{autoscalingv1alpha1.PRStateOpen, autoscalingv1alpha1.PRStateMerged} {
		t.Run("upgrade with a merged pull request, last seen "+string(state), func(t *testing.T) {
			f := newPRFixture(t, withoutRecord(state))
			f.git.MergePR(1, prMergedAt, "abc")
			_, tl := f.check(t)
			require.Len(t, tl.Status.Changes, 1)
			got := tl.Status.Changes[0]
			assert.Equal(t, "merged", got.State)
			assert.Equal(t, "abc", got.MergeCommitSHA)
			assert.Equal(t, tl.Status.LastPRUpdateTime.Unix(), got.CreatedAt.Unix())
			assert.Empty(t, got.Before)
			assert.Empty(t, got.Written)
			f.check(t)
			assert.Equal(t, 1, f.git.CallCount("GetPullRequest"), "recorded once")
		})
	}
	t.Run("upgrade with an open pull request", func(t *testing.T) {
		f := newPRFixture(t, withoutRecord(autoscalingv1alpha1.PRStateOpen))
		_, tl := f.check(t)
		assert.Empty(t, tl.Status.Changes, "its values are unknown and its merge has not happened")
	})
}

// TestChangeRecords_EarlierPullRequest covers a pull request that was merged
// or closed, and replaced by the next one, between two checks.
func TestChangeRecords_EarlierPullRequest(t *testing.T) {
	setup := func(t *testing.T, finish func(*prFixture)) *prFixture {
		f := newPRFixture(t)
		finish(f)
		f.update(t, func(tl *autoscalingv1alpha1.Tailoring) {
			f.reconciler.reconcileGitOps(context.Background(), tl, f.atelier, wbLive(), logr.Discard())
			require.Equal(t, 2, tl.Status.PRNumber)
		})
		return f
	}
	merge := func(f *prFixture) { f.git.MergePR(1, prMergedAt, "abc") }

	t.Run("merged", func(t *testing.T) {
		f := setup(t, merge)
		res, tl := f.check(t)
		assert.Equal(t, PRCheckInterval, res.RequeueAfter)
		assert.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)
		assert.Nil(t, tl.Status.MergedAt, "the status fields are about #2")
		require.Len(t, tl.Status.Changes, 2)
		assert.Equal(t, "open", tl.Status.Changes[0].State)
		assert.Equal(t, "merged", tl.Status.Changes[1].State)
		assert.Equal(t, "abc", tl.Status.Changes[1].MergeCommitSHA)
		f.check(t)
		assert.Equal(t, 1, f.git.CallCount("GetPullRequest 1"), "asked for once")
	})
	t.Run("deleted", func(t *testing.T) {
		f := setup(t, merge)
		f.update(t, func(tl *autoscalingv1alpha1.Tailoring) { tl.Status.Changes[1].PRNumber = 99 })
		_, tl := f.check(t)
		assert.Equal(t, "closed", tl.Status.Changes[1].State)
	})
	t.Run("found after the current one was merged", func(t *testing.T) {
		f := setup(t, merge)
		f.git.MergePR(2, prMergedAt.Add(time.Minute), "def")
		f.update(t, func(tl *autoscalingv1alpha1.Tailoring) {
			tl.Status.PRState, tl.Status.Changes[0].State = autoscalingv1alpha1.PRStateMerged, provider.StateMerged
		})
		res, tl := f.check(t)
		assert.Zero(t, res)
		assert.Equal(t, "merged", tl.Status.Changes[1].State)
	})
	t.Run("rate limit", func(t *testing.T) {
		f := setup(t, merge)
		res, err := f.tracker.handleEarlierCheckError(context.Background(),
			fmt.Errorf("check: %w", &provider.RateLimitError{ResetAt: f.now.Add(20 * time.Minute), Err: errors.New("403")}))
		require.NoError(t, err)
		assert.Equal(t, 20*time.Minute, res.RequeueAfter)
		res, err = f.tracker.Reconcile(context.Background(), ctrl.Request{NamespacedName: f.key})
		require.NoError(t, err)
		assert.Equal(t, 20*time.Minute, res.RequeueAfter)
		assert.Zero(t, f.git.CallCount("GetPullRequest"))
	})
}
