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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// forAPI returns a Tailoring for the workload api that was created at this hour.
func forAPI(name string, hour int) *autoscalingv1alpha1.Tailoring {
	tl := written(name, "east.yaml")
	tl.Spec.Target.Name = "api"
	tl.Spec.WriteBack.Repository = "acme/apps" // Without a host, because addresses of pull requests have another one.
	tl.CreationTimestamp = metav1.NewTime(time.Date(2026, 1, 1, hour, 0, 0, 0, time.UTC))
	return tl
}

// TestRename deletes a Tailoring whose pull request is open and has another one for the
// same workload.
func TestRename(t *testing.T) {
	before, after, third := forAPI("before", 1), forAPI("after", 2), forAPI("third", 3)
	for name, tt := range map[string]struct {
		policy, controller bool
		// steps are the Tailorings that are there one after the other.
		steps [][]client.Object
	}{
		"without a policy":     {false, false, [][]client.Object{{before}, {after}}},
		"with a policy":        {true, false, [][]client.Object{{before}, {after}}},
		"deleted first":        {false, false, [][]client.Object{{before}, {}, {after}}},
		"created first":        {false, false, [][]client.Object{{before}, {before, after}, {after}}},
		"after a controller":   {false, true, [][]client.Object{{before}, {after}}},
		"twice":                {false, false, [][]client.Object{{before}, {after}, {third}}},
		"two others":           {false, false, [][]client.Object{{before}, {third, after}}},
		"two others, one left": {true, false, [][]client.Object{{before}, {before, after, third}, {third, after}, {third}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := f.git()
			f.atelier.Spec.GitProvider.BaseURL = "https://github.example"
			if tt.policy {
				f.policy("all", forAll)
			}
			east := f.cluster("east", usage(0.1), deployment("api"), namespaceObject())
			if tt.controller {
				f.exec("UPDATE agents SET had_controller = true") // Its branches have the name of the Tailoring.
			}
			var id []string
			var last *autoscalingv1alpha1.TailoringStatus
			for i, step := range tt.steps {
				objects := []client.Object{deployment("api"), namespaceObject()}
				for _, tl := range step {
					objects = append(objects, tl.DeepCopyObject().(client.Object))
				}
				east.Send(t, objects...)
				server := f.server(f.db)
				server.Now = func() time.Time { return time.Now().Add(time.Duration(i) * 7 * time.Hour) }
				require.NoError(t, server.syncJobs(t.Context()))
				if len(step) == 0 {
					continue
				}
				f.exec("UPDATE jobs SET run_at = now(), attempt = 0")
				stop := f.analyze(server)
				f.eventually(func() bool {
					return f.count("jobs WHERE kind = 'analyze' AND attempt > 0 AND leased_until IS NULL") == len(step)
				}, "no analysis")
				stop()
				if i == 0 {
					id = f.texts("SELECT id FROM changes")
					require.Len(t, id, 1)
				}
				assert.Equal(t, id, f.texts("SELECT id FROM changes"), "step %d", i)
				assert.Len(t, git.PullRequests(), 1)
				assert.Equal(t, 1, git.Commits())
				name := step[len(step)-1].GetName()
				if len(step) == 2 && i == 1 && step[0] == client.Object(before) || len(step) == 3 {
					name = before.Name
				}
				last = f.status(east, name)
				require.NotNil(t, last)
				assert.Equal(t, 1, last.PRNumber)
				assert.Len(t, last.Changes, 1)
				assert.Equal(t, []string{name}, f.texts("SELECT tailoring_name FROM changes"))
				for _, other := range step {
					if other.GetName() != name {
						assert.Equal(t, engine.ReasonSuperseded, readyCondition(t, f.status(east, other.GetName())).Reason)
						assert.Zero(t, f.status(east, other.GetName()).PRNumber)
					}
				}
			}
			assert.Zero(t, f.count("("+orphans+") o"), "nothing is left of the others")

			git.SetPRState(1, provider.StateClosed, false, engine.SartorIgnoreLabel)
			server := f.server(f.db)
			require.NoError(t, server.syncJobs(t.Context()))
			f.exec("UPDATE jobs SET run_at = now()")
			f.track(server)
			f.eventually(func() bool { return f.count("tailoring_status WHERE status->>'ignored' = 'true'") == 1 }, "it isn't followed")
		})
	}
}

// TestHandOver deletes one of several Tailorings, long before the others are analyzed again.
func TestHandOver(t *testing.T) {
	before, after, third := forAPI("before", 1), forAPI("after", 2), forAPI("third", 3)
	for name, tt := range map[string]struct {
		left []client.Object
		to   string
		// meanwhile happens before the server learns of the deletion.
		meanwhile func(f *fixture)
	}{
		"one left": {[]client.Object{after}, "after", func(*fixture) {}},
		"two left": {[]client.Object{third, after}, "after", func(*fixture) {}},
		"while the agent is away": {[]client.Object{after}, "after", func(f *fixture) {
			f.exec("UPDATE agents SET closed_at = now()")
		}},
		"behind a backlog": {[]client.Object{after}, "after", func(f *fixture) {
			f.exec("INSERT INTO jobs (kind, key, cluster_id, attempt, run_at) SELECT 'analyze', '1/x/' || n, 1, 1, now() - interval '1 day' FROM generate_series(1, 500) n")
		}},
		"after a controller": {[]client.Object{after}, "after", func(f *fixture) { f.exec("UPDATE agents SET had_controller = true") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := f.git()
			f.atelier.Spec.GitProvider.BaseURL = "https://github.example"
			copies := func(list ...client.Object) (out []client.Object) {
				for _, o := range append([]client.Object{deployment("api"), namespaceObject()}, list...) {
					out = append(out, o.DeepCopyObject().(client.Object))
				}
				return out
			}
			east := f.cluster("east", usage(0.1), copies(before, after, third)...)
			server := f.server(f.db)
			f.sync(server)
			stop := f.analyze(server)
			f.eventually(func() bool {
				return f.count("jobs WHERE kind = 'analyze' AND attempt > 0 AND leased_until IS NULL") == 3
			}, "no analysis")
			stop()
			require.Equal(t, 1, f.status(east, "before").PRNumber)
			id := f.texts("SELECT id FROM changes")
			require.NoError(t, server.handOver(t.Context()))
			require.Zero(t, f.status(east, tt.to).PRNumber, "the older one is still there")

			tt.meanwhile(f)
			east.Send(t, copies(tt.left...)...) // Like a full snapshot, it only says what is there.
			require.NoError(t, server.handOver(t.Context()))
			assert.Nil(t, f.status(east, "before"))
			s := f.status(east, tt.to)
			assert.Equal(t, 1, s.PRNumber)
			assert.Equal(t, id, f.texts("SELECT id FROM changes"))
			assert.Equal(t, []string{tt.to}, f.texts("SELECT tailoring_name FROM changes"))
			assert.Equal(t, []string{tt.to}, f.texts("SELECT split_part(key, '/', 3) FROM jobs WHERE kind = 'analyze' AND run_at = '-infinity'"))
			revision := f.revision(tt.to)
			require.NoError(t, server.handOver(t.Context()))
			assert.Equal(t, revision, f.revision(tt.to), "once is enough")

			// It is followed at once, and the next analysis opens nothing.
			f.exec("DELETE FROM jobs WHERE key LIKE '1/x/%'")
			require.NoError(t, server.syncJobs(t.Context()))
			git.SetPRState(1, "", true)
			f.track(server)
			f.eventually(func() bool { return f.status(east, tt.to).PRState == autoscalingv1alpha1.PRStateMerged }, "it isn't followed")
			f.exec("UPDATE agents SET closed_at = NULL")
			f.analyze(server)
			f.eventually(func() bool { return !superseded(&autoscalingv1alpha1.Tailoring{Status: *f.status(east, tt.to)}) }, "no analysis")
			assert.Equal(t, id, f.texts("SELECT id FROM changes"))
			assert.Len(t, git.PullRequests(), 1)
		})
	}
}

// TestHandOver_Not has results that nobody may take over now.
func TestHandOver_Not(t *testing.T) {
	f := newFixture(t)
	f.git()
	f.atelier.Spec.GitProvider.BaseURL = "https://github.example"
	remote := forAPI("remote", 2)
	remote.Spec.Target.Cluster = "east"
	east := f.cluster("east", usage(0.1), forAPI("before", 1), deployment("api"), namespaceObject())
	west := f.cluster("west", usage(0.1), remote)
	server := f.server(f.db)
	f.sync(server)
	stop := f.analyze(server)
	f.eventually(func() bool {
		return f.count("jobs WHERE kind = 'analyze' AND attempt > 0 AND leased_until IS NULL") == 2
	}, "no analysis")
	stop()
	stays := func(why string) {
		t.Helper()
		require.NoError(t, server.handOver(t.Context()))
		require.NotNil(t, f.status(east, "before"), why)
		assert.Equal(t, 1, f.status(east, "before").PRNumber)
	}
	east.Send(t, deployment("api"), namespaceObject())
	stays("the Tailorings of the cluster can be missing for a while")
	assert.Zero(t, f.status(west, "remote").PRNumber)

	web := forAPI("web", 1)
	web.Spec.Target.APIVersion, web.Spec.Target.Kind = "apps/v1", "StatefulSet"
	east.Send(t, web, deployment("api"), namespaceObject())
	require.NoError(t, server.syncJobs(t.Context()))
	stays("another kind")

	after := forAPI("after", 1)
	east.Send(t, after, deployment("api"), namespaceObject())
	stays("it has no job yet")
	require.NoError(t, server.syncJobs(t.Context()))
	f.exec("UPDATE jobs SET leased_until = now() + interval '1 minute'")
	stays("a server analyzes it")
	f.exec("UPDATE jobs SET leased_until = NULL")
	east.Report(t, "sartor/controller")
	stays("a controller is in charge")
	east.Report(t, "")
	east.Send(t, after, deployment("api"), namespaceObject())

	after.Status.PRNumber, after.Status.LastAnalysis = 7, &autoscalingv1alpha1.AnalysisResult{}
	east.Results(t, after)
	stays("it has a pull request of its own")
	f.exec("DELETE FROM tailoring_status WHERE name = 'after'")

	// One that can't be read doesn't keep the others waiting, and isn't lost.
	f.exec(`INSERT INTO tailoring_status (cluster_id, namespace, name, uid, status) SELECT cluster_id, namespace, 'broken', 'broken',
		(status::jsonb || '{"prNumber": "x"}')::json FROM tailoring_status WHERE name = 'before'`)
	require.ErrorContains(t, server.handOver(t.Context()), "can't take over from payments/broken")
	assert.Equal(t, 1, f.status(east, "after").PRNumber)
	assert.Equal(t, 1, f.count("tailoring_status WHERE name = 'broken'"))
}

// failing makes this statement for a table fail until it returns.
func (f *fixture) failing(statement, table string, during func()) {
	f.t.Helper()
	if statement == "SELECT" {
		f.exec("ALTER TABLE " + table + " RENAME TO hidden")
		during()
		f.exec("ALTER TABLE hidden RENAME TO " + table)
		return
	}
	f.exec("CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$")
	f.exec("CREATE TRIGGER refuse BEFORE " + statement + " ON " + table + " FOR EACH STATEMENT EXECUTE FUNCTION refuse()")
	during()
	f.exec("DROP TRIGGER refuse ON " + table)
}

// TestTakeover_Fails has a database that refuses one statement after the other. Nothing
// may be half done, and the next attempt goes on.
func TestTakeover_Fails(t *testing.T) {
	f := newFixture(t)
	git := f.git()
	f.atelier.Spec.GitProvider.BaseURL = "https://github.example"
	east := f.cluster("east", usage(0.1), forAPI("before", 1), deployment("api"), deployment("gone"), namespaceObject())
	server := f.server(f.db)
	f.policy("all", forAll)
	f.sync(server)
	stop := f.analyze(server)
	f.eventually(func() bool { s := f.status(east, "before"); return s != nil && s.PRNumber == 1 }, "no pull request")
	stop()
	state := func() []string {
		return f.texts(`SELECT name FROM policy_tailorings UNION ALL SELECT 'result ' || name FROM tailoring_status
			UNION ALL SELECT 'change ' || id || tailoring_name FROM changes UNION ALL SELECT 'job ' || key FROM jobs WHERE kind = 'analyze' ORDER BY 1`)
	}

	east.Send(t, deployment("api"), deployment("new"), namespaceObject())
	before := state()
	for _, on := range [][2]string{
		{"SELECT", "policies"}, {"SELECT", "agents"}, {"SELECT", "cluster_objects"}, {"SELECT", "workload_overrides"}, {"SELECT", "policy_tailorings"},
		{"SELECT", "workloads"}, {"SELECT", "tailoring_status"}, {"SELECT", "jobs"},
		{"DELETE", "policy_tailorings"}, {"INSERT", "policy_tailorings"}, {"INSERT", "jobs"},
	} {
		f.failing(on[0], on[1], func() { require.Error(t, server.selectWorkloads(t.Context(), server.DB.InTx), on) })
		assert.Equal(t, before, state(), on)
	}
	require.NoError(t, server.selectWorkloads(t.Context(), server.DB.InTx))
	assert.Equal(t, []string{unnamed, "Deployment.apps:new"}, f.names())

	east.Send(t, forAPI("after", 2), deployment("api"), namespaceObject())
	f.sync(server)
	before = state()
	places, err := server.Clusters.Places(t.Context())
	require.NoError(t, err)
	s := storeOf(t, f, east)
	key := client.ObjectKey{Namespace: "payments", Name: "after"}
	after, err := s.Tailoring(t.Context(), key)
	require.NoError(t, err)
	for _, on := range [][2]string{
		{"SELECT", "tailoring_status"}, {"SELECT", "tailorings"}, {"DELETE", "tailoring_status"}, {"INSERT", "tailoring_status"},
		{"SELECT", "change_proposals"}, {"SELECT", "withdrawn_changes"}, {"SELECT", "recommendation_points"}, {"SELECT", "changes"},
	} {
		f.failing(on[0], on[1], func() {
			_, err := server.adopt(t.Context(), s, &places[0], after.DeepCopy())
			require.Error(t, err, on)
			require.Error(t, server.handOver(t.Context()), on)
		})
		assert.Equal(t, before, state(), on)
	}
	for _, on := range [][2]string{{"SELECT", "agents"}, {"SELECT", "cluster_objects"}, {"SELECT", "jobs"}, {"UPDATE", "jobs"}} {
		f.failing(on[0], on[1], func() { require.Error(t, server.handOver(t.Context()), on) })
		assert.Equal(t, before, state(), on)
	}
	f.failing("SELECT", "jobs", func() {
		require.Error(t, server.newFirst(t.Context()))
		require.Error(t, server.checkLate(t.Context()))
	})
	f.failing("SELECT", "agents", func() { require.Error(t, server.checkLate(t.Context())) })
	moved, err := server.adopt(t.Context(), s, &places[0], after)
	require.NoError(t, err)
	assert.True(t, moved)
	assert.Equal(t, 1, f.status(east, "after").PRNumber)
	assert.Equal(t, []string{"after"}, f.texts("SELECT tailoring_name FROM changes"))
	assert.Len(t, git.PullRequests(), 1)
}

// TestRename_OwnCluster has an older Tailoring for the workload in the cluster of the
// server, which has no agent.
func TestRename_OwnCluster(t *testing.T) {
	f := newFixture(t)
	own, other := forAPI("own", 1), forAPI("other", 1)
	own.Spec.Target.Cluster, other.Spec.Target.Name = "central", "web"
	f.own = []client.Object{own, other}
	remote := forAPI("remote", 2)
	remote.Spec.Target.Cluster = "central"
	f.cluster("west", usage(0.1), remote)
	by, err := f.server(f.db).supersededBy(t.Context(), "west", remote)
	require.NoError(t, err)
	assert.Contains(t, by, "payments/own in the cluster server")
}

// TestNewTailoringFirst has more late repeats than the server can do.
func TestNewTailoringFirst(t *testing.T) {
	f := newFixture(t)
	created := tailoring("api")
	created.CreationTimestamp = metav1.NewTime(time.Now().Add(-9 * time.Minute))
	east := f.cluster("east", usage(0.1), created, deployment("api"), tailoring("old"), deployment("old"), namespaceObject())
	server := f.server(f.db)
	server.Jitter = func(*autoscalingv1alpha1.Tailoring) float64 { return 1 }
	f.sync(server)
	const its = " AND key LIKE '%/api'"
	result := func(name, status string) {
		f.exec(fmt.Sprintf(`INSERT INTO tailoring_status (cluster_id, namespace, name, uid, status)
			SELECT cluster_id, namespace, name, content->'metadata'->>'uid', '%s' FROM tailorings WHERE name = '%s'
			ON CONFLICT (cluster_id, namespace, name) DO UPDATE SET status = excluded.status`, status, name))
	}
	result("old", `{"lastAnalysis": {}}`)
	f.exec("UPDATE jobs SET run_at = now() + interval '1 hour', attempt = 1 WHERE key LIKE '%/old'")
	stop := f.analyze(server)
	f.eventually(func() bool { return f.count("jobs WHERE attempt = 1 AND leased_until IS NULL"+its) == 1 }, "it wasn't looked at")
	stop()
	require.Nil(t, f.status(east, "api"), "it waits a moment, so that not all are analyzed at once")
	next := func() string {
		t.Helper()
		f.sync(server)
		return f.texts("SELECT split_part(key, '/', 3) FROM jobs WHERE kind = 'analyze' AND run_at <= now() ORDER BY run_at LIMIT 1")[0]
	}
	f.exec("UPDATE jobs SET run_at = now() - interval '1 hour', attempt = 1 WHERE key LIKE '%/old'")
	assert.Equal(t, "old", next(), "it isn't due yet")

	f.exec("UPDATE jobs SET run_at = now() - interval '1 second' WHERE true" + its)
	assert.Equal(t, "api", next())
	result("api", `{"consecutiveFailures": 1}`)
	f.exec("UPDATE jobs SET run_at = now() - interval '1 second' WHERE true" + its)
	assert.Equal(t, "api", next(), "a failure is no result")
	result("api", `{"lastAnalysis": {}}`)
	f.exec("UPDATE jobs SET run_at = now() - interval '1 second' WHERE true" + its)
	assert.Equal(t, "old", next(), "now it is like the others")
}
