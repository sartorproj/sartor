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
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/metrics"
)

const (
	// analysisStep is the resolution of the percentiles, as in the PromQL
	// subqueries.
	analysisStep = 5 * time.Minute
	// lookback is how far back a grid point looks for samples.
	lookback = metrics.UsageRateWindow
	// usageSeriesPoints is the approximate number of steps of a usage series.
	usageSeriesPoints = 200
	minSeriesStep     = 15 * time.Second
	// replicasLookback is how old the latest replica count may be.
	replicasLookback = 10 * time.Minute

	bytesPerMiB = 1024 * 1024
)

var _ metrics.Source = (*Client)(nil)

// grid is a range of points in time that are multiples of step.
type grid struct {
	start, end int64
	step       time.Duration
}

// newGrid returns the grid that covers window up to now.
func newGrid(now time.Time, window, step time.Duration) grid {
	stepSec := int64(step / time.Second)
	end := now.Unix() - now.Unix()%stepSec
	return grid{start: end - int64(window/step)*stepSec, end: end, step: step}
}

// analysisGrid returns the grid of the percentiles over window. Like a PromQL
// subquery it has no point at the start of the window.
func analysisGrid(now time.Time, window time.Duration) grid {
	return newGrid(now, max(window-analysisStep, 0), analysisStep)
}

// CheckConnection runs the container usage query over an empty time range.
// It fails like a real query on wrong credentials, missing tables or grants
// and broken overrides, but reads no data.
func (c *Client) CheckConnection(ctx context.Context) error {
	p := c.workloadParams("default", metrics.Workload{Kind: metrics.KindDeployment, Name: "connection-check"}, "")
	day := int64(24 * time.Hour / time.Second)
	p.setGrid(grid{start: day, end: day, step: analysisStep})
	if _, err := run[usageRow](ctx, c, queryContainerUsage, p); err != nil {
		return fmt.Errorf("failed to connect to ClickHouse: %w", err)
	}
	if c.remote != nil {
		return c.checkVersions(ctx)
	}
	return nil
}

// target validates the workload and returns its query parameters.
func (c *Client) target(namespace string, w metrics.Workload, container string) (params, error) {
	if err := metrics.ValidateQueryTarget(namespace, w, container); err != nil {
		return nil, err
	}
	if err := metrics.ValidateClusterAttribute(c.config.ClusterAttribute, w.Cluster); err != nil {
		return nil, err
	}
	podRegex, err := metrics.PodNameRegex(w)
	if err != nil {
		return nil, err
	}
	p := c.workloadParams(namespace, w, podRegex)
	p.setString("container", container)
	return p, nil
}

func (c *Client) workloadParams(namespace string, w metrics.Workload, podRegex string) params {
	p := params{}
	p.setString("namespace", namespace)
	p.setString("workload", w.Name)
	p.setStrings("workloads", w.Names())
	p.setString("podsBy", string(w.Pods))
	p.setBool("replicaSets", w.OwnsReplicaSets())
	p.setString("kind", w.Kind)
	p.setString("podRegex", podRegex)
	p.setString("clusterAttribute", c.config.ClusterAttribute)
	p.setString("cluster", w.Cluster)
	return p
}

func (p params) setGrid(g grid) {
	p.setInt("start", g.start)
	p.setInt("end", g.end)
	p.setInt("step", int64(g.step/time.Second))
	p.setInt("lookback", int64(lookback/time.Second))
}

// setInstant makes the query read the latest samples, at most lookback old.
func (p params) setInstant(now time.Time, lookback time.Duration) {
	p.setGrid(grid{start: now.Unix(), end: now.Unix(), step: time.Second})
	p.setInt("lookback", int64(lookback/time.Second))
}

type usageRow struct {
	Container string `json:"container"`
	CPUP95    number `json:"cpu_p95"`
	CPUP99    number `json:"cpu_p99"`
	MemP95    number `json:"mem_p95"`
	MemP99    number `json:"mem_p99"`

	OldestSample number `json:"oldest_sample"`
}

func (r usageRow) metrics() metrics.ContainerMetrics {
	return metrics.ContainerMetrics{
		ContainerName: r.Container,
		P95CPU:        coreQuantity(r.CPUP95), P99CPU: coreQuantity(r.CPUP99),
		P95Memory: byteQuantity(r.MemP95), P99Memory: byteQuantity(r.MemP99),
	}
}

// GetContainerMetrics implements metrics.Source.
func (c *Client) GetContainerMetrics(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) ([]metrics.ContainerMetrics, error) {
	p, err := c.target(namespace, w, "")
	if err != nil {
		return nil, err
	}
	p.setGrid(analysisGrid(c.now(), window))
	rows, err := run[usageRow](ctx, c, queryContainerUsage, p)
	if err != nil {
		return nil, err
	}
	out := make([]metrics.ContainerMetrics, 0, len(rows))
	for _, r := range rows {
		if r.Container != "" {
			out = append(out, r.metrics())
		}
	}
	return out, nil
}

func coreQuantity(n number) *resource.Quantity {
	if !n.valid {
		return nil
	}
	return resource.NewMilliQuantity(int64(n.value*1000), resource.DecimalSI)
}

func byteQuantity(n number) *resource.Quantity {
	if !n.valid {
		return nil
	}
	return resource.NewQuantity(int64(n.value), resource.BinarySI)
}

// GetPeakPodMemory implements metrics.Source.
func (c *Client) GetPeakPodMemory(
	ctx context.Context, namespace string, w metrics.Workload, window time.Duration, percentile int32,
) (map[string]*resource.Quantity, error) {
	if percentile < 50 || percentile > 100 {
		return nil, fmt.Errorf("invalid memory percentile %d: must be between 50 and 100", percentile)
	}
	p, err := c.target(namespace, w, "")
	if err != nil {
		return nil, err
	}
	p.setGrid(analysisGrid(c.now(), window))
	p.setFloat("quantile", float64(percentile)/100)
	rows, err := run[struct {
		Container string `json:"container"`
		Value     number `json:"value"`
	}](ctx, c, queryPeakPodMemory, p)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*resource.Quantity, len(rows))
	for _, r := range rows {
		if r.Container != "" && r.Value.valid {
			out[r.Container] = byteQuantity(r.Value)
		}
	}
	return out, nil
}

// GetContainerHistory implements metrics.Source.
func (c *Client) GetContainerHistory(
	ctx context.Context, namespace string, w metrics.Workload, window, step time.Duration,
) (map[string]metrics.ContainerHistory, error) {
	if step < time.Second || window <= 0 {
		return nil, fmt.Errorf("window must be positive and step at least 1s")
	}
	if window/step > metrics.MaxHistoryPoints {
		return nil, fmt.Errorf("step %s yields more than %d points over %s", step, metrics.MaxHistoryPoints, window)
	}
	p, err := c.target(namespace, w, "")
	if err != nil {
		return nil, err
	}
	p.setGrid(newGrid(c.now(), window, step.Truncate(time.Second)))
	rows, err := run[struct {
		Container string `json:"container"`
		TS        number `json:"ts"`
		CPU       number `json:"cpu"`
		Mem       number `json:"mem"`
	}](ctx, c, queryUsageHistory, p)
	if err != nil {
		return nil, err
	}
	out := map[string]metrics.ContainerHistory{}
	for _, r := range rows {
		if r.Container == "" || !r.TS.valid {
			continue
		}
		h, ts := out[r.Container], int64(r.TS.value)
		if r.CPU.valid {
			h.CPU = append(h.CPU, metrics.TimeSeriesPoint{Timestamp: ts, Value: r.CPU.value})
		}
		if r.Mem.valid {
			h.Memory = append(h.Memory, metrics.TimeSeriesPoint{Timestamp: ts, Value: r.Mem.value})
		}
		out[r.Container] = h
	}
	return out, nil
}

// GetTimeSeriesMetrics implements metrics.Source.
func (c *Client) GetTimeSeriesMetrics(
	ctx context.Context, namespace string, w metrics.Workload, container, resourceType string, window time.Duration,
) ([]metrics.TimeSeriesPoint, error) {
	series, err := c.GetUsageSeries(ctx, namespace, w, container, resourceType, metrics.AggregationMax, window, false)
	if err != nil {
		return nil, err
	}
	var points []metrics.TimeSeriesPoint
	for _, p := range series.Points {
		if p.Value != nil {
			points = append(points, metrics.TimeSeriesPoint{Timestamp: p.Timestamp, Value: *p.Value})
		}
	}
	return points, nil
}

// GetUsageSeries implements metrics.Source.
func (c *Client) GetUsageSeries(
	ctx context.Context, namespace string, w metrics.Workload,
	container, resourceType, agg string, window time.Duration, podCount bool,
) (*metrics.UsageSeries, error) {
	if window <= 0 {
		return nil, fmt.Errorf("window must be positive")
	}
	if resourceType != metrics.ResourceTypeCPU && resourceType != metrics.ResourceTypeMemory {
		return nil, fmt.Errorf("unsupported resource type: %s", resourceType)
	}
	if !metrics.ValidAggregation(agg) {
		return nil, fmt.Errorf("unsupported aggregation %q: must be max, avg or sum", agg)
	}
	if container == "" {
		return nil, fmt.Errorf("container name is required")
	}
	p, err := c.target(namespace, w, container)
	if err != nil {
		return nil, err
	}
	step := max((window / usageSeriesPoints).Truncate(time.Second), minSeriesStep)
	// Rounded up, so the points cover all of the window.
	g := newGrid(c.now(), window+step-1, step)
	p.setGrid(g)
	p.setString("resource", resourceType)
	p.setString("aggregation", agg)
	query, rateWindow := queryUsageSeries, lookback
	if w.RunsToCompletion() {
		query, rateWindow = queryRunUsageSeries, 0
		every, recent := metrics.RunSampling(step)
		p.setInt("every", int64(every/time.Second))
		p.setInt("recent", int64(recent/time.Second))
		// Every sample is read, and the one before the first step for its rate.
		p.setInt("lookback", int64((step+lookback)/time.Second))
	}
	rows, err := run[struct {
		TS      number `json:"ts"`
		Value   number `json:"value"`
		Pods    number `json:"pods"`
		Resumed number `json:"resumed"`
	}](ctx, c, query, p)
	if err != nil {
		return nil, err
	}

	scale := 1.0
	if resourceType == metrics.ResourceTypeMemory {
		scale = 1.0 / bytesPerMiB
	}
	usage, pods, resumed := map[int64]float64{}, map[int64]float64{}, map[int64]float64{}
	for _, r := range rows {
		if r.TS.valid && r.Resumed.valid {
			resumed[int64(r.TS.value)] = r.Resumed.value
		}
		if r.TS.valid && r.Value.valid {
			usage[int64(r.TS.value)] = r.Value.value * scale
			pods[int64(r.TS.value)] = r.Pods.value
		}
	}
	out := &metrics.UsageSeries{Aggregation: agg, Step: step, RateWindow: rateWindow, Points: []metrics.NullablePoint{}}
	if podCount {
		out.PodCount = []metrics.TimeSeriesPoint{}
	}
	if len(usage) == 0 {
		out.Reason = fmt.Sprintf("No %s samples of container %s of %s %s/%s in the last %s.",
			resourceType, container, w.Kind, namespace, w.Name, window)
		return out, nil
	}
	for ts := g.start; ts <= g.end; ts += int64(step / time.Second) {
		point := metrics.NullablePoint{Timestamp: ts}
		if v, ok := usage[ts]; ok {
			point.Value = &v
		}
		out.Points = append(out.Points, point)
		if podCount {
			out.PodCount = append(out.PodCount, metrics.TimeSeriesPoint{Timestamp: ts, Value: pods[ts]})
		}
	}
	if w.RunsToCompletion() {
		out.MarkGaps(resumed)
		return out, nil
	}
	first, last, missing := out.Missing()
	if !missing {
		return out, nil
	}
	p.setGrid(grid{start: first.Unix(), end: last.Unix(), step: step})
	p.setInt("lookback", int64(metrics.GapThreshold(step)/time.Second))
	steps, err := run[struct {
		TS number `json:"ts"`
	}](ctx, c, querySampledSteps, p)
	if err != nil {
		return nil, err
	}
	sampled := map[int64]float64{}
	for _, r := range steps {
		sampled[int64(r.TS.value)] = 1
	}
	out.MarkLongGaps(sampled)
	return out, nil
}

// GetReplicas implements metrics.Source.
func (c *Client) GetReplicas(ctx context.Context, namespace string, w metrics.Workload) (*int32, error) {
	p, err := c.target(namespace, w, "")
	if err != nil || !w.ReportsReplicas() {
		return nil, err
	}
	p.setInstant(c.now(), replicasLookback)
	rows, err := run[struct {
		Value number `json:"value"`
	}](ctx, c, queryReplicas, p)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0].Value.count(), nil
}
