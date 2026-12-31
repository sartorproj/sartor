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
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

var somebody = actor.Actor{Kind: actor.System, Name: "test"}

func change(number int, state string, at time.Time) autoscalingv1alpha1.ChangeRecord {
	return autoscalingv1alpha1.ChangeRecord{
		PRNumber: number, PRUrl: "https://git.example.com/" + string(rune('0'+number)), State: state, CreatedAt: metav1.NewTime(at),
		Before: []autoscalingv1alpha1.ContainerResourcesRecord{}, Written: []autoscalingv1alpha1.ContainerResourcesRecord{},
	}
}

func analysisAt(at time.Time) *autoscalingv1alpha1.AnalysisResult {
	return &autoscalingv1alpha1.AnalysisResult{Timestamp: metav1.NewTime(at), Containers: []autoscalingv1alpha1.ContainerRecommendation{{
		Name: "app", Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse("70m"))}},
	}}}
}

// leftBehind is a Tailoring of a controller that analyzed it at a time and has a
// pull request that somebody closed for good.
func leftBehind(at time.Time) *autoscalingv1alpha1.Tailoring {
	t := tailoring("api")
	c := change(7, provider.StateClosed, at.Add(-time.Hour))
	t.Status = autoscalingv1alpha1.TailoringStatus{
		LastAnalysis: analysisAt(at), ObservedGeneration: 1, TargetFound: true,
		RecommendationHistory: []autoscalingv1alpha1.RecommendationPoint{{Time: metav1.NewTime(at)}},
		Changes:               []autoscalingv1alpha1.ChangeRecord{c},
		PRNumber:              c.PRNumber, PRUrl: c.PRUrl, PRState: autoscalingv1alpha1.PRState(c.State), Ignored: true, BranchName: "sartor/api",
		LastPRUpdateTime: &c.CreatedAt, ObservedTarget: new(t.TargetIdentity()),
	}
	return t
}

func (f *fixture) revision(name string) (n int64) {
	f.t.Helper()
	require.NoError(f.t, f.db.Query(f.t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) },
		"SELECT revision FROM tailoring_status WHERE name = $1", name))
	return n
}

// TestFleet_TakesOver has two servers. The second look at the same status changes
// nothing, and nothing is analyzed before it is due.
func TestFleet_TakesOver(t *testing.T) {
	f := newFixture(t)
	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	asked := false
	metrics := usage(0.1)
	metrics.Before = func(http.ResponseWriter, string) bool { asked = true; return false }
	before := leftBehind(at)
	east := f.cluster("east", metrics, before, deployment("api"))
	one, two := f.server(f.db), f.server(databasetest.Connect(t, f.url))
	f.sync(one)
	stop, stopTwo := f.analyze(one), f.analyze(two)
	got := f.waitFor(east, "api")
	want, err := json.Marshal(before.Status)
	require.NoError(t, err)
	have, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(have))

	require.NoError(t, one.sendResults(t.Context()))
	require.Len(t, f.agents.Results("east"), 1)
	first := f.agents.Results("east")[0]
	assert.Equal(t, "70m", first.GetContainers()[0].GetCpuRequest())
	assert.Len(t, first.GetImported(), 64)

	// The agent removes the last analysis then.
	cleared := before.DeepCopy()
	cleared.Status.LastAnalysis = nil
	east.Send(t, cleared, deployment("api"))
	f.sync(two)
	f.eventually(func() bool { return f.count("jobs WHERE run_at > now() AND leased_until IS NULL") == 1 }, "the job is done")
	assert.EqualValues(t, 1, f.revision("api"))
	assert.Equal(t, 1, f.count("changes WHERE requested_by IS NULL"))
	assert.Equal(t, 1, f.count("recommendation_points"))
	assert.NotNil(t, f.status(east, "api").LastAnalysis)
	stop()
	stopTwo()
	assert.False(t, asked, "it wasn't due")

	// The controller was started again and has opened another pull request.
	later := cleared.DeepCopy()
	c := change(8, provider.StateOpen, at.Add(30*time.Second))
	later.Status.LastAnalysis = analysisAt(at.Add(30 * time.Second))
	later.Status.Changes = append([]autoscalingv1alpha1.ChangeRecord{c}, later.Status.Changes...)
	later.Status.PRNumber, later.Status.PRUrl, later.Status.PRState, later.Status.Ignored = c.PRNumber, c.PRUrl, autoscalingv1alpha1.PRState(c.State), false
	east.Send(t, later, deployment("api"))
	f.sync(two)
	f.analyze(one)
	f.eventually(func() bool { return f.status(east, "api").PRNumber == 8 }, "it is taken over again")
	assert.Len(t, f.status(east, "api").Changes, 2)
	assert.False(t, f.status(east, "api").Ignored)
}

func TestFleet_TakesOverLater(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", usage(0.1), leftBehind(time.Now().Add(-time.Minute)), deployment("api"))
	server := f.server(f.db)
	const failed = `collectors = replace(collectors::text, '"active"', '"failed"')::jsonb`
	east.Set(t, failed)
	f.sync(server)
	f.analyze(server)
	f.eventually(func() bool {
		return f.count("jobs WHERE run_at > now() + interval '30 seconds' AND leased_until IS NULL") == 1
	}, "it waits")
	assert.Nil(t, f.status(east, "api"), "what the controller has left isn't known")
	east.Set(t, `collectors = replace(collectors::text, '"failed"', '"active"')::jsonb`)
	f.exec("UPDATE jobs SET run_at = now()")
	assert.Equal(t, 7, f.waitFor(east, "api").PRNumber)
}

func TestPlaces_Leftover(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", nil, leftBehind(time.Now()))
	server := f.server(f.db)
	for collectors, want := range map[string][2]bool{
		`[{"kind": "Tailoring", "state": "failed"}, {"kind": "TailoringStatus", "state": "active"}]`: {true, false},
		`[{"kind": "TailoringStatus", "state": "active", "omitted": 1}]`:                             {false, false},
		`[{"kind": "TailoringStatus", "state": "failed"}]`:                                           {false, true},
		// An agent from before this was sent.
		`[{"kind": "Tailoring", "state": "active"}]`: {false, false},
		`[]`: {false, false},
	} {
		east.Set(t, "collectors = $2", collectors)
		places, err := server.Clusters.Places(t.Context())
		require.NoError(t, err)
		assert.Equal(t, want, [2]bool{places[0].Leftover, places[0].LeftoverUnread}, collectors)
	}
}

func (f *fixture) storeOf(db *database.DB, cluster *fleettest.Cluster) *Store {
	return NewStore(db, cluster.ID, nil, nil)
}

func TestStore_TakeOverInterrupted(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", nil, leftBehind(time.Now()))
	proxy := databasetest.NewProxy(t, f.url)
	db := databasetest.Connect(t, proxy.URL)
	key := types.NamespacedName{Namespace: appNamespace, Name: "api"}
	for n := 1; ; n++ {
		_, err := db.Exec(t.Context(), "SELECT 1")
		require.NoError(t, err)
		proxy.CutAt(n)
		err = f.storeOf(db, east).takeOver(t.Context(), key)
		proxy.Restore()
		if err == nil {
			require.Greater(t, n, 1)
			break
		}
		require.ErrorIs(t, err, database.ErrUnavailable)
		require.Less(t, n, 100)
	}
	assert.EqualValues(t, 1, f.revision("api"))
	assert.Equal(t, 7, f.status(east, "api").PRNumber)
}

func TestStore_TakeOver(t *testing.T) {
	f := newFixture(t)
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	left := leftBehind(at)
	left.UID = "one"
	east := f.cluster("east", nil, left, tailoring("new"))
	s := f.storeOf(f.db, east)
	take := func(name string) {
		t.Helper()
		require.NoError(t, s.takeOver(t.Context(), types.NamespacedName{Namespace: appNamespace, Name: name}))
	}
	take("new")
	assert.Nil(t, f.status(east, "new"), "a controller has left nothing")
	take("missing")

	// A result of another Tailoring with the name doesn't count.
	f.exec(`INSERT INTO tailoring_status (cluster_id, namespace, name, uid, status) SELECT cluster_id, namespace, name, 'zero', '{"prNumber": 3}'
		FROM cluster_objects WHERE kind = 'TailoringStatus'`)
	take("api")
	assert.Equal(t, 7, f.status(east, "api").PRNumber)
	assert.Len(t, f.status(east, "api").Changes, 1)

	// The agent has removed the last analysis, and the database is lost.
	cleared := left.DeepCopy()
	cleared.Status.LastAnalysis = nil
	east.Send(t, cleared, tailoring("new"))
	f.exec("DELETE FROM tailoring_status")
	take("api")
	got := f.status(east, "api")
	assert.Equal(t, 7, got.PRNumber)
	assert.True(t, got.Ignored)
	assert.Len(t, got.Changes, 1)
	assert.Len(t, got.RecommendationHistory, 1)

	// What is left of the last one isn't about the new one.
	again := tailoring("api")
	again.UID = "two"
	east.Send(t, again)
	current, err := s.Tailoring(t.Context(), types.NamespacedName{Namespace: appNamespace, Name: "api"})
	require.NoError(t, err)
	assert.Zero(t, current.Status.PRNumber)
	require.NoError(t, s.SaveStatus(t.Context(), current))
	assert.Equal(t, 1, f.count("tailoring_status WHERE uid = 'two' AND imported = ''"))

	f.exec("UPDATE cluster_objects SET content = jsonb_set(content, '{metadata,uid}', '\"three\"') WHERE kind = 'Tailoring'")
	f.exec("DELETE FROM tailoring_status")
	east.Send(t, left)
	f.exec("UPDATE cluster_objects SET content = jsonb_set(content, '{metadata,uid}', '\"three\"') WHERE kind = 'Tailoring'")
	take("api")
	assert.Nil(t, f.status(east, "api"), "the Tailoring was created again")
}

func TestMerge(t *testing.T) {
	day := func(n int) time.Time { return time.Date(2026, 3, n, 12, 0, 0, 0, time.UTC) }
	point := func(n int) autoscalingv1alpha1.RecommendationPoint {
		return autoscalingv1alpha1.RecommendationPoint{Time: metav1.NewTime(day(n))}
	}
	status := func(analyzed int, points []autoscalingv1alpha1.RecommendationPoint, changes ...autoscalingv1alpha1.ChangeRecord) autoscalingv1alpha1.TailoringStatus {
		s := autoscalingv1alpha1.TailoringStatus{RecommendationHistory: points, Changes: changes, ConsecutiveFailures: int32(analyzed)}
		if analyzed > 0 {
			s.LastAnalysis = analysisAt(day(analyzed))
		}
		if len(changes) > 0 {
			s.PRNumber, s.PRState = changes[0].PRNumber, autoscalingv1alpha1.PRState(changes[0].State)
		}
		return s
	}
	days := func(s autoscalingv1alpha1.TailoringStatus) (out []int) {
		for _, p := range s.RecommendationHistory {
			out = append(out, p.Time.UTC().Day())
		}
		return out
	}
	points := func(n ...int) (out []autoscalingv1alpha1.RecommendationPoint) {
		for _, d := range n {
			out = append(out, point(d))
		}
		return out
	}
	open, merged := provider.StateOpen, provider.StateMerged

	// The server went on without the history of the controller.
	got := merge(status(5, points(4, 5)), status(3, points(2, 3), change(1, open, day(1))))
	assert.Equal(t, []int{2, 3, 4, 5}, days(got))
	assert.Equal(t, 1, got.PRNumber)
	assert.EqualValues(t, 5, got.ConsecutiveFailures)

	// The controller came back and has noticed that the pull request was merged.
	got = merge(status(5, points(5), change(1, open, day(1))), status(6, points(6), change(1, merged, day(1))))
	assert.EqualValues(t, merged, got.PRState)
	require.Len(t, got.Changes, 1)
	assert.Equal(t, merged, got.Changes[0].State)

	// It has noticed that before its first analysis.
	got = merge(status(5, points(5), change(1, open, day(1))), status(0, nil, change(1, merged, day(1))))
	assert.EqualValues(t, merged, got.PRState)
	assert.Equal(t, merged, got.Changes[0].State)
	assert.NotNil(t, got.LastAnalysis)

	// The other way round, the server has noticed it.
	got = merge(status(5, points(5), change(1, merged, day(1))), status(0, nil, change(1, open, day(1))))
	assert.EqualValues(t, merged, got.PRState)
	assert.Equal(t, merged, got.Changes[0].State)

	// It has only failed since then, and the server knows more.
	got = merge(status(5, points(5), change(2, open, day(4)), change(1, merged, day(1))), status(0, nil, change(1, merged, day(1))))
	assert.Equal(t, 2, got.PRNumber)
	assert.Len(t, got.Changes, 2)
	assert.NotNil(t, got.LastAnalysis)

	// The points are about another workload.
	other := status(6, points(6))
	other.ObservedTarget = &autoscalingv1alpha1.TargetIdentity{Kind: "Deployment", Namespace: "a", Name: "b"}
	server := status(5, points(5))
	server.ObservedTarget = &autoscalingv1alpha1.TargetIdentity{Kind: "Deployment", Namespace: "a", Name: "a"}
	assert.Equal(t, []int{6}, days(merge(server, other)))

	many := make([]autoscalingv1alpha1.ChangeRecord, 0, 9)
	for n := range 9 {
		many = append(many, change(9-n, merged, day(9-n)))
	}
	more := make([]autoscalingv1alpha1.ChangeRecord, 0, 5)
	for n := range 5 {
		c := change(n, merged, day(20-n))
		c.PRUrl = "https://git.example.com/other"
		more = append(more, c)
	}
	got = merge(status(5, nil, more...), status(3, nil, many...))
	assert.Len(t, got.Changes, autoscalingv1alpha1.MaxChangeRecords)
	assert.Equal(t, day(20), got.Changes[0].CreatedAt.UTC())
	assert.True(t, engine.SameTarget(got.ObservedTarget, nil))
}

func TestFleet_CheckCentralMetrics(t *testing.T) {
	f := newFixture(t)
	backend := usage(0.1)
	broken := false
	backend.Before = func(w http.ResponseWriter, _ string) bool {
		if broken {
			http.Error(w, "no", http.StatusBadGateway)
		}
		return broken
	}
	f.atelier.Spec.Prometheus.URL = backend.Start(t)
	central := clusters.MetricsCentral
	east := f.cluster("east", nil)
	server := f.server(f.db)
	require.NoError(t, server.Clusters.SetMetrics(t.Context(), "east", &central, nil, somebody))
	check := func() (string, map[clusters.ProblemCode]string) {
		t.Helper()
		require.NoError(t, server.checkMetrics(t.Context()))
		list, err := server.Clusters.List(t.Context(), access.Everything())
		require.NoError(t, err)
		problems := map[clusters.ProblemCode]string{}
		for _, p := range list[0].Problems {
			problems[p.Code] = p.Message
		}
		return list[0].Metrics.Error, problems
	}
	_, problems := check()
	assert.Contains(t, problems[clusters.ProblemMetrics], "can't be told apart by cluster")

	f.atelier.Spec.Prometheus.ClusterLabel = "cluster"
	server = f.server(f.db)
	_, problems = check()
	assert.Contains(t, problems[clusters.ProblemMetrics], "can't be told apart", "it was asked a moment ago")
	east.Set(t, "metrics_checked_at = now() - interval '2 minutes'")
	message, problems := check()
	assert.Empty(t, message)
	assert.Empty(t, problems)

	broken = true
	_, problems = check()
	assert.Empty(t, problems, "all was well a moment ago")
	east.Set(t, "metrics_checked_at = now() - interval '1 hour'")
	_, problems = check()
	assert.NotEmpty(t, problems[clusters.ProblemMetrics])

	broken = false
	wrong := "wrong"
	backend.Containers = nil
	require.NoError(t, server.Clusters.SetMetrics(t.Context(), "east", nil, &wrong, somebody))
	message, problems = check()
	assert.Contains(t, message, `"wrong"`)
	assert.Contains(t, problems[clusters.ProblemMetrics], "check the metrics label")
}

// TestStore_TakeOverEvents has pull requests of a controller from the time when there was
// already an audit log. Only what has a time of its own is an event.
func TestStore_TakeOverEvents(t *testing.T) {
	f := newFixture(t)
	opened := time.Now().UTC().Truncate(time.Second).Add(-3 * time.Hour)
	merged := metav1.NewTime(opened.Add(time.Hour))
	f.exec("UPDATE audit_log SET started_at = now() - interval '1 day'")
	before := left(nil, "")
	first, second, third := change(1, provider.StateMerged, opened), change(2, provider.StateClosed, opened.Add(2*time.Hour)), change(3, provider.StateMerged, opened)
	first.MergedAt = &merged
	before.Status.Changes = []autoscalingv1alpha1.ChangeRecord{second, first, third}
	east := f.cluster("east", nil, before)
	server := f.server(f.db)
	results := NewStore(f.db, east.ID, nil, server.Own)
	results.recordLeft = server.leftRecorder("east")
	require.NoError(t, results.takeOver(t.Context(), client.ObjectKeyFromObject(before)))

	events := func() []string {
		return f.texts(`SELECT action || ' ' || (details->>'number') || ' ' || extract(epoch FROM occurred_at)::bigint
			FROM audit_events WHERE action LIKE 'change.%' ORDER BY 1`)
	}
	want := []string{
		fmt.Sprint("change.merged 1 ", merged.Unix()),
		fmt.Sprint("change.opened 1 ", opened.Unix()), fmt.Sprint("change.opened 2 ", opened.Add(2*time.Hour).Unix()),
		fmt.Sprint("change.opened 3 ", opened.Unix()),
	}
	assert.Equal(t, want, events())
	results.record = server.recorder("east", nil)
	require.NoError(t, results.UpdateStatus(t.Context(), client.ObjectKeyFromObject(before), func(*autoscalingv1alpha1.Tailoring) {}))
	assert.Equal(t, want, events(), "nothing is new for the server")
}

// TestFleet_CheckSource checks the backend of the Atelier, for which no controller has to run.
func TestFleet_CheckSource(t *testing.T) {
	f := newFixture(t)
	backend := usage(0.1)
	asked, broken := 0, false
	backend.Before = func(w http.ResponseWriter, _ string) bool {
		asked++
		if broken {
			http.Error(w, "no", http.StatusBadGateway)
		}
		return broken
	}
	f.atelier.Spec.Prometheus.URL = backend.Start(t)
	server := f.server(f.db)
	connected := func() *bool {
		t.Helper()
		require.NoError(t, server.checkSource(t.Context()))
		s, err := server.MetricsSource(t.Context(), f.atelier, access.Everything())
		require.NoError(t, err)
		return s.Connected
	}
	assert.True(t, *connected())
	first := asked
	assert.Positive(t, first)
	broken = true
	assert.True(t, *connected(), "it was checked a moment ago")
	assert.Equal(t, first, asked)
	f.exec("UPDATE integration_checks SET checked_at = now() - interval '11 minutes'")
	assert.False(t, *connected())
	broken = false
	assert.False(t, *connected())
	f.exec("UPDATE integration_checks SET checked_at = now() - interval '2 minutes'")
	assert.True(t, *connected(), "one that failed is checked again sooner")

	f.atelier.Spec.Prometheus.URL = "http://127.0.0.1:1"
	server = f.server(f.db)
	assert.False(t, *connected(), "another one is checked at once")
	var kept []string
	require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error {
		var name string
		err := rows.Scan(&name)
		kept = append(kept, name)
		return err
	}, "SELECT integration FROM integration_checks"))
	assert.Len(t, kept, 1)
}

// TestClaimMetricsCheck_First makes sure that nobody takes a claim for a result.
func TestClaimMetricsCheck_First(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", nil)
	s := f.server(f.db).Clusters
	due := func() bool {
		t.Helper()
		due, err := s.ClaimMetricsCheck(t.Context(), east.ID)
		require.NoError(t, err)
		return due
	}
	assert.True(t, due())
	list, err := s.List(t.Context(), access.Everything())
	require.NoError(t, err)
	assert.Nil(t, list[0].Metrics.CheckedAt)
	assert.True(t, due())
	require.NoError(t, s.SetMetricsCheck(t.Context(), east.ID, ""))
	assert.False(t, due())
	east.Set(t, "metrics_checked_at = now() - interval '1 hour'")
	assert.True(t, due())
	assert.False(t, due(), "another server does it")
}
