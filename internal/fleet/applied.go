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

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/snapshot"
)

// Applied is what the agents of some clusters have applied, by the name of the cluster and then
// by the namespace.
type Applied map[string]map[string]*autoscalingv1alpha1.AppliedResources

var appliedKind = schema.GroupKind{Group: autoscalingv1alpha1.GroupVersion.Group, Kind: "AppliedResources"}

// AppliedIn returns what the agents at places have applied, as they reported it last. An agent
// that isn't allowed to apply changes any more doesn't read it, but new pods can still get the values.
func AppliedIn(ctx context.Context, db *database.DB, places []clusters.Place) (Applied, error) {
	out := Applied{}
	for _, p := range places {
		objects, err := snapshot.Open(ctx, db, p.ID)
		if errors.Is(err, snapshot.ErrNoSnapshot) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var list autoscalingv1alpha1.AppliedResourcesList
		if err := objects.Kept(appliedKind).List(ctx, &list); err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			return nil, err
		}
		out[p.Name] = make(map[string]*autoscalingv1alpha1.AppliedResources, len(list.Items))
		for i := range list.Items {
			if list.Items[i].Name == autoscalingv1alpha1.AppliedResourcesName {
				out[p.Name][list.Items[i].Namespace] = &list.Items[i]
			}
		}
	}
	return out, nil
}

// Change returns what the agent says about the last change of a workload, if that is change.
func (a Applied) Change(cluster, namespace, kind, name, change string) *autoscalingv1alpha1.AppliedWorkload {
	return report{AppliedResources: a[cluster][namespace]}.of(kind, name, change)
}

// PlaceNamed returns that of a cluster, or nil.
func PlaceNamed(places []clusters.Place, cluster string) *clusters.Place {
	if i := slices.IndexFunc(places, func(p clusters.Place) bool { return p.Name == cluster }); i >= 0 {
		return &places[i]
	}
	return nil
}
