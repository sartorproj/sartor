package engine

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/store"
)

func TestWriteBackGuard_DefaultMaxChangePercentAndUnlimited(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))

	plain := &autoscalingv1alpha1.FitProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "apps"},
		Spec:       autoscalingv1alpha1.FitProfileSpec{Strategy: "percentile"},
	}
	unlimited := &autoscalingv1alpha1.FitProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "unlimited", Namespace: "apps"},
		Spec: autoscalingv1alpha1.FitProfileSpec{
			Strategy:   "percentile",
			Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": 100}`)},
		},
	}
	explicit := &autoscalingv1alpha1.FitProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "explicit", Namespace: "apps"},
		Spec: autoscalingv1alpha1.FitProfileSpec{
			Strategy:   "percentile",
			Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": 25}`)},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(plain, unlimited, explicit).Build()
	e := &Engine{Store: store.Kubernetes{Client: cl}}
	atelier := &autoscalingv1alpha1.Atelier{}
	baseTailoring := func(fp string) *autoscalingv1alpha1.Tailoring {
		return &autoscalingv1alpha1.Tailoring{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps"},
			Spec:       autoscalingv1alpha1.TailoringSpec{FitProfileRef: autoscalingv1alpha1.FitProfileRef{Name: fp}},
			Status:     autoscalingv1alpha1.TailoringStatus{LastAnalysis: &autoscalingv1alpha1.AnalysisResult{}},
		}
	}

	// Omitting maxChangePercent defaults to 50%.
	g := e.WriteBackGuard(context.Background(), baseTailoring("plain"), atelier, logr.Discard())
	assert.Equal(t, float64(50), g.MaxChangePercent)

	// Explicit 100 disables the limit.
	g = e.WriteBackGuard(context.Background(), baseTailoring("unlimited"), atelier, logr.Discard())
	assert.Equal(t, float64(100), g.MaxChangePercent)

	// Explicit value wins.
	g = e.WriteBackGuard(context.Background(), baseTailoring("explicit"), atelier, logr.Discard())
	assert.Equal(t, float64(25), g.MaxChangePercent)

	// Policy value wins over the default.
	e.decided = &Decided{Rails: &Rails{MaxChangePercent: new(int32(80))}}
	g = e.WriteBackGuard(context.Background(), baseTailoring("plain"), atelier, logr.Discard())
	assert.Equal(t, float64(80), g.MaxChangePercent)
}

func TestWriteBack_MaxChangePercentConvergesDownAndUp(t *testing.T) {
	runSteps := func(start, target string) []string {
		cur := *q(start)
		rec := q(target)
		guard := writeback.Guard{MaxChangePercent: 50}
		var steps []string
		for range 10 {
			c := cur.DeepCopy()
			plan := writeback.BuildPlan(
				[]autoscalingv1alpha1.ContainerRecommendation{{
					Name:        "app",
					Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: rec}},
				}},
				map[string]autoscalingv1alpha1.ResourceRequirements{
					"app": {Requests: &autoscalingv1alpha1.ResourceValues{CPU: &c}},
				},
				guard,
			)
			require.Len(t, plan.Updates, 1)
			next := *plan.Updates[0].Requests.CPU
			if next.Cmp(cur) == 0 {
				break
			}
			steps = append(steps, next.String())
			cur = next
		}
		return steps
	}

	assert.Equal(t, []string{"500m", "250m", "200m"}, runSteps("1000m", "200m"), "lowers in 50% steps and stops at target")
	assert.Equal(t, []string{"300m", "450m", "675m", "1"}, runSteps("200m", "1000m"), "raises in 50% steps and stops at target")
}

func TestWriteBack_OpenPRDuringUpgradeAndConvertedTargetLimit(t *testing.T) {
	// 1. An open PR created before the upgrade had 200m (unbounded) for live 1000m.
	// After the upgrade, the default 50% limit caps the next update of that open PR to 500m.
	openRec := []autoscalingv1alpha1.ContainerRecommendation{{
		Name: "app",
		Recommended: autoscalingv1alpha1.ResourceRequirements{
			Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("200m")},
		},
	}}
	live := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app": {Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("1000m")}},
	}
	plan := writeback.BuildPlan(openRec, live, writeback.Guard{MaxChangePercent: 50})
	require.Len(t, plan.Updates, 1)
	assert.Equal(t, "500m", plan.Updates[0].Requests.CPU.String())

	// 2. Converted target with a limited request: live 1000m, limit 2000m, HPA 50% -> fixed 500m.
	// With maxChangePercent=25, PR 1 writes 750m request and converts the HPA to AverageValue 500m in one commit.
	// 750m >= 500m and limit 1500m >= 1.2 * 500m = 600m.
	t1 := convertingTailoring([]autoscalingv1alpha1.ConversionTarget{cpuTarget(autoscalingv1alpha1.TargetConverted, "500m")})
	convRec := []autoscalingv1alpha1.ContainerRecommendation{{
		Name: "app",
		Recommended: autoscalingv1alpha1.ResourceRequirements{
			Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("500m")},
			Limits:   &autoscalingv1alpha1.ResourceValues{CPU: q("600m")},
		},
	}}
	convLive := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app": {
			Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("1000m")},
			Limits:   &autoscalingv1alpha1.ResourceValues{CPU: q("2000m")},
		},
	}
	plan1 := writeback.BuildPlan(convRec, convLive, writeback.Guard{MaxChangePercent: 25})
	require.Len(t, plan1.Updates, 1)
	assert.Equal(t, "750m", plan1.Updates[0].Requests.CPU.String())
	assert.Equal(t, "1500m", plan1.Updates[0].Limits.CPU.String())
	edit := autoscalerEdit(t1, "apps/web-hpa.yaml", plan1)
	require.NotNil(t, edit, "target is converted together with the limited request")
	require.Len(t, edit.Edits, 1)
	assert.Equal(t, writer.ScalingTarget{Resource: scaling.ResourceCPU, Value: q("500m")}, edit.Edits[0].To)

	// 3. Raising with a fixed target: live 1Gi request, 2Gi limit, fixed target 1400Mi,
	// limit-equals-request recommends 1680Mi. PR 1 caps request to 1536Mi (+50%) and keeps limit 1680Mi >= request.
	raiseRec := []autoscalingv1alpha1.ContainerRecommendation{{
		Name: "app",
		Recommended: autoscalingv1alpha1.ResourceRequirements{
			Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("1680Mi")},
			Limits:   &autoscalingv1alpha1.ResourceValues{Memory: q("1680Mi")},
		},
	}}
	raiseLive := map[string]autoscalingv1alpha1.ResourceRequirements{
		"app": {
			Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("1Gi")},
			Limits:   &autoscalingv1alpha1.ResourceValues{Memory: q("2Gi")},
		},
	}
	raisePlan := writeback.BuildPlan(raiseRec, raiseLive, writeback.Guard{MaxChangePercent: 50})
	require.Len(t, raisePlan.Updates, 1)
	assert.Equal(t, "1536Mi", raisePlan.Updates[0].Requests.Memory.String())
	assert.Equal(t, "1680Mi", raisePlan.Updates[0].Limits.Memory.String())
}

// TestWriteBackGuard_ShortContainers doesn't let the default hold back what a
// container is short of, unlike a limit that somebody chose.
func TestWriteBackGuard_ShortContainers(t *testing.T) {
	recommended := []autoscalingv1alpha1.ContainerRecommendation{{
		Name: "app",
		Recommended: autoscalingv1alpha1.ResourceRequirements{
			Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("500m"), Memory: q("1Gi")},
			Limits:   &autoscalingv1alpha1.ResourceValues{CPU: q("1"), Memory: q("1Gi")},
		},
	}}
	live := map[string]autoscalingv1alpha1.ResourceRequirements{"app": {
		Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("100m"), Memory: q("128Mi")},
		Limits:   &autoscalingv1alpha1.ResourceValues{CPU: q("200m"), Memory: q("128Mi")},
	}}
	guard := func(kind autoscalingv1alpha1.GuardKind) []autoscalingv1alpha1.ContainerExplanation {
		return []autoscalingv1alpha1.ContainerExplanation{{Name: "app", Guards: []autoscalingv1alpha1.AppliedGuard{{Guard: kind}}}}
	}
	for name, tt := range map[string]struct {
		containers []autoscalingv1alpha1.ContainerExplanation
		parameters map[string]any
		want       [4]string
		notes      int
	}{
		"enough":                  {nil, nil, [4]string{"150m", "300m", "192Mi", "192Mi"}, 4},
		"throttled":               {guard(autoscalingv1alpha1.GuardCPUThrottling), nil, [4]string{"500m", "1", "192Mi", "192Mi"}, 2},
		"OOM-killed":              {guard(autoscalingv1alpha1.GuardOOMHistory), nil, [4]string{"150m", "300m", "1Gi", "1Gi"}, 2},
		"OOM-killed with a limit": {guard(autoscalingv1alpha1.GuardOOMHistory), map[string]any{"maxChangePercent": 50.0}, [4]string{"150m", "300m", "192Mi", "192Mi"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := &Engine{decided: &Decided{Sizing: &Sizing{Strategy: "percentile", Parameters: tt.parameters}}}
			tl := &autoscalingv1alpha1.Tailoring{Status: autoscalingv1alpha1.TailoringStatus{LastAnalysis: &autoscalingv1alpha1.AnalysisResult{
				Explanation: &autoscalingv1alpha1.RecommendationExplanation{Containers: tt.containers},
			}}}
			tl.Spec.Target.Kind = "Deployment"
			plan := writeback.BuildPlan(recommended, live, e.WriteBackGuard(t.Context(), tl, &autoscalingv1alpha1.Atelier{}, logr.Discard()))
			require.Len(t, plan.Updates, 1)
			u := plan.Updates[0]
			assert.Equal(t, tt.want, [4]string{u.Requests.CPU.String(), u.Limits.CPU.String(), u.Requests.Memory.String(), u.Limits.Memory.String()})
			assert.Len(t, plan.Notes["app"], tt.notes)
		})
	}
}

func TestNoShrink_MaybeOOMKilled(t *testing.T) {
	for message, want := range map[string]string{
		"The container was OOM-killed once in the last 7 days: more.":       "the container was OOM-killed",
		"The container " + strategy.OOMText(true) + ": the memory request.": "the container " + strategy.OOMText(true),
	} {
		got := noShrink(&autoscalingv1alpha1.RecommendationExplanation{Containers: []autoscalingv1alpha1.ContainerExplanation{{
			Name: "app", Guards: []autoscalingv1alpha1.AppliedGuard{{Guard: autoscalingv1alpha1.GuardOOMHistory, Message: message}},
		}}})
		assert.Equal(t, want, got["app"].Memory)
	}
}
