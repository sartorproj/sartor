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
