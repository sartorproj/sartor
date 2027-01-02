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
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agent/drain"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/drains"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/incluster"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
	"github.com/sartorproj/sartor/internal/server/agents"
)

var (
	annDrains = actor.Actor{Kind: actor.Person, ID: "usr_ann", Name: "Ann"}
	bobDrains = actor.Actor{Kind: actor.Person, ID: "usr_bob", Name: "Bob"}
)

// approvers can approve everywhere.
type approvers map[string]bool

func (approvers) Configured() bool { return true }

func (a approvers) May(_ context.Context, _ pgx.Tx, user string, _ access.Action, _, _ string) (bool, error) {
	return a[user], nil
}

type drainRig struct {
	*testing.T
	db     *database.DB
	fleet  *Fleet
	agents *fleettest.Agents
	agent  *fleettest.Drainer
	people approvers
}

func newDrainRig(t *testing.T) *drainRig {
	t.Helper()
	return newDrainRigOn(t, databasetest.New(t))
}

func newDrainRigOn(t *testing.T, db *database.DB) *drainRig {
	t.Helper()
	require.NoError(t, clusters.NewStore(db).Create(t.Context(), "east", annDrains))
	connected := fleettest.NewAgents()
	connected.Connect("east", "")
	r := &drainRig{T: t, db: db, agents: connected, agent: connected.Drain("east"), people: approvers{"usr_ann": true, "usr_bob": true}}
	r.fleet = New(Options{DB: db, Clusters: clusters.NewStore(db), Agents: connected, People: r.people, WriteToGit: true})
	return r
}

func planFor(node string, pods ...string) consolidation.DrainPlan {
	p := consolidation.DrainPlan{Node: node, NodeUID: "uid-" + node, CollectedAt: time.Now().UTC(), Evict: []consolidation.DrainPod{}, Stay: []consolidation.DrainPod{}, Blockers: []consolidation.DrainBlocker{}}
	for _, name := range pods {
		p.Evict = append(p.Evict, consolidation.DrainPod{Namespace: "shop", Name: name, UID: "uid-" + name, FitsOn: "other"})
	}
	return p
}

func (r *drainRig) save(mode drains.Mode, change ...func(*drains.Settings)) {
	r.Helper()
	s := drains.Defaults()
	s.Mode = mode
	for _, fn := range change {
		fn(&s)
	}
	require.NoError(r, r.fleet.Drains.Save(r.Context(), "east", s, annDrains))
}

// step does what the server does every few seconds.
func (r *drainRig) step() {
	r.Helper()
	require.NoError(r, r.fleet.drainIn(r.Context(), clusters.Place{Name: "east", UID: "uid-east"}))
}

func (r *drainRig) exec(sql string) {
	r.Helper()
	_, err := r.db.Exec(r.Context(), sql)
	require.NoError(r, err)
}

// later makes everything due that waits for some time.
func (r *drainRig) later() {
	r.Helper()
	r.exec("UPDATE drain_settings SET plan_at = now(), wanted_try_at = NULL")
	r.exec("UPDATE node_drains SET try_at = now(), checked_at = checked_at - interval '1 hour', sent_at = sent_at - interval '1 hour'")
}

func (r *drainRig) current() *drains.Drain {
	r.Helper()
	d, err := r.fleet.Drains.Current(r.Context(), "east")
	require.NoError(r, err)
	return d
}

func (r *drainRig) get(id string) *drains.Drain {
	r.Helper()
	d, err := r.fleet.Drains.Get(r.Context(), "east", id)
	require.NoError(r, err)
	require.NotNil(r, d)
	return d
}

func (r *drainRig) decide(d *drains.Drain, by actor.Actor, approve bool) error {
	return r.fleet.Drains.Decide(actor.Into(r.Context(), by), "east",
		approval.Decision{Change: d.ID, Digest: d.Approval.Digest, Approve: approve, Person: by.ID, Comment: "fine"})
}

func (r *drainRig) report(list ...*agentv1.Drain) {
	r.Helper()
	require.NoError(r, r.db.InTx(r.Context(), func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(r.Context(), "SELECT id FROM clusters WHERE name = 'east'").Scan(&id); err != nil {
			return err
		}
		return r.fleet.Drains.Report(r.Context(), tx, id, &agentv1.DrainReport{Drains: list})
	}))
}

func (r *drainRig) events() (actions []string) {
	r.Helper()
	require.NoError(r, r.db.Query(r.Context(), func(rows pgx.Rows) error {
		var a string
		err := rows.Scan(&a)
		actions = append(actions, a)
		return err
	}, "SELECT action FROM audit_events WHERE action LIKE 'drain.%' OR action LIKE 'approval.%' ORDER BY occurred_at"))
	return actions
}

// running returns a drain that the agent has begun.
func (r *drainRig) running() *drains.Drain {
	r.Helper()
	r.save(drains.On)
	r.agent.Plan(planFor("a", "web"))
	r.step()
	d := r.current()
	require.NotNil(r, d)
	require.NoError(r, r.decide(d, annDrains, true))
	r.step()
	require.Len(r, r.agent.Started(), 1)
	r.agent.Queries()
	d = r.current()
	require.Equal(r, drains.Running, d.State)
	return d
}

func record(d *drains.Drain, phase drain.Phase) *drain.Record {
	now := time.Now().UTC()
	r := &drain.Record{Drain: d.ID, Node: d.Node, Phase: phase, StartedAt: now, UpdatedAt: now, Pods: []drain.Pod{{Namespace: "shop", Name: "web", State: drain.PodGone}}}
	if phase != drain.Checking {
		r.CordonedAt = &now
	}
	if phase == drain.Ended {
		r.EndedAt = &now
	}
	return r
}

func TestDrain_OffByDefault(t *testing.T) {
	r := newDrainRig(t)
	r.agent.Plan(planFor("a", "web"))
	r.step()
	assert.Empty(t, r.agent.Queries())
	require.ErrorIs(t, r.fleet.Drains.Request(t.Context(), "east", drains.Wanted{Node: "a", By: annDrains}), drains.ErrOff)
	require.ErrorIs(t, r.fleet.Drains.Save(t.Context(), "west", drains.Defaults(), annDrains), incluster.ErrNoCluster)
	nobody := &drains.Store{DB: r.db}
	require.ErrorIs(t, nobody.Save(t.Context(), "east", drains.Settings{Mode: drains.On}, annDrains), drains.ErrNobodyApproves)
}

func TestDrain_DryRun(t *testing.T) {
	r := newDrainRig(t)
	r.agent.Plan(planFor("a", "web"))
	r.save(drains.DryRun)
	r.step()
	d := r.current()
	require.NotNil(t, d)
	assert.True(t, d.DryRun)
	assert.Nil(t, d.Approval)
	assert.Equal(t, "web", d.Plan.Evict[0].Name)
	require.ErrorIs(t, r.fleet.Drains.Decide(t.Context(), "east", approval.Decision{Change: d.ID, Approve: true, Person: "usr_ann"}), approval.ErrEnded)
	for range 3 {
		r.later()
		r.step()
	}
	assert.Empty(t, r.agent.Started())
	assert.Len(t, r.agent.Queries(), 4, "the plan is made again")

	// Even a row that says otherwise doesn't start anything without an approval.
	r.exec("UPDATE node_drains SET dry_run = false")
	r.step()
	assert.Nil(t, r.current())
	assert.Empty(t, r.agent.Started())
}

func TestDrain_Approved(t *testing.T) {
	r := newDrainRig(t)
	blocked := planFor("b", "db")
	blocked.Blockers = []consolidation.DrainBlocker{{Code: consolidation.CodeNoRoom, Message: "no room"}}
	r.agent.Plan(blocked)
	r.agent.Plan(planFor("c", "web", "api"))
	r.save(drains.On, func(s *drains.Settings) { s.MaxPerDay = 1 })
	r.step()
	assert.Len(t, r.agent.Queries(), 1)
	r.step()
	assert.Empty(t, r.agent.Queries(), "not again at once")
	d := r.current()
	require.NotNil(t, d)
	assert.Equal(t, "c", d.Node)
	_, search, err := r.fleet.Drains.Settings(t.Context(), "east")
	require.NoError(t, err)
	assert.Equal(t, 2, search.Nodes)
	require.Len(t, search.Blocked, 1)
	assert.Equal(t, "no room", search.Blocked[0].Blockers[0].Message)

	assert.Empty(t, r.agent.Started(), "nobody has approved it")
	carl := actor.Actor{Kind: actor.Person, ID: "usr_carl", Name: "Carl"}
	require.ErrorIs(t, r.decide(d, carl, true), approval.ErrForbidden)
	other := *d
	request := *d.Approval
	request.Digest, other.Approval = "sha256:other", &request
	require.ErrorIs(t, r.decide(&other, annDrains, true), approval.ErrDiffers)
	require.NoError(t, r.decide(d, annDrains, true))
	require.ErrorIs(t, r.decide(d, annDrains, true), approval.ErrDecided)

	// Two servers ask at the same time, and one of them starts it.
	var both sync.WaitGroup
	for range 2 {
		both.Go(func() {
			assert.NoError(t, r.fleet.drainIn(context.WithoutCancel(t.Context()), clusters.Place{Name: "east", UID: "uid-east"}))
		})
	}
	both.Wait()
	started := r.agent.Started()
	require.Len(t, started, 1)
	m := started[0]
	assert.Equal(t, []string{"uid-east", d.ID, "c", "uid-c", d.Plan.Digest()}, []string{m.GetClusterUid(), m.GetDrain(), m.GetNode(), m.GetNodeUid(), m.GetDigest()})
	assert.EqualValues(t, 1, m.GetMaxPerDay())
	assert.WithinDuration(t, time.Now().Add(time.Hour), m.GetStartBefore().AsTime(), time.Minute)
	assert.Equal(t, drains.Running, r.current().State)
	require.ErrorIs(t, r.decide(d, annDrains, false), approval.ErrDecided)

	r.report(record(d, drain.Checking).Proto())
	r.report(record(d, drain.Evicting).Proto())
	late := record(d, drain.Checking)
	late.UpdatedAt = late.UpdatedAt.Add(-time.Minute)
	r.report(late.Proto())
	assert.Equal(t, drain.Evicting, r.current().Progress.Phase, "an old report changes nothing")
	end := record(d, drain.Ended)
	end.Result, end.Pods = drain.Removed, nil
	r.report(end.Proto())
	d = r.get(d.ID)
	assert.Equal(t, drains.Ended, d.State)
	assert.Equal(t, drain.Removed, d.Result)
	assert.Len(t, d.Progress.Pods, 1, "the pods stay")
	r.report(end.Proto())
	assert.Equal(t, []string{
		"drain.settings", "approval.requested", "approval.approve", "drain.starting", "drain.started", "drain.ended",
	}, r.events())

	// The budget is used up.
	r.later()
	r.step()
	assert.Empty(t, r.agent.Queries())
	settings, _, err := r.fleet.Drains.Settings(t.Context(), "east")
	require.NoError(t, err)
	hold, err := r.fleet.Drains.Held(t.Context(), "east", settings, nil)
	require.NoError(t, err)
	assert.Equal(t, drains.HoldBudget, hold.Code)
}

func TestDrain_ServerWithoutChanges(t *testing.T) {
	r := newDrainRig(t)
	r.fleet.WriteToGit = false
	r.agent.Plan(planFor("a", "web"))
	r.save(drains.On)
	r.step()
	require.NoError(t, r.decide(r.current(), annDrains, true))
	r.step()
	assert.Empty(t, r.agent.Started())
	assert.Equal(t, drains.Planned, r.current().State)
}

func TestDrain_PlanChanges(t *testing.T) {
	r := newDrainRig(t)
	r.agent.Plan(planFor("a", "web"))
	r.save(drains.On)
	r.step()
	first := r.current()
	r.later()
	r.step()
	assert.Equal(t, first.Approval.Digest, r.current().Approval.Digest, "it is the same plan")

	r.agent.Plan(planFor("a", "web", "new"))
	r.later()
	r.step()
	second := r.current()
	assert.Equal(t, first.ID, second.ID)
	require.ErrorIs(t, r.decide(first, annDrains, true), approval.ErrDiffers, "nobody approves what they haven't seen")
	assert.Len(t, second.Plan.Evict, 2)

	blocked := planFor("a", "web")
	blocked.Blockers = []consolidation.DrainBlocker{{Code: consolidation.CodeNoRoom, Message: "it allows none"}}
	r.agent.Plan(blocked)
	r.later()
	r.step()
	assert.Nil(t, r.current())
	assert.Contains(t, r.get(first.ID).Message, "it allows none")
	assert.Equal(t, approval.Ended, r.get(first.ID).Approval.State)

	// The settings are a part of it too.
	r.agent.Plan(planFor("a", "web"))
	r.later()
	r.step()
	third := r.current()
	require.NoError(t, r.decide(third, annDrains, true))
	r.save(drains.On, func(s *drains.Settings) { s.RemovalTimeout = time.Hour })
	r.step()
	assert.Empty(t, r.agent.Started())
	assert.Equal(t, drains.ResultWithdrawn, r.get(third.ID).Result)
}

func TestDrain_Requested(t *testing.T) {
	r := newDrainRig(t)
	r.agent.Plan(planFor("a", "web"))
	r.agent.Plan(planFor("b", "db"))
	r.save(drains.On)
	r.step()
	proposed := r.current()
	assert.Equal(t, "a", proposed.Node)
	want := func(node string, by actor.Actor) {
		t.Helper()
		require.NoError(t, r.fleet.Drains.Request(t.Context(), "east", drains.Wanted{Node: node, By: by}))
		r.step()
	}
	want("gone", bobDrains)
	_, search, err := r.fleet.Drains.Settings(t.Context(), "east")
	require.NoError(t, err)
	assert.Contains(t, search.Error, "no node with the name gone")
	assert.Equal(t, proposed.ID, r.current().ID)

	blocked := planFor("c", "x")
	blocked.Blockers = []consolidation.DrainBlocker{{Code: consolidation.CodeNoRoom}}
	r.agent.Plan(blocked)
	want("c", bobDrains)
	assert.Equal(t, proposed.ID, r.current().ID, "a node that can't go takes no place")
	last, err := r.fleet.Drains.Last(t.Context(), "east", 10)
	require.NoError(t, err)
	require.Len(t, last, 1)
	assert.Equal(t, drains.ResultBlocked, last[0].Result)

	want("b", bobDrains)
	d := r.current()
	assert.Equal(t, "b", d.Node)
	assert.Equal(t, bobDrains, *d.By)
	assert.Equal(t, drains.ResultWithdrawn, r.get(proposed.ID).Result)
	require.ErrorIs(t, r.decide(d, bobDrains, true), approval.ErrOwn)
	require.NoError(t, r.decide(d, annDrains, true))
	var busy *drains.BusyError
	require.ErrorAs(t, r.fleet.Drains.Request(t.Context(), "east", drains.Wanted{Node: "a", By: bobDrains}), &busy)
	require.NoError(t, r.fleet.Drains.Stop(t.Context(), "east", d.ID, bobDrains, "not now"))
	assert.Nil(t, r.current())
	r.step()
	assert.Empty(t, r.agent.Started())

	// A key that nobody is known for.
	want("a", actor.Actor{Kind: actor.APIKey, ID: "key_1", Name: "deploy"})
	require.ErrorIs(t, r.decide(r.current(), annDrains, true), approval.ErrRequesterUnknown)
	r.save(drains.On, func(s *drains.Settings) { s.AllowSelf = true })
	want("a", bobDrains)
	require.NoError(t, r.decide(r.current(), bobDrains, true))
}

func TestDrain_Rejected(t *testing.T) {
	r := newDrainRig(t)
	r.agent.Plan(planFor("a", "web"))
	r.save(drains.On)
	r.step()
	require.NoError(t, r.decide(r.current(), annDrains, false))
	assert.Nil(t, r.current())
	r.agent.Queries()
	r.later()
	r.step()
	assert.Equal(t, []string{"a"}, r.agent.Queries()[0].GetSkip())
	assert.Nil(t, r.current())
}

func TestDrain_ApprovalEnds(t *testing.T) {
	for name, change := range map[string]func(*drainRig){
		"time":    func(r *drainRig) { r.exec("UPDATE approvals SET expires_at = now()") },
		"rights":  func(r *drainRig) { delete(r.people, "usr_ann") },
		"session": func(r *drainRig) { r.exec("UPDATE sign_in SET approvals_ended_at = now()") },
		"content": func(r *drainRig) {
			r.exec(`UPDATE approvals SET content = jsonb_set(content, '{drain,node}', '"other"')`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDrainRig(t)
			r.agent.Plan(planFor("a", "web"))
			r.exec("INSERT INTO sign_in DEFAULT VALUES ON CONFLICT DO NOTHING")
			r.save(drains.On)
			r.step()
			d := r.current()
			require.NoError(t, r.decide(d, annDrains, true))
			change(r)
			if name == "time" || name == "session" {
				require.NoError(t, approval.Sweep(t.Context(), r.db), "that is for the workloads")
				assert.NotNil(t, r.current())
				require.NoError(t, r.fleet.Drains.Sweep(t.Context()))
				assert.Nil(t, r.current())
			}
			r.step()
			assert.Empty(t, r.agent.Started())
			assert.Equal(t, drains.ResultWithdrawn, r.get(d.ID).Result)
		})
	}
}

func TestDrain_Answers(t *testing.T) {
	r := newDrainRig(t)
	r.agent.Plan(planFor("a", "web"))
	r.save(drains.On)
	r.agent.Fail(errors.New("it can't read the pods"))
	require.Error(t, r.fleet.drainIn(t.Context(), clusters.Place{Name: "east"}))
	_, search, err := r.fleet.Drains.Settings(t.Context(), "east")
	require.NoError(t, err)
	assert.Equal(t, "it can't read the pods", search.Error)
	r.agent.Fail(nil)
	r.later()
	r.step()
	d := r.current()
	require.NoError(t, r.decide(d, annDrains, true))

	// Nobody knows whether the agent has it, so it gets the same one again.
	r.agent.Fail(context.DeadlineExceeded)
	require.Error(t, r.fleet.drainIn(t.Context(), clusters.Place{Name: "east", UID: "uid-east"}))
	assert.Equal(t, drains.Starting, r.current().State)
	assert.Equal(t, "the agent hasn't answered", r.current().Error)
	r.report()
	assert.Equal(t, drains.Starting, r.current().State)
	r.later()
	r.agent.Fail(&agents.RefusedError{Message: "the cluster has reached its number"})
	r.step()
	started := r.agent.Started()
	require.Len(t, started, 2)
	assert.Equal(t, started[0].GetDrain(), started[1].GetDrain())
	d = r.get(d.ID)
	assert.Equal(t, drains.ResultRefused, d.Result)
	assert.Equal(t, "the cluster has reached its number", d.Message)
}

func TestDrain_Stop(t *testing.T) {
	stop := func(r *drainRig, d *drains.Drain) error {
		return r.fleet.Drains.Stop(r.Context(), "east", d.ID, bobDrains, "not now")
	}
	for name, begin := range map[string]func(*drainRig, *drains.Drain){
		"a person":    func(r *drainRig, d *drains.Drain) { require.NoError(r, stop(r, d)); require.NoError(r, stop(r, d)) },
		"turned off":  func(r *drainRig, _ *drains.Drain) { r.save(drains.Off) },
		"only plans":  func(r *drainRig, _ *drains.Drain) { r.save(drains.DryRun) },
		"cluster":     func(r *drainRig, _ *drains.Drain) { r.brake("") },
		"a namespace": func(r *drainRig, _ *drains.Drain) { r.brake("shop") },
	} {
		t.Run(name, func(t *testing.T) {
			r := newDrainRig(t)
			d := r.running()
			r.step()
			assert.Empty(t, r.agent.Stopped())
			begin(r, d)
			r.step()
			stopped := r.agent.Stopped()
			require.Len(t, stopped, 1)
			assert.Equal(t, d.ID, stopped[0].GetDrain())
			assert.NotEmpty(t, stopped[0].GetMessage())
			r.step()
			assert.Empty(t, r.agent.Stopped())
			r.later()
			r.step()
			assert.Len(t, r.agent.Stopped(), 1, "until it says that it has ended")
			end := record(d, drain.Ended)
			end.Result, end.Reason = drain.RolledBack, drain.Stopped
			r.report(end.Proto())
			require.ErrorIs(t, stop(r, d), drains.ErrEnded)
			assert.Contains(t, r.events(), "drain.stop")
		})
	}

	t.Run("another namespace", func(t *testing.T) {
		r := newDrainRig(t)
		r.running()
		r.brake("bank")
		r.step()
		assert.Empty(t, r.agent.Stopped())
	})
	t.Run("before the agent has it", func(t *testing.T) {
		r := newDrainRig(t)
		d := r.running()
		r.exec("UPDATE node_drains SET state = 'starting', sent_at = now()")
		require.NoError(t, stop(r, d))
		r.agent.Fail(&agents.RefusedError{Message: "it doesn't know it"})
		r.step()
		assert.NotNil(t, r.current(), "it can be about to take it")
		r.later()
		r.step()
		assert.Equal(t, drain.NotStarted, r.get(d.ID).Result)
		assert.Empty(t, r.agent.Started())
	})
}

func (r *drainRig) brake(namespace string) {
	r.Helper()
	require.NoError(r, incluster.Set(r.Context(), r.db, incluster.Brake{Cluster: "east", Namespace: namespace, Level: incluster.Pause, By: bobDrains}))
}

func TestDrain_BrakeBeforeStart(t *testing.T) {
	r := newDrainRig(t)
	r.agent.Plan(planFor("a", "web"))
	r.save(drains.On)
	r.step()
	require.NoError(t, r.decide(r.current(), annDrains, true))
	r.brake("shop")
	r.step()
	assert.Empty(t, r.agent.Started())
	r.exec("UPDATE change_brakes SET brake = 'none'")
	r.step()
	assert.Len(t, r.agent.Started(), 1)
}

func TestDrain_NotReady(t *testing.T) {
	r := newDrainRig(t)
	d := r.running()
	end := record(d, drain.Ended)
	end.Result, end.Reason, end.Message = drain.RolledBack, drain.NotReady, "web didn't get ready"
	r.report(end.Proto())
	r.agent.Plan(planFor("b", "db"))
	r.later()
	r.step()
	assert.Empty(t, r.agent.Queries())
	settings, _, err := r.fleet.Drains.Settings(t.Context(), "east")
	require.NoError(t, err)
	hold, err := r.fleet.Drains.Held(t.Context(), "east", settings, nil)
	require.NoError(t, err)
	assert.Equal(t, drains.HoldNotReady, hold.Code)
	r.save(drains.On)
	r.step()
	assert.Equal(t, []string{"a"}, r.agent.Queries()[0].GetSkip())
	assert.Equal(t, "b", r.current().Node)
}

func TestDrain_AgentForgets(t *testing.T) {
	r := newDrainRig(t)
	d := r.running()
	stranger := *d
	stranger.ID = "of-another-server"
	r.report(record(&stranger, drain.Evicting).Proto())
	assert.Equal(t, drains.Running, r.current().State)
	r.later()
	r.report()
	assert.Equal(t, drains.ResultUnknown, r.get(d.ID).Result)
	r.exec("UPDATE node_drains SET ended_at = now() - interval '400 days'")
	require.NoError(t, r.fleet.Drains.Sweep(t.Context()))
	gone, err := r.fleet.Drains.Get(t.Context(), "east", d.ID)
	require.NoError(t, err)
	assert.Nil(t, gone)
}

// An agent that takes a drain over can have a clock that is behind.
func TestDrain_ClocksDiffer(t *testing.T) {
	r := newDrainRig(t)
	d := r.running()
	ahead := record(d, drain.Evicting)
	ahead.UpdatedAt = ahead.UpdatedAt.Add(3 * time.Minute)
	r.report(ahead.Proto())
	r.report(record(d, drain.RollingBack).Proto())
	assert.Equal(t, drain.Evicting, r.get(d.ID).Progress.Phase, "what is older doesn't count")
	end := record(d, drain.Ended)
	end.Result, end.Reason = drain.RolledBack, drain.Restarted
	r.report(end.Proto())
	assert.Equal(t, drains.Ended, r.get(d.ID).State)
}

// The agent is never asked for something else than what was approved.
func TestDrain_TimeoutsAreTheApprovedOnes(t *testing.T) {
	r := newDrainRig(t)
	r.agent.Plan(planFor("a", "web"))
	r.save(drains.On)
	r.step()
	approved := r.current().Approval.Content.Drain
	require.NoError(t, r.decide(r.current(), annDrains, true))
	r.agent.Fail(errors.New("no answer"))
	_ = r.fleet.drainIn(t.Context(), clusters.Place{Name: "east", UID: "uid-east"})
	require.Equal(t, drains.Starting, r.current().State)
	r.agent.Started()
	r.save(drains.On, func(s *drains.Settings) { s.ReadyTimeout, s.RemovalTimeout = 59*time.Minute, 2*time.Hour })
	r.agent.Fail(nil)
	r.later()
	r.step()
	sent := r.agent.Started()
	require.Len(t, sent, 1)
	assert.Equal(t, approved.ReadyTimeout, sent[0].GetReadyTimeout().AsDuration())
	assert.Equal(t, approved.RemovalTimeout, sent[0].GetRemovalTimeout().AsDuration())
}

// A node that is gone doesn't make up for pods that didn't get ready.
func TestDrain_RemovedWithPodsNotReady(t *testing.T) {
	r := newDrainRig(t)
	d := r.running()
	end := record(d, drain.Ended)
	end.Result, end.Reason, end.Message = drain.Removed, drain.NotReady, "late"
	r.report(end.Proto())
	r.agent.Plan(planFor("b", "api"))
	r.later()
	r.step()
	assert.Nil(t, r.current())
	hold, err := r.fleet.Drains.Held(t.Context(), "east", drains.Defaults(), nil)
	require.NoError(t, err)
	require.NotNil(t, hold)
	assert.Equal(t, drains.HoldNotReady, hold.Code)
}

const unblockManifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    metadata:
      annotations:
        karpenter.sh/do-not-disrupt: "true"
        team: example
    spec:
      containers:
        - name: app
`

const unblockBudget = `apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: api
spec:
  minAvailable: 2
`

func TestUnblockInGit(t *testing.T) {
	a := newAsking(t)
	a.git.SetFile("main", "east.yaml", unblockManifest)
	a.git.SetFile("main", "budgets/api.yaml", strings.Replace(unblockBudget, "  name: api\n", "  name: api\n  namespace: "+appNamespace+"\n", 1))
	a.git.SetFile("main", "elsewhere/api.yaml", unblockBudget)
	api := consolidation.Object{Group: "apps", Kind: "Deployment", Namespace: appNamespace, Name: "api"}
	budget := consolidation.Object{Group: "policy", Kind: "PodDisruptionBudget", Namespace: appNamespace, Name: "api"}
	other := consolidation.Object{Group: "apps", Kind: "Deployment", Namespace: appNamespace, Name: "other"}
	plan := &consolidation.DrainPlan{Node: "node-a", Blockers: []consolidation.DrainBlocker{
		{Code: consolidation.CodeDoNotDisrupt, Object: api, Workload: &api, Message: "It has the annotation.",
			Fix: &consolidation.Fix{Text: "Remove it.", Warning: "Pods can move.", Git: &consolidation.GitFix{Annotation: "karpenter.sh/do-not-disrupt"}}},
		{Code: consolidation.CodePDBNeverAllows, Object: budget, Workload: &api, Message: "It needs 2 healthy pods.",
			Fix: &consolidation.Fix{Text: "Set it.", Git: &consolidation.GitFix{OneAtATime: true}}},
		{Code: consolidation.CodeDoNotDisrupt, Object: other, Workload: &other, Message: "It has the annotation.",
			Fix: &consolidation.Fix{Text: "Remove it.", Git: &consolidation.GitFix{Annotation: "karpenter.sh/do-not-disrupt"}}},
		{Code: consolidation.CodeJob, Object: other, Workload: &other, Message: "A job."},
	}}
	answer, err := json.Marshal(consolidation.DrainAnswer{Blocked: []*consolidation.DrainPlan{plan}, Nodes: 1})
	require.NoError(t, err)
	_, err = a.db.Exec(t.Context(), `INSERT INTO drain_settings (cluster_id, mode, max_per_day, ready_timeout, removal_timeout, allow_self, set_by, settled_at, plan_at, planned_at, answer)
		SELECT id, 'dryRun', 1, '5m', '30m', false, '{}', now(), now(), now(), $1::jsonb FROM clusters WHERE name = 'east'`, string(answer))
	require.NoError(t, err)
	find := func(code consolidation.Code, o consolidation.Object) *Unblocking {
		t.Helper()
		b, err := a.server.Unblockable(t.Context(), "east", code, o)
		require.NoError(t, err)
		return b
	}
	assert.Nil(t, find(consolidation.CodeJob, other), "nothing in Git ends it")
	assert.Nil(t, find(consolidation.CodeDoNotDisrupt, budget))
	annotated := find(consolidation.CodeDoNotDisrupt, api)
	require.NotNil(t, annotated)

	pr, created, err := a.server.UnblockInGit(t.Context(), "east", annotated, "")
	require.NoError(t, err)
	assert.True(t, created)
	require.Len(t, a.git.PullRequests(), 1)
	assert.Contains(t, pr.Body, "Removes the annotation `karpenter.sh/do-not-disrupt`")
	assert.Contains(t, pr.Body, "It has the annotation.")
	assert.Contains(t, pr.Body, "Pods can move.")
	main, _ := a.git.File("main", "east.yaml")
	assert.Equal(t, unblockManifest, main, "the base branch stays as it is")
	again, created, err := a.server.UnblockInGit(t.Context(), "east", annotated, "")
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, pr.Number, again.Number)
	assert.Len(t, a.git.PullRequests(), 1)

	_, _, err = a.server.UnblockInGit(t.Context(), "east", find(consolidation.CodePDBNeverAllows, budget), "")
	assert.ErrorContains(t, err, "east.yaml: the file has no PodDisruptionBudget api")
	_, _, err = a.server.UnblockInGit(t.Context(), "east", find(consolidation.CodePDBNeverAllows, budget), "elsewhere/api.yaml")
	assert.ErrorContains(t, err, "doesn't say its namespace")
	_, created, err = a.server.UnblockInGit(t.Context(), "east", find(consolidation.CodePDBNeverAllows, budget), "budgets/api.yaml")
	require.NoError(t, err)
	assert.True(t, created)
	_, _, err = a.server.UnblockInGit(t.Context(), "east", find(consolidation.CodePDBNeverAllows, budget), "missing.yaml")
	require.NoError(t, err, "the open one is returned")

	var not *NotInGitError
	_, _, err = a.server.UnblockInGit(t.Context(), "east", find(consolidation.CodeDoNotDisrupt, other), "")
	assert.ErrorAs(t, err, &not)
	a.server.WriteToGit = false
	_, _, err = a.server.UnblockInGit(t.Context(), "east", annotated, "")
	assert.Error(t, err)
	assert.Zero(t, a.count("changes"), "it isn't a change of the resources")
}

func TestNextTo(t *testing.T) {
	assert.True(t, nextTo("east.yaml", "budget.yaml"))
	assert.False(t, nextTo("east.yaml", "other/budget.yaml"))
	assert.True(t, nextTo("shop/web.yaml", "shop/budget.yaml"))
	assert.True(t, nextTo("shop/values.yaml", "shop/templates/budget.yaml"))
	assert.False(t, nextTo("shop/web.yaml", "shop-two/budget.yaml"))
	assert.False(t, nextTo("shop/web.yaml", "budget.yaml"))
}

// TestDrain_DatabaseAway loses the database at every message of everything that a server does with a
// drain. What failed has changed nothing, so that it can be done again, and nothing happens twice.
func TestDrain_DatabaseAway(t *testing.T) {
	url := databasetest.URL(t)
	r := newDrainRigOn(t, databasetest.Connect(t, url))
	proxy := databasetest.NewProxy(t, url)
	lossy := New(Options{DB: databasetest.Connect(t, proxy.URL), Clusters: r.fleet.Clusters, Agents: r.agents, People: r.people, WriteToGit: true})
	always := func(what string, do func(ctx context.Context, f *Fleet) error) {
		t.Helper()
		for n := 1; n < 100; n++ {
			r.later()
			proxy.CutAt(n)
			err := do(t.Context(), lossy)
			cut := proxy.IsCut()
			proxy.Restore()
			if err == nil {
				require.Greater(t, n, 1, what)
				return
			}
			require.True(t, cut, "%s: %v", what, err)
		}
		require.Fail(t, what+" never works")
	}
	step := func(ctx context.Context, f *Fleet) error {
		return f.drainIn(ctx, clusters.Place{Name: "east", UID: "uid-east"})
	}
	until := func(what string, is func() bool) {
		t.Helper()
		for range 20 {
			if is() {
				return
			}
			always(what, step)
		}
		require.Fail(t, what)
	}
	save := func(mode drains.Mode) {
		t.Helper()
		always("saving the settings", func(ctx context.Context, f *Fleet) error {
			s := drains.Defaults()
			s.Mode = mode
			return f.Drains.Save(ctx, "east", s, annDrains)
		})
	}
	planned := func() bool { d := r.current(); return d != nil && d.State == drains.Planned }
	report := func(rec *drain.Record) {
		t.Helper()
		always("keeping a report", func(ctx context.Context, f *Fleet) error {
			return f.DB.InTx(ctx, func(tx pgx.Tx) error {
				var id int64
				if err := tx.QueryRow(ctx, "SELECT id FROM clusters WHERE name = 'east'").Scan(&id); err != nil {
					return err
				}
				return f.Drains.Report(ctx, tx, id, &agentv1.DrainReport{Drains: []*agentv1.Drain{rec.Proto()}})
			})
		})
	}
	decide := func(approve bool) {
		t.Helper()
		d := r.current()
		always("deciding", func(ctx context.Context, f *Fleet) error {
			return f.Drains.Decide(ctx, "east", approval.Decision{Change: d.ID, Digest: d.Approval.Digest, Approve: approve, Person: "usr_ann", Comment: "fine"})
		})
	}

	blocked := planFor("x", "db")
	blocked.Blockers = []consolidation.DrainBlocker{{Code: consolidation.CodeNoRoom, Message: "no room"}}
	r.agent.Plan(blocked)
	r.agent.Plan(planFor("a", "web"))
	save(drains.On)
	until("finding a node", planned)
	first := r.current()
	assert.Equal(t, "a", first.Node)

	r.agent.Plan(planFor("a", "web", "api"))
	until("making the plan again", func() bool { return len(r.current().Plan.Evict) == 2 })
	assert.Equal(t, first.ID, r.current().ID)
	decide(true)
	until("starting", func() bool { return r.current().State == drains.Running })
	started := r.agent.Started()
	require.NotEmpty(t, started)
	for _, m := range started {
		assert.Equal(t, []string{first.ID, r.get(first.ID).Plan.Digest()}, []string{m.GetDrain(), m.GetDigest()}, "it is the same order again")
	}
	report(record(first, drain.Evicting))
	always("stopping", func(ctx context.Context, f *Fleet) error {
		return f.Drains.Stop(ctx, "east", first.ID, bobDrains, "not now")
	})
	always("telling the agent", step)
	assert.NotEmpty(t, r.agent.Stopped())
	end := record(first, drain.Ended)
	end.Result, end.Reason = drain.RolledBack, drain.Stopped
	report(end)
	assert.Equal(t, drain.RolledBack, r.get(first.ID).Result)

	// Somebody asks for a node, decides against it, and then wants one that can't go.
	wanted := func(node string) {
		t.Helper()
		always("asking for a node", func(ctx context.Context, f *Fleet) error {
			return f.Drains.Request(ctx, "east", drains.Wanted{Node: node, By: bobDrains})
		})
	}
	wanted("a")
	until("planning for it", func() bool { return planned() && r.current().By != nil })
	decide(false)
	assert.Nil(t, r.current())
	wanted("x")
	until("planning for what can't go", func() bool {
		last, err := r.fleet.Drains.Last(t.Context(), "east", 1)
		require.NoError(t, err)
		return last[0].Result == drains.ResultBlocked
	})
	r.agent.Plan(planFor("b", "job"))
	until("finding another node", planned)
	second := r.current()
	wanted("a")
	until("making room", func() bool { return planned() && r.current().Node == "a" })
	assert.Equal(t, drains.ResultWithdrawn, r.get(second.ID).Result)
	r.exec("UPDATE approvals SET expires_at = now() - interval '1 minute' WHERE state = 'pending'")
	always("sweeping", func(ctx context.Context, f *Fleet) error { return f.Drains.Sweep(ctx) })
	assert.Nil(t, r.current())
	save(drains.Off)

	count := map[string]int{}
	for _, a := range r.events() {
		count[a]++
	}
	for _, a := range []string{"drain.starting", "drain.started", "drain.stop", "drain.ended", "approval.approve", "approval.reject"} {
		assert.Equal(t, 1, count[a], a)
	}
	assert.Equal(t, 3, count["drain.request"])
}

// What a node costs is in its plan, and the agent begins with the most expensive one.
func TestDrain_Prices(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", nil)
	agent, server := f.agents.Drain("east"), f.checker()
	server.Drains.People = approvers{"usr_ann": true}
	east.SendNodes(t, collecttest.KarpenterNodes(t, 3), collecttest.NodesAt)
	f.check(server)
	agent.Plan(planFor("node-1", "web"))
	s := drains.Defaults()
	s.Mode = drains.DryRun
	require.NoError(t, server.Drains.Save(t.Context(), "east", s, annDrains))
	require.NoError(t, server.drainIn(t.Context(), clusters.Place{Name: "east", UID: "uid-east"}))
	assert.ElementsMatch(t, []string{"node-0", "node-1", "node-2"}, agent.Queries()[0].GetNodes())
	d, err := server.Drains.Current(t.Context(), "east")
	require.NoError(t, err)
	require.NotNil(t, d.Price)
	assert.InDelta(t, 4*0.04*730, d.Price.PerMonth, 1e-6)
}

// The blockers of the report, which are there without any plan, can be fixed in Git too.
func TestUnblockable_Report(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", nil)
	server := f.checker()
	east.SendNodes(t, collecttest.KarpenterNodes(t, 3, 0), collecttest.NodesAt)
	f.check(server)
	b := f.consolidation(server, "east").Report.Blockers[0]
	got, err := server.Unblockable(t.Context(), "east", b.Code, b.Object)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "karpenter.sh/do-not-disrupt", got.Fix.Git.Annotation)
	require.Len(t, got.Workloads, 1)
	assert.Equal(t, "app-0", got.Workloads[0].Name)
	got, err = server.Unblockable(t.Context(), "west", b.Code, b.Object)
	require.NoError(t, err)
	assert.Nil(t, got, "another cluster")
}

// brokenGit fails at one of its calls.
type brokenGit struct {
	*fakegit.Provider
	at string
}

func (g brokenGit) fail(call string) error {
	if g.at == call {
		return errors.New("no " + call)
	}
	return nil
}

func (g brokenGit) FindOpenPullRequest(ctx context.Context, repository, head, base string) (*provider.PullRequest, error) {
	if err := g.fail("list"); err != nil {
		return nil, err
	}
	return g.Provider.FindOpenPullRequest(ctx, repository, head, base)
}

func (g brokenGit) GetBranchSHA(ctx context.Context, repository, branch string) (string, error) {
	if err := g.fail("branch"); err != nil {
		return "", err
	}
	return g.Provider.GetBranchSHA(ctx, repository, branch)
}

func (g brokenGit) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	if err := g.fail("file"); err != nil {
		return nil, err
	}
	return g.Provider.GetFileContent(ctx, repository, path, ref)
}

// CreatePullRequest can have another server be faster.
func (g brokenGit) CreatePullRequest(ctx context.Context, req provider.CreatePRRequest) (*provider.PullRequest, error) {
	pr, err := g.Provider.CreatePullRequest(ctx, req)
	if err == nil && g.at == "create" {
		return nil, provider.ErrAlreadyExists
	}
	return pr, err
}

func (g brokenGit) Commit(ctx context.Context, req provider.CommitRequest) (string, error) {
	if err := g.fail("commit"); err != nil {
		return "", err
	}
	return g.Provider.Commit(ctx, req)
}

func TestUnblockInGit_Refused(t *testing.T) {
	a := newAsking(t)
	a.git.SetFile("main", "east.yaml", unblockManifest)
	api := consolidation.Object{Group: "apps", Kind: "Deployment", Namespace: appNamespace, Name: "api"}
	b := &Unblocking{Code: consolidation.CodeNotSafeToEvict, Object: api, Workloads: []consolidation.Object{api}, Message: "why",
		Fix: consolidation.Fix{Git: &consolidation.GitFix{Annotation: "example.com/safe", Value: "true"}}}
	try := func(file string) (*provider.PullRequest, error) {
		pr, _, err := a.server.UnblockInGit(t.Context(), "east", b, file)
		return pr, err
	}
	var git *GitError
	for _, at := range []string{"list", "branch", "file", "commit"} {
		a.gitProvider = brokenGit{a.git, at}
		a.server = a.fixture.server(a.db)
		_, err := try("")
		require.ErrorAs(t, err, &git, at)
		assert.Empty(t, a.git.PullRequests())
	}
	a.gitProvider = brokenGit{a.git, "create"}
	a.server = a.fixture.server(a.db)
	pr, created, err := a.server.UnblockInGit(t.Context(), "east", b, "")
	require.NoError(t, err)
	require.NotNil(t, pr)
	assert.False(t, created, "it is the one of the other server")
	a.git.SetPRState(pr.Number, provider.StateClosed, false)
	a.gitProvider = a.git
	a.server = a.fixture.server(a.db)

	var not *NotInGitError
	refused := func(why string, file string, change func(*autoscalingv1alpha1.Tailoring)) {
		t.Helper()
		tl := written("api", "east.yaml")
		change(tl)
		a.east.Send(t, tl, deployment("api"), namespaceObject())
		_, err := try(file)
		require.ErrorAs(t, err, &not, why)
		assert.ErrorContains(t, err, why)
	}
	refused("is paused", "", func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Paused = true })
	refused("doesn't know where", "", func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.WriteBack.Repository = "" })
	refused("is made from values", "", func(tl *autoscalingv1alpha1.Tailoring) {
		tl.Spec.WriteBack.Type, tl.Spec.WriteBack.HelmValuePath = autoscalingv1alpha1.WriteBackTypeHelm, "resources"
	})
	refused("there is no such file", "missing.yaml", func(*autoscalingv1alpha1.Tailoring) {})
	assert.Len(t, a.git.PullRequests(), 1)
	_, _, err = a.server.UnblockInGit(t.Context(), "east", &Unblocking{Fix: b.Fix}, "")
	assert.ErrorAs(t, err, &not, "no workload")

	a.east.Send(t, written("api", "east.yaml"))
	_, err = try("")
	require.ErrorAs(t, err, &not)
	assert.ErrorContains(t, err, "doesn't see Deployment")
	a.east.Send(t, written("api", "east.yaml"), deployment("api"), namespaceObject())
	pr, err = try("")
	require.NoError(t, err)
	assert.Contains(t, pr.Body, "Sets the annotation `example.com/safe: \"true\"`")
	a.git.MergePR(pr.Number, time.Now(), "abc")
	a.git.SetFile("main", "east.yaml", strings.Replace(unblockManifest, "        team: example\n", "        team: example\n        example.com/safe: \"true\"\n", 1))
	_, err = try("")
	assert.ErrorContains(t, err, "in Git already")
}

func TestDrain_Settings(t *testing.T) {
	for field, change := range map[string]func(*drains.Settings){
		"mode":                  func(s *drains.Settings) { s.Mode = "maybe" },
		"maxNodesPerDay":        func(s *drains.Settings) { s.MaxPerDay = 0 },
		"readyTimeoutSeconds":   func(s *drains.Settings) { s.ReadyTimeout = time.Second },
		"removalTimeoutSeconds": func(s *drains.Settings) { s.RemovalTimeout = 1000 * time.Hour },
		"":                      func(*drains.Settings) {},
	} {
		s := drains.Defaults()
		change(&s)
		got, problem := s.Check()
		assert.Equal(t, field, got)
		assert.Equal(t, field == "", problem == "")
	}
}

// Nobody can approve a plan that waited for too long, even when nothing has ended it yet.
func TestDrain_DecidedTooLate(t *testing.T) {
	r := newDrainRig(t)
	r.save(drains.On)
	r.agent.Plan(planFor("a", "web"))
	r.step()
	d := r.current()
	require.NotNil(t, d)
	r.exec("UPDATE approvals SET expires_at = now() - interval '1 second'")
	require.ErrorIs(t, r.decide(d, annDrains, true), approval.ErrEnded)
	nobody := &drains.Store{DB: r.db}
	require.ErrorIs(t, nobody.Decide(t.Context(), "east", approval.Decision{Change: d.ID, Approve: true}), approval.ErrForbidden)
	r.later()
	r.step()
	assert.Empty(t, r.agent.Started())
	assert.NotEqual(t, drains.Running, r.get(d.ID).State)
}

// TestDrain_LateAnswers has answers of the agent that come when somebody has gone on already.
func TestDrain_LateAnswers(t *testing.T) {
	r := newDrainRig(t)
	store := r.fleet.Drains
	r.save(drains.On)
	r.agent.Plan(planFor("a", "web"))
	r.step()
	gone := r.current()
	require.NotNil(t, gone)
	require.NoError(t, store.Checked(t.Context(), gone, nil))
	assert.Equal(t, drains.ResultWithdrawn, r.get(gone.ID).Result)
	assert.Equal(t, "The node is gone", r.get(gone.ID).Message)
	require.NoError(t, store.Checked(t.Context(), gone, nil), "it has ended")

	r.later()
	r.step()
	d := r.current()
	require.NotNil(t, d)
	require.NoError(t, r.decide(d, annDrains, true))
	require.NoError(t, store.Checked(t.Context(), d, nil))
	assert.Equal(t, drains.Planned, r.current().State, "the agent compares an approved plan itself")
	r.exec("UPDATE drain_settings SET wanted_node = 'b', wanted_by = '{}'")
	other := planFor("b", "api")
	require.NoError(t, store.Answered(t.Context(), "east", drains.Wanted{Node: "b", By: bobDrains}, &other, nil))
	assert.Equal(t, d.ID, r.current().ID, "an approved plan makes no room")
	_, search, err := store.Settings(t.Context(), "east")
	require.NoError(t, err)
	assert.NotEmpty(t, search.Error)

	r.step()
	require.Equal(t, drains.Running, r.current().State)
	require.NoError(t, store.Started(t.Context(), d, "no"))
	assert.Equal(t, drains.Running, r.current().State, "it has begun")
	require.NoError(t, store.Stop(t.Context(), "east", d.ID, annDrains, ""))
	require.NoError(t, store.Stopped(t.Context(), d, "unknown"))
	assert.Equal(t, drains.Running, r.current().State, "the start can still be on its way")
	r.later()
	require.NoError(t, store.Stopped(t.Context(), d, "unknown"))
	assert.Equal(t, drains.ResultUnknown, r.get(d.ID).Result)

	// What keeps a node that somebody asked for can be fixed, also when it was never searched for.
	r.exec("UPDATE drain_settings SET wanted_node = 'b', wanted_by = '{}'")
	db := consolidation.Object{Group: "apps", Kind: "StatefulSet", Namespace: "shop", Name: "db"}
	other.Blockers = []consolidation.DrainBlocker{{Code: consolidation.CodeDoNotDisrupt, Object: db, Workload: &db, Message: "why",
		Fix: &consolidation.Fix{Git: &consolidation.GitFix{Annotation: "karpenter.sh/do-not-disrupt"}}}}
	require.NoError(t, store.Answered(t.Context(), "east", drains.Wanted{Node: "b", By: bobDrains}, &other, nil))
	assert.Nil(t, r.current())
	fix, err := r.fleet.Unblockable(t.Context(), "east", consolidation.CodeDoNotDisrupt, db)
	require.NoError(t, err)
	require.NotNil(t, fix)
	assert.Equal(t, []consolidation.Object{db}, fix.Workloads)
}
