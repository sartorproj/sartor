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

package engine

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	gfake "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/store"
)

const triggerPath = "apps/api.yaml"

const triggeredFile = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
      - name: api
        resources:
          requests: {cpu: 500m, memory: 1Gi}
---
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: api
spec:
  scaleTargetRef: {name: api}
  minReplicaCount: 2
  triggers:
    - type: cpu
      metadata: {type: Utilization, value: "70"}
`

// recordingLog is a GitLog that notes every write and read.
type recordingLog struct {
	begins      int
	corrections []bool
	reads       int
}

func (l *recordingLog) Begin(
	_ context.Context, _ *autoscalingv1alpha1.Tailoring, _ writeback.Request, correction bool,
) (Begun, error) {
	l.begins++
	l.corrections = append(l.corrections, correction)
	return Begun{}, nil
}

func (l *recordingLog) End(context.Context, error) time.Time { return time.Time{} }

func (l *recordingLog) Read(_ context.Context, read func() error) error {
	l.reads++
	return read()
}

func triggerEngine(t *testing.T, p *gfake.Provider, log GitLog, wish *TriggerWish) (*Engine, *autoscalingv1alpha1.Tailoring, *collected) {
	t.Helper()
	now := time.Date(2026, 3, 12, 8, 0, 0, 0, time.UTC)
	client := fake.NewClientBuilder().WithScheme(wbScheme(t)).WithObjects(
		wbAtelier("", wbControllerNS),
		&autoscalingv1alpha1.FitProfile{ObjectMeta: metav1.ObjectMeta{Name: "balanced", Namespace: wbAppNS}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "github-token", Namespace: wbControllerNS},
			Data:       map[string][]byte{"token": []byte("x")},
		},
	).Build()
	e := &Engine{
		Store: store.Kubernetes{Client: client}, Cluster: client,
		ControllerNamespace: wbControllerNS, EnableGitWriteBack: true, ClusterName: "east",
		GitLog:         log,
		Now:            func() time.Time { return now },
		NewGitProvider: func(provider.Config) (provider.Provider, error) { return p, nil },
		ForecastTrigger: func(context.Context, *autoscalingv1alpha1.Tailoring, autoscalingv1alpha1.ForecastMode) (*TriggerWish, error) {
			return wish, nil
		},
	}
	tl := wbTailoring("500m")
	tl.Spec.WriteBack = autoscalingv1alpha1.WriteBackConfig{
		Repository: "https://github.com/acme/gitops.git", Path: triggerPath,
		Type: autoscalingv1alpha1.WriteBackTypeRaw,
	}
	tl.Status.LastAnalysis.Containers[0].Recommended.Requests = &autoscalingv1alpha1.ResourceValues{CPU: q("500m")}
	c := &collected{
		atelier: wbAtelier("", wbControllerNS),
		view: &analysis.WorkloadView{Current: map[string]autoscalingv1alpha1.ResourceRequirements{
			"api": {Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("500m"), Memory: q("1Gi")}},
		}},
	}
	return e, tl, c
}

func addWish() *TriggerWish {
	return &TriggerWish{
		Want: TriggerAdd, ScaledObject: "api",
		URL: "http://sartor-forecast.agent.svc:8082/v1/payments/api", MinReplicas: 2, LiveOnly: true,
		LeadMinutes: 15,
	}
}

func TestForecastTriggerStep_AddsAndKeeps(t *testing.T) {
	ctx := context.Background()
	p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
	log := &recordingLog{}
	e, tl, c := triggerEngine(t, p, log, addWish())

	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	rec := tl.Status.ForecastTrigger
	require.NotNil(t, rec)
	assert.Equal(t, autoscalingv1alpha1.ForecastTriggerProposed, rec.State)
	assert.Equal(t, tl.Status.PRNumber, rec.PRNumber)
	require.NotNil(t, rec.FallbackReplicas)
	assert.EqualValues(t, 2, *rec.FallbackReplicas)
	assert.Equal(t, 1, log.begins, "the write went through the GitLog")
	assert.Positive(t, log.reads, "the reads went through the GitLog")
	content, _ := p.File(tl.Status.BranchName, triggerPath)
	assert.Contains(t, content, "type: metrics-api")
	assert.Contains(t, content, "failureThreshold: 3")
	assert.Equal(t, "chore(sartor): let KEDA scale ScaledObject payments/api on the forecast of the cpu load in east",
		p.PullRequests()[0].Title, "a new trigger with a fallback is a new trigger")

	commits := p.Commits()
	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	assert.Equal(t, commits, p.Commits(), "a second analysis writes nothing")
	assert.Equal(t, autoscalingv1alpha1.ForecastTriggerProposed, tl.Status.ForecastTrigger.State)

	// Turned off: the trigger comes out of the open pull request, record gone.
	e.ForecastTrigger = func(context.Context, *autoscalingv1alpha1.Tailoring, autoscalingv1alpha1.ForecastMode) (*TriggerWish, error) {
		return &TriggerWish{Want: TriggerRemove, ScaledObject: "api"}, nil
	}
	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	assert.Nil(t, tl.Status.ForecastTrigger)
	content, _ = p.File(tl.Status.BranchName, triggerPath)
	assert.Equal(t, triggeredFile, content)
}

func TestForecastTriggerStep_HandRemoved(t *testing.T) {
	ctx := context.Background()
	p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
	e, tl, c := triggerEngine(t, p, nil, addWish())
	tl.Status.ForecastTrigger = &autoscalingv1alpha1.ForecastTrigger{
		ScaledObject: "api", State: autoscalingv1alpha1.ForecastTriggerInGit,
	}

	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	rec := tl.Status.ForecastTrigger
	require.NotNil(t, rec)
	assert.Equal(t, autoscalingv1alpha1.ForecastTriggerRemoved, rec.State)
	assert.Equal(t, "RemovedByHand", rec.Reason)
	assert.Equal(t, 0, p.Commits(), "nothing is added again")
	assert.Empty(t, p.PullRequests())
}

func TestForecastTriggerStep_NothingReadsNoGit(t *testing.T) {
	ctx := context.Background()
	p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
	log := &recordingLog{}
	wish := addWish()
	wish.Want = TriggerNothing
	wish.Reason, wish.Message = "NotReady", "not yet"
	e, tl, c := triggerEngine(t, p, log, wish)
	tl.Status.ForecastTrigger = &autoscalingv1alpha1.ForecastTrigger{ScaledObject: "api"}

	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	assert.Equal(t, "NotReady", tl.Status.ForecastTrigger.Reason)
	assert.Zero(t, log.reads)
	assert.Zero(t, log.begins)
}

// Only an existing trigger is updated.
func TestTriggerEdit_Title(t *testing.T) {
	object := " ScaledObject payments/api"
	req := writeback.Request{Provider: "github", Target: writeback.Target{Kind: "Deployment", Namespace: "payments", Name: "api"}}
	for name, tt := range map[string]struct {
		change writer.TriggerChange
		found  bool
		want   string
	}{
		"new":                   {writer.TriggerChange{URL: "u"}, false, "let KEDA scale" + object + " on the forecast of the cpu load"},
		"new with a fallback":   {writer.TriggerChange{URL: "u", Fallback: new(int32(2))}, false, "let KEDA scale" + object + " on the forecast of the cpu load"},
		"another fallback":      {writer.TriggerChange{URL: "u", Fallback: new(int32(2))}, true, "update the fallback of the forecast trigger of" + object},
		"without the fallback":  {writer.TriggerChange{URL: "u", RemoveFallback: true}, true, "update the fallback of the forecast trigger of" + object},
		"another address":       {writer.TriggerChange{URL: "u"}, true, "update the address of the forecast trigger of" + object},
		"removed with fallback": {writer.TriggerChange{RemoveFallback: true}, true, "take the forecast trigger out of" + object},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, "chore(sartor): "+tt.want, triggerEdit(req, addWish(), tt.change, tt.found).Title)
		})
	}
}

// After the merge the cluster doesn't have the trigger until GitOps applies it.
func TestForecastTriggerStep_MergedNotApplied(t *testing.T) {
	ctx := context.Background()
	merge := func(p *gfake.Provider, tl *autoscalingv1alpha1.Tailoring) {
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		p.SetFile("main", triggerPath, content)
		p.SetPRState(tl.Status.PRNumber, "closed", true)
		p.DeleteBranch(tl.Status.BranchName)
	}
	t.Run("for many analyses", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		e, tl, c := triggerEngine(t, p, nil, addWish())
		e.forecastTriggerStep(ctx, tl, c, logr.Discard())
		merge(p, tl)
		tl.Status.PRState = autoscalingv1alpha1.PRStateMerged
		commits := p.Commits()
		for range 5 {
			e.forecastTriggerStep(ctx, tl, c, logr.Discard())
			assert.Equal(t, autoscalingv1alpha1.ForecastTriggerInGit, tl.Status.ForecastTrigger.State)
			assert.Empty(t, tl.Status.ForecastTrigger.Reason)
		}
		assert.Equal(t, commits, p.Commits())
	})
	t.Run("merged while an analysis reads", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		log := &mergingLog{}
		e, tl, c := triggerEngine(t, p, log, addWish())
		e.forecastTriggerStep(ctx, tl, c, logr.Discard())
		log.afterRead = func() { merge(p, tl) }
		e.forecastTriggerStep(ctx, tl, c, logr.Discard())
		assert.NotEqual(t, autoscalingv1alpha1.ForecastTriggerRemoved, tl.Status.ForecastTrigger.State)
	})
	t.Run("merged and the branch deleted before the status knows", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		e, tl, c := triggerEngine(t, p, nil, addWish())
		e.forecastTriggerStep(ctx, tl, c, logr.Discard())
		p.DeleteBranch(tl.Status.BranchName)
		e.forecastTriggerStep(ctx, tl, c, logr.Discard())
		assert.Equal(t, autoscalingv1alpha1.ForecastTriggerProposed, tl.Status.ForecastTrigger.State)
		assert.NotEqual(t, "RemovedByHand", tl.Status.ForecastTrigger.Reason)
	})
}

// mergingLog is a GitLog in which something happens after the next read.
type mergingLog struct {
	recordingLog
	afterRead func()
}

func (l *mergingLog) Read(ctx context.Context, read func() error) error {
	err := l.recordingLog.Read(ctx, read)
	if f := l.afterRead; f != nil {
		l.afterRead = nil
		f()
	}
	return err
}
