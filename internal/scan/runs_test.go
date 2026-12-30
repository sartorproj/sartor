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

package scan

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	metricsapi "github.com/sartorproj/sartor/internal/metrics"
)

const jobTemplate = "template: {spec: {containers: [{name: app, resources: {requests: {cpu: 2, memory: 4Gi}}}]}}"

var runObjects = []string{
	`{apiVersion: batch/v1, kind: CronJob, metadata: {name: report, namespace: apps, uid: report}, spec: {jobTemplate: {spec: {` + jobTemplate + `}}}}`,
	`{apiVersion: batch/v1, kind: CronJob, metadata: {name: old, namespace: apps, uid: old}, spec: {suspend: true, jobTemplate: {spec: {` + jobTemplate + `}}}}`,
	`{apiVersion: batch/v1, kind: CronJob, metadata: {name: short, namespace: apps, uid: short}, spec: {jobTemplate: {spec: {` + jobTemplate + `}}}}`,
	`{apiVersion: batch/v1, kind: CronJob, metadata: {name: unknown, namespace: apps, uid: unknown}, spec: {jobTemplate: {spec: {` + jobTemplate + `}}}}`,
	`{apiVersion: batch/v1, kind: Job, metadata: {name: report-1, namespace: apps, ownerReferences: [{apiVersion: batch/v1, kind: CronJob, name: report, uid: report, controller: true}]}, spec: {` + jobTemplate + `}}`,
	`{apiVersion: batch/v1, kind: Job, metadata: {name: step, namespace: apps, ownerReferences: [{apiVersion: example.com/v1, kind: Workflow, name: w, uid: w, controller: true}]}, spec: {` + jobTemplate + `}}`,
	`{apiVersion: batch/v1, kind: Job, metadata: {name: import, namespace: apps}, spec: {` + jobTemplate + `}}`,
	`{apiVersion: keda.sh/v1alpha1, kind: ScaledJob, metadata: {name: worker, namespace: apps, uid: worker}, spec: {jobTargetRef: {` + jobTemplate + `}}}`,
}

func TestRun_Runs(t *testing.T) {
	c, registry := kindsReader(t)
	for _, manifest := range runObjects {
		require.NoError(t, c.Create(t.Context(), parseObject(t, c.Scheme(), manifest)))
	}
	src := kindsSource(make(chan metricsapi.Workload, 1000))
	src.GetRunsFunc = func(_ context.Context, _ string, w metricsapi.Workload, _ time.Duration, last int) (*metricsapi.RunHistory, error) {
		assert.Equal(t, metricsapi.DefaultLastRuns, last)
		usage := map[string]metricsapi.RunUsage{"app": {CPU: ptr.To(0.1), Memory: ptr.To[float64](100 << 20)}}
		if w.Name == "short" {
			usage = nil
		}
		out := &metricsapi.RunHistory{PodSecondsPerDay: ptr.To[int64](6 * 60 * 60)}
		if w.Name == "unknown" {
			out.PodSecondsPerDay = nil
		}
		for i := range 5 {
			out.Runs = append(out.Runs, metricsapi.Run{
				Name: fmt.Sprint(i), Start: testNow.Add(-time.Duration(i+1) * time.Hour), State: metricsapi.RunSucceeded, Containers: usage,
			})
		}
		return out, nil
	}
	r, err := Run(t.Context(), c, src, testPrices(), Options{TargetKinds: registry, Now: func() time.Time { return testNow }})
	require.NoError(t, err)

	got := map[string]Workload{}
	for _, w := range r.Workloads {
		if w.Group == "batch" || w.Group == "keda.sh" {
			got[w.Kind+"/"+w.Name] = w
		}
	}
	assert.ElementsMatch(t, []string{"CronJob/report", "CronJob/unknown", "Job/import", "ScaledJob/worker"}, keys(got), "not the Jobs of something else")
	skipped := map[string]string{}
	for _, s := range r.Skipped {
		skipped[s.Name] = s.Reason + ": " + s.Message
	}
	assert.Equal(t, "suspended: ", skipped["old"])
	assert.Contains(t, skipped["short"], "noMetrics: ")
	assert.Contains(t, skipped["short"], "none of the last 5 runs has usage samples")

	// 2 cores and 4 GiB, lowered by at most 50%, in a quarter of a pod.
	for _, name := range []string{"CronJob/report", "ScaledJob/worker"} {
		w := got[name]
		assert.InDelta(t, 0.25, w.CPUCores, 1e-9, name)
		assert.InDelta(t, 0.5, w.MemoryGiB, 1e-9, name)
		assert.InDelta(t, 0.5, w.RequestedCPUCores, 1e-9, name)
		assert.Equal(t, "0.25 on average", w.pods())
		assert.Zero(t, w.Replicas)
	}
	job := got["Job/import"]
	assert.Zero(t, job.CPUCores)
	assert.Contains(t, job.Notes, "The savings of this Job are not counted, because no other run of it is expected.")
	unknown := got["CronJob/unknown"]
	assert.Zero(t, unknown.CPUCores)
	assert.Equal(t, "unknown", unknown.pods())
	assert.Contains(t, unknown.Notes, "The metrics don't tell how long the pods ran, so no saving is counted.")
	assert.Contains(t, write(t, r, FormatTable), "1 no usage metrics, 1 suspended")
}

func TestWorkload_Pods(t *testing.T) {
	for want, w := range map[string]Workload{
		"3":                {Replicas: 3},
		"unknown":          {},
		"0 on average":     {PodSecondsPerDay: new(int64)},
		"<0.01 on average": {PodSecondsPerDay: ptr.To[int64](60)},
		"2 on average":     {PodSecondsPerDay: ptr.To[int64](2 * 24 * 60 * 60)},
	} {
		assert.Equal(t, want, w.pods())
	}
}
