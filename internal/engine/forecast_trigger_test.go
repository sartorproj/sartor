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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	gfake "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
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
	_ context.Context, _ *autoscalingv1alpha1.Tailoring, _ *writeback.Request, correction bool,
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
	e.setCondition(tl, ConditionTypeHigherInGit, metav1.ConditionTrue, "NotRunningYet", "One stays.")

	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	assert.Equal(t, "One stays.", KeptInGit(tl), "this write compares no values")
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

// KEDA before 2.17 scales to a fallback after one failed read.
func TestForecastTriggerStep_OldKEDA(t *testing.T) {
	ctx := t.Context()
	p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
	wish := addWish()
	wish.NoFallback = true
	e, tl, c := triggerEngine(t, p, nil, wish)
	fallback := func() bool {
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		assert.Contains(t, content, "type: metrics-api")
		return strings.Contains(content, "fallback:")
	}

	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	assert.False(t, fallback())
	assert.Nil(t, tl.Status.ForecastTrigger.FallbackReplicas)
	assert.Contains(t, p.PullRequests()[0].Body, "KEDA before 2.17 can't have a fallback")

	wish.NoFallback = false
	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	assert.True(t, fallback(), "after an update of KEDA")

	wish.NoFallback = true
	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	assert.True(t, fallback(), "it stays while the version isn't known")

	wish.DropFallback = true
	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	assert.False(t, fallback(), "and out again with the older one")
}

// Such a KEDA would also scale to somebody else's fallback, so the trigger isn't next to it.
func TestForecastTriggerStep_OldKEDAWithFallback(t *testing.T) {
	ctx := t.Context()
	theirs := strings.Replace(triggeredFile, "  minReplicaCount", "  fallback:\n    failureThreshold: 5\n    replicas: 7\n  minReplicaCount", 1)
	require.NotEqual(t, triggeredFile, theirs)
	p := gfake.New("main", map[string]string{triggerPath: theirs})
	wish := addWish()
	wish.NoFallback, wish.DropFallback, wish.FallbackProblem = true, true, "The KEDA is too old"
	e, tl, c := triggerEngine(t, p, nil, wish)

	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	assert.Empty(t, p.PullRequests())
	require.NotNil(t, tl.Status.ForecastTrigger)
	assert.Equal(t, ReasonKedaTooOld, tl.Status.ForecastTrigger.Reason)

	// With a new one it is added, and it goes again after a downgrade.
	wish.NoFallback, wish.DropFallback = false, false
	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	content, _ := p.File(tl.Status.BranchName, triggerPath)
	assert.Contains(t, content, "type: metrics-api")
	assert.Contains(t, content, "replicas: 7")

	wish.NoFallback, wish.DropFallback = true, true
	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	content, _ = p.File(tl.Status.BranchName, triggerPath)
	assert.NotContains(t, content, "type: metrics-api")
	assert.Contains(t, content, "replicas: 7", "their fallback stays")
	assert.Contains(t, p.PullRequests()[0].Body, "The KEDA is too old")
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
			assert.Equal(t, "chore(sartor): "+tt.want, triggerEdit(req, addWish(), tt.change, writer.TriggerState{Found: tt.found}, nil).Title)
		})
	}
}

// Without sizes, the pull request still says why a merge may not reach the workload.
func TestForecastTriggerStep_GitOpsWarnings(t *testing.T) {
	const message = "A stage of Kargo also replaces this file or its resources."
	for _, want := range []TriggerWant{TriggerAdd, TriggerRemove} {
		for _, warned := range []bool{true, false} {
			p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
			wish := addWish()
			e, tl, c := triggerEngine(t, p, nil, wish)
			if want == TriggerRemove {
				p, e, tl, c = inBase(t, wish)
				*wish = TriggerWish{Want: want, ScaledObject: "api"}
			}
			tl.Status.GitOps = &autoscalingv1alpha1.GitOpsStatus{Warnings: []autoscalingv1alpha1.GitOpsWarning{
				{Reason: autoscalingv1alpha1.GitOpsLivePatches, Message: "Live patches are on."},
			}}
			if warned {
				tl.Status.GitOps.Warnings = append(tl.Status.GitOps.Warnings,
					autoscalingv1alpha1.GitOpsWarning{Reason: autoscalingv1alpha1.GitOpsOtherWriter, Message: message})
			}
			before := len(p.PullRequests())
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			require.Len(t, p.PullRequests(), before+1)
			body := p.PullRequests()[before].Body
			assert.Contains(t, body, "## Sartor forecast trigger")
			assert.Equal(t, warned, strings.Contains(body, "> [!WARNING]"), body)
			assert.Equal(t, warned, strings.Contains(body, "> - "+message+"\n\n"), body)
			assert.NotContains(t, body, "Live patches")
		}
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

// A pull request that changes only the trigger has no sizes to verify.
func TestVerifyChanges_Trigger(t *testing.T) {
	ctx := t.Context()
	p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
	e, tl, c := triggerEngine(t, p, nil, addWish())
	now := e.Now()
	e.Now = func() time.Time { return now }
	var seen TriggerSeen
	e.TriggerSeen = func(_ context.Context, _ *autoscalingv1alpha1.Tailoring, name string) (TriggerSeen, error) {
		assert.Equal(t, "api", name)
		return seen, nil
	}
	identity := tl.TargetIdentity()
	tl.Status.ObservedTarget = &identity
	verify := func() *autoscalingv1alpha1.ChangeRecord {
		e.verifyChanges(ctx, nil, tl, analysis.Input{Now: e.Now, View: *c.view}, logr.Discard())
		return &tl.Status.Changes[0]
	}
	merge := func() {
		now = now.Add(time.Hour)
		tl.Status.PRState = autoscalingv1alpha1.PRStateMerged
		RecordPullRequestState(&tl.Status, &provider.PullRequest{
			Number: tl.Status.PRNumber, URL: tl.Status.PRUrl, State: provider.StateMerged, MergedAt: &now,
		}, "github")
	}

	e.forecastTriggerStep(ctx, tl, c, logr.Discard())
	require.Len(t, tl.Status.Changes, 1)
	trigger := tl.Status.Changes[0].Trigger
	require.NotNil(t, trigger)
	assert.Equal(t, autoscalingv1alpha1.ChangeTrigger{
		ScaledObject: "api", Action: autoscalingv1alpha1.ChangeTriggerAdded, URL: addWish().URL, FallbackReplicas: new(int32(2)),
	}, *trigger)
	assert.True(t, tl.Status.Changes[0].OnlyTrigger())

	merge()
	got := verify()
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerNotApplied, got.Trigger.Result)
	assert.Nil(t, got.RolledOutAt)

	now = now.Add(30 * 24 * time.Hour)
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerNotApplied, verify().Trigger.Result, "however long that takes")

	seen = TriggerSeen{Has: true, URL: addWish().URL, Fallback: new(int32(2))}
	got = verify()
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerApplied, got.Trigger.Result)
	require.NotNil(t, got.RolledOutAt)
	assert.Equal(t, now, got.RolledOutAt.Time)

	now = now.Add(10 * time.Minute)
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerNotRead, verify().Trigger.Result)

	read := now
	seen.LastReadAt = &read
	got = verify()
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerRead, got.Trigger.Result)
	assert.Nil(t, got.Verification)
	assert.Nil(t, meta.FindStatusCondition(tl.Status.Conditions, ConditionTypeSavingsVerified))

	seen = TriggerSeen{}
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerRead, verify().Trigger.Result, "what comes later isn't about this one")
}

func TestVerifyChanges_TriggerUpdatedAndRemoved(t *testing.T) {
	now := time.Date(2026, 3, 12, 8, 0, 0, 0, time.UTC)
	seen := TriggerSeen{Has: true, URL: "u", Fallback: new(int32(2)), LastReadAt: &now}
	e := &Engine{
		Now: func() time.Time { return now },
		TriggerSeen: func(context.Context, *autoscalingv1alpha1.Tailoring, string) (TriggerSeen, error) {
			return seen, nil
		},
	}
	tl := wbTailoring("500m")
	target := tl.TargetIdentity()
	change := func(trigger autoscalingv1alpha1.ChangeTrigger) *autoscalingv1alpha1.ChangeRecord {
		return &autoscalingv1alpha1.ChangeRecord{
			Target: &target, State: provider.StateMerged, MergedAt: &metav1.Time{Time: now.Add(-time.Hour)}, Trigger: &trigger,
		}
	}
	follow := func(c *autoscalingv1alpha1.ChangeRecord, newer ...autoscalingv1alpha1.ChangeRecord) autoscalingv1alpha1.ChangeTriggerResult {
		e.followTrigger(t.Context(), tl, c, newer, logr.Discard())
		return c.Trigger.Result
	}

	updated := change(autoscalingv1alpha1.ChangeTrigger{Action: autoscalingv1alpha1.ChangeTriggerUpdated, URL: "u", FallbackReplicas: new(int32(3))})
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerNotApplied, follow(updated), "the old fallback is still live")
	seen.Fallback = new(int32(3))
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerApplied, follow(updated), "KEDA read the old one")
	later := now.Add(time.Minute)
	seen.LastReadAt = &later
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerRead, follow(updated))

	removed := change(autoscalingv1alpha1.ChangeTrigger{Action: autoscalingv1alpha1.ChangeTriggerRemoved})
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerNotApplied, follow(removed))
	added := change(autoscalingv1alpha1.ChangeTrigger{Action: autoscalingv1alpha1.ChangeTriggerAdded, URL: "u"})
	assert.Empty(t, follow(added, *removed), "a newer merged one decides what is there")
	seen = TriggerSeen{}
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerApplied, follow(removed))
	assert.NotNil(t, removed.RolledOutAt)
}

// Sizes are verified with or without the trigger, and an old change without values
// still ends as Inconclusive.
func TestVerifyChanges_TriggerWithSizesAndOld(t *testing.T) {
	now := time.Date(2026, 3, 12, 8, 0, 0, 0, time.UTC)
	e := &Engine{
		Now: func() time.Time { return now },
		TriggerSeen: func(context.Context, *autoscalingv1alpha1.Tailoring, string) (TriggerSeen, error) {
			return TriggerSeen{Has: true, URL: "u", LastReadAt: &now}, nil
		},
	}
	tl := wbTailoring("500m")
	target := tl.TargetIdentity()
	values := autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("1")}}
	merged := &metav1.Time{Time: now.Add(-time.Hour)}
	trigger := func() *autoscalingv1alpha1.ChangeTrigger {
		return &autoscalingv1alpha1.ChangeTrigger{ScaledObject: "api", Action: autoscalingv1alpha1.ChangeTriggerAdded, URL: "u"}
	}
	tl.Status.Changes = []autoscalingv1alpha1.ChangeRecord{
		{PRNumber: 3, Target: &target, State: provider.StateMerged, MergedAt: merged, Trigger: trigger()},
		{
			PRNumber: 2, Target: &target, State: provider.StateMerged, MergedAt: merged, Trigger: trigger(),
			Written:  []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "api", ResourceRequirements: values}},
			Baseline: []autoscalingv1alpha1.ContainerSignals{{Name: "api"}},
		},
		{PRNumber: 1, Target: &target, State: provider.StateMerged, MergedAt: merged},
	}
	in := analysis.Input{Now: e.Now, View: analysis.WorkloadView{Current: map[string]autoscalingv1alpha1.ResourceRequirements{"api": values}}}
	e.verifyChanges(t.Context(), nil, tl, in, logr.Discard())

	only, both, old := tl.Status.Changes[0], tl.Status.Changes[1], tl.Status.Changes[2]
	assert.Nil(t, only.Verification)
	assert.Equal(t, autoscalingv1alpha1.ChangeTriggerRead, only.Trigger.Result)
	require.NotNil(t, both.Verification)
	assert.Equal(t, autoscalingv1alpha1.VerificationObserving, both.Verification.Phase)
	require.NotNil(t, old.Verification)
	assert.Equal(t, autoscalingv1alpha1.VerificationInconclusive, old.Verification.Phase)
	assert.Contains(t, old.Verification.Message, "before Sartor recorded the values")
	condition := meta.FindStatusCondition(tl.Status.Conditions, ConditionTypeSavingsVerified)
	require.NotNil(t, condition)
	assert.Contains(t, condition.Message, "#2", "the condition is about the last change with sizes")
}

// otherCluster adds the workload in another cluster, which has the same file.
func otherCluster(e *Engine, t *autoscalingv1alpha1.Tailoring, theirs *TriggerWish, err error) *autoscalingv1alpha1.Tailoring {
	other, ours := t.DeepCopy(), e.ForecastTrigger
	other.Spec.Target.Cluster = "west"
	unrelated := t.DeepCopy()
	unrelated.Name, unrelated.Spec.Target.Name, unrelated.Spec.WriteBack.Path = "web", "web", "apps/web.yaml"
	e.Others = func(context.Context, *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
		return []autoscalingv1alpha1.Tailoring{*unrelated, *other}, nil
	}
	e.ForecastTrigger = func(ctx context.Context, t *autoscalingv1alpha1.Tailoring, mode autoscalingv1alpha1.ForecastMode) (*TriggerWish, error) {
		switch {
		case t.Name == "web":
			return nil, errors.New("a workload with another file was asked")
		case t.Spec.Target.Cluster == "west":
			return theirs, err
		}
		return ours(ctx, t, mode)
	}
	return other
}

func TestForecastTriggerStep_RemoveWithTheSameFile(t *testing.T) {
	remove := &TriggerWish{Want: TriggerRemove, ScaledObject: "api"}
	for name, tt := range map[string]struct {
		theirs *TriggerWish
		err    error
		reason string
		stays  bool
	}{
		"they want it":           {theirs: addWish(), reason: writer.ReasonSharedFile, stays: true},
		"they don't":             {theirs: remove},
		"they have another one":  {theirs: &TriggerWish{Want: TriggerAdd, ScaledObject: "other"}},
		"they can't be answered": {err: errors.New("no database"), reason: "GitUnavailable", stays: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
			wish := addWish()
			e, tl, c := triggerEngine(t, p, nil, wish)
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			require.NotNil(t, tl.Status.ForecastTrigger)
			otherCluster(e, tl, tt.theirs, tt.err)

			*wish = *remove
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			content, _ := p.File(tl.Status.BranchName, triggerPath)
			assert.Equal(t, tt.stays, strings.Contains(content, "metrics-api"))
			if tt.stays {
				assert.Equal(t, tt.reason, tl.Status.ForecastTrigger.Reason)
			} else {
				assert.Nil(t, tl.Status.ForecastTrigger)
			}
		})
	}
}

// Otherwise two clusters would undo each other's changes for good.
func TestForecastTriggerStep_AddWithTheSameFile(t *testing.T) {
	t.Run("another address", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		e, tl, c := triggerEngine(t, p, nil, addWish())
		theirs := addWish()
		theirs.URL = "http://sartor-forecast.other.svc:8082/v1/payments/api"
		otherCluster(e, tl, theirs, nil)
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Empty(t, p.PullRequests())
		assert.Equal(t, writer.ReasonSharedFile, tl.Status.ForecastTrigger.Reason)
		assert.Contains(t, tl.Status.ForecastTrigger.Message, theirs.URL)
	})
	old := addWish()
	old.NoFallback, old.DropFallback, old.FallbackProblem = true, true, "The KEDA is too old"
	t.Run("they have an old KEDA", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		e, tl, c := triggerEngine(t, p, nil, addWish())
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		require.Contains(t, content, "fallback:")
		otherCluster(e, tl, old, nil)
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		content, _ = p.File(tl.Status.BranchName, triggerPath)
		assert.Contains(t, content, "metrics-api")
		assert.NotContains(t, content, "fallback:")
	})
	t.Run("the old one takes their fallback out", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		e, tl, c := triggerEngine(t, p, nil, addWish())
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		merged, _ := p.File(tl.Status.BranchName, triggerPath)
		theirRecord := tl.Status.ForecastTrigger

		p = gfake.New("main", map[string]string{triggerPath: merged})
		e, tl, c = triggerEngine(t, p, nil, new(*old))
		other := otherCluster(e, tl, addWish(), nil)
		other.Status.ForecastTrigger = theirRecord
		e.Others = func(context.Context, *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
			return []autoscalingv1alpha1.Tailoring{*other}, nil
		}
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		assert.Contains(t, content, "metrics-api")
		assert.NotContains(t, content, "fallback:", "the other one can be off or paused")
	})
}

func TestForecastTriggerStep_LeavesGitAlone(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*Engine, *autoscalingv1alpha1.Tailoring, *TriggerWish)
		reason string
	}{
		"write-back off": {func(e *Engine, _ *autoscalingv1alpha1.Tailoring, _ *TriggerWish) { e.EnableGitWriteBack = false }, "WriteBackOff"},
		"paused":         {func(_ *Engine, t *autoscalingv1alpha1.Tailoring, _ *TriggerWish) { t.Spec.Paused = true }, "Paused"},
		"ignored":        {func(_ *Engine, t *autoscalingv1alpha1.Tailoring, _ *TriggerWish) { t.Status.Ignored = true }, ReasonIgnored},
		"no forecast": {func(e *Engine, _ *autoscalingv1alpha1.Tailoring, _ *TriggerWish) {
			e.ForecastTrigger = func(context.Context, *autoscalingv1alpha1.Tailoring, autoscalingv1alpha1.ForecastMode) (*TriggerWish, error) {
				return nil, errors.New("no database")
			}
		}, ""},
		"no wish": {func(e *Engine, _ *autoscalingv1alpha1.Tailoring, _ *TriggerWish) {
			e.ForecastTrigger = func(context.Context, *autoscalingv1alpha1.Tailoring, autoscalingv1alpha1.ForecastMode) (*TriggerWish, error) {
				return nil, nil
			}
		}, ""},
		"no ScaledObject": {func(_ *Engine, _ *autoscalingv1alpha1.Tailoring, w *TriggerWish) { w.ScaledObject = "" }, ""},
		"no repository": {func(_ *Engine, t *autoscalingv1alpha1.Tailoring, _ *TriggerWish) {
			t.Spec.WriteBack = autoscalingv1alpha1.WriteBackConfig{}
		}, writer.ReasonNotEditable},
		"not in the file": {func(_ *Engine, t *autoscalingv1alpha1.Tailoring, _ *TriggerWish) {
			t.Spec.WriteBack.Path = "plain.yaml"
		}, writer.ReasonAutoscalerNotInGit},
		"no such file": {func(_ *Engine, t *autoscalingv1alpha1.Tailoring, _ *TriggerWish) { t.Spec.WriteBack.Path = "gone.yaml" }, writer.ReasonAutoscalerNotInGit},
		"Git is down": {func(e *Engine, _ *autoscalingv1alpha1.Tailoring, _ *TriggerWish) {
			e.NewGitProvider = func(provider.Config) (provider.Provider, error) { return nil, errors.New("down") }
		}, "GitUnavailable"},
		"Git is paused": {func(e *Engine, _ *autoscalingv1alpha1.Tailoring, _ *TriggerWish) {
			e.NewGitProvider = func(provider.Config) (provider.Provider, error) { return nil, &PausedError{} }
		}, "GitPaused"},
		"others unknown": {func(e *Engine, _ *autoscalingv1alpha1.Tailoring, _ *TriggerWish) {
			e.Others = func(context.Context, *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
				return nil, errors.New("no database")
			}
		}, "GitUnavailable"},
		"kept but never there":    {func(_ *Engine, _ *autoscalingv1alpha1.Tailoring, w *TriggerWish) { w.Want = TriggerKeep }, ""},
		"kept without an address": {func(_ *Engine, _ *autoscalingv1alpha1.Tailoring, w *TriggerWish) { w.Want, w.URL = TriggerKeep, "" }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			plain, _, _ := strings.Cut(triggeredFile, "---")
			p := gfake.New("main", map[string]string{triggerPath: triggeredFile, "plain.yaml": plain})
			wish := addWish()
			e, tl, c := triggerEngine(t, p, nil, wish)
			tl.Status.ForecastTrigger = &autoscalingv1alpha1.ForecastTrigger{ScaledObject: "api"}
			tt.change(e, tl, wish)
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			assert.Zero(t, p.Commits())
			assert.Equal(t, tt.reason, tl.Status.ForecastTrigger.Reason, tl.Status.ForecastTrigger.Message)
		})
	}
}

// inBase returns an engine whose base branch has the trigger, as after a merge.
func inBase(t *testing.T, wish *TriggerWish) (*gfake.Provider, *Engine, *autoscalingv1alpha1.Tailoring, *collected) {
	t.Helper()
	p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
	e, tl, c := triggerEngine(t, p, nil, wish)
	e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
	content, _ := p.File(tl.Status.BranchName, triggerPath)
	record := tl.Status.ForecastTrigger
	p = gfake.New("main", map[string]string{triggerPath: content})
	e, tl, c = triggerEngine(t, p, nil, wish)
	record.State, record.PRNumber, record.PRUrl = autoscalingv1alpha1.ForecastTriggerInGit, 0, ""
	tl.Status.ForecastTrigger = record
	return p, e, tl, c
}

// closePR closes the pull request of tl at a time.
func closePR(p *gfake.Provider, tl *autoscalingv1alpha1.Tailoring, at time.Time, merged bool) {
	p.SetPRState(tl.Status.PRNumber, "closed", merged)
	p.DeleteBranch(tl.Status.BranchName)
	tl.Status.PRState = autoscalingv1alpha1.PRStateClosed
	if merged {
		tl.Status.PRState = autoscalingv1alpha1.PRStateMerged
	}
	tl.Status.LastPRUpdateTime = &metav1.Time{Time: at}
}

// An update of KEDA was taken back, and the trigger is in Git with the fallback.
func TestForecastTriggerStep_Downgrade(t *testing.T) {
	downgraded := func(t *testing.T) (*gfake.Provider, *Engine, *autoscalingv1alpha1.Tailoring, *collected, *TriggerWish) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		wish.NoFallback, wish.DropFallback, wish.FallbackProblem = true, true, "KEDA 2.16.1 is too old"
		return p, e, tl, c, wish
	}
	onlyFallback := func(t *testing.T, p *gfake.Provider, tl *autoscalingv1alpha1.Tailoring) string {
		t.Helper()
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		assert.Contains(t, content, "metrics-api")
		assert.NotContains(t, content, "fallback:")
		return content
	}
	t.Run("many analyses, then merged and updated again", func(t *testing.T) {
		p, e, tl, c, wish := downgraded(t)
		for range 5 {
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			onlyFallback(t, p, tl)
			assert.Equal(t, 1, p.Commits())
			assert.Empty(t, tl.Status.ForecastTrigger.Reason)
		}
		p.SetFile("main", triggerPath, onlyFallback(t, p, tl))
		closePR(p, tl, e.Now(), true)
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Equal(t, autoscalingv1alpha1.ForecastTriggerInGit, tl.Status.ForecastTrigger.State)
		assert.Nil(t, tl.Status.ForecastTrigger.ReplacedFallbackReplicas)
		*wish = *addWish()
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		assert.Contains(t, content, "fallback:")
	})
	t.Run("closed each time", func(t *testing.T) {
		p, e, tl, c, _ := downgraded(t)
		start := e.Now()
		for i := range 13 { // Three days, with an analysis every 6 hours.
			now := start.Add(time.Duration(i) * 6 * time.Hour)
			e.Now = func() time.Time { return now }
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			assert.Len(t, p.PullRequests(), 1+i/4)
			if tl.Status.PRState == autoscalingv1alpha1.PRStateOpen {
				onlyFallback(t, p, tl)
				closePR(p, tl, now, false)
			} else {
				assert.Equal(t, "PullRequestClosed", tl.Status.ForecastTrigger.Reason)
				assert.Contains(t, tl.Status.ForecastTrigger.Message, "a day after")
			}
		}
	})
	t.Run("another pull request was closed", func(t *testing.T) {
		p, e, tl, c, wish := downgraded(t)
		old := *wish
		*wish = *addWish()
		wish.MinReplicas = 3
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		closePR(p, tl, e.Now(), false)
		*wish = old
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Len(t, p.PullRequests(), 2, "it was about something else")
		onlyFallback(t, p, tl)
	})
	t.Run("the agent has no address", func(t *testing.T) {
		p, e, tl, c, wish := downgraded(t)
		wish.Want, wish.URL = TriggerKeep, ""
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Contains(t, onlyFallback(t, p, tl), addWish().URL)
	})
	for name, stop := range map[string]func(*autoscalingv1alpha1.Tailoring, *TriggerWish){
		"off":     func(_ *autoscalingv1alpha1.Tailoring, w *TriggerWish) { w.Want = TriggerRemove },
		"paused":  func(t *autoscalingv1alpha1.Tailoring, _ *TriggerWish) { t.Spec.Paused = true },
		"ignored": func(t *autoscalingv1alpha1.Tailoring, _ *TriggerWish) { t.Status.Ignored = true },
	} {
		t.Run("in another cluster, and the one that wrote the fallback is "+name, func(t *testing.T) {
			p, e, west, c, old := downgraded(t)
			east := west.DeepCopy()
			east.Spec.Target.Cluster = "west"
			west.Status.ForecastTrigger = nil
			theirs := addWish()
			theirs.Address = "http://sartor-forecast.agent.svc:8082"
			stop(east, theirs)
			e.Others = func(context.Context, *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
				return []autoscalingv1alpha1.Tailoring{*east}, nil
			}
			e.ForecastTrigger = func(_ context.Context, t *autoscalingv1alpha1.Tailoring, _ autoscalingv1alpha1.ForecastMode) (*TriggerWish, error) {
				if t.Spec.Target.Cluster == "west" {
					return theirs, nil
				}
				return old, nil
			}
			for range 3 {
				e.forecastTriggerStep(t.Context(), west, c, logr.Discard())
				onlyFallback(t, p, west)
			}
			assert.Equal(t, 1, p.Commits())
		})
	}
}

// Two clusters have the trigger, and a second namespace gets the same file. One takes it
// out, and the other one is analyzed after the merge.
func TestForecastTriggerStep_TakenOutForAnother(t *testing.T) {
	p, e, east, c := inBase(t, addWish())
	west, staging := east.DeepCopy(), east.DeepCopy()
	west.Spec.Target.Cluster = "west"
	staging.Namespace, staging.Spec.Target.Namespace, staging.Status.ForecastTrigger = "staging", "staging", nil
	list := []*autoscalingv1alpha1.Tailoring{east, west, staging}
	e.Others = func(_ context.Context, t *autoscalingv1alpha1.Tailoring) (out []autoscalingv1alpha1.Tailoring, _ error) {
		for _, o := range list {
			if o.TargetIdentity() != t.TargetIdentity() {
				out = append(out, *o)
			}
		}
		return out, nil
	}
	e.forecastTriggerStep(t.Context(), east, c, logr.Discard())
	content, _ := p.File(east.Status.BranchName, triggerPath)
	require.Equal(t, triggeredFile, content)
	p.SetFile("main", triggerPath, content)
	closePR(p, east, e.Now(), true)
	for _, one := range []*autoscalingv1alpha1.Tailoring{west, east} {
		e.forecastTriggerStep(t.Context(), one, c, logr.Discard())
		assert.Equal(t, writer.ReasonSharedFile, one.Status.ForecastTrigger.Reason)
	}
	list = list[:2]
	e.forecastTriggerStep(t.Context(), west, c, logr.Discard())
	content, _ = p.File(west.Status.BranchName, triggerPath)
	assert.Contains(t, content, "metrics-api", "it comes back by itself")
	assert.Contains(t, content, "fallback:")
}

func TestForecastTriggerStep_InTheBaseBranch(t *testing.T) {
	t.Run("kept without an address", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		wish.Want, wish.URL = TriggerKeep, ""
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Zero(t, p.Commits())
		assert.Equal(t, autoscalingv1alpha1.ForecastTriggerInGit, tl.Status.ForecastTrigger.State)
		assert.Equal(t, addWish().URL, tl.Status.ForecastTrigger.URL)
	})
	t.Run("another address", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		wish.Want, wish.URL = TriggerKeep, "http://sartor-forecast.new.svc:8082/v1/payments/api"
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		require.Len(t, p.PullRequests(), 1)
		assert.Contains(t, p.PullRequests()[0].Title, "update the address")
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		assert.Contains(t, content, wish.URL)
		assert.Equal(t, autoscalingv1alpha1.ForecastTriggerProposed, tl.Status.ForecastTrigger.State)
	})
	t.Run("another minReplicaCount", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		wish.MinReplicas = 4
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		assert.Contains(t, content, "replicas: 4")
		assert.EqualValues(t, 4, *tl.Status.ForecastTrigger.FallbackReplicas)
	})
	t.Run("turned off", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		*wish = TriggerWish{Want: TriggerRemove, ScaledObject: "api"}
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		require.Len(t, p.PullRequests(), 1)
		assert.Contains(t, p.PullRequests()[0].Title, "take the forecast trigger out")
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		assert.Equal(t, triggeredFile, content)
		require.NotNil(t, tl.Status.ForecastTrigger)
		assert.Empty(t, tl.Status.ForecastTrigger.State)
		assert.Equal(t, tl.Status.PRNumber, tl.Status.ForecastTrigger.PRNumber)
		commits := p.Commits()
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Equal(t, commits, p.Commits())
		assert.Equal(t, ReasonRemovalProposed, tl.Status.ForecastTrigger.Reason)
		assert.Contains(t, tl.Status.ForecastTrigger.Message, "#1")
		tl.Status.ForecastTrigger = nil
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Equal(t, ReasonRemovalProposed, tl.Status.ForecastTrigger.Reason, "also after the record was lost")
		tl.Status.ForecastTrigger.PRNumber = tl.Status.PRNumber

		p.SetPRState(tl.Status.PRNumber, "closed", false)
		p.DeleteBranch(tl.Status.BranchName)
		tl.Status.PRState = autoscalingv1alpha1.PRStateClosed
		tl.Status.LastPRUpdateTime = &metav1.Time{Time: e.Now()}
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Len(t, p.PullRequests(), 1, "not again at once")
		assert.Equal(t, "PullRequestClosed", tl.Status.ForecastTrigger.Reason)
		later := e.Now().Add(365 * 24 * time.Hour)
		e.Now = func() time.Time { return later }
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		require.Len(t, p.PullRequests(), 2)
		content, _ = p.File(tl.Status.BranchName, triggerPath)
		p.SetFile("main", triggerPath, content)
		closePR(p, tl, later, true)
		wish.LiveHas = true
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Equal(t, ReasonNotDeployed, tl.Status.ForecastTrigger.Reason)
		wish.LiveHas = false
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Nil(t, tl.Status.ForecastTrigger, "it is gone")
	})
	t.Run("turned off after another pull request was closed", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		tl.Status.PRNumber, tl.Status.PRState = 99, autoscalingv1alpha1.PRStateClosed
		tl.Status.LastPRUpdateTime = &metav1.Time{Time: e.Now()}
		*wish = TriggerWish{Want: TriggerRemove, ScaledObject: "api"}
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Len(t, p.PullRequests(), 1)
	})
	t.Run("turned off and closed, then another minReplicaCount", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		*wish = TriggerWish{Want: TriggerRemove, ScaledObject: "api", MinReplicas: 2}
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		closePR(p, tl, e.Now(), false)
		wish.MinReplicas = 4
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		later := e.Now().Add(8 * 24 * time.Hour)
		e.Now = func() time.Time { return later }
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		assert.Equal(t, triggeredFile, content)
	})
	t.Run("the open pull request is older", func(t *testing.T) {
		for _, want := range []TriggerWant{TriggerAdd, TriggerRemove} {
			wish := addWish()
			p, e, tl, c := inBase(t, wish)
			with, _ := p.File("main", triggerPath)
			p.SetFile("main", triggerPath, triggeredFile)
			tl.Status.ForecastTrigger = nil
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard()) // Opens one.
			p.SetFile(tl.Status.BranchName, triggerPath, triggeredFile)
			p.SetFile("main", triggerPath, with)
			commits := p.Commits()
			wish.Want = want
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			assert.Equal(t, commits, p.Commits())
			assert.Equal(t, "OpenPullRequest", tl.Status.ForecastTrigger.Reason)
		}
	})
}

func TestForecastTriggerStep_OutOfTheOpenPullRequest(t *testing.T) {
	open := func(t *testing.T) (*gfake.Provider, *Engine, *autoscalingv1alpha1.Tailoring, *collected) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		e, tl, c := triggerEngine(t, p, nil, addWish())
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		return p, e, tl, c
	}
	t.Run("by hand", func(t *testing.T) {
		p, e, tl, c := open(t)
		p.SetFile(tl.Status.BranchName, triggerPath, triggeredFile)
		for range 2 {
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			assert.Equal(t, autoscalingv1alpha1.ForecastTriggerRemoved, tl.Status.ForecastTrigger.State)
			assert.Equal(t, "RemovedByHand", tl.Status.ForecastTrigger.Reason)
		}
		assert.Equal(t, 1, p.Commits())
	})
	t.Run("closed", func(t *testing.T) {
		p, e, tl, c := open(t)
		p.SetPRState(tl.Status.PRNumber, "closed", false)
		p.DeleteBranch(tl.Status.BranchName)
		tl.Status.PRState = autoscalingv1alpha1.PRStateClosed
		tl.Status.LastPRUpdateTime = &metav1.Time{Time: e.Now()}
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Equal(t, "PullRequestClosed", tl.Status.ForecastTrigger.Reason)
		assert.Len(t, p.PullRequests(), 1)

		later := e.Now().Add(365 * 24 * time.Hour)
		e.Now = func() time.Time { return later }
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Len(t, p.PullRequests(), 2, "after the cooldown")
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		assert.Contains(t, content, "fallback:")
	})
}

// The same analysis opens a pull request with new sizes first.
func TestForecastTriggerStep_AnotherOpenPullRequest(t *testing.T) {
	sizes := func(t *testing.T, p *gfake.Provider, tl *autoscalingv1alpha1.Tailoring) {
		t.Helper()
		require.NoError(t, p.CreateBranch(t.Context(), "", "sizes", "main"))
		pr, err := p.CreatePullRequest(t.Context(), provider.CreatePRRequest{HeadBranch: "sizes", BaseBranch: "main", Title: "sizes"})
		require.NoError(t, err)
		tl.Status.PRNumber, tl.Status.BranchName, tl.Status.PRState = pr.Number, "sizes", autoscalingv1alpha1.PRStateOpen
	}
	p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
	wish := addWish()
	e, tl, c := triggerEngine(t, p, nil, wish)
	e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
	merged := tl.DeepCopy()
	withTrigger, _ := p.File(tl.Status.BranchName, triggerPath)
	closePR(p, tl, e.Now().Add(-30*24*time.Hour), false)
	sizes(t, p, tl)
	e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
	assert.Equal(t, autoscalingv1alpha1.ForecastTriggerProposed, tl.Status.ForecastTrigger.State, tl.Status.ForecastTrigger.Message)
	content, _ := p.File("sizes", triggerPath)
	assert.Equal(t, withTrigger, content, "it is in the open one, with the fallback")
	assert.Equal(t, tl.Status.PRNumber, tl.Status.ForecastTrigger.PRNumber)

	// The first one was merged, and somebody took the trigger out by hand since then.
	p = gfake.New("main", map[string]string{triggerPath: triggeredFile})
	e, _, c = triggerEngine(t, p, nil, wish)
	merged.Status.Changes[0].State = provider.StateMerged
	merged.Status.ForecastTrigger.PRNumber, merged.Status.Changes[0].PRNumber = 7, 7
	sizes(t, p, merged)
	wish.LiveHas = true
	e.forecastTriggerStep(t.Context(), merged, c, logr.Discard())
	assert.Equal(t, "RemovedByHand", merged.Status.ForecastTrigger.Reason)
}

// refusingLog is a GitLog that lets nothing begin, or knows an interrupted write.
type refusingLog struct {
	recordingLog
	err        error
	unfinished time.Time
}

func (l *refusingLog) Begin(context.Context, *autoscalingv1alpha1.Tailoring, *writeback.Request, bool) (Begun, error) {
	return Begun{Unfinished: l.unfinished}, l.err
}

func TestForecastTriggerStep_NotWritten(t *testing.T) {
	for name, tt := range map[string]struct {
		err    error
		reason string
	}{
		"refused":              {&NotAllowedError{Blocked: Blocked{Reason: "Paused", Message: "a policy pauses it"}}, "Paused"},
		"another pull request": {fmt.Errorf("#3: %w", writeback.ErrOtherTarget), ReasonOtherTargetPullRequest},
		"failed":               {errors.New("no database"), "WriteFailed"},
	} {
		t.Run(name, func(t *testing.T) {
			p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
			e, tl, c := triggerEngine(t, p, &refusingLog{err: tt.err}, addWish())
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			assert.Zero(t, p.Commits())
			assert.Equal(t, tt.reason, tl.Status.ForecastTrigger.Reason)
			assert.Empty(t, tl.Status.ForecastTrigger.State)
		})
	}
}

// A request for approval doesn't show the trigger, so it is never written past the policy.
func TestForecastTriggerStep_Held(t *testing.T) {
	approval := func(e *Engine, _ *autoscalingv1alpha1.Tailoring) { e.decided = &Decided{NeedsApproval: true} }
	agent := func(e *Engine, _ *autoscalingv1alpha1.Tailoring) {
		e.decided = &Decided{NeedsApproval: true, Agent: &writeback.AgentTarget{}}
	}
	unread := func(_ *Engine, tl *autoscalingv1alpha1.Tailoring) {
		tl.Status.LastAnalysis.Explanation = &autoscalingv1alpha1.RecommendationExplanation{
			Containers: []autoscalingv1alpha1.ContainerExplanation{{Name: "api", Guards: []autoscalingv1alpha1.AppliedGuard{
				{Guard: autoscalingv1alpha1.GuardOOMHistory, Message: "the container " + strategy.OOMText(true)},
			}}},
		}
	}
	old := func(w *TriggerWish) {
		w.NoFallback, w.DropFallback, w.FallbackProblem = true, true, "KEDA 2.16.1 is too old"
	}
	for name, tt := range map[string]struct {
		hold   func(*Engine, *autoscalingv1alpha1.Tailoring)
		change func(*TriggerWish)
		reason string
		urgent bool
	}{
		"approval, take it out":                {approval, func(w *TriggerWish) { w.Want, w.LiveHas = TriggerRemove, true }, ReasonNeedsApproval, false},
		"approval, old KEDA":                   {approval, old, ReasonNeedsApproval, true},
		"approval, old KEDA, off":              {approval, func(w *TriggerWish) { old(w); w.Want, w.LiveHas = TriggerRemove, true }, ReasonNeedsApproval, true},
		"approval, old KEDA, foreign fallback": {approval, old, ReasonNeedsApproval, true},
		"approval, nothing to write":           {approval, func(*TriggerWish) {}, "", false},
		"without Git, old KEDA":                {agent, old, ReasonNeedsApproval, true},
		"without Git, nothing to write":        {agent, func(*TriggerWish) {}, "", false},
		"unread OOM kills":                     {unread, old, ReasonSignalsUnavailable, true},
	} {
		t.Run(name, func(t *testing.T) {
			wish := addWish()
			p, e, tl, c := inBase(t, wish)
			log := &recordingLog{}
			e.GitLog = log
			tt.change(wish)
			tt.hold(e, tl)
			if name == "approval, old KEDA, foreign fallback" {
				tl.Status.ForecastTrigger.FallbackReplicas = new(int32(7)) // Git has another one.
			}
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			assert.Zero(t, p.Commits())
			assert.Zero(t, log.begins, "a request for other values stays as it is")
			assert.Equal(t, tt.reason, tl.Status.ForecastTrigger.Reason)
			assert.Equal(t, tt.urgent, strings.HasPrefix(tl.Status.ForecastTrigger.Message, "Take the fallback"), tl.Status.ForecastTrigger.Message)
			assert.Equal(t, autoscalingv1alpha1.ForecastTriggerInGit, tl.Status.ForecastTrigger.State)
			if tt.reason == ReasonNeedsApproval {
				without := strings.HasPrefix(name, "without Git")
				assert.Equal(t, without, strings.Contains(tl.Status.ForecastTrigger.Message, "The agent applies the changes of this workload without Git"))
				assert.Equal(t, !without, strings.Contains(tl.Status.ForecastTrigger.Message, "A policy requires an approval"))
			}
		})
	}
	t.Run("approval, merged meanwhile, then taken out by hand", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		wish := addWish()
		e, tl, c := triggerEngine(t, p, nil, wish)
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		p.SetFile("main", triggerPath, content)
		closePR(p, tl, e.Now(), true)
		approval(e, tl)
		wish.MinReplicas, wish.LiveHas = 5, true
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		rec := tl.Status.ForecastTrigger
		assert.Equal(t, ReasonNeedsApproval, rec.Reason)
		assert.Equal(t, autoscalingv1alpha1.ForecastTriggerInGit, rec.State)
		assert.Zero(t, rec.PRNumber)

		p.SetFile("main", triggerPath, triggeredFile)
		e.decided = nil
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Equal(t, autoscalingv1alpha1.ForecastTriggerRemoved, tl.Status.ForecastTrigger.State)
		assert.Len(t, p.PullRequests(), 1, "it doesn't come back")
	})
	t.Run("approval, add it", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		e, tl, c := triggerEngine(t, p, nil, addWish())
		approval(e, tl)
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Zero(t, p.Commits())
		assert.Equal(t, ReasonNeedsApproval, tl.Status.ForecastTrigger.Reason)
		e.decided = nil
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Equal(t, autoscalingv1alpha1.ForecastTriggerProposed, tl.Status.ForecastTrigger.State, "without the policy it is written")
	})
}

// The server was killed after it opened the pull request, which was merged since then.
func TestForecastTriggerStep_Interrupted(t *testing.T) {
	p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
	p.ReportCreatedAt = true
	e, tl, c := triggerEngine(t, p, nil, addWish())
	fresh := tl.DeepCopy()
	began := time.Now().Add(-time.Minute)
	e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
	number := tl.Status.PRNumber
	p.MergePR(number, time.Now(), "merged")

	e.GitLog = &refusingLog{unfinished: began}
	e.forecastTriggerStep(t.Context(), fresh, c, logr.Discard())
	assert.Len(t, p.PullRequests(), 1)
	assert.Equal(t, number, fresh.Status.ForecastTrigger.PRNumber)
}

// A ScaledObject that scales another workload too, as far as the last analysis knows.
func TestForecastTriggerStep_SharedWithAnotherWorkload(t *testing.T) {
	p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
	e, tl, c := triggerEngine(t, p, nil, addWish())
	other := tl.DeepCopy()
	other.Name, other.Spec.Target.Name = "worker", "worker"
	other.Status.Autoscalers = []autoscalingv1alpha1.DetectedAutoscaler{{Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: "api"}}
	e.Others = func(context.Context, *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
		return []autoscalingv1alpha1.Tailoring{*other}, nil
	}
	e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
	assert.Equal(t, writer.ReasonSharedFile, tl.Status.ForecastTrigger.Reason)
	assert.Contains(t, tl.Status.ForecastTrigger.Message, "worker")
	assert.Zero(t, p.Commits())
}

// The agent has no address for now.
func TestForecastTriggerStep_KeptInTheOpenPullRequest(t *testing.T) {
	p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
	wish := addWish()
	e, tl, c := triggerEngine(t, p, nil, wish)
	e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
	commits := p.Commits()
	wish.Want, wish.URL = TriggerKeep, ""
	e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
	assert.Equal(t, commits, p.Commits())
	assert.Equal(t, autoscalingv1alpha1.ForecastTriggerProposed, tl.Status.ForecastTrigger.State)
	assert.Equal(t, addWish().URL, tl.Status.ForecastTrigger.URL)
}

// The cluster has the trigger, but not from this file, so there is nothing to change.
func TestForecastTriggerStep_OnlyInTheCluster(t *testing.T) {
	p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
	wish := addWish()
	wish.Want, wish.LiveHas = TriggerKeep, true
	e, tl, c := triggerEngine(t, p, nil, wish)
	e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
	assert.Zero(t, p.Commits())
	assert.Empty(t, tl.Status.ForecastTrigger.State, "it isn't in this file")
}

// takeOut takes only the trigger out of the file, as somebody would by hand.
func takeOut(t *testing.T, p *gfake.Provider) {
	t.Helper()
	content, _ := p.File("main", triggerPath)
	trigger := strings.Index(content, "    - type: metrics-api")
	require.Positive(t, trigger)
	rest := ""
	if fallback := strings.Index(content[trigger:], "  fallback:"); fallback > 0 {
		rest = content[trigger+fallback:]
	}
	p.SetFile("main", triggerPath, content[:trigger]+rest)
}

func TestForecastTriggerStep_ByHandWhileLive(t *testing.T) {
	again := func(t *testing.T, p *gfake.Provider, e *Engine, tl *autoscalingv1alpha1.Tailoring, c *collected) {
		t.Helper()
		commits := p.Commits()
		for range 3 {
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			assert.Equal(t, autoscalingv1alpha1.ForecastTriggerRemoved, tl.Status.ForecastTrigger.State)
			assert.Equal(t, "RemovedByHand", tl.Status.ForecastTrigger.Reason)
		}
		assert.Equal(t, commits, p.Commits())
	}
	t.Run("in the base branch", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		takeOut(t, p)
		wish.LiveHas = true
		again(t, p, e, tl, c)
		assert.Contains(t, tl.Status.ForecastTrigger.Message, "The fallback is still there")
		wish.LiveHas = false
		again(t, p, e, tl, c)

		*wish = TriggerWish{Want: TriggerRemove, ScaledObject: "api"}
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Nil(t, tl.Status.ForecastTrigger)
		*wish = *addWish()
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Len(t, p.PullRequests(), 1, "after off and write again")
	})
	t.Run("after the merge, before the next analysis", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		wish := addWish()
		e, tl, c := triggerEngine(t, p, nil, wish)
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		p.SetFile("main", triggerPath, content)
		p.SetPRState(tl.Status.PRNumber, "closed", true)
		p.DeleteBranch(tl.Status.BranchName)
		tl.Status.PRState = autoscalingv1alpha1.PRStateMerged
		takeOut(t, p)
		wish.LiveHas = true
		again(t, p, e, tl, c)
	})
	t.Run("with a problem of another cluster", func(t *testing.T) {
		p, e, tl, c := inBase(t, addWish())
		takeOut(t, p)
		otherCluster(e, tl, &TriggerWish{}, nil)
		again(t, p, e, tl, c)
		assert.Contains(t, tl.Status.ForecastTrigger.Message, "in every cluster and namespace that uses the file")
	})
	t.Run("another cluster knows", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		e, tl, c := triggerEngine(t, p, nil, addWish())
		other := otherCluster(e, tl, addWish(), nil)
		other.Status.ForecastTrigger = &autoscalingv1alpha1.ForecastTrigger{ScaledObject: "api", State: autoscalingv1alpha1.ForecastTriggerRemoved}
		e.Others = func(context.Context, *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
			return []autoscalingv1alpha1.Tailoring{*other}, nil
		}
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Equal(t, "RemovedByHand", tl.Status.ForecastTrigger.Reason)
		assert.Zero(t, p.Commits())
	})
}

const keptFallback = "has a fallback that isn't Sartor's, so it stays. KEDA 2.17 and newer refuse"

// KEDA 2.17 and newer refuse a fallback that is left with only cpu and memory triggers.
func TestForecastTriggerStep_FallbackGoesToo(t *testing.T) {
	off := TriggerWish{Want: TriggerRemove, ScaledObject: "api", LiveHas: true, MinReplicas: 2}
	turnOff := func(t *testing.T, p *gfake.Provider, e *Engine, tl *autoscalingv1alpha1.Tailoring, c *collected, wish *TriggerWish) (file, body string) {
		t.Helper()
		*wish = off
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		file, _ = p.File(tl.Status.BranchName, triggerPath)
		assert.NotContains(t, file, "metrics-api")
		all := p.PullRequests()
		require.NotEmpty(t, all)
		for _, pr := range all {
			if pr.Number == tl.Status.PRNumber {
				body = pr.Body
			}
		}
		return file, body
	}
	t.Run("ours", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		file, body := turnOff(t, p, e, tl, c, wish)
		assert.Equal(t, triggeredFile, file)
		assert.Contains(t, body, "also takes out the fallback that Sartor added")
	})
	t.Run("somebody changed it", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		content, _ := p.File("main", triggerPath)
		p.SetFile("main", triggerPath, strings.Replace(content, "replicas: 2", "replicas: 3", 1))
		file, body := turnOff(t, p, e, tl, c, wish)
		assert.Contains(t, file, "replicas: 3")
		assert.Contains(t, body, keptFallback)
	})
	t.Run("the record is lost", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		tl.Status.ForecastTrigger = nil
		file, _ := turnOff(t, p, e, tl, c, wish)
		assert.Equal(t, triggeredFile, file)
	})
	t.Run("the pull request with another one was closed", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		for _, pods := range []int32{3, 4} {
			wish.MinReplicas = pods
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		}
		assert.EqualValues(t, 2, *tl.Status.ForecastTrigger.ReplacedFallbackReplicas)
		p.SetPRState(tl.Status.PRNumber, "closed", false)
		p.DeleteBranch(tl.Status.BranchName)
		tl.Status.PRState = autoscalingv1alpha1.PRStateClosed
		tl.Status.LastPRUpdateTime = &metav1.Time{Time: e.Now()}
		commits := p.Commits()
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Equal(t, commits, p.Commits())
		assert.Equal(t, "PullRequestClosed", tl.Status.ForecastTrigger.Reason)
		later := e.Now().Add(365 * 24 * time.Hour)
		e.Now = func() time.Time { return later }
		file, _ := turnOff(t, p, e, tl, c, wish)
		assert.Equal(t, triggeredFile, file)
	})
	t.Run("another trigger needs it", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		content, _ := p.File("main", triggerPath)
		content = strings.Replace(content, "replicas: 2", "replicas: 3", 1)
		p.SetFile("main", triggerPath, strings.Replace(content, "    - type: cpu",
			"    - type: cron\n      metadata: {timezone: UTC, start: 0 8 * * *, end: 0 9 * * *, desiredReplicas: \"5\"}\n    - type: cpu", 1))
		_, body := turnOff(t, p, e, tl, c, wish)
		assert.NotContains(t, body, "2.17")
	})
	t.Run("a minimum of 0", func(t *testing.T) {
		wish := addWish()
		wish.MinReplicas = 0
		p, _, tl, _ := inBase(t, wish)
		content, _ := p.File("main", triggerPath)
		assert.Contains(t, content, "replicas: 1")
		assert.EqualValues(t, 1, *tl.Status.ForecastTrigger.FallbackReplicas)
	})
}

// Everybody with the same file gets the trigger, also those that don't want it.
func TestForecastTriggerStep_RightForAll(t *testing.T) {
	const address = "http://sartor-forecast.agent.svc:8082"
	tooOld := func(w TriggerWish) *TriggerWish {
		w.NoFallback, w.DropFallback, w.FallbackProblem = true, true, "KEDA 2.14.0 is too old"
		return &w
	}
	for name, tt := range map[string]struct {
		theirs   *TriggerWish
		says     string
		fallback bool
	}{
		"off without an agent":         {theirs: &TriggerWish{Reason: "ModeOff", ScaledObject: "api"}, says: "the agent of the cluster west doesn't answer KEDA"},
		"nothing known":                {says: "the agent of the cluster west doesn't answer KEDA"},
		"waits with another address":   {theirs: &TriggerWish{Reason: "NotReady", ScaledObject: "api", Address: "http://other:8082"}, says: "KEDA in the cluster west would read"},
		"off with an old KEDA":         {theirs: tooOld(TriggerWish{Reason: "ModeOff", ScaledObject: "api", Address: address})},
		"off with a new KEDA":          {theirs: &TriggerWish{Reason: "ModeOff", ScaledObject: "api", Address: address}, fallback: true},
		"wants it, and has a new KEDA": {theirs: addWish(), fallback: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
			e, tl, c := triggerEngine(t, p, nil, addWish())
			otherCluster(e, tl, tt.theirs, nil)
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			rec := tl.Status.ForecastTrigger
			if tt.says != "" {
				assert.Zero(t, p.Commits())
				assert.Equal(t, writer.ReasonSharedFile, rec.Reason)
				assert.Contains(t, rec.Message, tt.says)
				assert.Contains(t, rec.Message, "The file "+triggerPath)
				return
			}
			assert.Empty(t, rec.Reason)
			content, _ := p.File(tl.Status.BranchName, triggerPath)
			assert.Contains(t, content, "metrics-api")
			assert.Equal(t, tt.fallback, strings.Contains(content, "fallback:"))
		})
	}

	inNamespace := func(e *Engine, tl *autoscalingv1alpha1.Tailoring, namespace string, theirs *TriggerWish) {
		other, ours := tl.DeepCopy(), e.ForecastTrigger
		other.Namespace, other.Spec.Target.Namespace = namespace, namespace
		e.Others = func(context.Context, *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
			return []autoscalingv1alpha1.Tailoring{*other}, nil
		}
		e.ForecastTrigger = func(ctx context.Context, t *autoscalingv1alpha1.Tailoring, mode autoscalingv1alpha1.ForecastMode) (*TriggerWish, error) {
			if t.Namespace == namespace {
				return theirs, nil
			}
			return ours(ctx, t, mode)
		}
	}
	staging := &TriggerWish{Reason: "ModeOff", ScaledObject: "api", Address: address}
	t.Run("another namespace", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		e, tl, c := triggerEngine(t, p, nil, addWish())
		inNamespace(e, tl, "staging", staging)
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Zero(t, p.Commits())
		assert.Contains(t, tl.Status.ForecastTrigger.Message, "ScaledObject staging/api")
	})
	t.Run("another namespace came later", func(t *testing.T) {
		p, e, tl, c := inBase(t, addWish())
		inNamespace(e, tl, "staging", staging)
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		require.Len(t, p.PullRequests(), 1)
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		assert.Equal(t, triggeredFile, content)
		assert.Contains(t, p.PullRequests()[0].Body, "would get the forecast of payments/api")
		commits := p.Commits()
		for range 2 {
			assert.Equal(t, writer.ReasonSharedFile, tl.Status.ForecastTrigger.Reason)
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		}
		assert.Equal(t, commits, p.Commits())
	})
	t.Run("the agent went away later", func(t *testing.T) {
		p, e, tl, c := inBase(t, addWish())
		otherCluster(e, tl, tooOld(TriggerWish{ScaledObject: "api"}), nil)
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		content, _ := p.File(tl.Status.BranchName, triggerPath)
		assert.Contains(t, content, "metrics-api", "it can be back in a minute")
		assert.NotContains(t, content, "fallback:", "but its KEDA scales to that")
		assert.Equal(t, writer.ReasonSharedFile, tl.Status.ForecastTrigger.Reason)
	})
	t.Run("only in the open pull request", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		e, tl, c := triggerEngine(t, p, nil, addWish())
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		otherCluster(e, tl, &TriggerWish{ScaledObject: "api"}, nil)
		for range 2 {
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
			content, _ := p.File(tl.Status.BranchName, triggerPath)
			assert.Equal(t, triggeredFile, content)
			assert.Equal(t, writer.ReasonSharedFile, tl.Status.ForecastTrigger.Reason)
		}
	})
	t.Run("another ScaledObject in the same file", func(t *testing.T) {
		p := gfake.New("main", map[string]string{triggerPath: triggeredFile})
		e, tl, c := triggerEngine(t, p, nil, addWish())
		inNamespace(e, tl, "staging", &TriggerWish{ScaledObject: "other"})
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Len(t, p.PullRequests(), 1)
	})
}

// Values are for every release with the file, whatever its ScaledObject is called.
func TestSameFile_OtherNames(t *testing.T) {
	theirs := autoscalingv1alpha1.TargetIdentity{Cluster: "west", Kind: "Deployment", Namespace: "payments", Name: "api-west"}
	others := sameFile{users: []fileUser{{theirs, &TriggerWish{ScaledObject: "api-west", Address: "http://a:8082"}, nil}}}
	others.agree("values.yaml", "payments", addWish())
	assert.True(t, others.foreign)
	assert.Contains(t, others.problem, "payments/api-west of the cluster west")
	theirs.Cluster = ""
	assert.NotContains(t, fileUser{target: theirs}.name(), "cluster")
}

func TestFollowTrigger_Unknown(t *testing.T) {
	e := &Engine{Now: time.Now, TriggerSeen: func(context.Context, *autoscalingv1alpha1.Tailoring, string) (TriggerSeen, error) {
		return TriggerSeen{}, errors.New("no database")
	}}
	c := &autoscalingv1alpha1.ChangeRecord{Trigger: &autoscalingv1alpha1.ChangeTrigger{
		Action: autoscalingv1alpha1.ChangeTriggerRemoved, URL: "u",
	}}
	e.followTrigger(t.Context(), wbTailoring("500m"), c, nil, logr.Discard())
	assert.Empty(t, c.Trigger.Result, "it isn't gone because nobody can tell")
}

func TestForecastSection(t *testing.T) {
	wish := addWish()
	wish.BadMinutesBefore, wish.BadMinutesAfter = 120, 10
	wish.PodHoursBefore, wish.PodHoursAfter, wish.ExtraPodHoursPercent = 100, 104.5, new(4.5)
	wish.ErrorPercent = new(12.4)
	text := triggerEdit(writeback.Request{Provider: "gitlab"}, wish, writer.TriggerChange{URL: "u", Fallback: new(int32(2))}, writer.TriggerState{}, nil).Section
	for _, want := range []string{
		"This merge request lets KEDA scale", "10 of 120 minutes", "104.5 pod hours instead of 100 pod hours, 4% more",
		"start 15 minutes before", "at most 12% of the load", "as 2 pods after 3 failed reads",
	} {
		assert.Contains(t, text, want)
	}
	wish.ExtraPodHoursPercent = nil
	assert.Contains(t, forecastSection(wish, writer.TriggerChange{}, "pull request"), ", 0% more")
}

func TestForecastTriggerStep_OldKedaEdgeCases(t *testing.T) {
	old := func(w TriggerWish) *TriggerWish {
		w.NoFallback, w.DropFallback, w.FallbackProblem = true, true, "KEDA 2.16.1 is too old"
		return &w
	}
	t.Run("writer paused, old cluster off takes the fallback out", func(t *testing.T) {
		p, e, east, c := inBase(t, addWish())
		west := east.DeepCopy()
		west.Spec.Target.Cluster = "west"
		west.Status.ForecastTrigger = nil
		east.Spec.Paused = true
		eastW := addWish()
		westW := old(TriggerWish{Want: TriggerRemove, ScaledObject: "api", LiveHas: true, MinReplicas: 2})
		eastW.Address, westW.Address = "http://sartor-forecast.agent.svc:8082", "http://sartor-forecast.agent.svc:8082"
		e.Others = func(_ context.Context, tl *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
			if tl.Spec.Target.Cluster == "west" {
				return []autoscalingv1alpha1.Tailoring{*east}, nil
			}
			return []autoscalingv1alpha1.Tailoring{*west}, nil
		}
		e.ForecastTrigger = func(_ context.Context, tl *autoscalingv1alpha1.Tailoring, _ autoscalingv1alpha1.ForecastMode) (*TriggerWish, error) {
			if tl.Spec.Target.Cluster == "west" {
				return westW, nil
			}
			return eastW, nil
		}
		e.forecastTriggerStep(t.Context(), east, c, logr.Discard())
		e.forecastTriggerStep(t.Context(), west, c, logr.Discard())
		content, ok := p.File(west.Status.BranchName, triggerPath)
		require.True(t, ok)
		assert.Contains(t, content, "metrics-api", "the trigger stays for east")
		assert.NotContains(t, content, "fallback:", "the fallback is taken out")
	})
	t.Run("off with old KEDA waits at most a day after closing", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		*wish = *old(TriggerWish{Want: TriggerRemove, ScaledObject: "api", LiveHas: true, MinReplicas: 2})
		start := e.Now()
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		require.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)
		closePR(p, tl, start, false)
		e.Now = func() time.Time { return start.Add(12 * time.Hour) }
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Len(t, p.PullRequests(), 1, "still waiting")
		e.Now = func() time.Time { return start.Add(25 * time.Hour) }
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		assert.Len(t, p.PullRequests(), 2, "proposed again after a day")
	})
	t.Run("removed for somebody else's fallback comes back after KEDA update", func(t *testing.T) {
		p, e, east, c := inBase(t, addWish())
		f, _ := p.File("main", triggerPath)
		p.SetFile("main", triggerPath, strings.Replace(f, "replicas: 2", "replicas: 7", 1))
		west := east.DeepCopy()
		west.Spec.Target.Cluster = "west"
		eastW, westW := old(*addWish()), old(*addWish())
		eastW.Address, westW.Address = "http://sartor-forecast.agent.svc:8082", "http://sartor-forecast.agent.svc:8082"
		e.Others = func(_ context.Context, tl *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
			if tl.Spec.Target.Cluster == "west" {
				return []autoscalingv1alpha1.Tailoring{*east}, nil
			}
			return []autoscalingv1alpha1.Tailoring{*west}, nil
		}
		e.ForecastTrigger = func(_ context.Context, tl *autoscalingv1alpha1.Tailoring, _ autoscalingv1alpha1.ForecastMode) (*TriggerWish, error) {
			if tl.Spec.Target.Cluster == "west" {
				return westW, nil
			}
			return eastW, nil
		}
		e.forecastTriggerStep(t.Context(), east, c, logr.Discard())
		f, _ = p.File(east.Status.BranchName, triggerPath)
		p.SetFile("main", triggerPath, f)
		closePR(p, east, e.Now(), true)
		e.forecastTriggerStep(t.Context(), west, c, logr.Discard())
		e.forecastTriggerStep(t.Context(), east, c, logr.Discard())
		assert.NotEqual(t, autoscalingv1alpha1.ForecastTriggerRemoved, west.Status.ForecastTrigger.State)
		assert.NotEqual(t, autoscalingv1alpha1.ForecastTriggerRemoved, east.Status.ForecastTrigger.State)
		*eastW, *westW = *addWish(), *addWish()
		eastW.Address, westW.Address = "http://sartor-forecast.agent.svc:8082", "http://sartor-forecast.agent.svc:8082"
		e.forecastTriggerStep(t.Context(), west, c, logr.Discard())
		assert.Equal(t, autoscalingv1alpha1.ForecastTriggerProposed, west.Status.ForecastTrigger.State)
	})
	t.Run("new minimum merged, then downgrade takes only the fallback out", func(t *testing.T) {
		wish := addWish()
		p, e, tl, c := inBase(t, wish)
		wish.MinReplicas = 3
		e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		f, _ := p.File(tl.Status.BranchName, triggerPath)
		p.SetFile("main", triggerPath, f)
		closePR(p, tl, e.Now(), true)
		*wish = *old(*wish)
		for range 3 {
			e.forecastTriggerStep(t.Context(), tl, c, logr.Discard())
		}
		content, ok := p.File(tl.Status.BranchName, triggerPath)
		require.True(t, ok)
		assert.Contains(t, content, "metrics-api", "the trigger stays")
		assert.NotContains(t, content, "fallback:", "only the fallback goes")
	})
}
