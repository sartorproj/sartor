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
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/provider/gitlab/gitlabtest"
)

// TestEnvtest_GitLab runs write-back and tracking with the GitLab provider
// against a fake GitLab, through the troubles one merge request can have.
func TestEnvtest_GitLab(t *testing.T) {
	const project = "acme/platform/gitops"
	e := newPREnv(t)
	ctx := t.Context()
	server := gitlabtest.New(t, "/gitlab", project, map[string]string{"manifests/web.yaml": prManifest})
	server.RedirectFormer = true

	ateliers := &autoscalingv1alpha1.AtelierList{}
	require.NoError(t, e.client.List(ctx, ateliers))
	require.Len(t, ateliers.Items, 1)
	atelier := &ateliers.Items[0]
	atelier.Spec.GitProvider.Type, atelier.Spec.GitProvider.BaseURL = autoscalingv1alpha1.GitProviderGitLab, server.BaseURL()
	require.NoError(t, e.client.Update(ctx, atelier))
	tl := e.stored(t)
	tl.Spec.WriteBack.Repository = project
	require.NoError(t, e.client.Update(ctx, tl))
	rotate := func(token string) {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "git", Namespace: "example"}}
		require.NoError(t, e.client.Get(ctx, client.ObjectKeyFromObject(secret), secret))
		secret.Data["token"] = []byte(token)
		require.NoError(t, e.client.Update(ctx, secret))
	}
	rotate(server.Token)

	now := time.Now()
	clock := func() time.Time { return now }
	analyzer := e.analyzer(clock)
	analyzer.NewGitProvider = nil
	tracker := &PullRequestReconciler{Client: e.client, ControllerNamespace: "example", now: clock}
	check := func() (*autoscalingv1alpha1.Tailoring, ctrl.Result, error) {
		result, err := tracker.Reconcile(ctx, ctrl.Request{NamespacedName: e.key})
		return e.stored(t), result, err
	}

	_, err := analyzer.Reconcile(ctx, ctrl.Request{NamespacedName: e.key})
	require.NoError(t, err)
	tl = e.stored(t)
	require.Equal(t, 1, tl.Status.PRNumber, "%+v", tl.Status.Conditions)
	url := server.BaseURL() + "/" + project + "/-/merge_requests/1"
	assert.Equal(t, url, tl.Status.PRUrl)
	assert.Equal(t, "Merge request !1: "+url, condition(tl, ConditionTypePRCreated).Message)
	require.Len(t, tl.Status.Changes, 1)
	assert.Equal(t, "gitlab", tl.Status.Changes[0].Provider)
	server.Do(func(p *gitlabtest.Project) {
		body := p.MergeRequests[0].Description
		assert.Contains(t, body, "Sartor will stop opening MRs for this workload")
		assert.NotContains(t, body, "PR")
		assert.Empty(t, p.MergeRequests[0].Commands)
	})

	tl, _, err = check()
	require.NoError(t, err)
	assert.Equal(t, "Merge request "+url+" is open", condition(tl, ConditionTypePRMerged).Message)

	t.Run("rotated token", func(t *testing.T) {
		server.Token = "second-token"
		tl, _, err := check()
		require.ErrorContains(t, err, "the GitLab token is invalid, expired or revoked")
		c := condition(tl, ConditionTypePRMerged)
		assert.Equal(t, ReasonPullRequestCheckFailed, c.Reason)
		assert.Contains(t, c.Message, "Merge request "+url+" could not be checked; the last known state is kept: ")
		assert.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)

		rotate("second-token")
		tl, _, err = check()
		require.NoError(t, err)
		assert.Equal(t, ReasonPullRequestOpen, reason(tl, ConditionTypePRMerged))
	})

	t.Run("not available", func(t *testing.T) {
		server.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
		tl, _, err := check()
		server.Intercept = nil
		require.ErrorContains(t, err, "GitLab is not available (status 500)")
		assert.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)
	})

	t.Run("rate limit", func(t *testing.T) {
		server.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
		tl, result, err := check()
		require.NoError(t, err)
		assert.InDelta(t, 600, result.RequeueAfter.Seconds(), 5)
		assert.Equal(t, ReasonRateLimited, reason(tl, ConditionTypePRMerged))
		assert.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)

		server.Intercept = nil
		before := len(server.Requests())
		_, _, err = check()
		require.NoError(t, err)
		assert.Len(t, server.Requests(), before, "all checks pause")
		now = now.Add(11 * time.Minute)
	})

	t.Run("renamed project", func(t *testing.T) {
		server.Rename("acme/new-home")
		tl, _, err := check()
		require.NoError(t, err)
		assert.Equal(t, url, tl.Status.PRUrl)
		assert.Equal(t, "Merge request "+url+" is open. Sartor found the project at acme/new-home: set spec.writeBack.repository to it",
			condition(tl, ConditionTypePRMerged).Message)

		tl.Spec.WriteBack.Repository = "acme/new-home"
		require.NoError(t, e.client.Update(ctx, tl))
		tl, _, err = check()
		require.NoError(t, err)
		assert.Equal(t, "Merge request "+url+" is open", condition(tl, ConditionTypePRMerged).Message)
	})

	t.Run("merged", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPut, server.BaseURL()+"/api/v4/projects/acme%2Fnew-home/merge_requests/1/merge", strings.NewReader("{}"))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+server.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := server.Client().Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		tl, result, err := check()
		require.NoError(t, err)
		assert.Zero(t, result.RequeueAfter)
		assert.Equal(t, autoscalingv1alpha1.PRStateMerged, tl.Status.PRState)
		require.Len(t, tl.Status.Changes, 1, "a rename makes no second record")
		change := tl.Status.Changes[0]
		assert.Equal(t, provider.StateMerged, change.State)
		assert.NotNil(t, change.MergedAt)
		server.Do(func(p *gitlabtest.Project) { assert.Equal(t, p.Head("main"), change.MergeCommitSHA) })
	})
}
