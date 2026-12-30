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

package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func newKubernetes(t *testing.T, objs ...client.Object) Kubernetes {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))
	return Kubernetes{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&autoscalingv1alpha1.Tailoring{}).Build()}
}

func tailoring(namespace, name string) *autoscalingv1alpha1.Tailoring {
	return &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{
		Namespace: namespace, Name: name, UID: types.UID(name), Labels: map[string]string{"name": name},
	}}
}

func TestKubernetes_Reads(t *testing.T) {
	ctx := t.Context()
	s := newKubernetes(t, tailoring("one", "a"), tailoring("one", "b"), tailoring("two", "a"),
		&autoscalingv1alpha1.FitProfile{ObjectMeta: metav1.ObjectMeta{Namespace: "one", Name: "p"}},
		&autoscalingv1alpha1.FitProfile{ObjectMeta: metav1.ObjectMeta{Namespace: "two", Name: "p"}})

	for _, tt := range []struct {
		filter Filter
		want   int
	}{
		{Filter{}, 3},
		{Filter{Namespace: "one"}, 2},
		{Filter{Labels: labels.SelectorFromSet(labels.Set{"name": "a"})}, 2},
		{Filter{Namespace: "one", Labels: labels.SelectorFromSet(labels.Set{"name": "a"})}, 1},
		{Filter{Namespace: "none"}, 0},
	} {
		got, err := s.Tailorings(ctx, tt.filter)
		require.NoError(t, err)
		assert.Len(t, got, tt.want, "%+v", tt.filter)
	}
	_, err := s.Tailoring(ctx, types.NamespacedName{Namespace: "one", Name: "none"})
	assert.True(t, apierrors.IsNotFound(err), err)

	for namespace, want := range map[string]int{"": 2, "one": 1, "none": 0} {
		got, err := s.FitProfiles(ctx, namespace)
		require.NoError(t, err)
		assert.Len(t, got, want, namespace)
	}
	_, err = s.FitProfile(ctx, types.NamespacedName{Namespace: "one", Name: "none"})
	assert.True(t, apierrors.IsNotFound(err), err)

	_, err = s.Atelier(ctx)
	require.ErrorIs(t, err, ErrNoAtelier)
	require.NoError(t, s.Create(ctx, &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}}))
	atelier, err := s.Atelier(ctx)
	require.NoError(t, err)
	assert.Equal(t, "default", atelier.Name)
}

// TestKubernetes_SaveAnalysis saves an analysis of a Tailoring that something
// else changed in the meantime.
func TestKubernetes_SaveAnalysis(t *testing.T) {
	for _, tt := range []struct {
		name        string
		change      func(t *testing.T, s Kubernetes, current *autoscalingv1alpha1.Tailoring)
		saved, same bool
	}{
		{name: "unchanged", saved: true, same: true},
		{name: "spec edited", saved: true, change: func(t *testing.T, s Kubernetes, current *autoscalingv1alpha1.Tailoring) {
			current.Spec.Paused = true
			require.NoError(t, s.Update(t.Context(), current))
		}},
		{name: "status written", change: func(t *testing.T, s Kubernetes, current *autoscalingv1alpha1.Tailoring) {
			current.Status.PRNumber = 7
			require.NoError(t, s.SaveStatus(t.Context(), current))
		}},
		{name: "created again", change: func(t *testing.T, s Kubernetes, current *autoscalingv1alpha1.Tailoring) {
			require.NoError(t, s.Delete(t.Context(), current))
			again := tailoring("one", "a")
			again.UID = "again"
			require.NoError(t, s.Create(t.Context(), again))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, key := t.Context(), types.NamespacedName{Namespace: "one", Name: "a"}
			s := newKubernetes(t, tailoring("one", "a"))
			read, err := s.Tailoring(ctx, key)
			require.NoError(t, err)
			if tt.change != nil {
				tt.change(t, s, read.DeepCopy())
			}
			same, err := s.Unchanged(ctx, read)
			require.NoError(t, err)
			assert.Equal(t, tt.same, same)

			analyzed := read.DeepCopy()
			analyzed.Status.TargetFound = true
			err = s.SaveAnalysis(ctx, analyzed, read)
			assert.Equal(t, tt.saved, err == nil, err)
			stored, err := s.Tailoring(ctx, key)
			require.NoError(t, err)
			assert.Equal(t, tt.saved, stored.Status.TargetFound)
			assert.Equal(t, tt.name == "spec edited", stored.Spec.Paused)
		})
	}

	s := newKubernetes(t)
	same, err := s.Unchanged(t.Context(), tailoring("one", "a"))
	require.NoError(t, err)
	assert.False(t, same, "a deleted Tailoring is not the one that was read")
}

func TestKubernetes_UpdateStatus(t *testing.T) {
	ctx, key := t.Context(), types.NamespacedName{Namespace: "one", Name: "a"}
	s := newKubernetes(t, tailoring("one", "a"))
	calls := 0
	require.NoError(t, s.UpdateStatus(ctx, key, func(current *autoscalingv1alpha1.Tailoring) {
		if calls++; calls == 1 {
			other := current.DeepCopy()
			other.Status.ConsecutiveFailures = 2
			require.NoError(t, s.SaveStatus(ctx, other))
		}
		current.Status.PRNumber = 7
	}))
	assert.Equal(t, 2, calls)
	stored, err := s.Tailoring(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, 7, stored.Status.PRNumber)
	assert.EqualValues(t, 2, stored.Status.ConsecutiveFailures, "the other change is kept")

	err = s.UpdateStatus(ctx, types.NamespacedName{Namespace: "one", Name: "none"}, func(*autoscalingv1alpha1.Tailoring) {
		assert.Fail(t, "there is nothing to change")
	})
	assert.True(t, apierrors.IsNotFound(err), err)
}

func TestKubernetes_UpdatePullRequest(t *testing.T) {
	merged := func(s *autoscalingv1alpha1.TailoringStatus) { s.PRState = autoscalingv1alpha1.PRStateMerged }
	for name, tt := range map[string]struct {
		change func(*autoscalingv1alpha1.Tailoring)
		want   autoscalingv1alpha1.PRState
	}{
		"unchanged":            {want: autoscalingv1alpha1.PRStateMerged},
		"analyzed again":       {change: func(tl *autoscalingv1alpha1.Tailoring) { tl.Status.TargetFound = true }, want: autoscalingv1alpha1.PRStateMerged},
		"another pull request": {change: func(tl *autoscalingv1alpha1.Tailoring) { tl.Status.PRNumber = 8 }, want: autoscalingv1alpha1.PRStateOpen},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			tl := tailoring("one", "a")
			tl.Status.PRNumber, tl.Status.PRState = 7, autoscalingv1alpha1.PRStateOpen
			s := newKubernetes(t, tl)
			checked, err := s.Tailoring(ctx, client.ObjectKeyFromObject(tl))
			require.NoError(t, err)
			if tt.change != nil {
				current := checked.DeepCopy()
				tt.change(current)
				require.NoError(t, s.SaveStatus(ctx, current))
			}
			require.NoError(t, s.UpdatePullRequest(ctx, checked, merged))
			stored, err := s.Tailoring(ctx, client.ObjectKeyFromObject(tl))
			require.NoError(t, err)
			assert.Equal(t, tt.want, stored.Status.PRState)
			assert.Equal(t, name == "analyzed again", stored.Status.TargetFound)
		})
	}

	s := newKubernetes(t)
	assert.NoError(t, s.UpdatePullRequest(t.Context(), tailoring("one", "gone"), merged), "a deleted Tailoring needs no update")
}

func TestKubernetes_CheckStatus(t *testing.T) {
	tl := tailoring("one", "a")
	assert.NoError(t, newKubernetes(t).CheckStatus(t.Context(), tl), "only an invalid Tailoring is reported")
	assert.Error(t, newKubernetes(t).SaveStatus(t.Context(), tl))
}
