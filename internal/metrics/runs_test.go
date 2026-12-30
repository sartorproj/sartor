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

package metrics

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func usage(cpu, memory float64) map[string]RunUsage {
	return map[string]RunUsage{"app": {CPU: &cpu, Memory: &memory}}
}

func TestGroupRuns(t *testing.T) {
	t0 := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	at := func(hours float64) time.Time { return t0.Add(time.Duration(hours * float64(time.Hour))) }
	cron := Workload{Kind: "CronJob", Name: "report", Pods: PodsByJob}
	names := func(runs []Run) []string {
		out := make([]string, 0, len(runs))
		for _, r := range runs {
			out = append(out, r.Name)
		}
		return out
	}

	// More runs are over than asked for; unfinished ones are not counted.
	jobs := []JobRecord{
		{"report-28000001", at(1), RunSucceeded},
		{"report-28000002", at(2), RunFailed},
		{"report-28000003", at(3), RunSucceeded},
		{"report-28000004", at(4), RunUnfinished},
		{"report-28000005", at(5), RunUnfinished},
	}
	pods := []PodRecord{
		{Name: "report-28000001-bbbbb", Containers: usage(1, 1)},
		{Name: "report-28000003-bbbbb", Containers: usage(3, 1)},
		{Name: "report-28000003-ccccc", Containers: usage(1, 3)},
		{Name: "report-28000003-ddddd"},
		{Name: "report-28000004-bbbbb", Containers: usage(1, 1)},
		{Name: "report-28000099-bbbbb", Containers: usage(9, 9)},
	}
	runs := GroupRuns(cron, jobs, pods, t0, 2)
	assert.Equal(t, []string{"report-28000004", "report-28000003", "report-28000002"}, names(runs), "the last has no pods yet")
	assert.Equal(t, 2, runs[1].Pods)
	assert.Equal(t, usage(3, 3), runs[1].Containers, "of the busiest pod, which can differ")
	assert.True(t, runs[1].Sampled())
	assert.False(t, runs[2].Sampled())

	// Without samples, a run from before the window is not a run without samples.
	assert.Equal(t, []string{"report-28000004", "report-28000003"}, names(GroupRuns(cron, jobs, pods, at(2.5), 10)[:2]))
	assert.NotContains(t, names(GroupRuns(cron, jobs, pods, at(2.5), 10)), "report-28000002")

	// The same name again: a pod belongs to the Job that was there when it started.
	job := Workload{Kind: "Job", Name: "migrate", Pods: PodsByItself}
	runs = GroupRuns(job, []JobRecord{{"migrate", at(1), RunFailed}, {"migrate", at(5), RunSucceeded}}, []PodRecord{
		{Name: "migrate-bbbbb", Job: "migrate", Start: at(1), Containers: usage(1, 1)},
		{Name: "migrate-ccccc", Job: "migrate", Start: at(2), Containers: usage(2, 1)},
		{Name: "migrate-ddddd", Job: "migrate", Start: at(5).Add(-time.Second), Containers: usage(5, 1)},
	}, t0, 10)
	require.Len(t, runs, 2)
	assert.InDelta(t, 5, *runs[0].Containers["app"].CPU, 0)
	assert.InDelta(t, 2, *runs[1].Containers["app"].CPU, 0)
	assert.Equal(t, RunFailed, runs[1].State)
}

func TestLastJobs(t *testing.T) {
	t0 := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	jobs := make([]JobRecord, 0, 300)
	for i := range 300 {
		state := RunUnfinished
		if i%2 == 0 {
			state = RunSucceeded
		}
		jobs = append(jobs, JobRecord{"job", t0.Add(time.Duration(i) * time.Minute), state})
	}
	got := LastJobs(jobs, 3)
	require.Len(t, got, 7)
	assert.Equal(t, t0.Add(299*time.Minute), got[0].Created)
	assert.Len(t, LastJobs(jobs, 150), 250, "only so many unfinished ones")
}

// The names are those Kubernetes 1.37 gives.
func TestJobPodNames(t *testing.T) {
	fifty := strings.Repeat("a", 50)
	for _, tt := range []struct {
		w        Workload
		job, pod string
	}{
		{Workload{Kind: "CronJob", Name: "report", Pods: PodsByJob}, "report-29976339", "report-29976339-skscq"},
		{Workload{Kind: "CronJob", Name: "report", Pods: PodsByJob}, "report-29976339", "report-29976339-12-skscq"},
		{Workload{Kind: "CronJob", Name: fifty, Pods: PodsByJob}, fifty + "-29976339", fifty + "-2997633skscq"},
		{Workload{Kind: "CronJob", Name: fifty + "bb", Pods: PodsByJob}, fifty + "bb-29976339", fifty + "bb-29976skscq"},
		{Workload{Kind: "ScaledJob", Name: "worker", Pods: PodsByJob}, "worker-dg2dr", "worker-dg2dr-wc824"},
		{Workload{Kind: "ScaledJob", Name: fifty + "bb", Pods: PodsByJob}, fifty + "bb-dg2dr", fifty + "bb-dg2drwc824"},
		{Workload{Kind: "ScaledJob", Name: fifty + "bbbb", Pods: PodsByJob}, fifty + "bbbb-dg2dr", fifty + "bbbb-dg2wc824"},
		{Workload{Kind: "ScaledJob", Name: fifty + "0123456789", Pods: PodsByJob}, fifty + "01234567dg2dr", fifty + "01234567wc824"},
		{Workload{Kind: "Job", Name: "migrate", Pods: PodsByItself}, "migrate", "migrate-sb4nd"},
		{Workload{Kind: "Job", Name: fifty + "0123456", Pods: PodsByItself}, fifty + "0123456", fifty + "0123456-sb4nd"},
		{Workload{Kind: "Job", Name: fifty + "0123456789", Pods: PodsByItself}, fifty + "0123456789", fifty + "01234567sb4nd"},
	} {
		assert.LessOrEqual(t, len(tt.pod), 63, tt.pod)
		podRegex, err := PodNameRegex(tt.w)
		require.NoError(t, err)
		assert.Regexp(t, podRegex, tt.pod)
		assert.Regexp(t, JobNameRegex(tt.w), tt.job)
		assert.True(t, isPodOfJob(tt.pod, tt.job), tt.pod)
		assert.True(t, strings.HasPrefix(tt.pod, JobPodPrefix(tt.job)), tt.pod)
		assert.True(t, strings.HasPrefix(tt.pod, JobPodPrefix(tt.w.Name)), tt.pod)
		assert.NotEmpty(t, runOfPod(tt.w, tt.pod))
	}
	assert.True(t, isPodOfJob(fifty+"012-100-sb4nd", fifty+"0123456789"), "the index stays")
	assert.False(t, isPodOfJob("report-daily-29976339-skscq", "report"))
	assert.False(t, isPodOfJob("report-29976339-skscq", "report"))
	assert.False(t, regexp.MustCompile(JobNameRegex(Workload{Kind: "CronJob", Name: "report", Pods: PodsByJob})).MatchString("report-daily-29976339"))
}

func TestRunUsageMetrics(t *testing.T) {
	m := usage(0.25, 1<<20)["app"].Metrics("app")
	assert.EqualValues(t, 250, m.P95CPU.MilliValue())
	assert.EqualValues(t, 250, m.P99CPU.MilliValue())
	assert.EqualValues(t, 1<<20, m.P99Memory.Value())
	assert.Nil(t, RunUsage{}.Metrics("app").P95CPU)
}
