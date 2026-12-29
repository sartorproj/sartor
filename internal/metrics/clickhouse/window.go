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
package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.WindowSignalReader = (*Client)(nil)

// longerStep is the step at which the usage over longer is sampled, the same as
// in the Prometheus client. It gives about as many points as the analysis of
// window has.
func longerStep(window, longer time.Duration) time.Duration {
	n := math.Ceil(longer.Seconds() / window.Seconds())
	return min(time.Duration(n)*analysisStep, time.Hour)
}

// longerGrid returns the steps after now-longer until now, the points the
// Prometheus client asks for.
func longerGrid(now time.Time, window, longer time.Duration) grid {
	step := longerStep(window, longer)
	start := newGrid(now.Add(-longer), 0, step).start
	return grid{start: start + int64(step/time.Second), end: newGrid(now, 0, step).end, step: step}
}

// GetWindowSignals implements metrics.WindowSignalReader.
func (c *Client) GetWindowSignals(ctx context.Context, namespace string, w metrics.Workload, window, longer time.Duration) (*metrics.WindowSignals, error) {
	if window <= 0 || (longer != 0 && longer <= window) {
		return nil, fmt.Errorf("window must be positive and shorter than the longer period")
	}
	p, err := c.target(namespace, w, "")
	if err != nil {
		return nil, err
	}
	now := c.now()
	out := &metrics.WindowSignals{}
	var usageErr error
	if longer > 0 {
		p.setGrid(longerGrid(now, window, longer))
		out.Longer, usageErr = c.longerUsage(ctx, p)
	}

	// With a step this short, every sample since start - lookback is read.
	p.setGrid(grid{start: now.Add(lookback - window).Unix(), end: now.Unix(), step: time.Second})
	p.setInt("shortLifetime", int64(metrics.ShortPodLifetime/time.Second))
	rows, err := run[struct {
		LastRollout number `json:"last_rollout"`
		OldestPod   number `json:"oldest_pod"`
		Pods        number `json:"pods"`
		ShortLived  number `json:"short_lived_pods"`
	}](ctx, c, queryPodHistory, p)
	if err != nil {
		return out, errors.Join(usageErr, err)
	}
	if len(rows) > 0 {
		r := rows[0]
		out.LastRollout, out.OldestPod = unixTime(r.LastRollout), unixTime(r.OldestPod)
		out.Pods, out.ShortLivedPods = r.Pods.count(), r.ShortLived.count()
	}
	return out, usageErr
}

func (c *Client) longerUsage(ctx context.Context, p params) (map[string]metrics.LongerUsage, error) {
	rows, err := run[usageRow](ctx, c, queryContainerUsage, p)
	if err != nil {
		return nil, fmt.Errorf("failed to query the usage over the longer period: %w", err)
	}
	out := make(map[string]metrics.LongerUsage, len(rows))
	for _, r := range rows {
		if r.Container != "" {
			out[r.Container] = metrics.LongerUsage{ContainerMetrics: r.metrics(), OldestSample: unixTime(r.OldestSample)}
		}
	}
	return out, nil
}
