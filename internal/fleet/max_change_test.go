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
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/policies"
)

// newSteps returns a workload without an autoscaler of its own that requests cpu
// and uses usage.
func newSteps(t *testing.T, cpu string, usage float64) *scaled {
	s := newScaled(t, true)
	s.hpa.Spec.ScaleTargetRef.Name = "another"
	s.requests(cpu)
	s.metrics.CPU = usage
	return s
}

func (s *scaled) requests(cpu string) {
	s.workload.Spec.Template.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse(cpu)
	s.reports(cpu)
	s.git.SetFile("main", "east.yaml", strings.Replace(manifest, "cpu: 200m", "cpu: "+cpu, 1))
	s.east.Send(s.t, s.objects()...)
}

// steps merges and applies pull requests until there are no more, and returns the
// cpu request after each.
func (s *scaled) steps() (out []string) {
	s.t.Helper()
	for range 10 {
		number := s.pullRequest().PRNumber
		s.merge()
		s.applyRequests()
		out = append(out, s.workload.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String())
		s.after(7*time.Hour, "no analysis", anyStatus)
		if len(out) == 1 { // Git has the real time, so the later ones are old at once.
			assert.Len(s.t, s.git.PullRequests(), 1, "the next one waits for the cooldown")
		}
		for range 3 {
			if s.after(61*24*time.Hour, "no analysis", anyStatus).PRNumber != number {
				break
			}
		}
		if s.now().PRNumber == number {
			return out
		}
	}
	s.t.Fatalf("it doesn't stop: %v", out)
	return nil
}

func anyStatus(*autoscalingv1alpha1.TailoringStatus) bool { return true }

// TestMaxChange_Steps merges one pull request after the other.
func TestMaxChange_Steps(t *testing.T) {
	for name, tt := range map[string]struct {
		cpu   string
		usage float64
		want  []string
	}{
		"down": {"1", 0.1, []string{"500m", "250m", "125m"}},
		"up":   {"100m", 0.6, []string{"150m", "225m", "337m", "505m", "720m"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSteps(t, tt.cpu, tt.usage)
			s.run()
			assert.Equal(t, tt.want, s.steps())
		})
	}
}

// TestMaxChange_Converted limits the request several times, while the target is
// converted once and stays.
func TestMaxChange_Converted(t *testing.T) {
	s := newScaled(t, true)
	s.usage, s.metrics.CPU = 0.4, 0.4
	s.requests("2")
	s.exec("DELETE FROM policies")
	s.policy("all", `{"priority": 1, "settings": {"autoscaling": {"utilizationTargets": "convert", "cpuRequestFloor": "usage"}}}`)
	s.run()
	status := s.pullRequest()
	hpa, _ := s.git.File(status.BranchName, hpaFile)
	assert.Contains(t, hpa, "averageValue: 1000m")
	target := &s.hpa.Spec.Metrics[0].Resource.Target
	target.Type, target.AverageUtilization, target.AverageValue = "AverageValue", nil, new(resource.MustParse("1"))
	assert.Equal(t, []string{"1", "500m"}, s.steps())
	merged, _ := s.git.File("main", hpaFile)
	assert.Equal(t, hpa, merged)
}

// TestMaxChange_OpenBefore has a pull request from before there was a default. It
// gets the limit with its next update, and the later ones continue.
func TestMaxChange_OpenBefore(t *testing.T) {
	s := newSteps(t, "200m", 0.1667)
	res := &s.workload.Spec.Template.Spec.Containers[0].Resources
	res.Requests[corev1.ResourceMemory] = resource.MustParse("360Mi")
	res.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")}
	s.git.SetFile("main", "east.yaml", strings.Replace(manifest, "memory: 1Gi\n", "memory: 360Mi\n            limits:\n              memory: 2Gi\n", 1))
	s.east.Send(t, s.objects()...)
	memory := func() string {
		content, _ := s.git.File(s.now().BranchName, "east.yaml")
		values := regexp.MustCompile(`memory: (\S+)`).FindAllStringSubmatch(content, 2)
		return values[0][1] + " of " + values[1][1]
	}

	s.atelier.Spec.PRSettings.MaxChangePercent = new(int32(100))
	before := s.fixture.server(s.db)
	s.sync(before)
	stop := s.analyze(before)
	number := s.pullRequest().PRNumber
	stop()
	assert.Equal(t, "1Gi of 1Gi", memory(), "the request follows the limit, which the analysis lowers by 50%")

	s.atelier.Spec.PRSettings.MaxChangePercent = nil
	s.server = s.fixture.server(s.db)
	s.server.Now = func() time.Time { return time.Now().Add(time.Duration(s.later.Load())) }
	s.server.started = time.Time{}
	s.run()
	s.after(7*time.Hour, "no analysis", anyStatus)
	assert.Equal(t, "1Gi of 1Gi", memory(), "an update waits for the cooldown too")
	s.after(61*24*time.Hour, "it isn't limited", func(*autoscalingv1alpha1.TailoringStatus) bool { return memory() == "540Mi of 1Gi" })
	assert.Contains(t, s.git.Body(number), "memory request: 540Mi and not 1Gi yet")
	assert.Len(t, s.git.PullRequests(), 1)
	assert.Equal(t, 2, s.git.Commits())

	var steps []string
	for range 10 {
		number = s.now().PRNumber
		steps = append(steps, memory())
		s.merge()
		res.Limits[corev1.ResourceMemory] = *s.now().Changes[0].Written[0].Limits.Memory
		s.applyRequests()
		s.after(61*24*time.Hour, "no analysis", anyStatus)
		if s.after(61*24*time.Hour, "no analysis", anyStatus).PRNumber == number {
			break
		}
	}
	assert.Equal(t, []string{"540Mi of 1Gi", "512Mi of 512Mi", "390Mi of 390Mi"}, steps)
}

// TestMaxChange_OutOfMemory raises the memory of a container that is OOM-killed.
func TestMaxChange_OutOfMemory(t *testing.T) {
	for name, tt := range map[string]struct{ parameters, limit string }{
		"by default":   {"{}", "memory: 300Mi"},
		"with a limit": {`{"maxChangePercent": 50}`, "memory: 192Mi"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newScaled(t, false)
			s.hpa.Spec.ScaleTargetRef.Name = "another"
			s.exec("DELETE FROM policies")
			s.policy("all", `{"priority": 1, "settings": {"strategy": "percentile", "strategyParameters": `+tt.parameters+`}}`)
			healthy := s.metrics.Before
			s.metrics.Before = func(w http.ResponseWriter, query string) bool {
				if strings.Contains(query, `"oom_kills"`) {
					_, _ = w.Write([]byte(`{"status": "success", "data": {"resultType": "vector", "result": [
						{"metric": {"container": "app", "sartor_signal": "oom_kills"}, "value": [0, "2"]}]}}`))
					return true
				}
				if !strings.Contains(query, `"oom_possible"`) {
					return healthy(w, query)
				}
				answer := httptest.NewRecorder()
				healthy(answer, query)
				_, _ = w.Write([]byte(strings.NewReplacer(
					`"oom_possible"}, "value": [0, "0"]`, `"oom_possible"}, "value": [0, "2"]`,
					`"restarts"}, "value": [0, "0"]`, `"restarts"}, "value": [0, "2"]`,
					`"requests"}, "value": [0, "1"]}`, `"requests"}, "value": [0, "1"]}, {"metric": {"container": "app", "sartor_signal": "termination_reasons"}, "value": [0, "1"]}`,
				).Replace(answer.Body.String())))
				return true
			}
			res := &s.workload.Spec.Template.Spec.Containers[0].Resources
			res.Requests[corev1.ResourceMemory] = resource.MustParse("128Mi")
			res.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")}
			s.git.SetFile("main", "east.yaml", strings.Replace(manifest, "memory: 1Gi\n", "memory: 128Mi\n            limits:\n              memory: 128Mi\n", 1))
			s.east.Send(t, s.objects()...)
			s.run()
			content, _ := s.git.File(s.pullRequest().BranchName, "east.yaml")
			_, limits, _ := strings.Cut(content, "limits:")
			assert.Contains(t, limits, tt.limit)
		})
	}
}

// TestMaxChange_SameEverywhere has all sources of the limit. The analysis, the file
// in Git and the effective settings must agree on it.
func TestMaxChange_SameEverywhere(t *testing.T) {
	const own = `{"strategy": "percentile", "strategyParameters": {"maxChangePercent": %s}}`
	type sources struct {
		// profile, policy and override are the maxChangePercent of a strategy.
		profile, policy, override string
		guardrail, atelier        int32
		withTailoring             bool
	}
	for name, tt := range map[string]struct {
		sources
		// recommended and written are the cpu request for a current one of 1. The
		// analysis rounds down.
		recommended, written string
		shown                any
		source               policies.SourceType
	}{
		"nothing":                              {sources{}, "500m", "500m", int32(50), policies.FromDefault},
		"nothing, with a Tailoring":            {sources{withTailoring: true}, "500m", "500m", int32(50), policies.FromDefault},
		"Fit Profile":                          {sources{profile: "20"}, "800m", "800m", int32(20), policies.FromFitProfile},
		"Fit Profile with a fraction":          {sources{profile: "30.5"}, "695m", "695m", 30.5, policies.FromFitProfile},
		"Fit Profile without a limit":          {sources{profile: "100"}, "120m", "120m", int32(100), policies.FromFitProfile},
		"override":                             {sources{override: "20"}, "800m", "800m", int32(20), policies.FromOverride},
		"override without a limit":             {sources{override: "300"}, "120m", "120m", int32(300), policies.FromOverride},
		"policy":                               {sources{policy: "20"}, "800m", "800m", int32(20), policies.FromPolicy},
		"policy with a fraction":               {sources{policy: "30.5"}, "695m", "695m", 30.5, policies.FromPolicy},
		"override with a fraction":             {sources{override: "30.5"}, "695m", "695m", 30.5, policies.FromOverride},
		"fraction stricter than guardrail":     {sources{guardrail: 80, policy: "30.5"}, "695m", "695m", 30.5, policies.FromPolicy},
		"guardrail stricter than fraction":     {sources{guardrail: 25, policy: "30.5"}, "750m", "750m", int32(25), policies.FromPolicy},
		"policy without a limit":               {sources{policy: "100"}, "120m", "120m", int32(100), policies.FromPolicy},
		"override before policy":               {sources{policy: "20", override: "80"}, "200m", "200m", int32(80), policies.FromOverride},
		"Fit Profile before both":              {sources{profile: "80", policy: "20", override: "30"}, "200m", "200m", int32(80), policies.FromFitProfile},
		"a Tailoring ignores both":             {sources{withTailoring: true, policy: "20", override: "30"}, "500m", "500m", int32(50), policies.FromDefault},
		"guardrail":                            {sources{guardrail: 25}, "750m", "750m", int32(25), policies.FromPolicy},
		"guardrail above the default":          {sources{guardrail: 80}, "200m", "200m", int32(80), policies.FromPolicy},
		"guardrail before no limit":            {sources{guardrail: 25, override: "100"}, "750m", "750m", int32(25), policies.FromPolicy},
		"guardrail stricter than Fit Profile":  {sources{guardrail: 25, profile: "80"}, "750m", "750m", int32(25), policies.FromPolicy},
		"Fit Profile stricter than guardrail":  {sources{guardrail: 80, profile: "20"}, "800m", "800m", int32(20), policies.FromFitProfile},
		"override stricter than guardrail":     {sources{guardrail: 80, override: "20"}, "800m", "800m", int32(20), policies.FromOverride},
		"policy stricter than its guardrail":   {sources{guardrail: 80, policy: "20"}, "800m", "800m", int32(20), policies.FromPolicy},
		"Atelier":                              {sources{atelier: 20}, "500m", "800m", int32(20), policies.FromAtelier},
		"Atelier without a limit":              {sources{atelier: 100}, "500m", "500m", int32(100), policies.FromAtelier},
		"anything before the Atelier":          {sources{atelier: 20, override: "80"}, "200m", "200m", int32(80), policies.FromOverride},
		"a less strict guardrail than Atelier": {sources{atelier: 20, guardrail: 80}, "200m", "200m", int32(80), policies.FromPolicy},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSteps(t, "1", 0.1)
			s.exec("DELETE FROM policies")
			s.exec("DELETE FROM workload_overrides")
			if tt.atelier != 0 {
				s.atelier.Spec.PRSettings.MaxChangePercent = &tt.atelier
				s.server = s.fixture.server(s.db)
			}
			in := policies.Input{
				Workload: policies.Workload{Cluster: "east", Namespace: appNamespace, Group: groupApps, Kind: "Deployment", Name: "api"}, Atelier: s.atelier,
			}
			if tt.profile != "" || tt.withTailoring {
				in.Tailoring, in.TailoringCluster = s.tailoring, "east"
			} else {
				s.tailoring, s.name = nil, unnamed
			}
			objects := s.objects()
			if tt.profile != "" {
				in.FitProfile = &autoscalingv1alpha1.FitProfile{
					ObjectMeta: metav1.ObjectMeta{Namespace: appNamespace, Name: "own"},
					Spec: autoscalingv1alpha1.FitProfileSpec{
						Strategy: "percentile", Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": ` + tt.profile + `}`)},
					},
				}
				s.tailoring.Spec.FitProfileRef.Name = "own"
				objects = append(objects, in.FitProfile)
			}
			s.east.Send(t, objects...)
			override := inGitWithHPA
			if tt.override != "" {
				override = strings.TrimSuffix(override, "}") + `, "settings": ` + fmt.Sprintf(own, tt.override) + "}"
			}
			s.override(override)
			body := `{"priority": 1`
			if tt.policy != "" {
				body += `, "settings": ` + fmt.Sprintf(own, tt.policy)
			}
			if tt.guardrail != 0 {
				body += fmt.Sprintf(`, "guardrails": {"maxChangePercent": %d}`, tt.guardrail)
			}
			s.policy("all", body+"}")
			var err error
			in.Policies, err = policies.NewStore(s.db).All(t.Context())
			require.NoError(t, err)
			o, err := policies.NewStore(s.db).Override(t.Context(), in.Workload)
			require.NoError(t, err)
			in.Override = &o

			s.run()
			status := s.pullRequest()
			assert.Equal(t, tt.recommended, cpuRequest(t, status))
			assert.Equal(t, tt.written, status.Changes[0].Written[0].Requests.CPU.String())
			resolved := policies.Resolve(in)
			i := slices.IndexFunc(resolved.Guardrails, func(s policies.Setting) bool { return s.Name == "maxChangePercent" })
			require.GreaterOrEqual(t, i, 0)
			assert.Equal(t, tt.shown, resolved.Guardrails[i].Value.Value)
			assert.Equal(t, tt.source, resolved.Guardrails[i].Source.Type)
		})
	}
}
