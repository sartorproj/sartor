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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
)

const prManifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  template:
    spec:
      containers:
      - name: app
        resources:
          requests:
            cpu: "1"
            memory: 1Gi
`

// prEnv is an API server holding one Tailoring that writes to a fake Git provider.
type prEnv struct {
	cfg    *rest.Config
	client client.Client
	git    *fakegit.Provider
	key    client.ObjectKey
}

func newPREnv(t *testing.T, configure ...func(*envtest.Environment)) *prEnv {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; envtest binaries unavailable")
	}
	ctx := context.Background()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	for _, f := range configure {
		f(env)
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: unitScheme(t)})
	require.NoError(t, err)

	server, _ := fakePrometheus(t)
	require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "example"}}))
	require.NoError(t, c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "git", Namespace: "example"},
		Data:       map[string][]byte{"token": []byte("example")},
	}))
	for _, obj := range reconcileFixtures(server.URL) {
		switch o := obj.(type) {
		case *autoscalingv1alpha1.Atelier:
			o.Spec.GitProvider = autoscalingv1alpha1.GitProviderConfig{
				Type: autoscalingv1alpha1.GitProviderGitHub, SecretRef: corev1.SecretReference{Name: "git"},
			}
			o.Spec.PRSettings = &autoscalingv1alpha1.PRSettingsConfig{
				BaseBranch: "main", BranchPrefix: "sartor/", CooldownPeriod: autoscalingv1alpha1.NewDuration(time.Nanosecond),
			}
		case *autoscalingv1alpha1.Tailoring:
			o.Spec.Paused = false
		}
		require.NoError(t, c.Create(ctx, obj))
	}
	return &prEnv{
		cfg: cfg, client: c, git: fakegit.New("main", map[string]string{"manifests/web.yaml": prManifest}),
		key: client.ObjectKey{Namespace: "example", Name: "web"},
	}
}

func (e *prEnv) stored(t *testing.T) *autoscalingv1alpha1.Tailoring {
	t.Helper()
	tl := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, e.client.Get(context.Background(), e.key, tl))
	return tl
}

func (e *prEnv) newProvider(provider.Config) (provider.Provider, error) { return e.git, nil }

func (e *prEnv) analyzer(now func() time.Time) *TailoringReconciler {
	return &TailoringReconciler{
		Client: e.client, ControllerNamespace: "example", EnableGitWriteBack: true, NewGitProvider: e.newProvider,
		now: now, jitter: func(*autoscalingv1alpha1.Tailoring) float64 { return 0 },
	}
}

// TestEnvtest_PullRequestTracking runs the pull request controller against an
// API server through the life of two pull requests.
func TestEnvtest_PullRequestTracking(t *testing.T) {
	e := newPREnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// Pull request #1 is opened, and merged before tracking starts.
	now := time.Now()
	analyzer := e.analyzer(func() time.Time { return now })
	_, err := analyzer.Reconcile(ctx, ctrl.Request{NamespacedName: e.key})
	require.NoError(t, err)
	opened := e.stored(t)
	require.Equal(t, 1, opened.Status.PRNumber, "%+v", opened.Status.Conditions)
	e.git.MergePR(1, prMergedAt, "abc")

	mgr, err := ctrl.NewManager(e.cfg, ctrl.Options{
		Scheme:  unitScheme(t),
		Metrics: metricsserver.Options{BindAddress: "0"},
		Client:  client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}},
		// The other tests in this package register controllers with the same names.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	require.NoError(t, err)
	require.NoError(t, (&PullRequestReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), ControllerNamespace: "example",
		CheckInterval: 100 * time.Millisecond, closedInterval: 100 * time.Millisecond, NewGitProvider: e.newProvider,
	}).SetupWithManager(mgr))
	go func() { _ = mgr.Start(ctx) }()

	waitFor := func(desc string, state autoscalingv1alpha1.PRState, ignored bool, wantReason string) *autoscalingv1alpha1.Tailoring {
		t.Helper()
		var tl *autoscalingv1alpha1.Tailoring
		require.Eventually(t, func() bool {
			tl = e.stored(t)
			return tl.Status.PRState == state && tl.Status.Ignored == ignored && reason(tl, ConditionTypePRMerged) == wantReason
		}, 20*time.Second, 50*time.Millisecond, desc)
		return tl
	}

	tl := waitFor("merge found at start", autoscalingv1alpha1.PRStateMerged, false, ReasonPullRequestMerged)
	assert.True(t, tl.Status.MergedAt.Time.Equal(prMergedAt))
	assert.Equal(t, opened.Status.LastAnalysis, tl.Status.LastAnalysis)
	assert.Equal(t, "Created", reason(tl, ConditionTypePRCreated))
	require.Len(t, tl.Status.Changes, 1)
	change := tl.Status.Changes[0]
	assert.Equal(t, "merged", change.State)
	assert.Equal(t, "github", change.Provider)
	assert.Equal(t, "abc", change.MergeCommitSHA)
	assert.True(t, change.MergedAt.Time.Equal(prMergedAt))
	require.Len(t, change.Before, 1)
	assert.Equal(t, "1", change.Before[0].Requests.CPU.String())
	require.Len(t, change.Written, 1)
	assert.Equal(t, opened.Status.Changes[0].Written, change.Written)
	calls := e.git.CallCount("GetPullRequest")
	time.Sleep(time.Second)
	assert.Equal(t, calls, e.git.CallCount("GetPullRequest"), "a merged pull request is not polled")

	// The next analysis opens #2, which the controller picks up by itself.
	now = now.Add(24 * time.Hour)
	_, err = analyzer.Reconcile(ctx, ctrl.Request{NamespacedName: e.key})
	require.NoError(t, err)
	tl = waitFor("new pull request", autoscalingv1alpha1.PRStateOpen, false, ReasonPullRequestOpen)
	require.Equal(t, 2, tl.Status.PRNumber)
	assert.Nil(t, tl.Status.MergedAt)

	e.git.SetPRState(2, "closed", false)
	waitFor("closed", autoscalingv1alpha1.PRStateClosed, false, ReasonPullRequestClosed)
	e.git.SetLabels(2, SartorIgnoreLabel)
	waitFor("labeled after closing", autoscalingv1alpha1.PRStateClosed, true, ReasonIgnored)

	now = now.Add(24 * time.Hour)
	_, err = analyzer.Reconcile(ctx, ctrl.Request{NamespacedName: e.key})
	require.NoError(t, err)
	assert.Equal(t, ReasonIgnored, reason(e.stored(t), ConditionTypeReady))
	assert.Len(t, e.git.PullRequests(), 2, "an ignored Tailoring gets no new pull request")

	e.git.SetLabels(2)
	waitFor("label removed", autoscalingv1alpha1.PRStateClosed, false, ReasonPullRequestClosed)
	e.git.SetPRState(2, "open", false)
	tl = waitFor("reopened", autoscalingv1alpha1.PRStateOpen, false, ReasonPullRequestOpen)
	require.Len(t, tl.Status.Changes, 2)
	assert.Equal(t, "open", tl.Status.Changes[0].State)
	require.NotNil(t, tl.Status.Changes[1].Verification)
	assert.Equal(t, autoscalingv1alpha1.VerificationInconclusive, tl.Status.Changes[1].Verification.Phase, "never rolled out")
	change.Verification = tl.Status.Changes[1].Verification
	assert.Equal(t, change, tl.Status.Changes[1])

	// A pull request from before records were kept: the API server must accept
	// its empty value lists.
	e.git.MergePR(2, prMergedAt, "def")
	waitFor("second merge", autoscalingv1alpha1.PRStateMerged, false, ReasonPullRequestMerged)
	require.NoError(t, e.client.Status().Patch(ctx, tl, client.RawPatch(types.MergePatchType, []byte(`{"status":{"changes":null,"prState":"open"}}`))))
	tl = waitFor("merge without a record", autoscalingv1alpha1.PRStateMerged, false, ReasonPullRequestMerged)
	require.Len(t, tl.Status.Changes, 1)
	assert.Equal(t, "def", tl.Status.Changes[0].MergeCommitSHA)
	assert.Empty(t, tl.Status.Changes[0].Before)
	assert.Empty(t, tl.Status.Changes[0].Written)
}

// TestEnvtest_PullRequestPatchDuringAnalysis checks that a merge recorded while
// an analysis runs costs a rerun, but neither state nor a second pull request.
func TestEnvtest_PullRequestPatchDuringAnalysis(t *testing.T) {
	e := newPREnv(t)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: e.key}
	now := time.Now()
	analyzer := e.analyzer(func() time.Time { return now })
	tracker := &PullRequestReconciler{Client: e.client, ControllerNamespace: "example", NewGitProvider: e.newProvider}

	_, err := analyzer.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, e.stored(t).Status.PRNumber)

	now = now.Add(24 * time.Hour)
	e.git.MergePR(1, prMergedAt, "abc")
	analyzer.NewGitProvider = func(provider.Config) (provider.Provider, error) {
		_, err := tracker.Reconcile(ctx, req)
		return e.git, err
	}
	_, err = analyzer.Reconcile(ctx, req)
	require.True(t, errors.IsConflict(err), "%v", err)
	tl := e.stored(t)
	assert.Equal(t, autoscalingv1alpha1.PRStateMerged, tl.Status.PRState, "the merge is not overwritten")
	assert.Equal(t, 1, tl.Status.PRNumber)

	// controller-runtime reruns the analysis after the conflict.
	_, err = analyzer.Reconcile(ctx, req)
	require.NoError(t, err)
	tl = e.stored(t)
	assert.Equal(t, 2, tl.Status.PRNumber)
	assert.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)
	assert.Nil(t, tl.Status.MergedAt)
	assert.Len(t, e.git.PullRequests(), 2)
	assert.Equal(t, 2, e.git.Commits())
}
