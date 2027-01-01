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

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/metrics"
)

// View is what is known about the clusters.
type View struct {
	// Places are those with an agent.
	Places []clusters.Place
	// OwnHere is true when the Tailorings of the cluster the server runs in are
	// analyzed here, and not by a controller.
	OwnHere bool
}

// Place returns the cluster with a name. Without an agent, everything about its
// workloads is in the central metrics.
func (v View) Place(name string) (place clusters.Place, agent bool) {
	if i := slices.IndexFunc(v.Places, func(p clusters.Place) bool { return p.Name == name }); i >= 0 {
		return v.Places[i], true
	}
	return clusters.Place{Name: name, Label: name, Source: clusters.MetricsCentral}, false
}

// View returns the clusters, as they were last known while the database is away.
func (f *Fleet) View(ctx context.Context) (View, error) {
	_, _, own, err := f.known(ctx)
	if err != nil {
		return View{}, err
	}
	places, err := f.Clusters.Places(ctx)
	if err == nil {
		f.places.Store(&places)
	} else if last := f.places.Load(); last != nil && errors.Is(err, database.ErrUnavailable) {
		places, err = *last, nil
	}
	return View{Places: places, OwnHere: own != 0}, err
}

// Metrics returns where somebody who is waiting gets the usage of the workloads in
// a cluster from, and the value of the cluster label there. An error is a
// *SourceError when the configuration doesn't allow it.
func (f *Fleet) Metrics(ctx context.Context, atelier *autoscalingv1alpha1.Atelier, v View, cluster string) (metrics.Source, string, error) {
	place, agent := v.Place(cluster)
	return f.metricsOf(ctx, atelier, place, !agent, nil)
}

// BackgroundMetrics is like Metrics for work that nobody waits for. It leaves room for
// other queries of the agent.
func (f *Fleet) BackgroundMetrics(ctx context.Context, atelier *autoscalingv1alpha1.Atelier, v View, cluster string) (metrics.Source, string, error) {
	place, agent := v.Place(cluster)
	return f.metricsOf(ctx, atelier, place, !agent, &interruption{})
}
