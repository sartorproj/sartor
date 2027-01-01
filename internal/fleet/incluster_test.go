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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/incluster"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/service"
)

const withAgent = `{"priority": 5, "settings": {"applyWith": "agent"}}`

// applying is approving with an agent that applies the changes.
type applying struct {
	*approving
	agent    *fleettest.Applier
	follower *follower
}

func newApplying(t *testing.T, policy string) *applying {
	t.Helper()
	return newApplyingOf(t, policy, deployment("api"))
}

// newApplyingOf is newApplying with d as the workload api.
func newApplyingOf(t *testing.T, policy string, d *appsv1.Deployment) *applying {
	t.Helper()
	a := &applying{approving: newApprovingOf(t, policy, d)}
	a.agent = a.agents.Apply(t, a.east, appNamespace)
	a.agent.Ahead = func() time.Duration { return time.Duration(a.later.Load()) }
	a.follower = newFollower(a.server)
	t.Cleanup(a.onlyApproved)
	return a
}

// onlyApproved checks for all that the agent got that each value of it is in the approval, and in
// what the UI shows of the change.
func (a *applying) onlyApproved() {
	ctx := context.WithoutCancel(a.t.Context())
	list, err := history.NewReader(a.db).Changes(ctx, history.ChangeQuery{Filter: history.Filter{Scope: access.Everything()}, Limit: 100})
	require.NoError(a.t, err)
	shown := map[string]autoscalingv1alpha1.ChangeRecord{}
	for _, c := range list {
		shown[c.ID] = c.Record
	}
	for _, m := range a.sent() {
		found, err := approval.Of(ctx, a.db, []string{m.GetChange()})
		require.NoError(a.t, err)
		r, record := found[m.GetChange()], shown[m.GetChange()]
		if r == nil || len(record.Written) == 0 {
			continue // The test brought back an older database.
		}
		digest, err := r.Content.Digest()
		require.NoError(a.t, err)
		assert.Equal(a.t, r.Digest, digest)
		n := len(m.GetContainers())
		require.Len(a.t, r.Content.Updates, n)
		require.Len(a.t, record.Before, n)
		require.Len(a.t, record.Written, n)
		stored := a.agent.Record(a.t, m.GetWorkload().GetNamespace()).Workloads[AppliedKey(m.GetWorkload().GetKind(), m.GetWorkload().GetName())]
		for i, c := range m.GetContainers() {
			to := c.GetTo().String()
			assert.Equal(a.t, r.Content.Updates[i].ContainerName, c.GetName())
			assert.Equal(a.t, messageOf(engine.ValuesOf(r.Content.Updates[i])).String(), to)
			assert.Equal(a.t, messageOf(record.Written[i].ResourceRequirements).String(), to)
			assert.Equal(a.t, messageOf(record.Before[i].ResourceRequirements).String(), c.GetFrom().String())
			if stored.Change == m.GetChange() && stored.Phase != autoscalingv1alpha1.AppliedUndoing && stored.Phase != autoscalingv1alpha1.AppliedUndone {
				assert.Equal(a.t, messageOf(resourcesOf(stored.Containers[c.GetName()].To)).String(), to)
			}
		}
	}
}

// follow lets the server read what the agent has sent.
func (a *applying) follow() {
	a.t.Helper()
	require.NoError(a.t, a.follower.follow(context.WithoutCancel(a.t.Context())))
}

func (a *applying) orders() {
	a.t.Helper()
	require.NoError(a.t, inLanes(context.WithoutCancel(a.t.Context()), a.server, a.server.sendOrders))
}

// reach lets the agent get to a phase, and the server learn about it.
func (a *applying) reach(phases ...autoscalingv1alpha1.AppliedPhase) {
	a.t.Helper()
	for _, phase := range phases {
		a.agent.Go(a.t, appNamespace, "Deployment/api", phase)
		a.follow()
	}
}

func (a *applying) entry() autoscalingv1alpha1.AppliedWorkload {
	a.t.Helper()
	return a.agent.Record(a.t, appNamespace).Workloads["Deployment/api"]
}

// sent returns the changes that the agent got.
func (a *applying) sent() (list []*agentv1.ApplyChange) {
	for _, m := range a.agent.Messages() {
		if m, ok := m.(*agentv1.ApplyChange); ok {
			list = append(list, m)
		}
	}
	return list
}

func TestInCluster(t *testing.T) {
	a := newApplying(t, withAgent)
	r := a.pending()
	assert.Equal(t, approval.WithAgent, r.Content.ApplyWith)
	assert.True(t, r.None())
	assert.Equal(t, engine.ReasonWaitingForApproval, readyCondition(t, a.status(a.east, "api")).Reason)
	a.apply()
	assert.Empty(t, a.sent(), "nobody has approved it")

	require.NoError(t, a.decide(bob, r, true))
	a.apply()
	require.Len(t, a.sent(), 1)
	m := a.sent()[0]
	assert.Equal(t, r.ChangeID, m.GetChange())
	assert.Equal(t, "120m", m.GetContainers()[0].GetTo().GetCpuRequest())
	assert.Equal(t, "200m", m.GetContainers()[0].GetFrom().GetCpuRequest())
	assert.WithinDuration(t, a.request().ExpiresAt, m.GetStartBefore().AsTime(), time.Second)
	assert.Equal(t, approval.Used, a.request().State)
	assert.Zero(t, a.git.Commits())
	assert.Equal(t, engine.ReasonSentToAgent, readyCondition(t, a.status(a.east, "api")).Reason, readyCondition(t, a.status(a.east, "api")).Message)
	assert.Empty(t, a.proposals())
	require.Len(t, a.changes(history.Applying), 1)

	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	c := a.changes(history.Applying)
	require.Len(t, c, 1)
	assert.Equal(t, r.ChangeID, c[0].ID)
	assert.Equal(t, autoscalingv1alpha1.AppliedBatches, c[0].Record.Applied.Phase)

	// New pods have the values already, so there is nothing more to ask for.
	a.analyzeNow()
	a.apply()
	assert.Len(t, a.sent(), 1)
	assert.Equal(t, 1, a.count("approvals"))

	a.reach(autoscalingv1alpha1.AppliedWatching)
	assert.Equal(t, autoscalingv1alpha1.VerificationObserving, a.analyzeNow().Changes[0].Verification.Phase)
	a.reach(autoscalingv1alpha1.AppliedDone)
	assert.Equal(t, []string{bob}, a.texts("SELECT DISTINCT details->'approvedBy'->>'id' FROM audit_events WHERE details ? 'approvedBy'"))
	assert.Zero(t, a.git.Commits())
}

// TestInCluster_AllValuesApproved has values that the workload doesn't have itself. The agent sets
// them too, so they have to be in what somebody approves.
func TestInCluster_AllValuesApproved(t *testing.T) {
	list := func(cpu, memory string) corev1.ResourceList {
		l := corev1.ResourceList{}
		for name, v := range map[corev1.ResourceName]string{corev1.ResourceCPU: cpu, corev1.ResourceMemory: memory} {
			if v != "" {
				l[name] = resource.MustParse(v)
			}
		}
		return l
	}
	for name, tt := range map[string]struct {
		requests, limits corev1.ResourceList
		rule             *corev1.LimitRangeItem
		live             string
	}{
		"only requests":         {list("200m", "1Gi"), nil, nil, "200m//1Gi/"},
		"requests and limits":   {list("200m", "1Gi"), list("1", "2Gi"), nil, "200m/1/1Gi/2Gi"},
		"requests from limits":  {list("200m", ""), list("1", "1Gi"), nil, "200m/1/1Gi/1Gi"},
		"limits of a rule":      {list("200m", "1Gi"), nil, &corev1.LimitRangeItem{Default: list("1", "2Gi")}, "200m/1/1Gi/2Gi"},
		"one limit of a rule":   {list("200m", "1Gi"), list("", "2Gi"), &corev1.LimitRangeItem{Default: list("1", "3Gi")}, "200m/1/1Gi/2Gi"},
		"most of a rule":        {list("200m", ""), nil, &corev1.LimitRangeItem{Default: list("1", "2Gi"), DefaultRequest: list("100m", "1Gi")}, "200m/1/1Gi/2Gi"},
		"another kind of limit": {list("200m", "1Gi"), nil, &corev1.LimitRangeItem{Type: corev1.LimitTypePod, Max: list("8", "8Gi")}, "200m//1Gi/"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApplying(t, withAgent)
			d := deployment("api")
			d.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{Requests: tt.requests, Limits: tt.limits}
			objects := []client.Object{written("api", "east.yaml"), d, namespaceObject()}
			if tt.rule != nil {
				tt.rule.Type = cmp.Or(tt.rule.Type, corev1.LimitTypeContainer)
				objects = append(objects, &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "rules"},
					Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{*tt.rule}}})
			}
			a.east.Send(t, objects...)
			r := a.pending()
			require.NoError(t, a.decide(bob, r, true))
			a.apply()
			require.Len(t, a.sent(), 1)
			c := a.sent()[0].GetContainers()[0]
			brief := func(m *agentv1.ResourceValues) string {
				return strings.Join([]string{m.GetCpuRequest(), m.GetCpuLimit(), m.GetMemoryRequest(), m.GetMemoryLimit()}, "/")
			}
			assert.Equal(t, tt.live, brief(c.GetFrom()))
			assert.Equal(t, strings.Count(tt.live, "//"), strings.Count(brief(c.GetTo()), "//"), brief(c.GetTo()))
			assert.Equal(t, strings.HasSuffix(tt.live, "/"), strings.HasSuffix(brief(c.GetTo()), "/"), brief(c.GetTo()))
			assert.Equal(t, engine.ReasonSentToAgent, readyCondition(t, a.status(a.east, "api")).Reason)
			a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedWatching)
			a.analyzeNow()
			assert.Empty(t, a.proposals(), "it isn't asked for again")
		})
	}
}

// TestInCluster_RuleComesLater has a LimitRange that comes after somebody has approved the change.
func TestInCluster_RuleComesLater(t *testing.T) {
	a := newApplying(t, withAgent)
	r := a.pending()
	require.NoError(t, a.decide(bob, r, true))
	a.east.Send(t, written("api", "east.yaml"), deployment("api"), namespaceObject(), &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "rules"},
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type: corev1.LimitTypeContainer, Default: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
		}}},
	})
	a.apply()
	assert.Empty(t, a.sent(), "nobody has approved the limit")
	again := a.pending()
	assert.NotEqual(t, r.Digest, again.Digest)
	require.NotNil(t, again.Content.Updates[0].Limits)
	assert.NotNil(t, again.Content.Updates[0].Limits.Memory)
}

// newStarted has an agent that has a change that somebody approved.
func newStarted(t *testing.T) *applying {
	t.Helper()
	a := newApplying(t, withAgent)
	a.approved()
	a.apply()
	require.Len(t, a.sent(), 1)
	require.Equal(t, approval.Used, a.request().State)
	return a
}

// change returns the change of the workload in the history.
func (a *applying) change() *history.Change {
	a.t.Helper()
	list, err := history.NewReader(a.db).Changes(a.t.Context(), history.ChangeQuery{Filter: history.Filter{Scope: access.Everything()}, Limit: 10})
	require.NoError(a.t, err)
	require.NotEmpty(a.t, list)
	return &list[0]
}

// undo is what the page of a change does.
func (a *applying) undo(who string) {
	a.t.Helper()
	a.undoChange(who, a.request().ChangeID)
}

func (a *applying) undoChange(who, id string) {
	a.t.Helper()
	require.NoError(a.t, a.db.InTx(a.t.Context(), func(tx pgx.Tx) error {
		return incluster.OrderUndo(a.t.Context(), tx, incluster.Undo{
			Change: id, Workload: history.Workload{Cluster: "east", Namespace: appNamespace, Group: "apps", Kind: "Deployment", Name: "api"},
			Message: "It is slow", By: person(who),
		})
	}))
}

func (a *applying) brake(level incluster.Level, namespace string) error {
	a.t.Helper()
	if level == incluster.None {
		all, err := incluster.Brakes(a.t.Context(), a.db, "east")
		require.NoError(a.t, err)
		id := incluster.ByAgent
		if i := slices.IndexFunc(all, func(b incluster.Brake) bool { return b.Namespace == namespace }); i >= 0 {
			id = all[i].ID
		}
		_, err = incluster.End(a.t.Context(), a.db, "east", namespace, id, person(bob))
		return err
	}
	return incluster.Set(a.t.Context(), a.db, incluster.Brake{Cluster: "east", Namespace: namespace, Level: level, Reason: "a test", By: person(bob)})
}

// TestAttack_InClusterTwice uses one approval with several servers at the same moment.
func TestAttack_InClusterTwice(t *testing.T) {
	for range 5 {
		a := newApplying(t, withAgent)
		r := a.approved()
		stop := a.analyze(a.another())
		a.exec("UPDATE jobs SET run_at = now()")
		a.apply(a.server, a.another(), a.server)
		a.eventually(func() bool { a.apply(); return a.request().State == approval.Used }, "it isn't applied")
		stop()
		a.eventually(func() bool { return a.count("changes") == 1 }, "it isn't in the history")
		for _, m := range a.sent() {
			assert.Equal(t, r.ChangeID, m.GetChange())
			assert.Equal(t, a.sent()[0].GetRevision(), m.GetRevision())
		}
		assert.Equal(t, 1, a.count("approvals"))
		assert.Equal(t, r.ChangeID, a.entry().Change)
	}
}

// TestAttack_InClusterChanged changes what was approved before it is sent.
func TestAttack_InClusterChanged(t *testing.T) {
	for name, change := range map[string]func(*applying){
		"another workload with the name": func(a *applying) {
			d := deployment("api")
			d.UID = "another"
			a.east.Send(a.t, written("api", "east.yaml"), d, namespaceObject())
		},
		"the template": func(a *applying) {
			d := deployment("api")
			d.Spec.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("400m")
			a.east.Send(a.t, written("api", "east.yaml"), d, namespaceObject())
		},
		"the way of applying": func(a *applying) { a.replaced(askFirst) },
		"only pull requests": func(a *applying) {
			a.policy("careful", `{"priority": 1, "guardrails": {"pullRequestOnly": true, "approval": {"required": true}}}`)
		},
		"another policy": func(a *applying) { a.policy("more", `{"priority": 1, "settings": {"minChangePercent": 2}}`) },
		"an override":    func(a *applying) { a.override(`{"settings": {"minChangePercent": 2}}`) },
		"paused":         func(a *applying) { a.override(`{"paused": true}`) },
		"the stored values": func(a *applying) {
			a.exec(`UPDATE approvals SET content = replace(content::text, '120m', '121m')::jsonb`)
		},
		"the stored workload": func(a *applying) {
			a.exec(`UPDATE approvals SET content = jsonb_set(content, '{object,uid}', '"another"')`)
		},
		"the stored way of applying": func(a *applying) {
			a.exec(`UPDATE approvals SET content = jsonb_set(content, '{applyWith}', '"pullRequest"')`)
		},
		"out of the namespace": func(a *applying) {
			ns := namespaceObject()
			ns.Annotations = map[string]string{policies.AnnotationWriteBack: "disabled"}
			a.east.Send(a.t, written("api", "east.yaml"), deployment("api"), ns)
		},
		"a sign-in that is off": func(a *applying) { a.server.People = nil },
		"no approver":           func(a *applying) { a.exec("DELETE FROM access_rules") },
		"a weaker approver":     func(a *applying) { a.exec("UPDATE access_rules SET role = 'operator'") },
		"an approver elsewhere": func(a *applying) { a.exec("UPDATE access_rules SET namespaces = '{other}'") },
		"the end of the approval": func(a *applying) {
			a.exec("UPDATE approvals SET expires_at = now()")
		},
		"the switch of the server": func(a *applying) { a.server.WriteToGit = false },
		"the switch of the agent": func(a *applying) {
			a.east.Set(a.t, "capabilities = array_remove(capabilities, 'apply/v1')")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApplying(t, withAgent)
			r := a.approved()
			change(a)
			a.apply()
			a.analyzeNow()
			a.apply()
			assert.Empty(t, a.entry().Change)
			for _, m := range a.sent() {
				assert.NotEqual(t, r.ChangeID, m.GetChange())
			}
			assert.Zero(t, a.git.Commits(), "an approval for the agent isn't one for a pull request")
		})
	}
	t.Run("an approval of a pull request", func(t *testing.T) {
		a := newApplying(t, askFirst)
		r := a.approved()
		require.Equal(t, approval.WithPullRequest, r.Content.ApplyWith)
		a.replaced(withAgent)
		a.apply()
		a.analyzeNow()
		a.apply()
		assert.Empty(t, a.sent())
		assert.Zero(t, a.git.Commits())
		assert.NotEqual(t, r.Digest, a.request().Digest)
		assert.Equal(t, approval.Pending, a.request().State)
	})
}

// TestAttack_InClusterLoosened tries to get around what is stricter for a workload.
func TestAttack_InClusterLoosened(t *testing.T) {
	const only = `{"priority": 5, "guardrails": {"pullRequestOnly": true}}`
	for name, tt := range map[string]struct {
		policy string
		change func(*applying)
	}{
		"a policy with a higher priority": {policy: only, change: func(a *applying) {
			a.policy("high", `{"priority": 99, "settings": {"applyWith": "agent"}, "guardrails": {"pullRequestOnly": false}}`)
		}},
		"a policy with a lower priority": {policy: only, change: func(a *applying) {
			a.policy("low", `{"priority": 1, "settings": {"applyWith": "agent"}, "guardrails": {"pullRequestOnly": false}}`)
		}},
		"the Tailoring": {policy: `{"priority": 5}`, change: func(a *applying) {
			tl := written("api", "east.yaml")
			tl.Annotations = map[string]string{"autoscaling.sartorproj.io/apply-with": "agent", "sartor.sartorproj.io/apply-with": "agent"}
			d := deployment("api")
			d.Annotations = tl.Annotations
			a.east.Send(a.t, tl, d, namespaceObject())
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApplying(t, tt.policy)
			tt.change(a)
			a.analyzeNow()
			a.apply()
			assert.Empty(t, a.sent())
			assert.Zero(t, a.count("approvals WHERE content->>'applyWith' = 'agent'"))
			assert.Equal(t, 1, a.git.Commits(), "a pull request is opened as before")
		})
	}
	t.Run("the approval", func(t *testing.T) {
		a := newApplying(t, "")
		off := new(policies.Content)
		require.NoError(t, json.Unmarshal([]byte(`{"priority": 99, "settings": {"applyWith": "agent"}, "guardrails": {"approval": {"required": false}}}`), off))
		_, _, err := policies.NewStore(a.db).Put(t.Context(), access.Everything(), "off", policies.Condition{}, *off)
		require.ErrorContains(t, err, "always needs an approval")
		a.policy("off", `{"priority": 1, "guardrails": {"approval": {"required": false}}}`)
		a.policy("all", withAgent)
		assert.Equal(t, approval.Pending, a.pending().State)
		a.apply()
		assert.Empty(t, a.sent())
	})
	t.Run("how long an approval counts", func(t *testing.T) {
		a := newApplying(t, `{"priority": 5, "settings": {"applyWith": "agent"}, "guardrails": {"approval": {"required": true, "expiresAfter": "168h"}}}`)
		assert.Equal(t, 24*time.Hour, a.pending().ValidFor)
	})
	t.Run("the limits", func(t *testing.T) {
		a := newApplying(t, withAgent)
		a.policy("floor", `{"priority": 1, "guardrails": {"minCPU": "150m", "minMemory": "1Gi"}}`)
		u := a.pending().Content.Updates
		require.Len(t, u, 1)
		assert.Equal(t, "150m", u[0].Requests.CPU.String())
	})
}

// TestAttack_InClusterApproveOwn has people who approve what they asked for.
func TestAttack_InClusterApproveOwn(t *testing.T) {
	t.Run("in person", func(t *testing.T) {
		a := newApplying(t, withAgent)
		a.analyzeNow()
		a.ask(person(ann))
		require.ErrorIs(t, a.decide(ann, a.request(), true), approval.ErrOwn)
		a.apply()
		assert.Empty(t, a.sent())
		require.NoError(t, a.decide(bob, a.request(), true))
		a.apply()
		assert.Len(t, a.sent(), 1)
		assert.Equal(t, []string{ann}, a.texts("SELECT requested_by->>'id' FROM changes"), "it stays who asked")
	})
	for _, who := range []actor.Actor{
		{Kind: actor.APIKey, ID: "gone", Name: "ci"}, {Kind: actor.Recovery, Name: "recovery"},
	} {
		t.Run("with "+string(who.Kind), func(t *testing.T) {
			a := newApplying(t, withAgent)
			before := a.pending()
			item := (&asking{fixture: a.fixture, server: a.server, git: a.git, east: a.east}).applyAs(who, true)
			assert.Equal(t, service.ResultSkipped, item.Result, item.Message)
			assert.Equal(t, "requesterUnknown", item.Reason, item.Message)
			assert.Contains(t, item.Message, "personal token")
			assert.False(t, a.request().Unknown, "the request of Sartor stays as it is")
			require.NoError(t, a.decide(ann, before, true))
			a.apply()
			assert.Len(t, a.sent(), 1)
		})
	}
	t.Run("with an override of a key", func(t *testing.T) {
		a := newApplying(t, withAgent)
		a.saveOverride(ci)
		s := a.analyzeNow()
		assert.Equal(t, engine.ReasonRequesterUnknown, readyCondition(t, s).Reason)
		assert.Contains(t, readyCondition(t, s).Message, "Save each of them again")
		assert.Zero(t, a.count("approvals"))

		a.saveOverride(person(ann))
		a.analyzeNow()
		require.ErrorIs(t, a.decide(ann, a.request(), true), approval.ErrOwn)
		require.NoError(t, a.decide(bob, a.request(), true))
		a.apply()
		assert.Len(t, a.sent(), 1)
	})
	t.Run("allowed by the policy", func(t *testing.T) {
		a := newApplying(t, `{"priority": 5, "settings": {"applyWith": "agent"}, "guardrails": {"approval": {"required": true, "allowSelf": true}}}`)
		a.analyzeNow()
		a.ask(actor.Actor{Kind: actor.APIKey, ID: "gone", Name: "ci"})
		require.True(t, a.request().Unknown)
		require.NoError(t, a.decide(ann, a.request(), true))
		a.apply()
		assert.Len(t, a.sent(), 1)
	})
}

// TestInCluster_Lost loses a message or its answer.
func TestInCluster_Lost(t *testing.T) {
	for _, answered := range []bool{false, true} {
		t.Run(map[bool]string{false: "the message", true: "the answer"}[answered], func(t *testing.T) {
			t.Parallel()
			a := newApplying(t, withAgent)
			r := a.approved()
			lose := true
			a.agent.Lose = func(after bool) bool { return lose && after == answered }
			a.apply()
			assert.Equal(t, approval.Used, a.request().State)
			require.Len(t, a.proposals(), 1)
			assert.Equal(t, history.WaitCluster, a.proposals()[0].WaitingFor.Code)
			assert.Empty(t, a.changes(history.Applying))

			lose = false
			a.agent.Report(t)
			a.exec("UPDATE approvals SET try_at = now()")
			a.eventually(func() bool {
				a.apply(a.another())
				a.analyzeNow()
				return len(a.changes(history.Applying)) == 1
			}, "nobody finds out that the agent has it")
			assert.Equal(t, r.ChangeID, a.entry().Change)
			assert.Equal(t, 1, a.count("approvals"))
			for _, m := range a.sent() {
				assert.Equal(t, a.sent()[0].GetRevision(), m.GetRevision())
			}
			assert.Empty(t, a.proposals())
		})
	}
}

// TestInCluster_NeverArrived has an agent that never got the message.
func TestInCluster_NeverArrived(t *testing.T) {
	a := newApplying(t, withAgent)
	r := a.approved()
	a.agent.Lose = func(bool) bool { return true }
	a.apply()
	a.analyzeNow()
	assert.Len(t, a.proposals(), 1, "it can still have it")
	a.exec("UPDATE approvals SET expires_at = now() - interval '11 minutes'")
	a.agent.Lose = func(bool) bool { return false }
	a.analyzeNow()
	assert.Empty(t, a.sent())
	withdrawn := a.changes(history.Withdrawn)
	require.Len(t, withdrawn, 1)
	assert.Equal(t, r.ChangeID, withdrawn[0].ID)
	assert.NotEqual(t, r.ChangeID, a.request().ChangeID, "somebody is asked again")
	assert.Equal(t, approval.Pending, a.request().State)
}

// TestInCluster_DatabaseAway loses the database at every message while an approved change is sent.
func TestInCluster_DatabaseAway(t *testing.T) {
	for n := 1; n <= 60; n += 3 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			a := newApplying(t, withAgent)
			r := a.approved()
			proxy := databasetest.NewProxy(t, a.url)
			s := a.fixture.server(databasetest.Connect(t, proxy.URL))
			s.People, s.Now = a.people, a.server.Now
			proxy.CutAt(n)
			time.AfterFunc(300*time.Millisecond, proxy.Restore)
			_ = inLanes(t.Context(), s, s.applyApproved)
			a.agent.Report(t)
			a.eventually(func() bool {
				a.exec("UPDATE jobs SET leased_until = NULL, run_at = now() WHERE leased_until IS NOT NULL")
				a.exec("UPDATE approvals SET try_at = now()")
				_ = inLanes(t.Context(), a.server, a.server.applyApproved)
				a.agent.Report(t)
				if a.request().State == approval.Used && len(a.changes(history.Applying)) == 0 {
					a.analyzeNow()
				}
				return len(a.changes(history.Applying)) == 1
			}, "it isn't applied")
			for _, m := range a.sent() {
				assert.Equal(t, r.ChangeID, m.GetChange())
			}
			assert.Equal(t, 1, a.count("approvals"))
			assert.Equal(t, 1, a.count("changes"))
		})
	}
}

// TestAttack_InClusterClock has clocks that don't agree.
func TestAttack_InClusterClock(t *testing.T) {
	for _, off := range []time.Duration{-time.Hour, time.Hour} {
		a := newApplying(t, withAgent)
		a.approved()
		a.agent.Ahead = func() time.Duration { return time.Duration(a.later.Load()) + off }
		a.apply()
		assert.Empty(t, a.entry().Change)
		failed := a.changes(history.Failed)
		require.Len(t, failed, 1)
		assert.Contains(t, failed[0].Record.Applied.Message, "clock is wrong")
		assert.Equal(t, engine.ReasonAgentRefused, readyCondition(t, a.status(a.east, "api")).Reason)
		assert.Equal(t, approval.Used, a.request().State, "it doesn't count for another try")
	}
}

// TestInCluster_AgentAway has a cluster that goes away before and after the change begins.
func TestInCluster_AgentAway(t *testing.T) {
	t.Run("before", func(t *testing.T) {
		a := newApplying(t, withAgent)
		a.approved()
		a.agents.Disconnect("east")
		a.east.Set(t, "closed_at = now()")
		a.apply()
		assert.Empty(t, a.sent())
		assert.Equal(t, approval.Approved, a.request().State)
		a.exec("UPDATE approvals SET expires_at = now()")
		require.NoError(t, approval.Sweep(t.Context(), a.db))
		a.agents.Connect("east", "")
		a.east.Set(t, "closed_at = NULL")
		a.apply()
		assert.Empty(t, a.sent(), "a day later it doesn't count any more")
		assert.Len(t, a.changes(history.Withdrawn), 1)
	})
	t.Run("after", func(t *testing.T) {
		a := newStarted(t)
		a.reach(autoscalingv1alpha1.AppliedFirst)
		a.agents.Disconnect("east")
		a.east.Set(t, "closed_at = now()")
		a.follow()
		assert.Equal(t, autoscalingv1alpha1.AppliedFirst, a.change().Record.Applied.Phase)
		a.undo(ann)
		a.orders()
		assert.Len(t, a.agent.Messages(), 1)

		a.agents.Connect("east", "")
		a.east.Set(t, "closed_at = NULL")
		a.exec("UPDATE change_undos SET try_at = now()")
		a.orders()
		assert.Equal(t, autoscalingv1alpha1.AppliedUndoing, a.entry().Phase)
	})
}

func TestInCluster_Undo(t *testing.T) {
	for _, phase := range []autoscalingv1alpha1.AppliedPhase{
		autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWaiting,
		autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone,
	} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			a := newStarted(t)
			a.reach(phase)
			a.undo(ann)
			a.undo(bob)
			a.orders()
			assert.Equal(t, autoscalingv1alpha1.AppliedUndoing, a.entry().Phase)
			assert.False(t, a.entry().OnlyMore)
			assert.Equal(t, "It is slow", a.entry().Message)
			a.orders()
			assert.Len(t, a.agent.Messages(), 2, "the agent isn't asked again")
			a.agent.Report(t)
			a.follow()
			assert.Equal(t, history.Undone, a.change().Phase())
			assert.Zero(t, a.events(audit.ChangeUndone), "it isn't done yet")
			a.reach(autoscalingv1alpha1.AppliedUndone)
			assert.Equal(t, history.Undone, a.change().Phase())
			assert.Equal(t, 1, a.events(audit.ChangeUndone))
			assert.Equal(t, []string{ann, bob}, a.texts("SELECT actor->>'id' FROM audit_events WHERE action = 'change.undo' ORDER BY 1"))

			// The same values aren't tried again at once.
			a.analyzeNow()
			a.apply()
			assert.Len(t, a.sent(), 1)
		})
	}
}

// TestAttack_InClusterUndoAndStop presses both at once, and twice.
func TestAttack_InClusterUndoAndStop(t *testing.T) {
	for _, phase := range []autoscalingv1alpha1.AppliedPhase{autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches} {
		a := newStarted(t)
		a.reach(phase)
		var running sync.WaitGroup
		for range 2 {
			running.Go(func() { a.undo(ann) })
			running.Go(func() { assert.NoError(t, a.brake(incluster.Stop, appNamespace)) })
			running.Go(func() { assert.NoError(t, inLanes(context.WithoutCancel(t.Context()), a.server, a.server.sendOrders)) })
		}
		running.Wait()
		a.exec("UPDATE change_undos SET try_at = now()")
		a.orders()
		assert.True(t, a.agent.Record(t, appNamespace).Stopped)
		assert.Equal(t, autoscalingv1alpha1.AppliedUndoing, a.entry().Phase)
		assert.False(t, a.entry().Active)
		assert.Equal(t, 1, a.count("change_undos WHERE sent_at IS NOT NULL"))
		assert.Equal(t, 1, a.count("change_brakes WHERE sent_at IS NOT NULL"))
	}
}

// TestInCluster_Regressed has a workload that gets worse. Sartor gives back what it took, once.
func TestInCluster_Regressed(t *testing.T) {
	a := newStarted(t)
	a.reach(autoscalingv1alpha1.AppliedWatching)
	a.regress()
	a.regress()
	a.orders()
	assert.Equal(t, autoscalingv1alpha1.AppliedUndoing, a.entry().Phase)
	assert.True(t, a.entry().OnlyMore)
	assert.Equal(t, []string{"sartor"}, a.texts("SELECT actor->>'name' FROM audit_events WHERE action = 'change.undo'"))
	assert.Equal(t, 1, a.count("approvals"), "that needs no other approval")

	// A person who asks after that gets all of it undone.
	a.undo(ann)
	a.orders()
	assert.False(t, a.entry().OnlyMore)
	assert.Equal(t, 2, a.events("change.undo"))
}

// regress lets the last analysis have found out that the workload got worse after the first change.
func (a *applying) regress() {
	a.t.Helper()
	s := NewStore(a.db, a.east.ID, nil, a.server.Own)
	s.record = a.server.recorder("east", nil)
	tl, err := s.Tailoring(a.t.Context(), client.ObjectKey{Namespace: appNamespace, Name: "api"})
	require.NoError(a.t, err)
	for i := range tl.Status.Changes {
		if c := &tl.Status.Changes[i]; c.ID == a.sent()[0].GetChange() {
			c.Verification = &autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationRegressed, Message: "It was OOM killed."}
		}
	}
	require.NoError(a.t, s.saveOnce(a.t.Context(), tl, false))
}

func TestInCluster_Brakes(t *testing.T) {
	for _, level := range []incluster.Level{incluster.Pause, incluster.Stop} {
		for _, namespace := range []string{"", appNamespace} {
			t.Run(fmt.Sprintf("%s in %q", level, namespace), func(t *testing.T) {
				t.Parallel()
				a := newApplying(t, withAgent)
				a.approved()
				require.NoError(t, a.brake(level, namespace))
				a.apply() // Also before the agent has it.
				assert.Empty(t, a.sent())
				assert.Equal(t, approval.Approved, a.request().State)
				require.Len(t, a.proposals(), 1)
				assert.Contains(t, a.proposals()[0].WaitingFor.Message, "a test")
				a.orders()
				record := a.agent.Record(t, appNamespace)
				assert.Equal(t, level == incluster.Stop, record.Stopped)
				assert.Equal(t, level == incluster.Pause, record.Paused)
				a.agent.Report(t)
				if level == incluster.Stop {
					require.ErrorIs(t, a.brake(incluster.Pause, namespace), incluster.ErrStopped)
				}

				require.NoError(t, a.brake(incluster.None, namespace))
				a.orders()
				a.agent.Report(t)
				record = a.agent.Record(t, appNamespace)
				assert.False(t, record.Stopped || record.Paused)
				a.apply()
				assert.Len(t, a.sent(), 1)
				assert.Equal(t, 1, a.events("changes.resume"))
			})
		}
	}
	t.Run("a cluster that lost the stop", func(t *testing.T) {
		a := newApplying(t, withAgent)
		require.NoError(t, a.brake(incluster.Stop, appNamespace))
		a.orders()
		a.agent.Change(t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) { r.Stopped, r.StoppedBy = false, "" })
		a.agent.Report(t)
		a.exec("UPDATE change_brakes SET sent_at = now() - interval '1 minute'")
		a.orders()
		assert.True(t, a.agent.Record(t, appNamespace).Stopped)
	})
	t.Run("a stop from inside the cluster", func(t *testing.T) {
		a := newApplying(t, withAgent)
		a.approved()
		a.agent.Change(t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) { r.Stopped = true })
		a.agent.Report(t)
		a.apply()
		assert.Empty(t, a.sent())
		require.NoError(t, a.brake(incluster.None, appNamespace))
		a.orders()
		assert.True(t, a.agent.Record(t, appNamespace).Stopped, "only somebody in the cluster can end it")
		assert.Contains(t, a.texts("SELECT error FROM change_brakes")[0], "somebody has stopped the changes in the cluster")
	})
}

// TestInCluster_Next has a second change of a workload, which replaces the first.
func TestInCluster_Next(t *testing.T) {
	a := newStarted(t)
	first := a.sent()[0]
	a.next(autoscalingv1alpha1.AppliedWatching)
	a.apply()
	require.Len(t, a.sent(), 2)
	second := a.sent()[1]
	assert.Equal(t, "120m", second.GetContainers()[0].GetFrom().GetCpuRequest(), "new pods had that")
	assert.Equal(t, "200m", second.GetContainers()[0].GetTemplate().GetCpuRequest())
	assert.Equal(t, "180m", second.GetContainers()[0].GetTo().GetCpuRequest())
	assert.Greater(t, second.GetRevision(), first.GetRevision())
	a.agent.Report(t)
	a.follow()
	assert.Equal(t, 2, a.count("changes"))
	assert.Len(t, a.changes(history.Applying), 1)
	assert.Equal(t, []string{second.GetChange(), first.GetChange()}, a.followed(), "new pods still get the values of the first one")
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	assert.Equal(t, []string{second.GetChange()}, a.followed())
}

// next lets somebody approve a second change, when the first one is in this phase.
func (a *applying) next(phase autoscalingv1alpha1.AppliedPhase) {
	a.t.Helper()
	a.reach(autoscalingv1alpha1.AppliedFirst)
	a.metrics.CPU = 0.15
	a.later.Add(int64(30 * 24 * time.Hour))
	a.analyzeNow()
	assert.Equal(a.t, reasonEarlier, readyCondition(a.t, a.status(a.east, "api")).Reason)
	assert.Empty(a.t, a.proposals(), "nobody is asked while the first one isn't done")
	a.apply()
	assert.Len(a.t, a.sent(), 1)

	a.reach(phase)
	a.analyzeNow()
	r := a.request()
	if r.State == approval.Pending {
		require.NoError(a.t, a.decide(bob, r, true))
	}
}

// followed returns the changes that the server still follows.
func (a *applying) followed() (ids []string) {
	a.t.Helper()
	for _, c := range engine.FollowedChanges(a.status(a.east, "api")) {
		ids = append(ids, c.ID)
	}
	return ids
}

// TestInCluster_ChangedByOthers has a workload that gets other values during a change.
func TestInCluster_ChangedByOthers(t *testing.T) {
	a := newStarted(t)
	a.reach(autoscalingv1alpha1.AppliedBatches)
	d := deployment("api")
	d.Spec.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("300m")
	a.east.Send(t, written("api", "east.yaml"), d, namespaceObject())
	s := a.analyzeNow()
	assert.Equal(t, "300m", s.LastAnalysis.Containers[0].Current.Requests.CPU.String(), "the values of the change don't count any more")
	a.reach(autoscalingv1alpha1.AppliedSuperseded)
	assert.Equal(t, history.Superseded, a.change().Phase())
	a.later.Add(int64(30 * 24 * time.Hour)) // The cooldown is over.
	s = a.analyzeNow()
	assert.Equal(t, approval.Pending, a.request().State, readyCondition(t, s).Message)
	assert.Equal(t, "300m", a.request().Content.Live["app"].Requests.CPU.String())
}

// TestInCluster_Unsupported has what keeps an agent from applying anything.
func TestInCluster_Unsupported(t *testing.T) {
	for name, tt := range map[string]struct {
		change  func(*applying)
		reason  string
		message string
	}{
		"an agent that can't": {func(a *applying) { a.east.Set(a.t, "capabilities = array_remove(capabilities, 'apply/v1')") }, "AgentCannotApply", "isn't turned on"},
		"an old Kubernetes": {func(a *applying) {
			a.east.Set(a.t, "capabilities = array_remove(capabilities, 'apply/v1'), kubernetes_version = 'v1.35.4'")
		}, "KubernetesTooOld", "1.36"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApplying(t, withAgent)
			tt.change(a)
			s := a.analyzeNow()
			assert.Equal(t, tt.reason, readyCondition(t, s).Reason)
			assert.Contains(t, readyCondition(t, s).Message, tt.message)
			assert.Zero(t, a.count("approvals"))
			assert.Zero(t, a.git.Commits(), "it never becomes a pull request by itself")
		})
	}
}

// TestInCluster_WithoutGit has a server that knows no Git provider.
func TestInCluster_WithoutGit(t *testing.T) {
	a := newApplying(t, withAgent)
	a.server.NewGitProvider = func(provider.Config) (provider.Provider, error) { return nil, errors.New("there is none") }
	tl := tailoring("api")
	tl.Spec.WriteBack = autoscalingv1alpha1.WriteBackConfig{}
	a.east.Send(t, tl, deployment("api"), namespaceObject())
	a.approved()
	a.apply()
	assert.Len(t, a.sent(), 1)
}

// TestInCluster_AfterPullRequest has an open pull request when a policy lets the agent apply changes.
func TestInCluster_AfterPullRequest(t *testing.T) {
	a := newApplying(t, `{"priority": 5}`)
	require.Equal(t, 1, a.analyzeNow().PRNumber)
	a.replaced(withAgent)
	a.metrics.CPU = 0.12
	a.later.Add(int64(30 * 24 * time.Hour))
	a.analyzeNow()
	a.apply()
	assert.Empty(t, a.sent(), "the pull request is finished first")
	assert.Len(t, a.git.PullRequests(), 1)

	a.git.SetPRState(1, provider.StateClosed, false)
	a.track(a.server)
	a.exec("UPDATE jobs SET run_at = now()")
	a.eventually(func() bool { return a.status(a.east, "api").PRState == autoscalingv1alpha1.PRStateClosed }, "it is still open")
	a.metrics.CPU = 0.1
	a.later.Add(int64(30 * 24 * time.Hour))
	a.analyzeNow()
	require.NoError(t, a.decide(bob, a.request(), true))
	a.apply()
	assert.Len(t, a.sent(), 1)
	assert.Len(t, a.git.PullRequests(), 1)
}

// TestAttack_InClusterRestored has a backup from before, during and after a change.
func TestAttack_InClusterRestored(t *testing.T) {
	tables := []string{"tailoring_status", "changes", "approvals", "change_undos", "change_brakes", "workloads"}
	backup := func(a *applying) (restore func()) {
		a.exec("CREATE SCHEMA backup")
		for _, table := range tables {
			a.exec("CREATE TABLE backup." + table + " AS TABLE " + table)
		}
		return func() {
			for _, table := range tables {
				a.exec("DELETE FROM " + table)
			}
			for _, table := range []string{"workloads", "tailoring_status", "changes", "approvals", "change_undos", "change_brakes"} {
				a.exec("INSERT INTO " + table + " OVERRIDING SYSTEM VALUE SELECT * FROM backup." + table)
			}
			a.exec("DELETE FROM jobs")
			a.exec("INSERT INTO sign_in (restored_at) VALUES (now()) ON CONFLICT DO NOTHING")
			a.exec("UPDATE sign_in SET restored_at = now()")
		}
	}
	t.Run("before", func(t *testing.T) {
		a := newApplying(t, withAgent)
		r := a.approved()
		restore := backup(a)
		a.apply()
		a.reach(autoscalingv1alpha1.AppliedBatches)
		restore()
		a.apply()
		a.analyzeNow()
		a.apply()
		assert.Len(t, a.sent(), 1, "an approval from before doesn't count")
		assert.Equal(t, r.ChangeID, a.entry().Change)
		assert.Equal(t, autoscalingv1alpha1.AppliedBatches, a.entry().Phase, "the agent goes on")
	})
	t.Run("during", func(t *testing.T) {
		a := newStarted(t)
		a.reach(autoscalingv1alpha1.AppliedFirst)
		restore := backup(a)
		a.reach(autoscalingv1alpha1.AppliedDone)
		restore()
		a.follow()
		assert.Equal(t, autoscalingv1alpha1.AppliedDone, a.change().Record.Applied.Phase)
		a.analyzeNow()
		a.apply()
		assert.Len(t, a.sent(), 1)
	})
	t.Run("after", func(t *testing.T) {
		a := newStarted(t)
		a.reach(autoscalingv1alpha1.AppliedDone)
		restore := backup(a)
		a.undo(ann)
		a.orders()
		a.reach(autoscalingv1alpha1.AppliedUndone)
		restore()
		a.follow()
		assert.Equal(t, history.Undone, a.change().Phase())
	})
}

// TestInCluster_Audited finds out for each write who asked and who approved.
func TestInCluster_Audited(t *testing.T) {
	a := newApplying(t, withAgent)
	a.analyzeNow()
	a.ask(person(ann))
	require.NoError(t, a.decide(bob, a.request(), true))
	a.apply()
	a.reach(autoscalingv1alpha1.AppliedDone)
	a.undo(ann)
	a.orders()
	a.reach(autoscalingv1alpha1.AppliedUndone)
	id := a.request().ChangeID
	for _, action := range []string{"approval.requested", "approval.approve", "change.applying", "change.accepted", "change.applied", "change.rolled_out", "change.undo", "change.undone"} {
		assert.Equal(t, 1, a.count(fmt.Sprintf("audit_events WHERE action = '%s' AND object->>'id' = '%s'", action, id)), action)
	}
	assert.Equal(t, []string{ann + " " + bob}, a.texts(
		"SELECT (actor->>'id') || ' ' || (details->'approvedBy'->>'id') FROM audit_events WHERE action = 'change.applying'"))
}

// live asks for a pull request with the values that new pods have.
func (a *applying) live() (string, error) {
	a.t.Helper()
	return a.server.WriteLive(actor.Into(context.WithoutCancel(a.t.Context()), person(ann)), a.request().ChangeID)
}

func (a *applying) notLive(message string) {
	a.t.Helper()
	_, err := a.live()
	var refused *NotLiveError
	require.ErrorAs(a.t, err, &refused)
	require.Contains(a.t, refused.Message, message)
}

func TestInCluster_ToGit(t *testing.T) {
	a := newStarted(t)
	a.notLive("nothing to put into")
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone)
	change := a.request().ChangeID

	id, err := a.live()
	require.NoError(t, err)
	assert.NotEqual(t, change, id)
	require.Len(t, a.git.PullRequests(), 1)
	pr := a.git.PullRequests()[0]
	assert.Contains(t, pr.Body, "New pods in the cluster have these values already")
	assert.Contains(t, pr.Body, "120m")
	assert.Equal(t, 1, a.count("approvals"), "no policy requires an approval for a pull request")
	s := a.status(a.east, "api")
	assert.Equal(t, id, s.Changes[0].ID)
	assert.Equal(t, change, s.Changes[1].ID)
	a.notLive("open already")

	// The values stay live, and the next analysis leaves the pull request as it is.
	commits := a.git.Commits()
	a.analyzeNow()
	a.apply()
	assert.Equal(t, commits, a.git.Commits())
	assert.Len(t, a.sent(), 1)
	assert.Equal(t, provider.StateOpen, a.git.PullRequests()[0].State)
	assert.True(t, a.entry().Active)

	a.undo(bob)
	a.orders()
	a.follow()
	assert.False(t, a.entry().Active, "it can still be undone")
}

// TestInCluster_ToGitApproved has a policy that requires an approval for every change.
func TestInCluster_ToGitApproved(t *testing.T) {
	a := newApplying(t, `{"priority": 5, "settings": {"applyWith": "agent"}, "guardrails": {"approval": {"required": true}}}`)
	a.approved()
	a.apply()
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone)
	first := a.request().ChangeID

	id, err := a.live()
	require.NoError(t, err)
	r := a.request()
	assert.Equal(t, id, r.ChangeID)
	assert.NotEqual(t, first, id)
	assert.NotEqual(t, approval.WithAgent, r.Content.ApplyWith)
	assert.Zero(t, a.git.Commits())

	a.analyzeNow()
	require.Equal(t, r.ID, a.request().ID)
	require.Equal(t, approval.Pending, a.request().State, a.request().Message)
	require.Error(t, a.decide(ann, r, true), "it is her own")
	require.NoError(t, a.decide(bob, r, true))
	a.apply()
	require.Len(t, a.git.PullRequests(), 1)
	assert.Len(t, a.sent(), 1)
	assert.Equal(t, approval.Used, a.request().State)
}

// toGit opens the pull request with the live values, which bob approves with a policy for that.
func (a *applying) toGit(needed bool) {
	a.t.Helper()
	_, err := a.live()
	require.NoError(a.t, err)
	if needed {
		require.NoError(a.t, a.decide(bob, a.request(), true))
		a.apply()
	}
	require.Len(a.t, a.git.PullRequests(), 1)
}

// inBranch returns the file of the open pull request.
func (a *applying) inBranch() string {
	a.t.Helper()
	require.Equal(a.t, provider.StateOpen, a.git.PullRequests()[0].State)
	content, ok := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
	require.True(a.t, ok)
	return content
}

// TestInCluster_ToGitRaised has a person who raises a value in Git before or after the pull request
// with the values that the agent has lowered. That one stays, and only that one.
func TestInCluster_ToGitRaised(t *testing.T) {
	const required = `{"priority": 5, "settings": {"applyWith": "agent"}, "guardrails": {"approval": {"required": true}}}`
	raise := func(a *applying) {
		a.git.SetFile("main", "east.yaml", strings.Replace(manifest, "cpu: 200m", "cpu: 300m", 1))
	}
	for name, needed := range map[string]bool{"without an approval": false, "with approvals": true} {
		start := func(t *testing.T) *applying {
			t.Parallel()
			policy := withAgent
			if needed {
				policy = required
			}
			a := newApplying(t, policy)
			a.approved()
			a.apply()
			a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone)
			return a
		}
		// next is an analysis, and bob approves what it asks for.
		next := func(a *applying) {
			a.analyzeNow()
			if needed && a.request().State == approval.Pending {
				require.NoError(a.t, a.decide(bob, a.request(), true))
			}
			a.apply()
		}
		stays := func(a *applying) {
			a.t.Helper()
			content := a.inBranch()
			assert.Contains(a.t, content, "cpu: 300m")
			assert.NotContains(a.t, content, "memory: 1Gi", "the other value still changes")
			commits := a.git.Commits()
			next(a)
			assert.Equal(a.t, commits, a.git.Commits())
			a.later.Add(int64(30 * 24 * time.Hour)) // The cooldown is over.
			next(a)
			assert.Contains(a.t, a.inBranch(), "cpu: 300m")
		}
		t.Run("before, "+name, func(t *testing.T) {
			a := start(t)
			raise(a)
			a.toGit(needed)
			assert.Contains(t, a.git.PullRequests()[0].Body, "stays at 300m in Git and isn't lowered to 120m, because Git is ahead of the 200m that")
			stays(a)
		})
		t.Run("after, "+name, func(t *testing.T) {
			a := start(t)
			a.toGit(needed)
			raise(a)
			next(a)
			stays(a)
		})
		t.Run("after an undo, "+name, func(t *testing.T) {
			a := start(t)
			a.toGit(needed)
			lowered := a.inBranch()
			a.undoChange(bob, a.entry().Change)
			a.orders()
			a.reach(autoscalingv1alpha1.AppliedUndone)
			next(a)
			assert.Equal(t, lowered, a.inBranch(), "nobody has raised anything")
			raise(a)
			next(a)
			stays(a)
		})
	}
}

func TestInCluster_ToGitRefused(t *testing.T) {
	a := newStarted(t)
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	_, err := a.server.WriteLive(t.Context(), "chg_other")
	var refused *NotLiveError
	require.ErrorAs(t, err, &refused)

	tl := tailoring("api")
	tl.Spec.Paused = true
	a.east.Send(t, tl, deployment("api"), namespaceObject())
	a.notLive("paused")
	tl = tailoring("api")
	tl.Spec.WriteBack = autoscalingv1alpha1.WriteBackConfig{}
	a.east.Send(t, tl, deployment("api"), namespaceObject())
	a.notLive("Nothing was written to Git")

	a.undo(bob)
	a.orders()
	a.follow()
	a.notLive("")
	assert.Zero(t, a.git.Commits())
}
