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

package incluster_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/incluster"
)

var (
	ann    = actor.Actor{Kind: actor.Person, ID: "usr_ann", Name: "Ann"}
	sartor = actor.Actor{Kind: actor.System, Name: "Sartor"}
)

func newDB(t *testing.T) *database.DB {
	t.Helper()
	db := databasetest.New(t)
	for _, name := range []string{"east", "west"} {
		require.NoError(t, clusters.NewStore(db).Create(t.Context(), name, ann))
	}
	return db
}

func count(t *testing.T, db *database.DB, action string) (n int) {
	t.Helper()
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) },
		"SELECT count(*) FROM audit_events WHERE action = $1", action))
	return n
}

func TestSet(t *testing.T) {
	db := newDB(t)
	id := func(namespace string) string {
		t.Helper()
		all, err := incluster.Brakes(t.Context(), db, "east")
		require.NoError(t, err)
		i := slices.IndexFunc(all, func(b incluster.Brake) bool { return b.Namespace == namespace })
		require.NotEqual(t, -1, i)
		return all[i].ID
	}
	end := func(cluster, namespace, id string, by actor.Actor) error {
		_, err := incluster.End(t.Context(), db, cluster, namespace, id, by)
		return err
	}
	set := func(namespace string, level incluster.Level) error {
		if level == incluster.None {
			return end("east", namespace, id(namespace), ann)
		}
		return incluster.Set(t.Context(), db, incluster.Brake{Cluster: "east", Namespace: namespace, Level: level, Reason: "a test", By: ann})
	}
	level := func(namespace string) incluster.Level {
		t.Helper()
		all, err := incluster.Brakes(t.Context(), db, "east")
		require.NoError(t, err)
		if b := incluster.For(all, namespace); b != nil {
			return b.Level
		}
		return incluster.None
	}
	require.ErrorIs(t, incluster.Set(t.Context(), db, incluster.Brake{Cluster: "north", Level: incluster.Stop, By: ann}), incluster.ErrNoCluster)
	assert.Equal(t, incluster.None, level("shop"))
	require.NoError(t, set("shop", incluster.Pause))
	assert.Equal(t, incluster.Pause, level("shop"))
	assert.Equal(t, incluster.None, level("bank"))
	require.NoError(t, set("", incluster.Stop))
	assert.Equal(t, incluster.Stop, level("shop"), "the stricter one counts")
	require.ErrorIs(t, set("", incluster.Pause), incluster.ErrStopped)
	require.NoError(t, set("shop", incluster.None))
	assert.Equal(t, incluster.Stop, level("shop"), "that of the cluster is still there")
	require.NoError(t, set("", incluster.None))
	require.NoError(t, set("", incluster.Pause), "it isn't stopped any more")
	west, err := incluster.Brakes(t.Context(), db, "west")
	require.NoError(t, err)
	assert.Empty(t, west)

	// Only the one that is meant ends.
	paused := id("")
	require.NoError(t, set("", incluster.Stop))
	for _, id := range []string{paused, incluster.ByAgent, id("shop"), ""} {
		var differs *incluster.DiffersError
		require.ErrorAs(t, end("east", "", id, ann), &differs)
		assert.Equal(t, incluster.Stop, differs.Now.Level)
		assert.Regexp(t, `^Ann stopped the changes on 20\d\d-\d\d-\d\d \d\d:\d\d UTC: a test$`, differs.Error())
	}
	stopped := id("")
	require.NoError(t, set("", incluster.None))
	ended := id("")
	for _, id := range []string{stopped, paused, "brk_other"} {
		require.NoError(t, end("east", "", id, ann))
		require.NoError(t, end("east", "bank", id, ann))
	}
	assert.Equal(t, ended, id(""), "it was over already")

	// One that goes on, but not there.
	for _, place := range [][2]string{{"", "shop"}, {"shop", ""}, {"bank", "shop"}} {
		require.NoError(t, set(place[0], incluster.Pause))
		now := id(place[0])
		var elsewhere *incluster.ElsewhereError
		require.ErrorAs(t, end("east", place[1], now, ann), &elsewhere)
		assert.Equal(t, place[0], elsewhere.Namespace)
		done, err := incluster.End(t.Context(), db, "east", place[0], now, ann)
		require.NoError(t, err)
		assert.True(t, done)
		done, err = incluster.End(t.Context(), db, "east", place[1], now, ann)
		require.NoError(t, err)
		assert.False(t, done, "it is over")
	}
	ended = id("")
	require.NoError(t, end("east", "", incluster.ByAgent, ann))
	assert.NotEqual(t, ended, id(""), "the agent has to be told")
	require.NoError(t, end("east", "bank", incluster.ByAgent, ann))
	assert.Equal(t, incluster.None, level("bank"))
	require.ErrorIs(t, end("north", "", incluster.ByAgent, ann), incluster.ErrNoCluster)
	assert.Equal(t, []int{5, 2, 8}, []int{count(t, db, "changes.pause"), count(t, db, "changes.stop"), count(t, db, "changes.resume")})
}

// TestBrake_Sent has an answer to a brake that isn't there any more.
func TestBrake_Sent(t *testing.T) {
	db := newDB(t)
	brake := func() *incluster.Brake {
		t.Helper()
		all, err := incluster.Brakes(t.Context(), db, "east")
		require.NoError(t, err)
		require.Len(t, all, 1)
		return &all[0]
	}
	require.NoError(t, incluster.Set(t.Context(), db, incluster.Brake{Cluster: "east", Level: incluster.Pause, By: ann}))
	former := brake()
	require.NoError(t, incluster.Set(t.Context(), db, incluster.Brake{Cluster: "east", Level: incluster.Stop, By: ann}))
	require.NoError(t, former.Sent(t.Context(), db, ""))
	assert.Nil(t, brake().SentAt)
	require.NoError(t, brake().Sent(t.Context(), db, "no"))
	assert.NotNil(t, brake().SentAt)
	assert.Equal(t, "no", brake().Error)
}

func undo(t *testing.T, db *database.DB, by actor.Actor, onlyMore bool) error {
	t.Helper()
	return db.InTx(t.Context(), func(tx pgx.Tx) error {
		return incluster.OrderUndo(t.Context(), tx, incluster.Undo{
			Change: "chg_1", UID: "uid", By: by, OnlyMore: onlyMore, Message: by.Name,
			Workload: history.Workload{Cluster: "east", Namespace: "shop", Group: "apps", Kind: "Deployment", Name: "web"},
		})
	})
}

func TestOrderUndo(t *testing.T) {
	db := newDB(t)
	of := func() *incluster.Undo {
		t.Helper()
		all, err := incluster.Undos(t.Context(), db, []string{"chg_1", "chg_2"})
		require.NoError(t, err)
		require.Len(t, all, 1)
		return all["chg_1"]
	}
	require.ErrorIs(t, db.InTx(t.Context(), func(tx pgx.Tx) error {
		return incluster.OrderUndo(t.Context(), tx, incluster.Undo{Change: "chg_1", Workload: history.Workload{Cluster: "east"}, By: ann})
	}), incluster.ErrNoApproval)

	require.NoError(t, undo(t, db, sartor, true))
	asked := of()
	require.NoError(t, asked.Sent(t.Context(), db, ""))
	require.NoError(t, undo(t, db, ann, false))
	assert.False(t, of().OnlyMore, "a person gets the rest undone too")
	assert.Nil(t, of().SentAt, "the agent has to be asked again")
	require.NoError(t, asked.Sent(t.Context(), db, ""))
	assert.Nil(t, of().SentAt, "that was the answer to the former one")
	require.NoError(t, undo(t, db, sartor, true))
	assert.False(t, of().OnlyMore, "Sartor doesn't make it less")
	assert.Equal(t, "Ann", of().By.Name)
	assert.Equal(t, 2, count(t, db, "change.undo"))

	require.NoError(t, of().Sent(t.Context(), db, "not now"))
	assert.Nil(t, of().SentAt, "it is tried again")
	assert.Equal(t, "not now", of().Error)
	_, err := db.Exec(t.Context(), "UPDATE change_undos SET requested_at = now() - interval '26 hours'")
	require.NoError(t, err)
	require.NoError(t, of().Sent(t.Context(), db, "there is no such change"))
	assert.NotNil(t, of().SentAt, "the agent can't begin it any more")
}

// TestDueUndos has several servers that ask at the same time.
func TestDueUndos(t *testing.T) {
	db := newDB(t)
	require.NoError(t, undo(t, db, ann, false))
	due := func(names ...string) []incluster.Undo {
		list, err := incluster.DueUndos(context.WithoutCancel(t.Context()), db, names)
		assert.NoError(t, err)
		return list
	}
	assert.Empty(t, due("west"))
	var mu sync.Mutex
	var running sync.WaitGroup
	got := 0
	for range 5 {
		running.Go(func() {
			list := due("east", "west")
			mu.Lock()
			defer mu.Unlock()
			got += len(list)
		})
	}
	running.Wait()
	assert.Equal(t, 1, got)
	assert.Empty(t, due("east"), "not again at once")
}
