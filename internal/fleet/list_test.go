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
	"errors"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/store"
)

// serverWith returns a server whose own cluster, "server", has these objects.
func (f *fixture) serverWith(db *database.DB, objects ...client.Object) *Fleet {
	f.t.Helper()
	kube := fake.NewClientBuilder().WithScheme(fleettest.Scheme(f.t)).WithObjects(objects...).Build()
	return New(Options{
		DB: db, Clusters: clusters.NewStore(db), Agents: f.agents, Kubernetes: kube,
		Own: store.Kubernetes{Client: kube}, Cluster: "server", Log: logr.Discard(),
	})
}

func names(items []autoscalingv1alpha1.Tailoring, err error) ([]string, error) {
	out := make([]string, 0, len(items))
	for i := range items {
		out = append(out, store.ClusterOf(&items[i])+"/"+items[i].Name+"@"+items[i].Spec.Target.Cluster)
	}
	return out, err
}

func (f *fixture) listed(s *Fleet) []string {
	f.t.Helper()
	got, err := names(s.Tailorings(f.t.Context(), access.Everything()))
	require.NoError(f.t, err)
	return got
}

func TestTailorings(t *testing.T) {
	f := newFixture(t)
	remote := tailoring("worker")
	remote.Spec.Target.Cluster = "west"
	east := f.cluster("east", nil, tailoring("api"), remote)
	west := f.cluster("west", nil, tailoring("api"))
	server := f.serverWith(f.db, tailoring("api"))
	assert.Equal(t, []string{"server/api@server", "east/api@east", "east/worker@west", "west/api@west"}, f.listed(server))

	// Each has its own result.
	saved := func(c *fleettest.Cluster, message string) {
		s := storeOf(t, f, c)
		item, err := s.Tailoring(t.Context(), types.NamespacedName{Namespace: appNamespace, Name: "api"})
		require.NoError(t, err)
		item.Status.PRUrl = message
		item.Status.ObservedTarget = &autoscalingv1alpha1.TargetIdentity{Namespace: appNamespace, Kind: "Deployment", Name: "api"}
		require.NoError(t, s.SaveStatus(t.Context(), item))
	}
	saved(east, "of east")
	saved(west, "of west")
	items, err := server.Tailorings(t.Context(), access.Everything())
	require.NoError(t, err)
	assert.Empty(t, items[0].Status.PRUrl)
	assert.Equal(t, "of east", items[1].Status.PRUrl)
	assert.Equal(t, "east", items[1].Status.ObservedTarget.Cluster)
	assert.Equal(t, "of west", items[3].Status.PRUrl)

	// What a caller changes stays with it.
	items[1].Status.PRUrl, items[1].Spec.Target.Name = "mine", "mine"
	items, err = server.Tailorings(t.Context(), access.Everything())
	require.NoError(t, err)
	assert.Equal(t, "of east", items[1].Status.PRUrl)
	assert.Equal(t, "api", items[1].Spec.Target.Name)
	assert.Empty(t, server.list.items[server.list.order[0]].tailoring.Status.ObservedTarget.Cluster)

	// One that was deleted and created again has no result.
	again := tailoring("api")
	again.UID = "another"
	east.Send(t, again)
	assert.Equal(t, []string{"server/api@server", "east/api@east", "west/api@west"}, f.listed(server))
	items, err = server.Tailorings(t.Context(), access.Everything())
	require.NoError(t, err)
	assert.Empty(t, items[1].Status.PRUrl)
	west.Send(t)
	assert.Equal(t, []string{"server/api@server", "east/api@east"}, f.listed(server))
}

// TestTailorings_Unreadable leaves one out until it can be read.
func TestTailorings_Unreadable(t *testing.T) {
	f := newFixture(t)
	f.cluster("east", nil, tailoring("api"), tailoring("web"))
	server := f.serverWith(f.db)
	f.exec(`UPDATE cluster_objects SET content = jsonb_set(content::jsonb, '{spec,paused}', '"what"'), hash = 'a' WHERE name = 'api'`)
	assert.Equal(t, []string{"east/web@east"}, f.listed(server))
	f.exec(`UPDATE cluster_objects SET content = jsonb_set(content::jsonb, '{spec,paused}', 'true'), hash = 'b' WHERE name = 'api'`)
	assert.Equal(t, []string{"east/api@east", "east/web@east"}, f.listed(server))
}

func TestTailorings_DatabaseAway(t *testing.T) {
	f := newFixture(t)
	f.cluster("east", nil, tailoring("api"))
	proxy := databasetest.NewProxy(t, f.url)
	server := f.serverWith(databasetest.Connect(t, proxy.URL), tailoring("own"))
	proxy.Cut()
	_, err := server.Tailorings(t.Context(), access.Everything())
	require.ErrorIs(t, err, database.ErrUnavailable, "it has never known them")
	proxy.Restore()
	f.eventually(func() bool {
		got, err := names(server.Tailorings(t.Context(), access.Everything()))
		return err == nil && len(got) == 2
	}, "it is back")
	proxy.Cut()
	assert.Equal(t, []string{"server/own@server", "east/api@east"}, f.listed(server))
}

type failingStore struct{ store.Store }

func (failingStore) Tailorings(context.Context, store.Filter) ([]autoscalingv1alpha1.Tailoring, error) {
	return nil, errors.New("the API server is away")
}

// TestOwnStore follows the own cluster from its controller to the server and back.
func TestOwnStore(t *testing.T) {
	f := newFixture(t)
	inCluster := tailoring("api")
	inCluster.Status.PRUrl = "of the controller"
	server := f.serverWith(f.db, inCluster)
	own, key := server.OwnStore(), types.NamespacedName{Namespace: appNamespace, Name: "api"}
	message := func() string {
		t.Helper()
		item, err := own.Tailoring(t.Context(), key)
		require.NoError(t, err)
		items, err := own.Tailorings(t.Context(), store.Filter{Namespace: appNamespace})
		require.NoError(t, err)
		require.Len(t, items, 1)
		assert.Equal(t, item.Status.PRUrl, items[0].Status.PRUrl)
		assert.Empty(t, item.Annotations, "nothing is added")
		assert.Empty(t, item.Spec.Target.Cluster)
		return item.Status.PRUrl
	}
	writes := server.AllStore(func(context.Context) access.Scope { return access.Everything() })
	assert.Equal(t, "of the controller", message())
	require.NoError(t, writes.CheckWrites(t.Context()))

	labelled := tailoring("api")
	labelled.Labels = map[string]string{"team": "a"}
	f.cluster("east", nil, tailoring("other"))
	c := f.cluster("server", nil, labelled)
	assert.Empty(t, message())
	require.ErrorContains(t, writes.CheckWrites(t.Context()), "also those that an agent applies without Git")
	assert.Equal(t, []string{"east/other@east", "server/api@server"}, f.listed(server), "it is there once")
	for selector, want := range map[string]int{"team=a": 1, "team=b": 0} {
		parsed, err := labels.Parse(selector)
		require.NoError(t, err)
		items, err := own.Tailorings(t.Context(), store.Filter{Labels: parsed})
		require.NoError(t, err)
		assert.Len(t, items, want, selector)
	}
	items, err := own.Tailorings(t.Context(), store.Filter{Namespace: "other"})
	require.NoError(t, err)
	assert.Empty(t, items)
	_, err = own.Tailoring(t.Context(), types.NamespacedName{Namespace: appNamespace, Name: "other"})
	require.True(t, client.IgnoreNotFound(err) == nil && err != nil, "it is in another cluster")

	c.Report(t, "sartor/sartor")
	assert.Equal(t, "of the controller", message())
	assert.True(t, slices.Contains(f.listed(server), "server/api@server"))
	assert.Len(t, f.listed(server), 2)
	server.Own = failingStore{server.Own}
	_, err = server.Tailorings(t.Context(), access.Everything())
	require.ErrorContains(t, err, "the API server is away")
}

func TestOwnStore_DatabaseAway(t *testing.T) {
	f := newFixture(t)
	proxy := databasetest.NewProxy(t, f.url)
	own := f.serverWith(databasetest.Connect(t, proxy.URL), tailoring("api")).OwnStore()
	proxy.Cut()
	_, err := own.Tailorings(t.Context(), store.Filter{})
	require.ErrorIs(t, err, database.ErrUnavailable)
	_, err = own.Tailoring(t.Context(), types.NamespacedName{Namespace: appNamespace, Name: "api"})
	require.ErrorIs(t, err, database.ErrUnavailable)
	require.ErrorIs(t, own.(ownStore).fleet.CheckWrites(t.Context(), "server"), database.ErrUnavailable)
}
