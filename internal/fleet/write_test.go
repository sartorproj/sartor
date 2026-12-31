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
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/service"
)

// asking is somebody who applies recommendations of a server.
type asking struct {
	*fixture
	server *Fleet
	git    *fakegit.Provider
	east   *fleettest.Cluster
}

// newAsking has a workload that was analyzed when a policy only wanted recommendations.
func newAsking(t *testing.T) *asking {
	t.Helper()
	f := newFixture(t)
	a := &asking{fixture: f, git: f.git()}
	f.policy("all", `{"priority": 1, "mode": "recommend"}`)
	a.east = f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
	a.server = f.server(f.db)
	f.sync(a.server)
	stop := f.analyze(a.server)
	f.waitFor(a.east, "api")
	// A job that is stopped before its end is due again at once.
	f.eventually(func() bool {
		return f.count("jobs WHERE kind = 'analyze' AND leased_until IS NULL AND run_at > now()") == 1
	}, "not finished")
	stop()
	f.exec("DELETE FROM policies")
	return a
}

func (a *asking) apply(write bool) service.ApplyItem {
	a.t.Helper()
	return a.applyAs(actor.Actor{Kind: actor.APIKey, Name: "somebody"}, write)
}

func (a *asking) applyAs(who actor.Actor, write bool) service.ApplyItem {
	a.t.Helper()
	result, err := a.tryAs(who, write)
	require.NoError(a.t, err)
	require.Len(a.t, result.Workloads, 1, "%+v", result)
	return result.Workloads[0]
}

func (a *asking) tryAs(who actor.Actor, write bool) (service.ApplyResult, error) {
	all := func(context.Context) access.Scope { return access.Everything() }
	s := service.New(service.Options{Store: a.server.AllStore(all), Cluster: a.server.Kubernetes.(client.Client)})
	git := a.gitProvider
	ctx := actor.Into(a.t.Context(), who)
	return s.Apply(ctx, &service.ApplyOptions{
		ControllerNamespace: "sartor", Audit: audit.NewLog(a.db, "server", logr.Discard()),
		NewGitProvider: func(provider.Config) (provider.Provider, error) { return git, nil },
	}, service.RecommendationFilter{Workload: "api"}, 0, write, logr.Discard())
}

func TestApply(t *testing.T) {
	a := newAsking(t)
	plan := a.apply(false)
	require.Equal(t, service.ResultPlanned, plan.Result, plan.Message)
	assert.Equal(t, "east", plan.Tailoring.Cluster)
	assert.Zero(t, a.git.Commits(), "a plan writes nothing")
	assert.Zero(t, a.count("changes"))

	done := a.apply(true)
	require.Equal(t, service.ResultApplied, done.Result, done.Message)
	assert.Empty(t, done.Warning)
	s := a.status(a.east, "api")
	assert.Equal(t, done.PullRequest.Number, s.PRNumber)
	assert.Equal(t, "sartor/east_payments_deployment_api", s.BranchName)
	assert.Equal(t, []string{"somebody"}, a.texts("SELECT requested_by->>'name' FROM changes"))
	assert.Equal(t, []string{"somebody"}, a.texts("SELECT DISTINCT actor->>'name' FROM audit_events WHERE action = 'change.opened'"))
	assert.Equal(t, 0, a.count("jobs WHERE leased_until IS NOT NULL"))

	// The next analysis goes on with the same pull request.
	a.exec("UPDATE jobs SET run_at = now()")
	a.analyze(a.server)
	a.eventually(func() bool {
		return a.count("jobs WHERE kind = 'analyze' AND run_at > now() AND leased_until IS NULL") == 1
	}, "no analysis")
	assert.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, 1, a.count("changes"))
}

func TestApply_Blocked(t *testing.T) {
	optedOut := deployment("api")
	optedOut.Annotations = map[string]string{policies.AnnotationWriteBack: "disabled"}
	for name, tt := range map[string]struct {
		change func(*asking)
		reason string
	}{
		"a policy":    {func(a *asking) { a.policy("all", `{"priority": 1, "mode": "recommend"}`) }, "recommendOnly"},
		"an override": {func(a *asking) { a.override(`{"paused": true}`) }, service.SkipPaused},
		"the annotation": {func(a *asking) {
			a.east.Send(a.t, written("api", "east.yaml"), optedOut, namespaceObject())
		}, "optedOut"},
		"a controller": {func(a *asking) { a.east.Report(a.t, "sartor/sartor") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAsking(t)
			tt.change(a)
			for _, write := range []bool{false, true} {
				got := a.apply(write)
				assert.Equal(t, service.ResultSkipped, got.Result)
				if tt.reason != "" {
					assert.Equal(t, tt.reason, got.Reason, got.Message)
				}
				assert.NotEmpty(t, got.Message)
			}
			assert.Zero(t, a.git.Commits())
			assert.Zero(t, a.count("changes"))
		})
	}
}

func TestApply_AgentAway(t *testing.T) {
	a := newAsking(t)
	a.east.Set(t, "closed_at = now()")
	got := a.apply(true)
	assert.NotEqual(t, service.ResultApplied, got.Result)
	assert.NotEmpty(t, got.Message)
	assert.Zero(t, a.git.Commits())
}

func TestApply_RateLimit(t *testing.T) {
	a := newAsking(t)
	limited := faulty{a.git, &atomic.Pointer[error]{}, &atomic.Int32{}}
	limited.err.Store(new(error(&provider.RateLimitError{ResetAt: time.Now().Add(20 * time.Minute), Err: errors.New("too many requests")})))
	a.gitProvider = limited
	a.server = a.fixture.server(a.db)
	got := a.apply(true)
	assert.Equal(t, service.ResultFailed, got.Result)
	assert.Contains(t, got.Message, "too many requests")
	require.Len(t, a.proposals(), 1, "the next analysis tries it again")
	assert.Equal(t, history.WaitRateLimit, a.proposals()[0].WaitingFor.Code)
	asked := limited.asked.Load()
	assert.Equal(t, service.ResultFailed, a.apply(true).Result)
	assert.Equal(t, asked, limited.asked.Load(), "nobody asks during the pause")

	// It is tried again after the pause, not only when the next analysis would be due.
	end := *a.proposals()[0].WaitingFor.Until
	assert.WithinDuration(t, end, a.status(a.east, "api").NextAnalysisTime.Time, time.Second)
	assert.Equal(t, 1, a.count("jobs WHERE kind = '"+analysisKind+"' AND run_at BETWEEN now() + interval '19 minutes' AND now() + interval '21 minutes'"))
}

// TestApply_AtOnce has two people who apply the same at the same time.
func TestApply_AtOnce(t *testing.T) {
	a := newAsking(t)
	results := make(chan service.ApplyItem, 2)
	for range 2 {
		go func() { results <- a.apply(true) }()
	}
	got := []string{(<-results).Result, (<-results).Result}
	assert.True(t, slices.Contains(got, service.ResultApplied), "%v", got)
	assert.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, 1, a.git.Commits())
	assert.Equal(t, 1, a.count("changes"))
}

func TestApply_ChangedSincePlan(t *testing.T) {
	a := newAsking(t)
	list, err := a.server.Tailorings(t.Context(), access.Everything())
	require.NoError(t, err)
	require.Len(t, list, 1)
	key := list[0]
	err = a.server.withEngine(t.Context(), "east", client.ObjectKeyFromObject(&key), true, func(ctx context.Context, w *service.Writing) error {
		assert.Nil(t, w.Blocked)
		assert.NotNil(t, w.Save)
		return errors.New("stop")
	})
	require.EqualError(t, err, "stop")
	a.exec("DELETE FROM jobs")
	err = a.server.withEngine(t.Context(), "east", client.ObjectKeyFromObject(&key), true, nil)
	require.ErrorContains(t, err, "isn't analyzed yet")
	require.ErrorContains(t, a.server.withEngine(t.Context(), "gone", client.ObjectKeyFromObject(&key), true, nil), "was removed")
}

// TestApply_UnknownPullRequest has a pull request of a controller that isn't in its status.
func TestApply_UnknownPullRequest(t *testing.T) {
	a := newAsking(t)
	pr := openedOn(t, a.git, controllerBranch)
	got := a.apply(true)
	assert.Equal(t, service.ResultFailed, got.Result)
	assert.Contains(t, got.Message, "#1")
	assert.Zero(t, a.git.Commits())
	assert.Equal(t, pr.Number, a.status(a.east, "api").PRNumber, "it is known from now on")

	plan := a.apply(false)
	assert.Equal(t, service.ResultPlanned, plan.Result, plan.Message)
	got = a.apply(true)
	require.Equal(t, service.ResultApplied, got.Result, got.Message)
	assert.Equal(t, pr.Number, got.PullRequest.Number)
	assert.Len(t, a.git.PullRequests(), 1)
	assert.Equal(t, 1, a.count("changes"))
}

// TestApply_Crash has a server that dies while somebody lets it write. The next analysis
// would be hours later, but what became of the pull request is known soon.
func TestApply_Crash(t *testing.T) {
	a := newAsking(t)
	dying := crashing{a.git, make(chan struct{})}
	a.gitProvider = dying
	a.server = a.fixture.server(a.db)
	all := func(context.Context) access.Scope { return access.Everything() }
	s := service.New(service.Options{Store: a.server.AllStore(all), Cluster: a.server.Kubernetes.(client.Client)})
	ctx, cancel := context.WithCancel(actor.Into(t.Context(), actor.Actor{Kind: actor.APIKey, Name: "somebody"}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.Apply(ctx, &service.ApplyOptions{
			ControllerNamespace: "sartor", Audit: audit.NewLog(a.db, "server", logr.Discard()),
			NewGitProvider: func(provider.Config) (provider.Provider, error) { return dying, nil },
		}, service.RecommendationFilter{Workload: "api"}, 0, true, logr.Discard())
	}()
	<-dying.died
	a.exec("UPDATE jobs SET attempt = attempt + 1")
	cancel()
	<-done
	id := a.proposals()[0].ID
	assert.Equal(t, 1, a.count("jobs WHERE run_at > now() + interval '1 hour'"))
	a.exec("UPDATE jobs SET leased_until = now()")

	a.gitProvider = a.git
	a.server = a.fixture.server(a.db)
	a.syncAlways(a.server)
	a.analyze(a.server)
	a.waitForPR(a.east)
	assert.Equal(t, []string{id}, a.texts("SELECT id FROM changes"))
	assert.Equal(t, []string{"somebody"}, a.texts("SELECT requested_by->>'name' FROM changes"))
}
