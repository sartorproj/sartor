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
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.WindowSignalReader = (*Client)(nil)

const (
	sigP95CPU      = "longer_p95_cpu"
	sigP99CPU      = "longer_p99_cpu"
	sigP95Memory   = "longer_p95_memory"
	sigP99Memory   = "longer_p99_memory"
	sigLongerStart = "longer_oldest_sample"
	sigLastRollout = "last_rollout"
	sigOldestPod   = "oldest_pod"
	sigPods        = "pods"
	sigShortLived  = "short_lived_pods"
)

// longerStep is the step at which the usage over longer is sampled. It gives
// about as many points as the analysis window has at five minutes. The backend
// still reads all raw samples of longer, so the query costs more than the ones
// for the window.
func longerStep(window, longer time.Duration) time.Duration {
	n := math.Ceil(longer.Seconds() / window.Seconds())
	return min(time.Duration(n)*5*time.Minute, time.Hour)
}

// longerUsageQuery returns the percentiles of the busiest pod over longer,
// reduced like those of the analysis window.
func longerUsageQuery(sel podSelector, window, longer time.Duration) string {
	cpu, mem := containerUsageExprs(sel)
	subquery := fmt.Sprintf("[%s:%s]", formatDuration(longer), formatDuration(longerStep(window, longer)))
	quantile := func(q, expr, signal string) string {
		return tag(fmt.Sprintf(`quantile_over_time(%s, (%s)%s)`, q, expr, subquery), signalLabel, signal)
	}
	return strings.Join([]string{
		quantile("0.95", cpu, sigP95CPU),
		quantile("0.99", cpu, sigP99CPU),
		quantile("0.95", mem, sigP95Memory),
		quantile("0.99", mem, sigP99Memory),
		tag(fmt.Sprintf(`min_over_time((%s * 0 + time())%s)`, mem, subquery), signalLabel, sigLongerStart),
	}, " or ")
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
		out.Longer, usageErr = c.longerUsage(ctx, longerUsageQuery(sel, window, longer), at)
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

func (c *Client) longerUsage(ctx context.Context, query string, at time.Time) (map[string]metrics.LongerUsage, error) {
	vector, err := c.instantVector(ctx, query, at)
	if err != nil {
		return nil, fmt.Errorf("failed to query the usage over the longer period: %w", err)
	}
	out := map[string]metrics.LongerUsage{}
	for _, s := range vector {
		name := string(s.Metric["container"])
		v, ok := signalValue(float64(s.Value))
		if name == "" || !ok {
			continue
		}
		u := out[name]
		u.ContainerName = name
		switch string(s.Metric[signalLabel]) {
		case sigP95CPU:
			u.P95CPU = resource.NewMilliQuantity(int64(v*1000), resource.DecimalSI)
		case sigP99CPU:
			u.P99CPU = resource.NewMilliQuantity(int64(v*1000), resource.DecimalSI)
		case sigP95Memory:
			u.P95Memory = resource.NewQuantity(int64(v), resource.BinarySI)
		case sigP99Memory:
			u.P99Memory = resource.NewQuantity(int64(v), resource.BinarySI)
		case sigLongerStart:
			u.OldestSample = sampleTime(v)
		default:
			continue
		}
		out[name] = u
	}
	return out, nil
}

// sampleTime converts a sample that holds a Unix time; nil when it can't be one.
func sampleTime(v float64) *time.Time {
	if v > math.MaxInt32*2 {
		return nil
	}
	t := time.Unix(int64(v), 0).UTC()
	return &t
}
