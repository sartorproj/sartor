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

package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/incluster"
)

const automatically = `{"priority": 5, "settings": {"applyWith": "agent", "applyAutomatically": true}}`

// newAutomatic has metrics that tell that no container ran out of memory.
func newAutomatic(t *testing.T) *applying {
	t.Helper()
	a := newApplying(t, automatically)
	a.killsOf(map[string]int{"app": 0}, "")
	return a
}

// keep is what the server does for changes that were applied automatically.
func (a *applying) keep() {
	a.t.Helper()
	require.NoError(a.t, inLanes(context.WithoutCancel(a.t.Context()), a.server, a.server.keepInGit))
}

// can lets the agent say what the API of its cluster has.
func (a *applying) can(capabilities ...string) {
	a.east.Set(a.t, "capabilities = array_cat(array_remove(array_remove(capabilities, 'cluster.resize/v1'), 'cluster.new-pods/v1'), $2)", capabilities)
}

func (a *applying) applied() *autoscalingv1alpha1.ChangeApplied {
	a.t.Helper()
	s := a.status(a.east, "api")
	for i := range s.Changes {
		if c := s.Changes[i].Applied; c != nil {
			return c
		}
	}
	require.Fail(a.t, "no change of the agent")
	return nil
}

// TestAutomatic applies a change that nobody has looked at, and puts it into Git.
func TestAutomatic(t *testing.T) {
	a := newAutomatic(t)
	s := a.analyzeNow()
	assert.Equal(t, engine.ReasonSentToAgent, readyCondition(t, s).Reason, readyCondition(t, s).Message)
	require.Len(t, a.sent(), 1)
	assert.True(t, a.sent()[0].GetAutomatic())
	assert.True(t, a.entry().Automatic)
	r := a.request()
	assert.Equal(t, approval.Used, r.State)
	assert.True(t, r.Automatic())
	assert.Equal(t, 1, a.count("audit_events WHERE action = 'approval.approve' AND (details->>'automatic')::bool AND actor->>'kind' = 'system'"))

	a.keep()
	assert.Zero(t, a.git.Commits(), "the first pod hasn't shown yet that the values are good")
	a.reach(autoscalingv1alpha1.AppliedFirst)
	a.keep()
	assert.Zero(t, a.git.Commits())
	a.reach(autoscalingv1alpha1.AppliedBatches)
	a.keep()
	require.Len(t, a.git.PullRequests(), 1)
	assert.Contains(t, a.git.PullRequests()[0].Body, "120m")
	in := a.applied().InGit
	require.NotNil(t, in)
	assert.Equal(t, autoscalingv1alpha1.InGitOpened, in.State, in.Message)
	assert.Equal(t, a.status(a.east, "api").Changes[0].ID, in.Change)
	assert.True(t, a.applied().Automatic)

	// While it is open, nothing is applied, written or taken back, however often somebody looks.
	commits := a.git.Commits()
	for range 3 {
		a.keep()
		a.analyzeNow()
		a.apply()
	}
	a.reach(autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone)
	assert.Equal(t, autoscalingv1alpha1.InGitOpened, a.applied().InGit.State, "what the agent says later doesn't change that")
	assert.Equal(t, commits, a.git.Commits())
	assert.Len(t, a.git.PullRequests(), 1)
	assert.Len(t, a.sent(), 1)
	assert.Equal(t, 1, a.count("approvals"))
}

// TestAutomatic_OffByDefault has everything that leaves the decision to people.
func TestAutomatic_OffByDefault(t *testing.T) {
	for name, tt := range map[string]struct {
		policy string
		change func(*applying)
	}{
		"only the agent": {withAgent, func(*applying) {}},
		"an override":    {automatically, func(a *applying) { a.override(`{"settings": {"applyAutomatically": false}}`) }},
		"another policy": {automatically, func(a *applying) {
			a.policy("ask-all", `{"priority": 1, "guardrails": {"approval": {"required": true}}}`)
		}},
		"a higher policy": {automatically, func(a *applying) {
			a.policy("high", `{"priority": 9, "settings": {"applyWith": "agent"}}`)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApplying(t, tt.policy)
			tt.change(a)
			r := a.pending()
			a.apply()
			assert.Empty(t, a.sent())
			require.NoError(t, a.decide(bob, r, true))
			a.apply()
			require.Len(t, a.sent(), 1)
			assert.False(t, a.sent()[0].GetAutomatic())
			a.reach(autoscalingv1alpha1.AppliedBatches)
			a.keep()
			assert.Zero(t, a.git.Commits(), "a person decides about a pull request")
		})
	}
}

// TestAutomatic_Asked has somebody who asks for what the analysis holds back. Others approve it.
func TestAutomatic_Asked(t *testing.T) {
	a := newApplying(t, withAgent)
	a.analyzeNow()
	a.replaced(automatically)
	a.ask(person(ann))
	r := a.request()
	assert.Equal(t, approval.Pending, r.State)
	require.ErrorIs(t, a.decide(ann, r, true), approval.ErrOwn)
	a.apply()
	assert.Empty(t, a.sent())
}

// TestAttack_AutomaticLater changes the rules while an automatic change waits.
func TestAttack_AutomaticLater(t *testing.T) {
	for name, change := range map[string]func(*applying){
		"an approval is needed": func(a *applying) { a.replaced(withAgent) },
		"only pull requests":    func(a *applying) { a.policy("only", `{"priority": 1, "guardrails": {"pullRequestOnly": true}}`) },
		"paused":                func(a *applying) { a.override(`{"paused": true}`) },
		"the stored values": func(a *applying) {
			a.exec(`UPDATE approvals SET content = replace(content::text, '120m', '121m')::jsonb`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAutomatic(t)
			require.NoError(t, a.brake(incluster.Pause, appNamespace))
			a.analyzeNow()
			assert.Empty(t, a.sent(), "everything is paused")
			r := a.request()
			assert.Equal(t, approval.Approved, r.State)
			change(a)
			require.NoError(t, a.brake(incluster.None, appNamespace))
			a.apply()
			for _, m := range a.sent() {
				assert.NotEqual(t, r.ChangeID, m.GetChange())
			}
		})
	}
	t.Run("nothing changes", func(t *testing.T) {
		a := newAutomatic(t)
		require.NoError(t, a.brake(incluster.Pause, appNamespace))
		a.analyzeNow()
		require.NoError(t, a.brake(incluster.None, appNamespace))
		a.apply()
		require.Len(t, a.sent(), 1)
		assert.True(t, a.sent()[0].GetAutomatic())
	})
}

// TestAutomatic_Undone has a change that wasn't good. Its pull request goes, and it doesn't come back.
func TestAutomatic_Undone(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	a.keep()
	require.Len(t, a.git.PullRequests(), 1)
	a.reach(autoscalingv1alpha1.AppliedUndone)
	a.keep()
	assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
	assert.Equal(t, autoscalingv1alpha1.InGitClosed, a.applied().InGit.State, a.applied().InGit.Message)
	a.keep()

	a.replaced(`{"priority": 5, "settings": {"applyWith": "agent", "applyAutomatically": true, "cooldownPeriod": "1h"}}`)
	var s *autoscalingv1alpha1.TailoringStatus
	for range 3 {
		s = a.analyzeNow()
		a.apply()
		a.keep()
	}
	assert.Equal(t, reasonUndone, readyCondition(t, s).Reason, readyCondition(t, s).Message)
	assert.Len(t, a.sent(), 1)
	assert.Len(t, a.git.PullRequests(), 1)
	a.ask(person(ann))
	assert.Equal(t, approval.Pending, a.request().State, "a person can still ask for it")
}

// TestAutomatic_UndoneWithOtherValues has a pull request with what somebody asked for since.
func TestAutomatic_UndoneWithOtherValues(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	a.keep()
	a.exec(`UPDATE tailoring_status SET status = jsonb_set(status::jsonb, '{changes,0,written,0,requests,cpu}', '"777m"')::json`)
	a.reach(autoscalingv1alpha1.AppliedUndone)
	a.keep()
	assert.Equal(t, provider.StateOpen, a.git.PullRequests()[0].State)
	assert.Equal(t, autoscalingv1alpha1.InGitNotNeeded, a.applied().InGit.State)
}

// TestAutomatic_Failed has pods that couldn't get the values. Git is the other way, and nobody
// waits for a cooldown.
func TestAutomatic_Failed(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedFailed)
	a.keep()
	assert.Zero(t, a.git.Commits())
	s := a.analyzeNow()
	require.Len(t, a.git.PullRequests(), 1, readyCondition(t, s).Message)
	assert.Contains(t, a.git.PullRequests()[0].Body, "120m")
	commits := a.git.Commits()
	a.analyzeNow()
	a.apply()
	assert.Equal(t, commits, a.git.Commits())
	assert.Len(t, a.sent(), 1)
}

// TestAutomatic_FailedWithoutGit has nowhere else to go, and doesn't try the same again right away.
func TestAutomatic_FailedWithoutGit(t *testing.T) {
	a := newApplying(t, `{"priority": 5, "settings": {"applyWith": "agent", "applyAutomatically": true, "cooldownPeriod": "1h"}}`)
	a.east.Send(t, tailoring("api"), deployment("api"), namespaceObject())
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedFailed)
	a.later.Add(int64(10 * time.Hour)) // And each analysis is 7 hours later.
	ready := readyCondition(t, a.analyzeNow())
	assert.Contains(t, ready.Message, "was undone or failed, so none is applied automatically until")
	assert.Len(t, a.sent(), 1)
	a.later.Add(int64(time.Hour))
	ready = readyCondition(t, a.analyzeNow())
	assert.Len(t, a.sent(), 2, ready.Message)
	assert.Empty(t, a.git.PullRequests())
}

// TestAutomatic_Refused has an agent that doesn't take the change.
func TestAutomatic_Refused(t *testing.T) {
	a := newAutomatic(t)
	a.agent.Ahead = func() time.Duration { return time.Duration(a.later.Load()) + time.Hour }
	a.analyzeNow()
	require.Len(t, a.changes(history.Failed), 1)
	assert.True(t, a.applied().Automatic)
	a.analyzeNow()
	assert.Len(t, a.git.PullRequests(), 1)
}

// TestAutomatic_UnknownKills has metrics that don't tell whether pods ran out of memory.
func TestAutomatic_UnknownKills(t *testing.T) {
	a := newApplying(t, automatically)
	a.scaledOn(corev1.ResourceCPU)
	s := a.analyzeNow()
	assert.Empty(t, a.sent(), "nobody has looked at it")
	assert.Len(t, a.git.PullRequests(), 1, readyCondition(t, s).Message)
}

// TestAutomatic_FailingSignals has metrics that can't be read, also not in parts.
func TestAutomatic_FailingSignals(t *testing.T) {
	a := newApplying(t, automatically)
	a.killsOf(map[string]int{"app": 0}, `"oom_possible"`)
	s := a.analyzeNow()
	assert.Equal(t, engine.ReasonSignalsUnavailable, readyCondition(t, s).Reason)
	assert.Empty(t, a.sent())
	assert.Empty(t, a.git.PullRequests())
}

// TestAutomatic_Clusters has what the API of the cluster can do.
func TestAutomatic_Clusters(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*applying)
		inGit  bool
	}{
		"running pods and new ones": {func(a *applying) { a.can(agentlink.CapabilityResize, agentlink.CapabilityNewPods) }, false},
		"only running pods": {func(a *applying) {
			a.can(agentlink.CapabilityResize)
			a.east.Set(a.t, "kubernetes_version = 'v1.33.4'")
		}, false},
		"no resize": {func(a *applying) { a.can(agentlink.CapabilityNoResize) }, true},
		"an old agent": {func(a *applying) {
			a.east.Set(a.t, "kubernetes_version = 'v1.33.4', capabilities = array_remove(capabilities, 'apply/v1')")
		}, true},
		"the switch of the agent": {func(a *applying) {
			a.east.Set(a.t, "capabilities = array_remove(capabilities, 'apply/v1')")
		}, true},
		"another autoscaler for cpu":  {func(a *applying) { a.scaledOn(corev1.ResourceCPU) }, false},
		"another autoscaler for both": {func(a *applying) { a.scaledOn(corev1.ResourceCPU, corev1.ResourceMemory) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAutomatic(t)
			tt.change(a)
			s := a.analyzeNow()
			ready := readyCondition(t, s)
			if tt.inGit {
				assert.Empty(t, a.sent(), ready.Message)
				assert.Len(t, a.git.PullRequests(), 1, ready.Message)
				return
			}
			require.Len(t, a.sent(), 1, ready.Message)
			assert.Zero(t, a.git.Commits())
			if name == "another autoscaler for cpu" {
				assert.Equal(t, "200m", a.sent()[0].GetContainers()[0].GetTo().GetCpuRequest())
				assert.Contains(t, ready.Message, "Not applied to running pods: cpu of app: the HorizontalPodAutoscaler scales")
			}
		})
	}
}

// scaledOn adds a HorizontalPodAutoscaler for the use of what is requested.
func (a *applying) scaledOn(names ...corev1.ResourceName) {
	a.t.Helper()
	hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "scales"}, Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
		ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "api"}, MaxReplicas: 4,
	}}
	for _, name := range names {
		hpa.Spec.Metrics = append(hpa.Spec.Metrics, autoscalingv2.MetricSpec{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
			Name: name, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: new(int32(80))},
		}})
	}
	a.east.Send(a.t, written("api", "east.yaml"), deployment("api"), namespaceObject(), hpa)
}

// TestAutomatic_GitAway has a Git provider that fails for a while. Nothing is lost.
func TestAutomatic_GitAway(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	working := a.server.NewGitProvider
	a.server.NewGitProvider = func(provider.Config) (provider.Provider, error) { return nil, assert.AnError }
	a.keep()
	in := a.applied().InGit
	require.NotNil(t, in)
	assert.Equal(t, autoscalingv1alpha1.InGitWaiting, in.State)
	require.NotNil(t, in.TryAt)
	a.server.NewGitProvider = working
	a.keep()
	assert.Zero(t, a.git.Commits(), "it isn't tried all the time")
	a.later.Add(int64(time.Hour))
	a.keep()
	assert.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, autoscalingv1alpha1.InGitOpened, a.applied().InGit.State)
}

// TestAutomatic_EndLost loses what became of the pull request after it was opened.
func TestAutomatic_EndLost(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	a.keep()
	a.exec(`UPDATE tailoring_status SET status = (status::jsonb #- '{changes,1,applied,inGit}')::json`)
	require.Nil(t, a.applied().InGit)
	a.keep()
	assert.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, autoscalingv1alpha1.InGitOpened, a.applied().InGit.State)
}
