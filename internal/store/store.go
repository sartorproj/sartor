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

// Package store keeps Tailorings with the results of their analyses, and the
// settings they are analyzed with.
package store

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// ErrNoAtelier is the error of Store.Atelier when there is none.
var ErrNoAtelier = errors.New("no Atelier found")

// Filter selects Tailorings. The zero value selects all.
type Filter struct {
	Namespace string
	Labels    labels.Selector
}

// Matches tells whether f selects t.
func (f Filter) Matches(t *autoscalingv1alpha1.Tailoring) bool {
	return (f.Namespace == "" || f.Namespace == t.Namespace) && (f.Labels == nil || f.Labels.Matches(labels.Set(t.Labels)))
}

// Store is where the state of Sartor is kept. For an error of a method that
// reads one object, apierrors.IsNotFound tells whether the object is missing.
type Store interface {
	Tailoring(ctx context.Context, key types.NamespacedName) (*autoscalingv1alpha1.Tailoring, error)
	Tailorings(ctx context.Context, f Filter) ([]autoscalingv1alpha1.Tailoring, error)
	// Atelier returns the settings that all Tailorings share, or ErrNoAtelier.
	Atelier(ctx context.Context) (*autoscalingv1alpha1.Atelier, error)
	FitProfile(ctx context.Context, key types.NamespacedName) (*autoscalingv1alpha1.FitProfile, error)
	// FitProfiles returns those in namespace, or all when it is "".
	FitProfiles(ctx context.Context, namespace string) ([]autoscalingv1alpha1.FitProfile, error)

	// CheckStatus returns an error when the status of t can't be saved because
	// something in t is invalid. Other failures are not reported.
	CheckStatus(ctx context.Context, t *autoscalingv1alpha1.Tailoring) error
	// SaveStatus saves the status of t, which must not have changed since it was
	// read.
	SaveStatus(ctx context.Context, t *autoscalingv1alpha1.Tailoring) error
	// Unchanged reports whether the Tailoring is still the one that was read, so
	// that what was calculated for it can be written to Git and recorded.
	Unchanged(ctx context.Context, read *autoscalingv1alpha1.Tailoring) (bool, error)
	// SaveAnalysis saves the status of t after an analysis. When only the spec
	// was edited since read, the Tailoring as it was before the analysis, the
	// status is still saved: it names the target and the generation it is about,
	// and without it a pull request opened just now would be forgotten.
	SaveAnalysis(ctx context.Context, t, read *autoscalingv1alpha1.Tailoring) error
	// UpdateStatus changes the status of a Tailoring, and starts over when
	// somebody else changed the Tailoring in the meantime.
	UpdateStatus(ctx context.Context, key types.NamespacedName, change func(*autoscalingv1alpha1.Tailoring)) error
	// UpdatePullRequest changes what the status of checked says about its pull
	// request. It starts over like UpdateStatus, and saves nothing when change
	// changes nothing, or when the Tailoring is gone or has another pull request.
	UpdatePullRequest(ctx context.Context, checked *autoscalingv1alpha1.Tailoring, change func(*autoscalingv1alpha1.TailoringStatus)) error
}
