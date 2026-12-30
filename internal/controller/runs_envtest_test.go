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

package controller

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
)

// fakeRun is a run in the metrics. One without usage was too short.
type fakeRun struct {
	ago     time.Duration
	failed  bool
	cpu     string
	memory  string
	running bool
}

func (r fakeRun) usage(query string) string {
	if strings.Contains(query, "cpu_usage") {
		return r.cpu
	}
	return r.memory
}

// defaultRuns are five runs that used as much as every other pod.
func defaultRuns(value string) []fakeRun {
	out := make([]fakeRun, 5)
	for i := range out {
		out[i] = fakeRun{ago: time.Duration(i+1) * time.Hour, cpu: value, memory: value}
	}
	return out
}

var (
	runsOfOwner = regexp.MustCompile(`owner_name="([^"]+)"`)
	runsOfJob   = regexp.MustCompile(`kube_job_[a-z]+\{[^}]*job_name="([^"]+)"`)
)

// runMetrics answers the queries for the Jobs of a workload as Prometheus with
// kube-state-metrics does. ok is false for all other queries.
func (k *kindsEnv) runMetrics(r *http.Request, containers, value string) (result []map[string]any, ok bool) {
	k.runsMu.Lock()
	defer k.runsMu.Unlock()
	q := r.FormValue("query")
	if r.FormValue("step") != "" && strings.Contains(q, "kube_job_") {
		return []map[string]any{}, true
	}
	add := func(value string, labels ...string) {
		metric := map[string]string{}
		for i := 0; i < len(labels); i += 2 {
			metric[labels[i]] = labels[i+1]
		}
		result = append(result, map[string]any{"metric": metric, "value": []any{1234567890.0, value}})
	}
	if strings.HasPrefix(q, "60 * sum(") {
		add("604800") // One pod on average in the default window of a week.
		return result, true
	}
	jobs := strings.HasPrefix(q, "max by (job_name)")
	pods := strings.HasPrefix(q, "max by (pod") || strings.HasPrefix(q, "max by (namespace, pod, container)")
	names, single := []string{}, false
	if m := runsOfOwner.FindStringSubmatch(q); m != nil {
		names = append(names, m[1])
	} else if m := runsOfJob.FindStringSubmatch(q); m != nil {
		names, single = append(names, m[1]), true
	} else if pods {
		for name := range k.runs {
			names = append(names, name)
		}
	}
	highest := strings.HasPrefix(q, "max by (container) ((max by") && len(names) > 0
	if !jobs && !pods && !highest {
		return nil, false
	}
	for _, name := range names {
		if k.runs[name] == nil {
			k.runs[name] = defaultRuns(value)
		}
		if highest {
			for c := range strings.SplitSeq(containers, ",") {
				for _, run := range k.runs[name] {
					if usage := run.usage(q); usage != "" {
						add(usage, "container", c)
					}
				}
			}
			continue
		}
		for i, run := range k.runs[name] {
			job := fmt.Sprintf("%s-%d", name, i)
			if single {
				if i > 0 {
					continue
				}
				job = name
			}
			created := fmt.Sprint(time.Now().Add(-run.ago).Unix())
			switch {
			case strings.Contains(q, "kube_job_created"):
				add(created, "job_name", job)
			case strings.Contains(q, "kube_job_failed") && run.failed, strings.Contains(q, "kube_job_complete") && !run.failed && !run.running:
				add("1", "job_name", job)
			}
			if !pods {
				continue
			}
			// The samples don't tell whether the workload is a Job itself.
			for _, job := range []string{name, job} {
				run.podMetrics(q, job, created, k.key.Namespace, containers, add)
			}
		}
	}
	return result, true
}

// podMetrics adds the result of a query for the pods of a Job.
func (r fakeRun) podMetrics(q, job, created, namespace, containers string, add func(value string, labels ...string)) {
	pod := job + "-bbbbb"
	switch {
	case strings.Contains(q, "kube_pod_owner"):
		add("1", "pod", pod, "owner_kind", "Job", "owner_name", job)
	case strings.Contains(q, "kube_pod_created"):
		add(created, "pod", pod)
	case strings.Contains(q, "container_"):
		usage := r.usage(q)
		if usage == "" {
			return
		}
		for c := range strings.SplitSeq(containers, ",") {
			add(usage, "namespace", namespace, "pod", pod, "container", c)
		}
	}
}

func jobPods(cpu, memory string) corev1.PodTemplateSpec {
	requests := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
	return corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever,
		Containers:    []corev1.Container{{Name: "app", Image: "example", Resources: corev1.ResourceRequirements{Requests: requests}}},
	}}
}

func (k *kindsEnv) cronJob(t *testing.T, name string, suspend bool) *batchv1.CronJob {
	t.Helper()
	obj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k.key.Namespace},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 * * * *", Suspend: &suspend, JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: jobPods("2", "4Gi")}},
		},
	}
	k.create(t, obj, nil)
	return obj
}

func (k *kindsEnv) job(t *testing.T, name string, annotations map[string]string, owner *unstructured.Unstructured) {
	t.Helper()
	k.create(t, &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k.key.Namespace, Annotations: annotations},
		Spec:       batchv1.JobSpec{Template: jobPods("2", "4Gi")},
	}, owner)
}

// activeTailoring returns one that writes to a.yaml.
func (k *kindsEnv) activeTailoring(t *testing.T, kind, name, file string) client.ObjectKey {
	t.Helper()
	key := k.tailoring(t, strings.ToLower(kind)+"-"+name, autoscalingv1alpha1.TargetRef{APIVersion: "batch/v1", Kind: kind, Name: name})
	tl := k.get(t, key)
	tl.Spec.Paused, tl.Spec.WriteBack.Path = false, file
	require.NoError(t, k.client.Update(t.Context(), tl))
	return key
}

const cronJobYAML = `apiVersion: batch/v1
kind: CronJob
metadata:
  name: %s
spec:
  schedule: "0 * * * *"
  jobTemplate:
    spec:
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: app
              image: example
              resources:
                requests:
                  cpu: "2"
                  memory: 4Gi
`

func repeated(n int, run fakeRun) []fakeRun {
	out := make([]fakeRun, n)
	for i := range out {
		out[i] = run
		out[i].ago = time.Duration(i+1) * time.Hour
	}
	return out
}

func TestEnvtest_CronJobs(t *testing.T) {
	const mib = 1 << 20
	k := newKindsEnv(t, "app")
	usage := fakeRun{cpu: "0.1", memory: fmt.Sprint(100 * mib)}
	short, failed, running := usage, usage, usage
	short.cpu, short.memory, failed.failed, running.running = "", "", true, true

	peak := repeated(6, usage)
	peak[3].cpu, peak[3].memory = "0.4", fmt.Sprint(300*mib)
	k.runs = map[string][]fakeRun{
		"steady": repeated(6, usage), "peak": peak, "few": repeated(2, usage), "short": repeated(4, short), "suspended": repeated(6, usage),
		"failing": append(repeated(1, usage), repeated(5, failed)...), "mixed": append(repeated(5, usage), short, running),
		"never": {},
	}
	files := map[string]string{}
	for name := range k.runs {
		k.cronJob(t, name, name == "suspended")
		files[name+".yaml"] = fmt.Sprintf(cronJobYAML, name)
	}
	k.git = fakegit.New("main", files)
	now := time.Now().Add(time.Minute)
	analyzer := k.analyzer(func() time.Time { return now })
	analyzer.TargetKinds = k.registry
	analyze := func(t *testing.T, name string) *autoscalingv1alpha1.Tailoring {
		return k.reconcile(t, analyzer, k.activeTailoring(t, "CronJob", name, name+".yaml"))
	}
	reasons := func(tl *autoscalingv1alpha1.Tailoring) []string {
		out := []string{}
		for _, r := range tl.Status.LastAnalysis.Confidence.Reasons {
			if r.Code != autoscalingv1alpha1.ConfidenceMissingSignals {
				out = append(out, r.Code)
			}
		}
		return out
	}

	t.Run("sized from the peak of the last runs", func(t *testing.T) {
		steady, high := analyze(t, "steady"), analyze(t, "peak")
		for _, tt := range []struct {
			tl          *autoscalingv1alpha1.Tailoring
			cpu, memory int64
		}{{steady, 100, 100}, {high, 400, 300}} {
			c := tt.tl.Status.LastAnalysis.Containers[0]
			assert.Equal(t, tt.cpu, c.P95CPU.MilliValue())
			assert.Equal(t, tt.memory*mib, c.P99Memory.Value())
			assert.Greater(t, c.Recommended.Requests.CPU.MilliValue(), tt.cpu, "with a buffer")
			assert.Greater(t, c.Recommended.Requests.Memory.Value(), tt.memory*mib)
			assert.Nil(t, tt.tl.Status.LastAnalysis.Replicas)
			assert.Equal(t, ptr.To[int64](86400), tt.tl.Status.LastAnalysis.PodSecondsPerDay)
			assert.EqualValues(t, 6, tt.tl.Status.LastAnalysis.Runs.Complete)
			assert.Nil(t, tt.tl.Status.ProfileRecommendation)
			require.Len(t, tt.tl.Status.Changes, 1, "%+v", tt.tl.Status.Conditions)
			assert.Equal(t, ptr.To[int64](86400), tt.tl.Status.Changes[0].PodSecondsPerDay)
			assert.Equal(t, ptr.To[int64](86400), tt.tl.Status.RecommendationHistory[0].PodSecondsPerDay)
		}
		content, _ := k.git.File("sartor/example/cronjob-steady", "steady.yaml")
		assert.Contains(t, content, fmt.Sprintf("cpu: %q", steady.Status.LastAnalysis.Containers[0].Recommended.Requests.CPU.String()))
		assert.Contains(t, content, `schedule: "0 * * * *"`)
		var body string
		for _, pr := range k.git.PullRequests() {
			body += k.git.Body(pr.Number)
		}
		assert.Contains(t, body, "| Highest CPU | 400m |")
		assert.NotContains(t, body, "P95")
	})
	t.Run("too few runs lower nothing", func(t *testing.T) {
		tl := analyze(t, "few")
		assert.Equal(t, autoscalingv1alpha1.ConfidenceLow, tl.Status.LastAnalysis.Confidence.Level)
		assert.Equal(t, []string{autoscalingv1alpha1.ConfidenceFewRuns}, reasons(tl))
		assert.Empty(t, tl.Status.Changes)
	})
	t.Run("failed runs lower nothing", func(t *testing.T) {
		tl := analyze(t, "failing")
		assert.Equal(t, autoscalingv1alpha1.ConfidenceLow, tl.Status.LastAnalysis.Confidence.Level)
		assert.ElementsMatch(t, []string{autoscalingv1alpha1.ConfidenceFewRuns, autoscalingv1alpha1.ConfidenceFailedRuns}, reasons(tl))
		assert.EqualValues(t, 5, tl.Status.LastAnalysis.Runs.Failed)
		assert.Empty(t, tl.Status.Changes)
	})
	t.Run("runs without samples and running ones are counted", func(t *testing.T) {
		tl := analyze(t, "mixed")
		runs := tl.Status.LastAnalysis.Runs
		assert.EqualValues(t, []int32{7, 5, 1, 1}, []int32{runs.Considered, runs.Complete, runs.WithoutSamples, runs.Unfinished})
		assert.Equal(t, []string{autoscalingv1alpha1.ConfidenceRunsWithoutSamples}, reasons(tl))
	})
	t.Run("no run has samples", func(t *testing.T) {
		tl := analyze(t, "short")
		assert.Nil(t, tl.Status.LastAnalysis)
		assert.Equal(t, "NoMetrics", reason(tl, ConditionTypeAnalyzed))
		assert.Contains(t, condition(tl, ConditionTypeAnalyzed).Message, "none of the last 4 runs has usage samples")
	})
	t.Run("no run was seen", func(t *testing.T) {
		tl := analyze(t, "never")
		assert.Nil(t, tl.Status.LastAnalysis)
		assert.Contains(t, condition(tl, ConditionTypeAnalyzed).Message, "no run was seen in the last 7 days")
	})
	t.Run("suspended", func(t *testing.T) {
		tl := analyze(t, "suspended")
		assert.Equal(t, ptr.To[int64](0), tl.Status.LastAnalysis.PodSecondsPerDay)
		assert.Len(t, tl.Status.Changes, 1)
	})
}

// A Job can't be changed, unless what deploys it creates it again.
func TestEnvtest_Jobs(t *testing.T) {
	k := newKindsEnv(t, "app")
	nightly := k.cronJob(t, "nightly", false)
	owner := &unstructured.Unstructured{}
	owner.SetAPIVersion("batch/v1")
	owner.SetKind("CronJob")
	owner.SetName(nightly.Name)
	owner.SetUID(nightly.UID)
	k.job(t, "import", nil, nil)
	k.job(t, "hook", map[string]string{"helm.sh/hook": "pre-upgrade"}, nil)
	k.job(t, "nightly-1", nil, owner)
	hook := `apiVersion: batch/v1
kind: Job
metadata:
  name: hook
  annotations:
    helm.sh/hook: pre-upgrade
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: app
          image: example
          resources:
            requests:
              cpu: "2"
              memory: 4Gi
`
	k.git = fakegit.New("main", map[string]string{"hook.yaml": hook, "a.yaml": hook})
	now := time.Now().Add(time.Minute)
	analyzer := k.analyzer(func() time.Time { return now })
	analyzer.TargetKinds = k.registry

	tl := k.reconcile(t, analyzer, k.activeTailoring(t, "Job", "import", "a.yaml"))
	require.NotNil(t, tl.Status.LastAnalysis, "%+v", tl.Status.Conditions)
	assert.Equal(t, ReasonTargetImmutable, reason(tl, ConditionTypeReady))
	assert.Equal(t, ptr.To[int64](0), tl.Status.LastAnalysis.PodSecondsPerDay, "nothing to save")
	assert.Equal(t, autoscalingv1alpha1.ConfidenceLow, tl.Status.LastAnalysis.Confidence.Level)
	assert.Nil(t, condition(tl, ConditionTypeOwnedByResource))
	assert.Zero(t, k.git.Commits())

	tl = k.reconcile(t, analyzer, k.activeTailoring(t, "Job", "hook", "hook.yaml"))
	assert.NotEqual(t, ReasonTargetImmutable, reason(tl, ConditionTypeReady))
	assert.Equal(t, ptr.To[int64](86400), tl.Status.LastAnalysis.PodSecondsPerDay)

	tl = k.reconcile(t, analyzer, k.activeTailoring(t, "Job", "nightly-1", "a.yaml"))
	assert.Contains(t, condition(tl, ConditionTypeOwnedByResource).Message, "was generated by CronJob example/nightly")
	assert.Contains(t, condition(tl, ConditionTypeOwnedByResource).Message, "Target the CronJob instead")
	assert.Equal(t, ReasonTargetImmutable, reason(tl, ConditionTypeReady))

	k.activeTailoring(t, "CronJob", "nightly", "a.yaml")
	now = now.Add(24 * time.Hour)
	tl = k.reconcile(t, analyzer, client.ObjectKey{Namespace: k.key.Namespace, Name: "job-nightly-1"})
	assert.Equal(t, ReasonOwnerTargeted, reason(tl, ConditionTypeReady))

	tl = k.reconcile(t, analyzer, k.activeTailoring(t, "Job", "deleted", "a.yaml"))
	assert.Equal(t, ReasonTargetNotFound, reason(tl, ConditionTypeReady))
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, "ttlSecondsAfterFinished")
}
