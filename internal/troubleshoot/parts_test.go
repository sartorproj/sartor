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
package troubleshoot

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

func tailoringOf(name string, analyzed bool) *autoscalingv1alpha1.Tailoring {
	memory := func(value string) autoscalingv1alpha1.ResourceRequirements {
		q := resource.MustParse(value)
		return autoscalingv1alpha1.ResourceRequirements{Limits: &autoscalingv1alpha1.ResourceValues{Memory: &q}}
	}
	t := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop"}}
	t.Spec.Target = autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: name}
	if analyzed {
		t.Status.LastAnalysis = &autoscalingv1alpha1.AnalysisResult{
			Containers: []autoscalingv1alpha1.ContainerRecommendation{
				{Name: "proxy", Current: memory("64Mi"), Recommended: memory("64Mi")},
				{Name: "app", Current: memory("256Mi"), Recommended: memory("512Mi")},
			},
			Signals: []autoscalingv1alpha1.ContainerSignals{{Name: "app", OOMKills: new(int32(1)), LastOOMKill: new(metav1.NewTime(time.Now().Add(-12 * time.Minute)))}},
		}
	}
	return t
}

// The last analysis tells which limit was too low, and when a container was killed.
func TestCause_Sizing(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.tailorings = []autoscalingv1alpha1.Tailoring{store.InCluster(*tailoringOf("web", true), "east")}
	e := w.investigated()
	assert.Equal(t, Ready, e.Sizing.Status)
	assert.Equal(t, OutOfMemory, e.Cause.Kind)
	text := causeText(&e.Cause)
	assert.Contains(t, text, "The container app needed more memory than its limit")
	assert.Contains(t, text, "Its memory limit was 256Mi at the last analysis")
	assert.Contains(t, text, "Sartor recommends a memory limit of 512Mi")
	assert.Contains(t, w.content(firstMessage).Facts, integration.Fact{Label: "Recommended", Value: "memory limit of app: 256Mi → 512Mi"})
}

func TestSizing_NotAnalyzed(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.tailorings = []autoscalingv1alpha1.Tailoring{store.InCluster(*tailoringOf("web", false), "east")}
	e := w.investigated()
	assert.Equal(t, NotRecorded, e.Sizing.Status)
	assert.Equal(t, Ready, e.Usage.Status, "the kind of the workload is enough for the metrics")
}

// Nobody reports some of the alerts of a storm any more, which isn't the same as over.
func TestRouter_StormWithLostAlerts(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("r", 1, to("threads", "ops"))
	for i := range 65 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute, "severity = 'warning'")
	}
	w.told()
	w.refresh()
	w.waiting()
	w.exec("UPDATE alerts SET state = 'resolved', ended_at = now() WHERE id < 'a40'")
	w.exec("UPDATE alerts SET state = 'lost', ended_at = now() WHERE id >= 'a40'")
	w.exec("UPDATE alert_notices SET counted_at = now() - interval '11 minutes'")
	w.refresh()
	w.refresh()
	assert.Contains(t, w.waiting(), "storm/1/threads/ops/over/1: unknown None of 45 alerts in the summary fires any more")
	last := w.content("storm/1/threads/ops/over/1").Text
	assert.Contains(t, last, ": not reported any more, so it isn't known whether it is over")
	assert.Contains(t, last, "• and 25 more: 20 over, 5 not reported any more")
	assert.Contains(t, w.content("storm/1/threads/ops").Facts, integration.Fact{Label: "Not reported any more", Value: "25"})
}

// TestRouter_CutAnywhere loses the database at another place for every alert, and tells about
// each of them once.
func TestRouter_CutAnywhere(t *testing.T) {
	url := databasetest.URL(t)
	proxy := databasetest.NewProxy(t, url)
	w := worldWith(t, databasetest.Connect(t, url))
	w.cluster()
	s := w.server()
	s.DB, s.timing.patience = databasetest.Connect(t, proxy.URL), 0
	alerts, failures := 0, 0
	for n := 1; n < 60; n++ {
		if n%3 == 1 {
			w.alert(fmt.Sprintf("a%02d", alerts), time.Minute)
			alerts++
		}
		w.exec("UPDATE alert_storms SET refresh_at = now()")
		_, err := s.DB.Exec(t.Context(), "SELECT 1")
		require.NoError(t, err)
		proxy.CutAt(n)
		_, err = s.route(t.Context())
		proxy.Restore()
		if err != nil {
			require.ErrorIs(t, err, database.ErrUnavailable)
			failures++
		}
	}
	assert.Greater(t, failures, 20)
	w.look()
	w.later()
	w.look()
	assert.Equal(t, alerts, w.number("SELECT count(*) FROM alert_notices WHERE told_at IS NOT NULL"))
	assert.Equal(t, alerts, w.number("SELECT count(*) FROM messages WHERE alert_id IS NOT NULL"))
}

// TestCollect_CutAnywhere loses the database at every query. That is never the same as that
// nothing happened.
func TestCollect_CutAnywhere(t *testing.T) {
	url := databasetest.URL(t)
	proxy := databasetest.NewProxy(t, url)
	w := worldWith(t, databasetest.Connect(t, url))
	w.cluster()
	w.exec("INSERT INTO recorder_gaps (cluster_id, from_at, to_at, reason) SELECT id, now() - interval '20 minutes', now() - interval '15 minutes', 'agentAway' FROM clusters")
	w.change(clusterchanges.Spec, 14*time.Minute, "", "", image)
	w.alert("a", 10*time.Minute)
	s := w.server()
	s.DB = databasetest.Connect(t, proxy.URL)
	var a *subject
	require.NoError(t, w.db.InTx(t.Context(), func(tx pgx.Tx) (err error) {
		if _, err = tx.Exec(t.Context(), "INSERT INTO alert_watches (alert_id, seen, place, generation, started_at, wait_until) VALUES ('a', '', '', 1, now() - interval '10 minutes', now())"); err != nil {
			return err
		}
		a, err = subjectOf(t.Context(), tx, "a")
		return err
	}))
	for name, collect := range map[string]func(context.Context, *subject, *Evidence) error{
		kindChanges: s.changes, kindSartor: s.sartorChanges, kindPromotions: s.promotions,
	} {
		for n := 1; ; n++ {
			_, err := s.DB.Exec(t.Context(), "SELECT 1")
			require.NoError(t, err)
			proxy.CutAt(n)
			e := &Evidence{}
			err = collect(t.Context(), a, e)
			proxy.Restore()
			if err == nil {
				assert.Greater(t, n, 1, name)
				assert.NotEqual(t, Pending, e.parts()[name].part().Status, name)
				break
			}
			require.ErrorIs(t, err, database.ErrUnavailable, name)
			require.Less(t, n, 100, name)
		}
	}
}

func TestRoutes_Check(t *testing.T) {
	w := newWorld(t)
	one := []Destination{{Integration: "threads", Channel: "a"}}
	many := func(n int) (out []string) {
		for i := range n {
			out = append(out, fmt.Sprint("x", i))
		}
		return out
	}
	labels := map[string]string{}
	for _, k := range many(maxValues + 1) {
		labels[k] = "x"
	}
	for says, c := range map[string]Content{
		"position must be from 1":                       {Position: 0},
		"more than 5 destinations":                      {Position: 1, Destinations: make([]Destination, 6)},
		"more than 1000 characters":                     {Position: 1, Description: strings.Repeat("x", 1001)},
		"at least one of destinations":                  {Position: 1, Fallback: &one[0]},
		"match.clusters can have at most 100":           {Position: 1, Match: Match{Clusters: many(101)}},
		"match.receivers can have at most":              {Position: 1, Match: Match{Receivers: []string{""}}},
		`there is no severity "bad"`:                    {Position: 1, Match: Match{Severities: []string{"bad"}}},
		"match.labels can have at most 100":             {Position: 1, Match: Match{Labels: labels}},
		"a name can't be empty":                         {Position: 1, Match: Match{Labels: map[string]string{"": "x"}}},
		"threads a is there twice":                      {Position: 1, Destinations: []Destination{one[0], one[0]}},
		`destinations[0]: the integration "x"`:          {Position: 1, Destinations: []Destination{{Integration: "x"}}},
		"another one than the destinations":             {Position: 1, Destinations: one, Fallback: &one[0]},
		`fallback: the integration "x" isn't set up in`: {Position: 1, Destinations: one, Fallback: &Destination{Integration: "x"}},
	} {
		_, _, err := w.routes.Put(t.Context(), "r", Condition{New: true}, c)
		var invalid *InvalidError
		require.ErrorAs(t, err, &invalid, says)
		assert.Contains(t, err.Error(), says)
	}
	_, _, err := w.routes.Put(t.Context(), "Not a name", Condition{New: true}, Content{Position: 1})
	require.ErrorContains(t, err, "the name of a route")

	w.exec("INSERT INTO alert_routes (name, position, settings, enabled, created_by) SELECT 'r' || i, i, '{}', true, '{}' FROM generate_series(1, $1) i", MaxRoutes)
	_, _, err = w.routes.Put(t.Context(), "more", Condition{New: true}, Content{Position: MaxRoutes + 1})
	require.ErrorIs(t, err, ErrTooManyRoutes)
}

// TestSources asks for metrics in a server with and without the analysis of other clusters.
func TestSources(t *testing.T) {
	db := databasetest.New(t)
	kube := func(objects ...client.Object) (client.Client, *service.Service) {
		c := fake.NewClientBuilder().WithScheme(fleettest.Scheme(t)).WithObjects(objects...).Build()
		return c, service.New(service.Options{Store: store.Kubernetes{Client: c}, Cluster: c})
	}
	atelier := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	atelier.Spec.Prometheus.URL = "http://prometheus.example.com"

	_, own := kube(tailoringOf("web", false))
	o := Sources{Service: own, Cluster: "home"}.Options(Options{PublicURL: "https://sartor.example.com"})
	assert.Equal(t, "https://sartor.example.com", o.PublicURL)
	assert.Nil(t, o.Connected, "it looks into every cluster")
	items, err := o.Tailorings(t.Context())
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "home", store.ClusterOf(&items[0]))
	none, err := o.Atelier(t.Context())
	require.NoError(t, err)
	assert.Nil(t, none, "that isn't a failure")
	src, _, err := o.Metrics(t.Context(), "home", nil)
	require.NoError(t, err)
	assert.Nil(t, src)

	c, own := kube(atelier, tailoringOf("web", false))
	o = Sources{Service: own, Cluster: "home"}.Options(Options{})
	src, label, err := o.Metrics(t.Context(), "home", nil)
	require.NoError(t, err)
	assert.NotNil(t, src)
	assert.Empty(t, label)
	_, _, err = o.Metrics(t.Context(), "east", nil)
	require.Error(t, err, "the metrics have no label for the cluster")

	fleettest.NewCluster(t, db, "east", tailoringOf("api", false))
	o = Sources{Service: own, Cluster: "home", Fleet: fleet.New(fleet.Options{
		DB: db, Clusters: clusters.NewStore(db), Agents: fleettest.NewAgents(), Kubernetes: c, Own: store.Kubernetes{Client: c}, Cluster: "home", Log: logr.Discard(),
	})}.Options(Options{})
	assert.NotNil(t, o.Connected)
	items, err = o.Tailorings(t.Context())
	require.NoError(t, err)
	assert.Len(t, items, 2)
	src, _, err = o.Metrics(t.Context(), "east", nil)
	require.NoError(t, err)
	assert.NotNil(t, src, "that of its agent")
	src, label, err = o.Metrics(t.Context(), "home", &items[0])
	require.NoError(t, err, "the metrics don't call the cluster of the server by its name")
	assert.NotNil(t, src)
	assert.Empty(t, label)

	db.Close()
	_, err = o.Tailorings(t.Context())
	require.Error(t, err)
	_, _, err = o.Metrics(t.Context(), "east", nil)
	require.Error(t, err)
	gone := store.InCluster(*tailoringOf("gone", false), "home")
	_, _, err = Sources{Service: own, Cluster: "home"}.Options(Options{}).Metrics(t.Context(), "home", &gone)
	require.Error(t, err, "it was deleted meanwhile")
}

func TestStorm_LastWords(t *testing.T) {
	assert.Equal(t, "The alert in the summary doesn't fire any more", (&storm{total: 1}).lastTitle())
	assert.Equal(t, "The alert in the summary still fires", (&storm{total: 1, firing: 1}).lastTitle())
	assert.Equal(t, "over", (&heldAlert{state: "resolved"}).ending())
	assert.Equal(t, "2 more: 2 still firing", (&storm{total: 4, firing: 3, lost: 1}).others([]heldAlert{{state: stateFiring}, {state: stateLost}}))
}

func TestMessageKey(t *testing.T) {
	long := Destination{Integration: "threads", Channel: strings.Repeat("#", 200)}
	key := messageKey("alert/a", long)
	assert.Less(t, len(key), 100)
	assert.Equal(t, key, messageKey("alert/a", long))
	long.Channel += "x"
	assert.NotEqual(t, key, messageKey("alert/a", long))
}
