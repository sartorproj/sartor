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

package prometheus

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.FleetReader = (*Client)(nil)

const (
	// maxFleetSelectorBytes bounds the pod selectors of one query. The whole
	// query has to stay below 16 KiB, VictoriaMetrics' default
	// -search.maxQueryLen.
	maxFleetSelectorBytes = 14000
	// fleetSelectorOverhead is the longest metric name, pod name suffix and
	// fixed matchers around the names of one selector.
	fleetSelectorOverhead = 200
	// fleetMemoryResolution is how often the total memory is read to average
	// it over a step.
	fleetMemoryResolution = 5 * time.Minute
)

// GetFleetSeries implements metrics.FleetReader.
//
// Requests and limits come from kube-state-metrics and count only pending and
// running pods, because kube-state-metrics keeps reporting those of finished
// ones. Every series is reduced to one value per container before summing, so
// several kube-state-metrics or Prometheus replicas count once.
//
// Many workloads are read in several queries, one after the other.
func (c *Client) GetFleetSeries(ctx context.Context, q metrics.FleetQuery) (*metrics.FleetSeries, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	scopes, err := fleetScopes(q, c.config.ClusterLabel)
	if err != nil {
		return nil, err
	}

	out := &metrics.FleetSeries{Timestamps: q.Steps()}
	timeRange := promv1.Range{Start: q.Start, End: q.End, Step: q.Step}
	for _, r := range []struct {
		name string
		into *metrics.FleetResource
	}{{ResourceTypeCPU, &out.CPU}, {ResourceTypeMemory, &out.Memory}} {
		for _, s := range []struct {
			name  string
			into  *[]*float64
			query func(fleetScope) string
		}{
			{metrics.FleetRequested, &r.into.Requested, func(s fleetScope) string {
				return s.requestsQuery("kube_pod_container_resource_requests", r.name)
			}},
			{metrics.FleetLimits, &r.into.Limits, func(s fleetScope) string {
				return s.requestsQuery("kube_pod_container_resource_limits", r.name)
			}},
			{metrics.FleetUsage, &r.into.Usage, func(s fleetScope) string { return s.usageQuery(r.name, q.Step) }},
		} {
			if q.RequestedOnly && s.name != metrics.FleetRequested {
				continue
			}
			totals, err := c.fleetTotals(ctx, scopes, s.query, timeRange)
			if err != nil {
				out.Errors = append(out.Errors, metrics.FleetSeriesError{Resource: r.name, Series: s.name, Err: err})
			}
			*s.into = fleetValues(out.Timestamps, totals)
		}
		if !q.CountWithoutLimit || q.RequestedOnly {
			continue
		}
		atEnd := promv1.Range{Start: q.End, End: q.End, Step: q.Step}
		totals, err := c.fleetTotals(ctx, scopes, func(s fleetScope) string { return s.withoutLimitQuery(r.name) }, atEnd)
		if err != nil {
			out.Errors = append(out.Errors, metrics.FleetSeriesError{
				Resource: r.name, Series: metrics.FleetContainersWithoutLimit, Err: err,
			})
		} else if v, ok := totals[q.End.Unix()]; ok {
			n := int32(min(v, math.MaxInt32))
			r.into.ContainersWithoutLimit = &n
		}
	}
	return out, nil
}

// fleetTotals adds up the results of query for every scope. It returns
// nothing when one of them fails, because the rest is not the total.
func (c *Client) fleetTotals(
	ctx context.Context, scopes []fleetScope, query func(fleetScope) string, r promv1.Range,
) (map[int64]float64, error) {
	totals := map[int64]float64{}
	for _, s := range scopes {
		result, warnings, _, err := c.api.QueryRange(ctx, query(s), r)
		if err != nil {
			return nil, err
		}
		if len(warnings) > 0 {
			fmt.Printf("Prometheus query warnings: %v\n", warnings)
		}
		matrix, ok := result.(model.Matrix)
		if !ok {
			return nil, fmt.Errorf("unexpected result type: %T", result)
		}
		for _, series := range matrix {
			for _, sample := range series.Values {
				if v := float64(sample.Value); !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
					totals[sample.Timestamp.Unix()] += v
				}
			}
		}
	}
	return totals, nil
}

func fleetValues(timestamps []int64, totals map[int64]float64) []*float64 {
	out := make([]*float64, len(timestamps))
	for i, ts := range timestamps {
		if v, ok := totals[ts]; ok {
			out[i] = &v
		}
	}
	return out
}

// fleetScope selects the pods of one fleet query.
type fleetScope struct {
	clusterLabel string
	// clusters and namespaces are enough to select a superset of the pods.
	clusters, namespaces []string
	// pods holds one list of matchers per namespace and set of containers;
	// empty means every pod of the namespaces.
	pods []string
}

// fleetScopes splits the pods selected by q into scopes that fit in a query.
func fleetScopes(q metrics.FleetQuery, clusterLabel string) ([]fleetScope, error) {
	if clusterLabel == "" && len(q.Clusters) > 0 {
		return nil, fmt.Errorf("clusters are given but the Atelier sets no prometheus.clusterLabel")
	}
	if clusterLabel != "" {
		// Checks the label itself; every pod has some cluster.
		if err := ValidateCluster(clusterLabel, "any"); err != nil {
			return nil, err
		}
	}
	if q.Workloads == nil {
		return []fleetScope{{clusterLabel: clusterLabel, clusters: q.Clusters, namespaces: q.Namespaces}}, nil
	}

	type target struct{ cluster, namespace, containers, kind, pods, name string }
	var targets []target
	for _, w := range q.Workloads {
		if err := ValidateCluster(clusterLabel, w.Cluster); err != nil {
			return nil, err
		}
		if _, err := PodNameRegex(w.Workload); err != nil {
			return nil, err
		}
		if len(q.Clusters) > 0 && !slices.Contains(q.Clusters, w.Cluster) ||
			len(q.Namespaces) > 0 && !slices.Contains(q.Namespaces, w.Namespace) {
			continue
		}
		for _, name := range w.Names() {
			targets = append(targets, target{w.Cluster, w.Namespace, anyOf(w.Containers), w.Kind, string(w.Pods), name})
		}
	}
	slices.SortFunc(targets, func(a, b target) int {
		return cmp.Or(
			strings.Compare(a.cluster, b.cluster), strings.Compare(a.namespace, b.namespace),
			strings.Compare(a.containers, b.containers), strings.Compare(a.kind, b.kind),
			strings.Compare(a.pods, b.pods), strings.Compare(a.name, b.name))
	})
	targets = slices.Compact(targets)

	var scopes []fleetScope
	scope, size := fleetScope{clusterLabel: clusterLabel}, 0
	for i := 0; i < len(targets); {
		// Take the workloads that share everything but their name, as far as
		// they fit.
		first, names := targets[i], []string{}
		group := first
		groupSize := 0
		for ; i < len(targets); i++ {
			group.name = targets[i].name
			if targets[i] != group || len(names) > 0 && size+groupSize+len(group.name) > maxFleetSelectorBytes {
				break
			}
			if len(names) == 0 {
				groupSize = len(fleetPodMatchers(clusterLabel, first.cluster, first.namespace, first.containers, "")) +
					3*(len(first.cluster)+len(first.namespace)) + fleetSelectorOverhead // both are repeated for the pod phase
			}
			names = append(names, group.name)
			groupSize += len(group.name) + 1
		}
		if size > 0 && size+groupSize > maxFleetSelectorBytes {
			scopes = append(scopes, scope)
			scope, size = fleetScope{clusterLabel: clusterLabel}, 0
		}
		podRegex, err := metrics.PodNamesRegex(first.kind, metrics.PodsBy(first.pods), names)
		if err != nil {
			return nil, err
		}
		scope.pods = append(scope.pods, fleetPodMatchers(clusterLabel, first.cluster, first.namespace, first.containers, podRegex))
		if clusterLabel != "" && !slices.Contains(scope.clusters, first.cluster) {
			scope.clusters = append(scope.clusters, first.cluster)
		}
		if !slices.Contains(scope.namespaces, first.namespace) {
			scope.namespaces = append(scope.namespaces, first.namespace)
		}
		size += groupSize
	}
	if len(scope.pods) > 0 {
		scopes = append(scopes, scope)
	}
	return scopes, nil
}

func fleetPodMatchers(clusterLabel, cluster, namespace, containers, podRegex string) string {
	parts := []string{"namespace=" + promString(namespace), "pod=~" + promString(podRegex)}
	if clusterLabel != "" {
		parts = append([]string{clusterLabel + "=" + promString(cluster)}, parts...)
	}
	if containers != "" {
		parts = append(parts, "container=~"+promString(containers))
	}
	return strings.Join(parts, ", ")
}

// anyOf returns a regular expression matching exactly the given values, in a
// stable order; empty for no values.
func anyOf(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = regexp.QuoteMeta(v)
	}
	slices.Sort(quoted)
	return strings.Join(slices.Compact(quoted), "|")
}

// labels returns labels, preceded by the cluster label if there is one.
func (s fleetScope) labels(labels ...string) string {
	if s.clusterLabel != "" {
		labels = append([]string{s.clusterLabel}, labels...)
	}
	return strings.Join(labels, ", ")
}

// aggregate applies op to expr, by cluster if there is a cluster label.
func (s fleetScope) aggregate(op, expr string) string {
	if s.clusterLabel == "" {
		return op + "(" + expr + ")"
	}
	return op + " by (" + s.clusterLabel + ") (" + expr + ")"
}

// perContainer reduces duplicate series to one value per container.
func (s fleetScope) perContainer(expr string) string {
	return "max by (" + s.labels("namespace", "pod", "container") + ") (" + expr + ")"
}

// namespaceSelector selects metric in every namespace of the scope.
func (s fleetScope) namespaceSelector(metric string, matchers ...string) string {
	if len(s.namespaces) > 0 {
		matchers = append([]string{"namespace=~" + promString(anyOf(s.namespaces))}, matchers...)
	}
	if len(s.clusters) > 0 {
		matchers = append([]string{s.clusterLabel + "=~" + promString(anyOf(s.clusters))}, matchers...)
	}
	return metric + "{" + strings.Join(matchers, ", ") + "}"
}

// podSelector selects metric for the containers of the scope; wrap is applied
// to each selector.
func (s fleetScope) podSelector(metric string, wrap func(string) string, matchers ...string) string {
	if len(s.pods) == 0 {
		return wrap(s.namespaceSelector(metric, matchers...))
	}
	selectors := make([]string, len(s.pods))
	for i, pods := range s.pods {
		selectors[i] = wrap(metric + "{" + strings.Join(append([]string{pods}, matchers...), ", ") + "}")
	}
	return strings.Join(selectors, " or ")
}

// inActivePods keeps the containers of pending and running pods.
func (s fleetScope) inActivePods(expr string) string {
	pod := s.labels("namespace", "pod")
	return expr + " * on (" + pod + ") group_left() max by (" + pod + ") (" +
		s.namespaceSelector("kube_pod_status_phase", `phase=~"Pending|Running"`) + " == 1)"
}

func unwrapped(selector string) string { return selector }

// requestsQuery totals a kube-state-metrics request or limit metric.
func (s fleetScope) requestsQuery(metric, resourceType string) string {
	perContainer := s.perContainer(s.podSelector(metric, unwrapped, "resource="+promString(resourceType)))
	return s.aggregate("sum", s.inActivePods(perContainer))
}

// usageQuery totals the usage, averaged over step.
//
// Memory is totaled first and then averaged. Averaging each container first
// would count one that ran for a minute as if it had run the whole step,
// which adds up with CronJobs and rollouts. rate already accounts for that.
func (s fleetScope) usageQuery(resourceType string, step time.Duration) string {
	notPause := []string{`container!=""`, `container!="POD"`}
	if resourceType == ResourceTypeCPU {
		return s.aggregate("sum", s.perContainer(s.podSelector("container_cpu_usage_seconds_total", func(selector string) string {
			return "rate(" + selector + "[" + formatDuration(step) + "])"
		}, notPause...)))
	}
	total := s.aggregate("sum", s.perContainer(s.podSelector("container_memory_working_set_bytes", unwrapped, notPause...)))
	return fmt.Sprintf("avg_over_time((%s)[%s:%s])", total, formatDuration(step), formatDuration(min(step, fleetMemoryResolution)))
}

// withoutLimitQuery counts the containers without a limit; zero when all have
// one, and no result when kube-state-metrics reports no containers.
func (s fleetScope) withoutLimitQuery(resourceType string) string {
	// Containers with a limit count 0. They come first, so only the others
	// are taken from the second operand, where every container counts 1.
	limited := s.perContainer(s.namespaceSelector("kube_pod_container_resource_limits", "resource="+promString(resourceType))) + " * 0"
	containers := s.perContainer(s.podSelector("kube_pod_container_info", unwrapped))
	return s.aggregate("sum", s.inActivePods("("+limited+" or "+containers+")")) +
		" and " + s.aggregate("count", s.namespaceSelector("kube_pod_container_info"))
}
