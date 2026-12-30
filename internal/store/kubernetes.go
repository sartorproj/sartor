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
	"context"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// Kubernetes keeps everything in the custom resources of a cluster.
type Kubernetes struct {
	client.Client
	// Live reads Tailorings without the cache, which can miss a status that was
	// just written; defaults to the client.
	Live client.Reader
}

var _ Store = Kubernetes{}

func (k Kubernetes) Tailoring(ctx context.Context, key types.NamespacedName) (*autoscalingv1alpha1.Tailoring, error) {
	t := &autoscalingv1alpha1.Tailoring{}
	if err := k.Get(ctx, key, t); err != nil {
		return nil, err
	}
	return t, nil
}

func (k Kubernetes) Tailorings(ctx context.Context, f Filter) ([]autoscalingv1alpha1.Tailoring, error) {
	var opts []client.ListOption
	if f.Namespace != "" {
		opts = append(opts, client.InNamespace(f.Namespace))
	}
	if f.Labels != nil {
		opts = append(opts, client.MatchingLabelsSelector{Selector: f.Labels})
	}
	list := &autoscalingv1alpha1.TailoringList{}
	if err := k.List(ctx, list, opts...); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// Atelier returns the first Atelier: there is one per cluster.
func (k Kubernetes) Atelier(ctx context.Context) (*autoscalingv1alpha1.Atelier, error) {
	list := &autoscalingv1alpha1.AtelierList{}
	if err := k.List(ctx, list); err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, ErrNoAtelier
	}
	return &list.Items[0], nil
}

func (k Kubernetes) FitProfile(ctx context.Context, key types.NamespacedName) (*autoscalingv1alpha1.FitProfile, error) {
	p := &autoscalingv1alpha1.FitProfile{}
	if err := k.Get(ctx, key, p); err != nil {
		return nil, err
	}
	return p, nil
}

func (k Kubernetes) FitProfiles(ctx context.Context, namespace string) ([]autoscalingv1alpha1.FitProfile, error) {
	var opts []client.ListOption
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	list := &autoscalingv1alpha1.FitProfileList{}
	if err := k.List(ctx, list, opts...); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// CheckStatus returns the refusal of the API server to update the status.
func (k Kubernetes) CheckStatus(ctx context.Context, t *autoscalingv1alpha1.Tailoring) error {
	if err := k.Status().Update(ctx, t.DeepCopy(), client.DryRunAll); apierrors.IsInvalid(err) {
		return err
	}
	return nil
}

func (k Kubernetes) SaveStatus(ctx context.Context, t *autoscalingv1alpha1.Tailoring) error {
	return k.Status().Update(ctx, t)
}

func (k Kubernetes) Unchanged(ctx context.Context, read *autoscalingv1alpha1.Tailoring) (bool, error) {
	current, err := k.readLive(ctx, read)
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return current.UID == read.UID && current.ResourceVersion == read.ResourceVersion, nil
}

func (k Kubernetes) readLive(ctx context.Context, t *autoscalingv1alpha1.Tailoring) (*autoscalingv1alpha1.Tailoring, error) {
	var reader client.Reader = k.Client
	if k.Live != nil {
		reader = k.Live
	}
	current := &autoscalingv1alpha1.Tailoring{}
	return current, reader.Get(ctx, client.ObjectKeyFromObject(t), current)
}

func (k Kubernetes) SaveAnalysis(ctx context.Context, t, read *autoscalingv1alpha1.Tailoring) error {
	err := k.Status().Update(ctx, t)
	if !apierrors.IsConflict(err) {
		return err
	}
	current, getErr := k.readLive(ctx, t)
	if getErr != nil || current.UID != read.UID || !equality.Semantic.DeepEqual(current.Status, read.Status) {
		return err
	}
	current.Status = t.Status
	if err := k.Status().Update(ctx, current); err != nil {
		return err
	}
	*t = *current
	return nil
}

func (k Kubernetes) UpdateStatus(ctx context.Context, key types.NamespacedName, change func(*autoscalingv1alpha1.Tailoring)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := k.Tailoring(ctx, key)
		if err != nil {
			return err
		}
		change(current)
		return k.Status().Update(ctx, current)
	})
}

// UpdatePullRequest sends only what changed, because the permission of the
// caller may be limited to patches. The patch fails and is retried when the
// Tailoring changed since it was read: conditions are replaced as a whole list,
// so a stale patch would undo those of a concurrent analysis.
func (k Kubernetes) UpdatePullRequest(
	ctx context.Context,
	checked *autoscalingv1alpha1.Tailoring,
	change func(*autoscalingv1alpha1.TailoringStatus),
) error {
	want := checked.Status.DeepCopy()
	change(want)
	if equality.Semantic.DeepEqual(want, &checked.Status) {
		return nil
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := k.readLive(ctx, checked)
		if err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != checked.UID || current.Status.PRNumber != checked.Status.PRNumber ||
			current.Status.PRUrl != checked.Status.PRUrl {
			return nil
		}
		base := current.DeepCopy()
		change(&current.Status)
		if equality.Semantic.DeepEqual(&current.Status, &base.Status) {
			return nil
		}
		err = k.Status().Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
}
