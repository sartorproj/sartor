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
	"cmp"
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

// DefaultLastRuns is how many of the last runs a workload is sized from.
const DefaultLastRuns = 10

// RunReader is implemented by sources that can tell the runs of a workload
// apart. A run is one Job with all its pods. It is optional: check for it with a
// type assertion.
type RunReader interface {
	// GetRuns returns what the last runs of the workload used, and how that
	// compares with all runs in window.
	GetRuns(ctx context.Context, namespace string, w Workload, window time.Duration, last int) (*RunHistory, error)
	// GetRunSignals is GetSafetySignals for pods that can end before anything
	// is measured twice. An OOM kill counts although the container did not
	// restart.
	GetRunSignals(ctx context.Context, namespace string, w Workload, window time.Duration) (map[string]SafetySignals, error)
}

// RunState is the outcome of a run.
type RunState string

const (
	// RunSucceeded and RunFailed runs are over. A run with pods that failed and
	// were retried can succeed.
	RunSucceeded RunState = "Succeeded"
	RunFailed    RunState = "Failed"
	// RunUnfinished runs are active, pending or suspended.
	RunUnfinished RunState = "Unfinished"
	// RunUnknown runs are over, but nothing tells how they ended.
	RunUnknown RunState = "Unknown"
)

// RunUsage is the highest usage of a container. Nil means not measured.
type RunUsage struct {
	// CPU is in cores, measured between two neighbouring samples.
	CPU *float64
	// Memory is in bytes.
	Memory *float64
}

// Add raises u to the values of more.
func (u *RunUsage) Add(more RunUsage) {
	u.CPU, u.Memory = higher(u.CPU, more.CPU), higher(u.Memory, more.Memory)
}

func higher(a, b *float64) *float64 {
	if a == nil || b != nil && *b > *a {
		return b
	}
	return a
}

// Metrics returns the usage as all percentiles of a container.
func (u RunUsage) Metrics(container string) ContainerMetrics {
	m := ContainerMetrics{ContainerName: container}
	if u.CPU != nil {
		cpu := resource.NewMilliQuantity(int64(*u.CPU*1000), resource.DecimalSI)
		m.P95CPU, m.P99CPU = cpu, cpu
	}
	if u.Memory != nil {
		memory := resource.NewQuantity(int64(*u.Memory), resource.BinarySI)
		m.P95Memory, m.P99Memory = memory, memory
	}
	return m
}

// RunsText names the runs that usage is from.
func RunsText(n int) string {
	if n == 1 {
		return "the only measured run"
	}
	return "the last " + strconv.Itoa(n) + " measured runs"
}

// Run is one run of a workload.
type Run struct {
	// Name is the name of the Job.
	Name  string
	Start time.Time
	State RunState
	// Pods is the number of pods with samples.
	Pods int
	// Containers holds the usage of the busiest pod.
	Containers map[string]RunUsage
}

// Sampled reports whether both the cpu and the memory of a container were
// measured. A single sample gives no cpu usage.
func (r *Run) Sampled() bool {
	for _, u := range r.Containers {
		if u.CPU != nil && u.Memory != nil {
			return true
		}
	}
	return false
}

// RunHistory is what is known about the runs of a workload over a window.
type RunHistory struct {
	// Runs are the last runs, the newest first, and the unfinished ones.
	Runs []Run
	// Highest is the highest usage by container of all runs in the window,
	// which can have more of them than Runs.
	Highest map[string]RunUsage
	// PodSecondsPerDay is how long all pods of the workload ran per day, on
	// average over the window. Nil means unknown.
	PodSecondsPerDay *int64
	// PodNamesOnly is true when the runs are only known from the names of pods
	// with samples. How they ended and whether there were others isn't.
	PodNamesOnly bool
}

// JobRecord is one Job a source knows. A Job that was deleted and created again
// under the same name has several.
type JobRecord struct {
	Name    string
	Created time.Time
	State   RunState
}

// PodRecord is one pod of a Job.
type PodRecord struct {
	Name string
	// Job is the name of the Job, or empty when only the pod's name tells.
	Job string
	// Start is zero when unknown.
	Start      time.Time
	Containers map[string]RunUsage
}

// clockSkew is how much older than its Job a pod can seem to be.
const clockSkew = time.Minute

// LastJobs returns the newest jobs until last of them are over, the newest
// first. At most maxUnfinished of the unfinished ones are among them.
func LastJobs(jobs []JobRecord, last int) []JobRecord {
	const maxUnfinished = 100
	jobs = slices.Clone(jobs)
	slices.SortStableFunc(jobs, func(a, b JobRecord) int {
		return cmp.Or(b.Created.Compare(a.Created), cmp.Compare(a.Name, b.Name))
	})
	var out []JobRecord
	over, unfinished := 0, 0
	for _, j := range jobs {
		if j.State == RunUnfinished {
			if unfinished++; unfinished <= maxUnfinished {
				out = append(out, j)
			}
			continue
		}
		if over++; over > last {
			break
		}
		out = append(out, j)
	}
	return out
}

// GroupRuns assigns the pods to the jobs and returns the last runs of w, as in
// RunHistory. windowStart is the time from which there are samples. Without
// jobs, the runs come from the names of the pods.
func GroupRuns(w Workload, jobs []JobRecord, pods []PodRecord, windowStart time.Time, last int) []Run {
	runs := make([]Run, 0, len(jobs))
	byName := map[string][]int{}
	add := func(r Run) int {
		r.Containers = map[string]RunUsage{}
		runs = append(runs, r)
		byName[r.Name] = append(byName[r.Name], len(runs)-1)
		return len(runs) - 1
	}
	for _, j := range slices.SortedFunc(slices.Values(jobs), func(a, b JobRecord) int { return a.Created.Compare(b.Created) }) {
		add(Run{Name: j.Name, Start: j.Created, State: j.State})
	}
	known := len(jobs) > 0
	if known {
		pods = PodsOfJobs(jobs, pods)
	}
	for _, p := range pods {
		name := cmp.Or(p.Job, runOfPod(w, p.Name))
		if name == "" {
			continue
		}
		at := -1
		for _, i := range byName[name] {
			// The Job the pod is from is the last one created before it.
			if at < 0 || p.Start.IsZero() || !runs[i].Start.After(p.Start.Add(clockSkew)) {
				at = i
			}
		}
		if at < 0 {
			at = add(Run{Name: name, Start: scheduledTime(w, name), State: RunUnknown})
		}
		r := &runs[at]
		if !known && !p.Start.IsZero() && (r.Start.IsZero() || p.Start.Before(r.Start)) {
			r.Start = p.Start
		}
		if len(p.Containers) > 0 {
			r.Pods++
		}
		for c, u := range p.Containers {
			usage := r.Containers[c]
			usage.Add(u)
			r.Containers[c] = usage
		}
	}
	// A Job that has not started a pod did not run. One from before the window
	// ran when nothing was read.
	runs = slices.DeleteFunc(runs, func(r Run) bool {
		return len(r.Containers) == 0 && (r.State == RunUnfinished || r.Start.Before(windowStart))
	})
	slices.SortStableFunc(runs, func(a, b Run) int { return cmp.Or(b.Start.Compare(a.Start), cmp.Compare(a.Name, b.Name)) })
	over := 0
	return slices.DeleteFunc(runs, func(r Run) bool {
		if r.State == RunUnfinished {
			return false
		}
		over++
		return over > last
	})
}

// longestGeneratedPrefix is what Kubernetes cuts names to before it adds the
// random part.
const longestGeneratedPrefix = 58

// JobPodPrefix returns what the names of all pods of a Job start with, as well as
// the names of the Jobs of a workload with that name. The number of a pod of an
// indexed Job, up to "-99999-", takes the place of the end of a long name.
func JobPodPrefix(name string) string {
	return (name + "-")[:min(len(name)+1, longestGeneratedPrefix-len("-99999-"))]
}

// isPodOfJob reports whether a Job gives its pods such a name.
func isPodOfJob(pod, job string) bool {
	const random = 5
	if len(pod) <= random || !jobPodSuffixRE.MatchString(pod[len(pod)-random:]) {
		return false
	}
	generated := pod[:len(pod)-random]
	if generated == (job + "-")[:min(len(job)+1, longestGeneratedPrefix)] {
		return true
	}
	index := jobIndexRE.FindString(generated)
	return index != "" && generated == job[:min(len(job), longestGeneratedPrefix-len(index))]+index
}

var (
	jobPodSuffixRE = regexp.MustCompile("^" + k8sSuffixChars + "{5}$")
	jobIndexRE     = regexp.MustCompile("-[0-9]{1,5}-$")
)

// jobOfPod returns the Job among names whose pods have such a name, or "".
func jobOfPod(pod string, names []string) string {
	out := ""
	for _, name := range names {
		if len(name) > len(out) && isPodOfJob(pod, name) {
			out = name
		}
	}
	return out
}

// PodsOfJobs returns the pods that belong to one of the jobs, with its name.
func PodsOfJobs(jobs []JobRecord, pods []PodRecord) []PodRecord {
	names := make([]string, 0, len(jobs))
	for _, j := range jobs {
		names = append(names, j.Name)
	}
	var out []PodRecord
	for _, p := range pods {
		if p.Job == "" {
			p.Job = jobOfPod(p.Name, names)
		}
		if p.Job != "" && slices.Contains(names, p.Job) {
			out = append(out, p)
		}
	}
	return out
}

var (
	cronJobRunRE = regexp.MustCompile("^-[0-9]{8,10}")
	otherRunRE   = regexp.MustCompile("^-" + k8sSuffixChars + "{5}")
)

// runOfPod returns the name of the Job that created a pod of w, as far as the
// name of the pod tells.
func runOfPod(w Workload, pod string) string {
	if w.Pods == PodsByJob && longJobPodRegex(w, w.Name) != "" {
		// The names have only a part of what tells the runs apart.
		return pod[:max(len(pod)-5, 0)]
	}
	rest, ok := strings.CutPrefix(pod, w.Name)
	switch {
	case w.Pods != PodsByJob:
		return w.Name
	case !ok:
		return ""
	case w.Kind == kindCronJob:
		if part := cronJobRunRE.FindString(rest); part != "" {
			return w.Name + part
		}
		return ""
	}
	if part := otherRunRE.FindString(rest); part != "" {
		return w.Name + part
	}
	return ""
}

// scheduledTime returns the time in the name of a CronJob's Job.
func scheduledTime(w Workload, job string) time.Time {
	if w.Kind != kindCronJob {
		return time.Time{}
	}
	number := strings.TrimPrefix(job, w.Name+"-")
	minutes, err := strconv.ParseInt(number, 10, 64)
	if err != nil || len(number) < 8 {
		return time.Time{}
	}
	return time.Unix(minutes*60, 0).UTC()
}
