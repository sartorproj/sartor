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
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/visible"
)

// addAgent adds a cluster with an agent that has these capabilities.
func addAgent(t *testing.T, db *database.DB, name string, capabilities ...string) (id int64) {
	t.Helper()
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(t.Context(), "INSERT INTO clusters (name) VALUES ($1) RETURNING id", name).Scan(&id); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), "INSERT INTO agents (cluster_id, capabilities, registered_at, created_by) VALUES ($1, $2, now(), '{}')", id, append([]string{}, capabilities...))
		return err
	}))
	return id
}

func save(t *testing.T, db *database.DB, cluster int64, b clusterchanges.Batch) {
	t.Helper()
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error { return b.Save(t.Context(), tx, cluster) }))
}

func recordedChange(kind clusterchanges.Kind, namespace, name string, at time.Time) clusterchanges.Change {
	c := clusterchanges.Change{ChangeID: uuid.NewString(), Kind: kind, Count: 1, Fields: []clusterchanges.Field{}, Position: clusterchanges.Position{At: at}}
	c.Object = agentlink.Key{Group: "apps", Kind: "Deployment", Namespace: namespace, Name: name}
	if kind == clusterchanges.Node {
		c.Object = agentlink.Key{Kind: "Node", Name: name}
	} else {
		c.Workload = c.Object
	}
	return c
}

// gapsOf returns the gaps in short, with minutes before now.
func gapsOf(list ClusterChangeList, now time.Time) (out []string) {
	minutes := func(at *time.Time) string {
		if at == nil {
			return ""
		}
		return fmt.Sprint(int(now.Sub(*at).Round(time.Minute).Minutes()))
	}
	for _, g := range list.Gaps {
		out = append(out, fmt.Sprintf("%s %s %s-%s", g.Cluster, g.Reason, minutes(g.From), minutes(g.To)))
	}
	return out
}

func TestClusterChanges(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	now := time.Now().UTC().Truncate(time.Millisecond)
	ago := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
	east := addAgent(t, db, "east", agentlink.CapabilityChanges)
	west := addAgent(t, db, "west", agentlink.CapabilityChanges)
	addAgent(t, db, "old")
	since := ago(3000)
	before, after := "1Gi", "2Gi"
	rollout := recordedChange(clusterchanges.Rollout, "shop", "web", ago(10))
	rollout.Fields = []clusterchanges.Field{{Path: "a", Before: &before, After: &after}, {Path: "b", Withheld: true}}
	rollout.Revision, rollout.Manager = "3", "kubectl"
	save(t, db, east, clusterchanges.Batch{Since: &since, Received: now, Changes: []clusterchanges.Change{
		rollout, recordedChange(clusterchanges.Spec, "bank", "api", ago(20)), recordedChange(clusterchanges.Node, "", "node-a", ago(30)),
		recordedChange(clusterchanges.Spec, "shop", "web", ago(2000)),
	}})
	save(t, db, west, clusterchanges.Batch{Since: &since, Received: now, Changes: []clusterchanges.Change{recordedChange(clusterchanges.Spec, "shop", "web", ago(10))}})
	list := func(query string, header ...string) (l ClusterChangeList) {
		t.Helper()
		c.get("/cluster-changes?"+query, &l, header...)
		return l
	}
	names := func(l ClusterChangeList) (out []string) {
		for _, i := range l.Items {
			out = append(out, i.Cluster+"/"+i.Object.Name)
		}
		return out
	}

	l := list("cluster=east")
	assert.Equal(t, []string{"east/web", "east/api", "east/node-a"}, names(l), "of the last 24 hours")
	assert.Empty(t, l.Gaps)
	first := l.Items[0]
	assert.Equal(t, "3", *first.Revision)
	assert.Equal(t, "2Gi", *(*first.Fields)[0].After)
	assert.True(t, *(*first.Fields)[1].Withheld)
	assert.Equal(t, &WorkloadIdentity{Cluster: "east", Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "web"}, first.Workload)
	assert.Nil(t, l.Items[2].Workload)
	assert.Nil(t, l.Items[2].Object.Namespace)
	assert.Equal(t, []string{"east/web"}, names(list("cluster=east&namespace=shop&kind=Deployment.apps&name=web")))
	assert.Equal(t, []string{"east/node-a"}, names(list("cluster=east&type=node")))
	assert.Empty(t, names(list("cluster=east&kind=StatefulSet")))
	assert.Len(t, list("cluster=east&since="+ago(2500).Format(time.RFC3339)).Items, 4)
	assert.Equal(t, []string{"home noAgent -", "old agentTooOld -"}, gapsOf(list(""), now))
	c.problem("/cluster-changes?since=2026-01-02T00:00:00Z&before=2026-01-01T00:00:00Z", http.StatusBadRequest, auth.CodeInvalidParameter)
	c.problem("/cluster-changes?type=x", http.StatusBadRequest, auth.CodeInvalidParameter)

	var all []string
	for token := ""; ; {
		l := list("pageSize=1" + token)
		all = append(all, names(l)...)
		assert.Len(t, l.Gaps, 2, "on every page")
		if l.NextPageToken == nil {
			break
		}
		token = "&pageToken=" + *l.NextPageToken
	}
	assert.ElementsMatch(t, []string{"west/web", "east/web", "east/api", "east/node-a"}, all)

	key := newKey(t, db, "viewer", "west")
	l = list("", key...)
	assert.Equal(t, []string{"west/web"}, names(l))
	assert.Empty(t, l.Gaps, "not those of other clusters")
	c.problem("/cluster-changes?cluster=east", http.StatusForbidden, auth.CodeForbidden, key...)
	newTester(t, Options{}).problem("/cluster-changes", http.StatusNotImplemented, auth.CodeDatabaseRequired)
}

// Who can only see some namespaces gets no changes of others or of nodes. It learns of gaps,
// but not how much of the whole cluster is missing.
func TestClusterChanges_Namespace(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	now := time.Now().UTC().Truncate(time.Millisecond)
	since := now.Add(-3000 * time.Minute)
	warning := func(namespace, name string, minutes int) clusterchanges.Change {
		w := recordedChange(clusterchanges.KubernetesEvent, namespace, name, now.Add(-time.Duration(minutes)*time.Minute))
		w.Message = `secret "` + name + `-login" not found`
		return w
	}
	for _, name := range []string{"east", "west"} {
		save(t, db, addAgent(t, db, name, agentlink.CapabilityChanges), clusterchanges.Batch{
			Since: &since, Received: now, Dropped: 7, From: now.Add(-50 * time.Minute), To: now.Add(-40 * time.Minute),
			Changes: []clusterchanges.Change{warning("shop", "web", 10), warning("bank", "api", 20), recordedChange(clusterchanges.Node, "", "node-a", now.Add(-30*time.Minute))},
		})
	}
	ask := func(query string, key []string) (names []string, l ClusterChangeList) {
		t.Helper()
		c.get("/cluster-changes?"+query, &l, key...)
		for _, i := range l.Items {
			names = append(names, i.Cluster+"/"+i.Object.Name)
		}
		return names, l
	}

	key := keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{"east"}, Namespaces: []string{"shop"}})
	for _, query := range []string{"", "cluster=east", "namespace=shop"} {
		names, l := ask(query, key)
		assert.Equal(t, []string{"east/web"}, names, query)
		assert.Equal(t, `secret "web-login" not found`, *l.Items[0].Message)
		assert.Equal(t, []string{"east bufferFull 50-40"}, gapsOf(l, now), query)
		assert.Nil(t, l.Gaps[0].Dropped, query)
	}
	for _, query := range []string{"namespace=bank", "name=api", "type=node"} {
		names, _ := ask(query, key)
		assert.Empty(t, names, query)
	}
	c.problem("/cluster-changes?cluster=west", http.StatusForbidden, auth.CodeForbidden, key...)
	c.problem("/cluster-changes?cluster=east&cluster=west", http.StatusForbidden, auth.CodeForbidden, key...)

	names, l := ask("", keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{"ea*"}}))
	assert.Equal(t, []string{"east/web", "east/api", "east/node-a"}, names)
	require.Len(t, l.Gaps, 1)
	assert.EqualValues(t, 7, *l.Gaps[0].Dropped)

	names, l = ask("", keyFor(t, db, apikey.Key{Role: access.Viewer, Namespaces: []string{"sh*"}}))
	assert.ElementsMatch(t, []string{"east/web", "west/web"}, names)
	for _, g := range l.Gaps {
		assert.Nil(t, g.Dropped, g.Cluster)
	}
}

func TestClusterChanges_Gaps(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	now := time.Now().UTC().Truncate(time.Millisecond)
	ago := func(minutes int) *time.Time { at := now.Add(-time.Duration(minutes) * time.Minute); return &at }
	id := addAgent(t, db, "east", agentlink.CapabilityChanges)
	gaps := func(query string) []string {
		t.Helper()
		var l ClusterChangeList
		c.get("/cluster-changes?cluster=east"+query, &l)
		return gapsOf(l, now)
	}
	assert.Equal(t, []string{"east agentAway -"}, gaps(""), "it hasn't said anything yet")
	save(t, db, id, clusterchanges.Batch{Received: *ago(600)})
	save(t, db, id, clusterchanges.Batch{Received: *ago(590)})
	assert.Equal(t, []string{"east off -"}, gaps(""))
	save(t, db, id, clusterchanges.Batch{Since: ago(500), Received: *ago(500)})
	assert.Equal(t, []string{"east off -500", "east agentAway 500-"}, gaps(""))
	save(t, db, id, clusterchanges.Batch{Since: ago(500), Received: *ago(400)})
	save(t, db, id, clusterchanges.Batch{Since: ago(300), Received: *ago(300)})
	full := clusterchanges.Batch{Since: ago(300), Received: *ago(200), Dropped: 7, From: *ago(250), To: *ago(240)}
	save(t, db, id, full)
	save(t, db, id, full)
	save(t, db, id, clusterchanges.Batch{Received: *ago(190)})
	save(t, db, id, clusterchanges.Batch{Since: ago(100), Received: now})
	want := []string{"east off -500", "east agentAway 400-300", "east bufferFull 250-240", "east off 200-100"}
	assert.Equal(t, want, gaps(""))
	assert.Empty(t, gaps("&since="+ago(90).Format(time.RFC3339)))
	assert.Equal(t, want[2:3], gaps("&since="+ago(280).Format(time.RFC3339)+"&before="+ago(230).Format(time.RFC3339)))
	assert.Equal(t, "east expired -43200", gaps("&since=" + ago(50000).Format(time.RFC3339))[0])

	_, err := db.Exec(t.Context(), "UPDATE agents SET capabilities = '{}'")
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), "UPDATE recorders SET last_batch_at = $1", ago(50))
	require.NoError(t, err)
	assert.Equal(t, []string{"east agentTooOld 50-"}, gaps("&since="+ago(90).Format(time.RFC3339)))
}

func TestClusterChanges_Cleanup(t *testing.T) {
	db := databasetest.New(t)
	now := time.Now().UTC()
	id := addAgent(t, db, "east", agentlink.CapabilityChanges)
	since := now.Add(-40 * 24 * time.Hour)
	b := clusterchanges.Batch{Since: &since, Received: now}
	for i := range 12 {
		b.Changes = append(b.Changes, recordedChange(clusterchanges.Spec, "shop", "old", now.Add(-31*24*time.Hour-time.Duration(i)*time.Hour)))
	}
	for i := range 4 {
		at := now.Add(-time.Duration(10-i) * time.Hour)
		b.Changes = append(b.Changes, recordedChange(clusterchanges.Rollout, "shop", "rollout", at),
			recordedChange(clusterchanges.Spec, "shop", "spec", at), recordedChange(clusterchanges.KubernetesEvent, "shop", "event", at))
	}
	save(t, db, id, b)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	job := clusterchanges.JobFor(5, 2)
	run := job.Run
	job.Run = func(ctx context.Context, lease *jobs.Lease) error {
		defer cancel()
		assert.NoError(t, run(ctx, lease))
		return nil
	}
	jobs.NewRunner(db, logr.Discard()).Run(ctx, job)

	c := newTester(t, Options{Database: db})
	var l ClusterChangeList
	c.get("/cluster-changes?cluster=east", &l)
	counts := map[string]int{}
	for _, i := range l.Items {
		counts[i.Object.Name]++
	}
	assert.Equal(t, map[string]int{"rollout": 4, "spec": 1}, counts)
	require.Len(t, l.Gaps, 2, "one for each kind, so that none says that rollouts are missing")
	for i, want := range []struct {
		kind    ClusterChangeType
		dropped int64
		hours   time.Duration
	}{{ClusterChangeKubernetesEvent, 4, 7}, {ClusterChangeSpec, 3, 8}} {
		g := l.Gaps[i]
		assert.Equal(t, "expired", g.Reason)
		assert.Equal(t, []ClusterChangeType{want.kind}, *g.Types)
		assert.Equal(t, want.dropped, *g.Dropped)
		assert.WithinDuration(t, now.Add(-want.hours*time.Hour), *g.To, time.Second)
	}
}

func TestClusterChanges_Unwatched(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	now := time.Now().UTC().Truncate(time.Millisecond)
	ago := func(minutes int) *time.Time { at := now.Add(-time.Duration(minutes) * time.Minute); return &at }
	id := addAgent(t, db, "east", agentlink.CapabilityChanges)
	gaps := func(query string) []string {
		t.Helper()
		var l ClusterChangeList
		c.get("/cluster-changes?cluster=east&since="+ago(400).Format(time.RFC3339)+query, &l)
		return gapsOf(l, now)
	}
	batch := func(since, received *time.Time, gaps ...clusterchanges.Unwatched) {
		t.Helper()
		save(t, db, id, clusterchanges.Batch{Since: since, Received: *received, Gaps: gaps})
	}
	off := clusterchanges.Unwatched{From: *ago(500), Kinds: []clusterchanges.Kind{clusterchanges.Config}, Reason: clusterchanges.Off}
	watch := clusterchanges.Unwatched{From: *ago(300), Kinds: []clusterchanges.Kind{clusterchanges.Rollout, clusterchanges.Spec}, Reason: "watchFailed"}
	batch(ago(500), ago(500), off)
	batch(ago(500), ago(290), off, watch)
	batch(ago(500), ago(280), off, watch)
	assert.Equal(t, []string{"east off -", "east watchFailed 300-", "east agentAway 280-"}, gaps(""))
	assert.Equal(t, []string{"east watchFailed 300-", "east agentAway 280-"}, gaps("&type=spec"), "those of other types don't matter")
	ended := watch
	ended.To = ago(250)
	batch(ago(500), ago(240), off, ended)
	batch(ago(500), ago(240), off, ended)
	node := clusterchanges.Unwatched{From: *ago(230), Kinds: []clusterchanges.Kind{clusterchanges.Node}, Reason: "watchFailed"}
	batch(ago(500), ago(220), off, node)
	node.To = &node.From
	batch(ago(500), ago(210), off, node)
	batch(ago(100), &now) // another process, with ConfigMaps
	assert.Equal(t, []string{"east off -210", "east watchFailed 300-250", "east agentAway 210-100"}, gaps(""))
	var l ClusterChangeList
	c.get("/cluster-changes?cluster=east&type=spec&since="+ago(400).Format(time.RFC3339), &l)
	assert.Equal(t, []ClusterChangeType{ClusterChangeRollout, ClusterChangeSpec}, *l.Gaps[0].Types)
	assert.Nil(t, l.Gaps[1].Types)
}

// Changes that an agent still had to send are missing when it doesn't come back, and only
// then.
func TestClusterChanges_StillToCome(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	now := time.Now().UTC().Truncate(time.Millisecond)
	ago := func(minutes int) *time.Time { at := now.Add(-time.Duration(minutes) * time.Minute); return &at }
	id := addAgent(t, db, "east", agentlink.CapabilityChanges)
	gaps := func() []string {
		t.Helper()
		var l ClusterChangeList
		c.get("/cluster-changes?cluster=east&since="+ago(400).Format(time.RFC3339), &l)
		return gapsOf(l, now)
	}
	held := clusterchanges.Unwatched{From: *ago(60), Kinds: []clusterchanges.Kind{clusterchanges.Config}, Reason: "pending"}
	batch := func(since, received *time.Time, gaps ...clusterchanges.Unwatched) {
		t.Helper()
		save(t, db, id, clusterchanges.Batch{Since: since, Received: *received, Gaps: gaps})
	}
	batch(ago(500), ago(50), held)
	assert.Equal(t, []string{"east agentAway 60-50", "east agentAway 50-"}, gaps())
	_, err := db.Exec(t.Context(), "UPDATE agents SET capabilities = '{}'")
	require.NoError(t, err)
	assert.Equal(t, []string{"east agentTooOld 60-50", "east agentTooOld 50-"}, gaps())
	batch(ago(500), &now, held)
	assert.Empty(t, gaps(), "it can still come")
	batch(ago(500), &now)
	assert.Empty(t, gaps(), "it came")
	batch(ago(500), &now, held)
	batch(nil, &now)
	assert.Equal(t, []string{"east agentAway 60-0", "east off 0-"}, gaps(), "it was turned off before that")
}

// What was deleted last is missing too when it is the first that was asked for.
func TestClusterChanges_GapHasItsLastChange(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	now := time.Now().UTC().Truncate(time.Millisecond)
	id := addAgent(t, db, "east", agentlink.CapabilityChanges)
	since := now.Add(-10 * time.Hour)
	at := now.Add(-2 * time.Hour)
	save(t, db, id, clusterchanges.Batch{Since: &since, Received: now, Changes: []clusterchanges.Change{
		recordedChange(clusterchanges.Spec, "shop", "old", at), recordedChange(clusterchanges.Spec, "shop", "new", now.Add(-time.Hour)),
	}})
	job := clusterchanges.JobFor(1, 1)
	run := job.Run
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	job.Run = func(ctx context.Context, lease *jobs.Lease) error {
		defer cancel()
		assert.NoError(t, run(ctx, lease))
		return nil
	}
	jobs.NewRunner(db, logr.Discard()).Run(ctx, job)
	gaps := func(since time.Time) []string {
		var l ClusterChangeList
		c.get("/cluster-changes?cluster=east&since="+since.Format(time.RFC3339Nano), &l)
		return gapsOf(l, now)
	}
	assert.Equal(t, []string{"east expired -120"}, gaps(at))
	assert.Empty(t, gaps(at.Add(time.Millisecond)))

	lost := timestamppb.New(now.Add(-30 * time.Minute))
	b := clusterchanges.BatchOf(&agentv1.ChangeBatch{RecordingSince: timestamppb.New(since), Dropped: 1, DroppedFrom: lost, DroppedTo: lost}, now)
	save(t, db, id, b)
	save(t, db, id, b)
	assert.Equal(t, []string{"east bufferFull -30"}, gaps(lost.AsTime()))
}

// An agent whose clock is ahead sends a gap again until the server confirms it.
func TestClusterChanges_GapOfAClockAhead(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	since := now.Add(-10 * time.Hour)
	for _, ahead := range []time.Duration{time.Second, time.Minute, time.Hour} {
		t.Run(ahead.String(), func(t *testing.T) {
			db := databasetest.New(t)
			id := addAgent(t, db, "east", agentlink.CapabilityChanges)
			batch := func(received time.Time, gaps ...clusterchanges.Unwatched) {
				t.Helper()
				save(t, db, id, clusterchanges.Batch{Since: &since, Received: received, Gaps: gaps})
			}
			// gap is one that really was from and to so long after now.
			gap := func(from, to time.Duration) clusterchanges.Unwatched {
				g := clusterchanges.Unwatched{From: now.Add(from + ahead), Kinds: []clusterchanges.Kind{clusterchanges.Node}, Reason: "watchFailed"}
				if to != 0 {
					end := now.Add(to + ahead)
					g.To = &end
				}
				return g
			}
			stored := func() (out []string) {
				t.Helper()
				require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error {
					var from time.Time
					var to *time.Time
					if err := rows.Scan(&from, &to); err != nil {
						return err
					}
					s := fmt.Sprint(from.Sub(now), " ")
					if to != nil {
						s += fmt.Sprint(to.Sub(now))
					}
					out = append(out, s)
					return nil
				}, "SELECT from_at, to_at FROM recorder_gaps WHERE cluster_id = $1 AND kinds <> '{}' ORDER BY from_at", id))
				return out
			}
			batch(now)
			at := func(ms int) time.Duration { return time.Duration(ms) * time.Millisecond }
			closed := gap(at(100), at(400))
			batch(now.Add(at(400)), closed)
			batch(now.Add(at(450)), closed)
			if ahead > 5*time.Minute {
				// Too far ahead to tell from another gap of the same length: kept twice.
				assert.Equal(t, []string{"100ms 400ms", "150ms 450ms"}, stored())
				return
			}
			assert.Equal(t, []string{"100ms 400ms"}, stored(), "once, while its time is still in the future")

			second := gap(at(500), at(700))
			batch(now.Add(at(700)), closed, second)
			batch(now.Add(at(750)), closed, second)
			assert.Equal(t, []string{"100ms 400ms", "500ms 700ms"}, stored(), "another one is kept")

			batch(now.Add(at(810)), gap(at(800), 0))
			batch(now.Add(at(820)), gap(at(800), 0))
			batch(now.Add(at(900)), gap(at(800), at(900)))
			batch(now.Add(at(950)), gap(at(800), at(900)))
			assert.Equal(t, []string{"100ms 400ms", "500ms 700ms", "800ms 900ms"}, stored())
		})
	}
}

// Three breaks of the same length, two minutes apart, with a clock that is right:
// every one is stored.
func TestClusterChanges_SecondGapOfSameLength(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	since := now.Add(-10 * time.Hour)
	db := databasetest.New(t)
	id := addAgent(t, db, "east", agentlink.CapabilityChanges)
	batch := func(received time.Time, gaps ...clusterchanges.Unwatched) {
		t.Helper()
		save(t, db, id, clusterchanges.Batch{Since: &since, Received: received, Gaps: gaps})
	}
	batch(now)
	for i := range 3 {
		from := now.Add(time.Duration(i+1) * 2 * time.Minute)
		to := from.Add(1012 * time.Millisecond)
		batch(from.Add(2*time.Second), clusterchanges.Unwatched{From: from, To: &to, Kinds: []clusterchanges.Kind{clusterchanges.Node}, Reason: "watchFailed"})
	}
	gaps, err := clusterchanges.Gaps(t.Context(), db, clusterchanges.Query{Scope: visible.Everything(), Since: now.Add(-time.Hour), Before: now.Add(10 * time.Minute), Limit: 100}, "", now.Add(10*time.Minute))
	require.NoError(t, err)
	var stored []string
	for _, g := range gaps {
		if g.Cluster == "east" && g.Reason == "watchFailed" {
			stored = append(stored, fmt.Sprint(g.From.Sub(now), " ", g.To.Sub(now)))
		}
	}
	assert.Equal(t, []string{"2m0s 2m1.012s", "4m0s 4m1.012s", "6m0s 6m1.012s"}, stored)
}

// A gap that is sent again when it can no longer be told from another one of the same
// length is stored again, rather than hiding that other one: when its time is past
// already, and when the clock is ahead by more than what is allowed.
func TestClusterChanges_GapSentAgainIsKeptTwice(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	since := now.Add(-10 * time.Hour)
	for _, tt := range []struct {
		name  string
		ahead time.Duration
		again time.Duration
		want  []string
	}{
		{"after its time", time.Second, 2 * time.Minute, []string{"100ms 400ms", "1.1s 1.4s"}},
		{"an hour ahead", time.Hour, 450 * time.Millisecond, []string{"100ms 400ms", "150ms 450ms"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := databasetest.New(t)
			id := addAgent(t, db, "east", agentlink.CapabilityChanges)
			batch := func(received time.Time, gaps ...clusterchanges.Unwatched) {
				t.Helper()
				save(t, db, id, clusterchanges.Batch{Since: &since, Received: received, Gaps: gaps})
			}
			stored := func() (out []string) {
				t.Helper()
				require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error {
					var from time.Time
					var to *time.Time
					if err := rows.Scan(&from, &to); err != nil {
						return err
					}
					s := fmt.Sprint(from.Sub(now), " ")
					if to != nil {
						s += fmt.Sprint(to.Sub(now))
					}
					out = append(out, s)
					return nil
				}, "SELECT from_at, to_at FROM recorder_gaps WHERE cluster_id = $1 AND kinds <> '{}' ORDER BY from_at", id))
				return out
			}
			batch(now)
			from := now.Add(tt.ahead + 100*time.Millisecond)
			to := now.Add(tt.ahead + 400*time.Millisecond)
			gap := clusterchanges.Unwatched{From: from, To: &to, Kinds: []clusterchanges.Kind{clusterchanges.Node}, Reason: "watchFailed"}
			batch(now.Add(400*time.Millisecond), gap)
			batch(now.Add(tt.again), gap)
			assert.Equal(t, tt.want, stored())
		})
	}
}

// An agent can send what is late while somebody reads.
func TestClusterChanges_ReadsOneState(t *testing.T) {
	db := databasetest.New(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	ago := func(minutes int) *time.Time { at := now.Add(-time.Duration(minutes) * time.Minute); return &at }
	id := addAgent(t, db, "east", agentlink.CapabilityChanges)
	held := clusterchanges.Unwatched{From: *ago(60), Kinds: []clusterchanges.Kind{clusterchanges.Spec}, Reason: "pending"}
	save(t, db, id, clusterchanges.Batch{Since: ago(500), Received: *ago(50), Gaps: []clusterchanges.Unwatched{held}})
	q := clusterchanges.Query{Scope: visible.Everything(), Clusters: []string{"east"}, Since: *ago(100), Before: now, Limit: 10}
	read := func(between func()) (changes []clusterchanges.Change, gaps []clusterchanges.Gap) {
		require.NoError(t, db.InSnapshot(t.Context(), func(db database.Reader) (err error) {
			if changes, err = clusterchanges.List(t.Context(), db, q); err != nil {
				return err
			}
			between()
			gaps, err = clusterchanges.Gaps(t.Context(), db, q, "", now)
			return err
		}))
		return changes, gaps
	}
	changes, gaps := read(func() {
		save(t, db, id, clusterchanges.Batch{Since: ago(500), Received: now, Changes: []clusterchanges.Change{recordedChange(clusterchanges.Spec, "shop", "web", *ago(60))}})
	})
	assert.Empty(t, changes)
	assert.Len(t, gaps, 2, "the change isn't there, so it is missing")
	changes, gaps = read(func() {})
	assert.Len(t, changes, 1)
	assert.Empty(t, gaps)
}
