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
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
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
	assert.Equal(t, AppliedChange{ID: "chg_shop", Workload: n.Changes[0].Workload, Phase: "Batches", Active: true}, n.Changes[0])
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
		{http.MethodDelete, shop, "", operator, auth.CodeForbidden},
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
	for _, path := range []string{shop, all} {
		c.answer(http.MethodDelete, path, c.send(http.MethodDelete, path, admin...), http.StatusOK, &a)
	}
	assert.Empty(t, a.Brakes)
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
		assert.Equal(t, "<script>alert(1)</script>\nIt is slow", got.Applied.Undo.Message)
		assert.False(t, got.Applied.Undo.OnlyMore)
	}
	undos, err := incluster.DueUndos(t.Context(), db, []string{"east"})
	require.NoError(t, err)
	require.Len(t, undos, 1)
	assert.Equal(t, "uid-bare", undos[0].UID)
	assert.Equal(t, 1, countOf(t, db, "audit_events WHERE action = 'change.undo'"), "asking twice is asking once")
}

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
		record(&autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedDone, Reason: engine.AppliedReplaced}),
	} {
		assert.NotEmpty(t, notUndoable(&c))
	}
}

func countOf(t *testing.T, db *database.DB, from string) (n int) {
	t.Helper()
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, "SELECT count(*) FROM "+from))
	return n
}
