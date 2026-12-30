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
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/snapshot"
	"github.com/sartorproj/sartor/internal/store"
)

func storeOf(t *testing.T, f *fixture, c *fleettest.Cluster) *Store {
	t.Helper()
	objects, err := snapshot.Open(t.Context(), f.db, c.ID)
	require.NoError(t, err)
	return NewStore(f.db, c.ID, objects, nil)
}

func TestStore_Reads(t *testing.T) {
	f := newFixture(t)
	labeled := tailoring("b")
	labeled.Labels = map[string]string{"team": "a"}
	elsewhere := tailoring("a")
	elsewhere.Namespace = "other"
	profile := &autoscalingv1alpha1.FitProfile{ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "p"}}
	s := storeOf(t, f, f.cluster("east", nil, tailoring("a"), labeled, elsewhere, profile))
	f.cluster("west", nil, tailoring("w"))
	for _, tt := range []struct {
		filter store.Filter
		want   int
	}{
		{store.Filter{}, 3},
		{store.Filter{Namespace: appNamespace}, 2},
		{store.Filter{Labels: labels.SelectorFromSet(labels.Set{"team": "a"})}, 1},
		{store.Filter{Namespace: "none"}, 0},
	} {
		got, err := s.Tailorings(t.Context(), tt.filter)
		require.NoError(t, err)
		assert.Len(t, got, tt.want)
	}
	_, err := s.Tailoring(t.Context(), types.NamespacedName{Namespace: appNamespace, Name: "w"})
	assert.True(t, apierrors.IsNotFound(err), "it is in the other cluster: %v", err)
	profiles, err := s.FitProfiles(t.Context(), "")
	require.NoError(t, err)
	assert.Len(t, profiles, 1)
	_, err = s.FitProfile(t.Context(), types.NamespacedName{Namespace: appNamespace, Name: "none"})
	assert.True(t, apierrors.IsNotFound(err), err)
}

func TestStore_Saves(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", nil, tailoring("api"))
	s := storeOf(t, f, east)
	key := types.NamespacedName{Namespace: appNamespace, Name: "api"}
	read := func() *autoscalingv1alpha1.Tailoring {
		got, err := s.Tailoring(t.Context(), key)
		require.NoError(t, err)
		return got
	}
	same := func(read *autoscalingv1alpha1.Tailoring) bool {
		same, err := s.Unchanged(t.Context(), read)
		require.NoError(t, err)
		return same
	}

	first, second := read(), read()
	assert.True(t, same(first))
	first.Status.PRNumber = 7
	require.NoError(t, s.SaveStatus(t.Context(), first))
	assert.False(t, same(second))
	assert.True(t, same(first), "it has the new version")
	assert.Equal(t, 7, read().Status.PRNumber)
	assert.True(t, apierrors.IsConflict(s.SaveStatus(t.Context(), second)))
	assert.True(t, apierrors.IsConflict(s.SaveAnalysis(t.Context(), second, second)))

	// Only the result of an analysis is saved for an edited Tailoring.
	edited := tailoring("api")
	edited.Spec.Paused = true
	east.Send(t, edited)
	assert.True(t, apierrors.IsConflict(s.SaveStatus(t.Context(), first)))
	require.NoError(t, s.SaveAnalysis(t.Context(), first, first))
	assert.True(t, read().Spec.Paused)

	calls := 0
	require.NoError(t, s.UpdateStatus(t.Context(), key, func(tl *autoscalingv1alpha1.Tailoring) {
		if calls++; calls == 1 {
			other := read()
			other.Status.PRUrl = "url"
			require.NoError(t, s.SaveStatus(t.Context(), other))
		}
		tl.Status.PRNumber = 8
	}))
	assert.Equal(t, 2, calls, "it starts over")
	assert.Equal(t, "url", read().Status.PRUrl)

	merged := func(status *autoscalingv1alpha1.TailoringStatus) { status.PRNumber = 9 }
	other := read()
	other.Status.PRNumber = 1
	require.NoError(t, s.UpdatePullRequest(t.Context(), other, merged))
	assert.Equal(t, 8, read().Status.PRNumber, "it has another pull request")
	before := read().ResourceVersion
	require.NoError(t, s.UpdatePullRequest(t.Context(), read(), func(*autoscalingv1alpha1.TailoringStatus) {}))
	assert.Equal(t, before, read().ResourceVersion)
	require.NoError(t, s.UpdatePullRequest(t.Context(), read(), merged))
	assert.Equal(t, 9, read().Status.PRNumber)

	replaced := tailoring("api")
	replaced.UID = "other"
	last := read()
	east.Send(t, replaced)
	assert.True(t, apierrors.IsNotFound(s.SaveAnalysis(t.Context(), last, last)))
	assert.False(t, same(last))
	assert.Zero(t, read().Status.PRNumber, "it starts over")
	fresh := read()
	fresh.Status.PRNumber = 1
	require.NoError(t, s.SaveStatus(t.Context(), fresh))

	east.Send(t)
	assert.False(t, same(fresh))
	assert.True(t, apierrors.IsNotFound(s.UpdateStatus(t.Context(), key, func(*autoscalingv1alpha1.Tailoring) {})))
	require.NoError(t, s.UpdatePullRequest(t.Context(), fresh, merged))
	invalid := fresh.DeepCopy()
	invalid.ResourceVersion = "12"
	east.Send(t, replaced)
	require.ErrorContains(t, s.SaveStatus(t.Context(), invalid), "isn't one of the database")
}

// TestStore_SavesAfterOutage keeps a result until the database is back.
func TestStore_SavesAfterOutage(t *testing.T) {
	f := newFixture(t)
	east := f.cluster("east", nil, tailoring("api"))
	proxy := databasetest.NewProxy(t, f.url)
	db := databasetest.Connect(t, proxy.URL)
	objects, err := snapshot.Open(t.Context(), db, east.ID)
	require.NoError(t, err)
	s := NewStore(db, east.ID, objects, nil)
	read, err := s.Tailoring(t.Context(), types.NamespacedName{Namespace: appNamespace, Name: "api"})
	require.NoError(t, err)
	proxy.Cut()
	time.AfterFunc(500*time.Millisecond, proxy.Restore)
	require.NoError(t, s.SaveAnalysis(t.Context(), read, read))
	revision := 0
	require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&revision) }, "SELECT revision FROM tailoring_status"))
	assert.Equal(t, 1, revision)
}
