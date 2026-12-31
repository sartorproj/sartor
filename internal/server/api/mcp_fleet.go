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

package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/scan"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// serviceFor returns the Service with the Tailorings of all clusters, but only those
// for whose workloads the caller may do this. Without server mode there is one cluster.
func (h *Handler) serviceFor(action auth.Action) *service.Service {
	if h.fleet == nil {
		return h.service
	}
	s := *h.service
	s.Store = h.fleet.AllStore(func(ctx context.Context, t *autoscalingv1alpha1.Tailoring) bool {
		return auth.CallerOf(ctx).May(action, auth.Object{Cluster: t.Spec.Target.Cluster, Namespace: t.TargetNamespace()})
	})
	return &s
}

// withoutCluster removes the argument cluster where there is only one.
func (h *Handler) withoutCluster(s *jsonschema.Schema) {
	if h.fleet == nil {
		delete(s.Properties, paramCluster)
		s.PropertyOrder = slices.DeleteFunc(s.PropertyOrder, func(name string) bool { return name == paramCluster })
		if len(s.Properties) == 0 {
			s.Properties = nil
		}
	}
}

// fleetReasons are why a recommendation can't be applied in server mode only.
func (h *Handler) fleetReasons() string {
	if h.fleet == nil {
		return ""
	}
	return ", optedOut, guardrailConflict, namespaceUnknown, superseded, controllerPullRequest"
}

func (h *Handler) tailoring(ctx context.Context, in getTailoringInput) (*autoscalingv1alpha1.Tailoring, error) {
	if h.fleet == nil {
		return h.service.Tailoring(ctx, in.Namespace, in.Name)
	}
	items, err := h.serviceFor(auth.Read).Tailorings(ctx, in.Namespace)
	if err != nil {
		return nil, err
	}
	items = slices.DeleteFunc(items, func(t autoscalingv1alpha1.Tailoring) bool {
		return t.Name != in.Name || in.Cluster != "" && store.ClusterOf(&t) != in.Cluster
	})
	switch len(items) {
	case 0:
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: autoscalingv1alpha1.GroupVersion.Group, Resource: "tailorings"}, in.Name)
	case 1:
		return &items[0], nil
	}
	names := make([]string, len(items))
	for i := range items {
		names[i] = store.ClusterOf(&items[i])
	}
	return nil, fmt.Errorf("several clusters have one: set cluster to one of %s", strings.Join(names, ", "))
}

// scalingForecast returns what is known about the forecast of the cpu load, or nil.
func (h *Handler) scalingForecast(ctx context.Context, t *autoscalingv1alpha1.Tailoring) (*forecast.Report, error) {
	if h.fleet == nil {
		return nil, nil
	}
	w := t.TargetIdentity()
	w.Cluster = cmp.Or(w.Cluster, store.ClusterOf(t))
	reports, err := h.fleet.Forecasts(ctx, []policies.Workload{w})
	report, ok := reports[w]
	switch {
	case errors.Is(err, database.ErrUnavailable):
		return nil, nil
	case err != nil || !ok:
		return nil, err
	}
	if report.Replay != nil {
		var prices service.SavingsPricing
		h.service.AddDefaultPrices(ctx, &prices)
		report.Replay.ExtraCost = service.ForecastCost(t, report.Replay, prices)
	}
	return &report, nil
}

// containerQuery is service.ContainerQuery for a workload in any cluster.
func (h *Handler) containerQuery(ctx context.Context, req service.ContainerRequest) (service.ContainerQuery, error) {
	if h.fleet == nil {
		return h.service.ContainerQuery(ctx, req, time.Hour)
	}
	cluster := cmp.Or(req.Cluster, h.fleet.Cluster)
	if !auth.CallerOf(ctx).May(auth.Read, auth.Object{Cluster: cluster, Namespace: req.Namespace}) {
		return service.ContainerQuery{}, fmt.Errorf("this API key can't be used for the cluster %q", cluster)
	}
	view, err := h.fleet.View(ctx)
	if err != nil {
		return service.ContainerQuery{}, err
	}
	atelier, err := h.service.Atelier(ctx)
	if err != nil {
		return service.ContainerQuery{}, noMetricsSource(err)
	}
	if cluster == h.fleet.Cluster && !view.OwnHere {
		// A controller analyzes it. If its metrics have no cluster label, they are
		// only about this cluster.
		if factory.ValidateCluster(atelier, "") == nil {
			req.Cluster = ""
		}
		return h.service.ContainerQuery(ctx, req, time.Hour)
	}
	req.Cluster = cluster
	q, err := h.serviceFor(auth.Read).ContainerQuery(ctx, req, time.Hour)
	if err != nil {
		return q, err
	}
	q.Source, q.Workload.Cluster, err = h.fleet.Metrics(ctx, atelier, view, cluster)
	return q, err
}

// noMetricsSource says what to do when there is no Atelier.
func noMetricsSource(err error) error {
	if nf := (*service.NotFoundError)(nil); errors.As(err, &nf) {
		return errors.New("no Atelier found: the metrics source is configured in the Atelier's spec.prometheus or spec.metricsSource")
	}
	return err
}

func (h *Handler) gpuReport(ctx context.Context, cluster string) (*scan.Report, error) {
	if h.fleet == nil {
		return h.service.DiscoveryReport()
	}
	if auth.CallerOf(ctx).Clusters != nil {
		return nil, errors.New("this needs an API key for all clusters, because the report has every cluster in the metrics")
	}
	own, err := h.service.DiscoveryReport()
	if cluster == "" || cluster == h.fleet.Cluster || errors.Is(err, service.ErrDiscoveryOff) {
		return own, err
	}
	scans, err := h.fleet.Discoveries(ctx)
	if err != nil {
		return nil, err
	}
	switch d := scans[cluster]; {
	case d.Report != nil:
		return d.Report, nil
	case d.Error != "":
		return nil, fmt.Errorf("the scan of the cluster %q failed: %s", cluster, d.Error)
	}
	return nil, fmt.Errorf("there is no finished scan of the cluster %q", cluster)
}
