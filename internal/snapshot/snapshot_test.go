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

package snapshot_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/snapshot"
)

func deployment(namespace, name string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{"name": name}},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app", Env: []corev1.EnvVar{{Name: "NODE_OPTIONS", Value: "--max-old-space-size=1024"}},
		}}}}},
	}
}

func open(t *testing.T, db *database.DB, c *fleettest.Cluster) *snapshot.Reader {
	t.Helper()
	r, err := snapshot.Open(t.Context(), db, c.ID)
	require.NoError(t, err)
	return r
}

func TestReader(t *testing.T) {
	db := databasetest.New(t)
	objects := make([]client.Object, 0, 6)
	for i := range 5 {
		objects = append(objects, deployment("a", fmt.Sprint("d", i)))
	}
	c := fleettest.NewCluster(t, db, "east", append(objects, deployment("b", "d0"))...)
	fleettest.NewCluster(t, db, "west", deployment("a", "west"))
	r := open(t, db, c)

	var d appsv1.Deployment
	require.NoError(t, r.Get(t.Context(), client.ObjectKey{Namespace: "a", Name: "d1"}, &d))
	assert.Equal(t, "d1", d.Name)
	assert.NotEmpty(t, d.UID)
	assert.Empty(t, d.Spec.Template.Spec.Containers[0].Env, "variables never leave the cluster")
	memory, err := r.Memory(t.Context(), schema.GroupKind{Group: "apps", Kind: "Deployment"}, client.ObjectKeyFromObject(&d))
	require.NoError(t, err)
	require.Len(t, memory, 1)
	for _, m := range memory {
		require.Len(t, m.Set.Caps, 1)
		assert.Equal(t, int64(1<<30), m.Set.Caps[0].Bytes)
	}
	err = r.Get(t.Context(), client.ObjectKey{Namespace: "a", Name: "west"}, &d)
	assert.True(t, apierrors.IsNotFound(err), "it is in another cluster: %v", err)

	for _, tt := range []struct {
		opts []client.ListOption
		want int
	}{
		{nil, 6},
		{[]client.ListOption{client.InNamespace("b")}, 1},
		{[]client.ListOption{client.MatchingLabels{"name": "d0"}}, 2},
		{[]client.ListOption{client.InNamespace("a"), client.MatchingLabels{"name": "d0"}}, 1},
	} {
		var list appsv1.DeploymentList
		require.NoError(t, r.List(t.Context(), &list, tt.opts...))
		assert.Len(t, list.Items, tt.want)
	}

	var names []string
	next := ""
	for range 10 {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "DeploymentList"})
		require.NoError(t, r.List(t.Context(), list, client.Limit(4), client.Continue(next)))
		for _, i := range list.Items {
			names = append(names, i.GetNamespace()+"/"+i.GetName())
		}
		if next = list.GetContinue(); next == "" {
			break
		}
	}
	assert.Equal(t, []string{"a/d0", "a/d1", "a/d2", "a/d3", "a/d4", "b/d0"}, names)
	require.Error(t, r.List(t.Context(), &appsv1.DeploymentList{}, client.MatchingFields{"a": "b"}))
	require.Error(t, r.Get(t.Context(), client.ObjectKey{Name: "x"}, &metav1.PartialObjectMetadata{}))
}

// TestReader_Collectors has the error that the Kubernetes API gave the agent.
func TestReader_Collectors(t *testing.T) {
	db := databasetest.New(t)
	c := fleettest.NewCluster(t, db, "east", deployment("a", "d"))
	set := func(state string, omitted int64) *snapshot.Reader {
		c.Set(t, "collectors = jsonb_build_array(jsonb_build_object('group', 'apps', 'kind', 'Deployment', 'version', 'v1', "+
			"'state', $2::text, 'omitted', $3::bigint, 'message', 'why'))", state, omitted)
		return open(t, db, c)
	}
	get := func(r *snapshot.Reader, name string) error {
		return r.Get(t.Context(), client.ObjectKey{Namespace: "a", Name: name}, &appsv1.Deployment{})
	}
	list := func(r *snapshot.Reader, namespace string) error {
		return r.List(t.Context(), &appsv1.DeploymentList{}, client.InNamespace(namespace))
	}

	r := set(clusters.CollectorForbidden, 0)
	assert.True(t, apierrors.IsForbidden(get(r, "d")))
	assert.True(t, apierrors.IsForbidden(list(r, "")))
	r = set(clusters.CollectorNotInstalled, 0)
	assert.True(t, meta.IsNoMatchError(get(r, "d")))
	assert.True(t, meta.IsNoMatchError(list(r, "")))

	kind := schema.GroupKind{Group: "apps", Kind: "Deployment"}
	require.Error(t, get(r.Kept(kind), "d"), "it isn't there any more")
	r = set(clusters.CollectorForbidden, 0)
	require.NoError(t, get(r.Kept(kind), "d"))
	require.NoError(t, list(r.Kept(kind), ""))
	require.Error(t, get(r, "d"))
	c.Set(t, "collectors = '[]'")
	r = open(t, db, c)
	require.NoError(t, get(r.Kept(kind), "d"))
	assert.True(t, apierrors.IsNotFound(get(r.Kept(kind), "e")))
	assert.True(t, meta.IsNoMatchError(get(r, "d")))

	r = set(clusters.CollectorFailed, 0)
	require.NoError(t, get(r, "d"), "that is still known")
	require.NoError(t, list(r, ""))
	require.ErrorContains(t, get(r, "e"), "why")
	require.ErrorContains(t, list(r, "none"), "why")
	_, err := r.RESTMapper().RESTMappings(schema.GroupKind{Kind: "Pod"})
	assert.True(t, meta.IsNoMatchError(err))
	mappings, err := r.RESTMapper().RESTMappings(schema.GroupKind{Group: "apps", Kind: "Deployment"})
	require.NoError(t, err)
	assert.Equal(t, "v1", mappings[0].GroupVersionKind.Version)

	err = get(set(clusters.CollectorActive, 2), "e")
	require.ErrorContains(t, err, "too large")
	assert.False(t, apierrors.IsNotFound(err), "nobody may take it for deleted")

	c.Set(t, "snapshot_at = NULL")
	_, err = snapshot.Open(t.Context(), db, c.ID)
	require.ErrorIs(t, err, snapshot.ErrNoSnapshot)
	_, err = snapshot.Open(t.Context(), db, -1)
	require.ErrorIs(t, err, snapshot.ErrNoSnapshot)
}
