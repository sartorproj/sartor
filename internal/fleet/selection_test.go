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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	// unnamed is what the server calls the workload api without a Tailoring.
	unnamed   = "Deployment.apps:api"
	forAll    = `{"priority": 1}`
	inGit     = `{"writeBack": {"repository": "https://github.com/acme/apps", "path": "east.yaml", "type": "raw"}}`
	newBranch = "sartor/east_payments_deployment_api"
)

func (f *fixture) deletePolicy(name string) {
	f.t.Helper()
	f.exec("DELETE FROM policies WHERE name = '" + name + "'")
}

func (f *fixture) names() []string {
	f.t.Helper()
	return f.texts("SELECT name FROM policy_tailorings ORDER BY name")
}

func TestSelection(t *testing.T) {
	f := newFixture(t)
	stateful := deployment("db")
	stateful.Labels = map[string]string{"a": "b"}
	east := f.cluster("east", usage(0.1), deployment("api"), stateful, deployment("own"), tailoring("own"), namespaceObject())
	west := f.cluster("west", usage(0.1), deployment("api"), namespaceObject())
	server := f.server(f.db)
	f.override(inGit)
	f.sync(server)
	assert.Empty(t, f.names(), "an override alone starts no analysis")
	assert.Equal(t, 1, f.count("jobs WHERE kind = 'analyze'"))

	f.policy("east", `{"priority": 2, "scope": {"include": [{"clusters": ["east"]}]}}`)
	f.sync(server)
	assert.Equal(t, []string{unnamed, "Deployment.apps:db"}, f.names(), "own has a Tailoring")
	assert.Equal(t, 3, f.count("jobs WHERE kind = 'analyze'"))
	created := f.texts("SELECT content->'metadata'->>'creationTimestamp' FROM policy_tailorings")
	require.NotEmpty(t, created[0])
	version := "SELECT string_agg(xmin::text, ' ' ORDER BY name) FROM policy_tailorings"
	before := f.texts(version)
	f.sync(server)
	assert.Equal(t, before, f.texts(version), "nothing is written without a change")

	f.policy("all", forAll)
	f.sync(server)
	assert.Len(t, f.names(), 3)
	east.Send(t, deployment("api"), deployment("own"), namespaceObject())
	f.sync(server)
	assert.Equal(t, 2, f.count(fmt.Sprintf("policy_tailorings WHERE cluster_id = %d", east.ID)), "one is gone, and one lost its Tailoring")
	remote := tailoring("remote")
	remote.Spec.Target.Name, remote.Spec.Target.Cluster = "api", "west"
	east.Send(t, deployment("api"), remote, namespaceObject())
	f.sync(server)
	assert.Equal(t, []string{unnamed}, f.names(), "a Tailoring in another cluster counts too")
	west.Report(t, "sartor/sartor")
	east.Report(t, "sartor/sartor")
	f.sync(server)
	assert.Empty(t, f.names(), "a controller knows no policies")
	assert.Zero(t, f.count("jobs WHERE kind = 'analyze'"))
}

// TestSelection_Settings has everything that a Tailoring and its Fit Profile can't say.
func TestSelection_Settings(t *testing.T) {
	for name, tt := range map[string]struct {
		policies map[string]string
		override string
		object   client.Object
		cpu      string
		reason   string
		window   time.Duration
	}{
		"defaults":       {policies: map[string]string{"all": forAll}, cpu: "120m", reason: "NoFile", window: 7 * 24 * time.Hour},
		"recommend only": {policies: map[string]string{"all": `{"priority": 1, "mode": "recommend"}`}, override: inGit, cpu: "120m", reason: "RecommendOnly", window: 7 * 24 * time.Hour},
		"settings and guardrails": {
			policies: map[string]string{"all": `{"priority": 1, "settings": {"analysisWindow": "3d"}, "guardrails": {"minCPU": "180m"}}`},
			cpu:      "180m", reason: "NoFile", window: 72 * time.Hour,
		},
		"parameters": {
			policies: map[string]string{"all": `{"priority": 1, "settings": {"strategy": "percentile", "strategyParameters": {"maxChangePercent": 12.5}}}`},
			cpu:      "175m", reason: "NoFile", window: 7 * 24 * time.Hour,
		},
		"an override": {
			policies: map[string]string{"all": `{"priority": 1, "settings": {"analysisWindow": "3d"}}`}, override: `{"settings": {"analysisWindow": "4d"}}`,
			cpu: "120m", reason: "NoFile", window: 96 * time.Hour,
		},
		"paused": {
			policies: map[string]string{"all": forAll}, override: strings.Replace(inGit, "{", `{"paused": true, `, 1),
			cpu: "120m", reason: "Paused", window: 7 * 24 * time.Hour,
		},
		"opted out": {
			policies: map[string]string{"all": forAll}, override: inGit, object: annotated(deployment("api"), "disabled"),
			cpu: "120m", reason: "OptedOut", window: 7 * 24 * time.Hour,
		},
		"written": {policies: map[string]string{"all": forAll}, override: inGit, cpu: "120m", reason: "Ready", window: 7 * 24 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := f.git()
			for name, body := range tt.policies {
				f.policy(name, body)
			}
			if tt.override != "" {
				f.override(tt.override)
			}
			if tt.object == nil {
				tt.object = deployment("api")
			}
			east := f.cluster("east", usage(0.1), tt.object, namespaceObject())
			server := f.server(f.db)
			f.sync(server)
			f.analyze(server)
			s := f.waitFor(east, unnamed)
			assert.Equal(t, tt.cpu, cpuRequest(t, s))
			assert.Equal(t, tt.window, s.LastAnalysis.AnalysisWindow.Duration)
			assert.Equal(t, tt.reason, readyCondition(t, s).Reason, readyCondition(t, s).Message)
			assert.Equal(t, tt.reason == "Ready", len(git.PullRequests()) == 1)
			assert.Equal(t, 1, f.count("recommendation_points"))
			assert.Empty(t, f.proposals())

			require.NoError(t, server.sendResults(t.Context()))
			assert.Empty(t, f.agents.Results("east"), "the cluster has nothing to write it to")
		})
	}
}

// TestSelection_PullRequest has a cluster where a controller was before.
func TestSelection_PullRequest(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	f.policy("all", forAll)
	f.override(inGit)
	other := left(nil, "")
	other.Name, other.Spec.Target.Name, other.Spec.Paused = "other", "other", true
	east := f.cluster("east", usage(0.1), deployment("api"), other, deployment("other"), namespaceObject())
	server := f.server(f.db)
	f.syncAlways(server)
	f.analyze(server)
	f.track(server)
	var s *autoscalingv1alpha1.TailoringStatus
	f.eventually(func() bool { s = f.status(east, unnamed); return s != nil && s.PRNumber != 0 }, "no pull request")
	places, err := server.Clusters.Places(t.Context())
	require.NoError(t, err)
	assert.True(t, places[0].HadController)
	assert.Equal(t, newBranch, s.BranchName)
	pr := git.PullRequests()[0]
	assert.Contains(t, pr.Title, "payments/api in east")
	assert.NotContains(t, pr.Body, unnamed)
	assert.Equal(t, 1, f.count("tailoring_status WHERE name = '"+unnamed+"' AND git_checked_at IS NOT NULL"))
	assert.Equal(t, 1, f.count("changes WHERE proposed_at IS NOT NULL AND proposed_at <= created_at + interval '1 minute' AND tailoring_name = ''"))

	git.MergePR(1, time.Now(), "abc")
	f.eventually(func() bool {
		f.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request' AND leased_until IS NULL")
		return f.status(east, unnamed).PRState == autoscalingv1alpha1.PRStateMerged
	}, "nobody noticed")
	assert.Len(t, f.changes(history.Merged), 1)
	assert.Equal(t, 1, f.count("tailoring_status WHERE name = '"+unnamed+"' AND git_checked_at IS NOT NULL"), "it stays compared")
}

// TestSelection_Takeover creates and deletes a Tailoring while the pull request is open.
func TestSelection_Takeover(t *testing.T) {
	for _, writeBack := range []bool{true, false} {
		t.Run(fmt.Sprintf("override %t", writeBack), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := f.git()
			f.policy("all", forAll)
			if writeBack {
				f.override(strings.Replace(inGit, "https://github.com/", "", 1))
			}
			f.atelier.Spec.GitProvider.BaseURL = "https://github.example" // As in the addresses of pull requests.
			own := written("mine", "east.yaml")
			own.Spec.WriteBack.Repository = "acme/apps"
			own.Spec.Target.Name = "api"
			with := []client.Object{own, deployment("api"), namespaceObject()}
			first, second := with[1:], with
			firstName, secondName := unnamed, "mine"
			if !writeBack {
				first, second, firstName, secondName = second, first, secondName, firstName
			}
			east := f.cluster("east", usage(0.1), first...)
			for range 2 {
				server := f.server(f.db)
				server.started = time.Time{}
				f.syncAlways(server)
				f.analyze(server)
				f.track(server)
			}
			var s *autoscalingv1alpha1.TailoringStatus
			f.eventually(func() bool { s = f.status(east, firstName); return s != nil && s.PRNumber != 0 }, "no pull request")
			id := f.texts("SELECT id FROM changes")
			require.Len(t, id, 1)

			moved := func(name string, objects []client.Object) {
				t.Helper()
				analyzed := f.count("recommendation_points")
				east.Send(t, objects...)
				f.eventually(func() bool {
					s = f.status(east, name)
					return s != nil && s.PRNumber == 1 && f.count("tailoring_status") == 1 &&
						f.count("jobs WHERE kind = 'analyze' AND leased_until IS NULL AND run_at > now() + interval '1 minute'") == 1
				}, "it isn't taken over")
				assert.GreaterOrEqual(t, f.count("recommendation_points"), analyzed)
				assert.Equal(t, 1, f.count("workloads"))
				assert.Equal(t, newBranch, s.BranchName)
				assert.Equal(t, id, f.texts("SELECT id FROM changes"))
				want := name
				if name == unnamed {
					want = ""
				}
				f.eventually(func() bool { return f.texts("SELECT tailoring_name FROM changes")[0] == want }, "the change still has the former Tailoring")
				assert.Len(t, git.PullRequests(), 1)
				assert.Equal(t, 1, git.Commits())
			}
			moved(secondName, second)
			moved(firstName, first)
			moved(secondName, second)

			// It is still followed.
			git.SetPRState(1, provider.StateClosed, false, engine.SartorIgnoreLabel)
			f.eventually(func() bool {
				f.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request' AND leased_until IS NULL")
				return f.status(east, secondName).Ignored
			}, "nobody noticed")
			east.Send(t, first...)
			f.eventually(func() bool { s := f.status(east, firstName); return s != nil && s.Ignored }, "it forgot sartor-ignore")
			assert.Len(t, git.PullRequests(), 1)
		})
	}
}

// TestSelection_BackAgain has a workload that isn't selected for a moment, in which its
// job runs.
func TestSelection_BackAgain(t *testing.T) {
	f := newFixture(t)
	f.policy("all", forAll)
	east := f.cluster("east", usage(0.1), deployment("api"), namespaceObject())
	server := f.server(f.db)
	f.sync(server)
	f.exec("DELETE FROM policy_tailorings")
	stop := f.analyze(server)
	f.eventually(func() bool {
		return f.count("jobs WHERE kind = 'analyze' AND attempt = 1 AND leased_until IS NULL") == 1
	}, "the job didn't run")
	stop()
	require.Nil(t, f.status(east, unnamed))

	f.sync(server)
	assert.Equal(t, 1, f.count("jobs WHERE kind = 'analyze' AND run_at < now() + interval '1 minute'"), "it waits for the next interval")
	f.exec("UPDATE jobs SET run_at = now() WHERE run_at < now() + interval '1 minute'")
	stop = f.analyze(server)
	f.waitFor(east, unnamed)
	stop()

	// Nothing is left of one that stays away.
	f.exec("UPDATE policies SET enabled = false")
	f.sync(server)
	assert.Zero(t, f.count("jobs WHERE kind = 'analyze'"))
}

// TestSelection_LateSave has a job that saves what it read before the takeover.
func TestSelection_LateSave(t *testing.T) {
	f := newFixture(t)
	f.policy("all", forAll)
	own := tailoring("mine")
	own.Spec.Target.Name = "api"
	east := f.cluster("east", usage(0.1), own, deployment("api"), namespaceObject())
	server := f.server(f.db)
	f.sync(server)
	stop := f.analyze(server)
	f.waitFor(east, "mine")
	stop()
	s := storeOf(t, f, east)
	late, err := s.Tailoring(t.Context(), client.ObjectKeyFromObject(own))
	require.NoError(t, err)

	east.Send(t, deployment("api"), namespaceObject())
	f.sync(server)
	stop = f.analyze(server)
	f.waitFor(east, unnamed)
	stop()
	require.Nil(t, f.status(east, "mine"))

	east.Send(t, own, deployment("api"), namespaceObject()) // As if it was deleted right after the job had looked.
	assert.True(t, apierrors.IsConflict(s.SaveStatus(t.Context(), late)))
	assert.Nil(t, f.status(east, "mine"), "it is back")
	places, err := server.Clusters.Places(t.Context())
	require.NoError(t, err)
	_, err = server.adopt(t.Context(), s, &places[0], late)
	require.ErrorIs(t, err, errResultChanged)
	assert.NotNil(t, f.status(east, unnamed), "it stays where it is")
}

// TestSelection_ShortTailoring has a Tailoring that is deleted again before the server
// has looked which workloads have none. It took the result with the pull request.
func TestSelection_ShortTailoring(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	f.policy("all", forAll)
	f.override(inGit)
	own := tailoring("mine")
	own.Spec.Target.Name = "api"
	own.Spec.AnalysisWindow = new(autoscalingv1alpha1.Duration("48h"))
	with := []client.Object{own, deployment("api"), namespaceObject()}
	east := f.cluster("east", usage(0.1), with[1:]...)
	server := f.server(f.db)
	f.sync(server)
	stop := f.analyze(server)
	f.eventually(func() bool { s := f.status(east, unnamed); return s != nil && s.PRNumber == 1 }, "no pull request")

	east.Send(t, with...)
	require.NoError(t, server.syncJobs(t.Context()))
	f.waitFor(east, "mine")
	f.eventually(func() bool {
		return f.count("jobs WHERE kind = 'analyze' AND leased_until IS NULL AND run_at > now()") == 2
	}, "it isn't analyzed")
	stop()
	require.Nil(t, f.status(east, unnamed))
	require.Equal(t, 48*time.Hour, f.status(east, "mine").LastAnalysis.AnalysisWindow.Duration)

	east.Send(t, with[1:]...)
	f.sync(server)
	f.exec("CREATE FUNCTION refuse_start() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$")
	f.exec("CREATE TRIGGER refuse_start BEFORE UPDATE ON jobs FOR EACH ROW WHEN (NEW.run_at = '-infinity') EXECUTE FUNCTION refuse_start()")
	require.Error(t, server.handOver(t.Context()))
	assert.NotNil(t, f.status(east, "mine"), "it was moved, but its analysis doesn't start")
	f.exec("DROP TRIGGER refuse_start ON jobs")
	require.NoError(t, server.handOver(t.Context()))
	s := f.status(east, unnamed)
	require.NotNil(t, s, "nobody follows the pull request")
	assert.Equal(t, 1, s.PRNumber)
	assert.Nil(t, f.status(east, "mine"))
	assert.Equal(t, 1, f.count("jobs WHERE kind = 'analyze' AND run_at < now()"), "it can have other settings")

	stop = f.analyze(server)
	f.eventually(func() bool { return f.status(east, unnamed).LastAnalysis.AnalysisWindow.Duration == 7*24*time.Hour }, "the settings of the policy don't count")
	stop()
	assert.Equal(t, 1, f.status(east, unnamed).PRNumber)
	assert.Len(t, git.PullRequests(), 1)
}

// TestSelection_ProposalMoves creates a Tailoring while a change waits for Git.
func TestSelection_ProposalMoves(t *testing.T) {
	f := newFixture(t)
	git := faulty{f.git(), &atomic.Pointer[error]{}, &atomic.Int32{}}
	git.err.Store(new(error(&provider.RateLimitError{ResetAt: time.Now().Add(20 * time.Minute), Err: errors.New("too many requests")})))
	f.gitProvider = git
	f.policy("all", forAll)
	f.override(inGit)
	east := f.cluster("east", usage(0.1), deployment("api"), namespaceObject())
	server := f.server(f.db)
	f.sync(server)
	stop := f.analyze(server)
	f.waitFor(east, unnamed)
	stop()
	before := f.proposals()
	require.Len(t, before, 1)
	assert.Empty(t, before[0].Tailoring.Name)

	moved := func(name, shown string, sync func(), objects ...client.Object) {
		t.Helper()
		east.Send(t, objects...)
		sync()
		stop := f.analyze(server)
		f.eventually(func() bool { return f.status(east, name) != nil && len(f.proposals()) == 1 }, "it isn't taken over")
		stop()
		after := f.proposals()
		require.Len(t, after, 1)
		assert.Equal(t, before[0].ID, after[0].ID)
		assert.Equal(t, before[0].Record.CreatedAt.UTC(), after[0].Record.CreatedAt.UTC())
		assert.Equal(t, shown, after[0].Tailoring.Name)
		f.sync(server)
		assert.Equal(t, 1, f.count("jobs WHERE kind = 'analyze'"))
		assert.Empty(t, f.changes(history.Withdrawn))
	}
	with := []client.Object{written("api", "east.yaml"), deployment("api"), namespaceObject()}
	moved("api", "api", func() { require.NoError(t, server.syncJobs(t.Context())) }, with...)
	moved(unnamed, "", func() { f.sync(server) }, with[1:]...)
	moved("api", "api", func() { f.sync(server) }, with...)
}

func TestSelection_Withdrawn(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*fixture)
		reason string
	}{
		"no policy": {change: func(f *fixture) { f.deletePolicy("all") }, reason: history.ReasonGone},
		"paused":    {change: func(f *fixture) { f.exec(`UPDATE workload_overrides SET paused = true`) }, reason: "nothing written to Git"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			git := faulty{f.git(), &atomic.Pointer[error]{}, &atomic.Int32{}}
			git.err.Store(new(errors.New("away")))
			f.gitProvider = git
			f.policy("all", forAll)
			f.override(inGit)
			east := f.cluster("east", usage(0.1), deployment("api"), namespaceObject())
			server := f.server(f.db)
			f.sync(server)
			stop := f.analyze(server)
			f.waitFor(east, unnamed)
			stop()
			waiting := f.proposals()
			require.Len(t, waiting, 1)

			tt.change(f)
			git.err.Store(nil) // Until Git says that there is no pull request, it isn't given up.
			later := f.server(f.db)
			later.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }
			f.sync(later)
			f.exec("UPDATE jobs SET run_at = now()")
			f.analyze(later)
			f.eventually(func() bool { return len(f.changes(history.Withdrawn)) == 1 }, "it isn't given up")
			assert.Empty(t, f.proposals())
			got := f.changes(history.Withdrawn)[0]
			assert.Equal(t, waiting[0].ID, got.ID)
			assert.Contains(t, got.Withdrawn.Reason, tt.reason)
			assert.WithinDuration(t, time.Now(), got.Withdrawn.Time, time.Minute)
			counts, err := history.NewReader(f.db).CountChanges(t.Context(), history.ChangeQuery{Filter: history.Filter{Scope: access.Everything()}})
			require.NoError(t, err)
			assert.Equal(t, map[history.Phase]int{history.Withdrawn: 1}, counts)
		})
	}
}

func TestSelection_Restored(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	f.policy("all", forAll)
	f.override(inGit)
	east := f.cluster("east", usage(0.1), deployment("api"), namespaceObject())
	openedOn(t, git, newBranch)
	git.SetPRState(1, provider.StateClosed, false, engine.SartorIgnoreLabel)
	east.Restored(t)
	server := f.server(f.db)
	f.sync(server)
	f.track(server)
	f.eventually(func() bool { s := f.status(east, unnamed); return s != nil && s.PRNumber == 1 }, "it isn't compared without an analysis")
	f.syncAlways(server)
	f.eventually(func() bool { return !f.restoredProblem() }, "the problem stays")
}

// TestSelection_RestoredUnreadable has Git away after a restore. The problem stays until the
// workload without a Tailoring is compared, or has nothing to do with Git any more.
func TestSelection_RestoredUnreadable(t *testing.T) {
	for name, end := range map[string]func(*fixture, faulty){
		"compared":      func(_ *fixture, git faulty) { git.err.Store(nil) },
		"no policy":     func(f *fixture, _ faulty) { f.deletePolicy("all") },
		"no write-back": func(f *fixture, _ faulty) { f.exec("UPDATE workload_overrides SET write_back = NULL") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			git := faulty{f.git(), &atomic.Pointer[error]{}, &atomic.Int32{}}
			git.err.Store(new(errors.New("away")))
			f.gitProvider = git
			f.policy("all", forAll)
			f.override(inGit)
			east := f.cluster("east", usage(0.1), deployment("api"), namespaceObject())
			east.Restored(t)
			server := f.server(f.db)
			f.sync(server)
			f.track(server)
			f.eventually(func() bool { return f.count("jobs WHERE kind = 'track-pull-request' AND failures > 0") == 1 }, "it isn't compared")
			f.sync(server)
			require.True(t, f.restoredProblem(), "it wasn't compared")

			end(f, git)
			f.syncAlways(server)
			f.eventually(func() bool {
				f.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request' AND leased_until IS NULL")
				return !f.restoredProblem()
			}, "the problem stays")
		})
	}
}

// TestSelection_IgnoredStays has a change that somebody ignored, and then no policy any more.
func TestSelection_IgnoredStays(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	f.policy("all", forAll)
	f.override(inGit)
	east := f.cluster("east", usage(0.1), deployment("api"), namespaceObject())
	proposal := f.unfinished(git)
	git.SetPRState(1, provider.StateClosed, false, engine.SartorIgnoreLabel)
	server := f.server(f.db)
	stop := f.analyze(server)
	f.eventually(func() bool { s := f.status(east, unnamed); return s != nil && s.Ignored }, "it isn't found")
	stop()
	f.deletePolicy("all")
	f.sync(server)
	require.Empty(t, f.names())
	ignored := f.changes(history.Ignored)
	require.Len(t, ignored, 1)
	assert.Equal(t, proposal.ID, ignored[0].ID)
	assert.Empty(t, f.changes(history.Closed))
}

func TestSelection_Hidden(t *testing.T) {
	f := newFixture(t)
	f.policy("all", forAll)
	f.cluster("east", usage(0.1), deployment("api"), deployment("own"), tailoring("own"), namespaceObject())
	server := f.server(f.db)
	f.sync(server)
	all, err := server.Tailorings(t.Context(), access.Everything())
	require.NoError(t, err)
	assert.Len(t, all, 2)
	shown, err := server.AllStore(func(context.Context) access.Scope { return access.Everything() }).Tailorings(t.Context(), store.Filter{})
	require.NoError(t, err)
	require.Len(t, shown, 1, "API v1 and MCP don't know them")
	assert.Equal(t, "own", shown[0].Name)
}

// TestSelection_Limit has more workloads than may wait for their first analysis at once.
func TestSelection_Limit(t *testing.T) {
	f := newFixture(t)
	f.policy("all", forAll)
	objects := append(make([]client.Object, 0, maxWaiting+53), deployment("own"), tailoring("own"), namespaceObject())
	for i := range maxWaiting + 50 {
		objects = append(objects, deployment(fmt.Sprintf("w%03d", i)))
	}
	f.cluster("east", usage(0.1), objects...)
	server := f.server(f.db)
	require.NoError(t, server.syncJobs(t.Context()))
	f.sync(server)
	assert.Len(t, f.names(), maxWaiting-1, "the analysis of own is due as well")
	f.sync(server)
	assert.Len(t, f.names(), maxWaiting-1, "nothing was analyzed yet")

	f.exec("UPDATE jobs SET run_at = now() + interval '1 hour' WHERE kind = 'analyze' AND key LIKE '%w00%'")
	f.sync(server)
	assert.Equal(t, maxWaiting, f.count("jobs WHERE kind = 'analyze' AND run_at <= now()"), "as many as were analyzed")
	f.exec("UPDATE jobs SET run_at = now() + interval '1 hour' WHERE kind = 'analyze'")
	f.sync(server)
	assert.Len(t, f.names(), maxWaiting+50)

	f.exec("UPDATE jobs SET run_at = now()")
	f.deletePolicy("all")
	f.sync(server)
	assert.Empty(t, f.names(), "the limit doesn't keep what has to go")
}

// overloaded returns a server that can't keep up: every workload that was analyzed is due
// again before the last one of the others is.
func (f *fixture) overloaded(more int, objects ...client.Object) (*fleettest.Cluster, *Fleet) {
	f.t.Helper()
	for i := range maxWaiting + more {
		objects = append(objects, deployment(fmt.Sprintf("w%03d", i)))
	}
	east := f.cluster("east", usage(0.1), objects...)
	server := f.server(f.db)
	f.sync(server)
	f.analyzed()
	return east, server
}

// analyzed makes all analyses due again that were due.
func (f *fixture) analyzed() {
	f.exec("UPDATE jobs SET attempt = attempt + 1, run_at = now() - interval '1 second' WHERE kind = 'analyze'")
}

// TestSelection_Overloaded has more due analyses than the limit all the time.
func TestSelection_Overloaded(t *testing.T) {
	f := newFixture(t)
	f.policy("all", forAll)
	_, server := f.overloaded(2*maxWaiting+50, namespaceObject())
	for _, want := range []int{2 * maxWaiting, 3 * maxWaiting, 3*maxWaiting + 50} {
		require.GreaterOrEqual(t, f.count("jobs WHERE kind = 'analyze' AND run_at <= now()"), maxWaiting)
		f.sync(server)
		assert.Len(t, f.names(), want, "those that were analyzed before don't count")
		f.sync(server)
		assert.Len(t, f.names(), want, "the others weren't analyzed yet")
		f.analyzed()
	}
}

// TestSelection_LimitAway has a cluster without an agent, whose workloads can't be analyzed.
func TestSelection_LimitAway(t *testing.T) {
	f := newFixture(t)
	f.policy("all", forAll)
	_, server := f.overloaded(50, namespaceObject())
	f.exec("UPDATE jobs SET attempt = 0")
	f.exec("UPDATE agents SET closed_at = now()")
	f.sync(server)
	assert.Len(t, f.names(), maxWaiting, "they wait for their agent")
	west := f.cluster("west", usage(0.1), deployment("api"), namespaceObject())
	f.sync(server)
	assert.Equal(t, 1, f.count(fmt.Sprintf("policy_tailorings WHERE cluster_id = %d", west.ID)), "they don't keep others waiting")
}

// TestSelection_LimitKnown has a backlog that never gets empty when a Tailoring is deleted
// whose pull request is open, and then created again.
func TestSelection_LimitKnown(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	own := written("api", "east.yaml")
	east := f.cluster("east", usage(0.1), own, deployment("api"), namespaceObject())
	first := f.server(f.db)
	f.sync(first)
	stop := f.analyze(first)
	number := f.waitForPR(east).PRNumber
	stop()

	f.policy("all", forAll)
	f.override(inGit)
	objects := make([]client.Object, 0, 3+3*maxWaiting)
	objects = append(objects, own, deployment("api"), namespaceObject())
	for i := range 3 * maxWaiting {
		objects = append(objects, deployment(fmt.Sprintf("w%03d", i)))
	}
	east.Send(t, objects...)
	f.sync(first)
	require.Len(t, f.names(), maxWaiting)

	next := func() (key string) {
		f.t.Helper()
		server := f.server(f.db)
		lease := f.texts("SELECT key FROM jobs WHERE kind = 'analyze' AND run_at <= now() ORDER BY run_at LIMIT 1")
		require.Len(t, lease, 1)
		stop := f.analyze(server)
		f.eventually(func() bool {
			return f.count("jobs WHERE attempt > 0 AND leased_until IS NULL AND key = '"+lease[0]+"'") == 1
		}, "no analysis")
		stop()
		return lease[0]
	}
	east.Send(t, objects[1:]...)
	f.sync(first)
	assert.Contains(t, f.names(), unnamed, "it isn't new")
	assert.Equal(t, keyOf(east.ID, types.NamespacedName{Namespace: "payments", Name: unnamed}), next(), "it goes first")
	require.NotNil(t, f.status(east, unnamed))
	assert.Equal(t, number, f.status(east, unnamed).PRNumber)
	f.sync(first)
	assert.Equal(t, 1, f.count("jobs WHERE kind = 'track-pull-request' AND key LIKE '%:api'"), "it is followed")

	f.exec("UPDATE jobs SET attempt = 0, run_at = now() - interval '1 hour' WHERE kind = 'analyze' AND key LIKE '%:w%'")
	east.Send(t, objects...)
	f.sync(first)
	assert.Equal(t, keyOf(east.ID, client.ObjectKeyFromObject(own)), next(), "a new Tailoring doesn't wait for them either")
	assert.Equal(t, number, f.status(east, "api").PRNumber)
	assert.Len(t, git.PullRequests(), 1)
}

// TestSelection_LimitHistory has a workload that was analyzed long ago, without a result now.
func TestSelection_LimitHistory(t *testing.T) {
	f := newFixture(t)
	f.policy("all", forAll)
	east, server := f.overloaded(100, namespaceObject())
	f.exec("UPDATE jobs SET attempt = 0")
	f.exec(fmt.Sprintf(`INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component)
		SELECT %d, 'payments', 'apps', 'Deployment', 'w' || to_char(n, 'FM000'), '' FROM generate_series(0, 299) n ON CONFLICT DO NOTHING`, east.ID))
	f.sync(server)
	assert.Len(t, f.names(), maxWaiting+100)
}

// TestLate has analyses that are repeated later than they should.
func TestLate(t *testing.T) {
	f := newFixture(t)
	f.cluster("east", usage(0.1), tailoring("api"), deployment("api"), namespaceObject())
	server := f.server(f.db)
	server.Interval = 6 * time.Hour
	f.sync(server)
	late := func() string {
		t.Helper()
		l, err := server.Late(t.Context())
		require.NoError(t, err)
		if l == nil {
			return ""
		}
		return l.String()
	}
	f.exec("UPDATE jobs SET run_at = now() - interval '1 hour'")
	assert.Empty(t, late(), "a first analysis isn't a repeat")
	f.exec("UPDATE jobs SET attempt = 1, run_at = now() - interval '30 minutes'")
	assert.Empty(t, late())
	f.exec("UPDATE jobs SET run_at = now() - interval '40 minutes'")
	assert.Contains(t, late(), "40m")
	assert.Contains(t, late(), "6h0m0s")
	server.Interval = 2 * time.Minute
	f.exec("UPDATE jobs SET run_at = now() - interval '90 seconds'")
	assert.Empty(t, late(), "a short interval isn't exact")
	f.exec("UPDATE jobs SET run_at = now() - interval '3 minutes'")
	assert.Contains(t, late(), "3m0s")
	require.NoError(t, server.checkLate(t.Context()))
	assert.True(t, server.late)
	f.exec("UPDATE agents SET closed_at = now()")
	assert.Empty(t, late(), "an agent that is away is another problem")
	require.NoError(t, server.checkLate(t.Context()))
	assert.False(t, server.late)
}
