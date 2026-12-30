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

package service

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
)

func withAutoscalers(t autoscalingv1alpha1.Tailoring, conflicts int, autoscalers ...autoscalingv1alpha1.DetectedAutoscaler) autoscalingv1alpha1.Tailoring {
	t.Status.Autoscalers = autoscalers
	if conflicts > 0 {
		t.Status.Scaling = &autoscalingv1alpha1.ScalingSummary{Reason: "example"}
		for range conflicts {
			t.Status.Scaling.Conflicts = append(t.Status.Scaling.Conflicts, autoscalingv1alpha1.ScalingConflict{
				Resource: "cpu", Autoscalers: []string{"HorizontalPodAutoscaler/example-app"}, Message: "example",
			})
		}
	}
	return t
}

func hpa(name, managedBy string) autoscalingv1alpha1.DetectedAutoscaler {
	return autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: name, ManagedBy: managedBy}
}

func scaledObject(name string) autoscalingv1alpha1.DetectedAutoscaler {
	return autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: name}
}

func vpa(name string) autoscalingv1alpha1.DetectedAutoscaler {
	return autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: name, UpdateMode: "Auto"}
}

func clickHouseAtelier(ch autoscalingv1alpha1.ClickHouseConfig) *autoscalingv1alpha1.Atelier {
	return &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: autoscalingv1alpha1.AtelierSpec{MetricsSource: &autoscalingv1alpha1.MetricsSourceConfig{
			Type: autoscalingv1alpha1.MetricsSourceClickHouse, ClickHouse: &ch,
		}},
	}
}

func newFakeClient(objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = autoscalingv1alpha1.AddToScheme(scheme)
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&autoscalingv1alpha1.Tailoring{}, &autoscalingv1alpha1.FitProfile{}, &autoscalingv1alpha1.Atelier{}).
		Build()
}

func atelierFor(promURL string) *autoscalingv1alpha1.Atelier {
	return &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: promURL}},
	}
}

func failingListClient() client.Client {
	scheme := runtime.NewScheme()
	_ = autoscalingv1alpha1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("list failed")
		},
	}).Build()
}

// observed records the current target as the analyzed one.
func observed(t *autoscalingv1alpha1.Tailoring) {
	target := t.TargetIdentity()
	t.Status.ObservedTarget = &target
	t.Generation, t.Status.ObservedGeneration = 1, 1
}

func gone(t *autoscalingv1alpha1.Tailoring) {
	t.Status.TargetFound = false
	meta.SetStatusCondition(&t.Status.Conditions, metav1.Condition{
		Type: engine.ConditionTypeTargetFound, Status: metav1.ConditionFalse, Reason: engine.ReasonTargetNotFound,
	})
}
