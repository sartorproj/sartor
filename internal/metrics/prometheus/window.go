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
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.WindowSignalReader = (*Client)(nil)

const (
	sigLastRollout = "last_rollout"
	sigOldestPod   = "oldest_pod"
	sigPods        = "pods"
	sigShortLived  = "short_lived_pods"
)

// longerStep is the step at which the usage over longer is sampled. It gives
// about as many points as the analysis window has at five minutes, and stays
// below the 11000 points per series that Prometheus returns at most.
func longerStep(window, longer time.Duration) time.Duration {
	n := math.Ceil(longer.Seconds() / window.Seconds())
	return min(time.Duration(n)*5*time.Minute, time.Hour)
}

// longerRange returns the points at which the subquery [longer:step] is
// evaluated at the given time: the multiples of step since the Unix epoch.
func longerRange(at time.Time, longer, step time.Duration) promv1.Range {
	align := func(t time.Time) time.Time {
		return time.UnixMilli(t.UnixMilli() / step.Milliseconds() * step.Milliseconds())
	}
	return promv1.Range{Start: align(at.Add(-longer)).Add(step), End: align(at), Step: step}
}

// podHistoryQuery returns when the running version and the oldest pod were
// created, how many pods existed during window, and how many of those that
// are gone never reached metrics.ShortPodLifetime.
func podHistoryQuery(sel podSelector, window time.Duration) string {
	created := fmt.Sprintf(`max by (namespace, pod) (kube_pod_created{%s})`, sel.matchers())
	now := sel.scope(created)
	oldestAge := fmt.Sprintf(`max_over_time((%s)[%s:5m])`, sel.scope("time() - "+created), formatDuration(window))
	parts := []string{
		tag(fmt.Sprintf(`min(%s)`, now), signalLabel, sigOldestPod),
		tag(fmt.Sprintf(`count(%s)`, oldestAge), signalLabel, sigPods),
		tag(fmt.Sprintf(`count((%s < %d) unless on (namespace, pod) (%s))`, oldestAge, int(metrics.ShortPodLifetime.Seconds()), now), signalLabel, sigShortLived),
	}
	if sel.workload.Kind == KindDeployment {
		scope := sel.scopeMatchers()
		parts = append(parts, tag(fmt.Sprintf(
			`max(kube_replicaset_created{%s} * on (namespace, replicaset) group_left() `+
				`max by (namespace, replicaset) (kube_replicaset_owner{%s, owner_kind="Deployment", owner_name=%s}))`,
			scope, scope, promString(sel.workload.Name)), signalLabel, sigLastRollout))
	}
	return strings.Join(parts, " or ")
}

// GetWindowSignals implements metrics.WindowSignalReader.
func (c *Client) GetWindowSignals(ctx context.Context, namespace string, workload Workload, window, longer time.Duration) (*metrics.WindowSignals, error) {
	if window <= 0 || (longer != 0 && longer <= window) {
		return nil, fmt.Errorf("window must be positive and shorter than the longer period")
	}
	sel, err := c.newSelector(ctx, namespace, workload)
	if err != nil {
		return nil, err
	}
	at := time.Now()
	out := &metrics.WindowSignals{}
	var usageErr error
	if longer > 0 {
		out.Longer, usageErr = c.longerUsage(ctx, sel, window, longer, at)
	}

	vector, err := c.instantVector(ctx, podHistoryQuery(sel, window), at)
	if err != nil {
		return out, errors.Join(usageErr, fmt.Errorf("failed to query the pod history: %w", err))
	}
	for _, s := range vector {
		v, ok := signalValue(float64(s.Value))
		if !ok {
			continue
		}
		switch string(s.Metric[signalLabel]) {
		case sigLastRollout:
			out.LastRollout = sampleTime(v)
		case sigOldestPod:
			out.OldestPod = sampleTime(v)
		case sigPods:
			out.Pods = replicaCount(v)
		case sigShortLived:
			out.ShortLivedPods = replicaCount(v)
		}
	}
	// count() of nothing has no result.
	if out.Pods != nil && out.ShortLivedPods == nil {
		out.ShortLivedPods = new(int32)
	}
	return out, usageErr
}

// longerUsage returns the percentiles of the busiest pod over longer, reduced
// like those of the analysis window. They are calculated here because one
// range query for each resource replaces a subquery for each percentile, and
// the backend reads all raw samples for every subquery. The result has one
// series per container, however many pods the workload has.
func (c *Client) longerUsage(ctx context.Context, sel podSelector, window, longer time.Duration, at time.Time) (map[string]metrics.LongerUsage, error) {
	r := longerRange(at, longer, longerStep(window, longer))
	cpu, mem := containerUsageExprs(sel)
	out := map[string]metrics.LongerUsage{}
	for _, q := range []struct {
		query string
		set   func(u *metrics.LongerUsage, points []model.SamplePair, p95, p99 *float64)
	}{
		{cpu, func(u *metrics.LongerUsage, _ []model.SamplePair, p95, p99 *float64) {
			u.P95CPU, u.P99CPU = cpuQuantity(p95), cpuQuantity(p99)
		}},
		{mem, func(u *metrics.LongerUsage, points []model.SamplePair, p95, p99 *float64) {
			u.P95Memory, u.P99Memory = memoryQuantity(p95), memoryQuantity(p99)
			u.OldestSample = ptr.To(points[0].Timestamp.Time().UTC())
		}},
	} {
		matrix, err := c.rangeMatrix(ctx, q.query, r)
		if err != nil {
			return nil, fmt.Errorf("failed to query the usage over the longer period: %w", err)
		}
		for _, series := range matrix {
			name := string(series.Metric["container"])
			if name == "" || len(series.Values) == 0 {
				continue
			}
			values := make([]float64, len(series.Values))
			for i, s := range series.Values {
				values[i] = float64(s.Value)
			}
			slices.Sort(values)
			p95, p99 := sortedQuantile(0.95, values), sortedQuantile(0.99, values)
			if p95 == nil && p99 == nil {
				continue
			}
			u := out[name]
			u.ContainerName = name
			q.set(&u, series.Values, p95, p99)
			out[name] = u
		}
	}
	return out, nil
}

// sortedQuantile interpolates like quantile_over_time does; nil when the
// result is no usage.
func sortedQuantile(q float64, sorted []float64) *float64 {
	rank := q * float64(len(sorted)-1)
	lower := int(rank)
	upper := min(lower+1, len(sorted)-1)
	weight := rank - float64(lower)
	if v, ok := signalValue(sorted[lower]*(1-weight) + sorted[upper]*weight); ok {
		return &v
	}
	return nil
}

func cpuQuantity(cores *float64) *resource.Quantity {
	if cores == nil {
		return nil
	}
	return resource.NewMilliQuantity(int64(*cores*1000), resource.DecimalSI)
}

func memoryQuantity(bytes *float64) *resource.Quantity {
	if bytes == nil {
		return nil
	}
	return resource.NewQuantity(int64(*bytes), resource.BinarySI)
}

// sampleTime converts a sample that holds a Unix time; nil when it can't be one.
func sampleTime(v float64) *time.Time {
	if v > math.MaxInt32*2 {
		return nil
	}
	t := time.Unix(int64(v), 0).UTC()
	return &t
}
