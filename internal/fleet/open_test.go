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

package fleet

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/service"
)

// withSidecar returns a Deployment and its manifest. The container app has the given
// memory request, and sidecar has 1Gi.
func withSidecar(name, memory string) (*appsv1.Deployment, string) {
	d := deployment(name)
	d.Spec.Replicas = new(int32(3))
	containers := d.Spec.Template.Spec.Containers
	sidecar := *containers[0].DeepCopy()
	sidecar.Name = "sidecar"
	containers[0].Resources.Requests[corev1.ResourceMemory] = resource.MustParse(memory)
	d.Spec.Template.Spec.Containers = append(containers, sidecar)
	text := strings.Replace(strings.Replace(manifest, "name: api", "name: "+name, 1), "memory: 1Gi", "memory: "+memory, 1)
	return d, text + `        - name: sidecar
          resources:
            requests:
              cpu: 200m
              memory: 1Gi
`
}

// TestOpenPullRequest_Raised has two containers and two workloads in one file. More
// usage makes only one value too low, which is raised during the cooldown.
func TestOpenPullRequest_Raised(t *testing.T) {
	const (
		inGit    = `"writeBack": {"repository": "https://github.com/acme/apps", "path": "east.yaml", "type": "raw"}`
		selected = `{"priority": 1, "scope": {"include": [{"names": ["api"]}]}, "settings": {"analysisWindow": "7d"}}`
	)
	for name, tt := range map[string]struct {
		policy, override string
		withoutTailoring bool
		cooldownOver     bool
		want             string
	}{
		"a Tailoring":              {want: "234Mi"},
		"after the cooldown":       {want: "234Mi", cooldownOver: true},
		"a Tailoring and a policy": {policy: `{"priority": 1, "guardrails": {"maxMemory": "220Mi"}}`, want: "220Mi"},
		"only a policy":            {policy: selected, override: "{" + inGit + "}", withoutTailoring: true, want: "234Mi"},
		"an override": {
			policy:           selected,
			override:         `{"settings": {"strategy": "percentile", "strategyParameters": {"limitsBufferPercent": 20}}, ` + inGit + "}",
			withoutTailoring: true, want: "216Mi",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			git := f.git()
			f.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration("168h"))
			api, apiFile := withSidecar("api", "256Mi")
			worker, workerFile := withSidecar("worker", "1Gi")
			file := apiFile + "---\n" + workerFile
			git.SetFile("main", "east.yaml", file)
			metrics := healthy(0.15)
			metrics.Containers, metrics.Memory = []string{"app", "sidecar"}, 60<<20
			other := written("worker", "east.yaml")
			other.Spec.Target.Name = "worker"
			objects, tailoring := []client.Object{api, worker, other, namespaceObject()}, unnamed
			if !tt.withoutTailoring {
				objects, tailoring = append(objects, written("api", "east.yaml")), "api"
			}
			if tt.override != "" {
				f.override(tt.override)
			}
			if tt.policy != "" {
				f.policy("all", tt.policy)
			}
			east := f.cluster("east", metrics, objects...)
			server := f.server(f.db)
			var later atomic.Int64
			server.Now = func() time.Time { return time.Now().Add(time.Duration(later.Load())) }
			server.started = time.Time{}
			f.syncAlways(server)
			f.analyze(server)
			var status, workerStatus *autoscalingv1alpha1.TailoringStatus
			f.eventually(func() bool {
				status, workerStatus = f.status(east, tailoring), f.status(east, "worker")
				return status != nil && status.PRNumber != 0 && workerStatus != nil && workerStatus.PRNumber != 0
			}, "no pull requests")
			again := func(by time.Duration) *autoscalingv1alpha1.TailoringStatus {
				later.Add(int64(by))
				first, second := f.status(east, tailoring).LastAnalysis.Timestamp, f.status(east, "worker").LastAnalysis.Timestamp
				f.eventually(func() bool {
					f.exec("UPDATE jobs SET run_at = now() WHERE leased_until IS NULL")
					return f.status(east, tailoring).LastAnalysis.Timestamp != first && f.status(east, "worker").LastAnalysis.Timestamp != second
				}, "not analyzed again")
				return f.status(east, tailoring)
			}
			before, _ := git.File(status.BranchName, "east.yaml")
			untouched, _ := git.File(workerStatus.BranchName, "east.yaml")
			require.Contains(t, before, "memory: 128Mi")
			require.Contains(t, before, workerFile)
			require.Contains(t, untouched, apiFile)
			require.Equal(t, 2, git.Commits())

			metrics.Memory = 180 << 20
			by := 7 * time.Hour
			if tt.cooldownOver {
				by = 8 * 24 * time.Hour
			}
			status = again(by)
			got, _ := git.File(status.BranchName, "east.yaml")
			assert.Equal(t, strings.Replace(before, "memory: 128Mi", "memory: "+tt.want, 1), got)
			if !tt.cooldownOver { // The usual update of the pull request does it then.
				assert.Contains(t, readyCondition(t, status).Message, "it raises the memory request of container app from 128Mi to "+tt.want)
			}
			assert.Contains(t, git.Body(status.PRNumber), fmt.Sprintf("| Memory | 256Mi | %s |", tt.want))

			again(7 * time.Hour)
			after, _ := git.File(workerStatus.BranchName, "east.yaml")
			assert.Equal(t, untouched, after, "the other workload has a pull request of its own")
			assert.Equal(t, 3, git.Commits())
			assert.Len(t, git.PullRequests(), 2)
		})
	}
}

// TestOpenPullRequest_RaisedWithConversion raises requests next to a target that the
// same pull request converts. The target stays as it is.
func TestOpenPullRequest_RaisedWithConversion(t *testing.T) {
	for name, withTailoring := range map[string]bool{"a Tailoring": true, "only a policy": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScaled(t, withTailoring)
			s.metrics.Memory = 300 << 20
			s.run()
			status := s.pullRequest()
			before, _ := s.git.File(status.BranchName, "east.yaml")
			require.Contains(t, before, "cpu: 120m\n              memory: 512Mi")

			s.metrics.CPU, s.metrics.Memory = 0.14, 600<<20
			status = s.after(7*time.Hour, "not raised", func(s *autoscalingv1alpha1.TailoringStatus) bool {
				return s.Changes[0].Written[0].Requests.CPU.String() != "120m"
			})
			after, _ := s.git.File(status.BranchName, "east.yaml")
			assert.Contains(t, after, "cpu: 168m\n              memory: 780Mi")
			hpa, _ := s.git.File(status.BranchName, hpaFile)
			assert.Equal(t, inFile(hpaManifest), hpa)
			body := s.git.Body(status.PRNumber)
			assert.Contains(t, body, "### Scaling targets")
			assert.NotContains(t, body, "can be closed")
			require.NotNil(t, status.Changes[0].Autoscaling)
			s.after(7*time.Hour, "not analyzed", func(*autoscalingv1alpha1.TailoringStatus) bool { return true })
			assert.Equal(t, 2, s.git.Commits())
		})
	}
}

// TestOpenPullRequest_WaitingTarget: the recommendation is only the live request while
// the target can't be compared with Git, which says nothing about the pull request.
func TestOpenPullRequest_WaitingTarget(t *testing.T) {
	s := newScaled(t, true)
	s.run()
	s.pullRequest()
	s.hpa.Spec.Metrics[0].Resource.Target.AverageUtilization = new(int32(60))
	s.east.Send(t, s.objects()...)
	status := s.after(7*time.Hour, "not waiting", func(s *autoscalingv1alpha1.TailoringStatus) bool {
		return conversionTarget(t, s).State == autoscalingv1alpha1.TargetWaiting
	})
	require.Equal(t, "200m", cpuRequest(t, status))
	content, _ := s.git.File(status.BranchName, "east.yaml")
	assert.Contains(t, content, "cpu: 120m")
	assert.Equal(t, 1, s.git.Commits())
	warning := service.PullRequestOf(&autoscalingv1alpha1.Tailoring{Status: *status}).Warning
	assert.Contains(t, warning, "Check pull request #1 before merging it: it lowers the cpu request of container app from 200m to 120m. "+
		"Sartor can't tell now whether that is enough and doesn't raise it. The reason: ")
	assert.Contains(t, readyCondition(t, status).Message, warning)

	s.hpa.Spec.Metrics[0].Resource.Target.AverageUtilization = new(int32(50))
	s.east.Send(t, s.objects()...)
	status = s.after(7*time.Hour, "still waiting", func(s *autoscalingv1alpha1.TailoringStatus) bool {
		return conversionTarget(t, s).State == autoscalingv1alpha1.TargetConverted
	})
	assert.Empty(t, service.PullRequestOf(&autoscalingv1alpha1.Tailoring{Status: *status}).Warning)
}
