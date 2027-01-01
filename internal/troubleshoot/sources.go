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
	"errors"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// Sources is where a server has everything besides the database.
type Sources struct {
	Service *service.Service
	// Fleet is nil unless clusters with an agent are analyzed here.
	Fleet   *fleet.Fleet
	Cluster string
}

// Options sets those of o that come from s.
func (s Sources) Options(o Options) Options {
	o.Cluster, o.Tailorings, o.Atelier, o.Metrics = s.Cluster, s.tailorings, s.atelier, s.metrics
	if s.Fleet != nil {
		o.Clusters, o.Connected = s.Fleet.Clusters, s.Fleet.Queryable
	}
	return o
}

func (s Sources) tailorings(ctx context.Context) (items []autoscalingv1alpha1.Tailoring, err error) {
	if s.Fleet != nil {
		items, err = s.Fleet.Tailorings(ctx, access.Everything())
	} else if items, err = s.Service.Store.Tailorings(ctx, store.Filter{}); err == nil {
		for i, t := range items {
			items[i] = store.InCluster(t, s.Cluster)
		}
	}
	if err != nil {
		return nil, err
	}
	service.ForgetOtherTargets(items)
	return items, nil
}

func (s Sources) atelier(ctx context.Context) (*autoscalingv1alpha1.Atelier, error) {
	atelier, err := s.Service.Atelier(ctx)
	var none *service.NotFoundError
	if errors.As(err, &none) {
		return nil, nil
	}
	return atelier, err
}

// metrics returns the same source that the analysis of a workload uses.
func (s Sources) metrics(ctx context.Context, cluster string, t *autoscalingv1alpha1.Tailoring) (metrics.Source, string, error) {
	atelier, err := s.atelier(ctx)
	if err != nil || atelier == nil {
		return nil, "", err
	}
	if s.Fleet != nil {
		view, err := s.Fleet.View(ctx)
		if err != nil {
			return nil, "", err
		}
		if view.OwnHere || t == nil || store.WithoutTailoring(t) || store.ClusterOf(t) != s.Cluster {
			return s.Fleet.BackgroundMetrics(ctx, atelier, view, cluster)
		}
	}
	// A controller analyzes it, and the metrics know the cluster by the name in the
	// Tailoring as it was written: t always has one. Without a Tailoring they are only
	// about the cluster of the server.
	label := ""
	if t != nil {
		written, err := s.Service.Tailoring(ctx, t.Namespace, t.Name)
		if err != nil {
			return nil, "", err
		}
		label = written.Spec.Target.Cluster
	} else if cluster != s.Cluster {
		label = cluster
	}
	src, err := s.Service.MetricsSourceFor(ctx, label)
	return src, label, err
}
