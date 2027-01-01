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
	"math"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
)

const (
	metricCPURequest = "kubernetes.cpu.requests"
	metricCPULimit   = "kubernetes.cpu.limits"
	metricRestarts   = "kubernetes.containers.restarts"
	// metricTerminated is 1 for as long as the container before the current one ended
	// with the reason in the tag. The Agent sends it only for some reasons.
	metricTerminated = "kubernetes.containers.last_state.terminated"

	// metricPodAge is in seconds, from the Kubernetes State Metrics Core check.
	metricPodAge = "kubernetes_state.pod.age"

	oomKilled = "oomkilled"

	// minCoverage is the share of the time under a CPU limit for which there must be
	// counters to say that a container was not throttled.
	minCoverage = 0.9
)

var (
	_ metrics.SafetySignalReader = (*Client)(nil)
	_ metrics.WindowSignalReader = (*Client)(nil)
)

// GetScalingSignals implements metrics.Source.
func (c *Client) GetScalingSignals(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) (*metrics.ScalingSignals, error) {
	if window <= 0 {
		return nil, errWindow
	}
	scope, err := c.workloadScope(ctx, namespace, w, "")
	if err != nil {
		return nil, err
	}
	peaks, err := c.usageOf(ctx, scope, window, analysisStep)
	if err != nil {
		return nil, err
	}
	// Medians are those of the averages: what is typical is not the highest value.
	by := []string{tagContainer}
	queries := []query{
		{metric: metricCPU, scope: scope, by: by, space: aggMax, time: aggAvg},
		{metric: metricMemory, scope: scope, by: by, space: aggMax, time: aggAvg},
		{metric: metricCPU, scope: scope, by: by, space: aggSum, time: aggAvg},
		{metric: metricMemory, scope: scope, by: by, space: aggSum, time: aggAvg},
	}
	if w.ReportsReplicas() {
		metric := replicaMetrics[w.Kind]
		queries = append(queries,
			query{metric: metric, scope: scope, space: aggMax, time: aggMax}, query{metric: metric, scope: scope, space: aggMax, time: aggMin})
	}
	from, to := c.span(window, analysisStep)
	got, err := c.ask(ctx, queries, from, to, analysisStep)
	if err != nil {
		return nil, err
	}

	out := &metrics.ScalingSignals{Containers: map[string]metrics.UsageSignals{}}
	for _, name := range peaks.names() {
		out.Containers[name] = metrics.UsageSignals{
			CPU:    metrics.UsageStats{Max: highest(peaks.cpu[name], 1)},
			Memory: metrics.UsageStats{Max: highest(peaks.memory[name], 1)},
		}
	}
	for i, set := range []func(*metrics.UsageSignals, *float64){
		func(s *metrics.UsageSignals, v *float64) { *v /= nanocores; s.CPU.P50 = v },
		func(s *metrics.UsageSignals, v *float64) { s.Memory.P50 = v },
		func(s *metrics.UsageSignals, v *float64) { *v /= nanocores; s.CPU.TotalMedian = v },
		func(s *metrics.UsageSignals, v *float64) { s.Memory.TotalMedian = v },
	} {
		for name, all := range byTag(got.series[i], tagContainer) {
			s, v := out.Containers[name], median(all[0].values())
			set(&s, &v)
			out.Containers[name] = s
		}
	}
	if w.ReportsReplicas() && len(got.series[4]) > 0 && len(got.series[5]) > 0 {
		most, least := got.series[4][0].values(), got.series[5][0].values()
		middle := median(most)
		lowest := upper(least, 0)
		out.Replicas = metrics.ReplicaHistory{Min: &lowest, Median: &middle, Max: highest(got.series[4][0], 1)}
	}
	return out, nil
}

func highest(s series, by float64) *float64 {
	if len(s.points) == 0 {
		return nil
	}
	v := upper(s.values(), 1) * by
	return &v
}

// GetSafetySignals implements metrics.SafetySignalReader.
func (c *Client) GetSafetySignals(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) (map[string]metrics.SafetySignals, error) {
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
	out := map[string]metrics.SafetySignals{}
	for _, name := range u.names() {
		out[name] = metrics.SafetySignals{OldestSample: u.oldest(name)}
	}
	if err := c.throttling(ctx, scope, window, u, out); err != nil {
		return nil, err
	}
	// It has added the OOM kills when only their details are missing.
	return out, c.terminations(ctx, scope, window, out)
}

func (c *Client) throttling(ctx context.Context, scope string, window time.Duration, u *usage, out map[string]metrics.SafetySignals) error {
	from, to := c.span(window, analysisStep)
	by := []string{tagContainer}
	got, err := c.ask(ctx, []query{
		// These are rates, so the averages have the same share as the counters.
		{metric: metricThrottled, scope: scope, by: by, space: aggSum, time: aggAvg},
		{metric: metricPeriods, scope: scope, by: by, space: aggSum, time: aggAvg},
		{metric: metricCPULimit, scope: scope, by: by, space: aggAvg, time: aggAvg},
		{metric: metricCPURequest, scope: scope, by: by, space: aggMax, time: aggMax},
	}, from, to, analysisStep)
	if err != nil {
		return err
	}
	read := func(i int) map[string][]series { return byTag(got.series[i], tagContainer) }
	throttled, periods, limits, requests := read(0), read(1), read(2), read(3)
	for name, s := range out {
		limit, counted := one(limits[name]), one(periods[name])
		if len(limit.points) > 0 {
			mean := sum(limit) / float64(len(limit.points))
			s.CPULimit = &mean
		}
		all, slowed := sum(counted), one(throttled[name])
		if all > 0 {
			share := min(100*sum(slowed)/all, 100)
			// Counters that miss a part can still prove throttling.
			if covers(counted, limit, u.cpu[name]) && covers(slowed, limit, u.cpu[name]) || math.Round(share) >= metrics.ThrottledPercent {
				s.ThrottledPercent = &share
			}
		}
		// Requests and limits come from the same place. There are only periods with a limit.
		if len(requests[name]) > 0 && s.CPULimit == nil && all == 0 {
			s.ThrottledPercent, s.NoCPULimit = new(float64), true
		}
		out[name] = s
	}
	return nil
}

func one(all []series) series {
	if len(all) == 0 {
		return series{}
	}
	return all[0]
}

func sum(s series) (total float64) {
	for _, p := range s.points {
		total += p.value
	}
	return total
}

// covers tells whether a counter has nearly all steps with usage under a limit.
// Without limits it is not known when there was one, and all steps count.
func covers(counter, limit, usage series) bool {
	counted, limited := ends(counter), ends(limit)
	all, both := 0, 0
	for _, p := range usage.points {
		if len(limited) > 0 && !limited[p.end] {
			continue
		}
		all++
		if counted[p.end] {
			both++
		}
	}
	return all > 0 && float64(both) >= minCoverage*float64(all)
}

func ends(s series) map[int64]bool {
	out := make(map[int64]bool, len(s.points))
	for _, p := range s.points {
		out[p.end] = true
	}
	return out
}

type podContainer struct{ pod, container string }

// restarts has what the Agent said about each container of each pod.
type restarts struct {
	from, to time.Time
	step     time.Duration
	counts   map[podContainer]series
	// reasons are those for which the container before the current one ended.
	reasons map[podContainer]map[string]series
	// ages are those of the pods, if they are known.
	ages map[string]series
}

func (c *Client) restarts(ctx context.Context, scope string, window time.Duration) (*restarts, error) {
	from, to := c.span(window, analysisStep)
	got, err := c.ask(ctx, []query{
		{metric: metricRestarts, scope: scope, by: []string{tagPod, tagContainer}, space: aggMax, time: aggMax},
		{metric: metricTerminated, scope: scope, by: []string{tagPod, tagContainer, tagReason}, space: aggMax, time: aggMax},
		{metric: metricPodAge, scope: scope, by: []string{tagPod}, space: aggMax, time: aggMax},
	}, from, to, analysisStep)
	if err != nil {
		return nil, err
	}
	r := &restarts{from: from, to: to, step: got.step, counts: map[podContainer]series{}, reasons: map[podContainer]map[string]series{}, ages: map[string]series{}}
	for _, s := range got.series[0] {
		if key := keyOf(s); key.pod != "" && key.container != "" {
			r.counts[key] = s
		}
	}
	for _, s := range got.series[1] {
		key := keyOf(s)
		if r.reasons[key] == nil {
			r.reasons[key] = map[string]series{}
		}
		r.reasons[key][s.tags[tagReason]] = s
	}
	for pod, s := range byTag(got.series[2], tagPod) {
		r.ages[pod] = s[0]
	}
	return r, nil
}

func keyOf(s series) podContainer { return podContainer{s.tags[tagPod], s.tags[tagContainer]} }

// began tells whether a pod started within the window, by its first step.
func (r *restarts) began(first point) bool {
	return first.end > r.from.Add(2*r.step).Unix()
}

// created returns about when a pod was created, and rather earlier than later. first is
// the first that the Agent said about it, and it is false if its age then isn't known.
func (r *restarts) created(pod string, first point) (int64, bool) {
	var age *point
	for _, p := range r.ages[pod].points {
		if age == nil || p.end <= first.end {
			age = &p
		}
	}
	if age == nil {
		return 0, false
	}
	at := age.end - int64(r.step/time.Second) - int64(age.value)
	// Pods of a StatefulSet can have the name of one that is gone.
	return at, at < first.end
}

// before returns how often a container had restarted before its first step. The Agent can
// begin to report a pod long after it was created, so only one that is known to be new
// begins at zero.
func (r *restarts) before(key podContainer) float64 {
	first := r.counts[key].points[0]
	at, ok := r.created(key.pod, first)
	if ok && at >= r.from.Unix() && first.end-at <= int64(3*r.step/time.Second) {
		return 0
	}
	return first.value
}

// each calls f for the steps in which a container restarted.
func (r *restarts) each(key podContainer, f func(step int, n float64)) {
	before := r.before(key)
	for i, p := range r.counts[key].points {
		if p.value > before {
			f(i, p.value-before)
		}
		before = p.value
	}
}

// killed tells whether a restart was because of memory. The reason stays until the next
// restart, so the step of the restart can also have the reason of the one before. If that
// one was because of memory too, then the step that follows decides, which only has the
// new one. Otherwise it would hide a kill that another error follows at once.
func (r *restarts) killed(key podContainer, step int) bool {
	points := r.counts[key].points
	oom := ends(r.reasons[key][oomKilled])
	end := points[step].end
	if oom[end] && (step == 0 || !oom[points[step-1].end]) {
		return true
	}
	if step+1 < len(points) {
		return oom[points[step+1].end]
	}
	return oom[end] && !r.mixed(key, step)
}

// mixed tells whether a step also has another reason than memory. Then it isn't known
// how many of several restarts were because of memory.
func (r *restarts) mixed(key podContainer, step int) bool {
	end := r.counts[key].points[step].end
	for reason, s := range r.reasons[key] {
		if reason != oomKilled && ends(s)[end] {
			return true
		}
	}
	return false
}

func (c *Client) terminations(ctx context.Context, scope string, window time.Duration, out map[string]metrics.SafetySignals) error {
	r, err := c.restarts(ctx, scope, window)
	if err != nil {
		return err
	}
	type tally struct {
		restarts, kills float64
		explained       bool
		atLeast         bool
	}
	all, killed := map[string]*tally{}, map[podContainer][]int64{}
	for key := range r.counts {
		t := all[key.container]
		if t == nil {
			t = &tally{}
			all[key.container] = t
		}
		for reason := range r.reasons[key] {
			t.explained = t.explained || reason != ""
		}
		r.each(key, func(step int, n float64) {
			t.restarts += n
			if r.killed(key, step) {
				if n > 1 && r.mixed(key, step) {
					n, t.atLeast = 1, true
				}
				t.kills += n
				killed[key] = append(killed[key], r.counts[key].points[step].end)
			}
		})
	}
	for name, t := range all {
		s, ok := out[name]
		if !ok {
			continue
		}
		s.Restarts = count(t.restarts)
		// Restarts without any reason mean that it is not known, not that memory was enough.
		if t.restarts == 0 || t.explained {
			s.OOMKills, s.OOMKillsAtLeast = count(t.kills), t.atLeast
		}
		out[name] = s
	}
	if len(killed) == 0 {
		return nil
	}
	return c.killedAt(ctx, scope, window, killed, out)
}

func count(v float64) *int32 {
	n := int32(min(math.Round(v), math.MaxInt32))
	return &n
}

// killedAt adds when containers were killed, and how much memory they could use then.
func (c *Client) killedAt(
	ctx context.Context, scope string, window time.Duration, killed map[podContainer][]int64, out map[string]metrics.SafetySignals,
) error {
	from, to := c.span(window, analysisStep)
	by := []string{tagPod, tagContainer}
	got, err := c.ask(ctx, []query{
		{metric: "kubernetes.memory.limits", scope: scope, by: by, space: aggMax, time: aggMax},
		{metric: "kubernetes.memory.requests", scope: scope, by: by, space: aggMax, time: aggMax},
	}, from, to, analysisStep)
	if err != nil {
		return err
	}
	allowed := make([]map[podContainer]series, 2)
	for i := range allowed {
		allowed[i] = map[podContainer]series{}
		for _, s := range got.series[i] {
			allowed[i][keyOf(s)] = s
		}
	}
	for key, times := range killed {
		s, ok := out[key.container]
		if !ok {
			continue
		}
		for _, end := range times {
			if at := time.Unix(end, 0).UTC(); s.LastOOMKill == nil || at.After(*s.LastOOMKill) {
				s.LastOOMKill = &at
			}
			v := at(allowed[0][key], end)
			if v == nil {
				v = at(allowed[1][key], end)
			}
			if v != nil && (s.OOMKillMemory == nil || *v > *s.OOMKillMemory) {
				s.OOMKillMemory = v
			}
		}
		out[key.container] = s
	}
	return nil
}

// at returns the last value until then, or nil.
func at(s series, end int64) (v *float64) {
	for _, p := range s.points {
		if p.end <= end {
			v = &p.value
		}
	}
	return v
}

// GetWindowSignals implements metrics.WindowSignalReader. The metrics don't tell when a
// version was rolled out.
func (c *Client) GetWindowSignals(ctx context.Context, namespace string, w metrics.Workload, window, longer time.Duration) (*metrics.WindowSignals, error) {
	if window <= 0 || (longer != 0 && longer <= window) {
		return nil, fmt.Errorf("window must be positive and shorter than the longer period")
	}
	scope, err := c.workloadScope(ctx, namespace, w, "")
	if err != nil {
		return nil, err
	}
	out := &metrics.WindowSignals{}
	var usageErr error
	if longer > 0 {
		// The step is that of the window: with a longer one, the maxima would be higher,
		// and the window would look quieter than it was.
		var u *usage
		if u, usageErr = c.usageOf(ctx, scope, longer, analysisStep); usageErr == nil {
			out.Longer = map[string]metrics.LongerUsage{}
			for _, m := range u.metrics() {
				out.Longer[m.ContainerName] = metrics.LongerUsage{ContainerMetrics: m, OldestSample: u.oldest(m.ContainerName)}
			}
		}
	}
	r, err := c.restarts(ctx, scope, window)
	if err != nil {
		if usageErr != nil {
			err = usageErr
		}
		return out, err
	}
	r.addPods(out)
	return out, usageErr
}

// addPods adds how many pods there were, and how long they lived.
func (r *restarts) addPods(out *metrics.WindowSignals) {
	if len(r.counts) == 0 {
		return
	}
	type life struct{ first, last point }
	pods := map[string]life{}
	for key, s := range r.counts {
		l, ok := pods[key.pod]
		first, last := s.points[0], s.points[len(s.points)-1]
		if at, ok := r.created(key.pod, first); ok {
			first.end = min(first.end, at+int64(r.step/time.Second))
		}
		if !ok || first.end < l.first.end {
			l.first = first
		}
		if last.end > l.last.end {
			l.last = last
		}
		pods[key.pod] = l
	}
	short, oldest := 0, int64(math.MaxInt64)
	for _, l := range pods {
		switch {
		case l.last.end > r.to.Add(-2*r.step).Unix():
			oldest = min(oldest, l.first.end)
		case r.began(l.first) && time.Duration(l.last.end-l.first.end)*time.Second < metrics.ShortPodLifetime:
			short++
		}
	}
	out.Pods, out.ShortLivedPods = count(float64(len(pods))), count(float64(short))
	// Before the window, it is not known when a pod started, and it doesn't matter.
	if oldest < math.MaxInt64 && r.began(point{end: oldest}) {
		at := time.Unix(oldest, 0).Add(-r.step).UTC()
		out.OldestPod = &at
	}
}
