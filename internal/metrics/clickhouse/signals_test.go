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
	"cmp"
	"fmt"
	"maps"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

// forEachNaming runs f with a database of the preset's schema.
func forEachNaming(t *testing.T, f func(t *testing.T, n naming, database string)) {
	for _, n := range namings {
		t.Run(n.preset, func(t *testing.T) { f(t, n, newDatabase(t, schemaOf(n.preset))) })
	}
}

func TestGetScalingSignals(t *testing.T) {
	forEachNaming(t, func(t *testing.T, n naming, database string) {
		const window = 2 * time.Hour
		samples := n.usage("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app", 0.25, 100*mib, window+5*time.Minute)
		samples = append(samples, n.usage("apps", "example-api", "example-api-5d4f8c7b9-hjklm", "app", 0.5, 60*mib, 90*time.Minute)...)
		resource, attributes := n.container("apps", "example-api", "", "")
		everyScrape(window+5*time.Minute, func(at time.Time, seconds float64) {
			replicas := 4.0
			if seconds < 1800 {
				replicas = 2
			}
			samples = append(samples, sample{n.replicas, resource, attributes.with(attrs{"deployment": "example-api"}), at, replicas, 0})
		})
		insert(t, database, samples)
		c := newTestClient(t, Config{Database: database, Preset: n.preset})

		got, err := c.GetScalingSignals(t.Context(), "apps", exampleAPI, window)
		require.NoError(t, err)
		require.Contains(t, got.Containers, "app")
		cpu, memory := got.Containers["app"].CPU, got.Containers["app"].Memory
		assert.InDelta(t, 0.5, *cpu.P50, 1e-6)
		assert.InDelta(t, 0.5, *cpu.Max, 1e-6)
		assert.InDelta(t, 0.75, *cpu.TotalMedian, 1e-6)
		assert.InDelta(t, 100*mib, *memory.P50, 1)
		assert.InDelta(t, 100*mib, *memory.Max, 1)
		assert.InDelta(t, 160*mib, *memory.TotalMedian, 1)
		assert.Equal(t, metrics.ReplicaHistory{Min: new(2.0), Median: new(4.0), Max: new(4.0)}, got.Replicas)

		got, err = c.GetScalingSignals(t.Context(), "apps", metrics.Workload{Kind: metrics.KindDeployment, Name: "absent"}, window)
		require.NoError(t, err)
		assert.Equal(t, &metrics.ScalingSignals{Containers: map[string]metrics.UsageSignals{}}, got, "no history is unknown, not zero")
		_, err = c.GetScalingSignals(t.Context(), "apps", exampleAPI, 0)
		assert.ErrorContains(t, err, "window must be positive")
	})
}

// containerState is what is reported about a container at one time. Zero
// requests and limits are not set.
type containerState struct {
	pod, uid, name         string
	created                time.Time
	restarts               int
	reason                 string // of the last termination
	cpuRequest, cpuLimit   float64
	memRequest, memLimit   float64
	throttled, periods     float64 // counters
	oomEvents              float64 // only in cAdvisor, from 1 so that 0 is not reported
	containerID, collector string
}

func (n naming) state(s containerState, at time.Time) []sample {
	var out []sample
	if n.preset != PresetPrometheusNames {
		resource, _ := n.container("apps", "example-api", s.pod, s.name)
		resource = resource.with(attrs{"k8s.pod.uid": s.uid, "k8s.container.status.last_terminated_reason": s.reason, "collector": s.collector})
		if !s.created.IsZero() {
			resource["k8s.pod.start_time"] = s.created.UTC().Format(time.RFC3339)
		}
		for metric, v := range map[string]float64{"cpu_request": s.cpuRequest, "cpu_limit": s.cpuLimit, "memory_request": s.memRequest, "memory_limit": s.memLimit} {
			if v > 0 {
				out = append(out, sample{"k8s.container." + metric, resource, nil, at, v, 0})
			}
		}
		if s.periods > 0 {
			out = append(out, n.cfs(s.pod, s.name, "1", at, s.throttled, s.periods)...)
		}
		return append(out, sample{"k8s.container.restarts", resource, nil, at, float64(s.restarts), 0})
	}
	scrape := attrs{"service.name": "scrape"}
	pod := attrs{"namespace": "apps", "pod": s.pod, "instance": s.collector}
	container := pod.with(attrs{"container": s.name})
	add := func(metric string, attributes attrs, v float64, temporality int) {
		out = append(out, sample{metric, scrape, attributes, at, v, temporality})
	}
	for _, r := range []struct {
		metric, resource string
		v                float64
	}{
		{"requests", "cpu", s.cpuRequest}, {"limits", "cpu", s.cpuLimit}, {"requests", "memory", s.memRequest}, {"limits", "memory", s.memLimit},
	} {
		if r.v > 0 {
			add("kube_pod_container_resource_"+r.metric, container.with(attrs{"uid": s.uid, "resource": r.resource}), r.v, 0)
		}
	}
	add("kube_pod_container_status_restarts_total", container.with(attrs{"uid": s.uid}), float64(s.restarts), cumulative)
	if s.reason != "" {
		add("kube_pod_container_status_last_terminated_reason", container.with(attrs{"uid": s.uid, "reason": s.reason}), 1, 0)
	}
	if !s.created.IsZero() {
		add("kube_pod_created", pod.with(attrs{"uid": s.uid}), float64(s.created.Unix()), 0)
	}
	if s.periods > 0 {
		out = append(out, n.cfs(s.pod, s.name, "1", at, s.throttled, s.periods)...)
	}
	if s.oomEvents > 0 {
		add("container_oom_events_total", container.with(attrs{"id": s.containerID}), s.oomEvents-1, cumulative)
	}
	return out
}

// cfs returns the CPU period counters of a cgroup as the prometheus receiver
// writes them for cAdvisor's metrics.
func (n naming) cfs(pod, container, cgroup string, at time.Time, throttled, periods float64) []sample {
	resource := attrs{"service.name": "cadvisor", "service.instance.id": "node-a:10250", "url.scheme": "https"}
	attributes := attrs{"namespace": "apps", "pod": pod, "id": "/kubepods.slice/" + pod + "/" + cgroup, "image": "registry.example.com/app:1", "name": cgroup}
	if container != "" {
		attributes["container"] = container
	}
	return []sample{
		{"container_cpu_cfs_periods_total", resource, attributes, at, periods, cumulative},
		{"container_cpu_cfs_throttled_periods_total", resource, attributes, at, throttled, cumulative},
	}
}

func TestSafetySignals_Restarts(t *testing.T) {
	const (
		window = 2 * time.Hour
		old    = 10 * 24 * time.Hour
	)
	ago := func(d time.Duration) time.Time { return testNow.Add(-d) }
	base := func(name string, created time.Duration) containerState {
		return containerState{
			pod: "example-api-5d4f8c7b9-bcdfg", uid: "a", name: name, created: ago(created), restarts: 3, reason: "Error", memRequest: 50 * mib, memLimit: 100 * mib,
		}
	}
	// The state of a container at a time; false when there is none.
	containers := map[string]func(at time.Time) (containerState, bool){
		"quiet": func(time.Time) (containerState, bool) { return base("quiet", old), true },
		"killed": func(at time.Time) (containerState, bool) {
			s := base("killed", old)
			switch {
			case !at.Before(ago(30 * time.Minute)):
				s.restarts, s.memLimit = 5, 300*mib
			case !at.Before(ago(time.Hour)):
				s.restarts, s.reason, s.memLimit = 4, "OOMKilled", 200*mib
			}
			return s, true
		},
		"no-reason": func(at time.Time) (containerState, bool) {
			s := base("no-reason", old)
			s.reason = ""
			if at.After(ago(time.Hour)) {
				s.restarts++
			}
			return s, true
		},
		"new-pod": func(at time.Time) (containerState, bool) {
			s := base("new-pod", 40*time.Minute)
			s.pod, s.uid = "example-api-5d4f8c7b9-hjklm", "b"
			s.restarts, s.reason, s.memLimit = 2, "OOMKilled", 0
			return s, at.After(ago(40 * time.Minute))
		},
		// Nothing was reported about this pod for a while.
		"gap": func(at time.Time) (containerState, bool) {
			s := base("gap", old)
			s.pod, s.uid = "example-api-5d4f8c7b9-klmnp", "c"
			s.oomEvents = 4
			return s, at.After(ago(40 * time.Minute))
		},
		"replaced": func(at time.Time) (containerState, bool) {
			s := base("replaced", old)
			s.pod = "example-api-5d4f8c7b9-pqrst"
			if at.After(ago(time.Hour)) {
				s.uid, s.created, s.restarts, s.reason = "d", ago(time.Hour), 0, ""
			}
			return s, true
		},
		// A process is killed twice, in two containers that keep running.
		"events": func(at time.Time) (containerState, bool) {
			s := base("events", old)
			s.restarts, s.reason, s.oomEvents, s.containerID = 0, "", 1, "first"
			if at.After(ago(50 * time.Minute)) {
				s.oomEvents = 2
			}
			if at.After(ago(40 * time.Minute)) {
				s.oomEvents, s.containerID = 1, "second"
			}
			if at.After(ago(20 * time.Minute)) {
				s.oomEvents = 2
			}
			return s, true
		},
	}
	forEachNaming(t, func(t *testing.T, n naming, database string) {
		var samples []sample
		everyScrape(window, func(at time.Time, _ float64) {
			for _, state := range containers {
				// The second collector is late.
				for i, collector := range []string{"a", "b"} {
					if s, ok := state(at.Add(-time.Duration(i) * 45 * time.Second)); ok {
						s.collector = collector
						samples = append(samples, n.state(s, at.Add(time.Duration(i)*10*time.Second))...)
					}
				}
			}
		})
		insert(t, database, samples)
		got, err := newTestClient(t, Config{Database: database, Preset: n.preset}).GetSafetySignals(t.Context(), "apps", exampleAPI, window)
		require.NoError(t, err)

		none := metrics.SafetySignals{OOMKills: new(int32(0)), Restarts: new(int32(0))}
		events := none
		if n.preset == PresetPrometheusNames {
			events = metrics.SafetySignals{OOMKills: new(int32(2)), Restarts: new(int32(0)), LastOOMKill: new(ago(19*time.Minute + 30*time.Second)), OOMKillMemory: new(100.0 * mib)}
		}
		want := map[string]metrics.SafetySignals{
			"quiet":     none,
			"killed":    {OOMKills: new(int32(1)), Restarts: new(int32(2)), LastOOMKill: new(ago(time.Hour)), OOMKillMemory: new(200.0 * mib)},
			"no-reason": {Restarts: new(int32(1))},
			"new-pod":   {OOMKills: new(int32(2)), Restarts: new(int32(2)), LastOOMKill: new(ago(39*time.Minute + 30*time.Second)), OOMKillMemory: new(50.0 * mib)},
			"gap":       none,
			"replaced":  none,
			"events":    events,
		}
		assert.Len(t, got, len(want))
		for name, w := range want {
			// Only memory is requested.
			w.ThrottledPercent, w.NoCPULimit = new(0.0), true
			assert.Equal(t, w, got[name], name)
		}
	})
}

func TestSafetySignals_Throttling(t *testing.T) {
	const window = 2 * time.Hour
	forEachNaming(t, func(t *testing.T, n naming, database string) {
		samples := n.usage("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app", 0.25, 100*mib, time.Hour)
		samples = append(samples, n.usage("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "no-requests", 0.25, 100*mib, window+5*time.Minute)...)
		everyScrape(window+5*time.Minute, func(at time.Time, seconds float64) {
			first := containerState{pod: "example-api-5d4f8c7b9-bcdfg", name: "app", cpuRequest: 0.1, cpuLimit: 0.5, periods: 1 + 10*seconds, throttled: 3 * seconds}
			second := first
			second.pod, second.cpuLimit, second.throttled = "example-api-5d4f8c7b9-hjklm", 0.4, seconds
			noLimit := containerState{pod: first.pod, name: "no-limit", cpuRequest: 0.1}
			contradiction := containerState{pod: first.pod, name: "contradiction", cpuRequest: 0.1, periods: 1 + 10*seconds, throttled: seconds}
			for _, s := range []containerState{first, second, noLimit, contradiction} {
				samples = append(samples, n.state(s, at)...)
			}
		})
		insert(t, database, samples)
		got, err := newTestClient(t, Config{Database: database, Preset: n.preset}).GetSafetySignals(t.Context(), "apps", exampleAPI, window)
		require.NoError(t, err)

		app := got["app"]
		require.NotNil(t, app.ThrottledPercent)
		assert.InDelta(t, 20, *app.ThrottledPercent, 0.01, "4 of 20 periods")
		assert.False(t, app.NoCPULimit)
		require.NotNil(t, app.CPULimit)
		assert.InDelta(t, 0.5, *app.CPULimit, 1e-9)
		assert.Equal(t, new(testNow.Add(-time.Hour).Truncate(5*time.Minute).Add(5*time.Minute)), app.OldestSample)

		assert.Equal(t, new(0.0), got["no-limit"].ThrottledPercent)
		assert.True(t, got["no-limit"].NoCPULimit)
		assert.Nil(t, got["contradiction"].ThrottledPercent, "throttled without a reported limit")
		assert.False(t, got["contradiction"].NoCPULimit)
		assert.Nil(t, got["no-requests"].ThrottledPercent, "a missing limit is unknown when no requests are reported")
		assert.False(t, got["no-requests"].NoCPULimit)
		assert.NotNil(t, got["no-requests"].OldestSample)
	})
}

// TestSafetySignals_ThrottlingCoverage checks that throttling is only ruled out
// by counters that cover the usage of the container.
func TestSafetySignals_ThrottlingCoverage(t *testing.T) {
	const (
		window = 2 * time.Hour
		first  = "example-api-5d4f8c7b9-bcdfg"
		second = "example-api-5d4f8c7b9-hjklm"
	)
	rename := func(names map[string]string) func([]sample) []sample {
		return func(samples []sample) []sample {
			for i := range samples {
				for from, to := range names {
					samples[i].metric = strings.Replace(samples[i].metric, from, to, 1)
				}
			}
			return samples
		}
	}
	relabel := func(change func(*sample)) func([]sample) []sample {
		return func(samples []sample) []sample {
			for i := range samples {
				change(&samples[i])
			}
			return samples
		}
	}
	unknown := (*float64)(nil)
	type container struct {
		cores    float64 // of usage, 0.25 when zero, none when negative
		throttle float64 // share of the throttled periods
		// counters replaces the counters of a pod at a time, seconds after the
		// start of the window; nil keeps them.
		counters func(pod string, at time.Time, seconds float64, samples []sample) []sample
		want     *float64
	}
	keepIf := func(keep func(pod string, seconds float64) bool) func(string, time.Time, float64, []sample) []sample {
		return func(pod string, _ time.Time, seconds float64, samples []sample) []sample {
			if keep(pod, seconds) {
				return samples
			}
			return nil
		}
	}
	change := func(f func([]sample) []sample) func(string, time.Time, float64, []sample) []sample {
		return func(_ string, _ time.Time, _ float64, samples []sample) []sample { return f(samples) }
	}
	hour := time.Hour.Seconds()
	containers := map[string]container{
		"complete":         {throttle: 0.2, want: new(20.0)},
		"missing":          {counters: keepIf(func(string, float64) bool { return false }), want: unknown},
		"not in one pod":   {throttle: 0.1, counters: keepIf(func(pod string, _ float64) bool { return pod == first }), want: unknown},
		"stopped":          {throttle: 0.1, counters: keepIf(func(_ string, s float64) bool { return s < hour }), want: unknown},
		"started late":     {counters: keepIf(func(_ string, s float64) bool { return s > hour }), want: unknown},
		"stopped shortly":  {throttle: 0.2, counters: keepIf(func(_ string, s float64) bool { return s < hour || s > hour+600 }), want: new(20.0)},
		"stopped after it": {throttle: 0.4, counters: keepIf(func(_ string, s float64) bool { return s < hour }), want: new(40.0)},
		"one throttled":    {throttle: 0.4, counters: keepIf(func(pod string, _ float64) bool { return pod == second }), want: new(40.0)},
		"restarted": {counters: func(pod string, at time.Time, s float64, _ []sample) []sample {
			// A new cgroup every 40 minutes. The one before is reported for a while.
			n := math.Floor(s / 2400)
			out := namings[0].cfs(pod, "restarted", fmt.Sprint(n), at, 4*(s-n*2400), 10*(s-n*2400))
			if n > 0 && s < n*2400+120 {
				out = append(out, namings[0].cfs(pod, "restarted", fmt.Sprint(n-1), at, 4*2400, 10*2400)...)
			}
			return out
		}, want: new(40.0)},
		"reset in place": {counters: func(pod string, at time.Time, s float64, _ []sample) []sample {
			s = math.Mod(s, 2400)
			return namings[0].cfs(pod, "reset in place", "1", at, 4*s, 10*s)
		}, want: new(40.0)},
		"frozen": {counters: func(pod string, at time.Time, _ float64, _ []sample) []sample {
			return namings[0].cfs(pod, "frozen", "1", at, 5, 1000)
		}, want: unknown},
		"idle": {cores: -1, counters: func(pod string, at time.Time, _ float64, _ []sample) []sample {
			return namings[0].cfs(pod, "idle", "1", at, 5, 1000)
		}, want: new(0.0)},
		"periods only":   {counters: change(func(s []sample) []sample { return s[:1] }), want: unknown},
		"throttled only": {throttle: 0.5, counters: change(func(s []sample) []sample { return s[1:] }), want: unknown},
		"throttled partly": {throttle: 0.4, counters: func(_ string, _ time.Time, seconds float64, samples []sample) []sample {
			if seconds > hour {
				return samples[:1]
			}
			return samples
		}, want: new(40.0)},
		"in two cgroups": {counters: change(func(s []sample) []sample {
			s[0].attributes = s[0].attributes.with(attrs{"id": "/other"})
			return s
		}), want: unknown},
		"delta": {counters: change(relabel(func(s *sample) { s.temporality = delta })), want: unknown},
		"other labels": {counters: change(relabel(func(s *sample) {
			s.attributes = attrs{"exported_namespace": "apps", "exported_pod": s.attributes["pod"], "exported_container": "other labels", "namespace": "monitoring", "pod": "cadvisor-bcdfg"}
		})), want: unknown},
	}
	otel := map[string]container{
		"without suffix": {throttle: 0.2, counters: change(rename(map[string]string{"_total": ""})), want: new(20.0)},
		"untyped":        {throttle: 0.2, counters: change(relabel(func(s *sample) { s.temporality = 0 })), want: new(20.0)},
		"grouped by labels": {throttle: 0.2, counters: change(relabel(func(s *sample) {
			s.resource, s.attributes = s.resource.with(s.attributes), nil
		})), want: new(20.0)},
		"cadvisor pod": {throttle: 0.2, counters: change(relabel(func(s *sample) {
			s.resource = s.resource.with(attrs{
				"k8s.namespace.name": "monitoring", "k8s.daemonset.name": "cadvisor", "k8s.pod.name": "cadvisor-bcdfg", "k8s.container.name": "cadvisor",
			})
		})), want: new(20.0)},
	}
	forEachNaming(t, func(t *testing.T, n naming, database string) {
		all := maps.Clone(containers)
		if n.preset != PresetPrometheusNames {
			maps.Copy(all, otel)
		}
		var samples []sample
		for name, c := range all {
			cores := max(cmp.Or(c.cores, 0.25), 0)
			for _, pod := range []string{first, second} {
				samples = append(samples, n.usage("apps", "example-api", pod, name, cores, 100*mib, window+5*time.Minute)...)
				everyScrape(window+5*time.Minute, func(at time.Time, s float64) {
					state := containerState{pod: pod, name: name, cpuRequest: 0.1, cpuLimit: 0.5}
					samples = append(samples, n.state(state, at)...)
					counters := n.cfs(pod, name, "1", at, 10*s*c.throttle, 10*s)
					if c.counters != nil {
						counters = c.counters(pod, at, s-300, counters)
					}
					samples = append(samples, counters...)
				})
			}
		}
		everyScrape(window+5*time.Minute, func(at time.Time, s float64) {
			// Another workload, the pod's own cgroup and its sandbox.
			samples = append(samples, n.cfs("example-api-canary-5d4f8c7b9-bcdfg", "complete", "1", at, 10*s, 10*s)...)
			samples = append(samples, n.cfs("example-api-canary-5d4f8c7b9-bcdfg", "missing", "1", at, 0, 10*s)...)
			samples = append(samples, n.cfs(first, "", "pod", at, 10*s, 10*s)...)
			samples = append(samples, n.cfs(first, "POD", "sandbox", at, 10*s, 10*s)...)
		})
		insert(t, database, samples)
		got, err := newTestClient(t, Config{Database: database, Preset: n.preset}).GetSafetySignals(t.Context(), "apps", exampleAPI, window)
		require.NoError(t, err)
		assert.Len(t, got, len(all), "containers")
		for name, c := range all {
			s := got[name]
			assert.False(t, s.NoCPULimit, name)
			assert.InDelta(t, 0.5, *s.CPULimit, 1e-9, name)
			if c.want == nil {
				assert.Nil(t, s.ThrottledPercent, name)
			} else if assert.NotNil(t, s.ThrottledPercent, name) {
				assert.InDelta(t, *c.want, *s.ThrottledPercent, 1, name)
			}
		}
	})
}

// TestSafetySignals_ThrottlingCluster checks that counters of another cluster
// are left out, also when its pods have the same names.
func TestSafetySignals_ThrottlingCluster(t *testing.T) {
	forEachNaming(t, func(t *testing.T, n naming, database string) {
		const attribute = "k8s.cluster.name"
		var samples []sample
		for i, cluster := range []string{"east", "west"} {
			var own []sample
			own = append(own, n.usage("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app", 0.25, 100*mib, time.Hour)...)
			everyScrape(time.Hour, func(at time.Time, s float64) {
				own = append(own, n.state(containerState{
					pod: "example-api-5d4f8c7b9-bcdfg", name: "app", cpuRequest: 0.1, cpuLimit: 0.5, periods: 1 + 10*s, throttled: 5 * s * float64(i),
				}, at)...)
			})
			for _, s := range own {
				s.resource = s.resource.with(attrs{attribute: cluster})
				samples = append(samples, s)
			}
		}
		insert(t, database, samples)
		c := newTestClient(t, Config{Database: database, Preset: n.preset, ClusterAttribute: attribute})
		for cluster, want := range map[string]float64{"east": 0, "west": 50} {
			got, err := c.GetSafetySignals(t.Context(), "apps", metrics.Workload{Kind: exampleAPI.Kind, Name: exampleAPI.Name, Cluster: cluster}, 50*time.Minute)
			require.NoError(t, err)
			require.NotNil(t, got["app"].ThrottledPercent, cluster)
			assert.InDelta(t, want, *got["app"].ThrottledPercent, 0.01, cluster)
		}
	})
}

func TestSafetySignals_Invalid(t *testing.T) {
	c := newTestClient(t, Config{URL: "http://127.0.0.1:1"})
	_, err := c.GetSafetySignals(t.Context(), "apps", exampleAPI, 0)
	assert.ErrorContains(t, err, "window must be positive")
	_, err = c.GetSafetySignals(t.Context(), "apps", metrics.Workload{Kind: "CronJob", Name: "example"}, time.Hour)
	assert.ErrorContains(t, err, "unsupported workload kind")
}
