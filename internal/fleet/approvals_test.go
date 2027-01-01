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
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

const (
	askFirst = `{"priority": 5, "guardrails": {"approval": {"required": true}}}`
	ann      = "usr_ann"
	bob      = "usr_bob"
)

// approving is a server with people who approve changes of the workload api in the cluster east.
type approving struct {
	*fixture
	people  *signin.Service
	git     *fakegit.Provider
	east    *fleettest.Cluster
	metrics *fleettest.Prometheus
	server  *Fleet
	later   atomic.Int64
}

func newApproving(t *testing.T, policy string) *approving {
	return newApprovingOf(t, policy, deployment("api"))
}

// newApprovingOf is newApproving with d as the workload api.
func newApprovingOf(t *testing.T, policy string, d *appsv1.Deployment) *approving {
	t.Helper()
	f := newFixture(t)
	a := &approving{fixture: f, git: f.git(), metrics: usage(0.1)}
	p := signintest.NewProvider(t, "main")
	settings := signintest.NewSettings(t, p)
	var err error
	a.people, err = signin.New(signin.Options{File: settings.File, Dir: settings.Dir, DB: f.db, Audit: audit.NewLog(f.db, "server", logr.Discard()), Log: logr.Discard()})
	require.NoError(t, err)
	for _, who := range []string{ann, bob} {
		f.exec(fmt.Sprintf("INSERT INTO users (id, provider, issuer, subject, name, groups) VALUES ('%s', 'main', '%s', '%[1]s', '%[1]s', '{shop}')", who, p.URL))
	}
	f.exec(`INSERT INTO access_rules (name, subject_type, subject_provider, subject_id, role, clusters, namespaces, created_by, updated_by, description)
		VALUES ('shop', 'group', 'main', 'shop', 'approver', '{east}', '{payments}', '{"kind": "system", "name": "test"}', '{"kind": "system", "name": "test"}', '')`)
	if policy != "" {
		f.policy("ask", policy)
	}
	a.east = f.cluster("east", a.metrics, written("api", "east.yaml"), d, namespaceObject())
	a.server = a.another()
	return a
}

// replaced replaces the policy that requires the approval.
func (a *approving) replaced(body string) {
	a.t.Helper()
	store := policies.NewStore(a.db)
	current, err := store.Get(a.t.Context(), access.Everything(), "ask")
	require.NoError(a.t, err)
	var c policies.Content
	require.NoError(a.t, json.Unmarshal([]byte(body), &c), body)
	_, _, err = store.Put(a.t.Context(), access.Everything(), "ask", policies.Condition{Revision: &current.Revision.Number}, c)
	require.NoError(a.t, err)
}

// another returns one more server for the same database.
func (a *approving) another() *Fleet {
	s := a.fixture.server(a.db)
	s.People, s.Now = a.people, func() time.Time { return time.Now().Add(time.Duration(a.later.Load())) }
	return s
}

// analyzeNow waits for an analysis that begins now.
func (a *approving) analyzeNow() *autoscalingv1alpha1.TailoringStatus {
	a.t.Helper()
	a.sync(a.server)
	a.later.Add(int64(7 * time.Hour)) // An analysis is only repeated after some time.
	before := time.Time{}
	if s := a.status(a.east, "api"); s != nil && s.LastAnalysis != nil {
		before = s.LastAnalysis.Timestamp.Time
	}
	a.exec("UPDATE jobs SET run_at = now() WHERE kind = 'analyze'")
	stop := a.analyze(a.server)
	defer stop()
	a.eventually(func() bool {
		s := a.status(a.east, "api")
		return s != nil && s.LastAnalysis != nil && s.LastAnalysis.Timestamp.After(before) &&
			a.count("jobs WHERE kind = 'analyze' AND leased_until IS NULL AND run_at > now()") == 1
	}, "no analysis")
	return a.status(a.east, "api")
}

// request returns the last request for a change.
func (a *approving) request() *approval.Request {
	a.t.Helper()
	ids := a.texts("SELECT change_id FROM approvals ORDER BY id DESC LIMIT 1")
	require.Len(a.t, ids, 1, "nobody was asked")
	found, err := approval.Of(a.t.Context(), a.db, ids)
	require.NoError(a.t, err)
	return found[ids[0]]
}

func (a *approving) pending() *approval.Request {
	a.t.Helper()
	a.analyzeNow()
	r := a.request()
	require.Equal(a.t, approval.Pending, r.State, r.Message)
	require.Zero(a.t, a.git.Commits())
	return r
}

func person(id string) actor.Actor { return actor.Actor{Kind: actor.Person, ID: id, Name: id} }

func (a *approving) decide(who string, r *approval.Request, approve bool) error {
	return approval.Decide(actor.Into(context.WithoutCancel(a.t.Context()), person(who)), a.db, a.people,
		approval.Decision{Change: r.ChangeID, Digest: r.Digest, Comment: "because", Approve: approve, Person: who})
}

func (a *approving) approved() *approval.Request {
	a.t.Helper()
	r := a.pending()
	require.NoError(a.t, a.decide(bob, r, true))
	return r
}

// inLanes runs fn once, and waits until all of it is done.
func inLanes(ctx context.Context, s *Fleet, fn func(context.Context, *lanes) error) error {
	l := newLanes(s.Log)
	err := fn(ctx, l)
	l.running.Wait()
	return errors.Join(append(slices.Collect(maps.Values(l.failed)), err)...)
}

// apply lets a server apply what is approved, however often it tried before.
func (a *approving) apply(servers ...*Fleet) {
	a.t.Helper()
	a.exec("UPDATE approvals SET try_at = now() WHERE state IN ('approved', 'used')")
	if servers == nil {
		servers = []*Fleet{a.server}
	}
	var running sync.WaitGroup
	for _, s := range servers {
		running.Go(func() { assert.NoError(a.t, inLanes(context.WithoutCancel(a.t.Context()), s, s.applyApproved)) })
	}
	running.Wait()
}

func (a *approving) events(action audit.Action) int {
	a.t.Helper()
	return a.count(fmt.Sprintf("audit_events WHERE action = '%s'", action))
}

func TestApproval(t *testing.T) {
	a := newApproving(t, askFirst)
	r := a.pending()
	assert.Equal(t, engine.ReasonWaitingForApproval, readyCondition(t, a.status(a.east, "api")).Reason)
	require.Len(t, a.proposals(), 1)
	assert.Equal(t, history.WaitApproval, a.proposals()[0].WaitingFor.Code)
	assert.Equal(t, r.ChangeID, a.proposals()[0].ID)
	assert.True(t, r.None(), "Sartor proposed it")
	assert.Equal(t, 24*time.Hour, r.ValidFor)
	assert.WithinDuration(t, time.Now().Add(7*24*time.Hour), r.ExpiresAt, time.Minute)
	assert.Equal(t, "ask", r.Content.Rules.Policies[0].Name)
	assert.Equal(t, "sartor", r.Content.Rules.Policies[0].UpdatedBy.Name)

	// The same values don't ask again.
	a.analyzeNow()
	assert.Equal(t, r.ID, a.request().ID)
	a.apply()
	assert.Zero(t, a.git.Commits())
	assert.Equal(t, 1, a.events(audit.ApprovalRequested))

	require.NoError(t, a.decide(bob, r, true))
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), a.request().ExpiresAt, time.Minute)
	a.apply()
	s := a.status(a.east, "api")
	require.Equal(t, 1, s.PRNumber)
	content, _ := a.git.File(s.BranchName, "east.yaml")
	assert.Contains(t, content, "cpu: 120m")
	assert.Equal(t, approval.Used, a.request().State)
	assert.Empty(t, a.proposals())
	opened := a.changes(history.Opened)
	require.Len(t, opened, 1)
	assert.Equal(t, r.ChangeID, opened[0].ID, "the page of the change stays where it is")
	assert.Equal(t, []string{bob}, a.texts("SELECT details->'approvedBy'->>'id' FROM audit_events WHERE details ? 'approvedBy'"))

	a.analyzeNow()
	a.apply()
	assert.Equal(t, 1, a.git.Commits())
	assert.Equal(t, 1, a.count("approvals"))
}

// TestApproval_NotRequired has nobody who has to approve, with the server that people can sign in to.
func TestApproval_NotRequired(t *testing.T) {
	for _, policy := range []string{
		"", `{"priority": 5, "guardrails": {"approval": {"required": false}}}`,
		`{"priority": 5, "scope": {"include": [{"clusters": ["west"]}]}, "guardrails": {"approval": {"required": true}}}`,
		`{"priority": 5, "enabled": false, "guardrails": {"approval": {"required": true}}}`,
	} {
		a := newApproving(t, policy)
		s := a.analyzeNow()
		assert.Equal(t, 1, s.PRNumber, policy)
		assert.Zero(t, a.count("approvals"), policy)
	}
}

// TestAttack_ApproveOwn has people who approve what they asked for, also in roundabout ways.
func TestAttack_ApproveOwn(t *testing.T) {
	key := func(createdBy actor.Actor) func(*approving) {
		return func(a *approving) {
			_, err := a.db.Exec(a.t.Context(), `INSERT INTO api_keys (id, name, role, secret_hash, created_by, expires_at)
				VALUES ('key1', 'ci', 'operator', decode(repeat('00', 32), 'hex'), $1, now() + interval '1 day')`, createdBy)
			require.NoError(a.t, err)
			a.ask(actor.Actor{Kind: actor.APIKey, ID: "key1", Name: "ci"})
		}
	}
	for name, tt := range map[string]struct {
		ask     func(*approving)
		unknown bool
		own     bool
	}{
		"asked in person":                 {ask: func(a *approving) { a.ask(person(ann)) }, own: true},
		"with their own key":              {ask: key(person(ann)), own: true},
		"with a key of an unknown person": {ask: key(actor.Actor{Kind: actor.System, Name: "command", Origin: "command"}), unknown: true},
		"with a key that is gone":         {ask: func(a *approving) { a.ask(actor.Actor{Kind: actor.APIKey, ID: "gone", Name: "ci"}) }, unknown: true},
		"with the recovery key":           {ask: func(a *approving) { a.ask(actor.Actor{Kind: actor.Recovery, Name: "recovery"}) }, unknown: true},
		"as the author of the override": {ask: func(a *approving) {
			a.overrideBy(ann)
			a.analyzeNow()
		}, own: true},
		"and somebody else asks too": {ask: func(a *approving) { a.ask(person(ann)); a.ask(person("usr_carol")) }, own: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			a.analyzeNow()
			tt.ask(a)
			r := a.request()
			require.Equal(t, approval.Pending, r.State)
			assert.False(t, r.None())
			assert.Equal(t, tt.unknown, r.Unknown)
			assert.Equal(t, tt.own, r.Include(ann))
			if !tt.own {
				// Nobody can tell, so everybody sees it, and it is in the audit log.
				require.NoError(t, a.decide(ann, r, true))
				assert.Equal(t, []string{"true"}, a.texts("SELECT details->>'requesterUnknown' FROM audit_events WHERE action = 'approval.approve'"))
				return
			}
			require.ErrorIs(t, a.decide(ann, r, true), approval.ErrOwn)
			a.apply()
			assert.Zero(t, a.git.Commits())
			require.NoError(t, a.decide(bob, r, true), "somebody else can")
			a.apply()
			assert.Equal(t, 1, a.git.Commits())
		})
	}
	t.Run("allowed by the policy", func(t *testing.T) {
		a := newApproving(t, `{"priority": 5, "guardrails": {"approval": {"required": true, "allowSelf": true}}}`)
		a.analyzeNow()
		a.ask(person(ann))
		require.NoError(t, a.decide(ann, a.request(), true))
	})
	t.Run("rejected by themselves", func(t *testing.T) {
		a := newApproving(t, askFirst)
		a.analyzeNow()
		a.ask(person(ann))
		require.NoError(t, a.decide(ann, a.request(), false))
	})
}

// ask applies the recommendation of the workload as somebody, as the MCP tool does.
func (a *approving) ask(who actor.Actor) {
	a.t.Helper()
	item := (&asking{fixture: a.fixture, server: a.server, git: a.git, east: a.east}).applyAs(who, true)
	require.Equal(a.t, service.ResultSkipped, item.Result, item.Message)
	require.Equal(a.t, "waitingForApproval", item.Reason, item.Message)
	require.Contains(a.t, item.Message, "approve")
}

func (a *approving) overrideBy(who string) {
	a.t.Helper()
	a.override(`{"settings": {"minChangePercent": 1}}`)
	_, err := a.db.Exec(a.t.Context(), "UPDATE workload_overrides SET updated_by = $1, revision = revision + 1", person(who))
	require.NoError(a.t, err)
}

// TestAttack_ApproveTwice uses one approval with two servers at the same moment, and once more.
func TestAttack_ApproveTwice(t *testing.T) {
	for range 5 {
		a := newApproving(t, askFirst)
		r := a.approved()
		require.ErrorIs(t, a.decide(ann, r, true), approval.ErrDecided)
		stop := a.analyze(a.another()) // An analysis at the same time too.
		a.exec("UPDATE jobs SET run_at = now()")
		a.apply(a.server, a.another(), a.server)
		a.eventually(func() bool { a.apply(); return a.request().State == approval.Used }, "it isn't applied")
		stop()
		a.eventually(func() bool { return a.count("changes") == 1 }, "it isn't in the history")
		assert.Equal(t, 1, a.git.Commits())
		assert.Len(t, a.git.PullRequests(), 1)
		assert.Equal(t, 1, a.count("approvals"))
		require.ErrorIs(t, a.decide(ann, r, true), approval.ErrDecided)

		// Values that come later need their own.
		a.later.Add(int64(30 * 24 * time.Hour))
		a.metrics.CPU = 0.15
		a.analyzeNow()
		a.apply()
		assert.Equal(t, 1, a.git.Commits())
		assert.Equal(t, approval.Pending, a.request().State)
	}
}

// TestApproval_TwoPeople has two people who decide at the same moment.
func TestApproval_TwoPeople(t *testing.T) {
	a := newApproving(t, askFirst)
	r := a.pending()
	errs := make([]error, 2)
	var running sync.WaitGroup
	for i, who := range []string{ann, bob} {
		running.Go(func() { errs[i] = a.decide(who, r, i == 0) })
	}
	running.Wait()
	if errs[0] == nil {
		errs[0], errs[1] = errs[1], errs[0]
	}
	require.ErrorIs(t, errs[0], approval.ErrDecided)
	require.NoError(t, errs[1])
	assert.Equal(t, 1, a.count("audit_events WHERE action IN ('approval.approve', 'approval.reject')"))
}

// TestAttack_ApproveOther changes what was shown, before and after somebody approves it.
func TestAttack_ApproveOther(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*approving)
		// atOnce is whether it counts before the next analysis.
		atOnce bool
	}{
		"the values": {change: func(a *approving) { a.metrics.CPU = 0.15 }},
		"the file": {change: func(a *approving) {
			a.git.SetFile("main", "other.yaml", manifest)
			a.east.Send(a.t, written("api", "other.yaml"), deployment("api"), namespaceObject())
		}},
		"the branch": {change: func(a *approving) {
			a.git.SetFile("release", "east.yaml", manifest)
			a.atelier.Spec.PRSettings.BaseBranch = "release"
			a.server = a.another()
		}},
		"the policy": {atOnce: true, change: func(a *approving) {
			a.replaced(`{"priority": 5, "settings": {"minChangePercent": 2}, "guardrails": {"approval": {"required": true}}}`)
		}},
		"another policy": {atOnce: true, change: func(a *approving) { a.policy("more", `{"priority": 1, "settings": {"minChangePercent": 2}}`) }},
		"an override":    {atOnce: true, change: func(a *approving) { a.override(`{"settings": {"minChangePercent": 2}}`) }},
	} {
		t.Run(name+", before", func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			r := a.pending()
			tt.change(a)
			if tt.atOnce {
				require.ErrorIs(t, a.decide(bob, r, true), approval.ErrDiffers)
			}
			a.analyzeNow()
			err := a.decide(bob, r, true)
			assert.True(t, errors.Is(err, approval.ErrDiffers) || errors.Is(err, approval.ErrEnded), err)
			now := a.request()
			assert.NotEqual(t, r.Digest, now.Digest)
			assert.Equal(t, approval.Pending, now.State)
			assert.Zero(t, a.git.Commits())
		})
		t.Run(name+", after", func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			r := a.approved()
			tt.change(a)
			a.analyzeNow()
			a.apply()
			assert.Zero(t, a.git.Commits())
			now := a.request()
			assert.NotEqual(t, r.ID, now.ID)
			assert.Equal(t, approval.Pending, now.State)
		})
		if tt.atOnce {
			t.Run(name+", without an analysis", func(t *testing.T) {
				t.Parallel()
				a := newApproving(t, askFirst)
				a.approved()
				tt.change(a)
				a.apply()
				assert.Zero(t, a.git.Commits())
			})
		}
	}
	t.Run("the digest of another change", func(t *testing.T) {
		a := newApproving(t, askFirst)
		r := *a.pending()
		r.Digest = "sha256:" + strings.Repeat("0", 64)
		require.ErrorIs(t, a.decide(bob, &r, true), approval.ErrDiffers)
		r.ChangeID = "chg_other"
		require.ErrorIs(t, a.decide(bob, &r, true), approval.ErrEnded)
	})
	t.Run("the way of applying", func(t *testing.T) {
		a := newApproving(t, askFirst)
		r := a.approved()
		require.Equal(t, approval.WithPullRequest, r.Content.ApplyWith)
		other := r.Content
		other.ApplyWith = "other"
		digest, err := other.Digest()
		require.NoError(t, err)
		assert.NotEqual(t, r.Digest, digest)
		assert.False(t, other.SamePlace(r.Content))
		a.exec(`UPDATE approvals SET content = jsonb_set(content, '{applyWith}', '"other"')`)
		a.apply()
		assert.Zero(t, a.git.Commits())
	})
	t.Run("the stored values", func(t *testing.T) {
		a := newApproving(t, askFirst)
		a.approved()
		a.exec(`UPDATE approvals SET content = replace(content::text, '120m', '121m')::jsonb`)
		a.apply()
		assert.Zero(t, a.git.Commits())
		assert.NotEqual(t, approval.Used, a.request().State)
	})
}

// TestAttack_ApproverRemoved takes the right away from whoever approved a change.
func TestAttack_ApproverRemoved(t *testing.T) {
	for name, removal := range map[string]string{
		"left the group":   "UPDATE users SET groups = '{}' WHERE id = 'usr_bob'",
		"weaker role":      "UPDATE access_rules SET role = 'operator'",
		"other places":     "UPDATE access_rules SET namespaces = '{other}'",
		"no rule any more": "DELETE FROM access_rules",
		"removed":          "DELETE FROM users WHERE id = 'usr_bob'",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			r := a.approved()
			a.exec(removal)
			a.apply()
			assert.Zero(t, a.git.Commits())
			now := a.request()
			assert.NotEqual(t, r.ID, now.ID, "somebody is asked again")
			assert.Equal(t, approval.Pending, now.State)
			assert.Equal(t, 1, a.events(audit.ApprovalEnded))
			require.ErrorIs(t, a.decide(bob, now, true), approval.ErrForbidden)
		})
	}
}

// TestAttack_ApprovalTurnedOff tries to get around the approval with weaker settings.
func TestAttack_ApprovalTurnedOff(t *testing.T) {
	const (
		off  = `{"priority": %d, "guardrails": {"approval": {"required": false}}}`
		weak = `{"priority": %d, "guardrails": {"approval": {"required": true, "allowSelf": true, "expiresAfter": "168h"}}}`
	)
	for name, change := range map[string]func(*approving){
		"a policy with a lower priority":  func(a *approving) { a.policy("low", fmt.Sprintf(off, 1)) },
		"a policy with a higher priority": func(a *approving) { a.policy("high", fmt.Sprintf(off, 99)) },
		"a weaker rule before it":         func(a *approving) { a.policy("high", fmt.Sprintf(weak, 99)) },
		"a weaker rule after it":          func(a *approving) { a.policy("low", fmt.Sprintf(weak, 1)) },
		"an override":                     func(a *approving) { a.override(`{"settings": {"minChangePercent": 1}}`) },
		"the Tailoring": func(a *approving) {
			tl := written("api", "east.yaml")
			tl.Annotations = map[string]string{"autoscaling.sartorproj.io/approval": "false"}
			a.east.Send(a.t, tl, deployment("api"), namespaceObject())
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			change(a)
			r := a.pending()
			assert.False(t, r.AllowSelf)
			assert.Equal(t, 24*time.Hour, r.ValidFor)
		})
	}
}

// TestAttack_ApprovalSignInOff turns sign-in off while changes wait.
func TestAttack_ApprovalSignInOff(t *testing.T) {
	for _, people := range []approval.People{nil, (*signin.Service)(nil)} {
		for _, approve := range []bool{false, true} {
			t.Run(fmt.Sprintf("%T, approved %t", people, approve), func(t *testing.T) {
				t.Parallel()
				a := newApproving(t, askFirst)
				r := a.pending()
				if approve {
					require.NoError(t, a.decide(bob, r, true))
				}
				a.server.People = people
				a.apply()
				s := a.analyzeNow()
				a.apply()
				assert.Zero(t, a.git.Commits())
				assert.Equal(t, engine.ReasonSignInRequired, readyCondition(t, s).Reason)
				require.Len(t, a.proposals(), 1)
				assert.Equal(t, history.WaitSignIn, a.proposals()[0].WaitingFor.Code)
			})
		}
	}
}

// TestAttack_ApprovalRestored has approvals from before a backup was restored, or before all
// sessions were ended for another reason. Nobody has a session in this test.
func TestAttack_ApprovalRestored(t *testing.T) {
	ways := map[string]func(*approving){
		"end-all": func(a *approving) {
			_, _, err := signin.EndAll(a.t.Context(), a.db, actor.Actor{Kind: actor.System, Name: "server sessions", Origin: actor.OriginCommand}, false)
			require.NoError(a.t, err)
		},
		"noticed by an agent": func(a *approving) {
			require.NoError(a.t, a.db.InTx(a.t.Context(), func(tx pgx.Tx) error {
				ended, err := signin.EndRestored(a.t.Context(), tx, "east", time.Now())
				assert.True(a.t, ended)
				return err
			}))
		},
	}
	for name, end := range ways {
		for _, sweep := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, sweep %t", name, sweep), func(t *testing.T) {
				a := newApproving(t, askFirst)
				a.approved()
				end(a)
				if sweep {
					require.NoError(t, approval.Sweep(t.Context(), a.db))
					assert.Equal(t, approval.Ended, a.request().State)
					assert.Empty(t, a.proposals())
				}
				a.apply()
				assert.Zero(t, a.git.Commits())
				a.analyzeNow()
				r := a.request()
				assert.Equal(t, approval.Pending, r.State)
				require.NoError(t, a.decide(bob, r, true))
				a.apply()
				assert.Equal(t, 1, a.git.Commits(), "a new approval counts")
			})
		}
	}
}

func TestApproval_Expires(t *testing.T) {
	a := newApproving(t, askFirst)
	r := a.pending()
	a.exec("UPDATE approvals SET expires_at = now()")
	require.ErrorIs(t, a.decide(bob, r, true), approval.ErrEnded)
	require.NoError(t, approval.Sweep(t.Context(), a.db))
	assert.Equal(t, approval.Expired, a.request().State)
	assert.Len(t, a.changes(history.Withdrawn), 1)

	a.analyzeNow()
	r = a.request()
	require.NoError(t, a.decide(bob, r, true))
	a.exec("UPDATE approvals SET expires_at = now() WHERE state = 'approved'")
	a.analyzeNow()
	a.apply()
	assert.Zero(t, a.git.Commits())
	assert.Equal(t, approval.Pending, a.request().State)
	assert.NotEqual(t, r.ID, a.request().ID)
}

// TestApproval_ClusterAway has an approval that nobody can use, because the agent is away.
func TestApproval_ClusterAway(t *testing.T) {
	a := newApproving(t, askFirst)
	a.approved()
	a.agents.Disconnect("east")
	a.east.Set(t, "closed_at = now()")
	a.apply()
	assert.Zero(t, a.git.Commits())
	assert.Equal(t, approval.Approved, a.request().State)
	a.exec("UPDATE approvals SET expires_at = now()")
	require.NoError(t, approval.Sweep(t.Context(), a.db))
	assert.Equal(t, approval.Expired, a.request().State)
	assert.Len(t, a.changes(history.Withdrawn), 1)
	a.apply()
	assert.Zero(t, a.git.Commits())
}

func TestApproval_Rejected(t *testing.T) {
	a := newApproving(t, askFirst)
	r := a.pending()
	require.NoError(t, a.decide(bob, r, false))
	rejected := a.changes(history.Rejected)
	require.Len(t, rejected, 1)
	assert.Equal(t, r.ChangeID, rejected[0].ID)
	require.ErrorIs(t, a.decide(ann, r, true), approval.ErrDecided)

	s := a.analyzeNow()
	assert.Equal(t, engine.ReasonRejected, readyCondition(t, s).Reason)
	assert.Contains(t, readyCondition(t, s).Message, "because")
	assert.Equal(t, 1, a.count("approvals"), "nobody is asked about the same values")
	assert.Zero(t, a.git.Commits())

	a.metrics.CPU = 0.15
	a.analyzeNow()
	assert.Equal(t, approval.Pending, a.request().State, "other values are another question")
	a.exec("UPDATE approvals SET decided_at = now() - interval '60 days' WHERE state = 'rejected'")
	a.metrics.CPU = 0.1
	a.analyzeNow()
	assert.Equal(t, approval.Pending, a.request().State)
	assert.Equal(t, r.Content.Updates, a.request().Content.Updates)
}

// TestApproval_NoEvent has a database that can't keep events.
func TestApproval_NoEvent(t *testing.T) {
	a := newApproving(t, askFirst)
	r := a.pending()
	for _, approve := range []bool{true, false} {
		a.failing("INSERT", "audit_events", func() { require.Error(t, a.decide(bob, r, approve)) })
		assert.Equal(t, approval.Pending, a.request().State)
		assert.Len(t, a.proposals(), 1)
	}
	require.NoError(t, a.decide(bob, r, true))
	a.failing("INSERT", "audit_events", func() { a.apply() })
	assert.Zero(t, a.git.Commits())
	a.apply()
	assert.Equal(t, 1, a.git.Commits())
}

// TestApproval_DatabaseAway loses the database at every message while something approved is applied.
func TestApproval_DatabaseAway(t *testing.T) {
	for n := 1; n <= 60; n += 3 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			a.approved()
			proxy := databasetest.NewProxy(t, a.url)
			s := a.fixture.server(databasetest.Connect(t, proxy.URL))
			s.People = a.people
			proxy.CutAt(n)
			time.AfterFunc(300*time.Millisecond, proxy.Restore)
			_ = inLanes(t.Context(), s, s.applyApproved)
			a.eventually(func() bool {
				a.exec("UPDATE jobs SET leased_until = NULL, run_at = now() WHERE leased_until IS NOT NULL")
				a.exec("UPDATE approvals SET try_at = now()")
				_ = inLanes(t.Context(), a.server, a.server.applyApproved)
				if a.request().State == approval.Used && a.count("changes") == 0 {
					a.analyzeNow() // It finds out what became of the write.
				}
				return a.count("changes") == 1
			}, "it isn't applied")
			assert.Len(t, a.git.PullRequests(), 1)
			assert.Equal(t, 1, a.git.Commits())
			assert.Equal(t, 1, a.count("approvals"))
		})
	}
}

// uncloseable is a Git provider that doesn't close pull requests.
type uncloseable struct{ *fakegit.Provider }

func (uncloseable) ClosePullRequest(context.Context, string, int, string) (*provider.PullRequest, error) {
	return nil, errors.New("not allowed to close it")
}

// TestApproval_TooLow has an open pull request whose values turn out to be too low.
func TestApproval_TooLow(t *testing.T) {
	for _, closes := range []bool{true, false} {
		t.Run(fmt.Sprintf("closes %t", closes), func(t *testing.T) {
			a := newApproving(t, askFirst)
			a.approved()
			a.apply()
			require.Equal(t, 1, a.git.Commits())
			if !closes {
				a.gitProvider = uncloseable{a.git}
				a.server = a.another()
			}
			a.metrics.CPU = 0.15
			a.later.Add(int64(30 * 24 * time.Hour))
			s := a.analyzeNow()
			assert.Equal(t, 1, a.git.Commits(), "no values are written")
			r := a.request()
			require.Equal(t, approval.Pending, r.State)
			pr := a.git.PullRequests()[0]
			if closes {
				assert.Equal(t, provider.StateClosed, pr.State)
				require.Len(t, a.git.Comments(1), 1)
				assert.Contains(t, a.git.Comments(1)[0], "approv")
				assert.Equal(t, autoscalingv1alpha1.PRStateClosed, s.PRState)
			} else {
				assert.Equal(t, provider.StateOpen, pr.State)
				assert.Contains(t, pr.Body, "too low")
				assert.Contains(t, readyCondition(t, s).Message, "could not")
			}
			a.analyzeNow()
			assert.Equal(t, r.ID, a.request().ID)

			require.NoError(t, a.decide(bob, a.request(), true))
			a.apply()
			assert.Equal(t, approval.Used, a.request().State)
			assert.Equal(t, 2, a.git.Commits())
			var open []provider.PullRequest
			for _, pr := range a.git.PullRequests() {
				if pr.State == provider.StateOpen {
					open = append(open, pr)
				}
			}
			require.Len(t, open, 1)
			content, _ := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
			assert.Contains(t, content, "cpu: 180m")
			assert.NotContains(t, open[0].Body, "too low")
		})
	}
}

// TestApproval_TooLowDuringCooldown has a workload that needs more than its open pull request
// sets, without having run short. Closing the pull request doesn't wait for the cooldown.
func TestApproval_TooLowDuringCooldown(t *testing.T) {
	for _, closes := range []bool{true, false} {
		t.Run(fmt.Sprintf("closes %t", closes), func(t *testing.T) {
			a := newApproving(t, askFirst)
			a.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration("168h"))
			if !closes {
				a.gitProvider = uncloseable{a.git}
			}
			a.server = a.another()
			a.approved()
			a.apply()
			require.Equal(t, 1, a.git.Commits())
			first := a.request()
			warning := func() string {
				return service.PullRequestOf(&autoscalingv1alpha1.Tailoring{Status: *a.status(a.east, "api")}).Warning
			}

			a.metrics.CPU = 0.105
			a.analyzeNow()
			assert.Equal(t, provider.StateOpen, a.git.PullRequests()[0].State, "it is only a little too low")
			assert.Equal(t, first.ID, a.request().ID)
			assert.Empty(t, warning())

			a.metrics.CPU = 0.15
			s := a.analyzeNow()
			assert.Equal(t, 1, a.git.Commits(), "no values are written")
			r := a.request()
			require.NotEqual(t, first.ID, r.ID)
			require.Equal(t, approval.Pending, r.State)
			pr := a.git.PullRequests()[0]
			if closes {
				assert.Equal(t, provider.StateClosed, pr.State)
				require.Len(t, a.git.Comments(1), 1)
				assert.Contains(t, a.git.Comments(1)[0], "the cpu request of container app is 120m and should be 180m")
				assert.Empty(t, warning())
			} else {
				assert.Equal(t, provider.StateOpen, pr.State)
				assert.Contains(t, pr.Body, "Don't merge")
				assert.Contains(t, readyCondition(t, s).Message, "could not be closed")
				assert.Contains(t, warning(), "could not be closed")
			}
			a.analyzeNow()
			assert.Equal(t, r.ID, a.request().ID)

			require.NoError(t, a.decide(bob, a.request(), true))
			a.apply()
			assert.Equal(t, approval.Used, a.request().State)
			assert.Equal(t, 2, a.git.Commits())
			content, _ := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
			assert.Contains(t, content, "cpu: 180m")
			assert.Empty(t, warning())
		})
	}
}

// TestApproval_RulesInForce has a policy that changes while nobody is analyzing.
func TestApproval_RulesInForce(t *testing.T) {
	a := newApproving(t, askFirst)
	r := a.pending()
	require.NoError(t, a.server.renewRequests(t.Context()))
	assert.Zero(t, a.count("jobs WHERE kind = 'analyze' AND run_at <= now()"))
	a.replaced(`{"priority": 6, "guardrails": {"approval": {"required": true}}}`)
	require.NoError(t, a.server.renewRequests(t.Context()))
	assert.Equal(t, 1, a.count("jobs WHERE kind = 'analyze' AND run_at <= now()"))
	a.analyzeNow()
	assert.NotEqual(t, r.ID, a.request().ID)

	// Without the policy, the change is written as if it had never been there.
	a.exec("DELETE FROM policies")
	a.analyzeNow()
	assert.Equal(t, 1, a.git.Commits())
	assert.Equal(t, approval.Ended, a.request().State)
}

// unreliable is a Git provider that fails to write while fail is set.
type unreliable struct {
	*fakegit.Provider
	fail atomic.Bool
}

func (u *unreliable) Commit(ctx context.Context, r provider.CommitRequest) (string, error) {
	if u.fail.Load() {
		return "", errors.New("502 bad gateway")
	}
	return u.Provider.Commit(ctx, r)
}

// closedLow has a request for higher values, for which an open pull request was closed long
// before its cooldown is over.
func closedLow(t *testing.T) (*approving, *unreliable) {
	t.Helper()
	a := newApproving(t, askFirst)
	git := &unreliable{Provider: a.git}
	a.gitProvider = git
	a.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration("168h"))
	a.server = a.another()
	a.approved()
	a.apply()
	require.Equal(t, 1, a.git.Commits())
	a.metrics.CPU = 0.15
	a.analyzeNow()
	require.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
	require.Equal(t, approval.Pending, a.request().State)
	return a, git
}

// raised approves the pending request and expects that this cpu request gets to Git.
func (a *approving) raised(cpu string) {
	a.t.Helper()
	r := a.request()
	require.Equal(a.t, approval.Pending, r.State, r.Message)
	require.NoError(a.t, a.decide(bob, r, true))
	a.apply()
	a.inGit(cpu)
}

func (a *approving) inGit(cpu string) {
	a.t.Helper()
	s := a.status(a.east, "api")
	require.Equal(a.t, autoscalingv1alpha1.PRStateOpen, s.PRState)
	content, _ := a.git.File(s.BranchName, "east.yaml")
	assert.Contains(a.t, content, "cpu: "+cpu)
	assert.Equal(a.t, approval.Used, a.request().State)
}

// TestApproval_RaiseStays has a raise whose open pull request was closed during the cooldown.
// Whatever ends the request, Sartor asks again at once.
func TestApproval_RaiseStays(t *testing.T) {
	expire := func(a *approving) {
		a.exec("UPDATE approvals SET expires_at = now() WHERE state IN ('pending', 'approved')")
		require.NoError(a.t, approval.Sweep(a.t.Context(), a.db))
		require.Equal(a.t, approval.Expired, a.request().State)
	}
	for name, end := range map[string]func(*approving){
		"another policy": func(a *approving) {
			a.policy("other", `{"priority": 1, "description": "unrelated", "settings": {"analysisWindow": "14d"}}`)
			require.NoError(a.t, a.server.renewRequests(a.t.Context()))
		},
		"an override":         func(a *approving) { a.override(`{"settings": {"minChangePercent": 1}}`) },
		"the request expires": expire,
		"the approval expires": func(a *approving) {
			require.NoError(a.t, a.decide(bob, a.request(), true))
			expire(a)
		},
		"all sessions end": func(a *approving) {
			require.NoError(a.t, a.decide(bob, a.request(), true))
			_, _, err := signin.EndAll(a.t.Context(), a.db, actor.Actor{Kind: actor.System, Name: "server sessions", Origin: actor.OriginCommand}, true)
			require.NoError(a.t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, _ := closedLow(t)
			first := a.request().ID
			end(a)
			a.analyzeNow()
			assert.NotEqual(t, first, a.request().ID)
			a.analyzeNow()
			a.raised("180m")
			assert.Equal(t, 2, a.git.Commits())
		})
	}
	t.Run("it needs even more", func(t *testing.T) {
		t.Parallel()
		a, _ := closedLow(t)
		a.metrics.CPU = 0.6
		a.analyzeNow()
		a.raised("300m") // One change doesn't raise it by more.
	})
	t.Run("the server was killed after closing", func(t *testing.T) {
		t.Parallel()
		a := newApproving(t, askFirst)
		a.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration("168h"))
		var saved []string
		a.gitProvider = watching{a.git, func() {
			saved = a.texts("SELECT COALESCE(status->>'lastPRUpdateTime', 'none') FROM tailoring_status")
			assert.Equal(t, approval.Pending, a.request().State, "what is asked for is kept before")
		}}
		a.server = a.another()
		a.approved()
		a.apply()
		a.metrics.CPU = 0.15
		a.analyzeNow()
		assert.Equal(t, []string{"none"}, saved)
	})
}

// watching calls closing before it closes a pull request.
type watching struct {
	*fakegit.Provider
	closing func()
}

func (w watching) ClosePullRequest(ctx context.Context, repo string, number int, comment string) (*provider.PullRequest, error) {
	w.closing()
	return w.Provider.ClosePullRequest(ctx, repo, number, comment)
}

// TestApproval_GitFails has a write that fails after its approval was used.
func TestApproval_GitFails(t *testing.T) {
	for _, analysis := range []bool{false, true} {
		again := func(a *approving) {
			if analysis {
				a.analyzeNow()
			} else {
				a.apply()
			}
		}
		t.Run(fmt.Sprintf("raise, by an analysis %t", analysis), func(t *testing.T) {
			t.Parallel()
			a, git := closedLow(t)
			git.fail.Store(true)
			require.NoError(t, a.decide(bob, a.request(), true))
			a.apply()
			require.Equal(t, approval.Used, a.request().State)
			again(a)
			assert.Equal(t, 1, a.git.Commits())
			git.fail.Store(false)
			again(a)
			assert.Equal(t, 2, a.git.Commits())
			a.inGit("180m")
			a.analyzeNow()
			a.apply()
			assert.Equal(t, 2, a.git.Commits(), "it is only written once")
			assert.Equal(t, 2, a.count("approvals"), "nobody is asked again")
		})
		t.Run(fmt.Sprintf("first, by an analysis %t", analysis), func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			git := &unreliable{Provider: a.git}
			git.fail.Store(true)
			a.gitProvider = git
			a.server = a.another()
			a.approved()
			a.apply()
			git.fail.Store(false)
			again(a)
			assert.Equal(t, 1, a.git.Commits())
			a.inGit("120m")
			assert.Equal(t, 1, a.count("approvals"))
		})
	}
	t.Run("until the approval would have expired", func(t *testing.T) {
		t.Parallel()
		a := newApproving(t, askFirst)
		git := &unreliable{Provider: a.git}
		git.fail.Store(true)
		a.gitProvider = git
		a.server = a.another()
		a.approved()
		a.apply()
		git.fail.Store(false)
		a.exec("UPDATE approvals SET expires_at = now()")
		a.apply()
		assert.Zero(t, a.git.Commits())
	})
}

// TestApproval_NotRequiredTooLow has nobody who has to approve higher values, so an open pull
// request gets them during the cooldown.
func TestApproval_NotRequiredTooLow(t *testing.T) {
	a := newApproving(t, "")
	a.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration("168h"))
	a.server = a.another()
	a.analyzeNow()
	a.metrics.CPU = 0.15
	s := a.analyzeNow()
	assert.Equal(t, 2, a.git.Commits())
	assert.Equal(t, provider.StateOpen, a.git.PullRequests()[0].State)
	content, _ := a.git.File(s.BranchName, "east.yaml")
	assert.Contains(t, content, "cpu: 180m")
	assert.Zero(t, a.count("approvals"))
}

// unwritable doesn't change pull requests either while fail is set.
type unwritable struct {
	uncloseable
	fail *atomic.Bool
}

func (u unwritable) UpdatePullRequest(ctx context.Context, repo string, number int, title, body string) (*provider.PullRequest, error) {
	if u.fail.Load() {
		return nil, errors.New("502 bad gateway")
	}
	return u.uncloseable.UpdatePullRequest(ctx, repo, number, title, body)
}

// TestApproval_WarningWithdrawn has a pull request that could not be closed, and whose values are
// enough again.
func TestApproval_WarningWithdrawn(t *testing.T) {
	a := newApproving(t, askFirst)
	fail := &atomic.Bool{}
	a.gitProvider = unwritable{uncloseable{a.git}, fail}
	a.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration("168h"))
	a.server = a.another()
	a.approved()
	a.apply()
	body := a.git.PullRequests()[0].Body
	warning := func() string {
		return service.PullRequestOf(&autoscalingv1alpha1.Tailoring{Status: *a.status(a.east, "api")}).Warning
	}
	a.metrics.CPU = 0.15
	a.analyzeNow()
	require.Contains(t, a.git.PullRequests()[0].Body, "Don't merge")
	require.Contains(t, warning(), "Don't merge")
	require.Equal(t, approval.Pending, a.request().State)

	a.metrics.CPU = 0.1
	fail.Store(true)
	a.analyzeNow()
	assert.Contains(t, a.git.PullRequests()[0].Body, "Don't merge")
	assert.Contains(t, warning(), "could not be changed")

	fail.Store(false)
	a.analyzeNow()
	assert.Equal(t, body, a.git.PullRequests()[0].Body)
	assert.Empty(t, warning())
	assert.Equal(t, approval.Ended, a.request().State, "there is nothing to raise any more")
	assert.Equal(t, 1, a.git.Commits())
}

// policyBy saves a policy as somebody.
func (a *approving) policyBy(who actor.Actor, name, body string) {
	a.t.Helper()
	store, ctx := policies.NewStore(a.db), actor.Into(a.t.Context(), who)
	var c policies.Content
	require.NoError(a.t, json.Unmarshal([]byte(body), &c), body)
	var condition policies.Condition
	if current, err := store.Get(ctx, access.Everything(), name); err == nil {
		condition.Revision = &current.Revision.Number
	}
	_, _, err := store.Put(ctx, access.Everything(), name, condition, c)
	require.NoError(a.t, err)
}

// TestAttack_ApproveOwnRules has people who approve what comes of a policy or an override that
// they changed.
func TestAttack_ApproveOwnRules(t *testing.T) {
	const (
		more  = `{"priority": 1, "scope": {"include": [{"clusters": ["east"]}]}, "guardrails": {"minCPU": "4"}}`
		other = `{"priority": 1, "scope": {"include": [{"clusters": ["west"]}]}, "guardrails": {"minCPU": "4"}}`
		off   = `{"priority": 1, "enabled": false, "guardrails": {"minCPU": "4"}}`
	)
	workload := policies.Workload{Cluster: "east", Namespace: appNamespace, Group: groupApps, Kind: "Deployment", Name: "api"}
	carol := person("usr_carol")
	remove := func(a *approving, who actor.Actor, name string) {
		require.NoError(a.t, policies.NewStore(a.db).Delete(actor.Into(a.t.Context(), who), access.Everything(), name, nil))
	}
	command := actor.Actor{Kind: actor.System, Name: "command", Origin: actor.OriginCommand}
	for name, tt := range map[string]struct {
		change  func(*approving)
		own     bool
		unknown bool
		// rules is how many changes of rules are shown.
		rules int
	}{
		"their policy": {change: func(a *approving) { a.policyBy(person(ann), "mine", more) }, own: true, rules: 1},
		"somebody else changed it later": {change: func(a *approving) {
			a.policyBy(person(ann), "mine", more)
			a.policyBy(carol, "mine", strings.Replace(more, `"4"`, `"3"`, 1))
		}, own: true, rules: 2},
		"an old edit that somebody else touched": {change: func(a *approving) {
			a.policyBy(person(ann), "mine", more)
			a.exec("UPDATE policies SET updated_at = updated_at - interval '31 days' WHERE name = 'mine'")
			a.policyBy(carol, "mine", strings.Replace(more, `"priority": 1`, `"priority": 1, "description": "note"`, 1))
		}, own: true, rules: 2},
		"they deleted the one of somebody":  {change: func(a *approving) { a.policyBy(carol, "mine", more); remove(a, person(ann), "mine") }, own: true, rules: 2},
		"theirs was deleted":                {change: func(a *approving) { a.policyBy(person(ann), "mine", more); remove(a, carol, "mine") }, own: true, rules: 2},
		"they narrowed one":                 {change: func(a *approving) { a.policyBy(carol, "mine", more); a.policyBy(person(ann), "mine", other) }, own: true, rules: 2},
		"they turned one off":               {change: func(a *approving) { a.policyBy(carol, "mine", more); a.policyBy(person(ann), "mine", off) }, own: true, rules: 2},
		"a policy for others":               {change: func(a *approving) { a.policyBy(person(ann), "mine", other) }},
		"a policy that was never on":        {change: func(a *approving) { a.policyBy(person(ann), "mine", off); remove(a, person(ann), "mine") }},
		"the policy that asks for approval": {change: func(a *approving) { a.policyBy(person(ann), "ask", askFirst) }},
		"long ago": {change: func(a *approving) {
			a.policyBy(person(ann), "mine", more)
			remove(a, person(ann), "mine")
			a.exec("UPDATE former_rules SET edited_at = edited_at - interval '31 days', replaced_at = replaced_at - interval '31 days'")
		}},
		"their former override": {change: func(a *approving) {
			store, ctx := policies.NewStore(a.db), actor.Into(a.t.Context(), person(ann))
			_, _, err := store.PutOverride(ctx, workload, policies.Condition{}, policies.OverrideContent{Paused: true})
			require.NoError(a.t, err)
			require.NoError(a.t, store.DeleteOverride(ctx, workload, nil))
		}, own: true, rules: 2},
		"a policy of an unknown person": {change: func(a *approving) { a.policyBy(command, "mine", more) }, unknown: true, rules: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			tt.change(a)
			r := a.pending()
			assert.Equal(t, tt.own, r.Include(ann), "%+v", r.Actors)
			assert.Equal(t, tt.unknown, r.Unknown)
			assert.Len(t, r.Content.Edits, tt.rules, "%+v", r.Content.Edits)
			assert.Equal(t, []string{fmt.Sprint(tt.rules)}, a.texts("SELECT jsonb_array_length(details->'ruleChanges')::text FROM audit_events WHERE action = 'approval.requested'"))
			err := a.decide(ann, r, true)
			if !tt.own {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, approval.ErrOwn)
			a.apply()
			assert.Zero(t, a.git.Commits())
			require.NoError(t, a.decide(bob, r, true), "somebody else can")
			a.apply()
			assert.Equal(t, 1, a.git.Commits())
		})
	}
	t.Run("allowed by the policy", func(t *testing.T) {
		t.Parallel()
		a := newApproving(t, `{"priority": 5, "guardrails": {"approval": {"required": true, "allowSelf": true}}}`)
		a.policyBy(person(ann), "mine", more)
		r := a.pending()
		assert.True(t, r.Include(ann))
		require.NoError(t, a.decide(ann, r, true))
	})
}

// TestAttack_ApproveWithoutKnowing has a request that somebody joins whom nobody knows, after
// others looked at it.
func TestAttack_ApproveWithoutKnowing(t *testing.T) {
	a := newApproving(t, askFirst)
	seen := a.pending()
	a.ask(actor.Actor{Kind: actor.Recovery, Name: "recovery"})
	now := a.request()
	require.Equal(t, seen.ID, now.ID)
	require.True(t, now.Unknown)
	require.ErrorIs(t, a.decide(bob, seen, true), approval.ErrDiffers)
	require.NoError(t, a.decide(bob, now, true))
	a.apply()
	assert.Equal(t, 1, a.git.Commits())
}

const withBounds = manifest + `---
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata:
  name: api
spec:
  targetRef: {kind: Deployment, name: api}
  resourcePolicy:
    containerPolicies:
      - containerName: app
        minAllowed: {cpu: 150m, memory: 768Mi}
`

// changing returns what a request says about Git, as field: from -> to.
func changing(r *approval.Request) (out []string) {
	for _, e := range r.Content.FileChanges {
		field := e.Field[strings.LastIndex(e.Field, "].")+2:]
		out = append(out, fmt.Sprintf("%s: %s -> %s", field, *e.From, *e.To))
	}
	return out
}

// TestApproval_ShowsEverything has a file in which more changes than the values of the workload.
func TestApproval_ShowsEverything(t *testing.T) {
	a := newApproving(t, askFirst)
	a.git.SetFile("main", "east.yaml", withBounds)
	r := a.pending()
	content, err := json.Marshal(r.Content.FileChanges)
	require.NoError(t, err)
	assert.Contains(t, changing(r), "resources.requests.cpu: 200m -> 120m")
	assert.Contains(t, changing(r), "minAllowed.cpu: 150m -> 120m")
	require.Greater(t, len(changing(r)), 2, "the memory too")
	var shown []string
	for _, change := range changing(r) {
		if strings.HasPrefix(change, "minAllowed.memory: 768Mi -> ") {
			shown = append(shown, change)
		}
	}
	assert.Len(t, shown, 1)
	assert.JSONEq(t, string(content), a.texts("SELECT (details->'fileChanges')::text FROM audit_events WHERE action = 'approval.requested'")[0])

	less := r.Content
	less.FileChanges = less.FileChanges[1:]
	digest, err := less.Digest()
	require.NoError(t, err)
	assert.NotEqual(t, r.Digest, digest)

	require.NoError(t, a.decide(bob, r, true))
	a.apply()
	require.Equal(t, 1, a.git.Commits())
	assert.Equal(t, approval.Used, a.request().State)
	written, _ := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
	assert.Contains(t, written, "minAllowed: {cpu: 120m")
	assert.NotContains(t, written, "768Mi")
}

// TestAttack_ApprovedFileMoved changes the file in Git after somebody was asked, so that more would
// be written than what they saw.
func TestAttack_ApprovedFileMoved(t *testing.T) {
	const cpu = "resources.requests.cpu: 200m -> 120m"
	asked := func(t *testing.T, a *approving, first *approval.Request) {
		t.Helper()
		assert.Zero(t, a.git.Commits())
		now := a.request()
		require.NotEqual(t, first.ID, now.ID)
		assert.Equal(t, approval.Pending, now.State)
		assert.NotEqual(t, first.Digest, now.Digest)
		assert.Equal(t, first.Content.Updates, now.Content.Updates, "the values are the same")
		assert.Contains(t, changing(now), "minAllowed.cpu: 150m -> 120m")
		require.NoError(t, a.decide(bob, now, true))
		a.apply()
		assert.Equal(t, 1, a.git.Commits())
		assert.Equal(t, approval.Used, a.request().State)
	}
	t.Run("before the decision", func(t *testing.T) {
		t.Parallel()
		a := newApproving(t, askFirst)
		r := a.pending()
		require.Contains(t, changing(r), cpu)
		require.NotContains(t, changing(r), "minAllowed.cpu: 150m -> 120m")
		a.git.SetFile("main", "east.yaml", withBounds)
		a.analyzeNow()
		require.Error(t, a.decide(bob, r, true))
		assert.Equal(t, []string{"The files in Git changed, so it would write something else"},
			a.texts("SELECT details->>'message' FROM audit_events WHERE action = 'approval.ended'"))
		asked(t, a, r)
	})
	for _, analysis := range []bool{false, true} {
		t.Run(fmt.Sprintf("after it, by an analysis %t", analysis), func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			r := a.approved()
			a.git.SetFile("main", "east.yaml", withBounds)
			if analysis {
				a.analyzeNow()
			} else {
				a.apply()
			}
			asked(t, a, r)
		})
		t.Run(fmt.Sprintf("while it is written, by an analysis %t", analysis), func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			r := a.approved()
			git := &moving{Provider: a.git, moved: func() { a.git.SetFile("main", "east.yaml", withBounds) }}
			a.gitProvider = git
			a.server = a.another()
			if analysis {
				a.analyzeNow()
			} else {
				a.apply()
				assert.Equal(t, approval.Used, a.request().State)
			}
			assert.Zero(t, a.git.Commits())
			a.analyzeNow()
			asked(t, a, r)
		})
	}
	t.Run("in another place", func(t *testing.T) {
		t.Parallel()
		a := newApproving(t, askFirst)
		r := a.approved()
		a.git.SetFile("main", "east.yaml", manifest+"  # a comment\n  replicas: 3\n")
		a.apply()
		assert.Equal(t, 1, a.git.Commits())
		assert.Equal(t, r.ID, a.request().ID)
	})
}

// moving is a Git provider where somebody pushes after the first file was read.
type moving struct {
	*fakegit.Provider
	once  sync.Once
	moved func()
}

func (m *moving) GetFileContent(ctx context.Context, repo, path, ref string) ([]byte, error) {
	defer m.once.Do(m.moved)
	return m.Provider.GetFileContent(ctx, repo, path, ref)
}

// unreadable is a Git provider that doesn't return files while err is set.
type unreadable struct {
	*fakegit.Provider
	err error
}

func (u *unreadable) GetFileContent(ctx context.Context, repo, path, ref string) ([]byte, error) {
	if u.err != nil {
		return nil, u.err
	}
	return u.Provider.GetFileContent(ctx, repo, path, ref)
}

// TestApproval_GitAway can't find out what a change would write.
func TestApproval_GitAway(t *testing.T) {
	a := newApproving(t, askFirst)
	git := &unreadable{Provider: a.git, err: context.DeadlineExceeded}
	a.gitProvider = git
	a.server = a.another()
	a.sync(a.server)
	stop := a.analyze(a.server)
	a.eventually(func() bool { return a.count("jobs WHERE kind = 'analyze' AND failures > 0") == 1 }, "no failure")
	stop()
	assert.Zero(t, a.count("approvals"), "nobody is asked about something unknown")
	git.err = nil
	r := a.pending()
	git.err = context.DeadlineExceeded
	a.analyzeNow()
	assert.Equal(t, approval.Pending, a.request().State)
	assert.Equal(t, r.ID, a.request().ID)
	assert.Equal(t, history.WaitApproval, a.proposals()[0].WaitingFor.Code)
	require.NoError(t, a.decide(bob, r, true))
	a.apply()
	assert.Zero(t, a.git.Commits())
	git.err = nil
	a.apply()
	assert.Equal(t, 1, a.git.Commits())
	assert.Equal(t, 1, a.count("approvals"))
}

// TestApproval_TooLowNotInGit has an open pull request whose values are too low, and a base branch
// without the workload. Nobody can approve higher values, but the pull request is closed.
func TestApproval_TooLowNotInGit(t *testing.T) {
	a := newApproving(t, askFirst)
	a.approved()
	a.apply()
	require.Equal(t, 1, a.git.Commits())
	a.git.SetFile("main", "east.yaml", strings.Replace(manifest, "name: api", "name: other", 1))
	a.metrics.CPU = 0.15
	a.later.Add(int64(30 * 24 * time.Hour))
	s := a.analyzeNow()
	assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
	assert.Contains(t, readyCondition(t, s).Message, "east.yaml")
	assert.Equal(t, 1, a.count("approvals"))
	assert.Equal(t, 1, a.git.Commits())
}

// TestApproval_AlreadyInOpen has an open pull request with the values that are needed. Nobody is
// asked about them again, however long it is open.
func TestApproval_AlreadyInOpen(t *testing.T) {
	a := newApproving(t, askFirst)
	a.approved()
	a.apply()
	require.Equal(t, 1, a.git.Commits())
	a.later.Add(int64(30 * 24 * time.Hour))
	s := a.analyzeNow()
	assert.Equal(t, engine.ReasonPullRequestCurrent, readyCondition(t, s).Reason)
	assert.Equal(t, provider.StateOpen, a.git.PullRequests()[0].State)
	assert.Equal(t, 1, a.git.Commits())
	assert.Equal(t, 1, a.count("approvals"))
	assert.Empty(t, a.proposals())
}

// TestApproval_Paused has a workload whose Tailoring is paused after the approval. The change is
// given up, and isn't written later either.
func TestApproval_Paused(t *testing.T) {
	a := newApproving(t, askFirst)
	r := a.approved()
	paused := written("api", "east.yaml")
	paused.Spec.Paused = true
	a.east.Send(t, paused, deployment("api"), namespaceObject())
	a.sync(a.server)
	a.apply()
	assert.Zero(t, a.git.Commits())
	assert.Equal(t, approval.Ended, a.request().State)
	assert.Contains(t, a.request().Message, "paused")
	assert.Empty(t, a.proposals())
	assert.Equal(t, 1, a.events(audit.ApprovalEnded))

	a.east.Send(t, written("api", "east.yaml"), deployment("api"), namespaceObject())
	a.sync(a.server)
	a.apply()
	assert.Zero(t, a.git.Commits())
	a.analyzeNow()
	assert.NotEqual(t, r.ID, a.request().ID, "somebody is asked again")
	assert.Equal(t, approval.Pending, a.request().State)
}

// TestApproval_PolicyDuringAnalysis has a policy that is replaced while Git is asked what would
// change. Nobody is asked with the former rules.
func TestApproval_PolicyDuringAnalysis(t *testing.T) {
	a := newApproving(t, askFirst)
	a.gitProvider = &moving{Provider: a.git, moved: func() {
		a.replaced(`{"priority": 5, "guardrails": {"approval": {"required": true, "expiresAfter": "2h"}}}`)
	}}
	a.server = a.another()
	s := a.analyzeNow()
	assert.Contains(t, readyCondition(t, s).Message, "the policies have just changed")
	assert.Zero(t, a.count("approvals"))
	assert.Zero(t, a.git.Commits())
	assert.Equal(t, 2*time.Hour, a.pending().ValidFor)
}

// TestApproval_AlreadyInGit has values in Git that never get to the cluster. Nobody is asked to
// approve what changes nothing.
func TestApproval_AlreadyInGit(t *testing.T) {
	nobodyAsked := func(t *testing.T, a *approving, requests int) {
		t.Helper()
		for range 2 {
			a.later.Add(int64(30 * 24 * time.Hour))
			s := a.analyzeNow()
			assert.Equal(t, engine.ReasonWriteBackSkipped, readyCondition(t, s).Reason)
			assert.Contains(t, readyCondition(t, s).Message, "Git has these values already")
		}
		assert.Equal(t, requests, a.count("approvals"))
		assert.Equal(t, requests, a.events(audit.ApprovalRequested))
		assert.Empty(t, a.proposals())
	}
	t.Run("from its own pull request", func(t *testing.T) {
		t.Parallel()
		a := newApproving(t, askFirst)
		a.approved()
		a.apply()
		require.Equal(t, 1, a.git.Commits())
		content, ok := a.git.File(a.status(a.east, "api").BranchName, "east.yaml")
		require.True(t, ok)
		a.git.SetFile("main", "east.yaml", content)
		a.git.SetPRState(1, "", true)
		a.sync(a.server)
		a.track(a.server)
		a.eventually(func() bool {
			a.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request' AND leased_until IS NULL")
			return a.status(a.east, "api").PRState == autoscalingv1alpha1.PRStateMerged
		}, "it isn't seen as merged")
		nobodyAsked(t, a, 1)
		assert.Equal(t, 1, a.git.Commits())
	})
	t.Run("from somebody else, while it waits", func(t *testing.T) {
		t.Parallel()
		a := newApproving(t, askFirst)
		r := a.pending()
		content := manifest
		for _, e := range r.Content.FileChanges {
			content = strings.Replace(content, ": "+*e.From+"\n", ": "+*e.To+"\n", 1)
		}
		a.git.SetFile("main", "east.yaml", content)
		a.analyzeNow()
		assert.Equal(t, approval.Ended, a.request().State)
		assert.Equal(t, "Git has these values already", a.request().Message)
		require.ErrorIs(t, a.decide(bob, r, true), approval.ErrEnded)
		nobodyAsked(t, a, 1)
		assert.Zero(t, a.git.Commits())
	})
}

// TestApproval_RaiseInGit has an open pull request that is too low, while Git has the higher values
// already. Nobody is asked when it can be closed. Otherwise it needs them.
func TestApproval_RaiseInGit(t *testing.T) {
	for _, closes := range []bool{true, false} {
		t.Run(fmt.Sprintf("closes %t", closes), func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			if !closes {
				a.gitProvider = uncloseable{a.git}
			}
			a.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration("168h"))
			a.server = a.another()
			a.approved()
			a.apply()
			branch := a.status(a.east, "api").BranchName
			content, ok := a.git.File(branch, "east.yaml")
			require.True(t, ok)
			require.Contains(t, content, "cpu: 120m")
			a.git.SetFile("main", "east.yaml", strings.ReplaceAll(content, "cpu: 120m", "cpu: 180m"))

			a.metrics.CPU = 0.15
			s := a.analyzeNow()
			assert.Equal(t, engine.ReasonWriteBackSkipped, readyCondition(t, s).Reason)
			assert.Equal(t, 1, a.count("approvals"))
			assert.Empty(t, a.proposals())
			if closes {
				assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
				a.analyzeNow()
				assert.Equal(t, 1, a.count("approvals"))
				assert.Equal(t, 1, a.git.Commits())

				// It is asked for again when Git loses it.
				a.git.SetFile("main", "east.yaml", manifest)
				a.analyzeNow()
				a.raised("180m")
				return
			}
			assert.Contains(t, readyCondition(t, s).Message, "could not be closed")
			a.analyzeNow()
			for range 2 {
				require.Equal(t, approval.Pending, a.request().State)
				for _, e := range a.request().Content.FileChanges {
					assert.True(t, e.OpenPullRequest)
				}
				a.analyzeNow()
			}
			assert.Equal(t, 2, a.count("approvals"), "the request stays")
			a.raised("180m")
		})
	}
}

// TestApproval_WithoutFileChanges has requests of a version that didn't list what changes in Git.
func TestApproval_WithoutFileChanges(t *testing.T) {
	for _, state := range []approval.State{approval.Pending, approval.Approved} {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			r := a.pending()
			if state == approval.Approved {
				require.NoError(t, a.decide(bob, r, true))
			}
			old := r.Content
			old.FileChanges = nil
			digest, err := old.Digest()
			require.NoError(t, err)
			_, err = a.db.Exec(t.Context(), "UPDATE approvals SET content = content - 'fileChanges', digest = $1", digest)
			require.NoError(t, err)
			a.apply()
			a.analyzeNow()
			assert.Zero(t, a.git.Commits())
			assert.Equal(t, []string{"The request has no list of what changes in Git, which Sartor shows by now"},
				a.texts("SELECT details->>'message' FROM audit_events WHERE action = 'approval.ended'"))
			now := a.request()
			assert.Equal(t, approval.Pending, now.State)
			assert.NotEmpty(t, now.Content.FileChanges)
			require.NoError(t, a.decide(bob, now, true))
			a.apply()
			assert.Equal(t, 1, a.git.Commits())
		})
	}
}

// besides is a file in which another workload has the same cpu.
var besides = strings.Replace(manifest, "cpu: 200m", "cpu: &cpu 200m", 1) + `---
apiVersion: apps/v1
kind: Deployment
metadata: {name: hidden, namespace: billing}
spec: {template: {spec: {containers: [{name: app, resources: {requests: {cpu: *cpu}}}]}}}
`

// TestAttack_ApproveBeside approves a change that also changes a workload in another namespace.
func TestAttack_ApproveBeside(t *testing.T) {
	allow := func(a *approving, namespaces string) {
		a.exec("UPDATE access_rules SET namespaces = '" + namespaces + "' WHERE name = 'shop'")
	}
	asked := func(t *testing.T) (*approving, *approval.Request) {
		a := newApproving(t, askFirst)
		a.git.SetFile("main", "east.yaml", besides)
		r := a.pending()
		require.Equal(t, []string{"billing"}, r.Content.OtherNamespaces())
		return a, r
	}
	t.Run("without the right there", func(t *testing.T) {
		t.Parallel()
		a, r := asked(t)
		require.ErrorIs(t, a.decide(bob, r, true), approval.ErrForbiddenBeside)
		a.apply()
		assert.Zero(t, a.git.Commits())
		assert.Equal(t, approval.Pending, a.request().State)
		require.NoError(t, a.decide(bob, r, false), "everybody who can decide about the workload can reject it")
	})
	t.Run("with it", func(t *testing.T) {
		t.Parallel()
		a, r := asked(t)
		allow(a, "{payments,billing}")
		require.NoError(t, a.decide(bob, r, true))
		a.apply()
		assert.Equal(t, 1, a.git.Commits())
	})
	t.Run("when it is taken away after the approval", func(t *testing.T) {
		t.Parallel()
		a, r := asked(t)
		allow(a, "{payments,billing}")
		require.NoError(t, a.decide(bob, r, true))
		allow(a, "{payments}")
		a.apply()
		assert.Zero(t, a.git.Commits())
		assert.Contains(t, strings.Join(a.texts("SELECT message FROM approvals ORDER BY id"), " "), "can't approve everything that it changes any more")
	})
	t.Run("when it comes after the approval", func(t *testing.T) {
		t.Parallel()
		a := newApproving(t, askFirst)
		a.approved()
		git := &moving{Provider: a.git, moved: func() { a.git.SetFile("main", "east.yaml", besides) }}
		a.gitProvider = git
		a.server = a.another()
		a.apply()
		assert.Zero(t, a.git.Commits())
		status, err := json.Marshal(a.status(a.east, "api"))
		require.NoError(t, err)
		assert.NotContains(t, string(status), "hidden")
		assert.NotContains(t, string(status), "billing")
	})
}

// TestApproval_Trigger has a policy that the analysis didn't know yet when it wanted to write the
// trigger of the forecast, which no request shows.
func TestApproval_Trigger(t *testing.T) {
	a := newApproving(t, askFirst)
	r := a.pending()
	results := NewStore(a.db, a.east.ID, nil, a.server.Own)
	key := types.NamespacedName{Namespace: appNamespace, Name: "api"}
	tl, err := results.Tailoring(t.Context(), key)
	require.NoError(t, err)
	g := &gitLog{fleet: a.server, results: results, home: "east", job: history.JobRef{Kind: analysisKind, Key: keyOf(a.east.ID, key)}}
	req := writeback.Request{Workload: autoscalingv1alpha1.TargetIdentity(r.Content.Workload), Trigger: &writeback.TriggerEdit{Name: "api"}}
	for _, correction := range []bool{false, true} {
		_, err = g.pass(t.Context(), tl, &req, correction, nil)
		require.Error(t, err)
		assert.True(t, outdated(err), "the next analysis knows the policy: %v", err)
	}
	after := a.request()
	assert.Equal(t, r.ID, after.ID)
	assert.Equal(t, approval.Pending, after.State, "the request for the sizes stays")
	assert.Zero(t, a.git.Commits())
}

// inGitWithMoreMemory has a memory request in Git that is higher than the running 1Gi.
func (a *approving) inGitWithMoreMemory() {
	a.t.Helper()
	a.git.SetFile("main", "east.yaml", strings.Replace(manifest, "memory: 1Gi", "memory: 2Gi", 1))
}

// TestApproval_KeptInGit has a memory request that stays as it is in Git. The open pull request can't
// have what is recommended for it, and nobody is asked again because of that.
func TestApproval_KeptInGit(t *testing.T) {
	for name, tt := range map[string]struct {
		cpu    float64
		asked  int
		reason string
	}{
		"a little more cpu": {0.128, 1, engine.ReasonPullRequestCurrent},
		"much less cpu":     {0.06, 2, engine.ReasonWaitingForApproval},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			a.inGitWithMoreMemory()
			a.metrics.CPU = 0.125
			a.approved()
			a.apply()
			require.Equal(t, 1, a.git.Commits())
			a.inGit("150m")
			a.metrics.CPU = tt.cpu
			for range 2 {
				a.later.Add(int64(30 * 24 * time.Hour))
				s := a.analyzeNow()
				assert.Equal(t, tt.reason, readyCondition(t, s).Reason, readyCondition(t, s).Message)
			}
			assert.Equal(t, tt.asked, a.count("approvals"))
			assert.Equal(t, 1, a.git.Commits())
		})
	}
}

// TestApproval_LittleLeft has a memory request that stays as it is in Git, and next to it less to
// change than what is worth a pull request. Nobody is asked to approve that.
func TestApproval_LittleLeft(t *testing.T) {
	a := newApproving(t, askFirst)
	a.inGitWithMoreMemory()
	a.metrics.CPU = 0.17
	s := a.analyzeNow()
	assert.Equal(t, engine.ReasonWriteBackSkipped, readyCondition(t, s).Reason)
	assert.Contains(t, readyCondition(t, s).Message, "stays at 2Gi in Git")
	assert.Contains(t, readyCondition(t, s).Message, engine.SmallText)
	assert.Zero(t, a.count("approvals"))
	assert.Empty(t, a.git.PullRequests())
}

// TestApproval_LittleAskedFor has somebody who asks for that little change. An analysis that finds
// the request neither ends it nor drops what was approved.
func TestApproval_LittleAskedFor(t *testing.T) {
	analyze := func(a *approving) { a.analyzeNow() }
	for name, tt := range map[string]struct {
		by   actor.Actor
		then func(a *approving)
	}{
		"applied after the approval":     {person(ann), func(a *approving) { a.apply() }},
		"analyzed after the approval":    {person(ann), analyze},
		"asked with a key":               {actor.Actor{Kind: actor.APIKey, ID: "gone", Name: "ci"}, analyze},
		"asked with the recovery key":    {actor.Actor{Kind: actor.Recovery, Name: "recovery"}, analyze},
		"other values are found by then": {person(ann), nil},
		"the policy is gone":             {person(ann), nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			a.inGitWithMoreMemory()
			a.metrics.CPU = 0.17
			a.analyzeNow()
			require.Zero(t, a.count("approvals"))
			a.ask(tt.by)
			r := a.request()

			switch name {
			case "the policy is gone":
				a.exec("DELETE FROM policies")
				a.analyzeNow()
				assert.Equal(t, 1, a.git.Commits())
				return
			case "other values are found by then":
				a.metrics.CPU = 0.14 // That is little too with the new policy, but the request is for other values.
				a.replaced(`{"priority": 5, "settings": {"minChangePercent": 30}, "guardrails": {"approval": {"required": true}}}`)
				a.analyzeNow()
				next := a.request()
				assert.NotEqual(t, r.ID, next.ID)
				assert.Equal(t, approval.Pending, next.State, next.Message)
				assert.Equal(t, []actor.Actor{tt.by}, next.Actors)
				return
			}
			s := a.analyzeNow()
			require.Equal(t, approval.Pending, a.request().State, a.request().Message)
			assert.Equal(t, r.ID, a.request().ID)
			assert.Equal(t, engine.ReasonWaitingForApproval, readyCondition(t, s).Reason)
			require.NoError(t, a.decide(bob, a.request(), true))
			tt.then(a)
			assert.Equal(t, approval.Used, a.request().State, a.request().Message)
			require.Equal(t, 1, a.git.Commits())
			file, _ := a.git.File("sartor/east_payments_deployment_api", "east.yaml")
			assert.Contains(t, file, "memory: 2Gi")
			assert.NotContains(t, file, "cpu: 200m")
		})
	}
}

// TestApproval_LittleLeftByNow has a request that Sartor made on its own. It ends when Git gets a
// higher value next to which little is left to change, unless somebody asked for the change too. What
// was approved before is written.
func TestApproval_LittleLeftByNow(t *testing.T) {
	for name, tt := range map[string]struct {
		then    func(a *approving)
		state   approval.State
		commits int
	}{
		"nobody did anything": {func(*approving) {}, approval.Ended, 0},
		"somebody joined":     {func(a *approving) { a.ask(person(ann)) }, approval.Pending, 0},
		"approved":            {func(a *approving) { require.NoError(t, a.decide(bob, a.request(), true)) }, approval.Used, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, askFirst)
			a.metrics.CPU = 0.17
			r := a.pending()
			tt.then(a)
			a.inGitWithMoreMemory()
			a.analyzeNow()
			assert.Equal(t, r.ID, a.request().ID)
			assert.Equal(t, tt.state, a.request().State, a.request().Message)
			assert.Equal(t, tt.commits, a.git.Commits())
		})
	}
}
