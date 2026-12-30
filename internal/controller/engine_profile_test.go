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
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/store"
)

func TestResolveFitProfile(t *testing.T) {
	tests := []struct {
		name    string
		profile *autoscalingv1alpha1.FitProfile
		// rawOverride replaces the stored parameters on read, for bytes the
		// fake client cannot store (it round-trips objects through JSON).
		rawOverride  string
		wantStrategy string
		wantParams   map[string]interface{}
		wantPeak     bool
		wantFallback []string
	}{
		{
			name:         "missing FitProfile",
			wantStrategy: strategy.StrategyNamePercentile,
			wantParams:   map[string]interface{}{},
			wantFallback: []string{"FitProfile example-namespace/my-profile not found", "percentile strategy with default parameters"},
		},
		{
			name:         "parameters are not a JSON object",
			profile:      fitProfile("example-namespace", "dsp", `[1, 2]`),
			wantStrategy: "dsp",
			wantParams:   map[string]interface{}{},
			wantFallback: []string{"FitProfile example-namespace/my-profile has invalid parameters", "using default parameters"},
		},
		{
			name:         "malformed JSON parameters",
			profile:      fitProfile("example-namespace", "dsp", `{}`),
			rawOverride:  `{"enablePeakDetection": tru`,
			wantStrategy: "dsp",
			wantParams:   map[string]interface{}{},
			wantFallback: []string{"has invalid parameters"},
		},
		{
			name:         "unknown strategy keeps its parameters",
			profile:      fitProfile("example-namespace", "does-not-exist", `{"maxChangePercent": 50}`),
			wantStrategy: strategy.StrategyNamePercentile,
			wantParams:   map[string]interface{}{"maxChangePercent": 50.0},
			wantFallback: []string{`references unknown strategy "does-not-exist"`, "using the percentile strategy"},
		},
		{
			name:         "unknown strategy and invalid parameters report both",
			profile:      fitProfile("example-namespace", "does-not-exist", `"text"`),
			wantStrategy: strategy.StrategyNamePercentile,
			wantParams:   map[string]interface{}{},
			wantFallback: []string{"has invalid parameters", "; ", "references unknown strategy"},
		},
		{
			name:         "null parameters",
			profile:      fitProfile("example-namespace", "percentile", `null`),
			wantStrategy: strategy.StrategyNamePercentile,
			wantParams:   map[string]interface{}{},
		},
		{
			name:         "valid FitProfile",
			profile:      fitProfile("example-namespace", "dsp", `{"enablePeakDetection": true}`),
			wantStrategy: "dsp",
			wantParams:   map[string]interface{}{"enablePeakDetection": true},
			wantPeak:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := fake.NewClientBuilder().WithScheme(unitScheme(t))
			if tt.profile != nil {
				b = b.WithObjects(tt.profile)
			}
			if tt.rawOverride != "" {
				b = b.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						if fp, ok := obj.(*autoscalingv1alpha1.FitProfile); ok {
							fp.Spec.Parameters = &runtime.RawExtension{Raw: []byte(tt.rawOverride)}
						}
						return nil
					},
				})
			}
			r := &Engine{Store: store.Kubernetes{Client: b.Build()}}
			tl := &autoscalingv1alpha1.Tailoring{
				ObjectMeta: metav1.ObjectMeta{Name: "my-app", Namespace: "example-namespace"},
				Spec:       autoscalingv1alpha1.TailoringSpec{FitProfileRef: autoscalingv1alpha1.FitProfileRef{Name: "my-profile"}},
			}

			got := r.resolveFitProfile(context.Background(), tl, recommender.NewCalculator().GetRegistry(), logr.Discard())

			assert.Equal(t, "example-namespace/my-profile", got.ref)
			assert.Equal(t, tt.wantStrategy, got.strategy)
			assert.Equal(t, tt.wantParams, got.params)
			assert.Equal(t, tt.wantPeak, got.enablePeakDetection)
			if len(tt.wantFallback) == 0 {
				assert.Empty(t, got.fallback)
			}
			for _, part := range tt.wantFallback {
				assert.Contains(t, got.fallback, part)
			}

			r.setFitProfileCondition(tl, got)
			cond := condition(tl, ConditionTypeFitProfileResolved)
			require.NotNil(t, cond)
			if len(tt.wantFallback) > 0 {
				assert.Equal(t, metav1.ConditionFalse, cond.Status)
				assert.Equal(t, ReasonFitProfileFallback, cond.Reason)
				assert.Equal(t, got.fallback, cond.Message)
			} else {
				assert.Equal(t, metav1.ConditionTrue, cond.Status)
				assert.Equal(t, "FitProfileResolved", cond.Reason)
			}
		})
	}
}

func TestMatchingFitProfile(t *testing.T) {
	profile := func(namespace, name string, priority int32, strategyName, params string, mutate ...func(*autoscalingv1alpha1.FitProfile)) client.Object {
		fp := fitProfile(namespace, strategyName, params)
		fp.Name, fp.Spec.Priority = name, priority
		for _, m := range mutate {
			m(fp)
		}
		return fp
	}
	const steady = `{"requestsBufferPercent": 10, "limitsBufferPercent": 20}`
	rails := func(fp *autoscalingv1alpha1.FitProfile) {
		fp.Spec.SafetyRailsOverride = &autoscalingv1alpha1.SafetyRailsConfig{MinCPU: q("1")}
	}
	tests := []struct {
		name     string
		profiles []client.Object
		want     *autoscalingv1alpha1.FitProfileRef
	}{
		{name: "none"},
		{name: "own namespace first", want: &autoscalingv1alpha1.FitProfileRef{Name: "eco"}, profiles: []client.Object{
			profile("shared", "eco", 100, "percentile", steady), profile("apps", "eco", 0, "percentile", steady),
		}},
		{name: "namespace of the reference", want: &autoscalingv1alpha1.FitProfileRef{Name: "eco", Namespace: "shared"}, profiles: []client.Object{
			profile("shared", "eco", 0, "percentile", steady), profile("apps", "balanced", 0, "percentile", ""),
		}},
		{name: "other namespaces do not count", profiles: []client.Object{profile("other", "eco", 0, "percentile", steady)}},
		{name: "priority, then name", want: &autoscalingv1alpha1.FitProfileRef{Name: "b"}, profiles: []client.Object{
			profile("apps", "a", 0, "percentile", steady), profile("apps", "c", 5, "percentile", steady), profile("apps", "b", 5, "percentile", steady),
		}},
		{name: "unusable ones", profiles: []client.Object{
			profile("apps", "rails", 0, "percentile", steady, rails),
			profile("apps", "invalid", 0, "percentile", `{"requestsBufferPercent": 10, "limitsBufferPercent": 20, "maxChangePercent": -5}`),
			profile("apps", "array", 0, "percentile", `[1]`),
			profile("apps", "unknown", 0, "custom", steady),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Engine{Store: store.Kubernetes{Client: fake.NewClientBuilder().WithScheme(unitScheme(t)).WithObjects(tt.profiles...).Build()}}
			tl := mmTailoring("web", func(tl *autoscalingv1alpha1.Tailoring) {
				tl.Namespace = "apps"
				tl.Spec.FitProfileRef = autoscalingv1alpha1.FitProfileRef{Name: "balanced", Namespace: "shared"}
			})
			got, err := r.matchingFitProfile(context.Background(), tl, pattern.Steady.Profile())
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
