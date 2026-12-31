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
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
)

// limitedGit has two servers, whose time can be changed, and a workload in each of
// several clusters. Git refuses everything until accept is called.
type limitedGit struct {
	*fixture
	git      faulty
	now      atomic.Pointer[time.Time]
	servers  []*Fleet
	clusters []*fleettest.Cluster
}

func newLimitedGit(t *testing.T, jitter func(*autoscalingv1alpha1.Tailoring) float64) *limitedGit {
	l := &limitedGit{fixture: newFixture(t)}
	l.git = faulty{l.fixture.git(), &atomic.Pointer[error]{}, &atomic.Int32{}}
	l.gitProvider = l.git
	l.now.Store(new(time.Now().Truncate(time.Second)))
	for i := range 4 {
		name := fmt.Sprintf("cluster-%d", i)
		api := written("api", "east.yaml")
		api.UID = types.UID(name)
		l.clusters = append(l.clusters, l.cluster(name, usage(0.1), api, deployment("api"), namespaceObject()))
	}
	for range 2 {
		s := l.server(l.db)
		s.Now, s.Jitter = func() time.Time { return *l.now.Load() }, jitter
		s.started = time.Time{} // The first analyses aren't spread.
		l.servers = append(l.servers, s)
	}
	l.sync(l.servers[0])
	return l
}

func (l *limitedGit) at(t time.Time) { l.now.Store(&t) }

// refuse lets Git answer that it accepts requests again at reset.
func (l *limitedGit) refuse(reset time.Time) {
	l.git.err.Store(new(error(&provider.RateLimitError{ResetAt: reset, Err: errors.New("too many requests")})))
}

func (l *limitedGit) accept() { l.git.err.Store(nil) }

// attempt analyzes the workload of a cluster now, although that isn't due.
func (l *limitedGit) attempt(server, cluster int) error {
	id := l.clusters[cluster].ID
	if _, err := l.db.Exec(l.t.Context(), `UPDATE tailoring_status
		SET status = ((status::jsonb - 'nextAnalysisTime') #- '{lastAnalysis}')::json WHERE cluster_id = $1`, id); err != nil {
		return err
	}
	return jobs.Now(l.t.Context(), l.db, analysisKind, keyOf(id, types.NamespacedName{Namespace: appNamespace, Name: "api"}),
		time.Minute, l.servers[server].runJob)
}

// all attempts every workload at once, on both servers.
func (l *limitedGit) all() {
	l.t.Helper()
	errs := make([]error, len(l.clusters))
	var running sync.WaitGroup
	for i := range l.clusters {
		running.Go(func() { errs[i] = l.attempt(i%len(l.servers), i) })
	}
	running.Wait()
	require.NoError(l.t, errors.Join(errs...))
}

func (l *limitedGit) pausedUntil() (until time.Time) {
	l.t.Helper()
	require.NoError(l.t, l.db.Query(l.t.Context(), func(rows pgx.Rows) error { return rows.Scan(&until) },
		"SELECT paused_until FROM git_provider_state"))
	return until
}

func (l *limitedGit) next(cluster int) time.Time {
	l.t.Helper()
	s := l.status(l.clusters[cluster], "api")
	require.NotNil(l.t, s)
	require.NotNil(l.t, s.NextAnalysisTime)
	return s.NextAnalysisTime.Time
}

// waiting checks that all changes wait for the end of the pause.
func (l *limitedGit) waiting(end time.Time) {
	l.t.Helper()
	assert.WithinDuration(l.t, end, l.pausedUntil(), time.Millisecond, "the pause has another end")
	list := l.proposals()
	require.Len(l.t, list, len(l.clusters))
	for _, c := range list {
		require.NotNil(l.t, c.WaitingFor)
		assert.Equal(l.t, history.WaitRateLimit, c.WaitingFor.Code)
		assert.WithinDuration(l.t, end, *c.WaitingFor.Until, time.Millisecond)
	}
	for i := range l.clusters {
		assert.WithinDuration(l.t, end, l.next(i), time.Second)
	}
}

func noJitter(*autoscalingv1alpha1.Tailoring) float64 { return 0 }

func TestGit_PauseEnds(t *testing.T) {
	l := newLimitedGit(t, noJitter)
	end := l.now.Load().Add(20 * time.Minute)
	l.refuse(end)
	l.all()
	l.waiting(end)

	// Whoever tries before the end changes nothing, whatever Git would say.
	asked := l.git.asked.Load()
	l.refuse(end.Add(time.Hour))
	l.at(end.Add(-10 * time.Minute))
	require.NoError(t, l.attempt(0, 2))
	for i, before := range []time.Duration{50 * time.Second, 30 * time.Second, 10 * time.Second, time.Second} {
		l.at(end.Add(-before))
		require.NoError(t, l.attempt(i%2, i))
		l.waiting(end)
	}
	l.all()
	l.waiting(end)
	assert.Equal(t, asked, l.git.asked.Load(), "nobody asks during the pause")

	// The first one that asks afterwards is refused again.
	second := end.Add(15 * time.Minute)
	l.refuse(second)
	l.at(end)
	require.NoError(t, l.attempt(1, 0))
	assert.Equal(t, asked+1, l.git.asked.Load())
	l.all()
	l.waiting(second)
	assert.Equal(t, asked+1, l.git.asked.Load())

	l.accept()
	l.at(second)
	l.all()
	assert.Empty(t, l.proposals())
	assert.Len(t, l.git.PullRequests(), len(l.clusters))
}

// TestGit_PauseIsLimited has a provider that asks for days.
func TestGit_PauseIsLimited(t *testing.T) {
	l := newLimitedGit(t, noJitter)
	l.refuse(l.now.Load().Add(48 * time.Hour))
	for range 2 {
		end := l.now.Load().Add(time.Hour)
		l.all()
		l.waiting(end)
		asked := l.git.asked.Load()
		l.at(end.Add(-time.Second))
		l.all()
		l.waiting(end)
		assert.Equal(t, asked, l.git.asked.Load())
		l.at(end)
	}
	l.accept()
	l.all()
	assert.Len(t, l.git.PullRequests(), len(l.clusters))
}

// TestGit_PauseLongerElsewhere has an answer that asks for less than an earlier one.
func TestGit_PauseLongerElsewhere(t *testing.T) {
	l := newLimitedGit(t, noJitter)
	end := l.now.Load().Add(30 * time.Minute)
	pause := gitPause{db: l.db, provider: string(l.atelier.Spec.GitProvider.Type)}
	g := &gitLog{fleet: l.servers[0], pause: pause, tailoring: tailoring("api")}
	require.NoError(t, pause.Pause(t.Context(), end, errors.New("too many requests")))
	again := g.End(t.Context(), &provider.RateLimitError{ResetAt: end.Add(-20 * time.Minute), Err: errors.New("too many requests")})
	assert.WithinDuration(t, end, again, time.Millisecond)
	assert.WithinDuration(t, end, *g.wait.Until, time.Millisecond)
	assert.WithinDuration(t, end, l.pausedUntil(), time.Millisecond)
}

// TestGit_PauseSpread checks that not everything goes on at the end of the pause.
func TestGit_PauseSpread(t *testing.T) {
	l := newLimitedGit(t, nil)
	l.all()
	require.Len(t, l.git.PullRequests(), len(l.clusters))
	l.sync(l.servers[0])
	require.Equal(t, len(l.clusters), l.count("jobs WHERE kind = '"+trackingKind+"'"))

	// The checks of the pull requests wait too.
	end := l.now.Load().Add(20 * time.Minute)
	pause := gitPause{db: l.db, provider: string(l.atelier.Spec.GitProvider.Type)}
	require.NoError(t, pause.Pause(t.Context(), end, errors.New("too many requests")))
	l.track(l.servers[0])
	l.eventually(func() bool {
		return l.count("jobs WHERE kind = '"+trackingKind+"' AND run_at > now() + interval '10 minutes'") == len(l.clusters)
	}, "a check didn't wait")
	times := map[time.Time]bool{}
	require.NoError(t, l.db.Query(t.Context(), func(rows pgx.Rows) error {
		var at time.Time
		err := rows.Scan(&at)
		assert.WithinRange(t, at, end.Add(-time.Second), end.Add(resumeSpread+20*time.Second))
		times[at.Truncate(time.Second)] = true
		return err
	}, "SELECT run_at FROM jobs WHERE kind = $1", trackingKind))
	assert.Greater(t, len(times), 1)
}

// TestGit_PausedAnalysesSpread is the same for new pull requests.
func TestGit_PausedAnalysesSpread(t *testing.T) {
	l := newLimitedGit(t, nil)
	end := l.now.Load().Add(20 * time.Minute)
	l.refuse(end)
	l.all()
	assert.WithinDuration(t, end, l.pausedUntil(), time.Millisecond)
	times := map[time.Time]bool{}
	for i := range l.clusters {
		at := l.next(i)
		assert.WithinRange(t, at, end.Add(-time.Second), end.Add(resumeSpread))
		times[at] = true
	}
	assert.Greater(t, len(times), 1)
}

// TestGit_PauseBeforeCompare has a pause that begins between two questions to Git. The
// one that isn't asked doesn't make it longer.
func TestGit_PauseBeforeCompare(t *testing.T) {
	l := newLimitedGit(t, noJitter)
	end := l.now.Load().Add(30 * time.Second)
	s, home := l.servers[0], l.clusters[0]
	results := NewStore(l.db, home.ID, nil, s.Own)
	tl, err := results.Tailoring(t.Context(), types.NamespacedName{Namespace: appNamespace, Name: "api"})
	require.NoError(t, err)
	pause := s.pauseOf(l.atelier)
	require.NoError(t, pause.Pause(t.Context(), end, errors.New("too many requests")))

	g := &gitLog{fleet: s, results: results, pause: pause, tailoring: tl, target: home.Name}
	err = g.compare(t.Context(), tl, writeback.Request{Branch: "sartor/new"}, engine.Begun{})
	var limited *provider.RateLimitError
	require.NotErrorAs(t, err, &limited)
	assert.WithinDuration(t, end, g.End(t.Context(), err), time.Millisecond)
	require.NotNil(t, g.wait)
	assert.Equal(t, history.WaitRateLimit, g.wait.Code)
	assert.WithinDuration(t, end, l.pausedUntil(), time.Millisecond, "the pause has another end")
	assert.Zero(t, l.git.asked.Load())
}

// TestRestored_RateLimitReached reaches the limit while everything is compared after a
// restore. All wait, and don't go on at the same moment.
func TestRestored_RateLimitReached(t *testing.T) {
	l := newLimitedGit(t, nil)
	for _, c := range l.clusters {
		c.Restored(t)
	}
	end := l.now.Load().Add(20 * time.Minute)
	l.refuse(end)
	l.sync(l.servers[0])
	l.track(l.servers[0])
	l.eventually(func() bool {
		return l.count("jobs WHERE kind = '"+trackingKind+"' AND run_at > now() + interval '10 minutes'") == len(l.clusters)
	}, "a comparison didn't wait")
	assert.NotZero(t, l.git.asked.Load())
	assert.WithinDuration(t, end, l.pausedUntil(), time.Millisecond)
	assert.Zero(t, l.count("jobs WHERE failures > 0"))
	assert.Greater(t, l.count("(SELECT DISTINCT date_trunc('second', run_at) FROM jobs WHERE kind = '"+trackingKind+"') t"), 1)
	assert.True(t, l.restoredProblem())
}
