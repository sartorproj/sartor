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
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/visible"
)

// without calls do while the database has no such table.
func (w *world) without(table string, do func()) {
	w.Helper()
	w.exec("ALTER TABLE " + table + " RENAME TO away")
	defer w.exec("ALTER TABLE away RENAME TO " + table)
	do()
}

// TestFix_BrokenDatabase can't read or save something. Nothing is written to Git then, and
// afterwards the fix can be sent as before.
func TestFix_BrokenDatabase(t *testing.T) {
	for table, fails := range map[string]struct{ fix, propose, look, work bool }{
		"alerts":           {fix: true, propose: true, look: true, work: true},
		"alert_fixes":      {fix: true, propose: true, work: true},
		"clusters":         {fix: true, propose: true, work: true},
		"alert_evidence":   {look: true},
		"cluster_changes":  {work: true},
		"recorder_gaps":    {work: true},
		"tailoring_status": {propose: true},
		"change_proposals": {propose: true},
	} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			x := w.ready()
			w.without(table, func() {
				failed := func(want bool, what string, err error) {
					if want {
						assert.Error(t, err, what)
					}
				}
				_, err := w.Fix(t.Context(), visible.Everything(), alertID)
				failed(fails.fix, "fix", err)
				if fails.propose { // The others aren't needed for that.
					_, err = w.propose(w.Fixer, "somebody", x.Version)
					require.Error(t, err)
				}
				failed(fails.look, "look", w.look(t.Context()))
				failed(fails.work, "work", w.Fixer.work(t.Context(), &jobs.Lease{Key: alertID}))
			})
			assert.Zero(t, w.git.Commits())
			now := w.ready()
			_, err := w.propose(w.Fixer, "somebody", now.Version)
			require.NoError(t, err)
			assert.Len(t, w.git.PullRequests(), 1)
		})
	}
}

// TestFix_BrokenChanges can't read what became of a fix.
func TestFix_BrokenChanges(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	c, err := w.propose(w.Fixer, "somebody", x.Version)
	require.NoError(t, err)
	w.without("changes", func() {
		_, err := w.Fix(t.Context(), visible.Everything(), alertID)
		require.Error(t, err)
		_, err = w.propose(w.Fixer, "somebody", x.Version)
		require.Error(t, err)
		_, err = w.await(t.Context(), alertID, x.Version, nil)
		require.Error(t, err)
		require.Error(t, w.Fixer.work(t.Context(), &jobs.Lease{Key: alertID}))
		w.exec(`UPDATE alert_fixes SET proposal = jsonb_set(proposal, '{asked}', jsonb_build_object('by', '{}'::jsonb, 'at', now(), 'until', now() + interval '1 hour'))`)
		require.Error(t, w.Fixer.work(t.Context(), &jobs.Lease{Key: alertID}), "while it is tried again")
	})
	// The pull request is there, so nobody has to try it again.
	assert.Equal(t, c.ID, w.again().Change)
	assert.Equal(t, 1, w.git.Commits())
	assert.Zero(t, w.number("SELECT count(*) FROM alert_fixes WHERE proposal->'asked' IS NOT NULL"))
}

func TestFix_Unreadable(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	w.exec(`UPDATE alert_fixes SET proposal = jsonb_set(proposal, '{generation}', '"nothing"')`)
	_, err := w.Fix(t.Context(), visible.Everything(), alertID)
	require.Error(t, err)
	require.Error(t, w.settle(t.Context(), alertID, x.Version, func(*row) {}))
}

// TestFix_Evidence has evidence that can't be read, is missing or isn't complete yet.
func TestFix_Evidence(t *testing.T) {
	w := newWorld(t)
	read := w.Evidence
	defer func() { w.Evidence = read }()
	away := errors.New("away")
	w.Evidence = func(context.Context, visible.Scope, string) (*troubleshoot.Evidence, bool, error) {
		return nil, false, away
	}
	require.ErrorIs(t, w.Fixer.work(t.Context(), &jobs.Lease{Key: alertID}), away)
	w.Evidence = func(context.Context, visible.Scope, string) (*troubleshoot.Evidence, bool, error) {
		return nil, false, nil
	}
	require.NoError(t, w.Fixer.work(t.Context(), &jobs.Lease{Key: alertID}))
	w.Evidence = read
	w.evidence.Usage.Status = troubleshoot.Pending
	require.NoError(t, w.Fixer.work(t.Context(), &jobs.Lease{Key: alertID}))
	assert.Equal(t, Pending, w.fix().State)
	w.evidence.Usage.Status = troubleshoot.Ready
	assert.Equal(t, Ready, w.again().State)
}

// TestFix_Refused has a Git server that says no. Trying again wouldn't help, so somebody has
// to ask again.
func TestFix_Refused(t *testing.T) {
	var git *faulty
	w := newWorld(t, func(w *world) { git = &faulty{Provider: w.git}; w.provider = git })
	x := w.ready()
	git.set(errors.New("the token may not write"))
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	var not *NotPossibleError
	require.ErrorAs(t, err, &not)
	assert.Contains(t, not.Message, "the token may not write")
	for _, refused := range []*Fix{w.fix(), w.again(), w.again()} {
		assert.Equal(t, Blocked, refused.State)
		assert.Equal(t, "GitRefused", refused.Reason)
		assert.Contains(t, refused.Message, "the token may not write")
	}
	assert.Empty(t, w.git.PullRequests())

	git.set(&net.OpError{Op: "dial", Err: errors.New("connection refused")})
	assert.Equal(t, Ready, w.again().State, "it can wait for Git")
	git.set(&provider.RateLimitError{Err: errors.New("too many requests"), ResetAt: time.Now().Add(time.Hour)})
	assert.Equal(t, Ready, w.again().State)

	git.set(nil)
	w.exec("DELETE FROM git_provider_state")
	_, err = w.propose(w.Fixer, "somebody", w.ready().Version)
	require.NoError(t, err)
	assert.Len(t, w.git.PullRequests(), 1)
}

// TestFix_CannotBeWritten has files in Git in which nothing can be written for the fix.
func TestFix_CannotBeWritten(t *testing.T) {
	requests, limits, _ := strings.Cut(manifest, "limits:")
	for name, tt := range map[string]struct{ content, want string }{
		"a variable":     {requests + "limits:" + strings.Replace(limits, "memory: 512Mi", "memory: ${MEMORY}", 1), "${MEMORY}"},
		"not a quantity": {requests + "limits:" + strings.Replace(limits, "memory: 512Mi", "memory: 512mb", 1), "512mb"},
		"a shared anchor": {strings.Replace(manifest, "memory: 512Mi", "memory: &memory 512Mi", 1) +
			"      initContainers:\n        - name: setup\n          resources: {requests: {memory: *memory }, limits: {memory: 520Mi}}\n", "above its limit"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			first := w.ready()
			w.git.SetFile("main", "web.yaml", tt.content)
			for range 2 {
				x := w.again()
				assert.Equal(t, Blocked, x.State, x.Message)
				assert.Equal(t, "GitRefused", x.Reason)
				assert.Contains(t, x.Message, tt.want)
				assert.Empty(t, x.Version)
				assert.NotEmpty(t, x.After)
			}
			assert.Equal(t, 1, w.number("SELECT count(*) FROM jobs WHERE kind = $1 AND run_at < now() + interval '5 minutes'", jobKind), "it looks again")
			_, err := w.propose(w.Fixer, "somebody", first.Version)
			require.Error(t, err)
			assert.Empty(t, w.git.PullRequests())

			w.git.SetFile("main", "web.yaml", manifest)
			_, err = w.propose(w.Fixer, "somebody", w.ready().Version)
			require.NoError(t, err)
			assert.Len(t, w.git.PullRequests(), 1)
		})
	}
}

// TestFix_PausedMeanwhile has somebody who pauses the workload after the fix was read.
func TestFix_PausedMeanwhile(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	w.target.Spec.Paused = true
	w.east.Send(t, w.objects()...)
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	var not *NotPossibleError
	require.ErrorAs(t, err, &not)
	assert.Contains(t, not.Message, "paused")
	assert.Equal(t, Blocked, w.fix().State)
	assert.Equal(t, "Paused", w.fix().Reason)
	assert.Zero(t, w.git.Commits())
}

func TestFix_RecommendOnly(t *testing.T) {
	w := newWorld(t)
	w.Fleet.WriteToGit = false
	x := w.again()
	assert.Equal(t, Blocked, x.State)
	assert.Equal(t, "RecommendOnly", x.Reason)
	assert.NotEmpty(t, x.After, "the values are shown")
}

func TestFix_NoPrices(t *testing.T) {
	w := newWorld(t)
	w.Prices = nil
	x := w.ready()
	assert.Nil(t, x.Cost)
	assert.Contains(t, x.Message, "isn't known, because there are no prices")
}

// TestFix_GaveUp has a fix that couldn't be sent for a day.
func TestFix_GaveUp(t *testing.T) {
	var git *faulty
	w := newWorld(t, func(w *world) { git = &faulty{Provider: w.git}; w.provider = git })
	x := w.ready()
	git.set(&net.OpError{Op: "dial", Err: errors.New("connection refused")})
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.NoError(t, err)

	// Something else than Git, for example an approval, isn't hurried.
	w.exec(`UPDATE change_proposals SET waiting_for = '{"code": "somebody", "message": "Somebody has to agree"}'`)
	git.set(nil)
	assert.Contains(t, w.again().Message, "Somebody has to agree")
	assert.Empty(t, w.git.PullRequests())

	w.exec(`UPDATE alert_fixes SET proposal = jsonb_set(proposal, '{asked,until}', to_jsonb(now() - interval '1 minute'))`)
	w.again()
	assert.Empty(t, w.git.PullRequests())
	assert.Zero(t, w.number("SELECT count(*) FROM alert_fixes WHERE proposal->'asked' IS NOT NULL"))
}

// TestFix_SentElsewhere has another server that is sending the fix at the moment.
func TestFix_SentElsewhere(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	w.exec(`UPDATE alert_fixes SET proposal = jsonb_set(proposal, '{asked}', jsonb_build_object('by', '{"kind": "apiKey", "id": "a", "name": "Paul"}'::jsonb, 'at', now()))`)
	sending := w.again()
	assert.Equal(t, Pending, sending.State)
	assert.Contains(t, sending.Message, "Paul asked for this fix")

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := w.Propose(ctx, visible.Everything(), alertID, x.Version)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	done := make(chan error, 1)
	go func() {
		_, err := w.Propose(t.Context(), visible.Everything(), alertID, x.Version)
		done <- err
	}()
	time.Sleep(400 * time.Millisecond)
	w.exec("UPDATE alert_fixes SET state = 'blocked', message = 'It is paused', proposal = proposal - 'asked'")
	var not *NotPossibleError
	require.ErrorAs(t, <-done, &not)
	assert.Equal(t, "It is paused", not.Message)

	_, err = w.await(t.Context(), alertID, "another", nil)
	require.ErrorIs(t, err, ErrChanged)
	assert.Zero(t, w.git.Commits())
}

func TestFix_Gone(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	left := func() int { return w.number("SELECT count(*) FROM jobs WHERE kind = $1", jobKind) }
	w.exec("UPDATE alerts SET state = 'resolved', ended_at = now() - interval '25 hours'")
	assert.Equal(t, "AlertOver", w.fix().Reason, "although it was ready")
	require.NoError(t, w.Fixer.work(t.Context(), &jobs.Lease{Key: alertID}))
	assert.Zero(t, left())

	w.exec("UPDATE alerts SET state = 'firing', ended_at = NULL")
	w.work()
	assert.Equal(t, 1, left())
	w.exec("DELETE FROM alerts")
	require.NoError(t, w.Fixer.work(t.Context(), &jobs.Lease{Key: alertID}))
	assert.Zero(t, left())
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.ErrorIs(t, err, pgx.ErrNoRows)
	_, err = w.await(t.Context(), alertID, x.Version, nil)
	require.ErrorIs(t, err, ErrChanged)
}

func TestRun(t *testing.T) {
	w := newWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.Fixer.Run(ctx) }()
	require.Eventually(t, func() bool { return w.number("SELECT count(*) FROM jobs WHERE kind = $1", jobKind) == 1 }, 10*time.Second, 10*time.Millisecond)
	cancel()
	<-done
}

// TestFixTarget has several Tailorings for one workload.
func TestFixTarget(t *testing.T) {
	w := newWorld(t)
	workload := history.Workload{Cluster: "east", Namespace: shop, Group: "apps", Kind: "Deployment", Name: "web"}
	_, key, err := w.Fleet.FixTarget(t.Context(), workload, []string{"app"})
	require.NoError(t, err)
	assert.Equal(t, "web", key.Name)

	twin := w.target.DeepCopy()
	twin.Name = "a-newer-one"
	part := w.target.DeepCopy()
	part.Name, part.Spec.Target.Component = "part", "worker"
	w.target.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	twin.CreationTimestamp = metav1.Now()
	w.east.Send(t, append(w.objects(), twin, part)...)
	_, key, err = w.Fleet.FixTarget(t.Context(), workload, []string{"app"})
	require.NoError(t, err)
	assert.Equal(t, "web", key.Name, "the oldest one that has the container")
	_, _, err = w.Fleet.FixTarget(t.Context(), workload, []string{"other"})
	why := asNoRaise(err)
	require.NotNil(t, why, "%v", err)
	assert.Contains(t, why.Message, "several components")
}

func TestAnalyzeFix_NotPossible(t *testing.T) {
	w := newWorld(t)
	x := fleet.FixFor{Home: "east", Key: types.NamespacedName{Namespace: shop, Name: "web"}, Short: []engine.Short{{Container: "app", Memory: true}}}
	_, _, err := w.Fleet.AnalyzeFix(t.Context(), fleet.FixFor{Home: "nowhere", Key: x.Key})
	require.ErrorIs(t, err, fleet.ErrController)
	_, err = w.Fleet.WriteFix(t.Context(), fleet.FixFor{Home: "nowhere", Key: x.Key}, nil, "", "", nil)
	require.ErrorIs(t, err, fleet.ErrController)
	_, err = w.Fleet.ProposalFor(t.Context(), fleet.FixFor{Home: "nowhere", Key: x.Key})
	require.ErrorIs(t, err, fleet.ErrController)
	_, _, err = w.Fleet.AnalyzeFix(t.Context(), fleet.FixFor{Home: "east", Key: types.NamespacedName{Namespace: shop, Name: "none"}, Short: x.Short})
	require.Error(t, err)

	w.east.Send(t, w.target, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: shop}})
	_, unavailable, err := w.Fleet.AnalyzeFix(t.Context(), x)
	require.NotNil(t, asNoRaise(err), "%v", err)
	assert.True(t, unavailable, "it can come back")
}

// TestFix_NodeTooSmallForCPU has a bigger node that isn't ready.
func TestFix_NodeTooSmallForCPU(t *testing.T) {
	w := newWorld(t, func(w *world) {
		w.signals["oom_kills"], w.signals["oom_events"], w.signals["throttled_percent"] = 0, 0, 60
		w.evidence = evidence(troubleshoot.Cause{Kind: troubleshoot.CPUThrottling, Confidence: troubleshoot.Possible},
			troubleshoot.ContainerUsage{Container: "app", Throttled: new(60.0)})
	})
	node := func(name, cpu string, ready corev1.ConditionStatus) corev1.Node {
		return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)}, Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi"), corev1.ResourceCPU: resource.MustParse(cpu)},
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}},
		}}
	}
	api := collecttest.New(t)
	api.Nodes(node("a", "600m", corev1.ConditionTrue), node("b", "8", corev1.ConditionFalse))
	w.east.SendNodes(t, api, time.Now())
	x := w.again()
	assert.Equal(t, "NodeTooSmall", x.Reason, x.Message)
	assert.Contains(t, x.Message, "750m of CPU")
	assert.Contains(t, x.Message, "600m")
}

func TestFollow(t *testing.T) {
	r := &row{reason: "OOMKilled", message: "It was killed", proposal: proposal{After: limits("", "615Mi")}}
	for name, tt := range map[string]struct {
		change history.Change
		waits  bool
		want   bool
		state  State
		says   string
	}{
		"written now":   {change: history.Change{Proposed: true}, want: true, state: AlreadyOpen, says: "is writing"},
		"waits":         {change: history.Change{Proposed: true, WaitingFor: &history.Wait{Message: "it is away"}}, waits: true, want: true, state: AlreadyOpen, says: "it is away. Sartor tries it again"},
		"waits quietly": {change: history.Change{Proposed: true, WaitingFor: &history.Wait{}}, want: true, state: AlreadyOpen, says: "can't be written to"},
		"given up":      {change: history.Change{Withdrawn: &history.Withdrawal{}, Record: autoscalingv1alpha1.ChangeRecord{Written: limits("", "615Mi")}}},
		"has less":      {change: history.Change{Record: autoscalingv1alpha1.ChangeRecord{State: "open", Written: limits("", "520Mi")}}},
		"open":          {change: history.Change{Record: autoscalingv1alpha1.ChangeRecord{State: "open", Written: limits("", "615Mi")}}, want: true, state: AlreadyOpen, says: "It was killed"},
	} {
		t.Run(name, func(t *testing.T) {
			x := &Fix{}
			require.Equal(t, tt.want, x.follow(&tt.change, r, tt.waits))
			assert.Equal(t, tt.state, x.State)
			assert.True(t, strings.Contains(x.Message, tt.says), x.Message)
		})
	}
}

// slow is a Git server that answers when it is told to, once it is busy.
type slow struct {
	*fakegit.Provider
	busy   atomic.Bool
	answer chan struct{}
}

func (p *slow) FindOpenPullRequest(ctx context.Context, repository, head, base string) (*provider.PullRequest, error) {
	if p.busy.Load() {
		<-p.answer
	}
	return p.Provider.FindOpenPullRequest(ctx, repository, head, base)
}

// TestFix_SlowGit has a caller that gets the change before its pull request is open.
func TestFix_SlowGit(t *testing.T) {
	git := &slow{answer: make(chan struct{})}
	w := newWorld(t, func(w *world) { git.Provider = w.git; w.provider = git })
	x := w.ready()
	git.busy.Store(true)
	w.wait = time.Second
	c, err := w.propose(w.Fixer, "somebody", x.Version)
	require.NoError(t, err)
	assert.Equal(t, history.Proposed, c.Phase())
	assert.Equal(t, "somebody", c.RequestedBy.Name)
	assert.Empty(t, w.git.PullRequests())

	// Until the proposal is there, nobody knows what becomes of it.
	w.without("change_proposals", func() {
		_, err = w.propose(w.Fixer, "somebody else", x.Version)
		require.Error(t, err)
	})
	close(git.answer)
	require.Eventually(t, func() bool { return w.fix().Change != "" }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, c.ID, w.fix().Change)
	assert.Len(t, w.git.PullRequests(), 1)
}

func TestFix_Busy(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	w.wait = 10 * time.Millisecond
	w.exec(`UPDATE alert_fixes SET proposal = jsonb_set(proposal, '{asked}', jsonb_build_object('by', '{"kind": "apiKey", "id": "a"}'::jsonb, 'at', now()))`)
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.ErrorIs(t, err, ErrBusy)
}

// TestFix_MetricsAway keeps the fix that is known, and has none when there wasn't one.
func TestFix_MetricsAway(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	w.agents.Connect("east", "http://127.0.0.1:1")
	assert.Equal(t, x.Version, w.again().Version)
	assert.NotZero(t, w.number("SELECT count(*) FROM jobs WHERE kind = $1 AND run_at > now()", jobKind), "it looks again")

	w.exec("DELETE FROM alert_fixes")
	away := w.again()
	assert.Equal(t, NotPossible, away.State)
	assert.NotEmpty(t, away.Message)
	w.agents.Connect("east", w.metrics)
	assert.Equal(t, x.After, w.ready().After)
}

// TestFix_NodesUnreadable can't tell whether a node is big enough.
func TestFix_NodesUnreadable(t *testing.T) {
	w := newWorld(t)
	w.without("node_snapshots", func() { assert.Equal(t, Pending, w.again().State) })

	w.exec("INSERT INTO node_snapshots (cluster_id, collected_at, partial, facts) SELECT cluster_id, now(), false, 'nothing' FROM agents")
	x := w.again()
	assert.Equal(t, NotPossible, x.State)
	assert.Equal(t, "Unavailable", x.Reason)
	w.exec("DELETE FROM node_snapshots")
	w.ready()
}

func TestFix_DatabaseAway(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	proxy := databasetest.NewProxy(t, w.url)
	other := w.server(databasetest.Connect(t, proxy.URL))
	proxy.Cut()
	_, err := w.propose(other, "somebody", x.Version)
	require.Error(t, err)
	require.Error(t, other.work(t.Context(), &jobs.Lease{Key: alertID}))
	require.Error(t, other.look(t.Context()))
	assert.Zero(t, w.git.Commits())
	assert.Equal(t, x.Version, w.fix().Version)
}

// lost is a Git server that opens a pull request just before the database goes away.
type lost struct {
	*fakegit.Provider
	opened func()
}

func (p *lost) CreatePullRequest(ctx context.Context, r provider.CreatePRRequest) (*provider.PullRequest, error) {
	pr, err := p.Provider.CreatePullRequest(ctx, r)
	p.opened()
	return pr, err
}

// TestFix_Lost finds the pull request again that couldn't be saved.
func TestFix_Lost(t *testing.T) {
	for _, tables := range [][]string{{"changes"}, {"changes", "change_proposals"}} {
		t.Run(strings.Join(tables, " and "), func(t *testing.T) { testLost(t, tables) })
	}
}

func testLost(t *testing.T, tables []string) {
	git := &lost{}
	w := newWorld(t, func(w *world) { git.Provider = w.git; w.provider = git })
	x := w.ready()
	git.opened = func() {
		for _, table := range tables {
			w.exec("ALTER TABLE " + table + " RENAME TO away_" + table)
		}
	}
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.Error(t, err)
	for _, table := range tables {
		w.exec("ALTER TABLE away_" + table + " RENAME TO " + table)
	}
	require.Len(t, w.git.PullRequests(), 1)

	found := w.again()
	if found.State == Ready {
		_, err = w.propose(w.Fixer, "somebody", found.Version)
		require.NoError(t, err)
		found = w.again()
	}
	assert.Equal(t, AlreadyOpen, found.State, found.Message)
	c, err := w.change(t.Context(), found.Change)
	require.NoError(t, err)
	require.NotNil(t, c)
	assert.True(t, carries(&c.Record, found.After), "%+v", c.Record.Written)
	assert.Len(t, w.git.PullRequests(), 1)
	assert.Equal(t, 1, w.git.Commits())
}
