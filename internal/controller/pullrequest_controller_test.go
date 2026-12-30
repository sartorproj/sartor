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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
)

var prMergedAt = time.Date(2026, 3, 4, 10, 30, 0, 0, time.UTC)

// prFixture is a Tailoring whose write-back opened pull request #1.
type prFixture struct {
	*wbFixture
	tracker *PullRequestReconciler
	atelier *autoscalingv1alpha1.Atelier
	key     client.ObjectKey
	now     time.Time
}

func newPRFixture(t *testing.T, mutate ...func(*autoscalingv1alpha1.Tailoring)) *prFixture {
	t.Helper()
	ctx := context.Background()
	atelier := wbAtelier("http://unused", wbControllerNS)
	tl := wbTailoring("130m")
	f := &prFixture{
		wbFixture: newWBFixture(t, true, atelier), atelier: atelier,
		key: client.ObjectKeyFromObject(tl), now: prMergedAt.Add(24 * time.Hour),
	}
	f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
	require.Equal(t, 1, tl.Status.PRNumber)
	for _, m := range mutate {
		m(tl)
	}
	require.NoError(t, f.client.Create(ctx, tl))
	f.factoryN = 0

	f.tracker = &PullRequestReconciler{
		Client: f.reader, ControllerNamespace: wbControllerNS, NewGitProvider: f.reconciler.NewGitProvider,
		now: func() time.Time { return f.now },
	}
	return f
}

func (f *prFixture) stored(t *testing.T) *autoscalingv1alpha1.Tailoring {
	t.Helper()
	tl := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, f.client.Get(context.Background(), f.key, tl))
	return tl
}

func (f *prFixture) check(t *testing.T) (ctrl.Result, *autoscalingv1alpha1.Tailoring) {
	t.Helper()
	res, err := f.tracker.Reconcile(context.Background(), ctrl.Request{NamespacedName: f.key})
	require.NoError(t, err)
	return res, f.stored(t)
}

func (f *prFixture) update(t *testing.T, mutate func(*autoscalingv1alpha1.Tailoring)) {
	t.Helper()
	tl := f.stored(t)
	mutate(tl)
	require.NoError(t, f.client.Status().Update(context.Background(), tl))
}

func requirePRMerged(t *testing.T, tl *autoscalingv1alpha1.Tailoring, status metav1.ConditionStatus, reason string) *metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(tl.Status.Conditions, ConditionTypePRMerged)
	require.NotNil(t, c)
	assert.Equal(t, status, c.Status)
	assert.Equal(t, reason, c.Reason)
	return c
}

func TestPullRequestReconciler_States(t *testing.T) {
	tests := []struct {
		name        string
		change      func(*prFixture)
		wantState   autoscalingv1alpha1.PRState
		wantIgnored bool
		wantStatus  metav1.ConditionStatus
		wantReason  string
		wantRequeue time.Duration
	}{
		{name: "open", change: func(*prFixture) {}, wantState: autoscalingv1alpha1.PRStateOpen,
			wantStatus: metav1.ConditionFalse, wantReason: ReasonPullRequestOpen, wantRequeue: PRCheckInterval},
		{name: "the label has no effect while open", change: func(f *prFixture) { f.git.SetLabels(1, SartorIgnoreLabel) },
			wantState: autoscalingv1alpha1.PRStateOpen, wantStatus: metav1.ConditionFalse, wantReason: ReasonPullRequestOpen,
			wantRequeue: PRCheckInterval},
		{name: "merged", change: func(f *prFixture) { f.git.MergePR(1, prMergedAt, "abc") }, wantState: autoscalingv1alpha1.PRStateMerged,
			wantStatus: metav1.ConditionTrue, wantReason: ReasonPullRequestMerged},
		{name: "the label has no effect once merged", change: func(f *prFixture) {
			f.git.SetLabels(1, SartorIgnoreLabel)
			f.git.MergePR(1, prMergedAt, "abc")
		}, wantState: autoscalingv1alpha1.PRStateMerged, wantStatus: metav1.ConditionTrue, wantReason: ReasonPullRequestMerged},
		{name: "closed", change: func(f *prFixture) { f.git.SetPRState(1, "closed", false, "wontfix") },
			wantState: autoscalingv1alpha1.PRStateClosed, wantStatus: metav1.ConditionFalse, wantReason: ReasonPullRequestClosed,
			wantRequeue: time.Hour},
		{name: "closed with the label", change: func(f *prFixture) { f.git.SetPRState(1, "closed", false, SartorIgnoreLabel) },
			wantState: autoscalingv1alpha1.PRStateClosed, wantIgnored: true, wantStatus: metav1.ConditionFalse, wantReason: ReasonIgnored,
			wantRequeue: time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newPRFixture(t)
			before := f.stored(t)
			tt.change(f)
			res, tl := f.check(t)

			assert.Equal(t, tt.wantRequeue, res.RequeueAfter)
			assert.Equal(t, tt.wantState, tl.Status.PRState)
			assert.Equal(t, tt.wantIgnored, tl.Status.Ignored)
			c := requirePRMerged(t, tl, tt.wantStatus, tt.wantReason)
			assert.Contains(t, c.Message, tl.Status.PRUrl)
			if tt.wantState == autoscalingv1alpha1.PRStateMerged {
				require.NotNil(t, tl.Status.MergedAt)
				assert.True(t, tl.Status.MergedAt.Time.Equal(prMergedAt), "the provider's merge time, not the time of the check")
			} else {
				assert.Nil(t, tl.Status.MergedAt)
			}
			assert.Equal(t, 1, f.git.CallCount("GetPullRequest"), "one provider call per check")

			// Everything the analysis wrote stays.
			assert.Equal(t, before.Status.LastPRUpdateTime, tl.Status.LastPRUpdateTime)
			assert.Equal(t, before.Status.LastAnalysis, tl.Status.LastAnalysis)
			assert.Equal(t, "Created", reason(tl, ConditionTypePRCreated))
			assert.Equal(t, "Ready", reason(tl, ConditionTypeReady))

			_, again := f.check(t)
			assert.Equal(t, tl.ResourceVersion, again.ResourceVersion, "an unchanged state is not written again")
		})
	}
}

func TestPullRequestReconciler_Lifecycle(t *testing.T) {
	ctx := context.Background()
	f := newPRFixture(t)

	f.git.SetPRState(1, "closed", false, SartorIgnoreLabel)
	_, tl := f.check(t)
	require.True(t, tl.Status.Ignored)

	calls := len(f.git.Calls)
	f.reconciler.reconcileGitOps(ctx, tl, f.atelier, wbLive(), logr.Discard())
	assert.Len(t, f.git.Calls, calls, "an ignored Tailoring is not written back")
	assert.Equal(t, ReasonIgnored, reason(tl, ConditionTypeReady))
	assert.True(t, meta.IsStatusConditionTrue(tl.Status.Conditions, ConditionTypeReady))

	f.git.SetPRState(1, "open", false)
	res, tl := f.check(t)
	assert.Equal(t, PRCheckInterval, res.RequeueAfter)
	assert.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)
	assert.False(t, tl.Status.Ignored, "reopening re-enables the workload, with or without the label")

	f.git.SetPRState(1, "closed", false)
	_, tl = f.check(t)
	require.True(t, tl.Status.Ignored)
	f.git.SetLabels(1)
	_, tl = f.check(t)
	assert.False(t, tl.Status.Ignored, "removing the label re-enables the workload")
	assert.Equal(t, autoscalingv1alpha1.PRStateClosed, tl.Status.PRState)

	f.git.MergePR(1, prMergedAt, "abc")
	_, tl = f.check(t)
	require.Equal(t, autoscalingv1alpha1.PRStateMerged, tl.Status.PRState)
	calls = f.git.CallCount("GetPullRequest")
	res, _ = f.check(t)
	assert.Zero(t, res)
	assert.Equal(t, calls, f.git.CallCount("GetPullRequest"), "a merged pull request is not checked again")

	// The base branch still holds the old values, so the next write-back opens #2.
	f.update(t, func(tl *autoscalingv1alpha1.Tailoring) {
		f.reconciler.reconcileGitOps(ctx, tl, f.atelier, wbLive(), logr.Discard())
	})
	tl = f.stored(t)
	assert.Equal(t, 2, tl.Status.PRNumber)
	assert.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)
	assert.Nil(t, tl.Status.MergedAt)
	assert.Nil(t, meta.FindStatusCondition(tl.Status.Conditions, ConditionTypePRMerged), "the condition was about #1")
	_, tl = f.check(t)
	assert.Contains(t, requirePRMerged(t, tl, metav1.ConditionFalse, ReasonPullRequestOpen).Message, "/pull/2")
}

func TestPullRequestReconciler_NoProviderCall(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*autoscalingv1alpha1.Tailoring)
	}{
		{"paused", func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Paused = true }},
		{"no pull request", func(tl *autoscalingv1alpha1.Tailoring) {
			tl.Status.PRNumber, tl.Status.PRUrl, tl.Status.PRState = 0, "", ""
		}},
		{"merged", func(tl *autoscalingv1alpha1.Tailoring) {
			tl.Status.PRState = autoscalingv1alpha1.PRStateMerged
			tl.Status.Changes[0].State = provider.StateMerged
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newPRFixture(t, tt.mutate)
			before := f.stored(t)
			secrets := len(f.reader.secrets)
			res, tl := f.check(t)
			assert.Zero(t, res)
			assert.Zero(t, f.factoryN)
			assert.Len(t, f.reader.secrets, secrets, "Git credentials are not read")
			assert.Equal(t, before, tl)
		})
	}

	t.Run("deleted Tailoring", func(t *testing.T) {
		f := newPRFixture(t)
		require.NoError(t, f.client.Delete(context.Background(), f.stored(t)))
		res, err := f.tracker.Reconcile(context.Background(), ctrl.Request{NamespacedName: f.key})
		require.NoError(t, err)
		assert.Zero(t, res)
		assert.Zero(t, f.factoryN)
	})
}

func TestPullRequestReconciler_FailuresKeepLastKnownState(t *testing.T) {
	ignored := func(tl *autoscalingv1alpha1.Tailoring) {
		tl.Status.PRState, tl.Status.Ignored = autoscalingv1alpha1.PRStateClosed, true
	}
	tests := []struct {
		name        string
		setup       func(*prFixture)
		wantErr     bool
		wantReason  string
		wantMessage string
		wantRequeue time.Duration
	}{
		{name: "provider error", setup: func(f *prFixture) { f.git.FailGetPullRequest(errors.New("server exploded")) },
			wantErr: true, wantReason: ReasonPullRequestCheckFailed, wantMessage: "server exploded"},
		{name: "deleted pull request", setup: func(f *prFixture) {
			f.git.FailGetPullRequest(fmt.Errorf("pull request 1: %w", provider.ErrNotFound))
		}, wantReason: ReasonPullRequestNotFound, wantMessage: "was not found", wantRequeue: time.Hour},
		{name: "same number in another repository", setup: func(f *prFixture) {
			tl := &autoscalingv1alpha1.Tailoring{}
			_ = f.client.Get(context.Background(), f.key, tl)
			tl.Status.PRUrl = "https://github.example/acme/old/pull/1"
			_ = f.client.Status().Update(context.Background(), tl)
			f.git.MergePR(1, prMergedAt, "abc")
		}, wantReason: ReasonPullRequestNotFound, wantMessage: "https://github.example/acme/gitops/pull/1", wantRequeue: time.Hour},
		{name: "rate limit", setup: func(f *prFixture) {
			f.git.FailGetPullRequest(fmt.Errorf("get: %w", &provider.RateLimitError{ResetAt: f.now.Add(20 * time.Minute), Err: errors.New("403")}))
		}, wantReason: ReasonRateLimited, wantMessage: "2026-03-05T10:50:00Z", wantRequeue: 20 * time.Minute},
		{name: "invalid repository", setup: func(f *prFixture) {
			tl := &autoscalingv1alpha1.Tailoring{}
			_ = f.client.Get(context.Background(), f.key, tl)
			tl.Spec.WriteBack.Repository = "nonsense"
			_ = f.client.Update(context.Background(), tl)
		}, wantErr: true, wantReason: ReasonPullRequestCheckFailed, wantMessage: "nonsense"},
		{name: "missing Atelier", setup: func(f *prFixture) { _ = f.client.Delete(context.Background(), f.atelier) },
			wantErr: true, wantReason: ReasonPullRequestCheckFailed, wantMessage: "no Atelier found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newPRFixture(t, ignored)
			tt.setup(f)
			res, err := f.tracker.Reconcile(context.Background(), ctrl.Request{NamespacedName: f.key})
			assert.Equal(t, tt.wantErr, err != nil, "%v", err)
			assert.Equal(t, tt.wantRequeue, res.RequeueAfter)

			tl := f.stored(t)
			assert.Equal(t, autoscalingv1alpha1.PRStateClosed, tl.Status.PRState)
			assert.True(t, tl.Status.Ignored)
			assert.Nil(t, tl.Status.MergedAt)
			c := requirePRMerged(t, tl, metav1.ConditionUnknown, tt.wantReason)
			assert.Contains(t, c.Message, tt.wantMessage)
		})
	}

	t.Run("a known condition status is kept and recovers", func(t *testing.T) {
		f := newPRFixture(t)
		f.check(t)
		f.git.FailGetPullRequest(errors.New("server exploded"))
		_, err := f.tracker.Reconcile(context.Background(), ctrl.Request{NamespacedName: f.key})
		require.ErrorContains(t, err, "server exploded")
		requirePRMerged(t, f.stored(t), metav1.ConditionFalse, ReasonPullRequestCheckFailed)
		f.git.FailGetPullRequest(nil)
		_, tl := f.check(t)
		requirePRMerged(t, tl, metav1.ConditionFalse, ReasonPullRequestOpen)
	})
}

func TestPullRequestReconciler_RateLimitPausesAllChecks(t *testing.T) {
	f := newPRFixture(t)
	other := f.stored(t)
	other.ObjectMeta = metav1.ObjectMeta{Name: "other", Namespace: f.key.Namespace}
	require.NoError(t, f.client.Create(context.Background(), other))
	otherReq := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(other)}

	f.git.FailGetPullRequest(&provider.RateLimitError{ResetAt: f.now.Add(20 * time.Minute), Err: errors.New("403")})
	f.check(t)
	f.git.FailGetPullRequest(nil)

	f.now = f.now.Add(5 * time.Minute)
	res, err := f.tracker.Reconcile(context.Background(), otherReq)
	require.NoError(t, err)
	assert.Equal(t, 15*time.Minute, res.RequeueAfter)
	assert.Equal(t, 1, f.git.CallCount("GetPullRequest"), "the other Tailoring shares the exhausted credentials")

	f.now = f.now.Add(15 * time.Minute)
	res, err = f.tracker.Reconcile(context.Background(), otherReq)
	require.NoError(t, err)
	assert.Equal(t, PRCheckInterval, res.RequeueAfter)
	assert.Equal(t, 2, f.git.CallCount("GetPullRequest"))
}

func TestPullRequestReconciler_PauseChecksBounds(t *testing.T) {
	now := prMergedAt
	r := &PullRequestReconciler{CheckInterval: 10 * time.Minute, now: func() time.Time { return now }}
	for name, tt := range map[string]struct {
		resetAt time.Time
		want    time.Duration
	}{
		"unknown reset":   {time.Time{}, 10 * time.Minute},
		"already over":    {now.Add(-time.Hour), time.Minute},
		"within bounds":   {now.Add(30 * time.Minute), 30 * time.Minute},
		"far away":        {now.Add(48 * time.Hour), time.Hour},
		"in a few second": {now.Add(3 * time.Second), time.Minute},
	} {
		assert.Equal(t, tt.want, r.pauseChecks(tt.resetAt).Sub(now), name)
	}
	r.CheckInterval = 3 * time.Hour
	assert.Equal(t, 3*time.Hour, r.slowInterval(), "closed pull requests are never checked more often than open ones")
}

// TestPullRequestReconciler_ConcurrentWrites changes the Tailoring between the
// read and the patch, as a running analysis does.
func TestPullRequestReconciler_ConcurrentWrites(t *testing.T) {
	analyzed := func(tl *autoscalingv1alpha1.Tailoring) {
		tl.Status.TargetFound = true
		meta.SetStatusCondition(&tl.Status.Conditions, metav1.Condition{
			Type: ConditionTypeAnalyzed, Status: metav1.ConditionTrue, Reason: "AnalysisComplete",
		})
	}

	t.Run("a conflicting patch is redone on the new status", func(t *testing.T) {
		f := newPRFixture(t)
		f.git.MergePR(1, prMergedAt, "abc")
		patches := 0
		var body map[string]any
		f.tracker.Client = interceptor.NewClient(f.client.(client.WithWatch), interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if patches++; patches == 1 {
					f.update(t, analyzed)
				}
				data, err := patch.Data(obj)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(data, &body))
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		})
		_, tl := f.check(t)
		assert.Equal(t, 2, patches)
		assert.Equal(t, autoscalingv1alpha1.PRStateMerged, tl.Status.PRState)
		assert.True(t, tl.Status.TargetFound)
		assert.Equal(t, "AnalysisComplete", reason(tl, ConditionTypeAnalyzed), "conditions of the analysis survive")

		fields := slices.Collect(maps.Keys(body["status"].(map[string]any)))
		assert.ElementsMatch(t, []string{"prState", "mergedAt", "changes", "conditions"}, fields, "the patch holds only pull request fields")
		assert.NotEmpty(t, body["metadata"].(map[string]any)["resourceVersion"])
	})

	t.Run("a result about the previous pull request is dropped", func(t *testing.T) {
		f := newPRFixture(t)
		f.git.MergePR(1, prMergedAt, "abc")
		newProvider := f.tracker.NewGitProvider
		f.tracker.NewGitProvider = func(cfg provider.Config) (provider.Provider, error) {
			f.update(t, func(tl *autoscalingv1alpha1.Tailoring) {
				tl.Status.PRNumber, tl.Status.PRUrl = 2, "https://github.example/acme/gitops/pull/2"
			})
			return newProvider(cfg)
		}
		_, tl := f.check(t)
		assert.Equal(t, 2, tl.Status.PRNumber)
		assert.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)
		assert.Nil(t, tl.Status.MergedAt)
	})
}

func TestPullRequestPredicates(t *testing.T) {
	p := pullRequestPredicates()
	base := wbTailoring("130m")
	base.Status.PRNumber, base.Status.PRState = 1, autoscalingv1alpha1.PRStateOpen
	tests := []struct {
		name   string
		mutate func(*autoscalingv1alpha1.Tailoring)
		want   bool
	}{
		{"new pull request", func(tl *autoscalingv1alpha1.Tailoring) { tl.Status.PRNumber = 2 }, true},
		{"new state", func(tl *autoscalingv1alpha1.Tailoring) { tl.Status.PRState = autoscalingv1alpha1.PRStateClosed }, true},
		{"unpaused", func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Paused = true }, true},
		{"analysis", func(tl *autoscalingv1alpha1.Tailoring) { tl.Status.LastAnalysis = nil }, false},
		{"condition", func(tl *autoscalingv1alpha1.Tailoring) {
			setPRMerged(&tl.Status, metav1.ConditionFalse, ReasonPullRequestOpen, "")
		}, false},
	}
	for _, tt := range tests {
		changed := base.DeepCopy()
		tt.mutate(changed)
		assert.Equal(t, tt.want, p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: changed}), tt.name)
	}
	assert.True(t, p.Create(event.CreateEvent{Object: base}), "existing pull requests are checked at start")
	assert.False(t, p.Update(event.UpdateEvent{}))
}

func TestRecordWriteBack_PullRequestFields(t *testing.T) {
	r := &TailoringReconciler{}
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

// TestGitHubErrorsHaveNoToken: the reason of a failure is reported without the
// token, both of a write-back and of a pull request check.
func TestGitHubErrorsHaveNoToken(t *testing.T) {
	for name, tt := range map[string]struct {
		status  int
		headers map[string]string
		reason  string
		logged  string
	}{
		"refused":      {status: http.StatusForbidden, reason: ReasonPullRequestCheckFailed},
		"not found":    {status: http.StatusNotFound, reason: ReasonPullRequestNotFound, logged: "Pull request not found"},
		"rate limited": {status: http.StatusForbidden, headers: map[string]string{"Retry-After": "60", "X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1"}, reason: ReasonRateLimited, logged: "rate limit reached"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tt.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tt.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "no access with " + strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")})
			}))
			defer server.Close()
			f := newPRFixture(t, func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.WriteBack.Repository = "acme/gitops" })
			f.atelier.Spec.GitProvider.BaseURL = server.URL
			stored := &autoscalingv1alpha1.Atelier{}
			require.NoError(t, f.client.Get(t.Context(), client.ObjectKeyFromObject(f.atelier), stored))
			stored.Spec.GitProvider.BaseURL = server.URL
			require.NoError(t, f.client.Update(t.Context(), stored))
			f.reconciler.NewGitProvider, f.tracker.NewGitProvider = nil, nil

			var logs strings.Builder
			logger := funcr.New(func(_, args string) { logs.WriteString(args + "\n") }, funcr.Options{})
			written := wbTailoring("150m")
			written.Spec.WriteBack.Repository = "acme/gitops"
			f.reconciler.reconcileGitOps(t.Context(), written, f.atelier, wbLive(), logger)
			assert.Equal(t, reasonWriteBackFailed, reason(written, ConditionTypeReady))
			assert.Contains(t, logs.String(), "Git write-back failed")
			for _, condition := range []string{ConditionTypeReady, ConditionTypePRCreated} {
				assert.Contains(t, meta.FindStatusCondition(written.Status.Conditions, condition).Message, "no access with REDACTED")
			}

			_, err := f.tracker.Reconcile(log.IntoContext(t.Context(), logger), ctrl.Request{NamespacedName: f.key})
			if err != nil {
				logger.Error(err, "Reconciler error")
			}
			checked := f.stored(t)
			c := requirePRMerged(t, checked, metav1.ConditionUnknown, tt.reason)
			if tt.reason == ReasonPullRequestCheckFailed {
				assert.Contains(t, c.Message, "no access with REDACTED")
			}
			assert.Contains(t, logs.String(), tt.logged)

			for where, value := range map[string]any{"write-back": written, "check": checked, "log": logs.String()} {
				text, err := json.Marshal(value)
				require.NoError(t, err)
				assert.NotContains(t, string(text), "ghp_test", where)
			}
		})
	}
}
