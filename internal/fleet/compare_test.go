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
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/store"
)

const controllerBranch = "sartor/payments/api"

// openedOn opens a pull request on a branch, as a controller has done it.
func openedOn(t *testing.T, git *fakegit.Provider, branch string) *provider.PullRequest {
	t.Helper()
	exists, err := git.BranchExists(t.Context(), "", branch)
	require.NoError(t, err)
	if !exists {
		require.NoError(t, git.CreateBranch(t.Context(), "", branch, "main"))
	}
	pr, err := git.CreatePullRequest(t.Context(), provider.CreatePRRequest{
		Repository: "acme/apps", HeadBranch: branch, BaseBranch: "main",
		Body: "- **Target:** `Deployment/api` in namespace `payments`\n",
	})
	require.NoError(t, err)
	return pr
}

// left is what a controller has left that analyzed the workload long ago. It has
// opened pr in that analysis, or knows of none.
func left(pr *provider.PullRequest, branch string) *autoscalingv1alpha1.Tailoring {
	at := metav1.NewTime(time.Now().Add(-10 * 24 * time.Hour).UTC().Truncate(time.Second))
	tl := written("api", "east.yaml")
	tl.Status = autoscalingv1alpha1.TailoringStatus{
		LastAnalysis: analysisAt(at.Time), ObservedGeneration: 1, TargetFound: true, ObservedTarget: new(tl.TargetIdentity()),
		RecommendationHistory: []autoscalingv1alpha1.RecommendationPoint{{Time: at}},
	}
	if pr == nil {
		return tl
	}
	record := change(pr.Number, provider.StateOpen, at.Time)
	record.PRUrl, record.Provider, record.Target = pr.URL, "github", new(tl.TargetIdentity())
	s := &tl.Status
	s.PRNumber, s.PRUrl, s.PRState, s.BranchName = pr.Number, pr.URL, autoscalingv1alpha1.PRStateOpen, branch
	s.LastPRUpdateTime, s.Changes = &at, []autoscalingv1alpha1.ChangeRecord{record}
	return tl
}

func (f *fixture) analyzedAfterSwitch(c *fleettest.Cluster, want func(*autoscalingv1alpha1.TailoringStatus) bool) *autoscalingv1alpha1.TailoringStatus {
	f.t.Helper()
	server := f.server(f.db)
	f.syncAlways(server)
	f.analyze(server)
	f.eventually(func() bool {
		s := f.status(c, "api")
		return s != nil && s.LastAnalysis != nil && time.Since(s.LastAnalysis.Timestamp.Time) < time.Hour && want(s) &&
			f.count("jobs WHERE kind = 'analyze' AND run_at > now() + interval '1 minute' AND leased_until IS NULL") > 0
	}, "it wasn't analyzed")
	return f.status(c, "api")
}

// isReady tells whether the Ready condition has a reason, also when there is none yet.
func isReady(s *autoscalingv1alpha1.TailoringStatus, reason string) bool {
	if s == nil {
		return false
	}
	c := meta.FindStatusCondition(s.Conditions, engine.ConditionTypeReady)
	return c != nil && c.Reason == reason
}

// TestSwitch turns on the write to Git while a controller has a pull request.
func TestSwitch(t *testing.T) {
	const old = "before/payments/api"
	reason := func(want string) func(*autoscalingv1alpha1.TailoringStatus) bool {
		return func(s *autoscalingv1alpha1.TailoringStatus) bool { return isReady(s, want) }
	}
	close := func(labels ...string) func(*fakegit.Provider) {
		return func(git *fakegit.Provider) { git.SetPRState(1, provider.StateClosed, false, labels...) }
	}
	for name, tt := range map[string]struct {
		branch    string
		unknown   bool
		meanwhile func(*fakegit.Provider)
		ready     string
		state     autoscalingv1alpha1.PRState
		prs       int
		commits   int
	}{
		"open":                {ready: "Ready", state: autoscalingv1alpha1.PRStateOpen, prs: 1, commits: 1},
		"open, other prefix":  {branch: old, ready: "Ready", state: autoscalingv1alpha1.PRStateOpen, prs: 1, commits: 1},
		"open, unknown":       {unknown: true, ready: "Ready", state: autoscalingv1alpha1.PRStateOpen, prs: 1, commits: 1},
		"ignored":             {meanwhile: close(engine.SartorIgnoreLabel), ready: engine.ReasonIgnored, state: autoscalingv1alpha1.PRStateClosed, prs: 1},
		"ignored, unknown":    {unknown: true, meanwhile: close(engine.SartorIgnoreLabel), ready: "CooldownActive", state: autoscalingv1alpha1.PRStateClosed, prs: 1},
		"closed long ago":     {meanwhile: close(), ready: "Ready", state: autoscalingv1alpha1.PRStateOpen, prs: 2, commits: 1},
		"closed, unknown":     {unknown: true, meanwhile: close(), ready: "CooldownActive", state: autoscalingv1alpha1.PRStateClosed, prs: 1},
		"merged long ago":     {meanwhile: func(git *fakegit.Provider) { git.SetPRState(1, "", true) }, ready: "Ready", state: autoscalingv1alpha1.PRStateOpen, prs: 2, commits: 1},
		"merged, unknown":     {unknown: true, meanwhile: func(git *fakegit.Provider) { git.SetPRState(1, "", true) }, ready: "CooldownActive", state: autoscalingv1alpha1.PRStateMerged, prs: 1},
		"ignored, old prefix": {branch: old, meanwhile: close(engine.SartorIgnoreLabel), ready: engine.ReasonIgnored, state: autoscalingv1alpha1.PRStateClosed, prs: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := f.git()
			branch := controllerBranch
			if tt.branch != "" {
				branch = tt.branch
			}
			pr := openedOn(t, git, branch)
			before := left(pr, branch)
			if tt.unknown {
				before = left(nil, "")
			}
			if tt.meanwhile != nil {
				tt.meanwhile(git)
			}
			east := f.cluster("east", usage(0.1), before, deployment("api"), namespaceObject())
			s := f.analyzedAfterSwitch(east, reason(tt.ready))
			assert.Equal(t, tt.state, s.PRState)
			assert.Equal(t, strings.HasPrefix(name, "ignored"), s.Ignored)
			assert.Equal(t, tt.prs, s.PRNumber)
			assert.Len(t, git.PullRequests(), tt.prs)
			assert.Equal(t, tt.commits, git.Commits())
			assert.Empty(t, f.proposals())
			assert.Equal(t, tt.prs, f.count("changes"))
			assert.Equal(t, 1, f.count("recommendation_points WHERE day < now() - interval '2 days'"), "the history of the controller")
			if tt.prs == 2 {
				assert.Equal(t, controllerBranch, s.BranchName, "a controller would find it too")
				assert.NotContains(t, git.PullRequests()[1].Title, "east")
			}
			assert.Positive(t, f.agents.Secured("east"))
		})
	}
}

func TestSwitch_Cooldown(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	before := left(openedOn(t, git, controllerBranch), controllerBranch)
	git.SetPRState(1, provider.StateClosed, false)
	recently := metav1.NewTime(time.Now().Add(-24 * time.Hour))
	before.Status.LastPRUpdateTime = &recently
	before.Status.PRState, before.Status.Changes[0].State = autoscalingv1alpha1.PRStateClosed, provider.StateClosed
	east := f.cluster("east", usage(0.1), before, deployment("api"), namespaceObject())
	s := f.analyzedAfterSwitch(east, func(s *autoscalingv1alpha1.TailoringStatus) bool { return true })
	assert.Equal(t, "CooldownActive", readyCondition(t, s).Reason)
	assert.Len(t, git.PullRequests(), 1)
	assert.Zero(t, git.Commits())
}

// TestSwitch_Interrupted has two servers, one of which loses the database at every
// message.
func TestSwitch_Interrupted(t *testing.T) {
	for n := 1; n <= 70; n += 2 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := f.git()
			before := left(openedOn(t, git, controllerBranch), controllerBranch)
			if n%4 == 1 {
				before = left(nil, "")
			}
			east := f.cluster("east", usage(0.1), before, deployment("api"), namespaceObject())
			f.sync(f.server(f.db))
			proxy := databasetest.NewProxy(t, f.url)
			db := databasetest.Connect(t, proxy.URL)
			_, err := db.Exec(t.Context(), "SELECT 1")
			require.NoError(t, err)
			proxy.CutAt(n)
			time.AfterFunc(700*time.Millisecond, proxy.Restore)
			f.analyze(f.server(db))
			if n%3 == 0 {
				f.analyze(f.server(f.db))
			}
			start := time.Now()
			f.eventually(func() bool {
				f.exec("UPDATE jobs SET run_at = now() WHERE failures > 0")
				if time.Since(start) > 3*time.Second {
					// Nobody knows of a lease whose answer was lost.
					start = time.Now()
					f.exec("UPDATE jobs SET leased_until = NULL, run_at = now()")
				}
				s := f.status(east, "api")
				return s != nil && s.PRNumber == 1 && git.Commits() == 1 && isReady(s, "Ready")
			}, "it isn't done")
			assert.Len(t, git.PullRequests(), 1)
			assert.Equal(t, 1, f.count("changes"))
			assert.Empty(t, f.proposals())
		})
	}
}

// TestSwitch_SharedNames has the same Tailoring in two clusters and one repository.
// The pull request on the old branch doesn't say whose it is until the cluster that
// knows it has updated it.
func TestSwitch_SharedNames(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	pr := openedOn(t, git, controllerBranch)
	metrics := usage(0.1)
	west := written("api", "west.yaml")
	west.Spec.WriteBack.Repository = "https://github.com/acme/apps.git"
	first := f.cluster("east", metrics, left(pr, controllerBranch), deployment("api"), namespaceObject())
	second := f.cluster("west", metrics, west, deployment("api"), namespaceObject())
	server := f.server(f.db)
	f.sync(server)
	f.exec(fmt.Sprintf("UPDATE jobs SET run_at = now() + interval '1 day' WHERE cluster_id = %d", first.ID))
	stop := f.analyze(server)
	f.eventually(func() bool { return isReady(f.status(second, "api"), engine.ReasonControllerPullRequest) }, "it doesn't wait")
	assert.Zero(t, git.Commits())
	assert.Zero(t, f.status(second, "api").PRNumber)
	require.Len(t, f.proposals(), 1)
	assert.Equal(t, history.WaitController, f.proposals()[0].WaitingFor.Code)

	f.exec(fmt.Sprintf("UPDATE jobs SET run_at = now() WHERE cluster_id = %d", first.ID))
	f.eventually(func() bool { return isReady(f.status(first, "api"), "Ready") }, "it doesn't know its own")
	assert.Equal(t, 1, git.Commits())
	assert.Equal(t, controllerBranch, f.status(first, "api").BranchName)
	assert.Len(t, git.PullRequests(), 1)

	stop()
	later := f.server(f.db)
	later.Now = func() time.Time { return time.Now().Add(7 * time.Hour) }
	f.exec(fmt.Sprintf("UPDATE jobs SET run_at = now() WHERE cluster_id = %d", second.ID))
	f.analyze(later)
	f.eventually(func() bool { return f.status(second, "api").PRNumber == 2 }, "it still waits")
	assert.Equal(t, "sartor/west_payments_deployment_api", f.status(second, "api").BranchName)
	assert.Equal(t, 1, f.status(first, "api").PRNumber)
	assert.Empty(t, f.proposals())
}

func TestShared(t *testing.T) {
	f := newFixture(t)
	f.git()
	east := f.cluster("east", nil, written("api", "a"))
	f.cluster("west", nil, written("other", "a"))
	shared := func(s *Fleet) bool {
		t.Helper()
		yes, err := s.shared(t.Context(), east.ID, written("api", "a"), f.atelier)
		require.NoError(t, err)
		return yes
	}
	assert.False(t, shared(f.server(f.db)))
	own := written("api", "b")
	own.UID = "own"
	assert.True(t, shared(f.serverWith(f.db, own)), "a controller in the cluster of the server")
	own.Spec.WriteBack.Repository = "https://github.com/acme/other"
	assert.False(t, shared(f.serverWith(f.db, own)))
	f.cluster("north", nil, written("api", "b"))
	assert.True(t, shared(f.server(f.db)))
}

func TestGit_Unprepared(t *testing.T) {
	t.Run("an agent without marks", func(t *testing.T) {
		f := newFixture(t)
		f.git()
		east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
		east.Set(t, `capabilities = array_remove(capabilities, 'database-mark/v1')`)
		server := f.server(f.db)
		f.sync(server)
		f.analyze(server)
		f.waitForPR(east)
		assert.Zero(t, f.agents.Secured("east"))
	})
	t.Run("the agent can't keep one", func(t *testing.T) {
		f := newFixture(t)
		git := f.git()
		f.agents.RefuseSecure(errors.New("no permission for the Secret"))
		s := f.analyzedOnce(written("api", "east.yaml"), deployment("api"), namespaceObject())
		assert.Contains(t, readyCondition(t, s).Message, "no permission for the Secret")
		assert.Empty(t, git.PullRequests())
		assert.Len(t, f.proposals(), 1)
	})
	t.Run("the agent is connected to another server", func(t *testing.T) {
		f := newFixture(t)
		f.git()
		east := f.cluster("east", nil)
		server := f.server(f.db)
		east.Set(t, "metrics_source = 'central'")
		f.agents.Disconnect("east")
		ids, err := server.ready(t.Context())
		require.NoError(t, err)
		assert.Empty(t, ids)
		server.WriteToGit = false
		ids, err = server.ready(t.Context())
		require.NoError(t, err)
		assert.Len(t, ids, 1)
	})
}

// backup returns what puts the results and changes back to how they are now.
func (f *fixture) backup() (restore func()) {
	f.t.Helper()
	f.exec("CREATE SCHEMA IF NOT EXISTS backup")
	for _, table := range []string{"tailoring_status", "changes"} {
		f.exec("DROP TABLE IF EXISTS backup." + table)
		f.exec("CREATE TABLE backup." + table + " AS TABLE " + table)
	}
	return func() {
		for _, table := range []string{"tailoring_status", "changes"} {
			f.exec("DELETE FROM " + table)
			f.exec("INSERT INTO " + table + " SELECT * FROM backup." + table)
		}
		f.exec("DELETE FROM jobs")
	}
}

func (f *fixture) restoredProblem() bool {
	return f.count("agent_problems WHERE code = '"+string(clusters.ProblemDatabaseRestored)+"'") > 0
}

// TestRestored has a backup from before something happened to a pull request.
func TestRestored(t *testing.T) {
	merge := func(git *fakegit.Provider) { git.SetPRState(1, "", true) }
	for name, tt := range map[string]struct {
		// opened is whether the pull request is in the backup.
		opened    bool
		meanwhile func(*fakegit.Provider)
		state     autoscalingv1alpha1.PRState
		ignored   bool
	}{
		"before it was opened":            {state: autoscalingv1alpha1.PRStateOpen},
		"before it was opened and merged": {meanwhile: merge, state: autoscalingv1alpha1.PRStateMerged},
		"before it was merged":            {opened: true, meanwhile: merge, state: autoscalingv1alpha1.PRStateMerged},
		"before it was ignored": {opened: true, state: autoscalingv1alpha1.PRStateClosed, ignored: true, meanwhile: func(git *fakegit.Provider) {
			git.SetPRState(1, provider.StateClosed, false, engine.SartorIgnoreLabel)
		}},
	} {
		// eagerly is whether it is compared before an analysis, or at the same time.
		for _, eagerly := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, first %t", name, eagerly), func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				git := f.git()
				east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
				server := f.server(f.db)
				f.sync(server)
				restore := f.backup()
				stop := f.analyze(server)
				f.waitForPR(east)
				stop()
				if tt.opened {
					restore = f.backup()
				}
				if tt.meanwhile != nil {
					tt.meanwhile(git)
				}
				restore()
				east.Restored(t)
				assert.True(t, f.restoredProblem())

				server = f.server(f.db)
				server.Now = func() time.Time { return time.Now().Add(7 * time.Hour) }
				if eagerly {
					f.sync(server)
					f.exec("UPDATE jobs SET run_at = now() + interval '1 hour' WHERE kind = 'analyze'")
					f.track(server)
					f.eventually(func() bool { s := f.status(east, "api"); return s != nil && s.PRState == tt.state }, "it isn't noticed")
					f.syncAlways(server)
					f.eventually(func() bool { return !f.restoredProblem() }, "the problem stays")
					f.exec("UPDATE jobs SET run_at = now()")
					f.analyze(server)
				} else {
					f.syncAlways(server)
					f.track(server)
					f.analyze(server)
				}
				f.eventually(func() bool {
					s := f.status(east, "api")
					return s != nil && s.PRState == tt.state && s.LastAnalysis != nil &&
						f.count("jobs WHERE kind = 'analyze' AND leased_until IS NULL AND run_at > now() + interval '1 minute'") == 1
				}, "it isn't noticed")
				s := f.status(east, "api")
				assert.Equal(t, 1, s.PRNumber)
				assert.Equal(t, tt.ignored, s.Ignored)
				assert.Len(t, git.PullRequests(), 1)
				assert.Equal(t, 1, git.Commits())
				assert.Equal(t, 1, f.count("changes"))
			})
		}
	}
}

// secret is a Git provider that can't read one repository.
type secret struct {
	*fakegit.Provider
	refused *atomic.Int32
}

func (p secret) GetPullRequestByBranch(ctx context.Context, repository, branch string) (*provider.PullRequest, error) {
	if repository == "acme/secret" {
		p.refused.Add(1)
		return nil, errors.New("no permission")
	}
	return p.Provider.GetPullRequestByBranch(ctx, repository, branch)
}

func TestRestored_Unreadable(t *testing.T) {
	f := newFixture(t)
	git := secret{f.git(), &atomic.Int32{}}
	f.gitProvider = git
	other := written("other", "west.yaml")
	other.Spec.WriteBack.Repository = "https://github.com/acme/secret"
	paused := written("paused", "west.yaml")
	paused.Spec.Paused = true
	east := f.cluster("east", usage(0.1), written("api", "east.yaml"), other, paused, tailoring("never"), deployment("api"), deployment("other"), namespaceObject())
	openedOn(t, git.Provider, "sartor/east_payments_deployment_api")
	east.Restored(t)
	server := f.server(f.db)
	f.sync(server)
	assert.Equal(t, 2, f.count("jobs WHERE kind = 'track-pull-request'"), "the others have nothing to compare")
	f.track(server)
	f.eventually(func() bool { return f.status(east, "api") != nil && git.refused.Load() > 0 }, "it isn't compared")
	f.syncAlways(server)
	f.eventually(func() bool { return !f.restoredProblem() }, "one that can't be read keeps the problem")

	f.analyze(server)
	assert.Contains(t, readyCondition(t, f.waitFor(east, "other")).Message, "no permission")
	assert.Equal(t, "CooldownActive", readyCondition(t, f.analyzedAfterSwitch(east, func(*autoscalingv1alpha1.TailoringStatus) bool { return true })).Reason)
	assert.Len(t, git.PullRequests(), 1)
}

func TestRestored_RateLimit(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	east := f.cluster("east", nil, written("api", "east.yaml"))
	east.Restored(t)
	server := f.server(f.db)
	f.exec(`INSERT INTO git_provider_state VALUES ('github', '', now() + interval '10 minutes', '')`)
	f.sync(server)
	f.track(server)
	f.eventually(func() bool {
		return f.count("jobs WHERE kind = 'track-pull-request' AND run_at > now() AND leased_until IS NULL") == 1
	}, "it doesn't wait")
	f.sync(server)
	assert.True(t, f.restoredProblem(), "nothing was compared yet")
	assert.Empty(t, git.Calls)
	assert.Zero(t, f.count("jobs WHERE failures > 0"))
}

// TestRestored_DuringAnalysis has a server that is about to write what it decided
// with the old database.
func TestRestored_DuringAnalysis(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	metrics := usage(0.1)
	var once sync.Once
	var east *fleettest.Cluster
	metrics.Before = func(http.ResponseWriter, string) bool {
		once.Do(func() {
			openedOn(t, git, "sartor/east_payments_deployment_api")
			git.SetPRState(1, provider.StateClosed, false, engine.SartorIgnoreLabel)
			east.Restored(t)
		})
		return false
	}
	east = f.cluster("east", metrics, written("api", "east.yaml"), deployment("api"), namespaceObject())
	status, err := json.Marshal(autoscalingv1alpha1.TailoringStatus{})
	require.NoError(t, err)
	f.exec(`INSERT INTO tailoring_status (cluster_id, namespace, name, uid, status, git_checked_at)
		SELECT cluster_id, namespace, name, COALESCE(content->'metadata'->>'uid', ''), '` + string(status) + `', now() FROM cluster_objects WHERE kind = 'Tailoring'`)
	server := f.server(f.db)
	f.sync(server)
	f.analyze(server)
	f.eventually(func() bool { return f.status(east, "api").Ignored }, "it isn't noticed")
	assert.Zero(t, git.Commits())
}

// TestSwitch_AllInOne has a server that shows the changes of the controller in its own
// cluster and then takes over from it. A change is the same one all the time.
func TestSwitch_AllInOne(t *testing.T) {
	for _, writes := range []bool{false, true} {
		t.Run(fmt.Sprintf("writes %t", writes), func(t *testing.T) {
			f := newFixture(t)
			git := f.git()
			before := left(openedOn(t, git, controllerBranch), controllerBranch)
			before.UID = "one"
			server := f.server(f.db)
			server.WriteToGit = writes
			server.Own = store.Kubernetes{Client: fake.NewClientBuilder().WithScheme(fleettest.Scheme(t)).WithObjects(f.atelier, before).Build()}
			record := func() {
				t.Helper()
				list, err := server.Unrecorded(t.Context())
				require.NoError(t, err)
				for i := range list {
					require.NoError(t, f.db.InTx(t.Context(), func(tx pgx.Tx) error {
						return history.RecordTailoring(t.Context(), tx, &list[i], server.Cluster, nil)
					}))
				}
			}
			record()
			changes := func() []string { return f.texts("SELECT id || ' ' || state FROM changes") }
			require.Len(t, changes(), 1)
			id, _, _ := strings.Cut(changes()[0], " ")

			own := f.cluster(server.Cluster, usage(0.1), before, deployment("api"), namespaceObject())
			f.syncAlways(server)
			f.analyze(server)
			f.track(server)
			f.eventually(func() bool { return isReady(f.status(own, "api"), "Ready") }, "it isn't analyzed")
			record()
			assert.Equal(t, []string{id + " open"}, changes())

			git.MergePR(1, time.Now(), "abc")
			f.eventually(func() bool {
				f.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request' AND leased_until IS NULL")
				return changes()[0] == id+" merged"
			}, "nobody noticed the merge")
			record()
			assert.Equal(t, []string{id + " merged"}, changes(), "the status that the controller left is older")
			assert.Len(t, git.PullRequests(), 1)
		})
	}
}

// TestRestored_Interrupted loses the connection to the database at every step of the
// comparison after a restore.
func TestRestored_Interrupted(t *testing.T) {
	for n := 1; n <= 40; n += 3 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := f.git()
			east := f.cluster("east", usage(0.1), written("api", "east.yaml"), deployment("api"), namespaceObject())
			server := f.server(f.db)
			f.sync(server)
			restore := f.backup()
			stop := f.analyze(server)
			f.waitForPR(east)
			stop()
			git.SetPRState(1, provider.StateClosed, false, engine.SartorIgnoreLabel)
			restore()
			east.Restored(t)
			require.True(t, f.restoredProblem())
			f.sync(server)

			proxy := databasetest.NewProxy(t, f.url)
			db := databasetest.Connect(t, proxy.URL)
			_, err := db.Exec(t.Context(), "SELECT 1")
			require.NoError(t, err)
			proxy.CutAt(n)
			time.AfterFunc(300*time.Millisecond, proxy.Restore)
			later := f.server(db)
			later.Now = func() time.Time { return time.Now().Add(7 * time.Hour) }
			f.track(later)
			f.analyze(later)
			start := time.Now()
			f.eventually(func() bool {
				f.exec("UPDATE jobs SET run_at = now() WHERE failures > 0")
				if time.Since(start) > 3*time.Second {
					// Nobody knows of a lease whose answer was lost.
					start = time.Now()
					f.exec("UPDATE jobs SET leased_until = NULL, run_at = now()")
				}
				_ = server.syncJobs(t.Context())
				s := f.status(east, "api")
				return s != nil && s.Ignored && s.LastAnalysis != nil && !f.restoredProblem()
			}, "it isn't compared")
			assert.Equal(t, 1, git.Commits())
			assert.Len(t, git.PullRequests(), 1)
			assert.Equal(t, 1, f.count("changes"))
		})
	}
}
