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

package workload

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
)

func unstructuredObj(gvk schema.GroupVersionKind, name string, spec map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{"spec": spec}}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace("blue")
	u.SetName(name)
	return u
}

func autoscalerScheme(t *testing.T, withCRDs bool) *runtime.Scheme {
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	if withCRDs {
		for _, list := range []schema.GroupVersionKind{VPAListKind, ScaledObjectListKind} {
			item := list.GroupVersion().WithKind(list.Kind[:len(list.Kind)-len("List")])
			s.AddKnownTypeWithName(item, &unstructured.Unstructured{})
			s.AddKnownTypeWithName(list, &unstructured.UnstructuredList{})
		}
	}
	return s
}

var (
	gvkVPA          = schema.GroupVersionKind{Group: "autoscaling.k8s.io", Version: "v1", Kind: "VerticalPodAutoscaler"}
	gvkScaledObject = schema.GroupVersionKind{Group: "keda.sh", Version: "v1alpha1", Kind: "ScaledObject"}
)

func hpa(ns, name, target string, labels map[string]string, metrics ...autoscalingv2.MetricSpec) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: target, APIVersion: "apps/v1"},
			MaxReplicas:    5,
			Metrics:        metrics,
		},
	}
}

func resourceMetric(name corev1.ResourceName, target autoscalingv2.MetricTargetType) autoscalingv2.MetricSpec {
	return autoscalingv2.MetricSpec{
		Type:     autoscalingv2.ResourceMetricSourceType,
		Resource: &autoscalingv2.ResourceMetricSource{Name: name, Target: autoscalingv2.MetricTarget{Type: target}},
	}
}

// TestDetectAutoscalers_Kubernetes covers HPA and VPA on the same workload,
// KEDA ownership, Utilization vs AverageValue HPA targets, VPA update modes
// and autoscalers of other workloads or namespaces.
func TestDetectAutoscalers_Kubernetes(t *testing.T) {
	objs := []client.Object{
		hpa("blue", "web", "web", nil,
			resourceMetric(corev1.ResourceCPU, autoscalingv2.UtilizationMetricType),
			resourceMetric(corev1.ResourceMemory, autoscalingv2.AverageValueMetricType)),
		hpa("blue", "keda-hpa-web", "web", map[string]string{labelKEDAScaledObject: "web"},
			autoscalingv2.MetricSpec{Type: autoscalingv2.ContainerResourceMetricSourceType, ContainerResource: &autoscalingv2.ContainerResourceMetricSource{
				Name: corev1.ResourceMemory, Container: "app", Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType},
			}}),
		hpa("blue", "other", "other", nil, resourceMetric(corev1.ResourceCPU, autoscalingv2.UtilizationMetricType)),
		hpa("green", "web", "web", nil, resourceMetric(corev1.ResourceCPU, autoscalingv2.UtilizationMetricType)),
		unstructuredObj(gvkVPA, "web-auto", map[string]interface{}{"targetRef": map[string]interface{}{"kind": "Deployment", "name": "web"}}),
		unstructuredObj(gvkVPA, "web-off", map[string]interface{}{
			"targetRef":    map[string]interface{}{"kind": "Deployment", "name": "web"},
			"updatePolicy": map[string]interface{}{"updateMode": "Off"},
		}),
		unstructuredObj(gvkVPA, "sts", map[string]interface{}{"targetRef": map[string]interface{}{"kind": "StatefulSet", "name": "web"}}),
		unstructuredObj(gvkScaledObject, "web", map[string]interface{}{"scaleTargetRef": map[string]interface{}{"name": "web"}}),
	}
	c := fake.NewClientBuilder().WithScheme(autoscalerScheme(t, true)).WithObjects(objs...).Build()
	r := Reader{Reader: c}

	got, err := r.detectAutoscalers(context.Background(), "blue", "apps", metricsapi.Workload{Kind: "Deployment", Name: "web"}, nil, nil)
	require.NoError(t, err)
	five, zero, hundred := int32(5), int32(0), int32(100)
	assert.Equal(t, []autoscalingv1alpha1.DetectedAutoscaler{
		{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "keda-hpa-web", UtilizationResources: []string{"memory"}, ManagedBy: "web", MaxReplicas: &five},
		{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", UtilizationResources: []string{"cpu"}, MaxReplicas: &five, OtherMetrics: []string{"memory AverageValue"}},
		{Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: "web", MinReplicas: &zero, MaxReplicas: &hundred},
		{Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: "web-auto", UpdateMode: "Auto"},
		{Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: "web-off", UpdateMode: "Off"},
	}, got)
}

func TestDetectAutoscalers_CRDsNotInstalled(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(autoscalerScheme(t, false)).
		WithObjects(hpa("blue", "web", "web", nil, resourceMetric(corev1.ResourceCPU, autoscalingv2.UtilizationMetricType))).Build()
	r := Reader{Reader: c}
	got, err := r.detectAutoscalers(context.Background(), "blue", "apps", metricsapi.Workload{Kind: "Deployment", Name: "web"}, nil, nil)
	require.NoError(t, err)
	five := int32(5)
	assert.Equal(t, []autoscalingv1alpha1.DetectedAutoscaler{
		{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", UtilizationResources: []string{"cpu"}, MaxReplicas: &five},
	}, got)
}

func TestHPAMetricDetails(t *testing.T) {
	util := func(v int32) autoscalingv2.MetricTarget {
		return autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: &v}
	}
	avg := autoscalingv2.MetricTarget{Type: autoscalingv2.AverageValueMetricType}
	metrics := []autoscalingv2.MetricSpec{
		{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceMemory, Target: util(80)}},
		{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU, Target: util(70)}},
		{Type: autoscalingv2.ContainerResourceMetricSourceType, ContainerResource: &autoscalingv2.ContainerResourceMetricSource{
			Name: corev1.ResourceCPU, Container: "app", Target: util(50)}},
		{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU, Target: avg}},
		{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU, Target: util(0)}},
		{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: "ephemeral-storage", Target: util(50)}},
		{Type: autoscalingv2.PodsMetricSourceType, Pods: &autoscalingv2.PodsMetricSource{Metric: autoscalingv2.MetricIdentifier{Name: "rps"}}},
		{Type: autoscalingv2.ObjectMetricSourceType, Object: &autoscalingv2.ObjectMetricSource{Metric: autoscalingv2.MetricIdentifier{Name: "hits"}}},
		{Type: autoscalingv2.ExternalMetricSourceType, External: &autoscalingv2.ExternalMetricSource{Metric: autoscalingv2.MetricIdentifier{Name: "queue"}}},
		{Type: autoscalingv2.ExternalMetricSourceType},
	}
	targets, other := hpaMetricDetails(metrics)
	assert.Equal(t, []autoscalingv1alpha1.UtilizationTarget{
		{Resource: "cpu", AverageUtilization: 70},
		{Resource: "cpu", Container: "app", AverageUtilization: 50},
		{Resource: "memory", AverageUtilization: 80},
	}, targets)
	assert.Equal(t, []string{"External", "External queue", "Object hits", "Pods rps", "cpu AverageValue", "ephemeral-storage Utilization"}, other)

	targets, other = hpaMetricDetails([]autoscalingv2.MetricSpec{metrics[8]})
	assert.Empty(t, targets, "external metrics only")
	assert.Equal(t, []string{"External queue"}, other)
}

func TestScaledObjectDetails(t *testing.T) {
	obj := map[string]interface{}{"spec": map[string]interface{}{
		"minReplicaCount": int64(2),
		"maxReplicaCount": int64(30),
		"triggers": []interface{}{
			map[string]interface{}{"type": "cpu", "metricType": "Utilization", "metadata": map[string]interface{}{"value": "60"}},
			map[string]interface{}{"type": "memory", "metadata": map[string]interface{}{"type": "Utilization", "value": "80", "containerName": "app"}},
			map[string]interface{}{"type": "memory", "metricType": "AverageValue", "metadata": map[string]interface{}{"value": "300Mi"}},
			map[string]interface{}{"type": "cpu", "metricType": "Utilization", "metadata": map[string]interface{}{"value": "NaN"}},
			map[string]interface{}{"type": "cpu", "metricType": "Utilization", "metadata": map[string]interface{}{"value": "0"}},
			map[string]interface{}{"type": "rabbitmq", "metadata": map[string]interface{}{"value": "20"}},
			"not a trigger",
		},
	}}
	d, _ := scaledObjectDetails("web", obj)
	assert.Equal(t, int32(2), *d.MinReplicas)
	assert.Equal(t, int32(30), *d.MaxReplicas)
	assert.Equal(t, []string{"cpu", "memory"}, d.UtilizationResources)
	assert.Equal(t, []autoscalingv1alpha1.UtilizationTarget{
		{Resource: "cpu", AverageUtilization: 60},
		{Resource: "memory", Container: "app", AverageUtilization: 80},
	}, d.UtilizationTargets)
	assert.Equal(t, []string{"cpu Utilization", "cpu Utilization", "memory AverageValue", "rabbitmq"}, d.OtherMetrics)

	d, _ = scaledObjectDetails("web", map[string]interface{}{"spec": map[string]interface{}{
		"minReplicaCount": float64(-3), "maxReplicaCount": float64(math.MaxInt64),
	}})
	assert.Equal(t, int32(kedaDefaultMinReplicas), *d.MinReplicas, "invalid counts fall back to the KEDA defaults")
	assert.Equal(t, int32(kedaDefaultMaxReplicas), *d.MaxReplicas)
	assert.Empty(t, d.UtilizationTargets)
}

func TestVPAPolicies(t *testing.T) {
	obj := map[string]interface{}{"spec": map[string]interface{}{"resourcePolicy": map[string]interface{}{"containerPolicies": []interface{}{
		map[string]interface{}{
			"containerName":       "*",
			"mode":                "Auto",
			"controlledResources": []interface{}{"memory"},
			"minAllowed":          map[string]interface{}{"memory": "100Mi"},
			"maxAllowed":          map[string]interface{}{"cpu": int64(2), "memory": "-1Gi"},
		},
		map[string]interface{}{"containerName": "app", "mode": "Off", "minAllowed": map[string]interface{}{"cpu": "bogus"}},
		map[string]interface{}{"mode": "Auto"},
		"not a policy",
	}}}}
	got := vpaPolicies(obj)
	require.Len(t, got, 2)
	assert.Equal(t, "*", got[0].ContainerName)
	assert.Equal(t, []string{"memory"}, got[0].ControlledResources)
	assert.Equal(t, "100Mi", got[0].MinAllowed.Memory.String())
	assert.Equal(t, "2", got[0].MaxAllowed.CPU.String())
	assert.Nil(t, got[0].MaxAllowed.Memory, "negative bound dropped")
	assert.Equal(t, "Off", got[1].Mode)
	assert.Nil(t, got[1].MinAllowed, "unparsable bound dropped")
	assert.Empty(t, vpaPolicies(map[string]interface{}{}))
}

func TestMetricsVPAPolicies(t *testing.T) {
	q := resource.MustParse("100m")
	mem := resource.MustParse("1Gi")
	got := metricsVPAPolicies(metricsapi.VPAInfo{
		Name:       "web",
		MinAllowed: map[string]metricsapi.ResourceValues{"b": {CPU: &q}},
		MaxAllowed: map[string]metricsapi.ResourceValues{"a": {Memory: &mem}, "b": {}},
	})
	require.Len(t, got, 2)
	assert.Equal(t, "a", got[0].ContainerName)
	assert.Nil(t, got[0].MinAllowed)
	assert.Equal(t, "1Gi", got[0].MaxAllowed.Memory.String())
	assert.Equal(t, "100m", got[1].MinAllowed.CPU.String())
	assert.Nil(t, got[1].MaxAllowed)
	assert.Empty(t, metricsVPAPolicies(metricsapi.VPAInfo{}))
}

func TestDetectAutoscalers_Details(t *testing.T) {
	value := resource.MustParse("300Mi")
	resourceStatus := func(name corev1.ResourceName, percent int32, v string) autoscalingv2.MetricStatus {
		return autoscalingv2.MetricStatus{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricStatus{
			Name: name, Current: autoscalingv2.MetricValueStatus{AverageUtilization: &percent, AverageValue: ptr.To(resource.MustParse(v))},
		}}
	}
	byKEDA := hpa("blue", "own-name", "web", map[string]string{labelKEDAScaledObject: "web"},
		autoscalingv2.MetricSpec{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
			Name: corev1.ResourceMemory, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.AverageValueMetricType, AverageValue: &value},
		}},
		autoscalingv2.MetricSpec{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
			Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr.To(int32(70))},
		}},
		autoscalingv2.MetricSpec{Type: autoscalingv2.ContainerResourceMetricSourceType, ContainerResource: &autoscalingv2.ContainerResourceMetricSource{
			Name: corev1.ResourceCPU, Container: "app", Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr.To(int32(80))},
		}},
	)
	controlledBy := func(kind, name string) []metav1.OwnerReference {
		return []metav1.OwnerReference{{Kind: kind, Name: name, Controller: ptr.To(true)}}
	}
	byKEDA.OwnerReferences = controlledBy("ScaledObject", "web")
	byKEDA.Spec.Behavior = &autoscalingv2.HorizontalPodAutoscalerBehavior{ScaleUp: &autoscalingv2.HPAScalingRules{Tolerance: ptr.To(resource.MustParse("0.2"))}}
	byKEDA.Status.CurrentMetrics = []autoscalingv2.MetricStatus{
		{Type: autoscalingv2.ExternalMetricSourceType}, resourceStatus(corev1.ResourceMemory, 10, "30Mi"), resourceStatus(corev1.ResourceCPU, 40, "400m"),
	}
	otherGroup := hpa("blue", "other-group", "web", nil, resourceMetric(corev1.ResourceCPU, autoscalingv2.UtilizationMetricType))
	otherGroup.Spec.ScaleTargetRef.APIVersion = "example.io/v1"
	owned := hpa("blue", "owned", "api", nil)
	owned.OwnerReferences = controlledBy("Example", "api")
	so := unstructuredObj(gvkScaledObject, "web", map[string]interface{}{
		"scaleTargetRef": map[string]interface{}{"name": "web"},
		"triggers":       []interface{}{map[string]interface{}{"type": "cpu", "metadata": map[string]interface{}{"type": "AverageValue", "value": "500m"}}},
	})
	so.SetAnnotations(map[string]string{annotationKEDAPaused: "true"})
	c := fake.NewClientBuilder().WithScheme(autoscalerScheme(t, true)).WithObjects(byKEDA, otherGroup, owned, so).Build()

	details := map[string]scaling.Details{}
	got, err := Reader{Reader: c}.detectAutoscalers(context.Background(), "blue", "apps", metricsapi.Workload{Kind: "Deployment", Name: "web"}, nil, details)
	require.NoError(t, err)
	require.Len(t, got, 2, "a workload of another API group isn't the same")
	require.Len(t, details, 2)

	d := details["HorizontalPodAutoscaler/own-name"]
	assert.Empty(t, d.Owner, "KEDA owns it, and the ScaledObject counts")
	assert.InDelta(t, 0.2, d.Tolerance, 1e-9)
	require.Len(t, d.Metrics, 3)
	assert.Equal(t, int32(70), d.Metrics[0].Utilization)
	require.NotNil(t, d.Metrics[0].Current)
	assert.Equal(t, int32(40), d.Metrics[0].Current.Utilization)
	assert.Equal(t, "400m", d.Metrics[0].Current.Value.String())
	assert.Equal(t, "app", d.Metrics[1].Container)
	assert.Nil(t, d.Metrics[1].Current, "the numbers of the pod aren't those of the container")
	assert.Equal(t, "300Mi", d.Metrics[2].Value.String())

	d = details["ScaledObject/web"]
	assert.True(t, d.Paused)
	require.Len(t, d.Metrics, 1)
	assert.Equal(t, "500m", d.Metrics[0].Value.String())

	details = map[string]scaling.Details{}
	_, err = Reader{Reader: c}.detectAutoscalers(context.Background(), "blue", "apps", metricsapi.Workload{Kind: "Deployment", Name: "api"}, nil, details)
	require.NoError(t, err)
	assert.Equal(t, "Example/api", details["HorizontalPodAutoscaler/owned"].Owner)
}

func TestPausedByAnnotation(t *testing.T) {
	for _, tc := range []struct {
		annotations map[string]string
		want        bool
	}{
		{nil, false},
		{map[string]string{"autoscaling.keda.sh/paused": "true"}, true},
		{map[string]string{"autoscaling.keda.sh/paused": "false"}, false},
		{map[string]string{"autoscaling.keda.sh/paused-replicas": "0"}, true},
		{map[string]string{"autoscaling.keda.sh/paused-scale-in": "true"}, false},
	} {
		assert.Equal(t, tc.want, PausedByKEDA(tc.annotations), "%v", tc.annotations)
	}
}
