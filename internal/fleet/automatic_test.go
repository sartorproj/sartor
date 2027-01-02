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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/incluster"
	"github.com/sartorproj/sartor/internal/service"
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
	assert.Equal(t, 1, a.count("audit_events WHERE action = 'approval.approve' AND (details->>'automatic')::bool AND details->>'automaticBy' <> '' AND actor->>'kind' = 'system'"))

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

// TestAutomatic_Failed has pods that couldn't get the values, and none showed that they are good.
// Git gets nothing from it: after the hold the agent tries again, and only a change that a pod
// showed to be good goes to Git.
func TestAutomatic_Failed(t *testing.T) {
	a := newApplying(t, shortly)
	a.killsOf(map[string]int{"app": 0}, "")
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedFailed)
	a.keep()
	assert.Zero(t, a.git.Commits())
	a.analyzeNow()
	assert.Empty(t, a.git.PullRequests(), "no pod has shown that the values are good")
	assert.Len(t, a.sent(), 1)

	a.later.Add(int64(25 * time.Hour))
	a.analyzeNow()
	a.orders()
	assert.Len(t, a.sent(), 2, "the agent tries it again")
	assert.Empty(t, a.git.PullRequests())

	a.reach(autoscalingv1alpha1.AppliedWaiting)
	a.keep()
	require.Len(t, a.git.PullRequests(), 1, readyCondition(t, a.analyzeNow()).Message)
	assert.Contains(t, a.git.PullRequests()[0].Body, "120m")
	commits := a.git.Commits()
	a.analyzeNow()
	a.apply()
	assert.Equal(t, commits, a.git.Commits())
	assert.Len(t, a.sent(), 2)
}

// fail ends the change of the agent before a pod showed that the values are good.
func (a *applying) fail(reason, message string) {
	a.t.Helper()
	a.reach(autoscalingv1alpha1.AppliedFirst)
	a.agent.Change(a.t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) {
		e := r.Workloads["Deployment/api"]
		e.Phase, e.Reason, e.Message, e.Since = autoscalingv1alpha1.AppliedFailed, reason, message, metav1.NewTime(time.Now().Add(a.agent.Ahead()))
		r.Workloads["Deployment/api"] = e
	})
	a.agent.Report(a.t)
	a.follow()
	require.Equal(a.t, reason, a.applied().Reason)
}

// TestAutomatic_FailedTrial has no pod that did well with the values, or a trial that was only
// interrupted, so Git doesn't get them either.
func TestAutomatic_FailedTrial(t *testing.T) {
	for _, reason := range []string{"NotReady", "NoPodStayed", "Incomplete", "Expired", "ChangedByOthers"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			a := newApplying(t, shortly)
			a.killsOf(map[string]int{"app": 0}, "")
			a.analyzeNow()
			a.fail(reason, "It failed.")
			a.keep()
			ready := readyCondition(t, a.analyzeNow())
			assert.Equal(t, reasonUndone, ready.Reason, ready.Message)
			assert.Empty(t, a.git.PullRequests())
			assert.Len(t, a.sent(), 1)

			a.later.Add(int64(24 * time.Hour))
			a.analyzeNow()
			a.orders()
			assert.Empty(t, a.git.PullRequests())
			assert.Len(t, a.sent(), 2, "the agent tries it again")
		})
	}
}

// TestAutomatic_NotPossible has nodes that don't let a running pod have the values. Git is the other
// way, nobody waits for a cooldown, and whoever merges it knows that nothing has tried them.
func TestAutomatic_NotPossible(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.fail(autoscalingv1alpha1.AppliedResizeNotPossible, autoscalingv1alpha1.AppliedNoneTried+"The node has no room for more.")
	a.keep()
	assert.Zero(t, a.git.Commits(), "it doesn't follow a change that was applied")
	s := a.analyzeNow()
	require.Len(t, a.git.PullRequests(), 1, readyCondition(t, s).Message)
	const untried = "No pod has tried these values.** The agent was to try them in a running pod first, but the resize wasn't possible: The node has no room for more.\n"
	assert.Contains(t, a.git.PullRequests()[0].Body, untried)
	commits := a.git.Commits()
	for range 5 {
		a.analyzeNow()
		a.apply()
	}
	assert.Equal(t, commits, a.git.Commits())
	assert.Len(t, a.git.PullRequests(), 1)
	assert.Contains(t, a.git.PullRequests()[0].Body, untried)
	assert.Len(t, a.sent(), 1)

	// Somebody doesn't want it. The cooldown counts for the next one.
	_, err := a.git.ClosePullRequest(t.Context(), "", a.git.PullRequests()[0].Number, "No.")
	require.NoError(t, err)
	for range 5 {
		a.analyzeNow()
		a.apply()
		a.keep()
	}
	assert.Len(t, a.git.PullRequests(), 1)
	assert.Len(t, a.sent(), 1)
}

// TestAutomatic_UndoneBeforeTried has a first pod that did badly.
func TestAutomatic_UndoneBeforeTried(t *testing.T) {
	a := newApplying(t, shortly)
	a.killsOf(map[string]int{"app": 0}, "")
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedUndone)
	for range 3 {
		a.keep()
		a.analyzeNow()
		a.apply()
	}
	assert.Empty(t, a.git.PullRequests())
	assert.Len(t, a.sent(), 1)
}

// TestAutomatic_TriedText has a pull request that follows a trial.
func TestAutomatic_TriedText(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedWaiting)
	a.keep()
	require.Len(t, a.git.PullRequests(), 1)
	assert.NotContains(t, a.git.PullRequests()[0].Body, "No pod has tried")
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

// TestAutomatic_Refused has an agent that doesn't take the change. No pod has shown that the
// values are good, so Git gets nothing from it.
func TestAutomatic_Refused(t *testing.T) {
	a := newAutomatic(t)
	a.agent.Ahead = func() time.Duration { return time.Duration(a.later.Load()) + time.Hour }
	a.analyzeNow()
	require.Len(t, a.changes(history.Failed), 1)
	assert.True(t, a.applied().Automatic)
	a.analyzeNow()
	assert.Empty(t, a.git.PullRequests())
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

// stopped waits for an analysis that begins now and comes to no recommendation, and returns why.
func (a *applying) stopped() (c *metav1.Condition) {
	a.t.Helper()
	a.sync(a.server)
	a.later.Add(int64(7 * time.Hour))
	a.exec("UPDATE jobs SET run_at = now() WHERE kind = 'analyze'")
	stop := a.analyze(a.server)
	defer stop()
	a.eventually(func() bool {
		if s := a.status(a.east, "api"); s != nil {
			c = meta.FindStatusCondition(s.Conditions, engine.ConditionTypeAnalyzed)
		}
		return c != nil && c.Status == metav1.ConditionFalse && a.count("jobs WHERE kind = 'analyze' AND leased_until IS NULL AND run_at > now()") == 1
	}, "no failed analysis")
	return c
}

// TestAutomatic_ScalingSignalsUnread has a HorizontalPodAutoscaler whose usage can't be read. The
// request for one pod could be too low for it.
func TestAutomatic_ScalingSignalsUnread(t *testing.T) {
	a := newAutomatic(t)
	a.scaledOn(corev1.ResourceCPU)
	a.killsOf(map[string]int{"app": 0}, `"total_median"`)
	c := a.stopped()
	assert.Equal(t, engine.ReasonMetricsQueryError, c.Reason)
	assert.Contains(t, c.Message, "the usage and replicas for the HorizontalPodAutoscaler scales can't be read: ")
	a.apply()
	a.keep()
	assert.Empty(t, a.sent())
	assert.Empty(t, a.git.PullRequests())

	a.killsOf(map[string]int{"app": 0}, "")
	a.analyzeNow()
	assert.Len(t, a.sent(), 1, "it goes on once they are back")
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
	a.east.Send(a.t, written("api", "east.yaml"), deployment("api"), namespaceObject(), scalesOn(names...))
}

func scalesOn(names ...corev1.ResourceName) *autoscalingv2.HorizontalPodAutoscaler {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "scales"}, Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
		ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "api"}, MaxReplicas: 4,
	}}
	for _, name := range names {
		hpa.Spec.Metrics = append(hpa.Spec.Metrics, autoscalingv2.MetricSpec{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
			Name: name, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: new(int32(80))},
		}})
	}
	return hpa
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

	a.exec(`UPDATE tailoring_status SET status = (status::jsonb #- '{changes,1,applied,inGit}')::json`)
	a.reach(autoscalingv1alpha1.AppliedUndone)
	a.keep()
	assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State, "also when it is undone before the next look")
}

// shortly is automatically without a long cooldown.
const shortly = `{"priority": 5, "settings": {"applyWith": "agent", "applyAutomatically": true, "cooldownPeriod": "1h"}}`

// forget is an agent, or a CRD, of an earlier version: it doesn't know that the change is automatic.
func (a *applying) forget() {
	a.agent.Change(a.t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) {
		e := r.Workloads["Deployment/api"]
		e.Automatic = false
		r.Workloads["Deployment/api"] = e
	})
}

func TestAutomatic_EarlierAgent(t *testing.T) {
	t.Run("done", func(t *testing.T) {
		a := newAutomatic(t)
		a.analyzeNow()
		a.forget()
		a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
		a.keep()
		assert.True(t, a.applied().Automatic)
		assert.Len(t, a.git.PullRequests(), 1)
	})
	t.Run("done, and it says nothing about a trial", func(t *testing.T) {
		for pods, requests := range map[int32]int{0: 0, 2: 1} {
			a := newAutomatic(t)
			a.agent.Untried = true
			a.analyzeNow()
			a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching)
			a.agent.Change(t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) {
				e := r.Workloads["Deployment/api"]
				e.Wanted, e.Live = pods, pods
				r.Workloads["Deployment/api"] = e
			})
			a.reach(autoscalingv1alpha1.AppliedDone)
			a.keep()
			assert.Len(t, a.git.PullRequests(), requests, "with %d pods", pods)
		}
	})
	t.Run("failed", func(t *testing.T) {
		a := newAutomatic(t)
		a.analyzeNow()
		a.forget()
		a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedFailed)
		a.replaced(shortly)
		for range 3 {
			a.analyzeNow()
			a.apply()
		}
		assert.Len(t, a.sent(), 1)
		assert.Empty(t, a.git.PullRequests(), "an earlier agent hasn't shown that the values are good either")
	})
}

// TestAutomatic_AskedAfterUndo has a person who asks for what was undone. Analyses leave that alone.
func TestAutomatic_AskedAfterUndo(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	a.keep()
	a.reach(autoscalingv1alpha1.AppliedUndone)
	a.keep()
	a.replaced(shortly)
	a.analyzeNow()
	a.ask(person(ann))
	for range 3 {
		a.analyzeNow()
		a.apply()
	}
	r := a.request()
	require.Equal(t, approval.Pending, r.State, r.Message)
	assert.Len(t, a.sent(), 1)
	require.ErrorIs(t, a.decide(ann, r, true), approval.ErrOwn)
	require.NoError(t, a.decide(bob, r, true))
	a.apply()
	require.Len(t, a.sent(), 2)
	assert.False(t, a.sent()[1].GetAutomatic())
}

// TestAttack_AutomaticStale has an approval of Sartor itself that waits while the metrics go away.
func TestAttack_AutomaticStale(t *testing.T) {
	a := newAutomatic(t)
	require.NoError(t, a.brake(incluster.Pause, appNamespace))
	a.analyzeNow()
	require.Equal(t, approval.Approved, a.request().State)
	a.killsOf(map[string]int{"app": 0}, `"oom_possible"`)
	s := a.analyzeNow()
	assert.Equal(t, engine.ReasonSignalsUnavailable, readyCondition(t, s).Reason)
	assert.Equal(t, approval.Ended, a.request().State)
	require.NoError(t, a.brake(incluster.None, appNamespace))
	a.apply()
	assert.Empty(t, a.sent())

	a.killsOf(map[string]int{"app": 0}, "")
	a.analyzeNow()
	assert.Len(t, a.sent(), 1, "it goes on once they are back")
}

// gitOf lets a test see and change what Sartor asks the Git provider for.
type gitOf struct {
	provider.Provider
	closes    int
	failing   bool
	elsewhere bool
}

func (g *gitOf) GetPullRequest(ctx context.Context, repository string, number int) (*provider.PullRequest, error) {
	pr, err := g.Provider.GetPullRequest(ctx, repository, number)
	if pr != nil && g.elsewhere {
		pr.URL = "https://github.com/acme/other/pull/1"
	}
	return pr, err
}

func (g *gitOf) ClosePullRequest(ctx context.Context, repository string, number int, comment string) (*provider.PullRequest, error) {
	g.closes++
	if g.failing {
		return nil, assert.AnError
	}
	return g.Provider.ClosePullRequest(ctx, repository, number, comment)
}

func (a *applying) through(g *gitOf) *gitOf {
	working := a.server.NewGitProvider
	a.server.NewGitProvider = func(c provider.Config) (provider.Provider, error) {
		p, err := working(c)
		g.Provider = p
		return g, err
	}
	return g
}

// opened returns a fleet whose automatic change has its pull request.
func opened(t *testing.T) *applying {
	t.Helper()
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	a.keep()
	require.Len(t, a.git.PullRequests(), 1)
	return a
}

// TestAutomatic_SameAfterUndo has a pull request with the same values that somebody wanted after the undo.
func TestAutomatic_SameAfterUndo(t *testing.T) {
	for since, state := range map[string]string{"before": provider.StateClosed, "after": provider.StateOpen} {
		t.Run(since, func(t *testing.T) {
			a := opened(t)
			a.exec(`UPDATE tailoring_status SET status = (status::jsonb #- '{changes,1,applied,inGit}')::json`)
			if since == "before" {
				a.later.Add(int64(time.Hour))
			}
			a.reach(autoscalingv1alpha1.AppliedUndone)
			if since == "after" {
				a.exec(`UPDATE tailoring_status SET status = jsonb_set(status::jsonb, '{changes,0,createdAt}', '"2099-01-01T00:00:00Z"')::json`)
			}
			a.keep()
			assert.Equal(t, state, a.git.PullRequests()[0].State)
		})
	}
}

func TestAutomatic_CloseFails(t *testing.T) {
	a := opened(t)
	g := a.through(&gitOf{failing: true})
	a.reach(autoscalingv1alpha1.AppliedUndone)
	ctx := context.WithoutCancel(t.Context())
	require.ErrorIs(t, inLanes(ctx, a.server, a.server.keepInGit), assert.AnError)
	for range 3 {
		a.keep()
	}
	assert.Equal(t, 1, g.closes, "it isn't tried all the time")
	in := a.applied().InGit
	assert.Equal(t, autoscalingv1alpha1.InGitOpened, in.State)
	assert.Contains(t, in.Message, "It couldn't be closed yet: ")
	require.NotNil(t, in.TryAt)
	g.failing = false
	a.later.Add(int64(time.Hour))
	a.keep()
	assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
	assert.Equal(t, autoscalingv1alpha1.InGitClosed, a.applied().InGit.State)
}

func TestAttack_AutomaticOtherRepository(t *testing.T) {
	a := opened(t)
	g := a.through(&gitOf{elsewhere: true})
	a.reach(autoscalingv1alpha1.AppliedUndone)
	a.keep()
	assert.Zero(t, g.closes, "it is somebody else's")
	assert.Equal(t, autoscalingv1alpha1.InGitNotNeeded, a.applied().InGit.State)
}

// TestAutomatic_TwoServers has two that look at the same time, and the second is later.
func TestAutomatic_TwoServers(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	row := inGitRow{home: "east"}
	row.cluster, row.Namespace, row.Name = a.east.ID, appNamespace, "api"
	due := a.server.dueInGit(row, a.status(a.east, "api").Changes)
	require.Len(t, due, 1)
	a.keep()
	require.NoError(t, a.server.settleInGit(context.WithoutCancel(t.Context()), due[0]))
	assert.Equal(t, autoscalingv1alpha1.InGitOpened, a.applied().InGit.State)
	a.reach(autoscalingv1alpha1.AppliedUndone)
	a.keep()
	require.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
}

// TestAutomatic_NeedsApproval has a policy that requires an approval once the change was sent.
func TestAutomatic_NeedsApproval(t *testing.T) {
	waiting := func(t *testing.T) (*applying, *approval.Request) {
		t.Helper()
		a := newAutomatic(t)
		a.analyzeNow()
		a.policy("ask-all", `{"priority": 1, "guardrails": {"approval": {"required": true}}}`)
		a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
		a.keep()
		r := a.request()
		require.Equal(t, approval.Pending, r.State)
		require.Empty(t, a.git.PullRequests())
		in := a.applied().InGit
		require.Equal(t, autoscalingv1alpha1.InGitWaitingForApproval, in.State)
		require.Equal(t, r.ChangeID, in.Change)
		return a, r
	}
	t.Run("approved and undone", func(t *testing.T) {
		a, r := waiting(t)
		require.NoError(t, a.decide(bob, r, true))
		a.apply()
		require.Len(t, a.git.PullRequests(), 1)
		a.keep()
		assert.Equal(t, autoscalingv1alpha1.InGitOpened, a.applied().InGit.State)
		a.reach(autoscalingv1alpha1.AppliedUndone)
		a.keep()
		assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
	})
	t.Run("undone before", func(t *testing.T) {
		a, _ := waiting(t)
		a.reach(autoscalingv1alpha1.AppliedUndone)
		a.keep()
		assert.Equal(t, approval.Ended, a.request().State)
		assert.Equal(t, autoscalingv1alpha1.InGitNotNeeded, a.applied().InGit.State)
		assert.Empty(t, a.git.PullRequests())
	})
	t.Run("nobody has decided", func(t *testing.T) {
		a, r := waiting(t)
		before := a.applied().InGit.TryAt
		a.later.Add(int64(time.Hour))
		a.keep()
		in := a.applied().InGit
		assert.Equal(t, autoscalingv1alpha1.InGitWaitingForApproval, in.State)
		assert.Equal(t, r.ChangeID, in.Change)
		assert.True(t, in.TryAt.After(before.Time))
		assert.Equal(t, approval.Pending, a.request().State)
	})
	t.Run("rejected", func(t *testing.T) {
		a, r := waiting(t)
		require.NoError(t, a.decide(bob, r, false))
		a.later.Add(int64(time.Hour))
		a.keep()
		a.keep()
		assert.Equal(t, autoscalingv1alpha1.InGitNotNeeded, a.applied().InGit.State, a.applied().InGit.Message)
		assert.Empty(t, a.git.PullRequests())
	})
}

// TestAutomatic_Class has another container with only limits, which Kubernetes takes as its requests.
func TestAutomatic_Class(t *testing.T) {
	list := func(cpu, memory string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
	}
	for name, requests := range map[string]corev1.ResourceList{"both": list("10m", "32Mi"), "only limits": nil} {
		t.Run(name, func(t *testing.T) {
			d := deployment("api")
			d.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{Requests: list("200m", "1Gi"), Limits: list("200m", "1Gi")}
			d.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "init", Resources: corev1.ResourceRequirements{Requests: requests, Limits: list("10m", "32Mi")}}}
			a := newApplyingOf(t, `{"priority": 5, "settings": {"applyWith": "agent", "applyAutomatically": true,
				"recommendationPolicy": {"limits": {"memory": "request-plus-headroom"}}}}`, d)
			a.killsOf(map[string]int{"app": 0}, "")
			a.analyzeNow()
			assert.Empty(t, a.sent())
		})
	}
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

	a.exec(`UPDATE tailoring_status SET status = (status::jsonb #- '{changes,1,applied,inGit}')::json`)
	a.reach(autoscalingv1alpha1.AppliedUndone)
	a.keep()
	assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State, "also when it is undone before the next look")
}

// TestAutomatic_ObjectsUnread has an agent that can't read what could change the values or who
// else sets them.
func TestAutomatic_ObjectsUnread(t *testing.T) {
	for kind, state := range map[string]string{
		"HorizontalPodAutoscaler": clusters.CollectorForbidden, "VerticalPodAutoscaler": clusters.CollectorFailed,
		"LimitRange": clusters.CollectorFailed, "ResourceQuota": clusters.CollectorForbidden,
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			a := newAutomatic(t)
			a.collects(kind, state)
			c := a.stopped()
			want := map[string]string{clusters.CollectorForbidden: engine.ReasonTargetForbidden, clusters.CollectorFailed: engine.ReasonTargetUnreadable}
			assert.Equal(t, want[state], c.Reason, c.Message)
			assert.Contains(t, c.Message, kind)
			a.apply()
			a.keep()
			assert.Empty(t, a.sent())
			assert.Zero(t, a.git.Commits())

			a.collects(kind, clusters.CollectorActive)
			a.analyzeNow()
			assert.Len(t, a.sent(), 1, "it goes on when they can be read")
		})
	}
}

// collects changes whether the agent can read a kind.
func (a *applying) collects(kind, state string) {
	a.t.Helper()
	a.exec(fmt.Sprintf(`UPDATE agents SET collectors = (SELECT jsonb_agg(CASE WHEN c->>'kind' = '%s' THEN c || '{"state": "%s", "message": "no answer"}' ELSE c END)
		FROM jsonb_array_elements(collectors::jsonb) c)`, kind, state))
}

// TestAttack_AutomaticStaleAnalysis has an automatic change that waits while the analysis fails.
func TestAttack_AutomaticStaleAnalysis(t *testing.T) {
	for name, fail := range map[string]func(*applying){
		"the cluster": func(a *applying) { a.collects("LimitRange", clusters.CollectorFailed) },
		"the metrics": func(a *applying) { a.killsOf(map[string]int{"app": 0}, "container_memory") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAutomatic(t)
			require.NoError(t, a.brake(incluster.Pause, appNamespace))
			a.analyzeNow()
			require.Equal(t, approval.Approved, a.request().State)
			fail(a)
			a.stopped()
			require.NoError(t, a.brake(incluster.None, appNamespace))
			a.apply()
			assert.Empty(t, a.sent())
		})
	}
}

// TestAttack_AutomaticHeldBack has an automatic change that waits while an autoscaler appears. What is held back then is less than what counts as a change.
func TestAttack_AutomaticHeldBack(t *testing.T) {
	d := deployment("api")
	d.Spec.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("125m")
	a := newApplyingOf(t, automatically, d)
	a.killsOf(map[string]int{"app": 0}, "")
	require.NoError(t, a.brake(incluster.Pause, appNamespace))
	a.analyzeNow()
	first := a.request()
	require.Equal(t, approval.Approved, first.State)
	require.Equal(t, "120m", first.Content.Updates[0].Requests.CPU.String())
	a.east.Send(t, written("api", "east.yaml"), d, namespaceObject(), scalesOn(corev1.ResourceCPU))
	a.analyzeNow()
	require.NoError(t, a.brake(incluster.None, appNamespace))
	a.apply()
	require.Len(t, a.sent(), 1)
	assert.Equal(t, "125m", a.sent()[0].GetContainers()[0].GetTo().GetCpuRequest())
}

// TestAutomatic_ClassOfARule has pods that are only Guaranteed because of a LimitRange. Running ones
// can't get another class.
func TestAutomatic_ClassOfARule(t *testing.T) {
	list := func(cpu, memory string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
	}
	a := newAutomatic(t)
	a.east.Send(t, written("api", "east.yaml"), deployment("api"), namespaceObject(), &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "rules"},
		Spec:       corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{Type: corev1.LimitTypeContainer, Default: list("200m", "1Gi")}}},
	})
	s := a.analyzeNow()
	require.Len(t, a.sent(), 1, readyCondition(t, s).Message)
	to := a.sent()[0].GetContainers()[0].GetTo()
	assert.Equal(t, []string{"512Mi", "512Mi"}, []string{to.GetMemoryRequest(), to.GetMemoryLimit()}, "it stays Guaranteed")
}

// TestAutomatic_StoppedMeanwhile stops the agent before the change has its pull request.
func TestAutomatic_StoppedMeanwhile(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	stop := func(stopped bool) {
		a.agent.Change(t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) { r.Stopped = stopped })
		a.agent.Report(t)
	}
	stop(true)
	a.keep()
	assert.Empty(t, a.git.PullRequests())
	in := a.applied().InGit
	assert.Equal(t, autoscalingv1alpha1.InGitWaiting, in.State, in.Message)
	assert.Contains(t, in.Message, "is stopped")

	stop(false)
	a.later.Add(int64(time.Hour))
	a.keep()
	assert.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, autoscalingv1alpha1.InGitOpened, a.applied().InGit.State)
}

// TestAutomatic_UndoneAfterEdit has a person who changes the pull request before the change is undone.
func TestAutomatic_UndoneAfterEdit(t *testing.T) {
	for name, tt := range map[string]struct {
		from, to string
		state    autoscalingv1alpha1.InGitState
	}{
		"a value":       {"120m", "180m", autoscalingv1alpha1.InGitNotNeeded},
		"nothing of it": {"kind: Deployment", "kind: Deployment # the api", autoscalingv1alpha1.InGitClosed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := opened(t)
			file := a.inBranch()
			edited := strings.Replace(file, tt.from, tt.to, 1)
			require.NotEqual(t, file, edited)
			a.git.SetFile(a.status(a.east, "api").BranchName, "east.yaml", edited)
			a.reach(autoscalingv1alpha1.AppliedUndone)
			a.keep()
			in := a.applied().InGit
			assert.Equal(t, tt.state, in.State, in.Message)
			assert.Equal(t, tt.state == autoscalingv1alpha1.InGitClosed, a.git.PullRequests()[0].State == provider.StateClosed)
			a.keep()
			assert.Equal(t, tt.state, a.applied().InGit.State)
		})
	}
}

// TestAutomatic_UndoneMeanwhile has a pull request that isn't what Sartor knows when the change is undone.
func TestAutomatic_UndoneMeanwhile(t *testing.T) {
	t.Run("merged", func(t *testing.T) {
		a := opened(t)
		a.git.MergePR(a.git.PullRequests()[0].Number, time.Now(), "abc")
		g := a.through(&gitOf{})
		a.reach(autoscalingv1alpha1.AppliedUndone)
		a.keep()
		assert.Zero(t, g.closes)
		in := a.applied().InGit
		assert.Equal(t, autoscalingv1alpha1.InGitOpened, in.State)
		assert.Equal(t, "It was merged before the change was undone", in.Message)
		assert.Equal(t, provider.StateMerged, a.status(a.east, "api").Changes[0].State)
	})
	t.Run("unreadable", func(t *testing.T) {
		a := opened(t)
		a.git.FailGetPullRequest(assert.AnError)
		a.reach(autoscalingv1alpha1.AppliedUndone)
		require.ErrorIs(t, inLanes(context.WithoutCancel(t.Context()), a.server, a.server.keepInGit), assert.AnError)
		assert.Equal(t, provider.StateOpen, a.git.PullRequests()[0].State)
		assert.Contains(t, a.applied().InGit.Message, "It couldn't be closed yet: ")
		a.git.FailGetPullRequest(nil)
		a.later.Add(int64(time.Hour))
		a.keep()
		assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
	})
}

// TestAutomatic_UndoneWhileApproved has an approved pull request that isn't known to be open when
// the change is undone. What wasn't good must not stay open for somebody to merge.
func TestAutomatic_UndoneWhileApproved(t *testing.T) {
	for name, tt := range map[string]struct {
		breaks  func(*applying) (repair func())
		open    int
		between autoscalingv1alpha1.InGitState
		after   autoscalingv1alpha1.InGitState
	}{
		"Git is away": {func(a *applying) func() {
			working := a.server.NewGitProvider
			a.server.NewGitProvider = func(provider.Config) (provider.Provider, error) { return nil, assert.AnError }
			return func() { a.server.NewGitProvider = working }
		}, 0, autoscalingv1alpha1.InGitNotNeeded, autoscalingv1alpha1.InGitNotNeeded},
		"its answer got lost": {func(a *applying) func() {
			a.git.CreatePRErr = assert.AnError
			return func() { a.git.CreatePRErr = nil }
		}, 1, autoscalingv1alpha1.InGitWaitingForApproval, autoscalingv1alpha1.InGitClosed},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAutomatic(t)
			a.analyzeNow()
			a.policy("ask-all", `{"priority": 1, "guardrails": {"approval": {"required": true}}}`)
			a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
			a.keep()
			r := a.request()
			require.NoError(t, a.decide(bob, r, true))
			repair := tt.breaks(a)
			a.apply()
			require.Len(t, a.git.PullRequests(), tt.open)

			a.reach(autoscalingv1alpha1.AppliedUndone)
			a.keep()
			assert.Equal(t, tt.between, a.applied().InGit.State, a.applied().InGit.Message)
			repair()
			for range 3 {
				a.exec("UPDATE approvals SET try_at = now()")
				a.apply()
				a.keep()
			}
			require.Len(t, a.git.PullRequests(), tt.open)
			for _, pr := range a.git.PullRequests() {
				assert.Equal(t, provider.StateClosed, pr.State)
			}
			assert.Equal(t, tt.after, a.applied().InGit.State, a.applied().InGit.Message)
			assert.Len(t, a.sent(), 1)
		})
	}
}

// TestAutomatic_ApprovalExpired has nobody who decides in time. They are asked again, because pods
// still have the values.
func TestAutomatic_ApprovalExpired(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.policy("ask-all", `{"priority": 1, "guardrails": {"approval": {"required": true}}}`)
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	a.keep()
	first := a.request()
	a.exec("UPDATE approvals SET expires_at = now() WHERE state = 'pending'")
	require.NoError(t, approval.Sweep(context.WithoutCancel(t.Context()), a.db))
	a.later.Add(int64(time.Hour))
	a.keep()
	assert.Equal(t, autoscalingv1alpha1.InGitWaiting, a.applied().InGit.State)
	a.keep()
	r := a.request()
	assert.NotEqual(t, first.ID, r.ID)
	assert.Equal(t, approval.Pending, r.State)
	in := a.applied().InGit
	assert.Equal(t, autoscalingv1alpha1.InGitWaitingForApproval, in.State)
	assert.Equal(t, r.ChangeID, in.Change)
	assert.Empty(t, a.git.PullRequests())
}

// TestAutomatic_InGitAlready has somebody who put the values into Git by hand.
func TestAutomatic_InGitAlready(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	a.git.SetFile("main", "east.yaml", strings.NewReplacer("200m", "120m", "1Gi", "512Mi").Replace(manifest))
	for range 2 {
		a.keep()
		a.later.Add(int64(time.Hour))
	}
	in := a.applied().InGit
	assert.Equal(t, autoscalingv1alpha1.InGitNotNeeded, in.State, in.Message)
	assert.Contains(t, in.Message, "Git has these values already")
	assert.Zero(t, a.git.Commits())
}

// TestAutomatic_ShortBeforeGit has a container that runs out of memory before its lower values are
// in Git. They must not get there.
func TestAutomatic_ShortBeforeGit(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	a.killsOf(map[string]int{"app": 2}, "")
	a.analyzeNow()
	a.keep()
	in := a.applied().InGit
	require.NotNil(t, in)
	assert.Equal(t, autoscalingv1alpha1.InGitWaiting, in.State, in.Message)
	assert.Contains(t, in.Message, "the container app ran short of resources")
	for _, pr := range a.git.PullRequests() {
		assert.NotContains(t, pr.Body, "512Mi")
	}
}

// TestAutomatic_CloseNotPossible has an undone change whose pull request can't be looked at. It is
// still open, so somebody has to see that, and it is tried again.
func TestAutomatic_CloseNotPossible(t *testing.T) {
	for name, breaks := range map[string]func(*applying) (repair func()){
		"no Git provider": func(a *applying) func() {
			working := a.server.NewGitProvider
			a.server.NewGitProvider = func(provider.Config) (provider.Provider, error) { return nil, assert.AnError }
			return func() { a.server.NewGitProvider = working }
		},
		"no repository": func(a *applying) func() {
			tl := written("api", "east.yaml")
			tl.Spec.WriteBack.Repository = "not a repository"
			a.east.Send(a.t, tl, deployment("api"), namespaceObject())
			a.agent.Report(a.t)
			return func() {
				a.east.Send(a.t, written("api", "east.yaml"), deployment("api"), namespaceObject())
				a.agent.Report(a.t)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := opened(t)
			a.reach(autoscalingv1alpha1.AppliedUndone)
			repair := breaks(a)
			require.Error(t, inLanes(context.WithoutCancel(t.Context()), a.server, a.server.keepInGit))
			in := a.applied().InGit
			assert.Equal(t, autoscalingv1alpha1.InGitOpened, in.State)
			assert.Contains(t, in.Message, "It couldn't be closed yet: ")
			require.NotNil(t, in.TryAt)
			repair()
			a.later.Add(int64(time.Hour))
			a.keep()
			assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
			assert.Equal(t, autoscalingv1alpha1.InGitClosed, a.applied().InGit.State)
		})
	}
}

// TestAutomatic_ClosedByAnother has two servers that close the same pull request, and the second is later.
func TestAutomatic_ClosedByAnother(t *testing.T) {
	a := opened(t)
	g := a.through(&gitOf{})
	a.reach(autoscalingv1alpha1.AppliedUndone)
	row := inGitRow{home: "east"}
	row.cluster, row.Namespace, row.Name = a.east.ID, appNamespace, "api"
	due := a.server.dueInGit(row, a.status(a.east, "api").Changes)
	require.Len(t, due, 1)
	a.keep()
	require.NoError(t, a.server.settleInGit(context.WithoutCancel(t.Context()), due[0]))
	assert.Equal(t, 1, g.closes)
	assert.Equal(t, autoscalingv1alpha1.InGitClosed, a.applied().InGit.State)
}

// TestAutomatic_ApprovedOnce has an approval that ended. Sartor can't approve it again itself.
func TestAutomatic_ApprovedOnce(t *testing.T) {
	a := newAutomatic(t)
	a.analyzeNow()
	r, ctx := a.request(), context.WithoutCancel(t.Context())
	require.Equal(t, approval.Used, r.State)
	require.ErrorIs(t, a.db.InTx(ctx, func(tx pgx.Tx) error { return r.ApproveItself(ctx, tx, time.Minute) }), pgx.ErrNoRows)
	assert.Equal(t, approval.Used, a.request().State)
	assert.Equal(t, 1, a.count("audit_events WHERE action = 'approval.approve'"))
}

// TestInCluster_NotInPlace has somebody who asks for a change of which running pods can get nothing,
// in a cluster that can't give the values to new ones.
func TestInCluster_NotInPlace(t *testing.T) {
	a := newApplying(t, withAgent)
	a.can(agentlink.CapabilityResize)
	a.scaledOn(corev1.ResourceCPU, corev1.ResourceMemory)
	a.analyzeNow()
	item := (&asking{fixture: a.fixture, server: a.server, git: a.git, east: a.east}).applyAs(person(ann), true)
	assert.Equal(t, service.ResultSkipped, item.Result)
	assert.Equal(t, service.SkipNotInPlace, item.Reason, item.Message)
	assert.Contains(t, item.Message, "the HorizontalPodAutoscaler scales")
	assert.Zero(t, a.count("approvals"))
	assert.Empty(t, a.sent())
}
