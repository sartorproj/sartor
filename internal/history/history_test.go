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

package history

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/jobs"
)

const home = "home"

type tailorings struct {
	items []autoscalingv1alpha1.Tailoring
}

var everything = Filter{Scope: access.Everything()}

func (s *tailorings) list(context.Context) ([]autoscalingv1alpha1.Tailoring, error) {
	return s.items, nil
}

// record runs the job until it has succeeded once.
func record(t *testing.T, db *database.DB, r *Recorder) {
	t.Helper()
	_, err := db.Exec(t.Context(), "UPDATE jobs SET run_at = now()")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	job := r.Job()
	run := job.Run
	job.Run = func(jobCtx context.Context, lease *jobs.Lease) error {
		defer cancel()
		assert.NoError(t, run(jobCtx, lease))
		return nil
	}
	jobs.NewRunner(db, logr.Discard()).Run(ctx, job)
}

func at(day, hour int) metav1.Time {
	return metav1.NewTime(time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, day).Add(time.Duration(hour) * time.Hour))
}

func point(day, hour int, cpu int64) Point {
	return Point{Time: at(day, hour), Replicas: new(int32(2)), CPURequestMilli: &cpu}
}

func cpus(points []Point) (values []int64) {
	for _, p := range points {
		values = append(values, *p.CPURequestMilli)
	}
	return values
}

func tailoring(name, target string) autoscalingv1alpha1.Tailoring {
	t := autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name, UID: types.UID(name), ResourceVersion: "1"}}
	t.Spec.Target = autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: target}
	return t
}

func change(number int, state string, created metav1.Time) autoscalingv1alpha1.ChangeRecord {
	return autoscalingv1alpha1.ChangeRecord{
		PRNumber: number, PRUrl: fmt.Sprintf("https://git.example.com/pr/%d", number), State: state, CreatedAt: created,
	}
}

func TestRecorder(t *testing.T) {
	db := databasetest.New(t)
	reader := NewReader(db)
	s := &tailorings{items: []autoscalingv1alpha1.Tailoring{tailoring("a", "web"), tailoring("b", "worker"), tailoring("empty", "none")}}
	a, b := &s.items[0], &s.items[1]
	a.Status.RecommendationHistory = []Point{point(-2, 3, 100), point(-1, 3, 200)}
	a.Status.Changes = []autoscalingv1alpha1.ChangeRecord{change(1, "open", at(-1, 4))}
	b.Spec.Target.Cluster = "other"
	b.Status.RecommendationHistory = []Point{point(-1, 1, 50), {Time: at(0, 0)}}
	r := NewRecorder(s.list, home, logr.Discard())
	record(t, db, r)

	web, _ := PointsOf(a, home)
	points, err := reader.Points(t.Context(), access.Everything(), web)
	require.NoError(t, err)
	require.Len(t, points, 2)
	assert.WithinDuration(t, a.Status.RecommendationHistory[0].Time.Time, points[0].Time.Time, 0)
	points[0].Time, points[1].Time = a.Status.RecommendationHistory[0].Time, a.Status.RecommendationHistory[1].Time
	assert.Equal(t, a.Status.RecommendationHistory, points)
	worker, _ := PointsOf(b, home)
	points, err = reader.Points(t.Context(), access.Everything(), worker)
	require.NoError(t, err)
	require.Len(t, points, 2)
	assert.Nil(t, points[1].Replicas, "unknown stays unknown")
	assert.Nil(t, points[1].CPURequestMilli)
	workloads, err := reader.Workloads(t.Context(), everything)
	require.NoError(t, err)
	assert.ElementsMatch(t, []Workload{web, worker}, workloads)

	// The status drops the first day, corrects the second one and gets a third
	// one. The pull request is merged.
	a.ResourceVersion = "2"
	a.Status.RecommendationHistory = []Point{point(-1, 9, 250), point(0, 0, 300)}
	a.Status.Changes[0].State = "merged"
	// Without a new resource version nothing is read again.
	b.Status.RecommendationHistory = []Point{point(-1, 5, 999)}
	record(t, db, r)
	points, err = reader.Points(t.Context(), access.Everything(), web)
	require.NoError(t, err)
	assert.Equal(t, []int64{100, 250, 300}, cpus(points))
	points, err = reader.Points(t.Context(), access.Everything(), worker)
	require.NoError(t, err)
	assert.Equal(t, int64(50), *points[0].CPURequestMilli)
	changes, err := reader.Changes(t.Context(), ChangeQuery{Filter: everything, Limit: 10})
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Equal(t, "merged", changes[0].Record.State)
	assert.Equal(t, ChangesOf(a, home)[0].ID, changes[0].ID)
	assert.Equal(t, web, changes[0].Workload)

	// Another server knows nothing of what is saved already. An older analysis
	// of the same day doesn't replace a newer one.
	a.Status.RecommendationHistory = []Point{point(-1, 1, 1)}
	a.Status.Changes = nil
	record(t, db, NewRecorder(s.list, home, logr.Discard()))
	points, err = reader.Points(t.Context(), access.Everything(), web)
	require.NoError(t, err)
	assert.Equal(t, []int64{100, 250, 300}, cpus(points))
	changes, err = reader.Changes(t.Context(), ChangeQuery{Filter: everything, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, changes, 1, "a pull request the status no longer has is kept")
}

func TestRecorder_OneTailoringCanNotBeSaved(t *testing.T) {
	db := databasetest.New(t)
	s := &tailorings{items: []autoscalingv1alpha1.Tailoring{tailoring("bad", "bad"), tailoring("good", "good")}}
	for i := range s.items {
		s.items[i].Status.RecommendationHistory = []Point{point(0, 0, 100)}
	}
	bad := change(1, "open", at(0, 0))
	bad.Provider = "a\x00b"
	s.items[0].Status.Changes = []autoscalingv1alpha1.ChangeRecord{bad}
	logged := 0
	record(t, db, NewRecorder(s.list, home, funcr.New(func(_, _ string) { logged++ }, funcr.Options{})))
	workloads, err := NewReader(db).Workloads(t.Context(), everything)
	require.NoError(t, err)
	require.Len(t, workloads, 1)
	assert.Equal(t, "good", workloads[0].Name)
	assert.Equal(t, 1, logged)
}

func TestRecorder_RemovesWhatIsTooOld(t *testing.T) {
	db := databasetest.New(t)
	reader := NewReader(db)
	const keep = 400
	s := &tailorings{items: []autoscalingv1alpha1.Tailoring{tailoring("old", "old"), tailoring("mixed", "mixed")}}
	s.items[0].Status.RecommendationHistory = []Point{point(-keep-2, 0, 1)}
	s.items[1].Status.RecommendationHistory = []Point{point(-keep-2, 0, 1), point(-keep+1, 0, 2)}
	s.items[1].Status.Changes = []autoscalingv1alpha1.ChangeRecord{change(1, "merged", at(-keep-2, 0)), change(2, "merged", at(-keep+1, 0))}
	record(t, db, NewRecorder(s.list, home, logr.Discard()))

	workloads, err := reader.Workloads(t.Context(), everything)
	require.NoError(t, err)
	require.Len(t, workloads, 1)
	points, err := reader.Points(t.Context(), access.Everything(), workloads[0])
	require.NoError(t, err)
	assert.Equal(t, []int64{2}, cpus(points))
	changes, err := reader.Changes(t.Context(), ChangeQuery{Filter: everything, Limit: 10})
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Equal(t, 2, changes[0].Record.PRNumber)
}

func TestReader_Changes(t *testing.T) {
	db := databasetest.New(t)
	reader := NewReader(db)
	s := &tailorings{items: []autoscalingv1alpha1.Tailoring{tailoring("a", "web"), tailoring("b", "web")}}
	s.items[1].Spec.Target.Cluster = "other"
	for i := range 6 {
		state := "open"
		if i%2 == 1 {
			state = "closed"
		}
		// Two of each are created at the same moment.
		c := change(i, state, at(-i/2, 0))
		s.items[i%2].Status.Changes = append(s.items[i%2].Status.Changes, c)
	}
	record(t, db, NewRecorder(s.list, home, logr.Discard()))

	all, err := reader.Changes(t.Context(), ChangeQuery{Filter: everything, Limit: 100})
	require.NoError(t, err)
	require.Len(t, all, 6)
	assert.True(t, slices.IsSortedFunc(all, CompareChanges))
	ids := func(changes []Change) (ids []string) {
		for _, c := range changes {
			ids = append(ids, c.ID)
		}
		return ids
	}
	var paged []string
	for after := (*Position)(nil); ; {
		page, err := reader.Changes(t.Context(), ChangeQuery{Filter: everything, Limit: 1, After: after})
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		paged = append(paged, page[0].ID)
		after = &Position{CreatedAt: page[0].Record.CreatedAt.Time, ID: page[0].ID}
	}
	assert.Equal(t, ids(all), paged)

	apps, none := "apps", ""
	for name, test := range map[string]struct {
		query ChangeQuery
		want  int
	}{
		"cluster":         {ChangeQuery{Filter: Filter{Scope: access.Exactly([]string{"other"})}}, 3},
		"clusters":        {ChangeQuery{Filter: Filter{Scope: access.Exactly([]string{"other", home})}}, 6},
		"unknown cluster": {ChangeQuery{Filter: Filter{Scope: access.Exactly([]string{"x"})}}, 0},
		"workload":        {ChangeQuery{Filter: Filter{Scope: access.Everything(), Namespace: "apps", Kind: "Deployment", Name: "web", Group: &apps, Component: &none}}, 6},
		"other group":     {ChangeQuery{Filter: Filter{Scope: access.Everything(), Group: &none}}, 0},
		"quotes":          {ChangeQuery{Filter: Filter{Scope: access.Everything(), Name: "' OR true --"}}, 0},
		"state":           {ChangeQuery{Filter: everything, State: "closed"}, 3},
		"except":          {ChangeQuery{Filter: everything, Except: ids(all)[:4]}, 2},
		"since":           {ChangeQuery{Filter: everything, Since: new(at(-1, 0).Time)}, 4},
		"before":          {ChangeQuery{Filter: everything, Before: new(at(-1, 0).Time)}, 2},
	} {
		test.query.Limit = 100
		found, err := reader.Changes(t.Context(), test.query)
		require.NoError(t, err, name)
		assert.Len(t, found, test.want, name)
		test.query.Limit = 1
		counts, err := reader.CountChanges(t.Context(), test.query)
		require.NoError(t, err, name)
		assert.Equal(t, test.want, counts[Opened]+counts[Closed], name)
		for _, c := range found {
			assert.True(t, test.query.Matches(c.Workload), name)
		}
	}
}

func TestReader_DatabaseAway(t *testing.T) {
	db, err := database.Open("postgres://127.0.0.1:1/none")
	require.NoError(t, err)
	defer db.Close()
	reader := NewReader(db)
	_, err = reader.Points(t.Context(), access.Everything(), Workload{})
	require.ErrorIs(t, err, database.ErrUnavailable)
	_, err = reader.Changes(t.Context(), ChangeQuery{Filter: everything})
	require.ErrorIs(t, err, database.ErrUnavailable)
	_, err = reader.Workloads(t.Context(), everything)
	require.ErrorIs(t, err, database.ErrUnavailable)
}

func TestMergePoints(t *testing.T) {
	merged := MergePoints(
		[]Point{point(-3, 0, 1), point(-2, 5, 2)},
		[]Point{point(-2, 4, 9), point(-1, 0, 3)},
	)
	assert.Equal(t, []int64{1, 2, 3}, cpus(merged))
	assert.Empty(t, MergePoints(nil, nil))
}

func TestHistoryOf_TargetChanged(t *testing.T) {
	item := tailoring("a", "new")
	item.Status.ObservedTarget = &autoscalingv1alpha1.TargetIdentity{Group: "apps", Kind: "Deployment", Namespace: "apps", Name: "old"}
	item.Status.RecommendationHistory = []Point{point(0, 0, 1)}
	unknown, known := change(1, "open", at(0, 0)), change(0, "open", at(0, 0))
	known.Target = &autoscalingv1alpha1.TargetIdentity{Group: "apps", Kind: "Deployment", Namespace: "apps", Name: "older", Cluster: "other"}
	known.PRUrl = ""
	item.Status.Changes = []autoscalingv1alpha1.ChangeRecord{known, unknown}

	workload, points := PointsOf(&item, home)
	assert.Equal(t, "old", workload.Name)
	assert.Equal(t, home, workload.Cluster)
	assert.Len(t, points, 1)
	changes := ChangesOf(&item, home)
	assert.Equal(t, "older", changes[0].Workload.Name)
	assert.Equal(t, "other", changes[0].Workload.Cluster)
	assert.Equal(t, "old", changes[1].Workload.Name)
	assert.NotEqual(t, changes[0].ID, changes[1].ID)
	assert.NotEqual(t, changes[0].ID, ChangesOf(&item, "elsewhere")[0].ID, "without a URL the number is only unique in the cluster")
	assert.Equal(t, changes[1].ID, ChangesOf(&item, "elsewhere")[1].ID)

	item.Status.ObservedTarget = nil
	item.Status.LastAnalysis = &autoscalingv1alpha1.AnalysisResult{}
	item.Generation, item.Status.ObservedGeneration = 2, 1
	_, points = PointsOf(&item, home)
	assert.Empty(t, points, "nobody knows which workload they are about")
}
