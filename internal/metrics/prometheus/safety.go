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
	"math"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.SafetySignalReader = (*Client)(nil)

// signalLabel names the sub-result of a safety signal query.
const signalLabel = "sartor_signal"

const (
	sigThrottled    = "throttled_percent"
	sigCPULimit     = "cpu_limit"
	sigOldest       = "oldest_sample"
	sigRestarts     = "restarts"
	sigOOMKills     = "oom_kills"
	sigOOMRestarts  = "oom_restarts"
	sigOOMPossible  = "oom_possible"
	sigOOMUnclear   = "oom_unclear"
	sigOOMEvents    = "oom_events"
	sigOOMLast      = "oom_last"
	sigOOMAt        = "oom_at"
	sigOOMMemory    = "oom_memory"
	sigTerminations = "termination_reasons"
	sigRequests     = "requests"

	// The sums that the averages of several parts of a window are made of.
	sigThrottledPeriods = "throttled_periods"
	sigPeriods          = "periods"
	sigCPULimitSum      = "cpu_limit_sum"
	sigCPULimitSteps    = "cpu_limit_steps"
)

// newPodSeconds is the age up to which a pod without an earlier sample counts
// its restarts from zero. Older pods only miss samples because of a scrape
// gap, and must not count their whole history again.
const newPodSeconds = 600

const (
	// killStep is the distance of the points at which safetyQueries looks for the
	// restarts because of memory. The first restarts of a container are 10 and 20
	// seconds apart, so a longer one can miss a kill.
	killStep = 15 * time.Second
	// scrapeDelay is how long after a kill its restart can be scraped.
	scrapeDelay = time.Minute
)

// safetyQueries returns the query of the cAdvisor signals (throttling, data
// coverage) and the one of the kube-state-metrics signals (OOM kills,
// restarts, CPU limit). They look at every 5-minute step of window, so pods
// that no longer exist count too. What counts restarts and OOM kills takes in
// all samples of a step, because a pod or a reason can come and go within it,
// and a scrape can fail.
//
// The state query only tells whether there can be an OOM kill. The oom queries
// tell how many there were, when the last one was and how much memory the pod
// had. They are separate because they read much more, and because backends limit
// the query length.
//
// In a part of a window, usage and state have the sums instead of the averages.
func safetyQueries(sel podSelector, window time.Duration, part bool) (usage, state string, oom []string) {
	over := func(fn, expr string) string {
		return fmt.Sprintf(`%s((%s)[%s:5m])`, fn, expr, formatDuration(window))
	}
	byContainer := func(agg, perPod string) string {
		return fmt.Sprintf(`%s by (container) (%s)`, agg, sel.scope(perPod))
	}
	// A pod can be deleted before the step it was in is over.
	recent := sel
	recent.ownedWithin = 5 * time.Minute
	recentByContainer := func(agg, perPod string) string {
		return fmt.Sprintf(`%s by (container) (%s)`, agg, recent.scope(perPod))
	}
	m := sel.matchers(`container!=""`, `container!="POD"`)
	sum := func(metric string) string {
		return over("sum_over_time", byContainer("sum", fmt.Sprintf(`rate(%s{%s}[5m])`, metric, m)))
	}
	const perPod = "max by (namespace, pod, container) "
	_, podMem := podUsageExprs(sel)
	throttled, periods := sum("container_cpu_cfs_throttled_periods_total"), sum("container_cpu_cfs_periods_total")
	throttling := tag(fmt.Sprintf(`100 * %s / %s`, throttled, periods), signalLabel, sigThrottled)
	if part {
		throttling = tag(throttled, signalLabel, sigThrottledPeriods) + " or " + tag(periods, signalLabel, sigPeriods)
	}
	usage = strings.Join([]string{
		throttling,
		tag(over("min_over_time", fmt.Sprintf(`max by (container) (%s) * 0 + time()`, podMem)), signalLabel, sigOldest),
	}, " or ")

	restarts := newCounter("kube_pod_container_status_restarts_total", "uid", m, sel.matchers())
	events := newCounter("container_oom_events_total", "id", m, sel.matchers())
	// A cgroup that is new in a pod that isn't counts from zero.
	events.base += fmt.Sprintf(` or (%s * 0 and on (namespace, pod, container) %s)`, events.now, events.before)

	oomKilled := fmt.Sprintf(`kube_pod_container_status_last_terminated_reason{%s, reason="OOMKilled"}`, m)
	possible := fmt.Sprintf(`(%s > 0) and (%s(max_over_time(%s[5m])) > 0)`, restarts.grown(), restarts.by, oomKilled)
	memory := func(kind string) string {
		return fmt.Sprintf(perPod+`(max_over_time(kube_pod_container_resource_%s{%s, resource="memory"}[5m]))`, kind, m)
	}
	cpuLimit := byContainer("max", fmt.Sprintf(perPod+`(kube_pod_container_resource_limits{%s, resource="cpu"})`, m))
	limit := tag(over("avg_over_time", cpuLimit), signalLabel, sigCPULimit)
	if part {
		limit = tag(over("sum_over_time", cpuLimit), signalLabel, sigCPULimitSum) + " or " + tag(over("count_over_time", cpuLimit), signalLabel, sigCPULimitSteps)
	}
	state = strings.Join([]string{
		tag(over("sum_over_time", recentByContainer("sum", restarts.grown())), signalLabel, sigRestarts),
		tag(over("count_over_time", recentByContainer("max", fmt.Sprintf(perPod+`(max_over_time(kube_pod_container_status_last_terminated_reason{%s}[5m]))`, m))), signalLabel, sigTerminations),
		tag(over("count_over_time", recentByContainer("max", possible)), signalLabel, sigOOMPossible),
		tag(over("sum_over_time", recentByContainer("sum", events.grown())), signalLabel, sigOOMEvents),
		limit,
		tag(over("count_over_time", byContainer("max", fmt.Sprintf(perPod+`(kube_pod_container_resource_requests{%s})`, m))), signalLabel, sigRequests),
	}, " or ")

	// The reason stays until the container ends again, so it can be that of a kill in
	// an earlier step. A kill in this one has it together with a higher count. Both
	// are from the same scrape, so only the reason is ignored: another replica of
	// kube-state-metrics can be late.
	highest := func(metric, set string) string {
		return fmt.Sprintf(`%s(max_over_time((%s{%s} %s ignoring (reason) (%s > 0))[5m:%s]))`, restarts.by, metric, m, set, oomKilled, formatDuration(killStep))
	}
	killed := fmt.Sprintf(`(%s > (%s))`, highest(restarts.metric, "and"), restarts.base)
	// Which of several restarts were because of memory isn't known when one of them
	// had another reason or none, so only one counts.
	mixed := fmt.Sprintf(`((%s > 1) and (%s > (%s)))`, restarts.grown(), highest(restarts.metric, "unless"), restarts.base)
	kills := fmt.Sprintf(`((%s unless %s) or (%s * 0 + 1)) and %s`, restarts.grown(), mixed, mixed, killed)
	anyOOM := fmt.Sprintf(`(%s or (%s > 0))`, killed, events.grown())
	oom = []string{
		tag(over("sum_over_time", recentByContainer("sum", kills)), signalLabel, sigOOMKills),
		tag(over("count_over_time", recentByContainer("max", mixed+` and `+killed)), signalLabel, sigOOMUnclear),
		tag(over("max_over_time", recentByContainer("max", anyOOM)+` * 0 + time()`), signalLabel, sigOOMLast) + " or " +
			tag(over("max_over_time", recentByContainer("max", highest("kube_pod_container_status_last_terminated_timestamp", "and"))), signalLabel, sigOOMAt),
		tag(over("max_over_time", recentByContainer("max", fmt.Sprintf(`(%s or %s) and on (namespace, pod, container) %s`,
			memory("limits"), memory("requests"), anyOOM))), signalLabel, sigOOMMemory),
	}
	return usage, state, oom
}

// counter counts something per container in steps of 5 minutes.
type counter struct {
	metric string
	// by aggregates over the replicas of the exporter.
	by string
	// now is the highest count in the step, before that in the step before, and base
	// what it began with.
	now, before, base string
}

// newCounter returns the counter of metric. Its series with another value of the
// label id count on their own, because they begin at zero.
func newCounter(metric, id, containers, pods string) counter {
	c := counter{metric: metric, by: fmt.Sprintf("max by (namespace, pod, container, %s) ", id)}
	c.now = fmt.Sprintf(`%s(max_over_time(%s{%s}[5m]))`, c.by, metric, containers)
	c.before = fmt.Sprintf(`%s(max_over_time(%s{%s}[5m] offset 5m))`, c.by, metric, containers)
	newPod := fmt.Sprintf(`(time() - max by (namespace, pod) (max_over_time(kube_pod_created{%s}[5m])) < %d)`, pods, newPodSeconds)
	c.base = fmt.Sprintf(`%s or (%s * 0 and on (namespace, pod) %s)`, c.before, c.now, newPod)
	return c
}

// grown is by how much the count grew in the step. It avoids increase(), which
// extrapolates to fractions.
func (c counter) grown() string {
	return fmt.Sprintf(`clamp_min(%s - (%s), 0)`, c.now, c.base)
}

type period struct {
	end    time.Time
	length time.Duration
}

// days splits a window into days that end at a step of safetyQueries, except the
// last one, so that each step is in exactly one of them.
func days(at time.Time, window time.Duration) []period {
	start := at.Add(-window)
	var out []period
	for end := at; ; {
		from := end.Add(-24 * time.Hour).Truncate(5 * time.Minute)
		if !from.After(start) {
			return append(out, period{end, end.Sub(start)})
		}
		// The step at from belongs to the day before. Prometheus 2 would count it
		// for both.
		out = append(out, period{end, end.Sub(from) - time.Second})
		end = from
	}
}

// addOOMKills adds the signals of the oom queries. It asks for a day at a time,
// because Prometheus limits how many samples a query can hold, and all of them
// together would reach that for a workload with many pods. After an error, values
// has what was found until then.
func (c *Client) addOOMKills(ctx context.Context, sel podSelector, at time.Time, window time.Duration, values map[string]map[string]float64) error {
	events := false
	for _, v := range values {
		events = events || v[sigOOMEvents] > 0
	}
	var length time.Duration
	for _, day := range days(at, window) {
		var unfinished map[string]map[string]float64
		err := metrics.ReadInParts(ctx, day.length, &length, func(before, part time.Duration) error {
			_, _, queries := safetyQueries(sel, part, part < day.length)
			found := map[string]map[string]float64{}
			for i, q := range queries {
				if err := c.addSignals(ctx, q, partEnd(day.end, before, part, day.length), found); err != nil {
					unfinished = found
					return err
				}
				// The first one tells whether there is anything to ask in this time.
				if i == 0 && len(found) == 0 && !events {
					break
				}
			}
			addPart(values, found)
			return nil
		})
		if err != nil {
			addPart(values, unfinished)
			return err
		}
		if length >= day.length {
			// The first day can be short, and that isn't the most that can be read.
			length = 0
		}
	}
	return nil
}

// partEnd returns when a part of a window ends that ends at the given time.
func partEnd(at time.Time, before, part, window time.Duration) time.Time {
	if part >= window {
		return at
	}
	return offStep(at).Add(-before)
}

// addPart adds the signals of a part of the window to those of the others.
func addPart(values, part map[string]map[string]float64) {
	for name, signals := range part {
		if values[name] == nil {
			values[name] = map[string]float64{}
		}
		for signal, v := range signals {
			old, ok := values[name][signal]
			switch signal {
			case sigOOMLast, sigOOMAt, sigOOMMemory:
				v = math.Max(old, v)
			case sigOldest:
				if ok {
					v = math.Min(old, v)
				}
			default:
				v += old
			}
			values[name][signal] = v
		}
	}
}

// readSafety reads one of the queries of safetyQueries, in parts if it has to. length is as
// for metrics.ReadInParts.
func (c *Client) readSafety(ctx context.Context, sel podSelector, at time.Time, window time.Duration, length *time.Duration,
	values map[string]map[string]float64, pick func(usage, state string) string) error {
	err := metrics.ReadInParts(ctx, window, length, func(before, part time.Duration) error {
		usage, state, _ := safetyQueries(sel, part, part < window)
		found := map[string]map[string]float64{}
		if err := c.addSignals(ctx, pick(usage, state), partEnd(at, before, part, window), found); err != nil {
			return err
		}
		addPart(values, found)
		return nil
	})
	if err != nil {
		return err
	}
	for _, v := range values {
		if throttled, ok := v[sigThrottledPeriods]; ok && v[sigPeriods] > 0 {
			v[sigThrottled] = 100 * throttled / v[sigPeriods]
		}
		if v[sigCPULimitSteps] > 0 {
			v[sigCPULimit] = v[sigCPULimitSum] / v[sigCPULimitSteps]
		}
	}
	return nil
}

// GetSafetySignals implements metrics.SafetySignalReader. OOM kills are
// restarts whose termination reason is OOMKilled, or cAdvisor's OOM events
// when those report more: they include processes killed inside a container
// that kept running. When one of their queries fails, it returns the others with the
// error.
func (c *Client) GetSafetySignals(ctx context.Context, namespace string, workload Workload, window time.Duration) (map[string]metrics.SafetySignals, error) {
	if window <= 0 {
		return nil, fmt.Errorf("window must be positive")
	}
	sel, err := c.newSelector(ctx, namespace, workload)
	if err != nil {
		return nil, err
	}
	at := c.now().Truncate(time.Second)
	values := map[string]map[string]float64{}
	var length time.Duration
	if err := c.readSafety(ctx, sel, at, window, &length, values, func(usage, _ string) string { return usage }); err != nil {
		return nil, fmt.Errorf("failed to query CPU throttling: %w", err)
	}
	if err := c.readSafety(ctx, sel, at, window, &length, values, func(_, state string) string { return state }); err != nil {
		return nil, fmt.Errorf("failed to query OOM kills and restarts: %w", err)
	}
	var failed error
	for _, v := range values {
		if v[sigOOMPossible] > 0 || v[sigOOMEvents] > 0 {
			if err := c.addOOMKills(ctx, sel, at, window, values); err != nil {
				failed = fmt.Errorf("failed to query the OOM kills: %w", err)
			}
			break
		}
	}
	out := make(map[string]metrics.SafetySignals, len(values))
	for name, v := range values {
		s := safetySignals(v)
		if failed != nil && s.OOMKills != nil && (v[sigOOMPossible] > 0 || v[sigOOMEvents] > 0) {
			// Possible isn't certain: an error can follow a kill from before the window.
			if s.OOMKillsAtLeast = *s.OOMKills > 0; !s.OOMKillsAtLeast {
				s.OOMKills = nil
			}
		}
		out[name] = s
	}
	return out, failed
}

// addSignals adds the sub-results of query to values, by container and signal.
func (c *Client) addSignals(ctx context.Context, query string, at time.Time, values map[string]map[string]float64) error {
	vector, err := c.instantVector(ctx, query, at)
	if err != nil {
		return err
	}
	for _, s := range vector {
		name, signal := string(s.Metric["container"]), string(s.Metric[signalLabel])
		v, ok := signalValue(float64(s.Value))
		if name == "" || signal == "" || !ok {
			continue
		}
		if values[name] == nil {
			values[name] = map[string]float64{}
		}
		values[name][signal] = v
	}
	return nil
}

// safetySignals converts the sub-results of one container.
func safetySignals(v map[string]float64) metrics.SafetySignals {
	value := func(signal string) *float64 {
		if x, ok := v[signal]; ok {
			return &x
		}
		return nil
	}
	at := func(signal string) *time.Time {
		if x, ok := v[signal]; ok {
			return sampleTime(x)
		}
		return nil
	}
	out := metrics.SafetySignals{
		ThrottledPercent: value(sigThrottled),
		CPULimit:         value(sigCPULimit),
		LastOOMKill:      at(sigOOMLast),
		OOMKillMemory:    value(sigOOMMemory),
		OldestSample:     at(sigOldest),
	}
	if p := out.ThrottledPercent; p != nil {
		*p = math.Min(*p, 100)
	}
	// kube-state-metrics reports requests and limits together, so requests
	// without a CPU limit mean that there is none.
	if _, ok := v[sigRequests]; ok && out.ThrottledPercent == nil && out.CPULimit == nil {
		out.ThrottledPercent, out.NoCPULimit = new(float64), true
	}

	// The step tells when a container was killed to within five minutes. Only newer
	// versions of kube-state-metrics know the exact time, and not that of a process
	// that was killed in a container that kept running.
	if exact, last := at(sigOOMAt), out.LastOOMKill; exact != nil && last != nil && !exact.After(*last) && last.Sub(*exact) < 5*time.Minute+scrapeDelay {
		out.LastOOMKill = exact
	}

	restarts, restartsKnown := v[sigRestarts]
	if restartsKnown {
		out.Restarts = replicaCount(restarts)
	}
	kills, events := v[sigOOMKills], v[sigOOMEvents]
	_, eventsKnown := v[sigOOMEvents]
	_, reasonsKnown := v[sigTerminations]
	// Restarts without any termination reason mean that the backend does not
	// collect the reason, not that there was no OOM kill.
	if eventsKnown || (restartsKnown && (restarts == 0 || reasonsKnown)) {
		out.OOMKills = replicaCount(math.Max(kills, events))
		out.OOMKillsAtLeast = v[sigOOMUnclear] > 0
	}
	return out
}
