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
	"math"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.SafetySignalReader = (*Client)(nil)

var errWindow = errors.New("window must be positive")

// GetScalingSignals implements metrics.Source.
func (c *Client) GetScalingSignals(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) (*metrics.ScalingSignals, error) {
	if window <= 0 {
		return nil, errWindow
	}
	p, err := c.target(namespace, w, "")
	if err != nil {
		return nil, err
	}
	p.setGrid(analysisGrid(c.now(), window))
	usage, err := run[struct {
		Container   string `json:"container"`
		CPUP50      number `json:"cpu_p50"`
		CPUMax      number `json:"cpu_max"`
		CPUTotalP50 number `json:"cpu_total_p50"`
		MemP50      number `json:"mem_p50"`
		MemMax      number `json:"mem_max"`
		MemTotalP50 number `json:"mem_total_p50"`
	}](ctx, c, queryScalingSignals, p)
	if err != nil {
		return nil, err
	}
	replicasQuery := queryReplicaHistory
	if !w.ReportsReplicas() {
		replicasQuery = queryPodCounts
	}
	replicas, err := run[struct {
		Min    number `json:"min_replicas"`
		Median number `json:"median_replicas"`
		Max    number `json:"max_replicas"`
	}](ctx, c, replicasQuery, p)
	if err != nil {
		return nil, err
	}
	out := &metrics.ScalingSignals{Containers: make(map[string]metrics.UsageSignals, len(usage))}
	for _, r := range usage {
		if r.Container == "" {
			continue
		}
		out.Containers[r.Container] = metrics.UsageSignals{
			CPU:    metrics.UsageStats{P50: r.CPUP50.ptr(), Max: r.CPUMax.ptr(), TotalMedian: r.CPUTotalP50.ptr()},
			Memory: metrics.UsageStats{P50: r.MemP50.ptr(), Max: r.MemMax.ptr(), TotalMedian: r.MemTotalP50.ptr()},
		}
	}
	if len(replicas) > 0 {
		r := replicas[0]
		out.Replicas = metrics.ReplicaHistory{Min: r.Min.ptr(), Median: r.Median.ptr(), Max: r.Max.ptr()}
	}
	return out, nil
}

// GetSafetySignals implements metrics.SafetySignalReader. It runs two queries:
// throttling is measured on the grid of the percentiles, but restarts are
// counted sample by sample.
func (c *Client) GetSafetySignals(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) (map[string]metrics.SafetySignals, error) {
	out, _, err := c.safetySignals(ctx, namespace, w, window)
	return out, err
}

// safetySignals also returns the rows with the OOM kills.
func (c *Client) safetySignals(
	ctx context.Context, namespace string, w metrics.Workload, window time.Duration,
) (map[string]metrics.SafetySignals, []restartsRow, error) {
	if window <= 0 {
		return nil, nil, errWindow
	}
	p, err := c.target(namespace, w, "")
	if err != nil {
		return nil, nil, err
	}
	p.setGrid(analysisGrid(c.now(), window))
	throttling, err := run[throttlingRow](ctx, c, queryThrottling, p)
	if err != nil {
		return nil, nil, err
	}
	// Every sample counts when the lookback is as long as the step.
	p.setGrid(newGrid(c.now(), window, lookback))
	restarts, err := run[restartsRow](ctx, c, queryRestarts, p)
	if err != nil {
		return nil, nil, err
	}

	out := map[string]metrics.SafetySignals{}
	for _, r := range throttling {
		if r.Container != "" {
			s := out[r.Container]
			r.addTo(&s)
			out[r.Container] = s
		}
	}
	for _, r := range restarts {
		if r.Container != "" {
			s := out[r.Container]
			r.addTo(&s)
			out[r.Container] = s
		}
	}
	return out, restarts, nil
}

type throttlingRow struct {
	Container        string `json:"container"`
	ThrottledPercent number `json:"throttled_percent"`
	Coverage         number `json:"coverage"`
	CPULimit         number `json:"cpu_limit"`
	OldestSample     number `json:"oldest_sample"`
	Requested        number `json:"requested"`
}

// minThrottlingCoverage is the share of the usage under a CPU limit that the
// throttling counters must cover to rule throttling out. Without the rest, the
// throttled share is off by at most 10 percentage points.
const minThrottlingCoverage = 0.9

func (r throttlingRow) addTo(s *metrics.SafetySignals) {
	s.ThrottledPercent, s.CPULimit, s.OldestSample = r.ThrottledPercent.ptr(), r.CPULimit.ptr(), unixTime(r.OldestSample)
	if p := s.ThrottledPercent; p != nil {
		*p = min(*p, 100)
		// Counters that miss a part of the window can still prove throttling.
		if (!r.Coverage.valid || r.Coverage.value < minThrottlingCoverage) && math.Round(*p) < metrics.ThrottledPercent {
			s.ThrottledPercent = nil
		}
	}
	// Requests and limits are reported by the same source. Throttled periods
	// contradict it.
	if r.Requested.value > 0 && r.ThrottledPercent.value == 0 && s.CPULimit == nil {
		s.ThrottledPercent, s.NoCPULimit = new(float64), true
	}
}

type restartsRow struct {
	Container    string `json:"container"`
	Restarts     number `json:"restarts"`
	OOMKills     number `json:"oom_kills"`
	OOMEvents    number `json:"oom_events"`
	LastOOM      number `json:"last_oom"`
	OOMMemory    number `json:"oom_memory"`
	Terminations number `json:"terminations"`
}

func (r restartsRow) addTo(s *metrics.SafetySignals) {
	s.Restarts, s.LastOOMKill, s.OOMKillMemory = r.Restarts.count(), unixTime(r.LastOOM), r.OOMMemory.ptr()
	// Restarts without any termination reason mean that the reason is not
	// collected, not that there was no OOM kill.
	if r.OOMEvents.valid || (r.Restarts.valid && (r.Restarts.value == 0 || r.Terminations.value > 0)) {
		s.OOMKills = number{value: max(r.OOMKills.value, r.OOMEvents.value), valid: true}.count()
	}
}

func unixTime(n number) *time.Time {
	if !n.valid || n.value <= 0 || n.value > math.MaxUint32 {
		return nil
	}
	t := time.Unix(int64(n.value), 0).UTC()
	return &t
}
