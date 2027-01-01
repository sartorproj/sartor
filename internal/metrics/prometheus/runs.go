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
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.RunReader = (*Client)(nil)

// runSelector selects the pods of all runs in a window. The other queries read
// the state at every step, where a pod that ran between two steps is missing.
// These read every sample in the window.
type runSelector struct {
	podSelector
	window string
}

func (c *Client) newRunSelector(namespace string, w Workload, window time.Duration) (runSelector, error) {
	if window <= 0 {
		return runSelector{}, fmt.Errorf("window must be positive")
	}
	sel, err := newPodSelector(namespace, w, c.config.ClusterLabel)
	if err != nil {
		return runSelector{}, err
	}
	sel.ownerJoin = true
	return runSelector{podSelector: sel, window: formatDuration(window)}, nil
}

// matchers narrows the series down by what the names of the pods start with. The
// name of a workload can be longer than what Kubernetes takes over from it.
func (s runSelector) matchers(extra ...string) string {
	if !s.ownerJoin {
		return s.podSelector.matchers(extra...)
	}
	return strings.Join(append([]string{s.scopeMatchers(), "pod=~" + startingWith(s.workload.Name)}, extra...), ", ")
}

func startingWith(names ...string) string {
	prefixes := make([]string, len(names))
	for i, name := range names {
		prefixes[i] = metrics.JobPodPrefix(name)
	}
	return promString("(" + anyOf(prefixes) + ").+")
}

// ofJobs keeps the series of expr that belong to the Jobs of the workload.
func (s runSelector) ofJobs(expr string) string {
	if s.workload.Pods != metrics.PodsByJob {
		return expr
	}
	return fmt.Sprintf(`(%s) * on (namespace, job_name) group_left() (%s)`, expr, s.ownedJobs())
}

func (s runSelector) ownedJobs() string {
	return fmt.Sprintf(`max by (namespace, job_name) (max_over_time(kube_job_owner{%s, %s}[%s]))`, s.scopeMatchers(), s.ownerMatchers(), s.window)
}

// jobMatchers selects the series of the Jobs, which ofJobs has to filter.
func (s runSelector) jobMatchers(extra ...string) string {
	name := "job_name=" + promString(s.workload.Name)
	if s.workload.Pods == metrics.PodsByJob {
		name = "job_name=~" + startingWith(s.workload.Name)
	}
	return strings.Join(append([]string{s.scopeMatchers(), name}, extra...), ", ")
}

// scope keeps the series of expr that belong to pods of the workload.
func (s runSelector) scope(expr string) string {
	if !s.ownerJoin {
		return expr
	}
	owned := fmt.Sprintf(`max by (namespace, pod) (max_over_time(kube_pod_owner{%s, %s}[%s]))`, s.scopeMatchers(), s.ownerMatchers(), s.window)
	if s.workload.Pods == metrics.PodsByJob {
		owned = fmt.Sprintf(`max by (namespace, pod) (label_replace(max_over_time(kube_pod_owner{%s, owner_kind="Job"}[%s]), "job_name", "$1", "owner_name", "(.+)")`+
			` * on (namespace, job_name) group_left() %s)`, s.scopeMatchers(), s.window, s.ownedJobs())
	}
	return fmt.Sprintf(`(%s) * on (namespace, pod) group_left() (%s)`, expr, owned)
}

// highestCPU and highestMemory return the highest usage of each pod's containers
// over a range. The cpu usage is the rate between two neighbouring samples:
// rate() divides by its whole window, however short the pod was running.
func highestCPU(matchers string, over, step time.Duration) string {
	return fmt.Sprintf(`max by (namespace, pod, container) (max_over_time(irate(container_cpu_usage_seconds_total{%s}[5m])[%s:%s]))`,
		matchers, formatDuration(over), formatDuration(step))
}

func highestMemory(matchers string, over time.Duration) string {
	return fmt.Sprintf(`max by (namespace, pod, container) (max_over_time(container_memory_working_set_bytes{%s}[%s]))`, matchers, formatDuration(over))
}

// sampleStep returns the resolution at which every sample is looked for.
func sampleStep(over, shortest time.Duration, points int) time.Duration {
	return max(over/time.Duration(points), shortest).Round(time.Second)
}

// podSecondsStep is how often it is counted which pods run. Jobs start at whole
// minutes, and a step that divides the time between two starts would see every
// run at the same age, or never.
const podSecondsStep = 47 * time.Second

// podSecondsQuery returns how many seconds the pods ran in the window. Without
// kube-state-metrics that is the time with fresh samples.
func (s runSelector) podSecondsQuery() string {
	running := fmt.Sprintf(`kube_pod_status_phase{%s} == 1`, s.matchers(`phase="Running"`))
	if !s.ownerJoin {
		running = fmt.Sprintf(`time() - timestamp(container_memory_working_set_bytes{%s}) < 60`, s.matchers(containerMatchers...))
	}
	return fmt.Sprintf(`%d * sum(%s)`, int(podSecondsStep.Seconds()),
		s.scope(fmt.Sprintf(`count_over_time((max by (namespace, pod) (%s))[%s:%s])`, running, s.window, formatDuration(podSecondsStep))))
}

var containerMatchers = []string{`container!=""`, `container!="POD"`}

// GetRuns implements metrics.RunReader. The Jobs and their pods come from
// kube-state-metrics, or else from the names of the pods in cAdvisor's metrics.
func (c *Client) GetRuns(ctx context.Context, namespace string, w Workload, window time.Duration, last int) (*metrics.RunHistory, error) {
	sel, err := c.newRunSelector(namespace, w, window)
	if err != nil {
		return nil, err
	}
	now := c.now()
	jobs, err := c.jobs(ctx, sel, now, window)
	if err != nil {
		return nil, fmt.Errorf("failed to query the Jobs: %w", err)
	}
	out := &metrics.RunHistory{Highest: map[string]metrics.RunUsage{}}
	var pods []metrics.PodRecord
	if len(jobs) == 0 {
		if c.config.OwnerJoinOnly {
			return out, nil
		}
		out.PodNamesOnly, sel.ownerJoin = true, false
		pods, err = c.podsByName(ctx, sel, now, window)
		for _, p := range pods {
			for name, u := range p.Containers {
				highest := out.Highest[name]
				highest.Add(u)
				out.Highest[name] = highest
			}
		}
	} else {
		jobs = metrics.LastJobs(jobs, last)
		if pods, err = c.podsOfJobs(ctx, sel, jobs, now, window); err == nil {
			err = c.highest(ctx, sel, now, window, out.Highest)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query the usage of the runs: %w", err)
	}
	out.Runs = metrics.GroupRuns(w, jobs, pods, now.Add(-window), last)

	seconds, err := c.instantVector(ctx, sel.podSecondsQuery(), now)
	if err != nil {
		return nil, fmt.Errorf("failed to query how long the pods ran: %w", err)
	}
	if len(seconds) > 0 {
		if v, ok := signalValue(float64(seconds[0].Value)); ok {
			perDay := int64(math.Round(v / (window.Hours() / 24)))
			out.PodSecondsPerDay = &perDay
		}
	}
	return out, nil
}

// jobs returns the Jobs of the workload that existed during the window.
func (c *Client) jobs(ctx context.Context, sel runSelector, now time.Time, window time.Duration) ([]metrics.JobRecord, error) {
	values := func(expr string) (map[string]float64, error) {
		vector, err := c.instantVector(ctx, "max by (job_name) ("+sel.ofJobs(expr)+")", now)
		out := make(map[string]float64, len(vector))
		for _, s := range vector {
			if v, ok := signalValue(float64(s.Value)); ok {
				out[string(s.Metric["job_name"])] = v
			}
		}
		return out, err
	}
	created, err := values(fmt.Sprintf(`last_over_time(kube_job_created{%s}[%s])`, sel.jobMatchers(), sel.window))
	if err != nil || len(created) == 0 {
		return nil, err
	}
	existing, err := values(fmt.Sprintf(`kube_job_created{%s}`, sel.jobMatchers()))
	if err != nil {
		return nil, err
	}
	ended := map[metrics.RunState]map[string]float64{}
	for _, end := range []struct {
		state  metrics.RunState
		metric string
	}{{metrics.RunSucceeded, "kube_job_complete"}, {metrics.RunFailed, "kube_job_failed"}} {
		series := fmt.Sprintf(`%s{%s}`, end.metric, sel.jobMatchers(`condition="true"`))
		expr := fmt.Sprintf(`max_over_time(%s[%s])`, series, sel.window)
		if len(existing) > 0 && sel.workload.Pods != metrics.PodsByJob {
			// The conditions of an earlier Job with the same name don't count.
			expr = series
		}
		if ended[end.state], err = values(expr + " == 1"); err != nil {
			return nil, err
		}
	}
	out := make([]metrics.JobRecord, 0, len(created))
	for name, at := range created {
		j := metrics.JobRecord{Name: name, Created: time.Unix(int64(at), 0).UTC(), State: metrics.RunUnknown}
		_, exists := existing[name]
		switch {
		case ended[metrics.RunSucceeded][name] > 0:
			j.State = metrics.RunSucceeded
		case ended[metrics.RunFailed][name] > 0:
			j.State = metrics.RunFailed
		case exists:
			j.State = metrics.RunUnfinished
		}
		out = append(out, j)
	}
	if sel.workload.Pods == metrics.PodsByJob {
		return out, nil
	}
	earlier, err := c.earlierJobs(ctx, sel, out[0], now, window)
	if len(earlier) > 0 && len(existing) == 0 {
		out[0].State = metrics.RunUnknown
	}
	return append(out, earlier...), err
}

// earlierJobs returns the Jobs that had the same name before the last one.
func (c *Client) earlierJobs(ctx context.Context, sel runSelector, last metrics.JobRecord, now time.Time, window time.Duration) ([]metrics.JobRecord, error) {
	step := max(5*time.Minute, (window / metrics.MaxHistoryPoints).Round(time.Second))
	matrix, err := c.rangeMatrix(ctx, fmt.Sprintf(`max(max_over_time(kube_job_created{%s}[%s]))`, sel.jobMatchers(), formatDuration(step)),
		promv1.Range{Start: now.Add(-window), End: now, Step: step})
	if err != nil {
		return nil, err
	}
	var out []metrics.JobRecord
	for _, series := range matrix {
		for _, p := range series.Values {
			at := time.Unix(int64(p.Value), 0).UTC()
			seen := func(j metrics.JobRecord) bool { return j.Created.Equal(at) }
			if !seen(last) && !slices.ContainsFunc(out, seen) {
				out = append(out, metrics.JobRecord{Name: last.Name, Created: at, State: metrics.RunUnknown})
			}
		}
	}
	return out, nil
}

// podRecords collects results by pod.
type podRecords map[string]*metrics.PodRecord

func (p podRecords) of(s *model.Sample) *metrics.PodRecord {
	name := string(s.Metric["pod"])
	if p[name] == nil {
		p[name] = &metrics.PodRecord{Name: name}
	}
	return p[name]
}

// podsOfJobs returns the pods of the jobs with their usage.
func (c *Client) podsOfJobs(ctx context.Context, sel runSelector, jobs []metrics.JobRecord, now time.Time, window time.Duration) ([]metrics.PodRecord, error) {
	oldest := now
	names := map[string]bool{}
	for _, j := range jobs {
		names[j.Name] = true
		if j.Created.Before(oldest) {
			oldest = j.Created
		}
	}
	over := min(now.Sub(oldest)+time.Minute, window).Round(time.Second)
	pods := sel.scopeMatchers() + ", pod=~" + startingWith(slices.Sorted(maps.Keys(names))...)
	usage := strings.Join(append([]string{pods}, containerMatchers...), ", ")

	records := podRecords{}
	if err := c.addUsage(ctx, records.of, highestMemory(usage, over), highestCPU(usage, over, sampleStep(over, 15*time.Second, 40000)), now); err != nil {
		return nil, err
	}
	owners, err := c.instantVector(ctx, fmt.Sprintf(`max by (pod, owner_kind, owner_name) (max_over_time(kube_pod_owner{%s}[%s]))`, pods, formatDuration(over)), now)
	if err != nil {
		return nil, err
	}
	for _, s := range owners {
		r, owner := records.of(s), string(s.Metric["owner_name"])
		if s.Metric["owner_kind"] == "Job" && names[owner] {
			r.Job = owner
		} else {
			delete(records, r.Name)
		}
	}
	created, err := c.instantVector(ctx, fmt.Sprintf(`max by (pod) (max_over_time(kube_pod_created{%s}[%s]))`, pods, formatDuration(over)), now)
	if err != nil {
		return nil, err
	}
	for _, s := range created {
		if r := records[string(s.Metric["pod"])]; r != nil {
			r.Start = time.Unix(int64(s.Value), 0).UTC()
		}
	}
	out := make([]metrics.PodRecord, 0, len(records))
	for _, r := range records {
		if r.Job != "" || !c.config.OwnerJoinOnly {
			out = append(out, *r)
		}
	}
	return out, nil
}

// podsByName returns all pods with samples whose names fit the workload.
func (c *Client) podsByName(ctx context.Context, sel runSelector, now time.Time, window time.Duration) ([]metrics.PodRecord, error) {
	records := podRecords{}
	pods := sel.matchers(containerMatchers...)
	if err := c.addUsage(ctx, records.of, highestMemory(pods, window), highestCPU(pods, window, sampleStep(window, 15*time.Second, 10000)), now); err != nil {
		return nil, err
	}
	first, err := c.instantVector(ctx, fmt.Sprintf(`min by (pod) (min_over_time(timestamp(container_memory_working_set_bytes{%s})[%s:%s]))`,
		pods, sel.window, formatDuration(sampleStep(window, 15*time.Second, 40000))), now)
	if err != nil {
		return nil, err
	}
	for _, s := range first {
		records.of(s).Start = time.Unix(int64(s.Value), 0).UTC()
	}
	out := make([]metrics.PodRecord, 0, len(records))
	for _, r := range records {
		out = append(out, *r)
	}
	return out, nil
}

// addUsage adds the results of a memory and a cpu query to the records.
func (c *Client) addUsage(ctx context.Context, record func(*model.Sample) *metrics.PodRecord, memory, cpu string, now time.Time) error {
	for _, q := range []struct {
		query string
		usage func(v *float64) metrics.RunUsage
	}{
		{memory, func(v *float64) metrics.RunUsage { return metrics.RunUsage{Memory: v} }},
		{cpu, func(v *float64) metrics.RunUsage { return metrics.RunUsage{CPU: v} }},
	} {
		vector, err := c.instantVector(ctx, q.query, now)
		if err != nil {
			return err
		}
		for _, s := range vector {
			v, ok := signalValue(float64(s.Value))
			container := string(s.Metric["container"])
			if !ok || container == "" {
				continue
			}
			r := record(s)
			if r.Containers == nil {
				r.Containers = map[string]metrics.RunUsage{}
			}
			u := r.Containers[container]
			u.Add(q.usage(&v))
			r.Containers[container] = u
		}
	}
	return nil
}

// highest adds the highest usage by container over the whole window. It is only
// compared with that of the last runs, so the cpu usage can miss a short peak.
func (c *Client) highest(ctx context.Context, sel runSelector, now time.Time, window time.Duration, out map[string]metrics.RunUsage) error {
	total := &metrics.PodRecord{Containers: out}
	m := sel.matchers(containerMatchers...)
	byContainer := func(expr string) string { return "max by (container) (" + sel.scope(expr) + ")" }
	return c.addUsage(ctx, func(*model.Sample) *metrics.PodRecord { return total },
		byContainer(highestMemory(m, window)), byContainer(highestCPU(m, window, sampleStep(window, time.Minute, 10000))), now)
}

// runSignalQueries is safetyQueries for pods that end. Their counters start at
// zero, so the last value is how much was counted.
func runSignalQueries(sel runSelector) []string {
	m := sel.matchers(containerMatchers...)
	const perContainer = "max by (namespace, pod, container) "
	highest := func(metric string, extra ...string) string {
		return fmt.Sprintf(perContainer+`(max_over_time(%s{%s}[%s]))`, metric, strings.Join(append([]string{m}, extra...), ", "), sel.window)
	}
	counted := func(metric string) string {
		return fmt.Sprintf(`sum by (container) (%s)`, sel.scope(fmt.Sprintf(`sum by (namespace, pod, container) (max_over_time(%s{%s}[%s]))`, metric, m, sel.window)))
	}
	by := func(agg, expr string) string { return fmt.Sprintf(`%s by (container) (%s)`, agg, sel.scope(expr)) }

	const reason, oom = "kube_pod_container_status_terminated_reason", `reason="OOMKilled"`
	const lastReason = "kube_pod_container_status_last_terminated_reason"
	restarts := highest("kube_pod_container_status_restarts_total")
	// A container that was killed and not started again has no restart.
	ended := highest(reason, oom) + " > 0"
	restarted := fmt.Sprintf(`clamp_min(%s, 1) and on (namespace, pod, container) (%s > 0)`, restarts, highest(lastReason, oom))
	// Which of several restarts were because of memory isn't known when there is
	// another reason too.
	unclear := fmt.Sprintf(`(%s > 1) and on (namespace, pod, container) (%s > 0) and on (namespace, pod, container) (%s > 0)`,
		restarts, highest(lastReason, oom), highest(lastReason, `reason!="OOMKilled"`))
	events := highest("container_oom_events_total") + " > 0"
	anyOOM := fmt.Sprintf(`((%s) or (%s) or (%s))`, ended, restarted, events)
	memory := fmt.Sprintf(`(%s or %s) and on (namespace, pod, container) %s`,
		highest("kube_pod_container_resource_limits", `resource="memory"`), highest("kube_pod_container_resource_requests", `resource="memory"`), anyOOM)
	killedAt := fmt.Sprintf(`(%s * 0) + on (namespace, pod) group_left() max by (namespace, pod) (max_over_time(kube_pod_completion_time{%s}[%s]))`,
		anyOOM, sel.matchers(), sel.window)

	return []string{
		strings.Join([]string{
			tag(fmt.Sprintf(`100 * %s / %s`, counted("container_cpu_cfs_throttled_periods_total"), counted("container_cpu_cfs_periods_total")), signalLabel, sigThrottled),
			tag(by("avg", highest("kube_pod_container_resource_limits", `resource="cpu"`)), signalLabel, sigCPULimit),
			tag(by("max", highest("kube_pod_container_resource_requests")), signalLabel, sigRequests),
		}, " or "),
		strings.Join([]string{
			tag(by("sum", restarts), signalLabel, sigRestarts),
			tag(by("max", highest(reason)+" or "+highest(lastReason)), signalLabel, sigTerminations),
			tag(by("sum", highest("container_oom_events_total")), signalLabel, sigOOMEvents),
		}, " or "),
		strings.Join([]string{
			tag(by("sum", ended), signalLabel, sigOOMKills),
			tag(by("sum", fmt.Sprintf(`((%s) unless on (namespace, pod, container) (%s)) or ((%s) * 0 + 1)`, restarted, unclear, unclear)), signalLabel, sigOOMRestarts),
			tag(by("max", unclear), signalLabel, sigOOMUnclear),
			tag(by("max", memory), signalLabel, sigOOMMemory),
			tag(by("max", killedAt), signalLabel, sigOOMLast),
		}, " or "),
	}
}

// findOwners makes sel match the pods by name when kube-state-metrics knows no
// Job of the workload in the window.
func (c *Client) findOwners(ctx context.Context, sel *runSelector, now time.Time) error {
	if c.config.OwnerJoinOnly {
		return nil
	}
	created := fmt.Sprintf(`count(%s)`, sel.ofJobs(fmt.Sprintf(`last_over_time(kube_job_created{%s}[%s])`, sel.jobMatchers(), sel.window)))
	known, err := c.instantVector(ctx, created, now)
	if err != nil {
		return fmt.Errorf("failed to query the Jobs: %w", err)
	}
	sel.ownerJoin = len(known) > 0
	return nil
}

// runGapLookback is how long the samples of a pod can be missing until its run
// is taken for two.
const runGapLookback = 24 * time.Hour

// runSeriesQueries is usageSeriesQueries for pods that end, see
// metrics.RunSampling. The pods are aggregated first, so that runs that follow
// each other don't add up. resumed is for metrics.UsageSeries.MarkGaps.
func (c *Client) runSeriesQueries(
	ctx context.Context, namespace string, w Workload, containerName, resourceType, agg string, window, step time.Duration,
) (usage, podCount, resumed string, err error) {
	sel, err := c.newRunSelector(namespace, w, window)
	if err != nil {
		return "", "", "", err
	}
	if err := c.findOwners(ctx, &sel, c.now()); err != nil {
		return "", "", "", err
	}
	// The owners are looked up at every sample, near the pod's own samples.
	sel.window = formatDuration(UsageRateWindow)

	every, recent := metrics.RunSampling(step)
	container := sel.matchers("container=" + promString(containerName))
	series := fmt.Sprintf(`container_memory_working_set_bytes{%s}`, container)
	expr := fmt.Sprintf(`max_over_time(%s[%s])`, series, formatDuration(recent))
	if resourceType == ResourceTypeCPU {
		// Like highestCPU, but irate() alone goes on for minutes after a pod ended.
		series = fmt.Sprintf(`container_cpu_usage_seconds_total{%s}`, container)
		expr = fmt.Sprintf(`irate(%s[%s]) and last_over_time(%s[%s])`, series, sel.window, series, formatDuration(recent))
	}
	perPod := func(expr string) string { return "max by (namespace, pod) (" + sel.scope(expr) + ")" }
	highest := func(f string) string {
		return fmt.Sprintf(`max_over_time((%s(%s))[%s:%s])`, f, perPod(expr), formatDuration(step), formatDuration(every))
	}
	usage, podCount = highest(agg), highest("count")

	// A pod can be deleted before the step it ended in is over.
	sel.window = formatDuration(max(step, UsageRateWindow))
	sampled := perPod(fmt.Sprintf(`last_over_time(%s[%s])`, series, formatDuration(step)))
	resumed = fmt.Sprintf(`count(%s and on (namespace, pod) last_over_time(%s[%s] offset %s)) or count(%s) * 0`,
		sampled, series, formatDuration(runGapLookback), formatDuration(step), sampled)
	return usage, podCount, resumed, nil
}

// GetRunSignals implements metrics.RunReader.
func (c *Client) GetRunSignals(ctx context.Context, namespace string, w Workload, window time.Duration) (map[string]metrics.SafetySignals, error) {
	sel, err := c.newRunSelector(namespace, w, window)
	if err != nil {
		return nil, err
	}
	now := c.now()
	if err := c.findOwners(ctx, &sel, now); err != nil {
		return nil, err
	}
	values := map[string]map[string]float64{}
	for _, query := range runSignalQueries(sel) {
		if err := c.addSignals(ctx, query, now, values); err != nil {
			return nil, fmt.Errorf("failed to query throttling and OOM kills: %w", err)
		}
	}
	out := make(map[string]metrics.SafetySignals, len(values))
	for name, v := range values {
		if kills := v[sigOOMKills] + v[sigOOMRestarts]; kills > 0 {
			v[sigOOMKills] = kills
		}
		s := safetySignals(v)
		// Without a restart, only the reason tells that a container was killed.
		_, reasons := v[sigTerminations]
		_, events := v[sigOOMEvents]
		if s.OOMKills = nil; reasons || events {
			s.OOMKills = replicaCount(math.Max(v[sigOOMKills], v[sigOOMEvents]))
		}
		out[name] = s
	}
	return out, nil
}
