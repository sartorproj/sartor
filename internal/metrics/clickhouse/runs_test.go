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
	"fmt"
	"math"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

type runPod struct {
	name       string
	start      time.Duration // after the Job was created
	runs       time.Duration
	cores, mib float64
	oomKilled  bool
}

// testJob is a Job that is kept for an hour after it was created.
type testJob struct {
	name, ownerKind, owner string
	age                    time.Duration
	kept                   time.Duration
	state                  metrics.RunState
	pods                   []runPod
}

// scrapes calls f every 30 seconds from start until end, and then with last.
func scrapes(start, end time.Time, f func(at time.Time, last bool)) {
	at := start.Truncate(30 * time.Second)
	if at.Before(start) {
		at = at.Add(30 * time.Second)
	}
	for ; at.Before(end) && !at.After(testNow); at = at.Add(30 * time.Second) {
		f(at, false)
	}
	if !at.After(testNow) {
		f(at, true)
	}
}

func (n naming) job(j testJob, owners bool) []sample {
	var out []sample
	created := testNow.Add(-j.age)
	deleted := created.Add(j.kept)
	ended := created
	for _, p := range j.pods {
		if end := created.Add(p.start + p.runs); end.After(ended) {
			ended = end
		}
	}
	prom := n.preset == PresetPrometheusNames
	add := func(metric string, resource, attributes attrs, from, until time.Time, v func(at time.Time) float64) {
		scrapes(from, until, func(at time.Time, last bool) {
			value := math.NaN()
			if !last {
				value = v(at)
			} else if !prom {
				return
			}
			out = append(out, sample{metric, resource, attributes, at, value, 0})
		})
	}
	always := func(v float64) func(time.Time) float64 { return func(time.Time) float64 { return v } }
	switch {
	case !owners:
	case prom:
		job := attrs{"namespace": "apps", "job_name": j.name}
		add("kube_job_created", nil, job, created, deleted, always(float64(created.Unix())))
		add("kube_job_owner", nil, job.with(attrs{"owner_kind": j.ownerKind, "owner_name": j.owner}), created, deleted, always(1))
		for state, metric := range map[metrics.RunState]string{metrics.RunSucceeded: "kube_job_complete", metrics.RunFailed: "kube_job_failed"} {
			if j.state == state {
				add(metric, nil, job.with(attrs{"condition": "true"}), ended, deleted, always(1))
				add(metric, nil, job.with(attrs{"condition": "false"}), ended, deleted, always(0))
			}
		}
	default:
		resource := attrs{"k8s.namespace.name": "apps", "k8s.job.name": j.name, "k8s.job.uid": fmt.Sprint(j.name, j.age)}
		during := func(running, after float64) func(time.Time) float64 {
			return func(at time.Time) float64 {
				if at.Before(ended) || j.state == metrics.RunUnfinished {
					return running
				}
				return after
			}
		}
		succeeded, failed := 1.0, 0.0
		if j.state == metrics.RunFailed {
			succeeded, failed = 0, 1
		}
		active := float64(min(len(j.pods), 1))
		add("k8s.job.active_pods", resource, nil, created, deleted, during(active, 0))
		add("k8s.job.desired_successful_pods", resource, nil, created, deleted, always(1))
		add("k8s.job.successful_pods", resource, nil, created, deleted, during(0, succeeded))
		add("k8s.job.failed_pods", resource, nil, created, deleted, during(0, failed))
	}
	for _, p := range j.pods {
		start := created.Add(p.start)
		end := start.Add(p.runs)
		resource, attributes := n.container("apps", "", p.name, "app")
		if !prom {
			delete(resource, "k8s.deployment.name")
			if owners {
				resource["k8s.job.name"], resource["k8s.pod.start_time"] = j.name, start.Format(time.RFC3339)
				if j.ownerKind == "CronJob" {
					resource["k8s.cronjob.name"] = j.owner
				}
			}
		}
		add(n.cpu, resource, attributes, start, end, func(at time.Time) float64 { return at.Sub(start).Seconds() * p.cores })
		add(n.mem, resource, attributes, start, end, always(p.mib*mib))
		if !owners {
			continue
		}
		reason := "Completed"
		if p.oomKilled {
			reason = "OOMKilled"
		}
		if prom {
			pod := attrs{"namespace": "apps", "pod": p.name}
			container := pod.with(attrs{"container": "app"})
			add("kube_pod_owner", nil, pod.with(attrs{"owner_kind": "Job", "owner_name": j.name}), start, deleted, always(1))
			add("kube_pod_created", nil, pod, start, deleted, always(float64(start.Unix())))
			add("kube_pod_container_status_restarts_total", nil, container, start, deleted, always(0))
			add("kube_pod_container_status_terminated_reason", nil, container.with(attrs{"reason": reason}), end, deleted, always(1))
			add("kube_pod_container_resource_requests", nil, container.with(attrs{"resource": "memory"}), start, deleted, always(200*mib))
			continue
		}
		add("k8s.container.restarts", resource, nil, start, deleted, always(0))
		add("k8s.container.status.reason", resource, attrs{"k8s.container.status.reason": reason}, end, deleted, always(1))
		add("k8s.container.memory_request", resource, nil, start, deleted, always(200*mib))
	}
	return out
}

func describeRuns(runs []metrics.Run) []string {
	value := func(v *float64, unit float64) string {
		if v == nil {
			return "-"
		}
		return strconv.FormatFloat(math.Round(*v/unit*100)/100, 'g', -1, 64)
	}
	out := make([]string, len(runs))
	for i, r := range runs {
		out[i] = fmt.Sprintf("%s %s %d %s %s", r.Name, r.State, r.Pods, value(r.Containers["app"].CPU, 1), value(r.Containers["app"].Memory, mib))
	}
	return out
}

var report = metrics.Workload{Kind: "CronJob", Name: "report", Pods: metrics.PodsByJob}

func TestRuns_CronJob(t *testing.T) {
	const h, m = time.Hour, time.Minute
	forEachPreset(t, func(t *testing.T, n naming, database string) {
		cron := func(number int, age, kept time.Duration, state metrics.RunState, pods ...runPod) []sample {
			name := fmt.Sprintf("report-%d", number)
			for i := range pods {
				pods[i].name = name + "-" + pods[i].name
			}
			return n.job(testJob{name, "CronJob", "report", age, kept, state, pods}, true)
		}
		for _, samples := range [][]sample{
			// Kept from before the window, so it isn't a run without samples.
			cron(28000000, 40*h, 30*h, metrics.RunSucceeded, runPod{name: "aaaaa", runs: 3 * m, cores: 5, mib: 999}),
			cron(28000001, 22*h, h, metrics.RunSucceeded, runPod{name: "bbbbb", runs: 3 * m, cores: 3, mib: 900}),
			// Deleted soon after it ended.
			cron(28000002, 15*h, 3*m, metrics.RunSucceeded, runPod{name: "ccccc", start: time.Second, runs: 2 * m, cores: 0.5, mib: 100}),
			// The Job started at 20 seconds past the minute: one sample, and none.
			cron(28000003, 14*h, h, metrics.RunSucceeded, runPod{name: "ddddd", start: time.Second, runs: 15 * time.Second, cores: 0.5, mib: 50}),
			cron(28000004, 13*h, h, metrics.RunSucceeded, runPod{name: "fffff", start: time.Second, runs: 5 * time.Second, cores: 0.5, mib: 50}),
			// Killed, and retried by the Job.
			cron(28000005, 12*h, h, metrics.RunSucceeded,
				runPod{name: "ggggg", runs: 2 * m, cores: 0.2, mib: 199, oomKilled: true}, runPod{name: "hhhhh", start: 3 * m, runs: 2 * m, cores: 0.3, mib: 150}),
			cron(28000006, 11*h, h, metrics.RunFailed, runPod{name: "jjjjj", runs: 2 * m, cores: 0.1, mib: 20}),
			// Three pods at the same time, and the next run starts before they end.
			cron(28000007, 10*h, h, metrics.RunSucceeded,
				runPod{name: "kkkkk", runs: 10 * m, cores: 0.1, mib: 60}, runPod{name: "lllll", runs: 10 * m, cores: 0.6, mib: 30}, runPod{name: "mmmmm", runs: 10 * m, cores: 0.2, mib: 40}),
			cron(28000008, 10*h-5*m, h, metrics.RunSucceeded, runPod{name: "nnnnn", runs: 15 * m, cores: 0.4, mib: 70}),
			cron(28000009, 10*m, 9*h, metrics.RunUnfinished, runPod{name: "ppppp", runs: 9 * h, cores: 0.7, mib: 80}),
			// Suspended, without pods.
			cron(28000010, 5*m, 9*h, metrics.RunUnfinished),
			// Not of this CronJob, although the names look like it.
			n.job(testJob{"report-daily-28000008", "CronJob", "report-daily", 10 * h, 11 * h, metrics.RunSucceeded,
				[]runPod{{name: "report-daily-28000008-zzzzz", runs: 9 * m, cores: 9, mib: 9999, oomKilled: true}}}, true),
			n.job(testJob{"report-28000008-0", "", "", 10 * h, 11 * h, metrics.RunSucceeded,
				[]runPod{{name: "report-28000008-0-zzzzz", runs: 9 * m, cores: 9, mib: 9999}}}, true),
		} {
			insert(t, database, samples)
		}
		c := newTestClient(t, Config{Database: database, Preset: n.preset})

		got, err := c.GetRuns(t.Context(), "apps", report, 24*h, 6)
		require.NoError(t, err)
		assert.False(t, got.PodNamesOnly)
		assert.Equal(t, []string{
			"report-28000009 Unfinished 1 0.7 80",
			"report-28000008 Succeeded 1 0.4 70",
			"report-28000007 Succeeded 3 0.6 60",
			"report-28000006 Failed 1 0.1 20",
			"report-28000005 Succeeded 2 0.3 199",
			"report-28000004 Succeeded 0 - -",
			"report-28000003 Succeeded 1 - 50",
		}, describeRuns(got.Runs))
		assert.InDelta(t, 3, *got.Highest["app"].CPU, 0.01, "of a run before the last ones")
		assert.InDelta(t, 900*mib, *got.Highest["app"].Memory, 1)
		require.NotNil(t, got.PodSecondsPerDay)
		assert.InDelta(t, (3+2+2+2+2+3*10+15+10)*60, *got.PodSecondsPerDay, 4*60)

		got, err = c.GetRuns(t.Context(), "apps", report, 24*h, 10)
		require.NoError(t, err)
		assert.Equal(t, []string{"report-28000002 Succeeded 1 0.5 100", "report-28000001 Succeeded 1 3 900"}, describeRuns(got.Runs)[7:])

		signals, err := c.GetRunSignals(t.Context(), "apps", report, 24*h)
		require.NoError(t, err)
		app := signals["app"]
		require.NotNil(t, app.OOMKills)
		assert.EqualValues(t, 1, *app.OOMKills, "without a restart")
		assert.EqualValues(t, 0, *app.Restarts)
		assert.InDelta(t, 200*mib, *app.OOMKillMemory, 0)
		assert.WithinDuration(t, testNow.Add(-12*h+2*m), *app.LastOOMKill, 30*time.Second)
	})
}

// The kubelet's own rate is right when the times of the counter are not.
func TestRuns_KubeletCPU(t *testing.T) {
	database := newDatabase(t, schemaOf(PresetOTel))
	n := namings[slices.IndexFunc(namings, func(n naming) bool { return n.preset == PresetOTel })]
	samples := n.job(testJob{"report-28000001", "CronJob", "report", 5 * time.Hour, time.Hour, metrics.RunSucceeded,
		[]runPod{{name: "report-28000001-bbbbb", runs: 5 * time.Minute, cores: 1.9, mib: 100}}}, true)
	for _, s := range slices.Clone(samples) {
		if s.metric == n.cpu {
			s.metric, s.value, s.temporality = "container.cpu.usage", 1, 0
			samples = append(samples, s)
		}
	}
	insert(t, database, samples)
	got, err := newTestClient(t, Config{Database: database, Preset: n.preset}).GetRuns(t.Context(), "apps", report, 24*time.Hour, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{"report-28000001 Succeeded 1 1 100"}, describeRuns(got.Runs))
}

func TestRuns_PodNames(t *testing.T) {
	const h, m = time.Hour, time.Minute
	forEachNaming(t, func(t *testing.T, n naming, database string) {
		for _, j := range []testJob{
			{name: "report-28000001", age: 20 * h, pods: []runPod{
				{name: "report-28000001-bbbbb", runs: 2 * m, cores: 0.5, mib: 100}, {name: "report-28000001-0-ccccc", runs: 2 * m, cores: 0.6, mib: 90},
			}},
			{name: "report-28000002", age: 19 * h, pods: []runPod{{name: "report-28000002-ddddd", runs: 2 * m, cores: 0.2, mib: 50}}},
			{name: "queue-bcdfg", age: 9 * h, pods: []runPod{{name: "queue-bcdfg-bbbbb", runs: 2 * m, cores: 1, mib: 10}}},
			{name: "queue-bcdfh", age: 8 * h, pods: []runPod{{name: "queue-bcdfh-bbbbb", runs: 2 * m, cores: 2, mib: 20}}},
		} {
			insert(t, database, n.job(j, false))
		}
		c := newTestClient(t, Config{Database: database, Preset: n.preset})
		got, err := c.GetRuns(t.Context(), "apps", report, 24*h, 10)
		require.NoError(t, err)
		assert.True(t, got.PodNamesOnly)
		assert.Equal(t, []string{"report-28000002 Unknown 1 0.2 50", "report-28000001 Unknown 2 0.6 100"}, describeRuns(got.Runs))
		assert.InDelta(t, 6*60, *got.PodSecondsPerDay, 60)

		got, err = c.GetRuns(t.Context(), "apps", metrics.Workload{Kind: "ScaledJob", Name: "queue", Pods: metrics.PodsByJob}, 24*h, 1)
		require.NoError(t, err)
		assert.Equal(t, []string{"queue-bcdfh Unknown 1 2 20"}, describeRuns(got.Runs))

		// Nothing says why a container ended, so OOM kills are not known to be none.
		signals, err := c.GetRunSignals(t.Context(), "apps", report, 24*h)
		require.NoError(t, err)
		assert.Nil(t, signals["app"].OOMKills)
	})
}

func TestRuns_Job(t *testing.T) {
	const h, m = time.Hour, time.Minute
	forEachNaming(t, func(t *testing.T, n naming, database string) {
		run := func(age, kept time.Duration, state metrics.RunState, pod string, cores, mib float64) {
			insert(t, database, n.job(testJob{"migrate", "", "", age, kept, state, []runPod{{name: "migrate-" + pod, runs: 2 * m, cores: cores, mib: mib}}}, true))
		}
		run(20*h, 2*h, metrics.RunFailed, "bbbbb", 1, 10)
		run(16*h, 2*h, metrics.RunSucceeded, "ccccc", 2, 20)
		run(4*h, 9*h, metrics.RunSucceeded, "ddddd", 3, 30)
		c := newTestClient(t, Config{Database: database, Preset: n.preset})
		got, err := c.GetRuns(t.Context(), "apps", metrics.Workload{Kind: "Job", Name: "migrate", Pods: metrics.PodsByItself}, 24*h, 10)
		require.NoError(t, err)
		assert.Equal(t, []string{"migrate Succeeded 1 3 30", "migrate Succeeded 1 2 20", "migrate Failed 1 1 10"}, describeRuns(got.Runs))
	})
}
