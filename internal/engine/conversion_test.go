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

package engine

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
)

const hpaKind = autoscalingv1alpha1.AutoscalerKindHPA

func cpuTarget(state autoscalingv1alpha1.TargetConversionState, value string) autoscalingv1alpha1.ConversionTarget {
	t := autoscalingv1alpha1.ConversionTarget{
		Kind: hpaKind, Name: "web", Resource: "cpu", State: state, Before: autoscalingv1alpha1.TargetValue{AverageUtilization: ptr.To(int32(70))},
	}
	if value != "" {
		t.After = &autoscalingv1alpha1.TargetValue{AverageValue: q(value)}
	}
	return t
}

// convertingTailoring has these targets now, and those of an open pull request.
func convertingTailoring(now []autoscalingv1alpha1.ConversionTarget, open ...autoscalingv1alpha1.ConversionTarget) *autoscalingv1alpha1.Tailoring {
	tl := &autoscalingv1alpha1.Tailoring{}
	tl.Status.Scaling = &autoscalingv1alpha1.ScalingSummary{Conversion: &autoscalingv1alpha1.TargetConversion{
		UtilizationTargets: autoscalingv1alpha1.UtilizationTargetsConvert, Targets: now,
	}}
	if len(open) > 0 {
		tl.Status.PRNumber, tl.Status.PRUrl, tl.Status.PRState = 1, "u", autoscalingv1alpha1.PRStateOpen
		tl.Status.Changes = []autoscalingv1alpha1.ChangeRecord{{
			PRNumber: 1, PRUrl: "u", State: provider.StateOpen, Autoscaling: &autoscalingv1alpha1.ChangeAutoscaling{Path: "hpa.yaml", Targets: open},
		}}
	}
	return tl
}

func cpuPlan(to string) writeback.Plan {
	return writeback.Plan{
		Updates: []writer.ResourceUpdate{{
			ContainerName: "app", Requests: &writer.ResourceValues{CPU: q(to), Memory: q("1Gi")}, Limits: &writer.ResourceValues{CPU: q("2")},
		}},
		Current:       map[string]*writer.ResourceValues{"app": {CPU: q("500m"), Memory: q("2Gi")}},
		CurrentLimits: map[string]*writer.ResourceValues{"app": {CPU: q("2")}},
	}
}

func TestAutoscalerEdit(t *testing.T) {
	const converted, waiting, refused = autoscalingv1alpha1.TargetConverted, autoscalingv1alpha1.TargetWaiting, autoscalingv1alpha1.TargetNotConvertible
	type targets = []autoscalingv1alpha1.ConversionTarget
	for name, tt := range map[string]struct {
		now, open targets
		plan      writeback.Plan
		// from and to are the values of the only edit.
		from []string
		to   string
		// keeps is the target that the pull request converts then.
		keeps    string
		goesBack bool
	}{
		"with a new request":      {now: targets{cpuTarget(converted, "350m")}, plan: cpuPlan("350m"), from: []string{"70%"}, to: "350m", keeps: "350m"},
		"without a new request":   {now: targets{cpuTarget(converted, "350m")}, plan: cpuPlan("500m")},
		"again":                   {now: targets{cpuTarget(converted, "350m")}, open: targets{cpuTarget(converted, "350m")}, from: []string{"70%", "350m", "70%"}, to: "350m", keeps: "350m"},
		"another request by now":  {now: targets{cpuTarget(converted, "280m")}, open: targets{cpuTarget(converted, "350m")}, from: []string{"70%", "350m", "70%"}, to: "280m", keeps: "280m"},
		"waits in the open one":   {now: targets{cpuTarget(waiting, "")}, open: targets{cpuTarget(converted, "350m")}, keeps: "350m"},
		"waits":                   {now: targets{cpuTarget(waiting, "")}, plan: cpuPlan("350m")},
		"can't be converted now":  {now: targets{cpuTarget(refused, "")}, open: targets{cpuTarget(converted, "350m")}, from: []string{"350m"}, to: "70%", goesBack: true},
		"the autoscaler is gone":  {open: targets{cpuTarget(converted, "350m")}, from: []string{"350m"}, to: "70%", goesBack: true},
		"never was a possibility": {now: targets{cpuTarget(refused, "")}, plan: cpuPlan("350m")},
	} {
		t.Run(name, func(t *testing.T) {
			tl := convertingTailoring(tt.now, tt.open...)
			assert.Equal(t, tt.goesBack, goesBack(tl, openChange(&tl.Status)))
			edit := autoscalerEdit(tl, "hpa.yaml", tt.plan)
			if tt.to == "" && tt.keeps == "" {
				assert.Nil(t, edit)
				return
			}
			require.NotNil(t, edit)
			if tt.to == "" {
				assert.Empty(t, edit.Edits)
			} else {
				require.Len(t, edit.Edits, 1)
				var from []string
				for _, f := range edit.Edits[0].From {
					from = append(from, f.String())
				}
				assert.Equal(t, tt.from, from)
				assert.Equal(t, tt.to, edit.Edits[0].To.String())
				assert.Equal(t, "web", edit.Name)
			}
			if tt.keeps == "" {
				assert.Nil(t, edit.Converted)
				return
			}
			require.Len(t, edit.Converted.Targets, 1)
			assert.Equal(t, "hpa.yaml", edit.Converted.Path)
			assert.Equal(t, tt.keeps, edit.Converted.Targets[0].After.AverageValue.String())
		})
	}

	// No target gets a new value while the pull request has a fix, but it can go back.
	for name, tt := range map[string]struct {
		now, open targets
		keeps, to string
	}{
		"a new one":    {now: targets{cpuTarget(converted, "350m")}, open: targets{}},
		"a lower one":  {now: targets{cpuTarget(converted, "280m")}, open: targets{cpuTarget(converted, "350m")}, keeps: "350m"},
		"it goes back": {now: targets{cpuTarget(refused, "")}, open: targets{cpuTarget(converted, "350m")}, to: "70%"},
	} {
		t.Run("with a fix, "+name, func(t *testing.T) {
			tl := convertingTailoring(tt.now, cpuTarget(converted, "350m"))
			tl.Status.Changes[0].Autoscaling.Targets = tt.open
			tl.Status.Changes[0].Fix = &autoscalingv1alpha1.ChangeFix{Why: "An alert"}
			edit := autoscalerEdit(tl, "hpa.yaml", cpuPlan("280m"))
			if tt.keeps == "" && tt.to == "" {
				assert.True(t, edit == nil || len(edit.Edits) == 0 && edit.Converted == nil)
				return
			}
			require.NotNil(t, edit)
			if tt.to != "" {
				require.Len(t, edit.Edits, 1)
				assert.Equal(t, tt.to, edit.Edits[0].To.String())
				return
			}
			assert.Empty(t, edit.Edits)
			require.Len(t, edit.Converted.Targets, 1)
			assert.Equal(t, tt.keeps, edit.Converted.Targets[0].After.AverageValue.String())
		})
	}

	turnedOff := convertingTailoring(nil, cpuTarget(converted, "350m"))
	turnedOff.Status.Scaling = nil
	assert.True(t, goesBack(turnedOff, openChange(&turnedOff.Status)))
	turnedOff.Status.PRState = autoscalingv1alpha1.PRStateMerged
	assert.Nil(t, openChange(&turnedOff.Status), "a merged one isn't changed")
	assert.Nil(t, autoscalerEdit(turnedOff, "hpa.yaml", writeback.Plan{}))
}

// TestLeaveWaiting has values of a resource whose target can't be compared with
// Git: Git may have newer ones, so the live ones aren't written over them.
func TestLeaveWaiting(t *testing.T) {
	waits := func(reason string) autoscalingv1alpha1.ConversionTarget {
		target := cpuTarget(autoscalingv1alpha1.TargetWaiting, "")
		target.Reason = reason
		return target
	}
	for name, tt := range map[string]struct {
		target autoscalingv1alpha1.ConversionTarget
		open   []autoscalingv1alpha1.ConversionTarget
		to     string
		stays  bool
	}{
		"differs from Git":          {target: waits(analysis.ReasonGitDiffersFromCluster), to: "500m"},
		"Git is away":               {target: waits(analysis.ReasonGitUnavailable), to: "500m"},
		"must be raised":            {target: waits(analysis.ReasonGitDiffersFromCluster), to: "600m", stays: true},
		"a rollout":                 {target: waits(analysis.ReasonRolloutInProgress), to: "500m", stays: true},
		"a rollout with an open PR": {target: waits(analysis.ReasonRolloutInProgress), open: []autoscalingv1alpha1.ConversionTarget{cpuTarget(autoscalingv1alpha1.TargetConverted, "350m")}, to: "500m"},
		"another container": {
			target: func() autoscalingv1alpha1.ConversionTarget {
				o := waits(analysis.ReasonGitDiffersFromCluster)
				o.Container = "other"
				return o
			}(), to: "500m", stays: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			plan := cpuPlan(tt.to)
			leaveWaiting(convertingTailoring([]autoscalingv1alpha1.ConversionTarget{tt.target}, tt.open...), &plan)
			require.Len(t, plan.Updates, 1)
			u := plan.Updates[0]
			assert.Equal(t, "1Gi", u.Requests.Memory.String(), "another resource goes on")
			if tt.stays {
				assert.Equal(t, tt.to, u.Requests.CPU.String())
				assert.NotNil(t, u.Limits.CPU)
			} else {
				assert.Nil(t, u.Requests.CPU)
				assert.Nil(t, u.Limits.CPU)
			}
		})
	}

	plan := cpuPlan("500m")
	plan.Updates[0].Requests.Memory = nil
	leaveWaiting(convertingTailoring([]autoscalingv1alpha1.ConversionTarget{waits(analysis.ReasonGitUnavailable)}), &plan)
	assert.Empty(t, plan.Updates)
}

func TestDiffers(t *testing.T) {
	percent := func(resource string, v int32) writer.ScalingTarget {
		return writer.ScalingTarget{Resource: resource, Utilization: v}
	}
	live := []autoscalingv1alpha1.ConversionTarget{cpuTarget(autoscalingv1alpha1.TargetConvertible, "")}
	assert.Empty(t, differs([]writer.ScalingTarget{percent("cpu", 70)}, live))
	assert.Equal(t, "The cpu target is 60% in Git and 70% in the cluster", differs([]writer.ScalingTarget{percent("cpu", 60)}, live))
	assert.Equal(t, "The cpu target is 350m in Git and 70% in the cluster", differs([]writer.ScalingTarget{{Resource: "cpu", Value: q("350m")}}, live))
	assert.Equal(t, "The autoscaler has a cpu target of 70%, and Git has none", differs(nil, live))
	assert.Equal(t, "Git has a memory target of 80%, and the autoscaler has none", differs([]writer.ScalingTarget{percent("cpu", 70), percent("memory", 80)}, live))
	live[0].Container = "app"
	assert.Equal(t, "The autoscaler has a cpu target for container app of 70%, and Git has none", differs([]writer.ScalingTarget{percent("cpu", 70)}, live))
}

// TestSetAutoscalerNotUpdated also covers KEDA, whose operator updates its own HPA.
func TestSetAutoscalerNotUpdated(t *testing.T) {
	merged := metav1.NewTime(prMergedAt)
	requests := func(cpu string) map[string]autoscalingv1alpha1.ResourceRequirements {
		return map[string]autoscalingv1alpha1.ResourceRequirements{"app": {Requests: values(cpu, "")}}
	}
	fixed := []scaling.Metric{{Resource: "cpu", Value: q("350m")}}
	percent := []scaling.Metric{{Resource: "cpu", Utilization: 70}}
	const object = autoscalingv1alpha1.AutoscalerKindScaledObject
	details := func(scaledObject, hpa []scaling.Metric) map[string]scaling.Details {
		out := map[string]scaling.Details{scaling.DetailsKey(object, "web"): {Metrics: scaledObject}}
		if hpa != nil {
			out[scaling.DetailsKey(hpaKind, "keda-hpa-web")] = scaling.Details{Metrics: hpa}
		}
		return out
	}
	for name, tt := range map[string]struct {
		cpu     string
		details map[string]scaling.Details
		after   time.Duration
		says    string
		live    bool
	}{
		"both are live":            {"350m", details(fixed, fixed), time.Hour, "", true},
		"neither is live":          {"500m", details(percent, percent), time.Hour, "", false},
		"only the target is live":  {"500m", details(fixed, fixed), time.Hour, "", true},
		"it can still come":        {"350m", details(percent, percent), 20 * time.Minute, "", false},
		"only the requests":        {"350m", details(percent, percent), 31 * time.Minute, "ScaledObject web has a cpu target of 70%, not the 350m that was written", false},
		"KEDA didn't follow":       {"350m", details(fixed, percent), time.Hour, "HorizontalPodAutoscaler keda-hpa-web has a cpu target of 70%", false},
		"the trigger is gone":      {"350m", details(nil, nil), time.Hour, "ScaledObject web has no cpu target", false},
		"the ScaledObject is gone": {"350m", nil, time.Hour, "ScaledObject web isn't there", false},
	} {
		t.Run(name, func(t *testing.T) {
			target := cpuTarget(autoscalingv1alpha1.TargetConverted, "350m")
			target.Kind = object
			c := &autoscalingv1alpha1.ChangeRecord{
				Provider: "github", PRNumber: 7, State: provider.StateMerged, MergedAt: &merged,
				Written:      []autoscalingv1alpha1.ContainerResourcesRecord{containerValues("app", values("350m", ""), nil)},
				Autoscaling:  &autoscalingv1alpha1.ChangeAutoscaling{Path: "hpa.yaml", Targets: []autoscalingv1alpha1.ConversionTarget{target}},
				Verification: &autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationAwaitingRollout},
			}
			view := &analysis.WorkloadView{Current: requests(tt.cpu), AutoscalerDetails: tt.details}
			if _, ok := tt.details[scaling.DetailsKey(hpaKind, "keda-hpa-web")]; ok {
				view.Autoscalers = []autoscalingv1alpha1.DetectedAutoscaler{{Kind: hpaKind, Name: "keda-hpa-web", ManagedBy: "web"}}
			}
			e := &Engine{Now: func() time.Time { return merged.Add(tt.after) }}
			tl := &autoscalingv1alpha1.Tailoring{}
			e.awaitRollout(c, nil, view)
			assert.Equal(t, tt.live, c.Autoscaling.LiveAt != nil)
			assert.Equal(t, tt.live && tt.cpu == "350m", c.RolledOutAt != nil, "both have to be live")
			e.setAutoscalerNotUpdated(tl, c, view)
			got := condition(tl, ConditionTypeAutoscalerNotUpdated)
			if tt.says == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Contains(t, got.Message, tt.says)
			assert.Contains(t, got.Message, "hpa.yaml")

			tt.details = details(fixed, fixed)
			view.AutoscalerDetails, view.Autoscalers = tt.details, nil
			e.awaitRollout(c, nil, view)
			e.setAutoscalerNotUpdated(tl, c, view)
			assert.Nil(t, condition(tl, ConditionTypeAutoscalerNotUpdated), "it is gone when the target is live")
		})
	}
}

func TestSharesTargets(t *testing.T) {
	atelier := &autoscalingv1alpha1.Atelier{Spec: autoscalingv1alpha1.AtelierSpec{
		GitProvider: autoscalingv1alpha1.GitProviderConfig{Type: autoscalingv1alpha1.GitProviderGitHub},
		PRSettings:  &autoscalingv1alpha1.PRSettingsConfig{BaseBranch: "main"},
	}}
	helm := func(name, values, metrics string) autoscalingv1alpha1.Tailoring {
		return autoscalingv1alpha1.Tailoring{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps"},
			Spec: autoscalingv1alpha1.TailoringSpec{
				Target: autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: name},
				WriteBack: autoscalingv1alpha1.WriteBackConfig{
					Repository: "acme/apps", Path: "values.yaml", Type: autoscalingv1alpha1.WriteBackTypeHelm, HelmValuePath: values,
					Autoscaler: &autoscalingv1alpha1.AutoscalerWriteBack{HelmValuePath: metrics},
				},
			},
		}
	}
	web := helm("web", "web.resources", "metrics")
	req, err := buildWriteBackRequest(&web, atelier, "")
	require.NoError(t, err)
	for name, tt := range map[string]struct {
		others []autoscalingv1alpha1.Tailoring
		want   string
	}{
		"nobody":               {},
		"the same values":      {[]autoscalingv1alpha1.Tailoring{helm("job", "job.resources", "metrics")}, "job"},
		"other values":         {[]autoscalingv1alpha1.Tailoring{helm("job", "job.resources", "job.metrics")}, ""},
		"the same app, copied": {[]autoscalingv1alpha1.Tailoring{helm("web", "web.resources", "metrics")}, ""},
	} {
		e := &Engine{Others: func(context.Context, *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
			return tt.others, nil
		}}
		got, err := e.sharesTargets(t.Context(), &web, atelier, req, "web")
		require.NoError(t, err)
		if tt.want == "" {
			assert.Empty(t, got, name)
		} else {
			assert.Contains(t, got, tt.want, name)
		}
	}
	e := &Engine{Others: func(context.Context, *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
		return nil, assert.AnError
	}}
	_, err = e.sharesTargets(t.Context(), &web, atelier, req, "web")
	assert.ErrorIs(t, err, assert.AnError)
}

func TestCheckTargets_OpenPRBranch(t *testing.T) {
	hpaDoc := func(name string) string {
		return "apiVersion: autoscaling/v2\nkind: HorizontalPodAutoscaler\nmetadata:\n  name: " + name + "\nspec:\n  scaleTargetRef:\n    apiVersion: apps/v1\n    kind: Deployment\n    name: web\n  metrics:\n  - type: Resource\n    resource:\n      name: cpu\n      target:\n        type: Utilization\n        averageUtilization: 70\n"
	}
	deployOnly := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n"
	withHPA := func(name string) string { return deployOnly + "---\n" + hpaDoc(name) }

	atelier := &autoscalingv1alpha1.Atelier{Spec: autoscalingv1alpha1.AtelierSpec{
		GitProvider: autoscalingv1alpha1.GitProviderConfig{
			Type:      autoscalingv1alpha1.GitProviderGitLab,
			SecretRef: corev1.SecretReference{Name: "gitlab-token"},
		},
		PRSettings: &autoscalingv1alpha1.PRSettingsConfig{BaseBranch: "main"},
	}}
	makeTailoring := func(autoscalerPath string) *autoscalingv1alpha1.Tailoring {
		tl := &autoscalingv1alpha1.Tailoring{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "web"},
			Spec: autoscalingv1alpha1.TailoringSpec{
				Target: autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"},
				WriteBack: autoscalingv1alpha1.WriteBackConfig{
					Type:       autoscalingv1alpha1.WriteBackTypeRaw,
					Repository: "org/repo",
					Path:       "apps/web.yaml",
				},
			},
			Status: autoscalingv1alpha1.TailoringStatus{
				PRNumber:   18,
				PRState:    autoscalingv1alpha1.PRStateOpen,
				BranchName: "sartor/apps/web",
				Changes: []autoscalingv1alpha1.ChangeRecord{{
					PRNumber: 18,
					Provider: provider.TypeGitLab,
				}},
			},
		}
		if autoscalerPath != "" {
			tl.Spec.WriteBack.Autoscaler = &autoscalingv1alpha1.AutoscalerWriteBack{Path: autoscalerPath}
		}
		return tl
	}

	for name, tt := range map[string]struct {
		autoscalerPath string
		hpaName        string
		mainFiles      map[string]string
		branchFiles    map[string]string
		wantState      autoscalingv1alpha1.TargetConversionState
		wantReason     string
		wantInMessage  string
	}{
		"HPA added on main, missing on open MR branch": {
			hpaName:       "web",
			mainFiles:     map[string]string{"apps/web.yaml": withHPA("web")},
			branchFiles:   map[string]string{"apps/web.yaml": deployOnly},
			wantState:     autoscalingv1alpha1.TargetNotConvertible,
			wantReason:    writer.ReasonAutoscalerNotInGit,
			wantInMessage: "merge request !18",
		},
		"changed file path missing on open MR branch": {
			autoscalerPath: "apps/web-hpa.yaml",
			hpaName:        "web",
			mainFiles:      map[string]string{"apps/web.yaml": deployOnly, "apps/web-hpa.yaml": hpaDoc("web")},
			branchFiles:    map[string]string{"apps/web.yaml": deployOnly},
			wantState:      autoscalingv1alpha1.TargetNotConvertible,
			wantReason:     writer.ReasonAutoscalerNotInGit,
			wantInMessage:  "merge request !18",
		},
		"HPA removed on open MR branch": {
			hpaName:       "web",
			mainFiles:     map[string]string{"apps/web.yaml": withHPA("web")},
			branchFiles:   map[string]string{"apps/web.yaml": deployOnly},
			wantState:     autoscalingv1alpha1.TargetNotConvertible,
			wantReason:    writer.ReasonAutoscalerNotInGit,
			wantInMessage: "Update its branch sartor/apps/web from main, or merge or close it.",
		},
		"HPA renamed on main, old name on open MR branch": {
			hpaName:       "web-v2",
			mainFiles:     map[string]string{"apps/web.yaml": withHPA("web-v2")},
			branchFiles:   map[string]string{"apps/web.yaml": withHPA("web")},
			wantState:     autoscalingv1alpha1.TargetNotConvertible,
			wantReason:    writer.ReasonAutoscalerNotInGit,
			wantInMessage: "merge request !18",
		},
		"another name in the manifest than in the cluster": {
			hpaName:     "prod-web",
			mainFiles:   map[string]string{"apps/web.yaml": withHPA("web")},
			branchFiles: map[string]string{"apps/web.yaml": withHPA("web")},
		},
		"open MR branch has the HPA": {
			hpaName:     "web",
			mainFiles:   map[string]string{"apps/web.yaml": withHPA("web")},
			branchFiles: map[string]string{"apps/web.yaml": withHPA("web")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			git := fakegit.New("main", nil)
			for p, c := range tt.mainFiles {
				git.SetFile("main", p, c)
			}
			for p, c := range tt.branchFiles {
				git.SetFile("sartor/apps/web", p, c)
			}
			secrets := fake.NewClientBuilder().WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "gitlab-token", Namespace: wbControllerNS},
				Data:       map[string][]byte{"token": []byte("x")},
			}).Build()
			e := &Engine{
				Secrets:             secrets,
				ControllerNamespace: wbControllerNS,
				NewGitProvider:      func(provider.Config) (provider.Provider, error) { return git, nil },
				Others: func(context.Context, *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
					return nil, nil
				},
			}
			live := cpuTarget(autoscalingv1alpha1.TargetConverted, "350m")
			live.Name = tt.hpaName
			got := e.checkTargets(t.Context(), makeTailoring(tt.autoscalerPath), atelier, []autoscalingv1alpha1.ConversionTarget{live})
			assert.Equal(t, tt.wantState, got.State)
			assert.Equal(t, tt.wantReason, got.Reason)
			if tt.wantInMessage != "" {
				assert.Contains(t, got.Message, tt.wantInMessage)
			}
		})
	}
}
