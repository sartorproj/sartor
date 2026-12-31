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
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/incluster"
)

// TestInCluster_NextRefused has a second change that the agent refuses. New pods still get the
// values of the first one, so that is still followed.
func TestInCluster_NextRefused(t *testing.T) {
	a := newStarted(t)
	first := a.sent()[0].GetChange()
	a.next(autoscalingv1alpha1.AppliedWatching)
	a.agent.Change(t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) { r.Stopped = true }) // Nobody knows yet.
	a.apply()
	a.agent.Change(t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) { r.Stopped = false })
	a.agent.Report(t)
	a.follow()
	assert.Equal(t, history.Failed, a.change().Phase())
	assert.Equal(t, []string{first}, a.followed())

	a.regress()
	a.orders()
	assert.Equal(t, autoscalingv1alpha1.AppliedUndoing, a.entry().Phase)
	assert.Equal(t, []string{first}, a.texts("SELECT change_id FROM change_undos"))
	for range 2 {
		a.reach(autoscalingv1alpha1.AppliedUndone)
	}
	assert.Equal(t, 1, a.events(audit.ChangeUndone))
	assert.Equal(t, []string{first}, a.followed(), "the agent can still have to undo it again")
}

// TestInCluster_NextFails has a second change that never gets to new pods.
func TestInCluster_NextFails(t *testing.T) {
	a := newStarted(t)
	first := a.sent()[0].GetChange()
	a.next(autoscalingv1alpha1.AppliedWaiting)
	a.apply()
	require.Len(t, a.sent(), 2)
	second := a.sent()[1].GetChange()
	require.Equal(t, first, a.entry().EarlierChange)
	a.agent.Change(t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) {
		e := r.Workloads["Deployment/api"]
		e.Phase, e.Reason = autoscalingv1alpha1.AppliedFailed, "OtherValues"
		r.Workloads["Deployment/api"] = e
	})
	a.agent.Report(t)
	a.follow()
	assert.Equal(t, []string{second, first}, a.followed())
	s := a.analyzeNow()
	assert.Nil(t, s.Changes[0].Verification, "no new pod gets its values")
	assert.Nil(t, s.Changes[0].MergedAt)
	assert.NotNil(t, s.Changes[1].Verification)
	assert.NotEqual(t, autoscalingv1alpha1.VerificationInconclusive, s.Changes[1].Verification.Phase)

	a.regress()
	a.orders()
	assert.Equal(t, autoscalingv1alpha1.AppliedUndoing, a.entry().Phase)
	a.agent.Change(t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) {
		e := r.Workloads["Deployment/api"]
		e.EarlierChange = ""
		r.Workloads["Deployment/api"] = e
	})
	a.reach(autoscalingv1alpha1.AppliedUndone)
	assert.Equal(t, []string{second}, a.followed())
	for _, id := range []string{first, second} {
		assert.Equal(t, 1, a.count(fmt.Sprintf("audit_events WHERE action = 'change.undone' AND object->>'id' = '%s'", id)))
	}
}

// brokenAnswers lets the agent do what it is asked for, and say something else.
type brokenAnswers struct{ Agents }

func (b brokenAnswers) ApplyChange(ctx context.Context, cluster string, m *agentv1.ApplyChange) error {
	return errors.Join(b.Agents.ApplyChange(ctx, cluster, m), errors.New("the agent said: the connection to the API server was lost"))
}

// TestInCluster_AnsweredWithAnError has an agent that keeps the change, but couldn't find that out.
func TestInCluster_AnsweredWithAnError(t *testing.T) {
	a := newApplying(t, withAgent)
	agents := a.server.Agents
	a.server.Agents = brokenAnswers{agents}
	r := a.approved()
	a.apply()
	require.Len(t, a.sent(), 1)
	require.Len(t, a.proposals(), 1, "nobody knows yet")
	assert.Zero(t, a.events(audit.ChangeFailed))
	a.server.Agents = agents
	a.agent.Report(t)
	a.analyzeNow()
	assert.Empty(t, a.proposals())
	assert.Equal(t, []string{r.ChangeID}, a.followed())
	a.reach(autoscalingv1alpha1.AppliedWatching)
	assert.Equal(t, 1, a.events(audit.ChangeRolledOut))
}

// silent never answers for one cluster.
type silent struct {
	Agents
	cluster string
}

func (s silent) wait(ctx context.Context, cluster string, do func() error) error {
	if cluster != s.cluster {
		return do()
	}
	<-ctx.Done()
	return ctx.Err()
}

func (s silent) UndoChange(ctx context.Context, cluster string, m *agentv1.UndoChange) error {
	return s.wait(ctx, cluster, func() error { return s.Agents.UndoChange(ctx, cluster, m) })
}

func (s silent) SetBrake(ctx context.Context, cluster string, m *agentv1.SetBrake) error {
	return s.wait(ctx, cluster, func() error { return s.Agents.SetBrake(ctx, cluster, m) })
}

// orderUndos orders some that no agent knows.
func (a *applying) orderUndos(cluster string) {
	a.t.Helper()
	for _, name := range []string{"a", "b", "c"} {
		require.NoError(a.t, a.db.InTx(a.t.Context(), func(tx pgx.Tx) error {
			return incluster.OrderUndo(a.t.Context(), tx, incluster.Undo{
				Change: "chg_" + cluster + name, UID: name, By: person(ann),
				Workload: history.Workload{Cluster: cluster, Namespace: appNamespace, Group: "apps", Kind: "Deployment", Name: name},
			})
		}))
	}
}

// TestAttack_InClusterSilentAgent has an agent that doesn't answer. Nobody else waits for it.
func TestAttack_InClusterSilentAgent(t *testing.T) {
	a := newApplying(t, withAgent)
	r := a.approved()
	west := a.cluster("west", nil, namespaceObject())
	a.agents.Apply(t, west, appNamespace)
	a.server.Agents = silent{a.server.Agents, "west"}
	a.orderUndos("west")
	require.NoError(t, incluster.Set(t.Context(), a.db, incluster.Brake{Cluster: "west", Level: incluster.Stop, By: person(bob)}))

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	l := newLanes(a.server.Log)
	pass := func() {
		require.NoError(t, a.server.sendOrders(ctx, l))
		require.NoError(t, a.server.applyApproved(ctx, l))
	}
	soon := func(what func() bool, message string) {
		t.Helper()
		require.Eventually(t, func() bool { pass(); return what() }, askTimeout/2, 50*time.Millisecond, message)
	}
	soon(func() bool { return len(a.sent()) == 1 }, "the change of another cluster has to wait")
	assert.Equal(t, r.ChangeID, a.sent()[0].GetChange())
	require.NoError(t, a.brake(incluster.Stop, appNamespace))
	soon(func() bool { return a.agent.Record(t, appNamespace).Stopped }, "the stop of another cluster has to wait")
	a.orderUndos("east")
	soon(func() bool { return a.count("change_undos WHERE error <> ''") == 3 }, "the undo of another cluster has to wait")
	assert.Zero(t, a.count("change_brakes b JOIN clusters c ON c.id = b.cluster_id WHERE c.name = 'west' AND b.sent_at IS NOT NULL"))
	cancel()
	l.running.Wait()
}

// TestInCluster_StopBeforeUndo has an agent that is slow with an undo. A stop doesn't wait for that.
func TestInCluster_StopBeforeUndo(t *testing.T) {
	a := newApplying(t, withAgent)
	a.server.Agents = slowUndo{a.server.Agents}
	a.orderUndos("east")
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	l := newLanes(a.server.Log)
	require.NoError(t, a.server.sendOrders(ctx, l))
	require.NoError(t, a.brake(incluster.Stop, ""))
	require.Eventually(t, func() bool {
		require.NoError(t, a.server.sendOrders(ctx, l))
		return a.agent.Record(t, appNamespace).Stopped
	}, askTimeout/2, 50*time.Millisecond)
	cancel()
	l.running.Wait()
}

type slowUndo struct{ Agents }

func (s slowUndo) UndoChange(ctx context.Context, _ string, _ *agentv1.UndoChange) error {
	<-ctx.Done()
	return ctx.Err()
}

// brakesSent returns the pauses and stops that the agent got.
func (a *applying) brakesSent() (list []*agentv1.SetBrake) {
	for _, m := range a.agent.Messages() {
		if b, ok := m.(*agentv1.SetBrake); ok {
			list = append(list, b)
		}
	}
	return list
}

// TestInCluster_BrakeOrder has messages that come later than newer ones.
func TestInCluster_BrakeOrder(t *testing.T) {
	a := newApplying(t, withAgent)
	for _, level := range []incluster.Level{incluster.Pause, incluster.Stop, incluster.None} {
		require.NoError(t, a.brake(level, appNamespace))
		a.orders()
	}
	require.NoError(t, a.brake(incluster.Stop, ""))
	a.orders()
	sent := a.brakesSent()
	require.Len(t, sent, 4)
	assert.True(t, slices.IsSortedFunc(sent, func(a, b *agentv1.SetBrake) int { return int(a.GetRevision() - b.GetRevision()) }))
	for _, m := range sent[:3] {
		require.Error(t, a.server.Agents.SetBrake(t.Context(), "east", m), "it is older")
		assert.True(t, a.agent.Record(t, appNamespace).Stopped)
	}
	a.orders()
	assert.Len(t, a.brakesSent(), 7, "the agent isn't told again")
}

// TestInCluster_BrakeSentAgain has a namespace that doesn't report the stop of the whole cluster.
func TestInCluster_BrakeSentAgain(t *testing.T) {
	a := newApplying(t, withAgent)
	require.NoError(t, a.brake(incluster.Stop, ""))
	a.orders()
	a.orders()
	require.Len(t, a.brakesSent(), 1)
	a.later.Add(int64(2 * brakeAgain))
	a.orders()
	a.exec("UPDATE change_brakes SET sent_at = sent_at + interval '1 minute'") // The clock of the test is ahead.
	a.orders()
	assert.Len(t, a.brakesSent(), 2)
}

// TestInCluster_SeenBrakes has pauses and stops that don't come from the server.
func TestInCluster_SeenBrakes(t *testing.T) {
	a := newApplying(t, withAgent)
	followers := []*follower{newFollower(a.server), newFollower(a.fixture.server(a.db)), a.follower}
	step := func(change func(*autoscalingv1alpha1.AppliedResources)) {
		t.Helper()
		a.agent.Change(t, appNamespace, change)
		a.agent.Report(t)
		for range 2 {
			running := make(chan error)
			for _, f := range followers {
				go func() { running <- f.follow(context.WithoutCancel(t.Context())) }()
			}
			for range followers {
				require.NoError(t, <-running)
			}
		}
	}
	events := func() []string {
		return a.texts("SELECT action || ' ' || (actor->>'kind') FROM audit_events WHERE action LIKE 'changes.%' ORDER BY occurred_at, id")
	}
	pause := func(r *autoscalingv1alpha1.AppliedResources) {
		r.Paused, r.PausedBy = true, autoscalingv1alpha1.PausedByAgent
	}
	step(func(r *autoscalingv1alpha1.AppliedResources) { r.UndoneAt = nil })
	assert.Empty(t, events())
	step(pause)
	want := make([]string, 0, 8)
	want = append(want, "changes.pause agent")
	assert.Equal(t, want, events())
	assert.Equal(t, []string{"east " + appNamespace + " The agent had to undo several changes"},
		a.texts("SELECT (object->>'cluster') || ' ' || (object->>'namespace') || ' ' || (details->>'reason') FROM audit_events WHERE action = 'changes.pause'"))

	// A person ends it in the UI, which is recorded at once.
	require.NoError(t, a.brake(incluster.None, appNamespace))
	a.orders()
	step(func(*autoscalingv1alpha1.AppliedResources) {})
	want = append(want, "changes.resume person")
	assert.Equal(t, want, events())

	step(pause)
	step(func(r *autoscalingv1alpha1.AppliedResources) { r.Paused, r.PausedBy = false, "" })
	want = append(want, "changes.pause agent", "changes.resume system")
	assert.Equal(t, want, events())

	step(func(r *autoscalingv1alpha1.AppliedResources) { r.Stopped = true })
	want = append(want, "changes.stop system")
	assert.Equal(t, want, events())
	step(func(r *autoscalingv1alpha1.AppliedResources) { r.Stopped = false })
	want = append(want, "changes.resume system")
	assert.Equal(t, want, events())

	// A stop of the server isn't recorded again.
	require.NoError(t, a.brake(incluster.Stop, appNamespace))
	a.orders()
	step(func(*autoscalingv1alpha1.AppliedResources) {})
	want = append(want, "changes.stop person")
	assert.Equal(t, want, events())
}

// TestInCluster_NewLimit has a workload that would need a limit it doesn't have. An agent refuses
// that, so nobody is asked.
func TestInCluster_NewLimit(t *testing.T) {
	a := newApplying(t, withAgent)
	a.east.Send(t, written("api", "east.yaml"), deployment("api"), namespaceObject(), &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "rules"},
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type: corev1.LimitTypeContainer, MaxLimitRequestRatio: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
		}}},
	})
	s := a.analyzeNow()
	t.Log(readyCondition(t, s).Message)
	assert.Empty(t, a.proposals())
	assert.Contains(t, readyCondition(t, s).Message, "an agent doesn't add one")
	assert.Zero(t, a.count("approvals"))
}
