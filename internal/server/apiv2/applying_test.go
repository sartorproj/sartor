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
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/incluster"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func TestApplying(t *testing.T) {
	c, db := newHidingTester(t)
	admin := keyFor(t, db, apikey.Key{Role: access.Admin})
	key := keyFor(t, db, apikey.Key{Role: access.Operator, Clusters: []string{"east"}, Namespaces: []string{"shop"}})

	var a Applying
	c.get("/clusters/east/applying", &a, admin...)
	assert.True(t, a.CanApply)
	assert.Empty(t, a.Brakes)
	require.Len(t, a.Namespaces, 2)
	c.get("/clusters/east/applying", &a, key...)
	require.Len(t, a.Namespaces, 1)
	n := a.Namespaces[0]
	assert.Equal(t, "shop", n.Name)
	assert.Equal(t, "NodesHidden", n.Notices[0].Reason, "it says why running pods don't get more")
	require.Len(t, n.Changes, 1)
	assert.Equal(t, AppliedChange{ID: "chg_shop", Workload: n.Changes[0].Workload, Phase: "Batches", Active: true, NewPods: n.Changes[0].NewPods}, n.Changes[0])
	assert.Equal(t, "bare", n.Changes[0].Workload.Name)
	c.problem("/clusters/"+hidden+"-cluster/applying", http.StatusForbidden, auth.CodeForbidden, key...)
	c.problem("/clusters/none/applying", http.StatusNotFound, auth.CodeNotFound, admin...)
	c.get("/clusters/north/applying", &a, admin...)
	assert.False(t, a.CanApply)
	assert.Empty(t, a.Namespaces)

	// A server without agents says that it has none.
	c = newTester(t, Options{})
	c.problem("/clusters/east/applying", http.StatusNotImplemented, auth.CodeAgentsRequired)
}

func TestBrake(t *testing.T) {
	c, db := newHidingTester(t)
	as := func(role access.Role, namespaces ...string) []string {
		return keyFor(t, db, apikey.Key{Role: role, Clusters: []string{"east"}, Namespaces: namespaces})
	}
	admin, operator, viewer := as(access.Admin), as(access.Operator, "shop"), as(access.Viewer)
	const shop, all = "/clusters/east/brake?namespace=shop", "/clusters/east/brake"
	pause, stop := `{"level": "pause", "reason": "a test"}`, `{"level": "stop"}`

	for _, tt := range []struct {
		method, path, body string
		who                []string
		code               string
	}{
		{http.MethodPut, shop, pause, viewer, auth.CodeForbidden},
		{http.MethodPut, all, pause, operator, auth.CodeForbidden},
		{http.MethodPut, "/clusters/east/brake?namespace=" + hidden, stop, operator, auth.CodeForbidden},
		{http.MethodPut, "/clusters/north/brake", stop, admin, auth.CodeForbidden},
		{http.MethodDelete, shop + "&id=agent", "", operator, auth.CodeForbidden},
		{http.MethodDelete, shop, "", admin, ""},
		{http.MethodPut, shop, `{"level": "none"}`, admin, ""},
		{http.MethodPut, shop, `{}`, admin, ""},
		{http.MethodPut, "/clusters/east/brake?namespace=Not/Valid", stop, admin, ""},
		{http.MethodPut, shop, `{"level": "stop", "reason": "` + strings.Repeat("ä", 1001) + `"}`, admin, ""},
		{http.MethodPut, shop, `{"level": "stop", "reason": "a\u0000b"}`, admin, ""},
	} {
		rec := c.sendBody(tt.method, tt.path, tt.body, tt.who...)
		if tt.code == "" {
			assert.Equal(t, http.StatusBadRequest, rec.Code, "%s %s: %s", tt.path, tt.body, rec.Body)
			continue
		}
		c.problemOf(rec, tt.path, http.StatusForbidden, tt.code)
	}
	brakes, err := incluster.Brakes(t.Context(), db, "east", "north")
	require.NoError(t, err)
	assert.Empty(t, brakes)

	var a Applying
	c.answer(http.MethodPut, shop, c.sendBody(http.MethodPut, shop, pause, operator...), http.StatusOK, &a)
	require.Len(t, a.Brakes, 1)
	assert.Equal(t, BrakePause, a.Brakes[0].Level)
	assert.Equal(t, "a test", *a.Brakes[0].Reason)
	assert.Nil(t, a.Brakes[0].SentAt)
	c.answer(http.MethodPut, shop, c.sendBody(http.MethodPut, shop, stop, operator...), http.StatusOK, &a)
	assert.Equal(t, BrakeStop, a.Brakes[0].Level)
	c.problemOf(c.sendBody(http.MethodPut, shop, pause, admin...), shop, http.StatusConflict, auth.CodeChangesStopped)
	c.answer(http.MethodPut, all, c.sendBody(http.MethodPut, all, pause, admin...), http.StatusOK, &a)
	assert.Len(t, a.Brakes, 2)
	c.get("/clusters/east/applying", &a, viewer...)
	assert.Len(t, a.Brakes, 2)

	// Somebody paused it, and before an admin ends that, somebody else stops it.
	whole := a.Brakes[0]
	assert.Nil(t, whole.Namespace)
	c.answer(http.MethodPut, all, c.sendBody(http.MethodPut, all, `{"level": "stop", "reason": "keep it"}`, admin...), http.StatusOK, &a)
	for _, id := range []string{whole.ID, incluster.ByAgent, a.Brakes[1].ID} {
		path := all + "?id=" + id
		rec := c.send(http.MethodDelete, path, admin...)
		assert.Contains(t, c.problemOf(rec, path, http.StatusConflict, auth.CodeBrakeDiffers).Detail, "stopped the changes on ")
		var got struct{ Brake Brake }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, a.Brakes[0], got.Brake)
	}
	var after Applying
	c.get("/clusters/east/applying", &after, viewer...)
	assert.Equal(t, a.Brakes, after.Brakes)

	for i, path := range []string{all + "?id=", shop + "&id="} {
		for range 2 { // It is over the second time.
			c.answer(http.MethodDelete, path, c.send(http.MethodDelete, path+a.Brakes[i].ID, admin...), http.StatusOK, &after)
		}
	}
	assert.Empty(t, after.Brakes)
	assert.Equal(t, 2, countOf(t, db, "audit_events WHERE action = 'changes.resume'"))
	c.answer(http.MethodDelete, shop, c.send(http.MethodDelete, shop+"&id=agent", admin...), http.StatusOK, &after)
}

// TestBrake_Ended has an end that is for another place, and pauses of the agent that end too.
func TestBrake_Ended(t *testing.T) {
	c, db := newHidingTester(t)
	admin := keyFor(t, db, apikey.Key{Role: access.Admin, Clusters: []string{"east"}})
	const all = "/clusters/east/brake"
	in := func(namespace string) string { return all + "?namespace=" + namespace + "&" }
	set := func(path, level string) string {
		t.Helper()
		var a Applying
		c.answer(http.MethodPut, path, c.sendBody(http.MethodPut, path, `{"level": "`+level+`"}`, admin...), http.StatusOK, &a)
		i := slices.IndexFunc(a.Brakes, func(b Brake) bool { return strings.Contains(path, "namespace=") == (b.Namespace != nil) })
		return a.Brakes[i].ID
	}
	end := func(path, id string) (a Applying) {
		t.Helper()
		c.answer(http.MethodDelete, path, c.send(http.MethodDelete, path+"id="+id, admin...), http.StatusOK, &a)
		return a
	}
	wrong := func(path, id, why string) {
		t.Helper()
		rec := c.send(http.MethodDelete, path+"id="+id, admin...)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body)
		assert.Contains(t, rec.Body.String(), why)
		assert.NotContains(t, rec.Body.String(), hidden)
	}

	whole := set(all, "pause")
	wrong(in("shop"), whole, "for the whole cluster, so leave out namespace")
	end(all+"?", whole)
	secret := set(in(hidden), "pause")
	wrong(in("shop"), secret, "for another namespace")
	assert.Equal(t, http.StatusBadRequest, c.send(http.MethodDelete, all+"?id="+secret, admin...).Code)
	assert.Len(t, end(in("shop"), "agent").Brakes, 1, "the other one goes on")
	end(in(hidden), secret)

	_, err := db.Exec(t.Context(), `UPDATE cluster_objects SET content = content || '{"paused": true, "pausedBy": "agent", "agentPaused": true}' WHERE kind = 'AppliedResources'`)
	require.NoError(t, err)
	byAgent := func() (names []string) {
		var a Applying
		c.get(all[:strings.LastIndex(all, "/")]+"/applying", &a, admin...)
		for _, n := range a.Namespaces {
			assert.True(t, n.Paused, n.Name)
			if n.PausedByAgent {
				names = append(names, n.Name)
			}
		}
		return names
	}
	assert.Equal(t, []string{"shop", hidden}, byAgent())
	_, err = db.Exec(t.Context(), `UPDATE cluster_objects SET content = content || '{"pausedBy": "brk_1"}' WHERE kind = 'AppliedResources' AND namespace = 'shop'`)
	require.NoError(t, err)
	assert.Equal(t, []string{"shop", hidden}, byAgent(), "somebody has paused it, too")
	_, err = db.Exec(t.Context(), `UPDATE cluster_objects SET content = content - 'agentPaused' WHERE kind = 'AppliedResources' AND namespace = 'shop'`)
	require.NoError(t, err)
	assert.Equal(t, []string{hidden}, byAgent(), "only somebody has")
	_, err = db.Exec(t.Context(), `UPDATE cluster_objects SET content = content || '{"agentPaused": true}' WHERE kind = 'AppliedResources' AND namespace = 'shop'`)
	require.NoError(t, err)
	assert.Nil(t, end(in("shop"), "agent").AgentPausesEnded, "nothing else ended")
	assert.Equal(t, []string{"shop"}, *end(in("shop"), set(in("shop"), "stop")).AgentPausesEnded)
	whole = set(all, "stop")
	assert.Nil(t, end(in("shop"), set(in("shop"), "stop")).AgentPausesEnded, "the whole cluster is still stopped")
	assert.Equal(t, []string{"shop", hidden}, *end(all+"?", whole).AgentPausesEnded)
	assert.Nil(t, end(all+"?", whole).AgentPausesEnded, "it was over")
}

// withBrake puts the id of the first pause or stop of cluster east into path.
func withBrake(t *testing.T, db *database.DB, path string) string {
	t.Helper()
	if !strings.Contains(path, "{brake}") {
		return path
	}
	brakes, err := incluster.Brakes(t.Context(), db, "east")
	require.NoError(t, err)
	require.NotEmpty(t, brakes)
	return strings.Replace(path, "{brake}", brakes[0].ID, 1)
}

// TestUndo_Unknown has changes that only the agent knows, as after a restored backup.
func TestUndo_Unknown(t *testing.T) {
	c, db := newHidingTester(t)
	key := func(role access.Role) []string {
		return keyFor(t, db, apikey.Key{Role: role, Clusters: []string{"east"}, Namespaces: []string{"shop"}})
	}
	const shop, secret = "/changes/chg_shop/undo", "/changes/chg_" + hidden + "/undo"
	c.problemOf(c.sendBody(http.MethodPost, shop, `{}`, key(access.Viewer)...), shop, http.StatusForbidden, auth.CodeForbidden)
	for _, path := range []string{secret, "/changes/chg_none/undo"} {
		c.problemOf(c.sendBody(http.MethodPost, path, `{}`, key(access.Operator)...), path, http.StatusNotFound, auth.CodeNotFound)
	}
	var changes ChangeList
	c.get("/changes?pageSize=200", &changes, key(access.Operator)...)
	i := slices.IndexFunc(changes.Items, func(c Change) bool { return c.ApplyWith == ApplyWithPullRequest })
	pr := "/changes/" + changes.Items[i].ID + "/undo"
	assert.Contains(t, c.problemOf(c.sendBody(http.MethodPost, pr, `{}`, key(access.Operator)...), pr, http.StatusConflict, auth.CodeNotApplied).Detail, "Revert it in Git")

	for range 2 {
		var got Change
		c.answer(http.MethodPost, shop, c.sendBody(http.MethodPost, shop, `{"message": "<script>alert(1)</script>\nIt is slow"}`, key(access.Operator)...), http.StatusOK, &got)
		assert.Equal(t, ApplyWithAgent, got.ApplyWith)
		assert.Equal(t, int32(2), *got.Applied.Live)
		assert.Equal(t, int32(3), *(*got.Applied.Notices)[0].Count)
		assert.Equal(t, "2", got.Written[0].Limits.CPU.String())
		assert.Equal(t, "<script>alert(1)</script>\nIt is slow", got.Applied.Undo.Message)
		assert.False(t, got.Applied.Undo.OnlyMore)
	}
	undos, err := incluster.DueUndos(t.Context(), db, []string{"east"})
	require.NoError(t, err)
	require.Len(t, undos, 1)
	assert.Equal(t, "uid-bare", undos[0].UID)
	assert.Equal(t, 1, countOf(t, db, "audit_events WHERE action = 'change.undo'"), "asking twice is asking once")
}

// TestAddCounts has the phases in which the agent hasn't counted the pods.
func TestAddCounts(t *testing.T) {
	for _, phase := range []autoscalingv1alpha1.AppliedPhase{
		autoscalingv1alpha1.AppliedChecking, autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWaiting,
		autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone, autoscalingv1alpha1.AppliedFailed, autoscalingv1alpha1.AppliedUndoing,
		autoscalingv1alpha1.AppliedUndone, autoscalingv1alpha1.AppliedSuperseded,
	} {
		var a ChangeApplied
		addCounts(&a, &autoscalingv1alpha1.AppliedWorkload{Phase: phase, Wanted: 3, Live: 2})
		if phase == autoscalingv1alpha1.AppliedChecking || phase == autoscalingv1alpha1.AppliedFailed {
			assert.Nil(t, a.Wanted, phase)
			assert.Nil(t, a.Live, phase)
			continue
		}
		assert.Equal(t, int32(3), *a.Wanted, phase)
		assert.Equal(t, int32(2), *a.Live, phase)
	}
}

// TestApplying_DatabaseAway loses the database at every message. Each answer is right or an error.
func TestApplying_DatabaseAway(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	db := databasetest.Connect(t, proxy.URL)
	c := newHidingTesterOn(t, db)
	admin := keyFor(t, db, apikey.Key{Role: access.Admin})
	_, err := db.Exec(t.Context(), `UPDATE policies SET settings = '{"applyWith": "agent"}' WHERE name = 'shop'`)
	require.NoError(t, err)
	for _, r := range []struct{ method, path, body string }{
		{http.MethodGet, "/clusters/east/applying", ""},
		{http.MethodPut, "/clusters/east/brake?namespace=shop", `{"level": "stop"}`},
		{http.MethodPost, "/changes/chg_shop/undo", `{}`},
		{http.MethodGet, eastShop + "bare/effective-settings", ""},
		{http.MethodDelete, "/clusters/east/brake?namespace=shop&id={brake}", ""},
	} {
		r.path = withBrake(t, db, r.path)
		t.Run(r.method+" "+r.path, func(t *testing.T) {
			lost := 0
			for n := 1; n <= 40; n++ {
				proxy.CutAt(n)
				code := c.sendBody(r.method, r.path, r.body, admin...).Code
				proxy.Restore()
				if code != http.StatusOK {
					assert.Equal(t, http.StatusServiceUnavailable, code)
					lost++
				}
			}
			assert.NotZero(t, lost)
			require.Eventually(t, func() bool { return c.sendBody(r.method, r.path, r.body, admin...).Code == http.StatusOK }, 10*time.Second, 10*time.Millisecond)
		})
	}
	var a Applying
	c.get("/clusters/east/applying", &a, admin...)
	assert.Empty(t, a.Brakes)
	assert.Equal(t, 1, countOf(t, db, "change_undos"))
	assert.Equal(t, 1, countOf(t, db, "audit_events WHERE action = 'change.undo'"))
}

// TestApplying_Without asks a server that doesn't analyze anything.
func TestApplying_Without(t *testing.T) {
	db := databasetest.New(t)
	tl := analyzed("", "shop", "web", "250m")
	agents, git := change(0, "open", 1), change(7, "open", 2)
	agents.ID, agents.PRUrl, agents.Provider = "chg_web", "", ""
	agents.Applied = &autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedBatches}
	tl.Status.Changes = []autoscalingv1alpha1.ChangeRecord{agents, git}
	record(t, db, tl)
	c := newTester(t, Options{Database: db, Agents: clusters.NewStore(db)}, tl)
	admin := keyFor(t, db, apikey.Key{Role: access.Admin})
	const none = "/clusters/none/brake"
	c.problemOf(c.sendBody(http.MethodPut, none, `{"level": "stop"}`, admin...), none, http.StatusNotFound, auth.CodeNotFound)
	var changes ChangeList
	c.get("/changes", &changes, admin...)
	require.Len(t, changes.Items, 2)
	for _, item := range changes.Items {
		path, why := "/changes/"+item.ID+"/pull-request", "The agent hasn't applied"
		if item.ApplyWith == ApplyWithAgent {
			why = "doesn't analyze workloads"
		}
		assert.Contains(t, c.problemOf(c.sendBody(http.MethodPost, path, `{}`, admin...), path, http.StatusConflict, auth.CodePullRequestRefused).Detail, why)
	}
}

const eastShop = "/clusters/east/namespaces/shop/workloads/Deployment/"

func TestNotUndoable(t *testing.T) {
	record := func(a *autoscalingv1alpha1.ChangeApplied) history.Change {
		return history.Change{Record: autoscalingv1alpha1.ChangeRecord{Applied: a}}
	}
	for _, phase := range []autoscalingv1alpha1.AppliedPhase{
		"", autoscalingv1alpha1.AppliedChecking, autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWaiting,
		autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone, autoscalingv1alpha1.AppliedFailed, autoscalingv1alpha1.AppliedUndoing,
	} {
		assert.Empty(t, notUndoable(new(record(&autoscalingv1alpha1.ChangeApplied{Phase: phase}))), phase)
	}
	held := record(&autoscalingv1alpha1.ChangeApplied{})
	held.Held = true
	for _, c := range []history.Change{
		record(nil), held, record(&autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedSuperseded}),
		record(&autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedFailed, Reason: engine.AppliedRefused}),
		record(&autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedDone, Over: true}),
	} {
		assert.NotEmpty(t, notUndoable(&c))
	}
}

func countOf(t *testing.T, db *database.DB, from string) (n int) {
	t.Helper()
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, "SELECT count(*) FROM "+from))
	return n
}
