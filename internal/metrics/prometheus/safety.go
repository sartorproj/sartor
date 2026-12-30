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
	sigOOMEvents    = "oom_events"
	sigOOMLast      = "oom_last"
	sigOOMMemory    = "oom_memory"
	sigTerminations = "termination_reasons"
	sigRequests     = "requests"
)

// newPodSeconds is the age up to which a pod without an earlier sample counts
// its restarts from zero. Older pods only miss samples because of a scrape
// gap, and must not count their whole history again.
const newPodSeconds = 600

// safetyQueries returns the query of the cAdvisor signals (throttling, data
// coverage) and the one of the kube-state-metrics signals (OOM kills,
// restarts, CPU limit). They look at every 5-minute step of window, so pods
// that no longer exist count too. The oom query adds when the last OOM kill
// was and how much memory the pod had. It is separate because it is only
// needed after an OOM kill, and because backends limit the query length.
func safetyQueries(sel podSelector, window time.Duration) (usage, state, oom string) {
	over := func(fn, expr string) string {
		return fmt.Sprintf(`%s((%s)[%s:5m])`, fn, expr, formatDuration(window))
	}
	byContainer := func(agg, perPod string) string {
		return fmt.Sprintf(`%s by (container) (%s)`, agg, sel.scope(perPod))
	}
	m := sel.matchers(`container!=""`, `container!="POD"`)
	sum := func(metric string) string {
		return over("sum_over_time", byContainer("sum", fmt.Sprintf(`rate(%s{%s}[5m])`, metric, m)))
	}
	const perPod = "max by (namespace, pod, container) "
	_, podMem := podUsageExprs(sel)
	usage = strings.Join([]string{
		tag(fmt.Sprintf(`100 * %s / %s`, sum("container_cpu_cfs_throttled_periods_total"), sum("container_cpu_cfs_periods_total")), signalLabel, sigThrottled),
		tag(over("min_over_time", fmt.Sprintf(`max by (container) (%s) * 0 + time()`, podMem)), signalLabel, sigOldest),
	}, " or ")

	// increments is how much a counter grew since the previous step. It avoids
	// increase(), which extrapolates to fractions.
	increments := func(metric string) string {
		now := fmt.Sprintf(perPod+`(%s{%s})`, metric, m)
		before := fmt.Sprintf(perPod+`(%s{%s} offset 5m)`, metric, m)
		newPod := fmt.Sprintf(`(time() - max by (namespace, pod) (kube_pod_created{%s}) < %d)`, sel.matchers(), newPodSeconds)
		return fmt.Sprintf(`clamp_min(%s - (%s or (%s * 0 and on (namespace, pod) %s)), 0)`, now, before, now, newPod)
	}
	restarts := increments("kube_pod_container_status_restarts_total")
	kills := fmt.Sprintf(`(%s > 0) * on (namespace, pod, container) (`+perPod+`(kube_pod_container_status_last_terminated_reason{%s, reason="OOMKilled"}) > 0)`, restarts, m)
	events := increments("container_oom_events_total")
	anyOOM := fmt.Sprintf(`((%s) or (%s > 0))`, kills, events)
	memory := func(kind string) string {
		return fmt.Sprintf(perPod+`(kube_pod_container_resource_%s{%s, resource="memory"})`, kind, m)
	}
	state = strings.Join([]string{
		tag(over("sum_over_time", byContainer("sum", restarts)), signalLabel, sigRestarts),
		tag(over("count_over_time", byContainer("max", fmt.Sprintf(perPod+`(kube_pod_container_status_last_terminated_reason{%s})`, m))), signalLabel, sigTerminations),
		tag(over("sum_over_time", byContainer("sum", kills)), signalLabel, sigOOMKills),
		tag(over("sum_over_time", byContainer("sum", events)), signalLabel, sigOOMEvents),
		tag(over("avg_over_time", byContainer("max", fmt.Sprintf(perPod+`(kube_pod_container_resource_limits{%s, resource="cpu"})`, m))), signalLabel, sigCPULimit),
		tag(over("count_over_time", byContainer("max", fmt.Sprintf(perPod+`(kube_pod_container_resource_requests{%s})`, m))), signalLabel, sigRequests),
	}, " or ")
	oom = strings.Join([]string{
		tag(over("max_over_time", byContainer("max", anyOOM)+` * 0 + time()`), signalLabel, sigOOMLast),
		tag(over("max_over_time", byContainer("max", fmt.Sprintf(`(%s or %s) and on (namespace, pod, container) %s`,
			memory("limits"), memory("requests"), anyOOM))), signalLabel, sigOOMMemory),
	}, " or ")
	return usage, state, oom
}

// GetSafetySignals implements metrics.SafetySignalReader. OOM kills are
// restarts whose termination reason is OOMKilled, or cAdvisor's OOM events
// when those report more: they include processes killed inside a container
// that kept running.
func (c *Client) GetSafetySignals(ctx context.Context, namespace string, workload Workload, window time.Duration) (map[string]metrics.SafetySignals, error) {
	if window <= 0 {
		return nil, fmt.Errorf("window must be positive")
	}
	sel, err := c.newSelector(ctx, namespace, workload)
	if err != nil {
		return nil, err
	}
	usageQ, stateQ, oomQ := safetyQueries(sel, window)
	at := time.Now()
	values := map[string]map[string]float64{}
	collect := func(what, query string) error {
		if err := c.addSignals(ctx, query, at, values); err != nil {
			return fmt.Errorf("failed to query %s: %w", what, err)
		}
		return nil
	}
	if err := collect("CPU throttling", usageQ); err != nil {
		return nil, err
	}
	if err := collect("OOM kills and restarts", stateQ); err != nil {
		return nil, err
	}
	for _, v := range values {
		if v[sigOOMKills] > 0 || v[sigOOMEvents] > 0 {
			if err := collect("the last OOM kill", oomQ); err != nil {
				return nil, err
			}
			break
		}
	}
	out := make(map[string]metrics.SafetySignals, len(values))
	for name, v := range values {
		out[name] = safetySignals(v)
	}
	return out, nil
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
	}
	return out
}
