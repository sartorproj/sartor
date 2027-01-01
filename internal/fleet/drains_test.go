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
	"github.com/sartorproj/sartor/internal/incluster"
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
	agent  *fleettest.Drainer
	people approvers
}

func newDrainRig(t *testing.T) *drainRig {
	t.Helper()
	db := databasetest.New(t)
	require.NoError(t, clusters.NewStore(db).Create(t.Context(), "east", annDrains))
	connected := fleettest.NewAgents()
	connected.Connect("east", "")
	r := &drainRig{T: t, db: db, agent: connected.Drain("east"), people: approvers{"usr_ann": true, "usr_bob": true}}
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
