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
	"math"
	"slices"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.RunReader = (*Client)(nil)

// runParams selects every sample in the window.
func (c *Client) runParams(namespace string, w metrics.Workload, window time.Duration) (params, error) {
	if window <= 0 {
		return nil, errWindow
	}
	p, err := c.target(namespace, w, "")
	if err != nil {
		return nil, err
	}
	end := c.now().Unix()
	p.setGrid(grid{start: end - max(int64((window-lookback)/time.Second), 0), end: end, step: time.Second})
	p.setString("jobRegex", metrics.JobNameRegex(w))
	return p, nil
}

type runUsageRow struct {
	Pod         string `json:"pod"`
	Container   string `json:"container"`
	FirstSample number `json:"first_sample"`
	LastSample  number `json:"last_sample"`
	Samples     number `json:"samples"`
	CPU         number `json:"cpu"`
	Mem         number `json:"mem"`
}

// GetRuns implements metrics.RunReader.
func (c *Client) GetRuns(ctx context.Context, namespace string, w metrics.Workload, window time.Duration, last int) (*metrics.RunHistory, error) {
	p, err := c.runParams(namespace, w, window)
	if err != nil {
		return nil, err
	}
	jobRows, err := run[struct {
		Job     string `json:"job"`
		Created number `json:"created"`
		State   string `json:"state"`
	}](ctx, c, queryRunJobs, p)
	if err != nil {
		return nil, err
	}
	podRows, err := run[struct {
		Pod       string `json:"pod"`
		OwnerKind string `json:"owner_kind"`
		Owner     string `json:"owner"`
		Created   number `json:"created"`
	}](ctx, c, queryRunPods, p)
	if err != nil {
		return nil, err
	}
	usage, err := run[runUsageRow](ctx, c, queryRunUsage, p)
	if err != nil {
		return nil, err
	}

	jobs := make([]metrics.JobRecord, 0, len(jobRows))
	for _, r := range jobRows {
		created := unixTime(r.Created)
		if created == nil {
			continue
		}
		state := metrics.RunState(r.State)
		if !slices.Contains([]metrics.RunState{metrics.RunSucceeded, metrics.RunFailed, metrics.RunUnfinished}, state) {
			state = metrics.RunUnknown
		}
		jobs = append(jobs, metrics.JobRecord{Name: r.Job, Created: *created, State: state})
	}
	records := map[string]*metrics.PodRecord{}
	for _, r := range podRows {
		if r.OwnerKind != "" && r.OwnerKind != "Job" {
			// Another workload with a similar name has the pod.
			records[r.Pod] = nil
			continue
		}
		records[r.Pod] = &metrics.PodRecord{Name: r.Pod, Job: r.Owner}
		if at := unixTime(r.Created); at != nil {
			records[r.Pod].Start = *at
		}
	}
	first := map[string]time.Time{}
	for _, r := range usage {
		record, ok := records[r.Pod]
		if !ok {
			record = &metrics.PodRecord{Name: r.Pod}
			records[r.Pod] = record
		}
		if record == nil {
			continue
		}
		if record.Containers == nil {
			record.Containers = map[string]metrics.RunUsage{}
		}
		record.Containers[r.Container] = metrics.RunUsage{CPU: r.CPU.ptr(), Memory: r.Mem.ptr()}
		if at := unixTime(r.FirstSample); at != nil && (first[r.Pod].IsZero() || at.Before(first[r.Pod])) {
			first[r.Pod] = *at
		}
	}
	pods := make([]metrics.PodRecord, 0, len(records))
	for _, r := range records {
		if r == nil {
			continue
		}
		if r.Start.IsZero() {
			r.Start = first[r.Name]
		}
		pods = append(pods, *r)
	}

	out := &metrics.RunHistory{Highest: map[string]metrics.RunUsage{}, PodNamesOnly: len(jobs) == 0}
	if len(jobs) > 0 {
		pods = metrics.PodsOfJobs(jobs, pods)
	}
	sampled := map[string]bool{}
	for _, pod := range pods {
		for name, u := range pod.Containers {
			sampled[pod.Name] = true
			highest := out.Highest[name]
			highest.Add(u)
			out.Highest[name] = highest
		}
	}
	out.Runs = metrics.GroupRuns(w, metrics.LastJobs(jobs, last), pods, c.now().Add(-window), last)
	if len(sampled) > 0 {
		perDay := int64(math.Round(podSeconds(usage, sampled) / (window.Hours() / 24)))
		out.PodSecondsPerDay = &perDay
	}
	return out, nil
}

// podSeconds returns how long the pods ran. A pod runs for one interval longer
// than there is time between its samples, on average.
func podSeconds(usage []runUsageRow, pods map[string]bool) float64 {
	type span struct{ first, last, interval float64 }
	spans := map[string]span{}
	var intervals []float64
	for _, r := range usage {
		if !pods[r.Pod] || !r.FirstSample.valid {
			continue
		}
		s, ok := spans[r.Pod]
		if !ok {
			s.first, s.last = r.FirstSample.value, r.LastSample.value
		}
		s.first, s.last = min(s.first, r.FirstSample.value), max(s.last, r.LastSample.value)
		if r.Samples.value > 1 {
			s.interval = (r.LastSample.value - r.FirstSample.value) / (r.Samples.value - 1)
			intervals = append(intervals, s.interval)
		}
		spans[r.Pod] = s
	}
	usual := 60.0
	if len(intervals) > 0 {
		slices.Sort(intervals)
		usual = intervals[len(intervals)/2]
	}
	total := 0.0
	for _, s := range spans {
		if s.interval == 0 {
			s.interval = usual
		}
		total += s.last - s.first + s.interval
	}
	return total
}

// GetRunSignals implements metrics.RunReader.
func (c *Client) GetRunSignals(ctx context.Context, namespace string, w metrics.Workload, window time.Duration) (map[string]metrics.SafetySignals, error) {
	out, restarts, err := c.safetySignals(ctx, namespace, w, window)
	if err != nil {
		return nil, err
	}
	p, err := c.runParams(namespace, w, window)
	if err != nil {
		return nil, err
	}
	kills, err := run[struct {
		Container string `json:"container"`
		OOMKills  number `json:"oom_kills"`
		LastOOM   number `json:"last_oom"`
		OOMMemory number `json:"oom_memory"`
		Known     number `json:"known"`
	}](ctx, c, queryRunOOMKills, p)
	if err != nil {
		return nil, err
	}
	// Without a restart, only the reason tells that a container was killed.
	known := map[string]bool{}
	for _, r := range restarts {
		known[r.Container] = r.OOMEvents.valid || r.Terminations.value > 0
	}
	for _, r := range kills {
		if r.Container == "" {
			continue
		}
		s := out[r.Container]
		known[r.Container] = known[r.Container] || r.Known.value > 0
		if r.OOMKills.value > 0 {
			before := int32(0)
			if s.OOMKills != nil {
				before = *s.OOMKills
			}
			s.OOMKills = number{value: float64(before) + r.OOMKills.value, valid: true}.count()
			if at := unixTime(r.LastOOM); at != nil && (s.LastOOMKill == nil || at.After(*s.LastOOMKill)) {
				s.LastOOMKill = at
			}
			if m := r.OOMMemory.ptr(); m != nil && (s.OOMKillMemory == nil || *m > *s.OOMKillMemory) {
				s.OOMKillMemory = m
			}
		} else if known[r.Container] && s.OOMKills == nil {
			s.OOMKills = new(int32)
		}
		out[r.Container] = s
	}
	for name, s := range out {
		if !known[name] {
			s.OOMKills = nil
			out[name] = s
		}
	}
	return out, nil
}
