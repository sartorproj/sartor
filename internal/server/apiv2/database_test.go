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

package apiv2

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func TestHistoryInTheDatabase(t *testing.T) {
	db := databasetest.New(t)
	// Saved before the status lost its oldest entries, and before two of the
	// workloads were deleted.
	before := full()
	before.Status.RecommendationHistory = append([]autoscalingv1alpha1.RecommendationPoint{point(200, 900)}, before.Status.RecommendationHistory...)
	earlier := &before.Status.RecommendationHistory[2]
	earlier.Time, earlier.CPURequestMilli = metav1.NewTime(earlier.Time.UTC().Truncate(24*time.Hour)), ptr.To[int64](999)
	before.Status.Changes = []autoscalingv1alpha1.ChangeRecord{change(3, "open", 1), change(1, "open", 3), change(0, "merged", 100)}
	deleted := analyzed("east", "shop", "cart", "1")
	deleted.Status.RecommendationHistory = []autoscalingv1alpha1.RecommendationPoint{point(5, 100)}
	deleted.Status.Changes = []autoscalingv1alpha1.ChangeRecord{change(10, "merged", 2)}
	record(t, db, before, deleted)

	c := newTester(t, Options{Database: db}, full())
	var info ServerInfo
	c.get("/server-info", &info)
	assert.Equal(t, DatabaseReady, info.Database)
	require.Len(t, info.Missing, 7)
	assert.Equal(t, "signIn", info.Missing[0].Feature)
	assert.Equal(t, "agents", info.Missing[1].Feature)
	assert.Equal(t, "incidents", info.Missing[6].Feature)

	var past History
	c.get(webPath+"/history", &past)
	require.Len(t, past.Items, 3)
	assert.Equal(t, int64(900), *past.Items[0].CPURequestMilli)
	assert.Equal(t, int64(250), *past.Items[2].CPURequestMilli, "the status is newer")
	const cart = "/clusters/east/namespaces/shop/workloads/Deployment"
	c.get(cart+"/cart/history", &past)
	assert.Len(t, past.Items, 1, "it is kept after the workload")
	c.get(cart+".apps/cart/history?component=", &past)
	assert.Len(t, past.Items, 1)
	c.problem(cart+"/none/history", http.StatusNotFound, auth.CodeNotFound)
	c.problem(cart+"/cart", http.StatusNotFound, auth.CodeNotFound)

	for query, want := range map[string][]int{
		"":                          {3, 2, 10, 1, 0},
		"?state=open":               {3}, // 1 is closed by now
		"?state=closed":             {1},
		"?state=merged":             {2, 10, 0},
		"?cluster=east":             {10},
		"?namespace=apps&name=web":  {3, 2, 1, 0},
		"?kind=StatefulSet":         nil,
		"?kind=Deployment.apps":     {3, 2, 10, 1, 0},
		"?name=x%27%20OR%201%3D1--": nil,
	} {
		var changes ChangeList
		c.get("/changes"+query, &changes)
		got := numbers(changes.Items)
		assert.ElementsMatch(t, want, got, query)
		assert.Equal(t, len(want), changes.Total, query)
		for i := 1; i < len(changes.Items); i++ {
			assert.False(t, changes.Items[i].CreatedAt.After(changes.Items[i-1].CreatedAt), query)
		}
		var paged []int
		separator := "?"
		if query != "" {
			separator = "&"
		}
		for next := ptr.To(""); next != nil; next = changes.NextPageToken {
			token := ""
			if *next != "" {
				token = "&pageToken=" + *next
			}
			c.get("/changes"+query+separator+"pageSize=1"+token, &changes)
			assert.Equal(t, len(want), changes.Total, "%s, whatever page it is", query)
			paged = append(paged, numbers(changes.Items)...)
		}
		assert.Equal(t, got, paged, query)
	}
}

func TestProposedChanges(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db}, full())
	job := history.JobRef{Kind: "analyze", Key: "1/apps/web"}
	_, err := db.Exec(t.Context(), "INSERT INTO jobs (kind, key) VALUES ($1, $2)", job.Kind, job.Key)
	require.NoError(t, err)
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	var id string
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error {
		by := actor.Actor{Kind: actor.APIKey, ID: "key_1", Name: "ci"}
		id, _, err = history.Propose(t.Context(), tx, job, history.Change{
			Workload:    history.Workload{Cluster: "east", Namespace: "apps", Group: "apps", Kind: "Deployment", Name: "web"},
			RequestedBy: &by, TailoringCluster: "east",
		}, "acme/apps", "sartor/x")
		return errors.Join(err, history.Postpone(t.Context(), tx, job, history.Wait{Code: history.WaitRateLimit, Message: "later", Until: &until}))
	}))
	var before, list ChangeList
	c.get("/changes", &before)
	c.get("/changes?phase=all", &list)
	assert.Equal(t, before.Total+1, list.Total)
	assert.Equal(t, 1, list.Phases["proposed"])
	c.get("/changes?phase=proposed&cluster=east", &list)
	require.Len(t, list.Items, 1)
	change := list.Items[0]
	assert.Equal(t, id, change.ID)
	assert.Equal(t, &ChangeWait{Code: history.WaitRateLimit, Message: "later", Until: &until}, change.WaitingFor)
	assert.Equal(t, "ci", change.RequestedBy.Name)
	assert.Nil(t, change.URL)
	assert.Nil(t, change.Number)
	assert.Nil(t, change.State)
	var one ChangeDetail
	c.get("/changes/"+id, &one)
	require.Len(t, one.Events, 1)
	assert.Equal(t, ChangePhase("proposed"), one.Events[0].Phase)
	c.get("/changes?phase=proposed&since="+time.Now().Add(time.Hour).UTC().Format(time.RFC3339), &list)
	assert.Zero(t, list.Total)
	assert.Empty(t, list.Items)
}

// TestClosedChange has a pull request that is closed, opened again, and closed for good.
func TestClosedChange(t *testing.T) {
	db := databasetest.New(t)
	web := analyzed("web", "apps", "web", "250m")
	get := func(state string, ignored bool) (one ChangeDetail, phases []ChangePhase) {
		t.Helper()
		web.Status.Changes = []autoscalingv1alpha1.ChangeRecord{change(1, state, 1)}
		web.Status.PRNumber, web.Status.PRUrl, web.Status.Ignored = 1, web.Status.Changes[0].PRUrl, ignored
		record(t, db, web)
		c := newTester(t, Options{Database: db}, web)
		var list ChangeList
		c.get("/changes", &list)
		require.Len(t, list.Items, 1)
		c.get("/changes/"+list.Items[0].ID, &one)
		for _, e := range one.Events {
			phases = append(phases, e.Phase)
			assert.Equal(t, "sartor", e.Actor.Name)
			assert.WithinRange(t, e.Time, one.CreatedAt, time.Now())
		}
		return one, phases
	}
	_, phases := get("open", false)
	assert.Equal(t, []ChangePhase{PhaseOpened}, phases)
	_, phases = get("closed", false)
	assert.Equal(t, []ChangePhase{PhaseOpened, PhaseClosed}, phases)
	_, phases = get("open", false)
	assert.Equal(t, []ChangePhase{PhaseOpened, PhaseClosed, PhaseOpened}, phases)
	one, phases := get("closed", true)
	assert.Equal(t, PhaseIgnored, one.Phase)
	assert.Equal(t, []ChangePhase{PhaseOpened, PhaseClosed, PhaseOpened, PhaseIgnored}, phases)
}

// TestChangeOfServer has a change of a server whose pull request a controller in its
// cluster goes on with.
func TestChangeOfServer(t *testing.T) {
	db := databasetest.New(t)
	web := analyzed("web", "apps", "web", "250m")
	status := func(id string, changes ...int) {
		web.Status.Changes = nil
		for _, number := range changes {
			web.Status.Changes = append(web.Status.Changes, change(number, "open", number))
		}
		web.Status.Changes[0].ID = id
	}
	status("chg_1", 1)
	record(t, db, web)
	other := web.DeepCopy()
	other.Name, other.Status.Changes[0].ID = "other", "chg_other"
	record(t, db, other)
	other.Status.Changes = nil

	status("", 1, 2)
	c := newTester(t, Options{Database: db}, web)
	ids := func() (ids []string) {
		var list ChangeList
		c.get("/changes", &list)
		assert.Equal(t, len(list.Items), list.Total)
		for _, item := range list.Items {
			if item.Tailoring.Name == "web" {
				ids = append(ids, item.ID)
			}
		}
		return ids
	}
	before := ids()
	require.Len(t, before, 2)
	assert.Contains(t, before, "chg_1")
	record(t, db, web)
	assert.Equal(t, before, ids())
	c = newTester(t, Options{Database: db})
	assert.Equal(t, before, ids(), "the database has the same")
}

func TestDatabaseAway(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	db := databasetest.Connect(t, proxy.URL)
	c := newTester(t, Options{Database: db}, full())
	proxy.Cut()
	// The middleware needs the database for the keys, so without it only the
	// handler is asked.
	c.Handler = New(Options{Service: serviceFor(full()), Cluster: home, Database: db})
	var info ServerInfo
	c.get("/server-info", &info)
	assert.Equal(t, DatabaseUnavailable, info.Database)
	for _, path := range []string{"/changes", webPath + "/history", "/clusters/a/namespaces/b/workloads/Deployment/c/history"} {
		c.problem(path, http.StatusServiceUnavailable, auth.CodeDatabaseUnavailable)
	}
	var w WorkloadDetail
	c.get(webPath, &w)
	proxy.Restore()
	var changes ChangeList
	require.Eventually(t, func() bool { return c.send(http.MethodGet, "/changes").Code == http.StatusOK }, 10*time.Second, 10*time.Millisecond)
	c.get("/changes", &changes)

	never, err := database.Open(proxy.URL)
	require.NoError(t, err)
	defer never.Close()
	c.Handler = New(Options{Service: serviceFor(full()), Cluster: home, Database: never})
	c.get("/server-info", &info)
	assert.Equal(t, DatabaseUnavailable, info.Database)
	c.problem("/changes", http.StatusServiceUnavailable, auth.CodeDatabaseUnavailable)
}

func TestLimitedKey(t *testing.T) {
	db := databasetest.New(t)
	moved := full()
	moved.Name, moved.Spec.Target.Cluster, moved.Spec.Target.Name = "moved", "east", "moved"
	for i := range moved.Status.Changes {
		moved.Status.Changes[i].Target = moved.Status.ObservedTarget
	}
	hidden := full()
	secret := analyzed("secret", "apps", "x", "250m")
	secret.Status.Changes = []autoscalingv1alpha1.ChangeRecord{change(20, "merged", 1)}
	east := analyzed("east", "shop", "cart", "2")
	east.Status.Changes = []autoscalingv1alpha1.ChangeRecord{change(10, "merged", 2)}
	record(t, db, hidden, secret, east, moved)
	token, made, err := apikey.NewStore(db).Create(t.Context(), apikey.Key{Name: "east", Role: access.Viewer, Clusters: []string{"east", "empty"}, CreatedBy: actor.Actor{Kind: actor.System}}, time.Hour)
	require.NoError(t, err)
	c := newTester(t, Options{Database: db}, hidden, secret, east, moved, prometheus(t))
	key := []string{"Authorization", "Bearer " + token}
	c.problem("/clusters", http.StatusUnauthorized, auth.CodeKeyRequired)

	var info ServerInfo
	c.get("/server-info", &info, key...)
	only := &[]string{"east", "empty"}
	assert.Equal(t, Caller{
		Role: "viewer", Authenticated: true, Clusters: only, Grants: []Grant{{Role: access.Viewer, Clusters: only}},
		Subject: &CallerSubject{Type: "apiKey", ID: &made.ID, Name: "east"}, Credential: new("apiKey"),
	}, info.Caller)
	var clusters ClusterList
	c.get("/clusters", &clusters, key...)
	require.Len(t, clusters.Items, 1)
	assert.Equal(t, "east", clusters.Items[0].Name)
	var list WorkloadList
	c.get("/workloads", &list, key...)
	assert.Equal(t, []string{"east/apps/moved", "east/shop/cart"}, names(list.Items))
	var changes ChangeList
	c.get("/changes", &changes, key...)
	assert.Equal(t, []int{10}, numbers(changes.Items), "not those of the former target in another cluster")
	var savings Savings
	c.get("/analytics/savings", &savings, key...)
	assert.Len(t, savings.ByCluster, 1)
	var gains TopGains
	c.get("/analytics/top-gains", &gains, key...)
	for _, g := range gains.ByCPU {
		assert.Equal(t, "east", g.Cluster)
	}
	var verified VerifiedSavings
	c.get("/analytics/verified-savings", &verified, key...)
	assert.Zero(t, verified.Counts.Verified)

	// The answer is the same whether the cluster exists or not.
	details := map[string]bool{}
	for _, cluster := range []string{"secret", "nowhere"} {
		base := "/clusters/" + cluster
		for _, path := range []string{
			base, base + "/namespaces/apps/workloads/Deployment/x", base + "/namespaces/apps/workloads/Deployment/x/history",
			base + "/namespaces/apps/workloads/Deployment/x/recommendation", "/workloads?cluster=east&cluster=" + cluster, "/changes?cluster=" + cluster,
			base + "/namespaces/apps/workloads/Deployment/x/metrics?container=app&resource=cpu", "/analytics/fleet?cluster=" + cluster,
			base + "/namespaces/apps/workloads/Deployment/x/forecast?container=app&resource=cpu", "/analytics/savings?cluster=" + cluster,
			"/analytics/top-gains?cluster=" + cluster, "/analytics/verified-savings?cluster=" + cluster,
		} {
			details[c.problem(path, http.StatusForbidden, auth.CodeForbidden, key...).Detail] = true
		}
	}
	assert.Len(t, details, 2)
	c.problem("/clusters/empty", http.StatusNotFound, auth.CodeNotFound, key...)
	// Without a cluster label the metrics are not of these clusters.
	var fleet Fleet
	c.get("/analytics/fleet", &fleet, key...)
	assert.Zero(t, fleet.Workloads)
	assert.Equal(t, 1, fleet.Excluded.InvalidTarget)
	require.Len(t, fleet.Events, 1, "only what was merged in its clusters")
	assert.Equal(t, "east", fleet.Events[0].Cluster)
	c.problem("/analytics/fleet?scope=all", http.StatusBadRequest, auth.CodeInvalidParameter, key...)
}
