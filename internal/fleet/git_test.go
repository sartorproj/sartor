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
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/store"
)

const manifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
        - name: app
          resources:
            requests:
              cpu: 200m
              memory: 1Gi
`

// git makes the servers of f write to the returned provider.
func (f *fixture) git() *fakegit.Provider {
	git := fakegit.New("main", map[string]string{"east.yaml": manifest, "west.yaml": manifest})
	git.ReportCreatedAt = true
	f.atelier.Spec.GitProvider = autoscalingv1alpha1.GitProviderConfig{
		Type: autoscalingv1alpha1.GitProviderGitHub, SecretRef: corev1.SecretReference{Name: "git"},
	}
	f.atelier.Spec.PRSettings = &autoscalingv1alpha1.PRSettingsConfig{BaseBranch: "main", BranchPrefix: "sartor/"}
	f.gitProvider = git
	return git
}

// written returns a Tailoring whose workload is in a file.
func written(name, path string) *autoscalingv1alpha1.Tailoring {
	tl := tailoring(name)
	tl.Spec.WriteBack.Repository, tl.Spec.WriteBack.Path = "https://github.com/acme/apps", path
	return tl
}

// track runs the checks of pull requests of a server.
func (f *fixture) track(server *Fleet) {
	ctx, cancel := context.WithCancel(f.t.Context())
	var running sync.WaitGroup
	running.Go(func() {
		p := server.pullRequests()
		p.Poll = 5 * time.Millisecond
		jobs.NewRunner(server.DB, logr.Discard()).RunPool(ctx, p)
	})
	f.t.Cleanup(func() { cancel(); running.Wait() })
}

// syncAlways keeps the jobs up to date.
func (f *fixture) syncAlways(server *Fleet) {
	ctx, cancel := context.WithCancel(f.t.Context())
	var running sync.WaitGroup
	running.Go(func() {
		for ctx.Err() == nil {
			_ = server.selectWorkloads(ctx, server.DB.InTx)
			_ = server.syncJobs(ctx)
			_ = server.handOver(ctx)
			time.Sleep(20 * time.Millisecond)
		}
	})
	f.t.Cleanup(func() { cancel(); running.Wait() })
}

func (f *fixture) texts(sql string) (list []string) {
	f.t.Helper()
	require.NoError(f.t, f.db.Query(f.t.Context(), func(rows pgx.Rows) error {
		var text string
		err := rows.Scan(&text)
		list = append(list, text)
		return err
	}, sql))
	return list
}

func (f *fixture) proposals() []history.Change {
	f.t.Helper()
	return f.changes(history.Proposed)
}

func (f *fixture) changes(phase history.Phase) []history.Change {
	f.t.Helper()
	list, err := history.NewReader(f.db).Changes(f.t.Context(), history.ChangeQuery{Filter: history.Filter{Scope: access.Everything()}, Phases: []history.Phase{phase}, Limit: 10})
	require.NoError(f.t, err)
	return list
}

func (f *fixture) waitForPR(cluster *fleettest.Cluster) *autoscalingv1alpha1.TailoringStatus {
	f.t.Helper()
	var s *autoscalingv1alpha1.TailoringStatus
	f.eventually(func() bool { s = f.status(cluster, "api"); return s != nil && s.PRNumber != 0 }, "no pull request")
	return s
}

// TestGit_TwoClusters has the same workload in two clusters and one repository, and
// two servers.
func TestGit_TwoClusters(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
	west := f.cluster("west", usage(0.1), written("api", "west.yaml"), deployment("api"), namespaceObject())
	for range 2 {
		server := f.server(f.db)
		f.syncAlways(server)
		f.analyze(server)
		f.track(server)
	}
	for _, c := range []*fleettest.Cluster{east, west} {
		s := f.waitForPR(c)
		assert.Equal(t, "sartor/"+c.Name+"_payments_deployment_api", s.BranchName)
		content, ok := git.File(s.BranchName, c.Name+".yaml")
		require.True(t, ok)
		assert.Contains(t, content, "cpu: 120m")
		pr := git.PullRequests()[s.PRNumber-1]
		assert.Contains(t, pr.Title, "payments/api in "+c.Name)
		assert.Contains(t, pr.Body, "`Deployment/api` in namespace `payments`, cluster `"+c.Name+"`")
	}
	assert.Len(t, git.PullRequests(), 2)
	assert.Empty(t, f.proposals())
	assert.Equal(t, []string{"sartor", "sartor"}, f.texts("SELECT requested_by->>'name' FROM changes"))
	assert.Len(t, f.texts("SELECT id FROM audit_events WHERE action = 'change.opened'"), 2, "they are there at once")

	// What becomes of it is also found out while the agent is away.
	f.agents.Disconnect("east")
	east.Set(t, "closed_at = now()")
	git.MergePR(f.status(east, "api").PRNumber, time.Now(), "abc")
	git.SetPRState(f.status(west, "api").PRNumber, provider.StateClosed, false, engine.SartorIgnoreLabel)
	f.eventually(func() bool {
		f.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request' AND leased_until IS NULL")
		return f.status(east, "api").PRState == autoscalingv1alpha1.PRStateMerged && f.status(west, "api").Ignored
	}, "nobody noticed")

	assert.Len(t, f.texts("SELECT id FROM audit_events WHERE action IN ('change.merged', 'change.closed')"), 2)
	f.eventually(func() bool { return f.count("jobs WHERE kind = 'track-pull-request'") == 1 }, "a merged one doesn't change any more")
}

// TestGit_DatabaseAway loses the database at every message after an analysis has
// begun. There is never a second pull request.
func TestGit_DatabaseAway(t *testing.T) {
	for n := 1; n <= 60; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := f.git()
			proxy := databasetest.NewProxy(t, f.url)
			metrics := usage(0.1)
			var once sync.Once
			metrics.Before = func(http.ResponseWriter, string) bool {
				once.Do(func() {
					proxy.CutAt(n)
					time.AfterFunc(700*time.Millisecond, proxy.Restore)
				})
				return false
			}
			east := f.cluster("east", metrics, written("api", "east.yaml"), deployment("api"), namespaceObject())
			server := f.server(databasetest.Connect(t, proxy.URL))
			f.sync(server)
			f.analyze(server)
			f.eventually(func() bool {
				f.exec("UPDATE jobs SET run_at = now() WHERE failures > 0")
				s := f.status(east, "api")
				return s != nil && s.PRNumber != 0
			}, "no pull request")
			assert.Len(t, git.PullRequests(), 1)
			assert.Equal(t, 1, git.Commits())
			assert.Empty(t, f.proposals())
			assert.Len(t, f.texts("SELECT id FROM changes"), 1)
		})
	}
}

// TestGit_WithoutEvent has a database that can't store events. Nothing is written to Git then,
// because nobody could tell what did it.
func TestGit_WithoutEvent(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
	server := f.server(f.db)
	f.sync(server)
	f.failing("INSERT", "audit_events", func() {
		stop := f.analyze(server)
		f.waitFor(east, "api")
		stop()
		assert.Empty(t, git.PullRequests())
		assert.Zero(t, git.Commits())
		assert.Empty(t, f.proposals())
	})
	// As if it was time for the next analysis.
	f.exec("DELETE FROM tailoring_status")
	f.exec("UPDATE jobs SET run_at = now()")
	f.analyze(server)
	f.waitForPR(east)
	assert.Equal(t, []string{"change.opened/succeeded", "change.opening/started"},
		f.texts("SELECT action || '/' || result FROM audit_events WHERE action LIKE 'change.%' ORDER BY occurred_at DESC"))
	assert.Len(t, f.texts("SELECT DISTINCT operation_id || (object->>'id') FROM audit_events WHERE action LIKE 'change.%'"), 1, "both are about the same change")
	assert.Equal(t, f.texts("SELECT id FROM changes"), f.texts("SELECT DISTINCT operation_id FROM audit_events WHERE action LIKE 'change.%'"))
}

// crashing is a Git provider whose server dies right after it has opened a pull request.
type crashing struct {
	*fakegit.Provider
	died chan struct{}
}

func (p crashing) CreatePullRequest(ctx context.Context, req provider.CreatePRRequest) (*provider.PullRequest, error) {
	pr, err := p.Provider.CreatePullRequest(ctx, req)
	close(p.died)
	<-ctx.Done()
	return pr, errors.Join(err, ctx.Err())
}

func TestGit_Crash(t *testing.T) {
	for name, tt := range map[string]struct {
		meanwhile func(*fakegit.Provider)
		state     autoscalingv1alpha1.PRState
		commits   int
	}{
		"open":   {func(*fakegit.Provider) {}, autoscalingv1alpha1.PRStateOpen, 1},
		"closed": {func(git *fakegit.Provider) { git.SetPRState(1, provider.StateClosed, false) }, autoscalingv1alpha1.PRStateClosed, 1},
		"merged": {func(git *fakegit.Provider) { git.SetPRState(1, "", true) }, autoscalingv1alpha1.PRStateMerged, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := f.git()
			dying := crashing{git, make(chan struct{})}
			f.gitProvider = dying
			east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
			first := f.server(f.db)
			f.sync(first)
			stop := f.analyze(first)
			<-dying.died
			require.Len(t, f.proposals(), 1)
			assert.Nil(t, f.proposals()[0].WaitingFor)
			// Another server takes over, and the first one can't save anything any more.
			f.exec("UPDATE jobs SET run_at = now() + interval '1 hour', attempt = attempt + 1")
			stop()
			require.Nil(t, f.status(east, "api"))
			f.exec("UPDATE jobs SET leased_until = NULL, run_at = now()")

			tt.meanwhile(git)
			f.gitProvider = git
			second := f.server(f.db)
			f.analyze(second)
			f.waitForPR(east)
			f.sync(second)
			f.track(second)
			f.eventually(func() bool { return f.status(east, "api").PRState == tt.state }, "the state is wrong")
			assert.Len(t, git.PullRequests(), 1)
			assert.Equal(t, tt.commits, git.Commits())
			assert.Empty(t, f.proposals())
		})
	}
}

// faulty is a Git provider that answers with an error at first.
type faulty struct {
	*fakegit.Provider
	err   *atomic.Pointer[error]
	asked *atomic.Int32
}

func (p faulty) FindOpenPullRequest(ctx context.Context, repository, head, base string) (*provider.PullRequest, error) {
	p.asked.Add(1)
	if err := p.err.Load(); err != nil {
		return nil, *err
	}
	return p.Provider.FindOpenPullRequest(ctx, repository, head, base)
}

func (p faulty) GetPullRequestByBranch(ctx context.Context, repository, branch string) (*provider.PullRequest, error) {
	if err := p.err.Load(); err != nil {
		p.asked.Add(1)
		return nil, *err
	}
	return p.Provider.GetPullRequestByBranch(ctx, repository, branch)
}

func (p faulty) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	if err := p.err.Load(); err != nil {
		p.asked.Add(1)
		return nil, *err
	}
	return p.Provider.GetFileContent(ctx, repository, path, ref)
}

// TestGit_ControllerPullRequest has one that a controller opened, for this workload or
// that of the same name in another cluster.
func TestGit_ControllerPullRequest(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	openedOn(t, git, controllerBranch)
	east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
	f.cluster("west", nil, written("api", "west.yaml"))
	server := f.server(f.db)
	f.sync(server)
	stop := f.analyze(server)
	ready := readyCondition(t, f.waitFor(east, "api"))
	stop()
	assert.Equal(t, engine.ReasonControllerPullRequest, ready.Reason)
	assert.Contains(t, ready.Message, "Merge or close it")
	assert.Zero(t, git.Commits())
	require.Len(t, f.proposals(), 1)
	proposal := f.proposals()[0]
	assert.Equal(t, history.WaitController, proposal.WaitingFor.Code)

	git.SetPRState(1, provider.StateClosed, false)
	server = f.server(f.db)
	server.Now = func() time.Time { return time.Now().Add(7 * time.Hour) }
	f.exec("UPDATE jobs SET run_at = now()")
	f.analyze(server)
	assert.Equal(t, 2, f.waitForPR(east).PRNumber)
	assert.Equal(t, []string{proposal.ID}, f.texts("SELECT id FROM changes"), "it is the same change")
	assert.Equal(t, []string{proposal.ID}, f.texts("SELECT object->>'id' FROM audit_events WHERE action = 'change.opened'"))
}

// A controller has left a pull request in the cluster of the server, which has no
// agent there. The agent that comes later doesn't make it disappear.
func TestFleet_ChangesWithoutAgent(t *testing.T) {
	f := newFixture(t)
	f.git()
	api := written("api", "server.yaml")
	api.UID = "api"
	api.Status = autoscalingv1alpha1.TailoringStatus{
		PRNumber: 1, PRUrl: "https://github.com/acme/apps/pull/1", PRState: autoscalingv1alpha1.PRStateOpen,
		Changes: []autoscalingv1alpha1.ChangeRecord{{
			Provider: "github", PRNumber: 1, PRUrl: "https://github.com/acme/apps/pull/1", State: provider.StateOpen, CreatedAt: metav1.Now(),
		}},
	}
	f.own = append(f.own, api)
	f.cluster("east", nil, deployment("api"), namespaceObject())
	server := f.server(f.db)
	list, err := server.Unrecorded(t.Context())
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.NoError(t, f.db.InTx(t.Context(), func(tx pgx.Tx) error {
		return history.RecordTailoring(t.Context(), tx, &list[0], store.ClusterOf(&list[0]), nil)
	}))
	want := []string{history.ChangesOf(api, "server")[0].ID}
	assert.Equal(t, want, f.texts("SELECT id FROM changes"))

	f.cluster("server", nil, written("api", "server.yaml"), deployment("api"), namespaceObject())
	list, err = server.Unrecorded(t.Context())
	require.NoError(t, err)
	assert.Empty(t, list)
	opened := f.changes(history.Opened)
	require.Len(t, opened, 1)
	assert.Equal(t, want[0], opened[0].ID)
}

func TestGit_RateLimit(t *testing.T) {
	f := newFixture(t)
	git := faulty{f.git(), &atomic.Pointer[error]{}, &atomic.Int32{}}
	reset := time.Now().Add(20 * time.Minute)
	git.err.Store(new(error(&provider.RateLimitError{ResetAt: reset, Err: errors.New("too many requests")})))
	f.gitProvider = git
	east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
	server := f.server(f.db)
	f.sync(server)
	stop := f.analyze(server)
	s := f.waitFor(east, "api")
	stop()
	assert.Equal(t, engine.ReasonWriteBackFailed, readyCondition(t, s).Reason)
	assert.WithinDuration(t, reset, s.NextAnalysisTime.Time, 5*time.Second)
	asked := git.asked.Load()
	list := f.proposals()
	require.Len(t, list, 1)
	assert.Equal(t, history.WaitRateLimit, list[0].WaitingFor.Code)
	assert.WithinDuration(t, reset, *list[0].WaitingFor.Until, 5*time.Second)
	require.Len(t, list[0].Record.Written, 1)
	assert.Equal(t, "120m", list[0].Record.Written[0].Requests.CPU.String())

	// It counts for all clusters and servers.
	west := f.cluster("west", usage(0.1), written("api", "west.yaml"), deployment("api"), namespaceObject())
	other := f.server(f.db)
	f.sync(other)
	stop = f.analyze(other)
	f.waitFor(west, "api")
	stop()
	assert.Equal(t, asked, git.asked.Load(), "nobody asks during the pause")
	assert.Len(t, f.proposals(), 2)

	git.err.Store(nil)
	later := f.server(f.db)
	later.Now = func() time.Time { return time.Now().Add(21 * time.Minute) }
	f.exec("UPDATE jobs SET run_at = now()")
	f.analyze(later)
	f.waitForPR(east)
	f.waitForPR(west)
	assert.Empty(t, f.proposals())
}

func TestGit_ProviderFails(t *testing.T) {
	for name, tt := range map[string]struct {
		err  error
		code string
	}{
		"slow":    {context.DeadlineExceeded, history.WaitUnavailable},
		"refused": {errors.New("the token may not do this"), history.WaitRefused},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := faulty{f.git(), &atomic.Pointer[error]{}, &atomic.Int32{}}
			git.err.Store(&tt.err)
			f.gitProvider = git
			s := f.analyzedOnce(written("api", "east.yaml"), deployment("api"), namespaceObject())
			assert.Contains(t, readyCondition(t, s).Message, tt.err.Error())
			require.Len(t, f.proposals(), 1)
			assert.Equal(t, tt.code, f.proposals()[0].WaitingFor.Code)
			assert.Equal(t, "120m", cpuRequest(t, s))
		})
	}
}

// TestGit_NotAllowedAnyMore changes something in the middle of an analysis.
func TestGit_NotAllowedAnyMore(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*fixture, *fleettest.Cluster)
		reason string
	}{
		"a policy":    {func(f *fixture, _ *fleettest.Cluster) { f.policy("all", `{"priority": 1, "mode": "recommend"}`) }, "RecommendOnly"},
		"an override": {func(f *fixture, _ *fleettest.Cluster) { f.override(`{"paused": true}`) }, "Paused"},
		"an older Tailoring": {func(f *fixture, c *fleettest.Cluster) {
			older := written("older", "east.yaml")
			older.Spec.Target.Name = "api"
			older.CreationTimestamp = metav1.NewTime(time.Now().Add(-24 * time.Hour))
			api := written("api", "east.yaml")
			api.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
			c.Send(f.t, older, api, deployment("api"), namespaceObject())
		}, engine.ReasonSuperseded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := f.git()
			metrics := usage(0.1)
			var once sync.Once
			var east *fleettest.Cluster
			metrics.Before = func(http.ResponseWriter, string) bool {
				once.Do(func() { tt.change(f, east) })
				return false
			}
			api := written("api", "east.yaml")
			api.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
			east = f.cluster("east", metrics, api, deployment("api"), namespaceObject())
			server := f.server(f.db)
			f.sync(server)
			f.analyze(server)
			assert.Equal(t, tt.reason, readyCondition(t, f.waitFor(east, "api")).Reason)
			assert.Empty(t, git.PullRequests())
			assert.Empty(t, f.proposals())
		})
	}
}

// TestGit_AgentAway has a Tailoring in one cluster for a workload in another.
func TestGit_AgentAway(t *testing.T) {
	remote := written("api", "east.yaml")
	remote.Spec.Target.Cluster = "west"
	t.Run("of the Tailoring", func(t *testing.T) {
		f := newFixture(t)
		git := f.git()
		east := f.cluster("east", nil, remote)
		f.cluster("west", usage(0.1), deployment("api"), namespaceObject())
		east.Set(t, "closed_at = now()")
		server := f.server(f.db)
		f.sync(server)
		f.analyze(server)
		assert.Equal(t, "ClusterUnavailable", readyCondition(t, f.waitFor(east, "api")).Reason)
		assert.Empty(t, git.Calls)
		require.Len(t, f.proposals(), 1)
		assert.Equal(t, history.WaitCluster, f.proposals()[0].WaitingFor.Code)
	})
	t.Run("of the workload", func(t *testing.T) {
		f := newFixture(t)
		git := f.git()
		metrics := usage(0.1)
		east := f.cluster("east", nil, remote)
		var west *fleettest.Cluster
		metrics.Before = func(http.ResponseWriter, string) bool { west.Set(t, "closed_at = now()"); return false }
		west = f.cluster("west", metrics, deployment("api"), namespaceObject())
		server := f.server(f.db)
		f.sync(server)
		f.analyze(server)
		f.eventually(func() bool { return f.count("jobs WHERE failures > 0") == 1 }, "it went on")
		assert.Nil(t, f.status(east, "api"), "it may be about old values")
		assert.Empty(t, git.Calls)
	})
}

// TestGit_OpenPullRequest changes things while a pull request is open.
func TestGit_OpenPullRequest(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	metrics := usage(0.1)
	api := written("api", "east.yaml")
	east := f.cluster("east", metrics, api, deployment("api"), namespaceObject())
	server := f.server(f.db)
	f.sync(server)
	stop := f.analyze(server)
	f.waitForPR(east)
	stop()

	// after returns the status after an analysis at a later time.
	after := func(later time.Duration) *autoscalingv1alpha1.TailoringStatus {
		t.Helper()
		before := f.status(east, "api").LastAnalysis.Timestamp
		s := f.server(f.db)
		s.Now = func() time.Time { return time.Now().Add(later) }
		f.sync(s)
		f.exec("UPDATE jobs SET run_at = now()")
		stop := f.analyze(s)
		defer stop()
		f.eventually(func() bool { return f.status(east, "api").LastAnalysis.Timestamp != before }, "no analysis")
		return f.status(east, "api")
	}
	metrics.CPU = 0.05
	assert.Equal(t, "CooldownActive", readyCondition(t, after(7*time.Hour)).Reason)
	assert.Equal(t, 1, git.Commits())

	f.policy("all", `{"priority": 1, "mode": "recommend"}`)
	assert.Equal(t, "RecommendOnly", readyCondition(t, after(20*24*time.Hour)).Reason)
	assert.Equal(t, 1, git.Commits())
	f.exec("DELETE FROM policies")

	assert.Equal(t, "Ready", readyCondition(t, after(30*24*time.Hour)).Reason)
	assert.Equal(t, 2, git.Commits())
	assert.Len(t, git.PullRequests(), 1)

	f.sync(server)
	assert.Equal(t, 1, f.count("jobs WHERE kind = 'track-pull-request'"))
	paused := written("api", "east.yaml")
	paused.Spec.Paused = true
	east.Send(t, paused, deployment("api"), namespaceObject())
	f.sync(server)
	assert.Zero(t, f.count("jobs WHERE kind = 'track-pull-request'"), "it has nothing to do with Git")
	east.Send(t, deployment("api"), namespaceObject())
	f.sync(server)
	assert.Zero(t, f.count("jobs"))
	assert.Equal(t, 1, f.count("changes"), "it is still in the history")
	assert.Equal(t, provider.StateOpen, git.PullRequests()[0].State)
}

// TestGit_ByPeople has people who change or close a pull request.
func TestGit_ByPeople(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	metrics := usage(0.1)
	east := f.cluster("east", metrics, written("api", "east.yaml"), deployment("api"), namespaceObject())
	var later atomic.Int64
	server := f.server(f.db)
	server.Now = func() time.Time { return time.Now().Add(time.Duration(later.Load())) }
	f.syncAlways(server)
	f.analyze(server)
	f.track(server)
	again := func() {
		t.Helper()
		later.Add(int64(30 * 24 * time.Hour))
		before := f.status(east, "api").LastAnalysis.Timestamp
		f.eventually(func() bool {
			// The job of the last analysis can still be running, and sets its next time at the end.
			f.exec("UPDATE jobs SET run_at = now() WHERE kind = 'analyze' AND leased_until IS NULL")
			return f.status(east, "api").LastAnalysis.Timestamp != before
		}, "no analysis")
	}
	branch := f.waitForPR(east).BranchName
	git.SetFile(branch, "east.yaml", strings.Replace(manifest, "name: api", "name: api\n  labels: {by: a-person}", 1))
	metrics.CPU = 0.05
	again()
	content, _ := git.File(branch, "east.yaml")
	assert.Contains(t, content, "by: a-person", "what people changed stays")
	assert.Len(t, git.PullRequests(), 1)
	assert.Equal(t, 1, f.count("changes"))

	git.SetPRState(1, provider.StateClosed, false, engine.SartorIgnoreLabel)
	f.eventually(func() bool {
		f.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request' AND leased_until IS NULL")
		return f.status(east, "api").Ignored
	}, "nobody noticed")
	commits := git.Commits()
	metrics.CPU = 0.02
	for range 2 {
		again()
		assert.True(t, f.status(east, "api").Ignored)
	}
	assert.Len(t, git.PullRequests(), 1, "it was closed for good")
	assert.Equal(t, commits, git.Commits())
}

// healthy is usage without any problems of the pods.
func healthy(cpu float64) *fleettest.Prometheus {
	metrics := usage(cpu)
	metrics.Before = func(w http.ResponseWriter, query string) bool {
		if !strings.Contains(query, `"oom_possible"`) {
			return false
		}
		_, _ = fmt.Fprint(w, `{"status": "success", "data": {"resultType": "vector", "result": [
			{"metric": {"container": "app", "sartor_signal": "restarts"}, "value": [0, "0"]},
			{"metric": {"container": "app", "sartor_signal": "oom_possible"}, "value": [0, "0"]},
			{"metric": {"container": "app", "sartor_signal": "oom_events"}, "value": [0, "0"]},
			{"metric": {"container": "app", "sartor_signal": "requests"}, "value": [0, "1"]}]}}`)
		return true
	}
	return metrics
}

func TestGit_Verified(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	f.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration("1440h"))
	metrics := healthy(0.1)
	east := f.cluster("east", metrics, written("api", "east.yaml"), deployment("api"), namespaceObject())
	var later atomic.Int64
	server := f.server(f.db)
	server.Now = func() time.Time { return time.Now().Add(time.Duration(later.Load())) }
	server.started = time.Time{}
	f.syncAlways(server)
	f.analyze(server)
	f.track(server)
	number := f.waitForPR(east).PRNumber
	content, _ := git.File(f.status(east, "api").BranchName, "east.yaml")
	git.SetFile("main", "east.yaml", content)
	git.MergePR(number, time.Now(), "abc")
	f.eventually(func() bool {
		f.exec("UPDATE jobs SET run_at = now() WHERE leased_until IS NULL")
		return f.status(east, "api").PRState == autoscalingv1alpha1.PRStateMerged
	}, "it wasn't seen")

	phase := func(want autoscalingv1alpha1.VerificationPhase) {
		t.Helper()
		f.eventually(func() bool {
			f.exec("UPDATE jobs SET run_at = now() WHERE kind = 'analyze' AND leased_until IS NULL")
			v := f.status(east, "api").Changes[0].Verification
			return v != nil && v.CheckedAt != nil && v.Phase == want
		}, string(want))
	}
	// The agent was away for longer than a rollout may take.
	later.Store(int64(10 * 24 * time.Hour))
	phase(autoscalingv1alpha1.VerificationAwaitingRollout)

	rolledOut := deployment("api")
	resources := &rolledOut.Spec.Template.Spec.Containers[0].Resources
	want := f.status(east, "api").Changes[0].Written[0].Requests
	resources.Requests[corev1.ResourceCPU], resources.Requests[corev1.ResourceMemory] = *want.CPU, *want.Memory
	east.Send(t, written("api", "east.yaml"), rolledOut, namespaceObject())
	later.Add(int64(7 * time.Hour))
	phase(autoscalingv1alpha1.VerificationObserving)
	assert.NotNil(t, f.status(east, "api").Changes[0].RolledOutAt)
	later.Add(int64(80 * time.Hour))
	phase(autoscalingv1alpha1.VerificationVerified)
	assert.Equal(t, []string{"change.merged", "change.opened", "change.opening", "change.verified"}, f.texts("SELECT DISTINCT action FROM audit_events WHERE action LIKE 'change.%' ORDER BY 1"))
	assert.Len(t, git.PullRequests(), 1)
}

// unavailable is an answer that says to try later.
type unavailable struct{}

func (unavailable) Error() string   { return "Git isn't available" }
func (unavailable) HTTPStatus() int { return 503 }

// TestGit_CrashWithoutWrite has a server that dies while it writes, and an analysis
// after that which doesn't write. What became of the pull request is known anyway.
func TestGit_CrashWithoutWrite(t *testing.T) {
	recommend := func(f *fixture, _ *fleettest.Cluster) { f.policy("p", `{"priority": 1, "mode": "recommend"}`) }
	for name, tt := range map[string]struct {
		stop      func(*fixture, *fleettest.Cluster)
		meanwhile func(*fakegit.Provider)
		away      error
		state     autoscalingv1alpha1.PRState
	}{
		"opted out, merged": {stop: func(_ *fixture, east *fleettest.Cluster) {
			east.Send(t, written("api", "east.yaml"), annotated(deployment("api"), "disabled"), namespaceObject())
		}, meanwhile: func(git *fakegit.Provider) { git.MergePR(1, time.Now(), "abc") }, state: autoscalingv1alpha1.PRStateMerged},
		"paused, open": {stop: func(_ *fixture, east *fleettest.Cluster) {
			tl := written("api", "east.yaml")
			tl.Spec.Paused = true
			east.Send(t, tl, deployment("api"), namespaceObject())
		}, state: autoscalingv1alpha1.PRStateOpen},
		"recommend only, closed": {stop: recommend, meanwhile: func(git *fakegit.Provider) {
			git.SetPRState(1, provider.StateClosed, false)
		}, state: autoscalingv1alpha1.PRStateClosed},
		"Git away at first": {stop: recommend, away: unavailable{}, state: autoscalingv1alpha1.PRStateOpen},
		"rate limit at first": {stop: recommend, away: &provider.RateLimitError{
			ResetAt: time.Now().Add(20 * time.Minute), Err: errors.New("too many requests"),
		}, state: autoscalingv1alpha1.PRStateOpen},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.exec("UPDATE audit_log SET started_at = now() - interval '1 hour'")
			git := f.git()
			dying := crashing{git, make(chan struct{})}
			f.gitProvider = dying
			east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
			first := f.server(f.db)
			f.sync(first)
			stop := f.analyze(first)
			<-dying.died
			f.exec("UPDATE jobs SET attempt = attempt + 1")
			stop()
			proposal := f.proposals()[0]
			f.exec("UPDATE jobs SET leased_until = NULL, run_at = now()")

			tt.stop(f, east)
			if tt.meanwhile != nil {
				tt.meanwhile(git)
			}
			slow := faulty{git, &atomic.Pointer[error]{}, &atomic.Int32{}}
			f.gitProvider = slow
			if tt.away != nil {
				slow.err.Store(&tt.away)
			}
			second := f.server(f.db)
			f.sync(second)
			stop = f.analyze(second)
			if tt.away != nil {
				f.waitFor(east, "api")
				stop()
				require.Len(t, f.proposals(), 1, "nobody knows yet what became of it")
				assert.Equal(t, proposal.ID, f.proposals()[0].ID)
				assert.NotNil(t, f.proposals()[0].WaitingFor)
				soon := f.texts("SELECT 'soon' FROM jobs WHERE kind = 'analyze' AND run_at < now() + interval '1 hour'")
				assert.Len(t, soon, 1, "it is asked again before the next analysis")
				slow.err.Store(nil)
				f.exec("UPDATE jobs SET run_at = now()")
				f.exec("DELETE FROM git_provider_state")
				f.analyze(second)
			}
			assert.Equal(t, tt.state, f.waitForPR(east).PRState)
			assert.Len(t, git.PullRequests(), 1)
			assert.Empty(t, f.proposals())
			assert.Zero(t, f.count("withdrawn_changes"))
			assert.Equal(t, []string{proposal.ID}, f.texts("SELECT id FROM changes"), "it is the same change")
			saved := f.status(east, "api").Changes[0]
			assert.Equal(t, proposal.Record.Written, saved.Written)
			assert.Equal(t, proposal.Record.Before, saved.Before)
			assert.Equal(t, "Deployment", saved.Target.Kind)
			assert.Equal(t, tt.state == autoscalingv1alpha1.PRStateMerged, saved.MergedAt != nil)
			assert.Len(t, f.texts("SELECT id FROM audit_events WHERE action = 'change.opened'"), 1)
		})
	}
}

// TestGit_WaitingAgain has a change that waits, is given up, and is wanted again.
func TestGit_WaitingAgain(t *testing.T) {
	f := newFixture(t)
	git := faulty{f.git(), &atomic.Pointer[error]{}, &atomic.Int32{}}
	git.err.Store(new(error(unavailable{})))
	f.gitProvider = git
	east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
	analyze := func(hours int, done func() bool) {
		server := f.server(f.db)
		server.Now = func() time.Time { return time.Now().Add(time.Duration(hours) * time.Hour) }
		f.sync(server)
		f.exec("UPDATE jobs SET run_at = now()")
		stop := f.analyze(server)
		f.eventually(done, "it isn't analyzed")
		stop()
	}
	analyze(0, func() bool { return len(f.proposals()) == 1 && f.proposals()[0].WaitingFor != nil })
	first := f.proposals()[0].ID
	analyze(24, func() bool {
		return f.status(east, "api").LastAnalysis != nil && f.count("jobs WHERE run_at > now()") == 1
	})
	assert.Equal(t, first, f.proposals()[0].ID, "it still waits")

	git.err.Store(nil)
	f.policy("p", `{"priority": 1, "mode": "recommend"}`)
	analyze(48, func() bool { return len(f.proposals()) == 0 })
	require.Len(t, f.changes(history.Withdrawn), 1)
	assert.Equal(t, first, f.changes(history.Withdrawn)[0].ID, "it can still be found")
	f.deletePolicy("p")
	analyze(72, func() bool { return f.count("changes") == 1 })
	assert.NotEqual(t, []string{first}, f.texts("SELECT id FROM changes"), "it is another change")
	assert.Len(t, f.changes(history.Withdrawn), 1)
}

// unfinished returns a proposal whose write a server didn't survive, for the workload api
// in the cluster east.
func (f *fixture) unfinished(git *fakegit.Provider) history.Change {
	f.t.Helper()
	dying := crashing{git, make(chan struct{})}
	f.gitProvider = dying
	first := f.server(f.db)
	f.sync(first)
	stop := f.analyze(first)
	<-dying.died
	f.exec("UPDATE jobs SET attempt = attempt + 1")
	stop()
	f.exec("UPDATE jobs SET leased_until = NULL, run_at = now()")
	f.gitProvider = git
	require.Len(f.t, f.proposals(), 1)
	return f.proposals()[0]
}

// TestGit_CrashVerified follows a pull request that nobody knew until its change is live.
func TestGit_CrashVerified(t *testing.T) {
	for name, tt := range map[string]struct {
		objects []client.Object
		result  string
	}{
		"Tailoring": {[]client.Object{written("api", "east.yaml")}, "api"},
		"policy":    {nil, unnamed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			git := f.git()
			if tt.objects == nil {
				f.policy("all", forAll)
				f.override(inGit)
			}
			east := f.cluster("east", healthy(0.1), append(tt.objects, deployment("api"), namespaceObject())...)
			proposal := f.unfinished(git)
			git.MergePR(1, time.Now(), "abc")

			live := annotated(deployment("api"), "disabled")
			for _, w := range proposal.Record.Written {
				for name, value := range map[corev1.ResourceName]*resource.Quantity{
					corev1.ResourceCPU: w.Requests.CPU, corev1.ResourceMemory: w.Requests.Memory,
				} {
					if value != nil {
						live.Spec.Template.Spec.Containers[0].Resources.Requests[name] = *value
					}
				}
			}
			east.Send(t, append(tt.objects, live, namespaceObject())...)
			for _, hours := range []int{0, 24, 48, 72, 96} {
				server := f.server(f.db)
				server.Now = func() time.Time { return time.Now().Add(time.Duration(hours) * time.Hour) }
				f.sync(server)
				f.exec("UPDATE jobs SET run_at = now()")
				stop := f.analyze(server)
				f.eventually(func() bool {
					return f.count("jobs WHERE kind = 'analyze' AND run_at > now() AND leased_until IS NULL") == 1
				}, "no analysis")
				stop()
			}
			s := f.status(east, tt.result)
			require.Len(t, s.Changes, 1)
			assert.Equal(t, proposal.ID, s.Changes[0].ID)
			assert.Equal(t, history.Verified, history.PhaseOf(&s.Changes[0]), "%+v", s.Changes[0].Verification)
			assert.Len(t, git.PullRequests(), 1)
		})
	}
}

// TestGit_CrashElsewhere has a Tailoring that names another repository after the crash.
func TestGit_CrashElsewhere(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
	proposal := f.unfinished(git)
	git.SetPRState(1, provider.StateClosed, false, engine.SartorIgnoreLabel)
	moved := written("api", "east.yaml")
	moved.Spec.WriteBack.Repository = "sartorproj/other"
	east.Send(t, moved, deployment("api"), namespaceObject())

	away := faulty{git, &atomic.Pointer[error]{}, &atomic.Int32{}}
	away.err.Store(new(error(unavailable{})))
	f.gitProvider = away
	server := f.server(f.db)
	f.sync(server)
	stop := f.analyze(server)
	f.waitFor(east, "api")
	stop()
	assert.Equal(t, history.WaitUnavailable, f.proposals()[0].WaitingFor.Code)
	assert.Equal(t, []string{proposal.Record.Target.Name}, f.texts("SELECT record->'target'->>'name' FROM change_proposals WHERE repository NOT LIKE '%other'"),
		"it isn't replaced before Git was asked")

	away.err.Store(nil)
	f.exec("UPDATE jobs SET run_at = now()")
	f.analyze(server)
	s := f.waitForPR(east)
	assert.True(t, s.Ignored, "what somebody decided counts")
	assert.Equal(t, proposal.ID, s.Changes[0].ID)
}

// TestGit_CrashNothing has a pull request on the branch that isn't from the write.
func TestGit_CrashNothing(t *testing.T) {
	for name, change := range map[string]func(*fixture, *fakegit.Provider){
		"older": func(f *fixture, _ *fakegit.Provider) {
			f.exec("UPDATE change_proposals SET created_at = now() + interval '1 hour'")
		},
		"another branch": func(f *fixture, _ *fakegit.Provider) { f.exec("UPDATE change_proposals SET branch = 'other'") },
		"another workload": func(f *fixture, _ *fakegit.Provider) {
			f.exec(`UPDATE change_proposals SET record = jsonb_set(record::jsonb, '{target,name}', '"web"')`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			git := f.git()
			east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
			proposal := f.unfinished(git)
			change(f, git)
			f.policy("p", `{"priority": 1, "mode": "recommend"}`)
			server := f.server(f.db)
			f.sync(server)
			f.analyze(server)
			f.waitFor(east, "api")
			f.eventually(func() bool { return len(f.changes(history.Withdrawn)) == 1 }, "it isn't given up")
			assert.Equal(t, proposal.ID, f.changes(history.Withdrawn)[0].ID)
			assert.Zero(t, f.status(east, "api").PRNumber)
		})
	}
}

// TestGit_CrashAfterFound has a server that also dies after it has saved what it found.
func TestGit_CrashAfterFound(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
	f.unfinished(git)
	f.exec("CREATE TABLE kept AS SELECT * FROM change_proposals")
	server := f.server(f.db)
	stop := f.analyze(server)
	f.waitForPR(east)
	f.eventually(func() bool { return f.status(east, "api").LastAnalysis != nil }, "no analysis")
	stop()
	require.Empty(t, f.proposals())
	f.exec("INSERT INTO change_proposals SELECT * FROM kept")
	f.exec("UPDATE jobs SET run_at = now(), leased_until = NULL")
	f.analyze(f.server(f.db))
	f.eventually(func() bool { return len(f.proposals()) == 0 }, "it stays")
	assert.Len(t, f.status(east, "api").Changes, 1)
	assert.Empty(t, f.changes(history.Withdrawn))
}
