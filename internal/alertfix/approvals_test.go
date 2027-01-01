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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/signin/signintest"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/visible"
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
	c, err := a.Propose(actor.Into(a.Context(), who), visible.Everything(), alertID, a.ready().Version)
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
	ctx, cancel := context.WithCancel(a.Context())
	done := make(chan struct{})
	go func() { defer close(done); a.Fleet.Run(ctx) }()
	assert.Eventually(a, func() bool {
		// The first attempt can find out something about the open pull request, and nothing more.
		a.exec("UPDATE approvals SET try_at = now() WHERE state IN ('approved', 'used') AND change_id IN (SELECT id FROM change_proposals)")
		return a.number("SELECT count(*) FROM approvals WHERE state = 'approved'") == 0 && a.number("SELECT count(*) FROM change_proposals WHERE waiting_for IS NULL") == 0
	}, 30*time.Second, 100*time.Millisecond, "it is still approved")
	cancel()
	<-done
}

// until runs the server until done returns true, and lets it try what is approved at once.
func (a *approving) until(done func() bool) {
	a.Helper()
	ctx, cancel := context.WithCancel(a.Context())
	over := make(chan struct{})
	go func() { defer close(over); a.Fleet.Run(ctx) }()
	assert.Eventually(a, func() bool {
		a.exec("UPDATE approvals SET try_at = now()")
		return done()
	}, 20*time.Second, 100*time.Millisecond)
	cancel()
	<-over
}

// changesOf returns every value that r changes in Git.
func changesOf(r *approval.Request) (list []string) {
	for _, e := range r.Content.FileChanges {
		value := func(v *string) string { return cmp.Or(ptr.Deref(v, ""), "nothing") }
		list = append(list, e.Field+" "+value(e.From)+" "+value(e.To))
	}
	slices.Sort(list)
	return list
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
			assert.Equal(t, []string{
				"spec.template.spec.containers[name=app].resources.limits.memory 512Mi 615Mi",
				"spec.template.spec.containers[name=app].resources.requests.memory 512Mi 615Mi",
			}, changesOf(r))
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

// TestFix_ApprovedNotWritten is worked out again between the approval and the pull request.
func TestFix_ApprovedNotWritten(t *testing.T) {
	a := newApproving(t)
	c := a.ask(person(ann))
	require.NoError(t, a.decide(bob, true))
	for range 2 {
		x := a.again()
		assert.Equal(t, AlreadyOpen, x.State, x.Message)
		assert.Equal(t, c.ID, x.Change)
		assert.Equal(t, "Sartor is writing the change to Git", x.Message)
	}
	a.apply()
	x := a.again()
	assert.Equal(t, AlreadyOpen, x.State)
	assert.NotEmpty(t, x.Change)
	assert.Len(t, a.git.PullRequests(), 1)
}

// TestFix_ApprovedLater has something else in Git by the time that somebody approves the fix.
func TestFix_ApprovedLater(t *testing.T) {
	t.Run("more", func(t *testing.T) {
		a := newApproving(t)
		a.ask(person(ann))
		a.git.SetFile("main", "web.yaml", strings.ReplaceAll(manifest, "memory: 512Mi", "memory: 2Gi"))
		require.NoError(t, a.decide(bob, true))
		a.apply()
		assert.Zero(t, a.git.Commits())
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

// TestFix_ApprovalOfWhatIsHigher has a request in Git that is higher than the fix, and a limit that isn't.
func TestFix_ApprovalOfWhatIsHigher(t *testing.T) {
	a := newApproving(t)
	a.git.SetFile("main", "web.yaml", strings.Replace(manifest, "memory: 512Mi", "memory: 610Mi", 1))
	a.ask(person(ann))
	assert.Equal(t, []string{
		"spec.template.spec.containers[name=app].resources.limits.memory 512Mi 615Mi",
		"spec.template.spec.containers[name=app].resources.requests.memory 610Mi 615Mi",
	}, changesOf(a.request()))

	// The file changes while it waits: what was shown isn't all that would be written.
	first := a.request()
	a.git.SetFile("main", "web.yaml", strings.Replace(manifest, "memory: 512Mi", "memory: 614Mi", 1))
	a.analyze()
	r := a.request()
	assert.NotEqual(t, first.ID, r.ID)
	assert.True(t, r.Content.OnlyRaises, "it is the same fix")
	assert.True(t, r.Include(ann))
	assert.Contains(t, changesOf(r), "spec.template.spec.containers[name=app].resources.requests.memory 614Mi 615Mi")

	// It changes again after the approval.
	require.NoError(t, a.decide(bob, true))
	a.git.SetFile("main", "web.yaml", strings.Replace(manifest, "memory: 512Mi", "memory: 613Mi", 1))
	a.apply()
	assert.Zero(t, a.git.Commits())
	assert.Equal(t, approval.Pending, a.request().State)
	require.ErrorIs(t, a.decide(ann, true), approval.ErrOwn)
	require.NoError(t, a.decide(bob, true))
	a.apply()
	assert.Equal(t, 2, strings.Count(a.file(), "memory: 615Mi"), a.file())
}

// TestFix_ApprovalOfNothing has as much in Git as the fix when somebody asks for it.
func TestFix_ApprovalOfNothing(t *testing.T) {
	a := newApproving(t)
	x := a.ready()
	a.git.SetFile("main", "web.yaml", strings.ReplaceAll(manifest, "memory: 512Mi", "memory: 2Gi"))
	_, err := a.Propose(actor.Into(t.Context(), person(ann)), visible.Everything(), alertID, x.Version)
	var not *NotPossibleError
	require.ErrorAs(t, err, &not)
	assert.Contains(t, not.Message, "Git has these values already")
	assert.Equal(t, "AlreadyInGit", a.again().Reason)
	assert.Zero(t, a.number("SELECT count(*) FROM approvals"))
}

// TestFix_ApprovalNotNeeded has a fix that somebody else puts in Git while it waits.
func TestFix_ApprovalNotNeeded(t *testing.T) {
	a := newApproving(t)
	a.ask(person(ann))
	a.git.SetFile("main", "web.yaml", strings.ReplaceAll(manifest, "memory: 512Mi", "memory: 2Gi"))
	a.analyze()
	assert.Zero(t, a.number("SELECT count(*) FROM approvals WHERE state = 'pending'"), "there is nothing to approve")
	assert.Equal(t, []string{"Git has these values already, or higher ones"}, a.texts("SELECT details->>'message' FROM audit_events WHERE action = 'approval.ended'"))
	for range 2 {
		x := a.again()
		assert.Equal(t, NotPossible, x.State)
		assert.Equal(t, "AlreadyInGit", x.Reason)
		assert.NotContains(t, x.Message, "An earlier request", "it says so itself")
	}
	assert.Zero(t, a.git.Commits())
}

// TestFix_ApprovalOfTooLowPullRequest has as much in Git as the fix, but less in an open pull request.
func TestFix_ApprovalOfTooLowPullRequest(t *testing.T) {
	for name, edit := range map[string]struct {
		by   string
		says string
	}{
		"by Sartor":   {says: provider.StateClosed},
		"by somebody": {by: "memory: 520Mi", says: provider.StateOpen},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t)
			a.exec("DELETE FROM policies")
			a.signals["oom_memory"] = 450 << 20
			a.analyze()
			require.Len(t, a.git.PullRequests(), 1)
			require.Contains(t, a.file(), "memory: 540Mi")
			a.mu.Lock()
			a.signals["oom_memory"] = 615 << 20
			a.mu.Unlock()
			a.policy(askFirst)
			if edit.by != "" {
				a.git.SetFile(branch, "web.yaml", strings.ReplaceAll(a.file(), "memory: 540Mi", edit.by))
			}
			x := a.ready()
			a.git.SetFile("main", "web.yaml", strings.ReplaceAll(manifest, "memory: 512Mi", "memory: 2Gi"))
			_, err := a.Propose(actor.Into(t.Context(), person(ann)), visible.Everything(), alertID, x.Version)
			var not *NotPossibleError
			require.ErrorAs(t, err, &not)
			assert.Contains(t, not.Message, "Git has these values already")
			assert.Equal(t, "AlreadyInGit", a.again().Reason)
			assert.Zero(t, a.number("SELECT count(*) FROM approvals"), "there is nothing to approve")
			assert.Equal(t, edit.says, a.git.PullRequests()[0].State)
			assert.Equal(t, edit.says == provider.StateClosed, strings.Contains(not.Message, "closed"), not.Message)
		})
	}
}

// TestFix_ApprovalInsteadOfNormal has a request of Sartor itself when somebody asks for the fix.
func TestFix_ApprovalInsteadOfNormal(t *testing.T) {
	a := newApproving(t)
	a.analyze()
	normal := a.request()
	require.False(t, normal.Content.OnlyRaises)
	require.True(t, normal.None())
	require.Equal(t, Ready, a.ready().State, "nobody has asked for the fix")

	a.ask(person(ann))
	r := a.request()
	assert.True(t, r.Content.OnlyRaises)
	assert.True(t, r.Include(ann))
	assert.Equal(t, 1, a.number("SELECT count(*) FROM approvals WHERE state = 'pending'"))
	for range 2 {
		a.analyze()
		assert.Equal(t, r.ID, a.request().ID)
	}
	assert.Equal(t, "WaitingForApproval", a.again().Reason)
	require.NoError(t, a.decide(bob, true))
	a.apply()
	assert.Equal(t, 2, strings.Count(a.file(), "cpu: 500m"), "it raises only:\n%s", a.file())
	assert.Contains(t, a.git.Body(1), "because of an alert")
}

// lowered lets Sartor close the open pull request with a fix: the container has more than that by
// now, and was killed with it.
func (a *approving) lowered() {
	a.Helper()
	a.workload.Spec.Template.Spec.Containers[0].Resources = deployment("800Mi").Spec.Template.Spec.Containers[0].Resources
	a.east.Send(a.T, a.objects()...)
	a.signal(map[string]float64{"oom_memory": 800 << 20})
	a.exec("UPDATE tailoring_status SET status = (status::jsonb - 'lastPRUpdateTime')::json")
	a.analyze()
	require.Equal(a, provider.StateClosed, a.git.PullRequests()[0].State)
}

// TestFix_LessWhileOpen has an open pull request with an approved fix, when less is recommended,
// and then one that Sartor closes.
func TestFix_LessWhileOpen(t *testing.T) {
	a := newApproving(t)
	a.ask(person(ann))
	require.NoError(t, a.decide(bob, true))
	a.apply()
	before := a.file()
	a.signal(map[string]float64{"oom_kills": 0, "oom_events": 0})
	a.exec("UPDATE tailoring_status SET status = (status::jsonb - 'lastPRUpdateTime')::json")
	a.analyze()
	assert.Equal(t, before, a.file())
	assert.Zero(t, a.number("SELECT count(*) FROM approvals WHERE state = 'pending'"), "nobody is asked for what has to wait")

	a.signal(map[string]float64{"oom_kills": 1, "oom_events": 1})
	a.lowered()
	assert.Contains(t, a.git.Comments(1)[0], "memory")
	const says = "Sartor closed the pull request with an earlier fix, because values in it were too low by then. "
	assert.Contains(t, a.fix().Message, says)
	for range 2 {
		assert.Contains(t, a.ready().Message, says)
	}
	a.ask(person(ann))
	assert.NotContains(t, a.fix().Message, says)
	assert.Len(t, a.git.PullRequests(), 1, "it waits for an approval again")
	require.NoError(t, a.decide(bob, true))
	a.apply()
	require.Len(t, a.git.PullRequests(), 2)
	assert.Equal(t, provider.StateOpen, a.git.PullRequests()[1].State)
	assert.Contains(t, a.file(), "memory: 960Mi")
	assert.NotContains(t, a.file(), "cpu: 250m")
}

// meanwhile saves the result once more while the server reads Git, as following the pull
// request does at any time.
type meanwhile struct {
	provider.Provider
	save atomic.Pointer[func()]
}

func (m *meanwhile) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	if save := m.save.Swap(nil); save != nil {
		(*save)()
	}
	return m.Provider.GetFileContent(ctx, repository, path, ref)
}

// TestFix_LessWhileFollowed has a pull request that Sartor closes, when something else about it
// is saved just before. The analysis fails then, and the next one closes it, although the request
// for the higher values is there by now.
func TestFix_LessWhileFollowed(t *testing.T) {
	git := &meanwhile{}
	a := newApproving(t, func(w *world) { git.Provider = w.git; w.provider = git })
	a.ask(person(ann))
	require.NoError(t, a.decide(bob, true))
	a.apply()
	git.save.Store(new(func() { a.exec("UPDATE tailoring_status SET revision = revision + 1") }))
	a.lowered()
	assert.Nil(t, git.save.Load())
	assert.Len(t, a.git.Comments(1), 1, "it says why once")
	assert.Contains(t, a.fix().Message, "Sartor closed the pull request with an earlier fix")
}

// TestFix_NeedsMoreWhileFollowed has a fix that isn't enough, and something else about its pull
// request is saved while that gets more. The next analysis finds the values there.
func TestFix_NeedsMoreWhileFollowed(t *testing.T) {
	git := &meanwhile{}
	w := newWorld(t, func(w *world) { git.Provider = w.git; w.provider = git })
	_, err := w.propose(w.Fixer, "somebody", w.ready().Version)
	require.NoError(t, err)
	commits := w.git.Commits()
	w.signal(map[string]float64{"oom_memory": 615 << 20})
	git.save.Store(new(func() { w.exec("UPDATE tailoring_status SET revision = revision + 1") }))
	w.analyze()
	assert.Nil(t, git.save.Load())
	for range 2 {
		assert.Equal(t, commits+1, w.git.Commits())
		assert.Contains(t, limitOf(w.file()), "memory: 738Mi")
		assert.Contains(t, w.git.Body(1), "a memory limit of 738Mi instead of 615Mi")
		assert.Equal(t, AlreadyOpen, w.fix().State)
		w.analyze()
	}
}

// TestOpenPullRequest_OldWording has an open pull request from a version that wrote the time
// that was analyzed in another way. That alone changes nothing in it.
func TestOpenPullRequest_OldWording(t *testing.T) {
	w := newWorld(t)
	w.analyze()
	require.Len(t, w.git.PullRequests(), 1)
	const now, before = "- **Analysis window:** 7 days\n", "- **Analysis window:** 168h0m0s\n"
	require.Contains(t, w.git.Body(1), now)
	old := strings.Replace(w.git.Body(1), now, before, 1)
	pr := w.git.PullRequests()[0]
	_, err := w.git.UpdatePullRequest(t.Context(), "acme/apps", pr.Number, pr.Title, old)
	require.NoError(t, err)
	commits := w.git.Commits()
	again := func() {
		t.Helper()
		w.exec("UPDATE tailoring_status SET status = (status::jsonb - 'lastPRUpdateTime')::json")
		w.analyze()
		assert.Len(t, w.git.PullRequests(), 1)
		assert.Equal(t, provider.StateOpen, w.git.PullRequests()[0].State)
	}
	for range 2 {
		again()
		assert.Equal(t, commits, w.git.Commits())
		assert.Equal(t, old, w.git.Body(1))
	}
	w.signal(map[string]float64{"oom_memory": 800 << 20})
	again()
	assert.Equal(t, commits+1, w.git.Commits())
	assert.Contains(t, w.git.Body(1), now, "other values come with a new text")
}

// TestFix_ApprovalOfOtherWorkload has other values in the cluster since somebody asked for the fix.
func TestFix_ApprovalOfOtherWorkload(t *testing.T) {
	a := newApproving(t)
	c := a.ask(person(ann))
	r := a.request()
	require.Equal(t, AlreadyOpen, a.fix().State)
	a.mu.Lock()
	a.signals["oom_kills"], a.signals["oom_events"] = 0, 0
	a.mu.Unlock()
	a.workload.Spec.Template.Spec.Containers[0].Resources = deployment("600Mi").Spec.Template.Spec.Containers[0].Resources
	a.east.Send(t, a.objects()...)
	a.analyze()
	assert.NotEqual(t, r.ID, a.request().ID, "the fix was for less memory than it has now")
	assert.False(t, a.request().Content.OnlyRaises)
	assert.Equal(t, c.ID, a.request().ChangeID)
	assert.Zero(t, a.git.Commits())
	a.saysEnded("The workload has other values now")
	x := a.again()
	assert.Equal(t, NotPossible, x.State)
	assert.NotContains(t, x.Message, "ended", "there is no other fix to ask for")
}

// saysEnded checks that people hear why the request for the fix ended.
func (a *approving) saysEnded(why string) {
	a.Helper()
	assert.Equal(a, []string{why}, a.texts("SELECT details->>'message' FROM audit_events WHERE action = 'approval.ended'"))
	assert.Contains(a, a.fix().Message, "An earlier request for a fix ended: "+why+". ")
}

// offersAgain checks that people also can ask for a fix again.
func (a *approving) offersAgain(why string) {
	a.Helper()
	a.saysEnded(why)
	says := "An earlier request for a fix ended: " + why + ". "
	at := a.fix()
	assert.Equal(a, Ready, at.State, "%s: %s", at.Reason, at.Message)
	assert.Contains(a, at.Message, says, "before it is worked out again")
	require.NoError(a, a.look(a.Context()))
	assert.Equal(a, 1, a.number("SELECT count(*) FROM jobs WHERE kind = 'propose-fix' AND run_at <= now()"), "it is worked out again at once")
	for range 2 {
		x := a.ready()
		assert.Contains(a, x.Message, says)
		assert.Equal(a, 1, strings.Count(x.Message, "ended"), x.Message)
		assert.Empty(a, x.Change)
	}
	a.ask(person(ann))
	x := a.again()
	assert.Equal(a, "WaitingForApproval", x.Reason)
	assert.NotContains(a, x.Message, "ended")
	assert.True(a, a.request().Content.OnlyRaises)
	require.NoError(a, a.decide(bob, true))
	a.apply()
	x = a.again()
	assert.Equal(a, AlreadyOpen, x.State)
	assert.NotContains(a, x.Message, "ended")
	require.NotEmpty(a, a.git.PullRequests())
}

// TestFix_ApprovalOfClosedPullRequest has a fix that waits for its place in an open pull request, which is
// closed meanwhile.
func TestFix_ApprovalOfClosedPullRequest(t *testing.T) {
	a := newApproving(t)
	a.ask(person(ann))
	require.NoError(t, a.decide(bob, true))
	a.apply()
	a.mu.Lock()
	a.signals["oom_memory"] = 615 << 20
	a.mu.Unlock()
	a.ask(person(ann))
	require.NotNil(t, a.request().Content.PullRequest)
	a.git.SetPRState(1, provider.StateClosed, false)
	a.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request'")
	a.track("closed")
	a.analyze()
	require.NoError(t, a.decide(bob, true))
	a.apply()
	a.offersAgain("The pull request of the workload changed after the approval")
	require.Len(t, a.git.PullRequests(), 2)
}

// TestFix_FiresAgainBeforeApproval has a fix that still waits for an approval when the alert fires
// again, and when another alert is about the same workload.
func TestFix_FiresAgainBeforeApproval(t *testing.T) {
	a := newApproving(t)
	c := a.ask(person(ann))
	asked := a.request()
	waits := func(x *Fix) {
		t.Helper()
		assert.Equal(t, AlreadyOpen, x.State, x.Message)
		assert.Equal(t, "WaitingForApproval", x.Reason)
		assert.Equal(t, c.ID, x.Change)
	}
	a.refire()
	waits(a.fix())
	waits(a.again())
	assert.Equal(t, 2, a.number("SELECT (proposal->>'generation')::int FROM alert_fixes"))
	waits(a.again())
	again, err := a.Propose(actor.Into(t.Context(), person(bob)), visible.Everything(), alertID, a.fix().Version)
	require.NoError(t, err)
	assert.Equal(t, c.ID, again.ID)
	now := a.request()
	assert.Equal(t, asked.ID, now.ID)
	assert.Equal(t, asked.Digest, now.Digest)
	assert.Equal(t, asked.Actors, now.Actors, "nobody else has asked for it")

	a.alert("other", time.Minute)
	a.exec("UPDATE alerts SET generation = 2")
	a.exec("UPDATE alert_watches SET generation = 2")
	a.exec("UPDATE alert_evidence SET generation = 2")
	a.work()
	other, err := a.Fix(t.Context(), visible.Everything(), "other")
	require.NoError(t, err)
	waits(other)

	require.NoError(t, a.decide(bob, true), "bob hasn't asked for it")
	a.apply()
	require.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, "OOMKilled", a.again().Reason)
}

// TestFix_ApprovalBelowThreshold has a new policy, and a workload that needs nothing else by itself.
func TestFix_ApprovalBelowThreshold(t *testing.T) {
	a := newApproving(t)
	a.ask(person(ann))
	a.exec("DELETE FROM policies")
	a.policy(`{"priority": 5, "settings": {"minChangePercent": 100}, "guardrails": {"approval": {"required": true}}}`)
	a.analyze()
	require.Contains(t, a.texts("SELECT status::text FROM tailoring_status")[0], "Resource changes below threshold")
	a.offersAgain("The policies or the override of the workload changed")
}

// TestFix_BlockedAfterApproval has a request for a fix that ended, and may not be asked for again.
func TestFix_BlockedAfterApproval(t *testing.T) {
	a := newApproving(t)
	a.ask(person(ann))
	a.exec("UPDATE approvals SET expires_at = now()")
	require.NoError(t, approval.Sweep(t.Context(), a.db))
	a.exec("DELETE FROM policies")
	a.policy(`{"priority": 5, "mode": "recommend"}`)
	x := a.again()
	assert.Equal(t, Blocked, x.State)
	assert.NotContains(t, x.Message, "ended")
	a.exec("DELETE FROM policies")
	a.policy(askFirst)
	assert.Contains(t, a.ready().Message, "An earlier request for a fix ended: ")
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
	assert.Contains(t, a.ready().Message, "An earlier request for a fix ended: ")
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
	a.offersAgain("The policies or the override of the workload changed")
}

// signal changes what the metrics say.
func (w *world) signal(signals map[string]float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	maps.Copy(w.signals, signals)
}

// TestFix_RolloutWhileFixWaits has an alert that fires again because of a rollout, while the fix of the last
// start waits or is in an open pull request.
func TestFix_RolloutWhileFixWaits(t *testing.T) {
	check := func(t *testing.T, w *world, change string) {
		t.Helper()
		w.refire()
		cause := func(kind troubleshoot.CauseKind, c troubleshoot.Confidence, says string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			e := *w.evidence
			e.Cause = troubleshoot.Cause{Kind: kind, Confidence: c, Summary: says}
			w.evidence = &e
		}
		before := w.evidence.Cause
		cause(troubleshoot.Rollout, troubleshoot.Likely, "It was rolled out")
		for range 2 {
			x := w.again()
			assert.Equal(t, NotPossible, x.State)
			assert.Equal(t, "OtherCause", x.Reason)
			assert.Contains(t, x.Message, "It was rolled out")
		}
		cause(before.Kind, before.Confidence, before.Summary)
		x := w.again()
		assert.Equal(t, AlreadyOpen, x.State, "%s: %s", x.Reason, x.Message)
		assert.Equal(t, change, x.Change)
	}
	t.Run("waits", func(t *testing.T) {
		a := newApproving(t)
		check(t, a.world, a.ask(person(ann)).ID)
	})
	t.Run("open", func(t *testing.T) {
		w := newWorld(t)
		c, err := w.propose(w.Fixer, "somebody", w.ready().Version)
		require.NoError(t, err)
		check(t, w, c.ID)
	})
}

// TestFix_LowerThanLive has a container that was killed with the values of the fix, and has more by now.
func TestFix_LowerThanLive(t *testing.T) {
	a := newApproving(t)
	a.ask(person(ann))
	require.NoError(t, a.decide(bob, true))
	a.apply()
	a.workload.Spec.Template.Spec.Containers[0].Resources = deployment("738Mi").Spec.Template.Spec.Containers[0].Resources
	a.east.Send(t, a.objects()...)
	a.signal(map[string]float64{"oom_memory": 615 << 20})
	a.analyze()
	require.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State, "merging it takes memory away")
	assert.Contains(t, a.git.Comments(1)[0], "- the memory limit of container app is 615Mi and should be 738Mi")
}

// limitInGit has a higher memory limit in Git, and the same request as in the cluster.
func limitInGit() string {
	requests, limits, _ := strings.Cut(manifest, "limits:")
	return requests + "limits:" + strings.ReplaceAll(limits, "memory: 512Mi", "memory: 2Gi")
}

// TestFix_LessInGit has a memory limit in Git that the fix needn't raise, until somebody lowers it.
func TestFix_LessInGit(t *testing.T) {
	const high = "high enough in Git already"
	raisesBoth := func(t *testing.T, x *Fix) {
		t.Helper()
		assert.Equal(t, Ready, x.State)
		assert.NotContains(t, x.Message, high)
		require.Len(t, x.After, 1)
		assert.Equal(t, "615Mi", x.After[0].Limits.Memory.String())
		assert.Equal(t, "615Mi", x.After[0].Requests.Memory.String())
	}
	for name, approved := range map[string]bool{"before the approval": false, "after the approval": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApproving(t)
			a.git.SetFile("main", "web.yaml", limitInGit())
			assert.Contains(t, a.ready().Message, high)
			a.ask(person(ann))
			require.Len(t, changesOf(a.request()), 1)
			assert.NotContains(t, a.request().Content.Texts.Why, high)
			if approved {
				require.NoError(t, a.decide(bob, true))
			}
			a.git.SetFile("main", "web.yaml", manifest)
			if approved {
				a.apply()
			} else {
				a.analyze()
			}
			assert.Zero(t, a.git.Commits(), "nobody has seen that")
			const why = "Git has lower values than when somebody asked for the fix, so it would change more than was shown"
			a.saysEnded(why)
			x := a.ready()
			raisesBoth(t, x)
			assert.Contains(t, x.Message, why)
			a.ask(person(ann))
			assert.Len(t, changesOf(a.request()), 2)
			require.NoError(t, a.decide(bob, true))
			a.apply()
			assert.Equal(t, 2, strings.Count(a.file(), "memory: 615Mi"), a.file())
			assert.NotContains(t, a.git.Body(1), "Git has some of these values")
		})
	}
	t.Run("without a rule", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.git.SetFile("main", "web.yaml", limitInGit())
		x := w.ready()
		w.git.SetFile("main", "web.yaml", manifest)
		_, err := w.propose(w.Fixer, "somebody", x.Version)
		require.ErrorIs(t, err, ErrChanged)
		assert.Zero(t, w.git.Commits())
		assert.Zero(t, w.number("SELECT count(*) FROM change_proposals"))
		assert.Contains(t, w.fix().Message, "Git has lower values")
		x = w.ready()
		raisesBoth(t, x)
		assert.Contains(t, x.Message, "Git has lower values than when Sartor worked out the fix. ")
		_, err = w.propose(w.Fixer, "somebody", x.Version)
		require.NoError(t, err)
		assert.Equal(t, 2, strings.Count(w.file(), "memory: 615Mi"), w.file())
		assert.NotContains(t, w.fix().Message, "lower values")
	})
	t.Run("more instead", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		x := w.ready()
		w.git.SetFile("main", "web.yaml", limitInGit())
		_, err := w.propose(w.Fixer, "somebody", x.Version)
		require.NoError(t, err)
		assert.Contains(t, limitOf(w.file()), "memory: 2Gi")
		assert.Contains(t, w.git.Body(1), "Git has some of these values already, or higher ones. This pull request doesn't change those.")
	})
}

// TestFix_LimitStaysInGit has a higher memory limit in Git than live when a normal analysis wants to
// change the open pull request with the fix.
func TestFix_LimitStaysInGit(t *testing.T) {
	requests, rest, _ := strings.Cut(manifest, "limits:")
	rest = strings.ReplaceAll(strings.ReplaceAll(rest, "memory: 512Mi", "memory: 2Gi"), "cpu: 500m", "cpu: 2")
	check := func(t *testing.T, w *world) {
		t.Helper()
		// It was killed again, and needs a little more than the fix has.
		w.signal(map[string]float64{"oom_memory": 615 << 20})
		w.exec("UPDATE tailoring_status SET status = (status::jsonb - 'lastPRUpdateTime')::json")
		w.analyze()
	}
	right := func(t *testing.T, w *world) {
		t.Helper()
		assert.Contains(t, limitOf(w.file()), "memory: 2Gi")
		assert.Contains(t, limitOf(w.file()), "cpu: 2\n")
		assert.Contains(t, w.file(), "memory: 738Mi")
		assert.Contains(t, w.file(), "cpu: 500m")
		assert.Equal(t, 1, strings.Count(w.git.Body(1), "| Memory | "), "it lists only the request")
		assert.Contains(t, w.git.Body(1), "because of an alert")
		x := w.fix()
		assert.Equal(t, AlreadyOpen, x.State, x.Message)
		c, err := w.change(t.Context(), x.Change)
		require.NoError(t, err)
		require.Len(t, c.Record.Written, 1)
		assert.Nil(t, c.Record.Written[0].Limits, "it changes no limit")
		assert.Equal(t, "738Mi", c.Record.Written[0].Requests.Memory.String())
	}
	t.Run("at once", func(t *testing.T) {
		w := newWorld(t)
		w.git.SetFile("main", "web.yaml", requests+"limits:"+rest)
		_, err := w.propose(w.Fixer, "somebody", w.ready().Version)
		require.NoError(t, err)
		check(t, w)
		right(t, w)
	})
	t.Run("approved", func(t *testing.T) {
		a := newApproving(t)
		a.git.SetFile("main", "web.yaml", requests+"limits:"+rest)
		a.ask(person(ann))
		require.NoError(t, a.decide(bob, true))
		a.apply()
		check(t, a.world)
		assert.Equal(t, []string{"spec.template.spec.containers[name=app].resources.requests.memory 615Mi 738Mi"}, changesOf(a.request()))
		r := a.request()
		require.Len(t, r.Content.Updates, 1)
		require.NotNil(t, r.Content.Updates[0].Limits, "it asks for a limit too")
		require.Len(t, r.Content.Writes(), 1)
		assert.Nil(t, r.Content.Writes()[0].Limits, "which Git has already")
		assert.Equal(t, "738Mi", r.Content.Writes()[0].Requests.Memory.String())
		assert.Equal(t, 1, strings.Count(r.Content.Texts.Body, "| Memory | "), r.Content.Texts.Body)
		assert.Empty(t, r.Content.Bounds())
		c, err := a.change(t.Context(), r.ChangeID)
		require.NoError(t, err)
		require.Len(t, c.Record.Written, 1)
		assert.Nil(t, c.Record.Written[0].Limits)
		require.NoError(t, a.decide(bob, true))
		a.apply()
		right(t, a.world)
	})
}

// TestFix_OpenedAgain has a pull request that Sartor closed. A person opens it again, and closes it later.
func TestFix_OpenedAgain(t *testing.T) {
	a := newApproving(t)
	a.ask(person(ann))
	require.NoError(t, a.decide(bob, true))
	a.apply()
	a.lowered()
	require.Contains(t, a.fix().Message, "Sartor closed the pull request")
	for _, state := range []string{provider.StateOpen, provider.StateClosed} {
		a.git.SetPRState(1, state, false)
		a.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request'")
		a.track(state)
	}
	assert.NotContains(t, a.ready().Message, "Sartor closed")
}

// TestFix_ClosedAndEnough has a fix whose pull request Sartor closed. The workload has more by then, and
// the alert fires again.
func TestFix_ClosedAndEnough(t *testing.T) {
	const says = "Sartor closed the pull request with an earlier fix, because values in it were too low by then. "
	a := newApproving(t)
	a.ask(person(ann))
	require.NoError(t, a.decide(bob, true))
	a.apply()
	a.lowered()
	enough := func() {
		t.Helper()
		a.signal(map[string]float64{"oom_memory": 512 << 20})
		x := a.again()
		assert.Equal(t, engine.ReasonEnoughAlready, x.Reason, x.Message)
		assert.Contains(t, x.Message, says)
	}
	enough()
	a.refire()
	enough()
	a.refire()
	a.signal(map[string]float64{"oom_memory": 800 << 20})
	assert.Contains(t, a.ready().Message, says)
	assert.Contains(t, a.ready().Message, says)

	a.exec(`UPDATE alert_fixes SET proposal = jsonb_set(proposal, '{endedAt}', to_jsonb(now() - interval '25 hours'))`)
	assert.Contains(t, a.ready().Message, says)
	a.refire()
	assert.NotContains(t, a.ready().Message, says, "it was long before this start")
}

// TestFix_GapWhileWaiting has changes that weren't recorded shortly before the alert fires again, while
// its fix waits for an approval.
func TestFix_GapWhileWaiting(t *testing.T) {
	a := newApproving(t)
	c := a.ask(person(ann))
	a.exec(`INSERT INTO recorder_gaps (cluster_id, from_at, to_at, reason, kinds) SELECT cluster_id, now() - interval '30 minutes', now() - interval '20 minutes', 'bufferFull', '{}' FROM agents`)
	a.refire()
	for range 3 {
		x := a.again()
		assert.Equal(t, "WaitingForApproval", x.Reason, x.Message)
		assert.Equal(t, c.ID, x.Change)
	}
	require.NoError(t, a.decide(bob, false))
	x := a.again()
	assert.Equal(t, NotPossible, x.State)
	assert.Equal(t, notRecorded, x.Reason, "nothing waits any more")
}

// noCommits is a Git provider that goes away when something is written to it.
type noCommits struct{ faulty }

func (p *noCommits) Commit(ctx context.Context, req provider.CommitRequest) (string, error) {
	if err := p.get(); err != nil {
		return "", err
	}
	return p.Provider.Commit(ctx, req)
}

func (p *noCommits) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	return p.Provider.GetFileContent(ctx, repository, path, ref)
}

func (p *noCommits) FindOpenPullRequest(ctx context.Context, repository, head, base string) (*provider.PullRequest, error) {
	return p.Provider.FindOpenPullRequest(ctx, repository, head, base)
}

func (p *noCommits) GetPullRequestByBranch(ctx context.Context, repository, branch string) (*provider.PullRequest, error) {
	return p.Provider.GetPullRequestByBranch(ctx, repository, branch)
}

// TestFix_FiresAgainAfterApproval has an alert that fires again before the approved fix is written.
func TestFix_FiresAgainAfterApproval(t *testing.T) {
	var git *noCommits
	a := newApproving(t, func(w *world) { git = &noCommits{faulty{Provider: w.git}}; w.provider = git })
	c := a.ask(person(ann))
	require.NoError(t, a.decide(bob, true))
	links := func() {
		t.Helper()
		x := a.again()
		assert.Equal(t, AlreadyOpen, x.State, "%s: %s", x.Reason, x.Message)
		assert.Equal(t, c.ID, x.Change)
	}
	a.refire()
	links()
	// The first write fails, and the alert fires once more.
	git.set(&net.OpError{Op: "dial", Err: errors.New("connection refused")})
	a.until(func() bool {
		return a.number("SELECT count(*) FROM approvals a JOIN change_proposals p ON p.id = a.change_id WHERE a.state = 'used' AND p.waiting_for IS NOT NULL") == 1
	})
	a.refire()
	links()
	git.set(nil)
	a.until(func() bool { return a.number("SELECT count(*) FROM change_proposals") == 0 && a.git.Commits() > 0 })
	links()
	assert.Equal(t, 1, a.git.Commits())
	assert.Equal(t, 1, a.number("SELECT count(*) FROM approvals"))
}

// unreadable is a Git provider that can't read files a few times.
type unreadable struct {
	provider.Provider
	err  error
	left atomic.Int32
}

func (p *unreadable) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	if p.left.Add(-1) >= 0 {
		return nil, p.err
	}
	return p.Provider.GetFileContent(ctx, repository, path, ref)
}

// TestFix_UnreadableWhenSent has a fix that doesn't change the limit, because Git has more. Then
// Git gets less, and can't be read for a moment when somebody asks for the fix.
func TestFix_UnreadableWhenSent(t *testing.T) {
	for name, err := range map[string]error{
		"away":    &net.OpError{Op: "dial", Err: errors.New("connection reset")},
		"refused": errors.New("no permission"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var git *unreadable
			w := newWorld(t, func(w *world) { git = &unreadable{Provider: w.git, err: err}; w.provider = git })
			w.git.SetFile("main", "web.yaml", limitInGit())
			x := w.ready()
			w.git.SetFile("main", "web.yaml", manifest)
			git.left.Store(1)
			w.wait = time.Second
			_, err := w.propose(w.Fixer, "somebody", x.Version)
			require.Error(t, err)
			assert.Zero(t, w.git.Commits())
			now := w.fix()
			if name == "refused" {
				assert.Equal(t, Blocked, now.State)
				assert.Equal(t, "GitRefused", now.Reason)
				assert.Contains(t, now.Message, "no permission")
				return
			}
			require.ErrorIs(t, err, ErrBusy)
			assert.Equal(t, Pending, now.State, "it is tried again")

			now = w.again()
			assert.Equal(t, Ready, now.State, "%s: %s", now.Reason, now.Message)
			assert.Contains(t, now.Message, lowerInGit)
			assert.NotEqual(t, x.Version, now.Version)
			assert.Zero(t, w.git.Commits(), "more would change than somebody has seen")
		})
	}
}

// TestFix_LessInGitAfterFailedWrite has an approved fix whose first write fails, and then Git gets less.
func TestFix_LessInGitAfterFailedWrite(t *testing.T) {
	for name, unread := range map[string]string{"kills read": "", "kills unread": sideUnread} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var git *noCommits
			a := newApproving(t, withSide(true), func(w *world) { git = &noCommits{faulty{Provider: w.git}}; w.provider = git })
			content, _ := a.git.File("main", "web.yaml")
			i := strings.Index(content, "limits:")
			a.git.SetFile("main", "web.yaml", content[:i]+strings.Replace(content[i:], "memory: 512Mi", "memory: 2Gi", 1))
			a.ask(person(ann))
			a.failing(unread)
			a.analyze()
			require.NoError(t, a.decide(bob, true))
			git.set(&net.OpError{Op: "dial", Err: errors.New("connection refused")})
			a.until(func() bool {
				return a.number("SELECT count(*) FROM approvals a JOIN change_proposals p ON p.id = a.change_id WHERE a.state = 'used' AND p.waiting_for IS NOT NULL") == 1
			})
			a.git.SetFile("main", "web.yaml", content)
			git.set(nil)
			a.until(func() bool { return a.number("SELECT count(*) FROM change_proposals") == 0 })
			for range 2 {
				x := a.again()
				assert.Equal(t, Ready, x.State, "%s: %s", x.Reason, x.Message)
				assert.Contains(t, x.Message, "was approved, but nothing was written: Git has lower values")
			}
			assert.Zero(t, a.git.Commits())
		})
	}
}

// TestFix_ApprovedIntoItsOwn asks for more while the pull request with the fix is open. It is merged
// before the fix is worked out again.
func TestFix_ApprovedIntoItsOwn(t *testing.T) {
	a := newApproving(t)
	opened := a.ask(person(ann))
	require.NoError(t, a.decide(bob, true))
	a.apply()
	a.mu.Lock()
	a.signals["oom_memory"] = 615 << 20
	a.mu.Unlock()
	waiting := a.ask(person(ann))
	require.NotEqual(t, opened.ID, waiting.ID)
	require.NoError(t, a.decide(bob, true))
	a.apply()
	require.Len(t, a.git.PullRequests(), 1)
	assert.Contains(t, limitOf(a.file()), "memory: 738Mi")
	a.git.MergePR(1, time.Now(), "abc")
	a.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request'")
	a.track("merged")
	x := a.again()
	assert.Equal(t, NotPossible, x.State, x.Message)
	assert.Equal(t, "FixMerged", x.Reason)
	assert.Equal(t, opened.ID, x.Change)
}

// TestFix_LowerThanGit has a pull request of a normal analysis that lowers a limit in Git that isn't
// live, and opens before the alert has a fix, or after.
func TestFix_LowerThanGit(t *testing.T) {
	requests, rest, _ := strings.Cut(manifest, "limits:")
	limits := "limits:" + strings.ReplaceAll(rest, "memory: 512Mi", "memory: 2Gi")
	alias := strings.ReplaceAll(limits, "memory: 2Gi", "memory: *large")
	for name, tt := range map[string]struct {
		file string
		// enough is set when Git has enough of everything.
		enough bool
		// killed is set when the container was killed before the analysis, which then writes enough for the fix.
		killed bool
	}{
		"a limit":                 {requests + limits, false, false},
		"a limit, killed before":  {requests + limits, false, true},
		"an alias":                {strings.Replace(requests, "spec:\n", "spec:\n  x-memory: &large 2Gi\n", 1) + alias, false, false},
		"an alias, killed before": {strings.Replace(requests, "spec:\n", "spec:\n  x-memory: &large 2Gi\n", 1) + alias, false, true},
		"everything":              {strings.ReplaceAll(requests, "memory: 512Mi", "memory: 1Gi") + limits, true, false},
	} {
		low := "520Mi"
		if tt.killed {
			low = "615Mi"
		}
		opens := func(t *testing.T, w *world) {
			t.Helper()
			w.git.SetFile("main", "web.yaml", tt.file)
			if !tt.killed {
				w.signal(map[string]float64{"oom_kills": 0, "oom_events": 0})
			}
			w.analyze()
			require.Len(t, w.git.PullRequests(), 1)
			require.Contains(t, limitOf(w.file()), "memory: "+low, "a normal analysis lowers it")
			assert.Contains(t, w.git.Body(1), "> [!WARNING]\n> **This pull request lowers values in Git.**")
			assert.Contains(t, w.git.Body(1), "> - the memory limit of container `app` from 2Gi to "+low+"\n")
			assert.NotContains(t, w.git.Body(1), "> - the cpu", "the table shows that")
			w.signal(map[string]float64{"oom_kills": 1, "oom_events": 1})
		}
		offered := func(t *testing.T, w *world) *Fix {
			t.Helper()
			x := w.ready()
			assert.Empty(t, x.Change)
			assert.Equal(t, "2Gi", x.After[0].Limits.Memory.String())
			assert.Contains(t, x.Message, "The open pull request would lower ")
			assert.Contains(t, x.Message, "the memory limit of container app from 2Gi in Git to "+low)
			assert.NotContains(t, x.Message, "memory limit of the container app is high enough")
			assert.Contains(t, x.Message, "The fix sets the memory limit back to 2Gi, which Git has")
			assert.NotContains(t, x.Message, "more than when it was killed")
			return x
		}
		right := func(t *testing.T, w *world) {
			t.Helper()
			back := func() {
				t.Helper()
				assert.NotContains(t, limitOf(w.file()), low)
				assert.Contains(t, []string{limitOf(tt.file), strings.ReplaceAll(limitOf(tt.file), "*large", "2Gi")}, limitOf(w.file()))
			}
			back()
			assert.Equal(t, 2, strings.Count(w.file(), "cpu: 500m"))
			for range 2 {
				x := w.again()
				assert.Equal(t, AlreadyOpen, x.State, x.Message)
				assert.NotContains(t, x.Message, "would lower")
				w.analyze()
			}
			back()
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, lowersGit)
			opens(t, w)
			c, err := w.propose(w.Fixer, "somebody", offered(t, w).Version)
			require.NoError(t, err)
			require.Len(t, w.git.PullRequests(), 1)
			assert.Equal(t, w.git.PullRequests()[0].URL, c.Record.PRUrl)
			assert.Contains(t, w.git.Body(1), "no longer lowers:**\n\n")
			assert.NotContains(t, w.git.Body(1), "lowers values in Git")
			assert.NotContains(t, w.fix().Message, "would lower")
			right(t, w)
		})
		t.Run(name+", fix first", func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, lowersGit)
			w.git.SetFile("main", "web.yaml", tt.file)
			old := w.again()
			opens(t, w)
			assert.NotEqual(t, old.Version, offered(t, w).Version)
		})
		t.Run(name+", fires again", func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, lowersGit)
			w.git.SetFile("main", "web.yaml", tt.file)
			w.again()
			opens(t, w)
			w.refire()
			offered(t, w)
		})
		t.Run(name+", approved", func(t *testing.T) {
			t.Parallel()
			a := newApproving(t, lowersGit)
			a.exec("DELETE FROM policies")
			opens(t, a.world)
			a.policy(askFirst)
			x := offered(t, a.world)
			if tt.enough {
				_, err := a.Propose(actor.Into(t.Context(), person(ann)), visible.Everything(), alertID, x.Version)
				var not *NotPossibleError
				require.ErrorAs(t, err, &not)
				assert.Contains(t, not.Message, "Sartor closed pull request #1, whose values are too low by now")
				assert.Equal(t, provider.StateClosed, a.git.PullRequests()[0].State)
				assert.Equal(t, alreadyInGit, a.again().Reason)
				return
			}
			a.ask(person(ann))
			assert.Contains(t, changesOf(a.request()), "spec.template.spec.containers[name=app].resources.limits.memory "+low+" 2Gi")
			if tt.killed { // Otherwise the pull request is too low, and is closed.
				assert.Equal(t, "2Gi", a.request().Content.Written[0].Limits.Memory.String())
			}
			assert.Equal(t, "WaitingForApproval", a.again().Reason)
			require.Contains(t, limitOf(a.file()), "memory: "+low, "nobody has approved it")
			require.NoError(t, a.decide(bob, true))
			a.apply()
			right(t, a.world)
		})
	}
}

// TestFix_LowersSomethingElse has an open pull request with enough for the alert that lowers in Git
// what the fix isn't about, or whose values are below Git only since it was opened.
func TestFix_LowersSomethingElse(t *testing.T) {
	t.Run("the CPU request", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t, lowersGit)
		w.git.SetFile("main", "web.yaml", strings.ReplaceAll(manifest, "cpu: 500m", "cpu: 1"))
		w.analyze()
		require.Contains(t, w.file(), "cpu: 250m")
		require.Contains(t, limitOf(w.file()), "memory: 615Mi")
		assert.Contains(t, w.git.Body(1), "> - the cpu request of container `app` from 1 to 250m\n")
		x := w.ready()
		assert.Contains(t, x.Message, "The open pull request would lower the cpu request of container app from 1 in Git to 250m, and the fix sets that back")
		_, err := w.propose(w.Fixer, "somebody", x.Version)
		require.NoError(t, err)
		assert.Equal(t, 2, strings.Count(w.file(), "cpu: 1\n"), w.file())
		assert.Equal(t, AlreadyOpen, w.again().State)
		assert.Len(t, w.git.PullRequests(), 1)
	})
	t.Run("only what is running too", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.analyze()
		require.Contains(t, w.file(), "cpu: 250m")
		x := w.again()
		assert.Equal(t, AlreadyOpen, x.State, "it is a normal pull request with enough memory")
		assert.NotContains(t, w.git.Body(1), "lowers values in Git")
	})
	t.Run("since Git has more", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		_, err := w.propose(w.Fixer, "somebody", w.ready().Version)
		require.NoError(t, err)
		w.git.SetFile("main", "web.yaml", strings.ReplaceAll(manifest, "memory: 512Mi", "memory: 2Gi"))
		x := w.ready()
		assert.Contains(t, x.Message, "the memory limit of container app from 2Gi in Git to 615Mi")
		_, err = w.propose(w.Fixer, "somebody", x.Version)
		require.NoError(t, err)
		assert.Contains(t, limitOf(w.file()), "memory: 2Gi")
		assert.Equal(t, AlreadyOpen, w.again().State)
	})
}

// TestFix_GitKeepsItsValues has a normal pull request that lowers what Git has and isn't live. The
// next analysis stops that, and the alert then has nothing to offer for it.
func TestFix_GitKeepsItsValues(t *testing.T) {
	requests, rest, _ := strings.Cut(manifest, "limits:")
	limit := requests + "limits:" + strings.ReplaceAll(rest, "memory: 512Mi", "memory: 2Gi")
	for name, tt := range map[string]struct {
		file string
		// left is set when the pull request still lowers the CPU request.
		left bool
	}{
		"a limit":    {limit, true},
		"everything": {strings.ReplaceAll(strings.ReplaceAll(limit, "memory: 512Mi", "memory: 1Gi"), "cpu: 500m", "cpu: 1"), false},
	} {
		for _, approved := range []bool{false, true} {
			t.Run(fmt.Sprint(name, " approved=", approved), func(t *testing.T) {
				t.Parallel()
				a := newApproving(t, lowersGit)
				a.exec("DELETE FROM policies")
				a.git.SetFile("main", "web.yaml", tt.file)
				a.analyze()
				require.Contains(t, limitOf(a.file()), "memory: 615Mi")
				a.atelier.Spec.PRSettings.KeepHigherGitValues = nil
				a.Fixer = a.server(a.db)
				a.Fleet.People = a.people
				if approved {
					a.policy(askFirst)
				}
				commits := a.git.Commits()
				a.analyze()
				if approved {
					assert.Equal(t, commits, a.git.Commits(), "nobody has approved it")
					require.NoError(t, a.decide(bob, true))
					a.apply()
				}
				assert.Equal(t, commits+1, a.git.Commits())
				assert.Equal(t, limitOf(tt.file), limitOf(a.file()))
				assert.Equal(t, tt.left, strings.Contains(a.file(), "cpu: 250m"), a.file())
				for range 3 {
					a.exec("UPDATE tailoring_status SET status = (status::jsonb - 'lastPRUpdateTime')::json")
					a.analyze()
				}
				assert.Equal(t, commits+1, a.git.Commits(), "it has settled")
				assert.Len(t, a.git.PullRequests(), 1)
			})
		}
	}
}

// TestFix_AfterApproval has everything in Git, and an approved fix that only sets a pull request back.
func TestFix_AfterApproval(t *testing.T) {
	a := newApproving(t, lowersGit)
	a.exec("DELETE FROM policies")
	requests, rest, _ := strings.Cut(manifest, "limits:")
	a.git.SetFile("main", "web.yaml", strings.ReplaceAll(requests, "memory: 512Mi", "memory: 1Gi")+"limits:"+strings.ReplaceAll(rest, "memory: 512Mi", "memory: 2Gi"))
	a.analyze()
	a.policy(askFirst)
	a.signal(map[string]float64{"oom_kills": 1, "oom_events": 1})
	_, err := a.propose(a.Fixer, "somebody", a.ready().Version)
	require.NoError(t, err)
	require.NoError(t, a.decide(bob, true))
	a.apply()
	commits := a.git.Commits()
	check := func() {
		t.Helper()
		for range 2 {
			a.signal(map[string]float64{"oom_kills": 1, "oom_events": 1})
			x := a.again()
			assert.Equal(t, NotPossible, x.State, x.Message)
			assert.Equal(t, alreadyInGit, x.Reason)
		}
	}
	check()
	a.refire()
	check()
	assert.Equal(t, commits, a.git.Commits())
}

// TestFix_CostsLess counts a normal pull request as the fix that saves more CPU than the memory costs.
func TestFix_CostsLess(t *testing.T) {
	w := newWorld(t)
	w.analyze()
	x := w.again()
	require.Equal(t, AlreadyOpen, x.State, x.Message)
	assert.Less(t, x.Cost.Difference, 0.0)
	assert.Contains(t, x.Message, fmt.Sprintf("All requests together cost about %.2f USD less in a month, with 2 pods", -x.Cost.Difference))
	assert.NotContains(t, x.Message, "about -")
	assert.NotContains(t, x.Message, "higher requests cost")
}
