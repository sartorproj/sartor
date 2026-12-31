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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	sizing "github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/service"
)

const (
	hpaFile     = "hpa.yaml"
	hpaManifest = `apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata: {name: api}
spec:
  scaleTargetRef: {apiVersion: apps/v1, kind: Deployment, name: api}
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: 50
`
	inGitWithHPA = `{"writeBack": {"repository": "https://github.com/acme/apps", "path": "east.yaml", "type": "raw", "autoscaler": {"path": "hpa.yaml"}}}`
	convertAll   = `{"priority": 1, "settings": {"autoscaling": {"utilizationTargets": "convert"}}}`
)

func inFile(content string) string {
	return strings.Replace(strings.Replace(content, "type: Utilization", "type: AverageValue", 1), "averageUtilization: 50", "averageValue: 100m", 1)
}

// scaled is a workload with an HPA in a cluster.
type scaled struct {
	*fixture
	git     *fakegit.Provider
	east    *fleettest.Cluster
	metrics *fleettest.Prometheus
	server  *Fleet
	later   atomic.Int64
	// name is what the server calls it.
	name      string
	tailoring *autoscalingv1alpha1.Tailoring
	workload  *appsv1.Deployment
	hpa       *autoscalingv2.HorizontalPodAutoscaler
	cpu       atomic.Pointer[string]
	// usage is that of a pod, in cores.
	usage float64
}

// newScaled returns pods that request 200m and an HPA that adds pods at 50% of
// it. They are only known from a policy without a Tailoring.
func newScaled(t *testing.T, withTailoring bool) *scaled {
	s := &scaled{fixture: newFixture(t), name: unnamed, usage: 0.1, workload: deployment("api")}
	s.git = s.fixture.git()
	s.git.SetFile("main", hpaFile, hpaManifest)
	s.atelier.Spec.PRSettings.CooldownPeriod = new(autoscalingv1alpha1.Duration("1440h"))
	s.workload.Spec.Replicas = new(int32(3))
	s.hpa = &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "api"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "api"},
			MinReplicas:    new(int32(2)), MaxReplicas: 10,
			Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
				Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: new(int32(50))},
			}}},
		},
	}
	s.reports("200m")
	s.metrics = healthy(0.1)
	answer := s.metrics.Before
	s.metrics.Before = func(w http.ResponseWriter, query string) bool {
		if !strings.HasPrefix(query, "label_replace(count(") || !strings.Contains(query, `"sartor_source", "requests"`) {
			return answer(w, query)
		}
		request := resource.MustParse(*s.cpu.Load())
		sample := func(agg string, value float64) string {
			return fmt.Sprintf(`{"metric": {"container": "app", "resource": "cpu", "sartor_source": "requests", "sartor_agg": %q}, "value": [0, "%g"]}`, agg, value)
		}
		_, _ = fmt.Fprintf(w, `{"status": "success", "data": {"resultType": "vector", "result": [{"metric": {"sartor_source": "pods"}, "value": [0, "3"]}, %s, %s, %s]}}`,
			sample("min", request.AsApproximateFloat64()), sample("max", request.AsApproximateFloat64()), sample("count", 3))
		return true
	}
	if withTailoring {
		s.name = "api"
		s.tailoring = written("api", "east.yaml")
		s.tailoring.Spec.WriteBack.Autoscaler = &autoscalingv1alpha1.AutoscalerWriteBack{Path: hpaFile}
	} else {
		s.override(inGitWithHPA)
	}
	s.policy("all", convertAll)
	s.east = s.cluster("east", s.metrics, s.objects()...)
	s.server = s.fixture.server(s.db)
	s.server.Now = func() time.Time { return time.Now().Add(time.Duration(s.later.Load())) }
	s.server.started = time.Time{}
	return s
}

func (s *scaled) objects() []client.Object {
	out := []client.Object{s.workload, s.hpa, namespaceObject()}
	if s.tailoring != nil {
		out = append(out, s.tailoring)
	}
	return out
}

func (s *scaled) run() {
	s.syncAlways(s.server)
	s.analyze(s.server)
	s.track(s.server)
}

// reports is what the running pods request and the HPA reports then.
func (s *scaled) reports(cpu string) {
	s.cpu.Store(&cpu)
	percent := int32(100 * s.usage / new(resource.MustParse(cpu)).AsApproximateFloat64())
	s.hpa.Status.CurrentMetrics = []autoscalingv2.MetricStatus{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricStatus{
		Name: corev1.ResourceCPU, Current: autoscalingv2.MetricValueStatus{AverageUtilization: &percent, AverageValue: resource.NewMilliQuantity(int64(1000*s.usage), resource.DecimalSI)},
	}}}
}

// applyRequests makes the requests of a change live, and applyTarget its target.
func (s *scaled) applyRequests() {
	s.t.Helper()
	want := s.now().Changes[0].Written[0].Requests
	requests := s.workload.Spec.Template.Spec.Containers[0].Resources.Requests
	if want.CPU != nil {
		requests[corev1.ResourceCPU] = *want.CPU
		s.reports(want.CPU.String())
	}
	if want.Memory != nil {
		requests[corev1.ResourceMemory] = *want.Memory
	}
	s.east.Send(s.t, s.objects()...)
}

func (s *scaled) applyTarget() {
	s.t.Helper()
	target := &s.hpa.Spec.Metrics[0].Resource.Target
	target.Type, target.AverageUtilization, target.AverageValue = autoscalingv2.AverageValueMetricType, nil, new(resource.MustParse("100m"))
	s.hpa.Status.CurrentMetrics[0].Resource.Current.AverageUtilization = nil
	s.east.Send(s.t, s.objects()...)
}

func (s *scaled) now() *autoscalingv1alpha1.TailoringStatus {
	s.t.Helper()
	return s.waitFor(s.east, s.name)
}

// after returns the status once there is one like this at a later time.
func (s *scaled) after(later time.Duration, what string, is func(*autoscalingv1alpha1.TailoringStatus) bool) *autoscalingv1alpha1.TailoringStatus {
	s.t.Helper()
	s.later.Add(int64(later))
	before := s.now().LastAnalysis.Timestamp
	var status *autoscalingv1alpha1.TailoringStatus
	s.eventually(func() bool {
		s.exec("UPDATE jobs SET run_at = now() WHERE leased_until IS NULL")
		status = s.status(s.east, s.name)
		return status.LastAnalysis.Timestamp != before && is(status)
	}, what)
	return status
}

func (s *scaled) pullRequest() *autoscalingv1alpha1.TailoringStatus {
	s.t.Helper()
	var status *autoscalingv1alpha1.TailoringStatus
	s.eventually(func() bool { status = s.status(s.east, s.name); return status != nil && status.PRNumber != 0 }, "no pull request")
	return status
}

func (s *scaled) merge() {
	s.t.Helper()
	status := s.now()
	for _, path := range []string{"east.yaml", hpaFile} {
		content, _ := s.git.File(status.BranchName, path)
		s.git.SetFile("main", path, content)
	}
	s.git.MergePR(status.PRNumber, time.Now(), "abc")
	s.eventually(func() bool {
		s.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request' AND leased_until IS NULL")
		return s.now().PRState == autoscalingv1alpha1.PRStateMerged
	}, "it wasn't seen")
}

func phaseIs(want autoscalingv1alpha1.VerificationPhase) func(*autoscalingv1alpha1.TailoringStatus) bool {
	return func(s *autoscalingv1alpha1.TailoringStatus) bool {
		v := s.Changes[0].Verification
		return v != nil && v.CheckedAt != nil && v.Phase == want
	}
}

func readyIs(reason string) func(*autoscalingv1alpha1.TailoringStatus) bool {
	return func(s *autoscalingv1alpha1.TailoringStatus) bool {
		return meta.FindStatusCondition(s.Conditions, engine.ConditionTypeReady).Reason == reason
	}
}

func conversionTarget(t *testing.T, s *autoscalingv1alpha1.TailoringStatus) autoscalingv1alpha1.ConversionTarget {
	t.Helper()
	require.NotNil(t, s.Scaling)
	require.NotNil(t, s.Scaling.Conversion)
	require.Len(t, s.Scaling.Conversion.Targets, 1)
	return s.Scaling.Conversion.Targets[0]
}

// TestConversion_Verified goes from the pull request to a verified change, with
// the requests live long before the target.
func TestConversion_Verified(t *testing.T) {
	for name, withTailoring := range map[string]bool{"a Tailoring": true, "only a policy": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScaled(t, withTailoring)
			s.run()
			status := s.pullRequest()
			assert.Equal(t, autoscalingv1alpha1.TargetConverted, conversionTarget(t, status).State)
			assert.Equal(t, 1, s.git.Commits())
			workload, _ := s.git.File(status.BranchName, "east.yaml")
			assert.Contains(t, workload, "cpu: 120m")
			hpa, _ := s.git.File(status.BranchName, hpaFile)
			assert.Equal(t, inFile(hpaManifest), hpa)
			assert.Contains(t, s.git.Body(status.PRNumber), "### Scaling targets")
			change := status.Changes[0].Autoscaling
			require.NotNil(t, change)
			assert.Equal(t, hpaFile, change.Path)
			assert.Nil(t, change.LiveAt)

			s.merge()
			s.applyRequests()
			status = s.after(7*time.Hour, "no warning", func(s *autoscalingv1alpha1.TailoringStatus) bool {
				return meta.IsStatusConditionTrue(s.Conditions, engine.ConditionTypeAutoscalerNotUpdated)
			})
			assert.Contains(t, meta.FindStatusCondition(status.Conditions, engine.ConditionTypeAutoscalerNotUpdated).Message, "has a cpu target of 50%, not the 100m that was written")
			assert.Equal(t, sizing.ReasonGitDiffersFromCluster, conversionTarget(t, status).Reason)
			assert.Equal(t, "120m", cpuRequest(t, status))
			assert.Len(t, s.git.PullRequests(), 1)

			s.applyTarget()
			status = s.after(7*time.Hour, "not live", phaseIs(autoscalingv1alpha1.VerificationObserving))
			assert.NotNil(t, status.Changes[0].Autoscaling.LiveAt)
			assert.Nil(t, meta.FindStatusCondition(status.Conditions, engine.ConditionTypeAutoscalerNotUpdated))
			status = s.after(80*time.Hour, "not verified", phaseIs(autoscalingv1alpha1.VerificationVerified))
			assert.Equal(t, autoscalingv1alpha1.TargetFixed, conversionTarget(t, status).State)
			assert.Len(t, s.git.PullRequests(), 1, "nothing is left to change")
			assert.Equal(t, 1, s.git.Commits())
		})
	}
}

// TestConversion_TargetFirst has an autoscaler that is applied before the pods.
func TestConversion_TargetFirst(t *testing.T) {
	s := newScaled(t, true)
	s.run()
	s.pullRequest()
	s.merge()
	s.applyTarget()
	status := s.after(7*time.Hour, "the target isn't live", func(s *autoscalingv1alpha1.TailoringStatus) bool { return s.Changes[0].Autoscaling.LiveAt != nil })
	assert.Equal(t, autoscalingv1alpha1.VerificationAwaitingRollout, status.Changes[0].Verification.Phase)
	assert.Nil(t, meta.FindStatusCondition(status.Conditions, engine.ConditionTypeAutoscalerNotUpdated))
	s.applyRequests()
	s.after(7*time.Hour, "not live", phaseIs(autoscalingv1alpha1.VerificationObserving))
}

// TestConversion_TurnedOff takes the target out of the open pull request at once.
func TestConversion_TurnedOff(t *testing.T) {
	s := newScaled(t, true)
	s.run()
	s.pullRequest()
	s.deletePolicy("all")
	s.policy("all", strings.Replace(convertAll, `"convert"`, `"keep"`, 1))
	status := s.after(7*time.Hour, "it still converts", func(s *autoscalingv1alpha1.TailoringStatus) bool { return s.Changes[0].Autoscaling == nil })
	hpa, _ := s.git.File(status.BranchName, hpaFile)
	assert.Equal(t, hpaManifest, hpa)
	assert.NotContains(t, s.git.Body(status.PRNumber), "### Scaling targets")
	assert.Equal(t, 2, s.git.Commits())
	s.after(7*time.Hour, "it is still open", func(s *autoscalingv1alpha1.TailoringStatus) bool { return true })
	assert.Equal(t, 2, s.git.Commits())
}

// TestConversion_EditedPullRequest has a reviewer who sets another target.
func TestConversion_EditedPullRequest(t *testing.T) {
	s := newScaled(t, true)
	s.run()
	status := s.pullRequest()
	edited := strings.Replace(inFile(hpaManifest), "100m", "90m", 1)
	s.git.SetFile(status.BranchName, hpaFile, edited)
	s.metrics.CPU = 0.06
	status = s.after(90*24*time.Hour, "it wasn't seen", readyIs(engine.ReasonScalingTargetEdited))
	assert.Contains(t, readyCondition(t, status).Message, "90m")
	hpa, _ := s.git.File(status.BranchName, hpaFile)
	assert.Equal(t, edited, hpa)
	assert.Equal(t, 1, s.git.Commits())
}

// TestConversion_NothingWritten has everything that Git or the cluster can say
// against a conversion.
func TestConversion_NothingWritten(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*scaled)
		state  autoscalingv1alpha1.TargetConversionState
		reason string
		// says is in the message.
		says string
	}{
		"edited in the cluster": {
			func(s *scaled) {
				s.hpa.Spec.Metrics[0].Resource.Target.AverageUtilization = new(int32(60))
				s.east.Send(s.t, s.objects()...)
			}, autoscalingv1alpha1.TargetWaiting, sizing.ReasonGitDiffersFromCluster, "50% in Git and 60% in the cluster",
		},
		"not in the file": {
			func(s *scaled) { s.git.SetFile("main", hpaFile, manifest) },
			autoscalingv1alpha1.TargetNotConvertible, writer.ReasonAutoscalerNotInGit, "hpa.yaml",
		},
		"another cluster with the same file": {
			func(s *scaled) {
				west := written("api", "west.yaml")
				west.Spec.WriteBack.Autoscaler = s.tailoring.Spec.WriteBack.Autoscaler
				s.cluster("west", nil, west, deployment("api"), namespaceObject())
			}, autoscalingv1alpha1.TargetNotConvertible, writer.ReasonSharedFile, "in cluster west",
		},
		"another workload without a Tailoring": {
			func(s *scaled) {
				s.cluster("west", nil, deployment("api"), namespaceObject())
				s.overrideIn("west", strings.Replace(inGitWithHPA, "east.yaml", "west.yaml", 1))
			}, autoscalingv1alpha1.TargetNotConvertible, writer.ReasonSharedFile, "in cluster west",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScaled(t, true)
			tt.change(s)
			s.sync(s.server)
			s.analyze(s.server)
			target := conversionTarget(t, s.now())
			assert.Equal(t, tt.state, target.State)
			assert.Equal(t, tt.reason, target.Reason)
			assert.Contains(t, target.Message, tt.says)
			content, _ := s.git.File(newBranch, hpaFile)
			assert.NotContains(t, content, "AverageValue")
			if tt.state == autoscalingv1alpha1.TargetWaiting {
				if workload, ok := s.git.File(newBranch, "east.yaml"); ok {
					assert.Contains(t, workload, "cpu: 200m", "the request waits for the target")
				}
			}
		})
	}
}

// TestConversion_RateLimit has a Git provider that wants a pause: comparing the
// targets counts for it too, and nobody asks meanwhile.
func TestConversion_RateLimit(t *testing.T) {
	s := newScaled(t, true)
	git := faulty{s.git, &atomic.Pointer[error]{}, &atomic.Int32{}}
	git.err.Store(new(error(&provider.RateLimitError{ResetAt: time.Now().Add(20 * time.Minute), Err: errors.New("too many requests")})))
	s.gitProvider = git
	s.server = s.fixture.server(s.db)
	s.sync(s.server)
	s.analyze(s.server)
	target := conversionTarget(t, s.now())
	assert.Equal(t, autoscalingv1alpha1.TargetWaiting, target.State)
	assert.Equal(t, sizing.ReasonGitUnavailable, target.Reason)
	assert.EqualValues(t, 1, git.asked.Load())
	assert.Equal(t, "200m", cpuRequest(t, s.now()), "today's request stays until the target is known")
}

// TestConversion_Apply lets somebody write it who sees the target before.
func TestConversion_Apply(t *testing.T) {
	s := newScaled(t, true)
	s.exec("DELETE FROM policies")
	s.policy("all", strings.Replace(convertAll, `"priority": 1`, `"priority": 1, "mode": "recommend"`, 1))
	s.sync(s.server)
	stop := s.analyze(s.server)
	target := conversionTarget(t, s.now())
	stop()
	assert.Equal(t, autoscalingv1alpha1.TargetConvertible, target.State, "nothing may be written yet")
	require.Empty(t, s.git.PullRequests())

	s.exec("DELETE FROM policies")
	s.policy("all", convertAll)
	stop = s.analyze(s.server)
	defer stop()
	s.track(s.server)
	s.after(7*time.Hour, "not converted", func(s *autoscalingv1alpha1.TailoringStatus) bool { return s.PRNumber != 0 })
	a := &asking{fixture: s.fixture, server: s.server, git: s.git, east: s.east}
	plan := a.apply(false)
	assert.Equal(t, service.ResultPlanned, plan.Result, plan.Message)
	require.NotNil(t, plan.Autoscaling)
	assert.Equal(t, hpaFile, plan.Autoscaling.Path)
	assert.Equal(t, "100m", plan.Autoscaling.Targets[0].After.AverageValue.String())
	got := a.apply(true)
	assert.Equal(t, service.ResultApplied, got.Result, got.Message)
	assert.Equal(t, "Unchanged", got.Outcome)
}

// TestConversion_OpenPullRequest has a pull request that was opened before the
// target could be converted, or whose target can't stay converted.
func TestConversion_OpenPullRequest(t *testing.T) {
	renamed := strings.Replace(hpaManifest, "{name: api}", "{name: api-v2}", 1)
	inWorkload := manifest + "---\n" + hpaManifest
	t.Run("the autoscaler is added to the target branch", func(t *testing.T) {
		t.Parallel()
		s := newScaled(t, true)
		s.tailoring.Spec.WriteBack.Autoscaler = nil
		s.east.Send(t, s.objects()...)
		s.run()
		status := s.pullRequest()
		assert.Equal(t, writer.ReasonAutoscalerNotInGit, conversionTarget(t, status).Reason)
		before, _ := s.git.File(status.BranchName, "east.yaml")

		s.git.SetFile("main", "east.yaml", inWorkload)
		for range 3 {
			status = s.after(61*24*time.Hour, "it isn't refused", func(s *autoscalingv1alpha1.TailoringStatus) bool {
				return conversionTarget(t, s).State == autoscalingv1alpha1.TargetNotConvertible
			})
			message := conversionTarget(t, status).Message
			assert.Contains(t, message, fmt.Sprintf("pull request #%d", status.PRNumber))
			assert.Contains(t, message, "Update its branch "+status.BranchName+" from main")
			assert.NotEqual(t, engine.ReasonWriteBackFailed, readyCondition(t, status).Reason)
		}
		content, _ := s.git.File(status.BranchName, "east.yaml")
		assert.Equal(t, before, content)
		assert.Len(t, s.git.PullRequests(), 1)
		assert.Equal(t, 1, s.git.Commits())

		s.git.SetFile(status.BranchName, "east.yaml", content+"---\n"+hpaManifest)
		status = s.after(61*24*time.Hour, "it isn't converted", func(s *autoscalingv1alpha1.TailoringStatus) bool {
			return s.Changes[0].Autoscaling != nil
		})
		content, _ = s.git.File(status.BranchName, "east.yaml")
		assert.Contains(t, content, "averageValue: 100m")
		assert.Contains(t, content, "cpu: 120m")
		assert.Len(t, s.git.PullRequests(), 1)
	})

	for name, tt := range map[string]struct {
		change func(s *scaled, branch string)
		// file has the content the branch must end with.
		file, content string
	}{
		"another path": {func(s *scaled, _ string) {
			s.git.SetFile("main", "other.yaml", hpaManifest)
			s.tailoring.Spec.WriteBack.Autoscaler.Path = "other.yaml"
			s.east.Send(s.t, s.objects()...)
		}, hpaFile, hpaManifest},
		"removed from the target branch": {func(s *scaled, _ string) {
			s.git.SetFile("main", hpaFile, manifest)
		}, hpaFile, hpaManifest},
		"removed from both": {func(s *scaled, branch string) {
			s.git.SetFile("main", hpaFile, manifest)
			s.git.SetFile(branch, hpaFile, manifest)
		}, hpaFile, manifest},
		"renamed on the target branch": {func(s *scaled, _ string) {
			s.git.SetFile("main", hpaFile, renamed)
		}, hpaFile, hpaManifest},
		"renamed in the pull request": {func(s *scaled, branch string) {
			s.git.SetFile(branch, hpaFile, inFile(renamed))
		}, hpaFile, renamed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScaled(t, true)
			s.run()
			status := s.pullRequest()
			require.NotNil(t, status.Changes[0].Autoscaling)
			tt.change(s, status.BranchName)
			status = s.after(61*24*time.Hour, "it isn't taken back", func(s *autoscalingv1alpha1.TailoringStatus) bool {
				return s.Changes[0].Autoscaling == nil
			})
			for range 2 {
				assert.NotEqual(t, engine.ReasonWriteBackFailed, readyCondition(t, status).Reason, readyCondition(t, status).Message)
				assert.Equal(t, autoscalingv1alpha1.TargetNotConvertible, conversionTarget(t, status).State)
				content, _ := s.git.File(status.BranchName, tt.file)
				assert.Equal(t, tt.content, content)
				content, _ = s.git.File(status.BranchName, "east.yaml")
				assert.Contains(t, content, "cpu: "+cpuRequest(t, status))
				status = s.after(61*24*time.Hour, "no analysis", func(*autoscalingv1alpha1.TailoringStatus) bool { return true })
			}
			assert.Len(t, s.git.PullRequests(), 1)
			assert.LessOrEqual(t, s.git.Commits(), 2)
		})
	}
}
