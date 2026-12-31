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

package alertfix

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

const (
	askFirst = `{"priority": 5, "guardrails": {"approval": {"required": true}}}`
	ann      = "usr_ann"
	bob      = "usr_bob"
)

// approving is a world with a policy that requires an approval, and two people who can approve.
type approving struct {
	*world
	people *signin.Service
}

func newApproving(t *testing.T, change ...func(*world)) *approving {
	t.Helper()
	a := &approving{world: newWorld(t, change...)}
	p := signintest.NewProvider(t, "main")
	settings := signintest.NewSettings(t, p)
	var err error
	a.people, err = signin.New(signin.Options{File: settings.File, Dir: settings.Dir, DB: a.db, Audit: audit.NewLog(a.db, "server", logr.Discard()), Log: logr.Discard()})
	require.NoError(t, err)
	for _, who := range []string{ann, bob} {
		a.exec(fmt.Sprintf("INSERT INTO users (id, provider, issuer, subject, name, groups) VALUES ('%s', 'main', '%s', '%[1]s', '%[1]s', '{shop}')", who, p.URL))
	}
	a.exec(`INSERT INTO access_rules (name, subject_type, subject_provider, subject_id, role, clusters, namespaces, created_by, updated_by, description)
		VALUES ('shop', 'group', 'main', 'shop', 'approver', '{east}', '{shop}', '{"kind": "system", "name": "test"}', '{"kind": "system", "name": "test"}', '')`)
	a.Fleet.People = a.people
	a.policy(askFirst)
	return a
}

func person(id string) actor.Actor { return actor.Actor{Kind: actor.Person, ID: id, Name: id} }

func (a *approving) ask(who actor.Actor) *history.Change {
	a.Helper()
	c, err := a.Propose(actor.Into(a.Context(), who), alertID, a.ready().Version)
	require.NoError(a, err)
	return c
}

func (a *approving) request() *approval.Request {
	a.Helper()
	ids := a.texts("SELECT change_id FROM approvals ORDER BY id DESC LIMIT 1")
	require.Len(a, ids, 1, "nobody was asked")
	found, err := approval.Of(a.Context(), a.db, ids)
	require.NoError(a, err)
	return found[ids[0]]
}

func (a *approving) decide(who string, approve bool) error {
	r := a.request()
	return approval.Decide(actor.Into(context.WithoutCancel(a.Context()), person(who)), a.db, a.people,
		approval.Decision{Change: r.ChangeID, Digest: r.Digest, Comment: "because", Approve: approve, Person: who})
}

// apply runs the server until it has dealt with what is approved.
func (a *approving) apply() {
	a.Helper()
	a.exec("UPDATE approvals SET try_at = now() WHERE state = 'approved'")
	ctx, cancel := context.WithCancel(a.Context())
	done := make(chan struct{})
	go func() { defer close(done); a.Fleet.Run(ctx) }()
	assert.Eventually(a, func() bool {
		return a.number("SELECT count(*) FROM approvals WHERE state = 'approved'") == 0 &&
			a.number("SELECT count(*) FROM change_proposals") == 0
	}, 8*time.Second, 20*time.Millisecond, "nothing was applied")
	a.T.Log("DBG", a.texts("SELECT state || ' ' || message || content::text FROM approvals"), a.texts("SELECT coalesce(waiting_for::text,'-')||held::text FROM change_proposals"), a.texts("SELECT (status::jsonb->'conditions')::text FROM tailoring_status"), a.texts("SELECT record::text FROM changes"))
	cancel()
	<-done
}

func TestFix_NeedsApproval(t *testing.T) {
	for name, who := range map[string]actor.Actor{
		"in person":          person(ann),
		"with their own key": {Kind: actor.APIKey, ID: "key1", Name: "ci"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t)
			_, err := a.db.Exec(t.Context(), `INSERT INTO api_keys (id, name, role, secret_hash, created_by, expires_at)
				VALUES ('key1', 'ci', 'operator', decode(repeat('00', 32), 'hex'), $1, now() + interval '1 day')`, person(ann))
			require.NoError(t, err)
			c := a.ask(who)
			assert.Equal(t, history.Proposed, c.Phase())
			require.NotNil(t, c.WaitingFor)
			assert.Equal(t, history.WaitApproval, c.WaitingFor.Code)
			assert.Zero(t, a.git.Commits())
			x := a.again()
			assert.Equal(t, AlreadyOpen, x.State)
			assert.Equal(t, "WaitingForApproval", x.Reason)
			assert.Equal(t, c.ID, x.Change)
			r := a.request()
			assert.True(t, r.Content.OnlyRaises)
			assert.Contains(t, r.Content.Texts.Why, "because of an alert")

			a.analyze()
			assert.Equal(t, r.ID, a.request().ID, "a normal analysis doesn't replace it")
			assert.Equal(t, r.Digest, a.request().Digest)
			assert.Equal(t, 1, a.number("SELECT count(*) FROM approvals"))
			assert.Zero(t, a.git.Commits())

			require.ErrorIs(t, a.decide(ann, true), approval.ErrOwn)
			assert.Zero(t, a.git.Commits())
			require.NoError(t, a.decide(bob, true))
			a.apply()
			require.Len(t, a.git.PullRequests(), 1)
			assert.Contains(t, limitOf(a.file()), "memory: 615Mi")
			assert.Equal(t, 2, strings.Count(a.file(), "cpu: 500m"), "nothing is lowered:\n%s", a.file())
			assert.Contains(t, a.git.Body(1), "because of an alert")
			assert.Equal(t, AlreadyOpen, a.again().State)
			a.analyze()
			assert.Contains(t, limitOf(a.file()), "memory: 615Mi", "a fix stays")
		})
	}
}

// TestFix_ApprovedLater has something else in Git by the time that somebody approves the fix.
func TestFix_ApprovedLater(t *testing.T) {
	t.Run("more", func(t *testing.T) {
		a := newApproving(t)
		a.ask(person(ann))
		a.git.SetFile("main", "web.yaml", strings.ReplaceAll(manifest, "memory: 512Mi", "memory: 2Gi"))
		require.NoError(t, a.decide(bob, true))
		a.applyNothing()
		assert.Equal(t, "AlreadyInGit", a.again().Reason)
	})
	t.Run("more CPU", func(t *testing.T) {
		a := newApproving(t)
		a.ask(person(ann))
		a.git.SetFile("main", "web.yaml", strings.ReplaceAll(manifest, "cpu: 500m", "cpu: 900m"))
		require.NoError(t, a.decide(bob, true))
		a.apply()
		assert.Equal(t, 2, strings.Count(a.file(), "cpu: 900m"), a.file())
		assert.Contains(t, limitOf(a.file()), "memory: 615Mi")
	})
}

func (a *approving) applyNothing() {
	a.Helper()
	a.exec("UPDATE approvals SET try_at = now() WHERE state = 'approved'")
	ctx, cancel := context.WithCancel(a.Context())
	done := make(chan struct{})
	go func() { defer close(done); a.Fleet.Run(ctx) }()
	assert.Eventually(a, func() bool {
		return a.number("SELECT count(*) FROM approvals WHERE state IN ('pending', 'approved')") == 0
	}, 8*time.Second, 20*time.Millisecond, "it is still approved")
	cancel()
	<-done
	assert.Zero(a, a.git.Commits())
}

func TestFix_ApprovedIntoOpenPullRequest(t *testing.T) {
	a := newApproving(t, func(w *world) { w.signals["oom_kills"], w.signals["oom_events"] = 0, 0 })
	a.exec("DELETE FROM policies")
	a.analyze()
	require.Len(t, a.git.PullRequests(), 1)
	before := a.file()
	a.policy(askFirst)
	a.mu.Lock()
	a.signals["oom_kills"], a.signals["oom_events"] = 1, 1
	a.mu.Unlock()

	a.ask(person(ann))
	assert.Equal(t, before, a.file(), "nobody has approved it")
	assert.Equal(t, "WaitingForApproval", a.again().Reason)
	require.NoError(t, a.decide(bob, true))
	a.apply()
	prs := a.git.PullRequests()
	require.Len(t, prs, 2)
	assert.Equal(t, provider.StateClosed, prs[0].State, "it had too little")
	assert.Equal(t, provider.StateOpen, prs[1].State)
	assert.Contains(t, limitOf(a.file()), "memory: 615Mi")
	x := a.again()
	assert.Equal(t, AlreadyOpen, x.State, "%s: %s", x.Reason, x.Message)
}

// TestFix_ApprovalOfMore has a fix in an open pull request, and by now more is needed.
func TestFix_ApprovalOfMore(t *testing.T) {
	a := newApproving(t)
	a.ask(person(ann))
	require.NoError(t, a.decide(bob, true))
	a.apply()
	a.mu.Lock()
	a.signals["oom_memory"] = 615 << 20
	a.mu.Unlock()

	a.analyze()
	require.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, provider.StateOpen, a.git.PullRequests()[0].State, "a fix isn't closed while more waits for an approval")
	assert.Contains(t, limitOf(a.file()), "memory: 615Mi")
	assert.Equal(t, AlreadyOpen, a.fix().State)
	require.Equal(t, approval.Pending, a.request().State)

	require.NoError(t, a.decide(bob, true))
	a.apply()
	require.Len(t, a.git.PullRequests(), 1)
	assert.Contains(t, limitOf(a.file()), "memory: 738Mi")
	assert.Contains(t, a.git.Body(1), "because of an alert")
	assert.Equal(t, AlreadyOpen, a.fix().State)
}

func TestFix_Rejected(t *testing.T) {
	a := newApproving(t)
	a.ask(person(ann))
	require.NoError(t, a.decide(bob, false))
	for range 2 {
		x := a.again()
		assert.Equal(t, Blocked, x.State)
		assert.Equal(t, "Rejected", x.Reason)
		assert.Contains(t, x.Message, "because")
	}
	assert.Zero(t, a.git.Commits())
}

func TestFix_ApprovalExpires(t *testing.T) {
	a := newApproving(t)
	a.ask(person(ann))
	a.exec("UPDATE approvals SET expires_at = now()")
	require.NoError(t, approval.Sweep(t.Context(), a.db))
	c := a.ask(person(ann))
	assert.Equal(t, history.Proposed, c.Phase())
	assert.Equal(t, 2, a.number("SELECT count(*) FROM approvals"))
	assert.Zero(t, a.git.Commits())
}

func TestFix_ApprovalSignInOff(t *testing.T) {
	a := newApproving(t)
	a.Fleet.People = nil
	c := a.ask(person(ann))
	assert.Equal(t, history.WaitSignIn, c.WaitingFor.Code)
	assert.Contains(t, a.again().Message, "sign-in is turned off")
	assert.Zero(t, a.git.Commits())
}

// TestFix_ApprovalOfNewPolicy has other rules since somebody asked for the fix.
func TestFix_ApprovalOfNewPolicy(t *testing.T) {
	a := newApproving(t)
	a.ask(person(ann))
	r := a.request()
	a.exec("DELETE FROM policies")
	a.policy(`{"priority": 5, "guardrails": {"maxChangePercent": 90, "approval": {"required": true}}}`)
	a.analyze()
	assert.NotEqual(t, r.Digest, a.request().Digest, "it was asked for under other rules")
	assert.Zero(t, a.git.Commits())
}
