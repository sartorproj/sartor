/*
Copyright 2025 Sartor Authors.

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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// goldenStep is one reconcile of a sequence and everything it left behind.
type goldenStep struct {
	Step    string   `json:"step"`
	Requeue string   `json:"requeue"`
	Error   string   `json:"error,omitempty"`
	Log     []string `json:"log"`
	Queries int      `json:"queries"`
	Git     []string `json:"git"`
	// PullRequests, Files and Status hold what changed.
	PullRequests []provider.PullRequest     `json:"pullRequests,omitempty"`
	Files        map[string][]string        `json:"files,omitempty"`
	Status       map[string]json.RawMessage `json:"status"`
}

// goldenRun records a sequence of analyses and pull request checks of the
// Tailoring web.
type goldenRun struct {
	*mmFixture
	t       *testing.T
	tracker *PullRequestReconciler
	log     []string
	last    struct {
		pullRequests, files string
		status              map[string]json.RawMessage
	}
	steps []goldenStep
}

func newGoldenRun(t *testing.T, mutate ...func(*autoscalingv1alpha1.Tailoring)) *goldenRun {
	t.Helper()
	mutate = append([]func(*autoscalingv1alpha1.Tailoring){func(tl *autoscalingv1alpha1.Tailoring) { tl.Generation = 1 }}, mutate...)
	r := &goldenRun{t: t, mmFixture: newMetricsModeFixture(t, mmTailoring("web", mutate...))}
	r.now = goldenNow
	r.ctx = log.IntoContext(context.Background(), funcr.New(func(prefix, args string) {
		r.log = append(r.log, strings.TrimSpace(prefix+" "+args))
	}, funcr.Options{Verbosity: 1}))
	r.tracker = &PullRequestReconciler{
		Client: r.reader, ControllerNamespace: wbControllerNS, NewGitProvider: r.reconciler.NewGitProvider,
		now: func() time.Time { return r.now },
	}
	return r
}

func (r *goldenRun) record(step string, reconcile func(context.Context, ctrl.Request) (ctrl.Result, error)) {
	r.t.Helper()
	r.log = []string{}
	queries, calls := r.backend.count(), len(r.git.Calls)
	key := types.NamespacedName{Namespace: mmTailoringNS, Name: "web"}
	res, err := reconcile(r.ctx, ctrl.Request{NamespacedName: key})
	tl := &autoscalingv1alpha1.Tailoring{}
	require.NoError(r.t, r.client.Get(r.ctx, key, tl))
	out := goldenStep{
		Step: step, Requeue: res.RequeueAfter.Round(time.Millisecond).String(), Log: r.log,
		Queries: r.backend.count() - queries, Git: append([]string{}, r.git.Calls[calls:]...), Status: map[string]json.RawMessage{},
	}
	if err != nil {
		out.Error = err.Error()
	}
	files := map[string][]string{}
	for _, path := range []string{mmPath, workerPath} {
		if content, ok := r.git.File(mmBranch, path); ok {
			files[path] = strings.Split(content, "\n")
		}
	}
	changed := func(last *string, v any) bool {
		now, err := json.Marshal(v)
		require.NoError(r.t, err)
		before := *last
		*last = string(now)
		return before != *last
	}
	if prs := r.git.PullRequests(); changed(&r.last.pullRequests, prs) {
		out.PullRequests = prs
	}
	if changed(&r.last.files, files) {
		out.Files = files
	}
	status := statusFields(r.t, tl.Status)
	for field, now := range status {
		if string(now) != string(r.last.status[field]) {
			out.Status[field] = now
		}
	}
	for field := range r.last.status {
		if _, ok := status[field]; !ok {
			out.Status[field] = json.RawMessage("null")
		}
	}
	r.last.status = status
	r.steps = append(r.steps, out)
}

// statusFields returns the fields of a status without wall clock times and
// without the explanation, which testdata/analysis covers.
func statusFields(t *testing.T, status autoscalingv1alpha1.TailoringStatus) map[string]json.RawMessage {
	t.Helper()
	if status.LastAnalysis != nil {
		status.LastAnalysis.Explanation = nil
	}
	raw, err := json.Marshal(status)
	require.NoError(t, err)
	fields := map[string]json.RawMessage{}
	require.NoError(t, json.Unmarshal([]byte(withoutWallClock(string(raw))), &fields))
	return fields
}

func (r *goldenRun) analyze(step string) {
	r.t.Helper()
	r.record("analyze: "+step, r.reconciler.Reconcile)
}

func (r *goldenRun) check(step string) {
	r.t.Helper()
	r.record("check the pull request: "+step, r.tracker.Reconcile)
}

// later lets the analysis be due again.
func (r *goldenRun) later() { r.now = r.now.Add(7 * time.Hour) }

func (r *goldenRun) endCooldown() {
	r.t.Helper()
	r.editStatus(r.t, func(s *autoscalingv1alpha1.TailoringStatus) { s.LastPRUpdateTime = nil })
}

var rfc3339 = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)`)

// withoutWallClock replaces the times that are not from the reconciler's clock.
func withoutWallClock(s string) string {
	return rfc3339.ReplaceAllStringFunc(s, func(v string) string {
		if at, err := time.Parse(time.RFC3339Nano, v); err == nil && time.Since(at).Abs() < time.Hour {
			return "<now>"
		}
		return v
	})
}

func goldenWriteBacks() map[string]func(*goldenRun) {
	setUsage := func(r *goldenRun, cpu, memory float64) {
		r.backend.set(func(b *metricsBackend) { b.cpuUsage, b.memUsage = cpu, memory })
	}
	snapshot := func(r *goldenRun, s workloadSnapshot) {
		r.backend.set(func(b *metricsBackend) { b.snapshots[mmTailoringNS] = s })
	}
	return map[string]func(*goldenRun){
		"merged-and-verified": func(r *goldenRun) {
			r.backend.set(func(b *metricsBackend) {
				b.safety = safetySamples(map[string]float64{"oom_kills": 0, "restarts": 0, "throttled_percent": 3, "cpu_limit": 1})
				s := cpuLimit(agreeing())
				s.extra = append(hpaSamples("keda-hpa-web", []string{"cpu"}, "web"), vpaSamples("Initial")...)
				b.snapshots[mmTailoringNS] = s
			})
			r.analyze("opens a pull request")
			r.analyze("not due")
			r.check("open")
			r.later()
			setUsage(r, 1.4, 700*mi)
			r.analyze("cooldown")
			r.later()
			r.endCooldown()
			r.analyze("adds a commit")
			r.later()
			r.endCooldown()
			r.analyze("nothing to change")
			r.git.MergePR(1, r.now, "abc")
			r.check("merged")
			r.check("nothing left to check")
			r.editStatus(r.t, func(s *autoscalingv1alpha1.TailoringStatus) { s.LastPRUpdateTime = ptrTo(metav1.Now()) })
			r.later()
			r.analyze("not live")
			r.backend.set(func(b *metricsBackend) {
				s := b.snapshots[mmTailoringNS]
				s.cpu, s.memory, s.memLimit = 0.375, 768*mi, 910*mi
				b.snapshots[mmTailoringNS] = s
			})
			r.later()
			r.analyze("live")
			r.now = r.now.Add(80 * time.Hour)
			r.analyze("observed")
		},
		"stops-lowering": func(r *goldenRun) {
			setUsage(r, 0.1, 200*mi)
			snapshot(r, cpuLimit(agreeing()))
			r.analyze("opens a pull request")
			r.backend.set(func(b *metricsBackend) { b.safety = safetySamples(oomSignals) })
			r.later()
			r.analyze("OOM kill during the cooldown")
			r.later()
			r.endCooldown()
			r.backend.set(func(b *metricsBackend) { b.safety, b.memUsage = safetySamples(throttleSignals), 420*mi })
			r.analyze("throttled below the threshold")
		},
		"cannot-stop-lowering": func(r *goldenRun) {
			setUsage(r, 0.1, 200*mi)
			snapshot(r, cpuLimit(agreeing()))
			r.analyze("opens a pull request")
			r.backend.set(func(b *metricsBackend) { b.safety = safetySamples(oomSignals) })
			r.later()
			r.reconciler.NewGitProvider = func(provider.Config) (provider.Provider, error) { return nil, errors.New("bad credentials") }
			r.analyze("Git fails")
		},
		"other-target": func(r *goldenRun) {
			r.git.SetFile("main", workerPath, strings.ReplaceAll(mmManifest, "name: web", "name: worker"))
			r.analyze("opens a pull request for web")
			r.edit(r.t, toWorker)
			r.endCooldown()
			r.analyze("now targets worker")
			r.git.MergePR(1, r.now, "abc")
			r.check("merged")
			r.later()
			r.endCooldown()
			r.analyze("opens a pull request for worker")
		},
		"ignored": func(r *goldenRun) {
			r.analyze("opens a pull request")
			r.git.SetPRState(1, "closed", false, SartorIgnoreLabel)
			r.check("closed with the label")
			r.later()
			r.endCooldown()
			setUsage(r, 2, 900*mi)
			r.analyze("nothing is written")
			r.git.SetLabels(1)
			r.check("without the label")
		},
		"checks-fail": func(r *goldenRun) {
			r.analyze("opens a pull request")
			r.git.FailGetPullRequest(errors.New("connection refused"))
			r.check("unreachable")
			r.git.FailGetPullRequest(fmt.Errorf("pull request: %w", provider.ErrNotFound))
			r.check("not found")
			r.git.FailGetPullRequest(&provider.RateLimitError{ResetAt: r.now.Add(10 * time.Minute), Err: errors.New("limit")})
			r.check("rate limit")
			r.git.FailGetPullRequest(nil)
			r.check("waits")
			r.now = r.now.Add(time.Hour)
			r.check("open")
		},
		"paused": func(r *goldenRun) {
			r.edit(r.t, func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Paused = true })
			r.analyze("paused")
			r.check("paused")
		},
		"write-back-off": func(r *goldenRun) {
			r.reconciler.EnableGitWriteBack = false
			r.analyze("write-back is off")
		},
		"below-threshold": func(r *goldenRun) {
			setUsage(r, 0.2, 425*mi)
			r.analyze("no large change")
		},
		"low-confidence": func(r *goldenRun) {
			setUsage(r, 0.05, 450*mi)
			r.backend.set(func(b *metricsBackend) {
				b.setQuiet(goldenNow)
				b.safety = append(b.safety, safetySamples(map[string]float64{
					"last_rollout": float64(goldenNow.Add(-48 * time.Hour).Unix()), "pods": 5, "short_lived_pods": 3,
				})...)
			})
			r.analyze("only raises")
		},
		"pods-disagree": func(r *goldenRun) {
			s := agreeing()
			s.minCPU = 0.1
			snapshot(r, s)
			r.analyze("rollout")
		},
		"write-back-fails": func(r *goldenRun) {
			r.edit(r.t, func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.WriteBack.Path = "missing.yaml" })
			r.analyze("no such file")
			r.later()
			r.edit(r.t, func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.WriteBack.Path = "../web.yaml" })
			r.analyze("invalid path")
			r.later()
			r.edit(r.t, func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.WriteBack.Path = mmPath })
			r.git.LabelErr = errors.New("could not add the labels: 403")
			atelier := &autoscalingv1alpha1.Atelier{}
			require.NoError(r.t, r.client.Get(r.ctx, types.NamespacedName{Name: "default"}, atelier))
			atelier.Spec.PRSettings.Labels = []string{"sartor"}
			require.NoError(r.t, r.client.Update(r.ctx, atelier))
			r.analyze("without labels")
		},
		"failures": func(r *goldenRun) {
			atelier := &autoscalingv1alpha1.Atelier{}
			require.NoError(r.t, r.client.Get(r.ctx, types.NamespacedName{Name: "default"}, atelier))
			require.NoError(r.t, r.client.Delete(r.ctx, atelier))
			r.analyze("no Atelier")
			atelier.ResourceVersion = ""
			require.NoError(r.t, r.client.Create(r.ctx, atelier))
			r.now = r.now.Add(5 * time.Minute)
			snapshot(r, workloadSnapshot{missing: true})
			r.analyze("no workload")
			r.now = r.now.Add(10 * time.Minute)
			r.backend.set(func(b *metricsBackend) { b.fail = true })
			r.analyze("no answer")
			r.now = r.now.Add(20 * time.Minute)
			r.backend.set(func(b *metricsBackend) { b.fail, b.noUsage = false, true })
			snapshot(r, agreeing())
			r.analyze("no usage")
			r.now = r.now.Add(40 * time.Minute)
			r.backend.set(func(b *metricsBackend) { b.noUsage = false })
			r.analyze("recovered")
		},
	}
}

// TestReconcile_GoldenWriteBack compares what sequences of analyses and pull
// request checks log, ask, write to Git and record with the files in
// testdata/writeback. After an intended change, run the test with -update and
// review the diff.
func TestReconcile_GoldenWriteBack(t *testing.T) {
	for name, run := range goldenWriteBacks() {
		t.Run(name, func(t *testing.T) {
			r := newGoldenRun(t)
			run(r)
			raw, err := json.Marshal(r.steps)
			require.NoError(t, err)
			atelier := &autoscalingv1alpha1.Atelier{}
			require.NoError(t, r.client.Get(r.ctx, types.NamespacedName{Name: "default"}, atelier))
			text := strings.ReplaceAll(withoutWallClock(string(raw)), atelier.Spec.Prometheus.URL, "http://prometheus.example")
			var steps any
			require.NoError(t, json.Unmarshal([]byte(text), &steps))
			assertGolden(t, filepath.Join("testdata", "writeback", name+".json"), steps)
		})
	}
}
