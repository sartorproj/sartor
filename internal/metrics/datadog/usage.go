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

package datadog

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/metrics"
)

const (
	// recent is how old the latest value of something that doesn't change often can be.
	recent = 15 * time.Minute
	// maxSeriesPoints is about how many points a chart has.
	maxSeriesPoints = 200
)

// chartSteps are the steps of charts. Datadog rounds others.
var chartSteps = []time.Duration{
	time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour,
}

var _ metrics.Source = (*Client)(nil)

// usage is that of the busiest pod in each step, by container: CPU in cores, memory in
// bytes.
type usage struct {
	step        time.Duration
	cpu, memory map[string]series
}

// usageOf reads the usage that sizes a workload. It is the highest value that the Agent
// sent in each step, so it is never lower than the average of the step, which Prometheus
// has for CPU, or than the value at one moment, which it has for memory.
func (c *Client) usageOf(ctx context.Context, scope string, window, step time.Duration) (*usage, error) {
	from, to := c.span(window, step)
	by := []string{tagContainer}
	got, err := c.ask(ctx, []query{
		{metric: metricCPU, scope: scope, by: by, space: aggMax, time: aggMax},
		{metric: metricMemory, scope: scope, by: by, space: aggMax, time: aggMax},
	}, from, to, step)
	if err != nil {
		return nil, err
	}
	u := &usage{step: got.step}
	if u.cpu, err = containers(got.series[0]); err != nil {
		return nil, err
	}
	if u.memory, err = containers(got.series[1]); err != nil {
		return nil, err
	}
	for _, s := range u.cpu {
		scale(s.points, 1/nanocores)
	}
	return u, nil
}

// span returns the complete steps in the window until now.
func (c *Client) span(window, step time.Duration) (from, to time.Time) {
	to = c.now().Truncate(step)
	return to.Add(-max(window/step, 1) * step), to
}

func scale(points []point, by float64) {
	for i := range points {
		points[i].value *= by
	}
}

func (u *usage) names() []string {
	all := maps.Clone(u.cpu)
	maps.Copy(all, u.memory)
	return slices.Sorted(maps.Keys(all))
}

func (u *usage) metrics() []metrics.ContainerMetrics {
	names := u.names()
	out := make([]metrics.ContainerMetrics, len(names))
	for i, name := range names {
		m := metrics.ContainerMetrics{ContainerName: name}
		if cpu := u.cpu[name].values(); len(cpu) > 0 {
			m.P95CPU, m.P99CPU = cores(upper(cpu, 0.95)), cores(upper(cpu, 0.99))
		}
		if memory := u.memory[name].values(); len(memory) > 0 {
			m.P95Memory, m.P99Memory = byteQuantity(upper(memory, 0.95)), byteQuantity(upper(memory, 0.99))
		}
		out[i] = m
	}
	return out
}

func cores(v float64) *resource.Quantity {
	return resource.NewMilliQuantity(int64(math.Ceil(v*1000)), resource.DecimalSI)
}

func byteQuantity(v float64) *resource.Quantity {
	return resource.NewQuantity(int64(math.Ceil(v)), resource.BinarySI)
}

// oldest returns when the first step with usage of a container began.
func (u *usage) oldest(container string) *time.Time {
	var first *time.Time
	for _, s := range []series{u.cpu[container], u.memory[container]} {
		if len(s.points) == 0 {
			continue
		}
		if at := time.Unix(s.points[0].end, 0).Add(-u.step).UTC(); first == nil || at.Before(*first) {
			first = &at
		}
	}
	return first
}

// GetContainerMetrics implements metrics.Source.
func (c *Client) GetContainerMetrics(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) ([]metrics.ContainerMetrics, error) {
	if window <= 0 {
		return nil, errWindow
	}
	scope, err := c.workloadScope(ctx, namespace, w, "")
	if err != nil {
		return nil, err
	}
	u, err := c.usageOf(ctx, scope, window, analysisStep)
	if err != nil {
		return nil, err
	}
	return u.metrics(), nil
}

// GetPeakPodMemory implements metrics.Source.
func (c *Client) GetPeakPodMemory(
	ctx context.Context, namespace string, w metrics.Workload, window time.Duration, percentile int32,
) (map[string]*resource.Quantity, error) {
	if percentile < 50 || percentile > 100 {
		return nil, fmt.Errorf("invalid memory percentile %d: must be between 50 and 100", percentile)
	}
	if window <= 0 {
		return nil, errWindow
	}
	scope, err := c.workloadScope(ctx, namespace, w, "")
	if err != nil {
		return nil, err
	}
	u, err := c.usageOf(ctx, scope, window, analysisStep)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*resource.Quantity, len(u.memory))
	for name, s := range u.memory {
		out[name] = byteQuantity(upper(s.values(), float64(percentile)/100))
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
	scope, err := c.workloadScope(ctx, namespace, w, "")
	if err != nil {
		return nil, err
	}
	u, err := c.usageOf(ctx, scope, window, step.Truncate(time.Second))
	if err != nil {
		return nil, err
	}
	out := map[string]metrics.ContainerHistory{}
	for _, name := range u.names() {
		out[name] = metrics.ContainerHistory{CPU: timeSeries(u.cpu[name]), Memory: timeSeries(u.memory[name])}
	}
	return out, nil
}

func timeSeries(s series) []metrics.TimeSeriesPoint {
	out := make([]metrics.TimeSeriesPoint, len(s.points))
	for i, p := range s.points {
		out[i] = metrics.TimeSeriesPoint{Timestamp: p.end, Value: p.value}
	}
	return out
}

// GetTimeSeriesMetrics implements metrics.Source.
func (c *Client) GetTimeSeriesMetrics(
	ctx context.Context, namespace string, w metrics.Workload, container, resourceType string, window time.Duration,
) ([]metrics.TimeSeriesPoint, error) {
	usage, err := c.GetUsageSeries(ctx, namespace, w, container, resourceType, metrics.AggregationMax, window, false)
	if err != nil {
		return nil, err
	}
	var points []metrics.TimeSeriesPoint
	for _, p := range usage.Points {
		if p.Value != nil {
			points = append(points, metrics.TimeSeriesPoint{Timestamp: p.Timestamp, Value: *p.Value})
		}
	}
	return points, nil
}

// GetUsageSeries implements metrics.Source.
func (c *Client) GetUsageSeries(
	ctx context.Context, namespace string, w metrics.Workload, container, resourceType, agg string, window time.Duration, podCount bool,
) (*metrics.UsageSeries, error) {
	q := query{space: agg, time: aggAvg}
	var unit float64
	switch {
	case window <= 0:
		return nil, errWindow
	case !metrics.ValidAggregation(agg):
		return nil, fmt.Errorf("unsupported aggregation %q: must be max, avg or sum", agg)
	case container == "":
		return nil, fmt.Errorf("container name is required")
	case resourceType == metrics.ResourceTypeCPU:
		q.metric, unit = metricCPU, 1/nanocores
	case resourceType == metrics.ResourceTypeMemory:
		q.metric, unit = metricMemory, 1.0/bytesPerMiB
	default:
		return nil, fmt.Errorf("unsupported resource type: %s", resourceType)
	}
	if agg == metrics.AggregationMax {
		q.time = aggMax
	}
	scope, err := c.workloadScope(ctx, namespace, w, container)
	if err != nil {
		return nil, err
	}
	q.scope = scope
	queries := []query{q}
	if podCount {
		// The sum of all pods is their number times their average.
		queries = append(queries,
			query{metric: metricMemory, scope: scope, space: aggSum, time: aggAvg}, query{metric: metricMemory, scope: scope, space: aggAvg, time: aggAvg})
	}
	step := chartStep(window)
	from, to := c.span(window+step-1, step)
	// What comes before tells how long there was nothing at the start.
	before := ceil(metrics.GapThreshold(step), step)
	got, err := c.ask(ctx, queries, from.Add(-before), to, step)
	if err != nil {
		return nil, err
	}

	out := &metrics.UsageSeries{Aggregation: agg, Step: got.step, Points: []metrics.NullablePoint{}}
	if podCount {
		out.PodCount = []metrics.TimeSeriesPoint{}
	}
	values := got.values(0)
	if !slices.ContainsFunc(slices.Collect(maps.Keys(values)), func(end int64) bool { return end > from.Unix() }) {
		out.Reason = fmt.Sprintf("No %s samples of container %s of %s %s/%s in the last %s.", resourceType, container, w.Kind, namespace, w.Name, window)
		return out, nil
	}
	var pods map[int64]float64
	if podCount {
		pods = ratios(got.values(1), got.values(2))
	}
	each := int64(got.step / time.Second)
	// The last step can end after to if it is larger than asked for.
	for end := from.Unix() - from.Unix()%each + each; end-each < to.Unix(); end += each {
		p := metrics.NullablePoint{Timestamp: end}
		if v, ok := values[end]; ok {
			v *= unit
			p.Value = &v
		}
		out.Points = append(out.Points, p)
		if podCount {
			out.PodCount = append(out.PodCount, metrics.TimeSeriesPoint{Timestamp: end, Value: math.Round(pods[end])})
		}
	}
	out.MarkLongGaps(sampled(values, out))
	return out, nil
}

func chartStep(window time.Duration) time.Duration {
	for _, step := range chartSteps {
		if window <= maxSeriesPoints*step {
			return step
		}
	}
	return chartSteps[len(chartSteps)-1]
}

func ceil(d, step time.Duration) time.Duration { return (d + step - 1) / step * step }

// values returns the values of a query that has only one series, by the end of the step.
func (a *answer) values(query int) map[int64]float64 {
	out := map[int64]float64{}
	for _, s := range a.series[query] {
		for _, p := range s.points {
			out[p.end] = p.value
		}
	}
	return out
}

func ratios(a, b map[int64]float64) map[int64]float64 {
	out := map[int64]float64{}
	for end, v := range a {
		if b[end] > 0 {
			out[end] = v / b[end]
		}
	}
	return out
}

// sampled returns the points that have a value in the time before them that makes a gap.
func sampled(values map[int64]float64, s *metrics.UsageSeries) map[int64]float64 {
	out := map[int64]float64{}
	step, threshold := int64(s.Step/time.Second), int64(metrics.GapThreshold(s.Step)/time.Second)
	for _, p := range s.Points {
		for end := p.Timestamp; end > p.Timestamp-threshold; end -= step {
			if _, ok := values[end]; ok {
				out[p.Timestamp] = 1
			}
		}
	}
	return out
}

// replicaMetrics have the number of pods that a workload should have.
var replicaMetrics = map[string]string{
	metrics.KindDeployment:  "kubernetes_state.deployment.replicas_desired",
	metrics.KindStatefulSet: "kubernetes_state.statefulset.replicas_desired",
	metrics.KindDaemonSet:   "kubernetes_state.daemonset.desired",
}

// GetReplicas implements metrics.Source.
func (c *Client) GetReplicas(ctx context.Context, namespace string, w metrics.Workload) (*int32, error) {
	scope, err := c.workloadScope(ctx, namespace, w, "")
	if err != nil || !w.ReportsReplicas() {
		return nil, err
	}
	value, err := c.latest(ctx, query{metric: replicaMetrics[w.Kind], scope: scope, space: aggMax, time: aggMax})
	if err != nil || value == nil || *value < 0 || *value > math.MaxInt32 {
		return nil, err
	}
	replicas := int32(math.Round(*value))
	return &replicas, nil
}

// GetLargestNodeMemory implements metrics.Source.
func (c *Client) GetLargestNodeMemory(ctx context.Context, cluster string) (*resource.Quantity, error) {
	scope, err := c.scope(ctx, cluster)
	if err != nil {
		return nil, err
	}
	value, err := c.latest(ctx, query{metric: "kubernetes_state.node.memory_allocatable", scope: scope, space: aggMax, time: aggMax})
	if err != nil || value == nil || *value <= 0 || *value > 1<<60 {
		return nil, err
	}
	return resource.NewQuantity(int64(*value), resource.BinarySI), nil
}

// latest returns the last value of a query with one series, or nil.
func (c *Client) latest(ctx context.Context, q query) (*float64, error) {
	from, to := c.span(recent, time.Minute)
	got, err := c.ask(ctx, []query{q}, from, to, time.Minute)
	if err != nil || len(got.series[0]) == 0 {
		return nil, err
	}
	points := got.series[0][0].points
	return &points[len(points)-1].value, nil
}

// GetWorkloadState implements metrics.Source. The metrics don't tell which workload an
// autoscaler scales, and lowering a request could make one scale out.
func (c *Client) GetWorkloadState(context.Context, string, metrics.Workload) (*metrics.WorkloadState, error) {
	return nil, fmt.Errorf("%w: the metrics in Datadog don't tell what an autoscaler scales, so the workload must be read from the cluster", metrics.ErrNotSupported)
}
