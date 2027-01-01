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
	"strings"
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
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/incluster"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/service"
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

// TestInCluster_FirstAgain has a second change that the agent undoes. Pods have the values of the
// first one again, so what is wrong with those ends them too.
func TestInCluster_FirstAgain(t *testing.T) {
	for phase, rolledOut := range map[autoscalingv1alpha1.AppliedPhase]int{
		autoscalingv1alpha1.AppliedWatching: 1,
		autoscalingv1alpha1.AppliedWaiting:  0, // Some pods never had the values.
	} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			a := newStarted(t)
			first := a.sent()[0].GetChange()
			a.next(phase)
			values := a.entry().Containers
			a.apply()
			require.Len(t, a.sent(), 2)
			second := a.sent()[1].GetChange()
			a.reach(autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching)
			assert.Equal(t, []string{second}, a.followed())

			a.agent.Change(t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) {
				e := r.Workloads["Deployment/api"]
				e.Phase, e.Reason, e.OnlyMore, e.Since = autoscalingv1alpha1.AppliedUndone, "Restarts", true, metav1.NewTime(a.server.Now().Truncate(time.Second))
				for name, c := range e.Containers {
					c.NewPods = values[name].NewPods.DeepCopy()
					e.Containers[name] = c
				}
				r.Workloads["Deployment/api"] = e
			})
			a.agent.Report(t)
			a.follow()
			s := a.status(a.east, "api")
			require.Equal(t, first, s.Changes[1].ID)
			assert.Equal(t, autoscalingv1alpha1.VerificationObserving, s.Changes[1].Verification.Phase)
			assert.Equal(t, a.entry().Since.UTC(), s.Changes[1].RolledOutAt.UTC())
			assert.Equal(t, history.RolledOut, history.PhaseOf(&s.Changes[1]))
			a.analyzeNow()
			assert.Equal(t, autoscalingv1alpha1.VerificationObserving, a.status(a.east, "api").Changes[1].Verification.Phase)
			assert.Empty(t, a.texts("SELECT change_id FROM change_undos"))
			assert.Equal(t, rolledOut, a.count(fmt.Sprintf("audit_events WHERE action = 'change.rolled_out' AND object->>'id' = '%s'", first)))

			a.regress()
			assert.Equal(t, []string{second}, a.texts("SELECT change_id FROM change_undos"), "that is the one the agent knows")
			a.orders()
			assert.Equal(t, autoscalingv1alpha1.AppliedUndoing, a.entry().Phase)
			assert.False(t, a.entry().Active, "new pods get the values of the workload")
		})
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
	working := a.server.Agents
	a.server.Agents = brokenAnswers{working}
	r := a.approved()
	a.apply()
	require.Len(t, a.sent(), 1)
	require.Len(t, a.proposals(), 1, "nobody knows yet")
	assert.Zero(t, a.events(audit.ChangeFailed))
	a.server.Agents = working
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
	soon(func() bool {
		return a.count("change_undos u JOIN clusters c ON c.id = u.cluster_id WHERE c.name = 'east' AND u.error <> ''") == 3
	}, "the undo of another cluster has to wait")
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

// TestInCluster_UndoUnclear has an agent that is asked for an undo and doesn't say whether it does it.
func TestInCluster_UndoUnclear(t *testing.T) {
	said := errors.New("the agent said: the API server is busy")
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"no answer": {context.DeadlineExceeded, "it hasn't answered"},
		"an error":  {said, said.Error()},
		"away":      {agents.ErrNotConnected, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newStarted(t)
			a.reach(autoscalingv1alpha1.AppliedFirst)
			a.undo(ann)
			working := a.server.Agents
			a.server.Agents = failedUndo{working, c.err}
			// A refusal ends after a day, but this doesn't.
			a.exec("UPDATE change_undos SET requested_at = now() - interval '2 days'")
			_ = inLanes(context.WithoutCancel(t.Context()), a.server, a.server.sendOrders)
			assert.Equal(t, []string{c.want}, a.texts("SELECT error FROM change_undos WHERE sent_at IS NULL"))

			a.server.Agents = working
			a.exec("UPDATE change_undos SET try_at = now()")
			a.orders()
			assert.Equal(t, autoscalingv1alpha1.AppliedUndoing, a.entry().Phase)
			assert.Equal(t, 1, a.count("change_undos WHERE sent_at IS NOT NULL AND error = ''"))
		})
	}
}

type failedUndo struct {
	Agents
	err error
}

func (f failedUndo) UndoChange(context.Context, string, *agentv1.UndoChange) error { return f.err }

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
		r.Paused, r.PausedBy, r.AgentPaused = true, autoscalingv1alpha1.PausedByAgent, true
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

	// The pause of the agent goes on beneath that of a person, and ends with it.
	byAgent := func() []string {
		t.Helper()
		list, err := incluster.PausedByAgent(t.Context(), a.db, "east")
		require.NoError(t, err)
		return list
	}
	require.NoError(t, a.brake(incluster.None, appNamespace))
	a.orders()
	step(func(*autoscalingv1alpha1.AppliedResources) {})
	assert.Empty(t, byAgent())
	// The server can also see both at once.
	for _, first := range []string{"agent", "person", "agent, unseen"} {
		switch first {
		case "agent":
			step(pause)
			assert.Equal(t, []string{appNamespace}, byAgent())
		case "agent, unseen":
			a.agent.Change(t, appNamespace, pause)
			want = events()
		}
		require.NoError(t, a.brake(incluster.Pause, appNamespace))
		a.orders()
		step(func(*autoscalingv1alpha1.AppliedResources) {})
		require.NotEqual(t, autoscalingv1alpha1.PausedByAgent, a.agent.Record(t, appNamespace).PausedBy)
		assert.Equal(t, first != "person", len(byAgent()) == 1, first)
		if first == "agent, unseen" {
			got := events()
			assert.ElementsMatch(t, []string{"changes.pause agent", "changes.pause person"}, got[len(want):])
		}
		require.NoError(t, a.brake(incluster.None, appNamespace))
		a.orders()
		step(func(*autoscalingv1alpha1.AppliedResources) {})
		assert.Empty(t, byAgent())
	}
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

// TestInCluster_AgentLimits has a workload that needs far less than now, of an agent that takes away
// a fifth at most with one change. The change goes that far when the server knows it. An agent of an older
// version refuses it after the approval.
func TestInCluster_AgentLimits(t *testing.T) {
	for _, tells := range []bool{true, false} {
		t.Run(fmt.Sprint("tells ", tells), func(t *testing.T) {
			a := newApplying(t, withAgent)
			a.agents.MaxDecreasePercent = 20
			ahead := a.agent.Ahead
			a.agent = a.agents.Apply(t, a.east, appNamespace)
			a.agent.Ahead = ahead
			if tells {
				a.agent.TellLimits(t)
			}
			a.approved()
			written := a.request().Content.Updates
			require.Len(t, written, 1)
			a.apply()
			if !tells {
				assert.Negative(t, written[0].Requests.CPU.Cmp(resource.MustParse("160m")))
				assert.Equal(t, engine.ReasonAgentRefused, readyCondition(t, a.status(a.east, "api")).Reason)
				assert.Contains(t, readyCondition(t, a.status(a.east, "api")).Message, "more than 20% below 200m")
				return
			}
			assert.Equal(t, "160m", written[0].Requests.CPU.String())
			assert.Equal(t, a.request().ChangeID, a.entry().Change)
		})
	}
}

// TestInCluster_FollowDatabaseAway loses the database at every message while the server copies what
// the agent reports, and tells it what to do.
func TestInCluster_FollowDatabaseAway(t *testing.T) {
	for n := 1; n <= 60; n += 2 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			a := newStarted(t)
			a.reach(autoscalingv1alpha1.AppliedFirst)
			a.undo(ann)
			require.NoError(t, a.brake(incluster.Pause, appNamespace))
			a.agent.Change(t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) {
				r.Paused, r.PausedBy, r.AgentPaused = true, autoscalingv1alpha1.PausedByAgent, true
			})
			a.agent.Report(t)
			proxy := databasetest.NewProxy(t, a.url)
			s := a.fixture.server(databasetest.Connect(t, proxy.URL))
			s.People, s.Now = a.people, a.server.Now
			f := newFollower(s)
			proxy.CutAt(n)
			time.AfterFunc(300*time.Millisecond, proxy.Restore)
			_ = inLanes(t.Context(), s, s.sendOrders)
			_ = f.follow(t.Context())
			a.agent.Report(t)
			_ = f.follow(t.Context())

			a.exec("UPDATE change_undos SET try_at = now()")
			a.orders()
			a.agent.Report(t)
			a.follow()
			record := a.agent.Record(t, appNamespace)
			assert.True(t, record.Paused)
			assert.Equal(t, a.texts("SELECT id FROM change_brakes"), []string{record.PausedBy})
			assert.Equal(t, autoscalingv1alpha1.AppliedUndoing, a.entry().Phase)
			assert.Equal(t, history.Undone, a.change().Phase())
			assert.Equal(t, 1, a.count("audit_events WHERE action LIKE 'changes.%' AND actor->>'kind' = 'person'"))
			assert.LessOrEqual(t, a.count("audit_events WHERE action LIKE 'changes.%'"), 2, "the agent's own pause is there once, if it was seen")
		})
	}
}

// TestInCluster_RequesterLost has an approval whose requester can't be told any more.
func TestInCluster_RequesterLost(t *testing.T) {
	a := newApplying(t, withAgent)
	r := a.pending()
	a.exec("UPDATE approvals SET requester_unknown = true")
	require.ErrorIs(t, a.decide(bob, a.request(), true), approval.ErrRequesterUnknown)
	a.exec("UPDATE approvals SET requester_unknown = false")
	require.NoError(t, a.decide(bob, r, true))
	a.exec("UPDATE approvals SET requester_unknown = true")
	a.apply()
	assert.Empty(t, a.sent())
	assert.Equal(t, approval.Ended, a.request().State)
	assert.Contains(t, a.texts("SELECT message FROM approvals")[0], "Nobody knows who asked")
}

// TestInCluster_InPerson has somebody who applies a change that others have approved.
func TestInCluster_InPerson(t *testing.T) {
	for _, refused := range []bool{false, true} {
		a := newApplying(t, withAgent)
		a.approved()
		if refused {
			a.agent.Change(t, appNamespace, func(r *autoscalingv1alpha1.AppliedResources) { r.Stopped = true })
		}
		item := (&asking{fixture: a.fixture, server: a.server, git: a.git, east: a.east}).applyAs(person(ann), true)
		assert.Len(t, a.sent(), 1)
		assert.Nil(t, item.PullRequest)
		if refused {
			assert.Equal(t, service.ResultFailed, item.Result)
			assert.Contains(t, item.Message, "the agent of the cluster refused the change: ")
			continue
		}
		assert.Equal(t, service.ResultApplied, item.Result, item.Message)
		assert.Empty(t, item.Warning)
	}
}

// TestInCluster_RightValues has new pods with about the recommended values, and a workload that is far
// from them. Nobody is asked again.
func TestInCluster_RightValues(t *testing.T) {
	a := newStarted(t)
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone)
	a.metrics.Memory = 400 << 20
	a.later.Add(int64(30 * 24 * time.Hour))
	ready := readyCondition(t, a.analyzeNow())
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, "Resource changes below threshold", ready.Message)
	assert.Equal(t, 1, a.count("approvals"))
}

func TestAgentBlocks(t *testing.T) {
	can := &clusters.Place{Name: "east", CanApply: true, Kubernetes: "v1.36.8"}
	for name, tt := range map[string]struct {
		place       *clusters.Place
		group, kind string
		want        []string
	}{
		"Deployment":     {can, "apps", "Deployment", nil},
		"StatefulSet":    {can, "apps", "StatefulSet", nil},
		"DaemonSet":      {can, "apps", "DaemonSet", nil},
		"CronJob":        {can, "batch", "CronJob", []string{policies.BlockKindNotSupported}},
		"other group":    {can, "example.com", "Deployment", []string{policies.BlockKindNotSupported}},
		"no agent":       {nil, "apps", "Deployment", []string{policies.BlockAgentCannotApply}},
		"not turned on":  {&clusters.Place{Name: "east", Kubernetes: "v1.36.8"}, "apps", "Deployment", []string{policies.BlockAgentCannotApply}},
		"old Kubernetes": {&clusters.Place{Name: "east", Kubernetes: "v1.35.2"}, "apps", "Deployment", []string{policies.BlockKubernetesTooOld}},
	} {
		blocks := AgentBlocks(tt.place, policies.Workload{Cluster: "east", Namespace: appNamespace, Group: tt.group, Kind: tt.kind, Name: "api"})
		codes := make([]string, 0, len(blocks))
		for _, b := range blocks {
			codes = append(codes, b.Code)
		}
		assert.ElementsMatch(t, tt.want, codes, name)
	}
}

// noCommits is a Git provider that takes no commit.
type noCommits struct{ *fakegit.Provider }

func (noCommits) Commit(context.Context, provider.CommitRequest) (string, error) {
	return "", errors.New("Git is away")
}

// TestInCluster_FromGit has a pull request that Git didn't take before the policy changed.
func TestInCluster_FromGit(t *testing.T) {
	a := newApplying(t, `{"priority": 5}`)
	a.gitProvider = noCommits{a.git}
	a.server = a.another()
	a.analyzeNow()
	require.Len(t, a.proposals(), 1)
	a.replaced(withAgent)
	a.gitProvider = a.git
	a.server = a.another()
	r := a.pending()
	assert.Equal(t, approval.WithAgent, r.Content.ApplyWith)
	assert.Len(t, a.changes(history.Withdrawn), 1)
	require.NoError(t, a.decide(bob, r, true))
	a.apply()
	assert.Len(t, a.sent(), 1)
}

// TestInCluster_ToGitFails has a Git that doesn't take the values, and one that has them.
func TestInCluster_ToGitFails(t *testing.T) {
	a := newStarted(t)
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	a.git.CreatePRErr = errors.New("Git is away")
	_, err := a.live()
	var failed *GitError
	require.ErrorAs(t, err, &failed)
	require.ErrorIs(t, err, a.git.CreatePRErr)

	a = newStarted(t)
	a.next(autoscalingv1alpha1.AppliedWatching)
	second := a.request().ChangeID
	a.apply()
	a.agent.Report(t)
	_, err = a.server.WriteLive(actor.Into(t.Context(), person(ann)), second)
	var refused *NotLiveError
	require.ErrorAs(t, err, &refused, "new pods still have the values of the first one")
	_, err = a.server.WriteLive(actor.Into(t.Context(), person(ann)), a.sent()[0].GetChange())
	require.ErrorAs(t, err, &refused, "it isn't the last one")
	assert.Zero(t, a.git.Commits())
}

// TestInCluster_ToGitAlready has somebody who put the values into Git by hand.
func TestInCluster_ToGitAlready(t *testing.T) {
	a := newStarted(t)
	a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
	file, ok := a.git.File("main", "east.yaml")
	require.True(t, ok)
	a.git.SetFile("main", "east.yaml", strings.NewReplacer("200m", "120m", "1Gi", "512Mi").Replace(file))
	a.notLive("Git has these values already")
	assert.Zero(t, a.git.Commits())
}

// TestInCluster_ToGitDatabaseAway loses the database at every message while somebody asks for a pull
// request with the values.
func TestInCluster_ToGitDatabaseAway(t *testing.T) {
	for n := 1; n <= 80; n += 4 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			a := newStarted(t)
			a.reach(autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches)
			proxy := databasetest.NewProxy(t, a.url)
			s := a.fixture.server(databasetest.Connect(t, proxy.URL))
			s.People, s.Now = a.people, a.server.Now
			proxy.CutAt(n)
			time.AfterFunc(300*time.Millisecond, proxy.Restore)
			_, _ = s.WriteLive(actor.Into(t.Context(), person(ann)), a.request().ChangeID)

			a.eventually(func() bool {
				a.exec("UPDATE jobs SET leased_until = NULL, run_at = now()")
				_, err := a.live()
				var open *NotLiveError
				return err == nil || errors.As(err, &open) && strings.Contains(err.Error(), "open already")
			}, "there is no pull request")
			assert.Len(t, a.git.PullRequests(), 1)
			assert.True(t, a.entry().Active)
			assert.Len(t, a.sent(), 1)
		})
	}
}
