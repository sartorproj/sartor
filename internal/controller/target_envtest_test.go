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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

func (e *prEnv) addWorker(t *testing.T) {
	t.Helper()
	web := &appsv1.Deployment{}
	require.NoError(t, e.client.Get(t.Context(), e.key, web))
	require.NoError(t, e.client.Create(t.Context(), &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: e.key.Namespace}, Spec: web.Spec,
	}))
}

func (e *prEnv) retarget(t *testing.T, name string) {
	t.Helper()
	tl := e.stored(t)
	tl.Spec.Target.Name = name
	require.NoError(t, e.client.Update(t.Context(), tl))
}

func startAnalyzer(t *testing.T, e *prEnv) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	mgr, err := ctrl.NewManager(e.cfg, ctrl.Options{
		Scheme:     unitScheme(t),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	require.NoError(t, err)
	analyzer := e.analyzer(time.Now)
	analyzer.Client, analyzer.APIReader = mgr.GetClient(), mgr.GetAPIReader()
	require.NoError(t, analyzer.SetupWithManager(mgr))
	go func() { _ = mgr.Start(ctx) }()
}

// TestEnvtest_TargetChange changes the target while the controller runs.
func TestEnvtest_TargetChange(t *testing.T) {
	e := newPREnv(t)
	e.addWorker(t)
	startAnalyzer(t, e)
	analyzed := func(target string) *autoscalingv1alpha1.Tailoring {
		t.Helper()
		var tl *autoscalingv1alpha1.Tailoring
		require.Eventually(t, func() bool {
			tl = e.stored(t)
			return tl.Status.LastAnalysis != nil && tl.Status.ObservedTarget != nil && tl.Status.ObservedTarget.Name == target
		}, 20*time.Second, 50*time.Millisecond, "analysis of %s", target)
		return tl
	}
	first := analyzed("web")
	require.Equal(t, 1, first.Status.PRNumber, "%+v", first.Status.Conditions)

	e.retarget(t, "worker")
	tl := analyzed("worker")
	assert.Equal(t, ReasonOtherTargetPullRequest, reason(tl, ConditionTypeReady))
	assert.Equal(t, "web", tl.Status.Changes[0].Target.Name)
	time.Sleep(2 * time.Second)
	assert.Equal(t, tl.ResourceVersion, e.stored(t).ResourceVersion, "one analysis, and nothing repeats")
	assert.Equal(t, 1, e.git.Commits())

	e.retarget(t, "missing")
	require.Eventually(t, func() bool { return reason(e.stored(t), ConditionTypeReady) == ReasonTargetNotFound },
		20*time.Second, 50*time.Millisecond)
	assert.Nil(t, e.stored(t).Status.LastAnalysis)

	e.retarget(t, "web")
	assert.NotEqual(t, ReasonOtherTargetPullRequest, reason(analyzed("web"), ConditionTypeReady), "its pull request is still open")
	assert.Len(t, e.git.PullRequests(), 1)
}

// TestEnvtest_TargetChangeDuringTheGitWrite: the pull request must be recorded
// although the API server refuses the status of the older version.
func TestEnvtest_TargetChangeDuringTheGitWrite(t *testing.T) {
	e := newPREnv(t)
	e.addWorker(t)
	analyzer := e.analyzer(time.Now)
	analyzer.NewGitProvider = func(provider.Config) (provider.Provider, error) {
		if e.git.Commits() == 0 {
			e.retarget(t, "worker")
		}
		return e.git, nil
	}
	_, err := analyzer.Reconcile(t.Context(), ctrl.Request{NamespacedName: e.key})
	require.NoError(t, err)
	tl := e.stored(t)
	require.Len(t, tl.Status.Changes, 1)
	assert.Equal(t, "web", tl.Status.Changes[0].Target.Name)
	assert.Equal(t, "worker", tl.Spec.Target.Name)
	assert.True(t, tl.TargetChanged())

	_, err = analyzer.Reconcile(t.Context(), ctrl.Request{NamespacedName: e.key})
	require.NoError(t, err)
	assert.Equal(t, ReasonOtherTargetPullRequest, reason(e.stored(t), ConditionTypeReady))
	assert.Equal(t, 1, e.git.Commits())
}

// withoutTargetRecord installs the CRDs as they were before the target of an
// analysis was recorded.
func withoutTargetRecord(t *testing.T) func(*envtest.Environment) {
	t.Helper()
	options := envtest.CRDInstallOptions{Paths: crdPaths(), ErrorIfPathMissing: true}
	require.NoError(t, envtest.ReadCRDFiles(&options))
	for _, crd := range options.CRDs {
		if crd.Name != "tailorings.autoscaling.sartorproj.io" {
			continue
		}
		status := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties
		drop := func(properties map[string]apiextensionsv1.JSONSchemaProps, name string) {
			require.Contains(t, properties, name)
			delete(properties, name)
		}
		drop(status, "observedTarget")
		drop(status["changes"].Items.Schema.Properties, "target")
	}
	return func(env *envtest.Environment) { env.CRDDirectoryPaths, env.CRDs = nil, options.CRDs }
}

// TestEnvtest_TargetChangeWithTheOldCRD: a controller that is newer than the
// CRD can't record the target, but still must not mix two of them.
func TestEnvtest_TargetChangeWithTheOldCRD(t *testing.T) {
	e := newPREnv(t, withoutTargetRecord(t))
	e.addWorker(t)
	now := time.Now()
	analyzer := e.analyzer(func() time.Time { return now })
	reconcile := func() *autoscalingv1alpha1.Tailoring {
		t.Helper()
		_, err := analyzer.Reconcile(t.Context(), ctrl.Request{NamespacedName: e.key})
		require.NoError(t, err)
		return e.stored(t)
	}
	tl := reconcile()
	require.Equal(t, 1, tl.Status.PRNumber, "%+v", tl.Status.Conditions)
	assert.Nil(t, tl.Status.ObservedTarget)
	reconciled := reconcile()
	assert.Equal(t, reconcile().ResourceVersion, reconciled.ResourceVersion, "what can't be stored isn't stored again and again")

	e.retarget(t, "worker")
	assert.True(t, AnalysisTargetUnknown(reconcile()))
	now = now.Add(24 * time.Hour)
	tl = reconcile()
	assert.False(t, AnalysisTargetUnknown(tl))
	assert.Equal(t, ReasonOtherTargetPullRequest, reason(tl, ConditionTypeReady))
	assert.Equal(t, 1, e.git.Commits())
}
