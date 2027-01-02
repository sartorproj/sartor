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
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
)

const (
	labelKEDAScaledObject = "scaledobject.keda.sh/name"
	// Both stop KEDA from scaling, and make it delete its HPA.
	annotationKEDAPaused         = "autoscaling.keda.sh/paused"
	annotationKEDAPausedReplicas = "autoscaling.keda.sh/paused-replicas"
)

// The optional kinds a Reader lists besides the built-in ones.
var (
	VPAListKind          = schema.GroupVersionKind{Group: "autoscaling.k8s.io", Version: "v1", Kind: "VerticalPodAutoscalerList"}
	ScaledObjectListKind = schema.GroupVersionKind{Group: "keda.sh", Version: "v1alpha1", Kind: "ScaledObjectList"}
)

// detectAutoscalers lists the HPAs, VPAs and KEDA ScaledObjects that target
// the workload of the API group, and records the container policies of each VPA
// in policies and the details of the others in details, when not nil. Without
// a CRD there are none of its kind. Any other failed list is an error, because
// an autoscaler that isn't known would be ignored.
func (r Reader) detectAutoscalers(
	ctx context.Context,
	ns, group string,
	target metricsapi.Workload,
	policies map[string][]scaling.VPAPolicy,
	details map[string]scaling.Details,
) ([]autoscalingv1alpha1.DetectedAutoscaler, error) {
	reader := r.autoscalerReader()
	var out []autoscalingv1alpha1.DetectedAutoscaler

	hpas := &autoscalingv2.HorizontalPodAutoscalerList{}
	if err := listKnown(ctx, reader, hpas, ns); err != nil {
		return nil, unreadable("HorizontalPodAutoscalers", err)
	}
	for _, h := range hpas.Items {
		ref := h.Spec.ScaleTargetRef
		if ref.Kind != target.Kind || ref.Name != target.Name || !sameGroup(ref.APIVersion, group) {
			continue
		}
		if details != nil {
			details[scaling.DetailsKey(autoscalingv1alpha1.AutoscalerKindHPA, h.Name)] = hpaDetails(&h)
		}
		targets, other := hpaMetricDetails(h.Spec.Metrics)
		maxReplicas := h.Spec.MaxReplicas
		out = append(out, autoscalingv1alpha1.DetectedAutoscaler{
			Kind:                 autoscalingv1alpha1.AutoscalerKindHPA,
			Name:                 h.Name,
			UtilizationResources: utilizationResources(h.Spec.Metrics),
			ManagedBy:            h.Labels[labelKEDAScaledObject],
			MinReplicas:          h.Spec.MinReplicas,
			MaxReplicas:          &maxReplicas,
			UtilizationTargets:   targets,
			OtherMetrics:         other,
		})
	}

	vpas := &unstructured.UnstructuredList{}
	vpas.SetGroupVersionKind(VPAListKind)
	if err := listKnown(ctx, reader, vpas, ns); err != nil {
		return nil, unreadable("VerticalPodAutoscalers", err)
	}
	for _, v := range vpas.Items {
		kind, _, _ := unstructured.NestedString(v.Object, "spec", "targetRef", "kind")
		name, _, _ := unstructured.NestedString(v.Object, "spec", "targetRef", "name")
		apiVersion, _, _ := unstructured.NestedString(v.Object, "spec", "targetRef", "apiVersion")
		if kind != target.Kind || name != target.Name || !sameGroup(apiVersion, group) {
			continue
		}
		mode, _, _ := unstructured.NestedString(v.Object, "spec", "updatePolicy", "updateMode")
		if mode == "" {
			mode = "Auto"
		}
		out = append(out, autoscalingv1alpha1.DetectedAutoscaler{
			Kind: autoscalingv1alpha1.AutoscalerKindVPA, Name: v.GetName(), UpdateMode: mode,
		})
		if policies != nil {
			policies[v.GetName()] = vpaPolicies(v.Object)
		}
	}

	scaledObjects := &unstructured.UnstructuredList{}
	scaledObjects.SetGroupVersionKind(ScaledObjectListKind)
	if err := listKnown(ctx, reader, scaledObjects, ns); err != nil {
		return nil, unreadable("ScaledObjects", err)
	}
	for _, so := range scaledObjects.Items {
		kind, _, _ := unstructured.NestedString(so.Object, "spec", "scaleTargetRef", "kind")
		name, _, _ := unstructured.NestedString(so.Object, "spec", "scaleTargetRef", "name")
		if kind == "" {
			kind = "Deployment"
		}
		apiVersion, _, _ := unstructured.NestedString(so.Object, "spec", "scaleTargetRef", "apiVersion")
		if kind != target.Kind || name != target.Name || !sameGroup(apiVersion, group) {
			continue
		}
		detected, metrics := scaledObjectDetails(so.GetName(), so.Object)
		out = append(out, detected)
		if details != nil {
			details[scaling.DetailsKey(detected.Kind, detected.Name)] = scaling.Details{
				Metrics: metrics, Paused: PausedByKEDA(so.GetAnnotations()), Owner: ownerName(&so),
			}
		}
	}
	sortAutoscalers(out)
	return out, nil
}

// listKnown lists the objects of a namespace, and none when the cluster doesn't have the kind.
func listKnown(ctx context.Context, reader client.Reader, list client.ObjectList, ns string) error {
	err := reader.List(ctx, list, client.InNamespace(ns))
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// unreadable says which objects around a workload can't be read.
func unreadable(what string, err error) error {
	if apierrors.IsForbidden(err) {
		return fmt.Errorf("%w to list the %s of the namespace: %v", ErrForbidden, what, err)
	}
	return fmt.Errorf("the %s of the namespace can't be listed: %w", what, err)
}

// sameGroup reports whether a reference is to an object of the API group. One
// without an apiVersion can be to any.
func sameGroup(apiVersion, group string) bool {
	if apiVersion == "" {
		return true
	}
	gv, err := schema.ParseGroupVersion(apiVersion)
	return err == nil && gv.Group == group
}

// ownerName returns the controller of obj as Kind/name, or "".
func ownerName(obj metav1.Object) string {
	if ref := metav1.GetControllerOfNoCopy(obj); ref != nil {
		return ref.Kind + "/" + ref.Name
	}
	return ""
}

// PausedByKEDA tells whether the annotations of a ScaledObject pause it.
func PausedByKEDA(annotations map[string]string) bool {
	if _, ok := annotations[annotationKEDAPausedReplicas]; ok {
		return true
	}
	paused, err := strconv.ParseBool(annotations[annotationKEDAPaused])
	return err == nil && paused
}

// hpaDetails returns the cpu and memory metrics of an HPA with what it last
// measured for them.
func hpaDetails(h *autoscalingv2.HorizontalPodAutoscaler) scaling.Details {
	d := scaling.Details{Owner: ownerName(h)}
	if strings.HasPrefix(d.Owner, string(autoscalingv1alpha1.AutoscalerKindScaledObject)+"/") {
		d.Owner = ""
	}
	if b := h.Spec.Behavior; b != nil && b.ScaleUp != nil && b.ScaleUp.Tolerance != nil {
		d.Tolerance = b.ScaleUp.Tolerance.AsApproximateFloat64()
	}
	add := func(name corev1.ResourceName, container string, t autoscalingv2.MetricTarget) {
		m := scaling.Metric{Resource: string(name), Container: container}
		switch {
		case name != corev1.ResourceCPU && name != corev1.ResourceMemory:
			return
		case t.Type == autoscalingv2.UtilizationMetricType && t.AverageUtilization != nil && *t.AverageUtilization > 0:
			m.Utilization = *t.AverageUtilization
		case t.Type == autoscalingv2.AverageValueMetricType && t.AverageValue != nil && t.AverageValue.Sign() > 0:
			m.Value = t.AverageValue
		default:
			return
		}
		m.Current = currentMetric(h.Status.CurrentMetrics, name, container)
		d.Metrics = append(d.Metrics, m)
	}
	for _, m := range h.Spec.Metrics {
		switch {
		case m.Type == autoscalingv2.ResourceMetricSourceType && m.Resource != nil:
			add(m.Resource.Name, "", m.Resource.Target)
		case m.Type == autoscalingv2.ContainerResourceMetricSourceType && m.ContainerResource != nil:
			add(m.ContainerResource.Name, m.ContainerResource.Container, m.ContainerResource.Target)
		}
	}
	scaling.SortMetrics(d.Metrics)
	return d
}

func currentMetric(status []autoscalingv2.MetricStatus, name corev1.ResourceName, container string) *scaling.MetricStatus {
	for _, s := range status {
		var v autoscalingv2.MetricValueStatus
		switch {
		case container == "" && s.Type == autoscalingv2.ResourceMetricSourceType && s.Resource != nil && s.Resource.Name == name:
			v = s.Resource.Current
		case container != "" && s.Type == autoscalingv2.ContainerResourceMetricSourceType && s.ContainerResource != nil &&
			s.ContainerResource.Name == name && s.ContainerResource.Container == container:
			v = s.ContainerResource.Current
		default:
			continue
		}
		if v.AverageUtilization != nil && v.AverageValue != nil {
			return &scaling.MetricStatus{Utilization: *v.AverageUtilization, Value: *v.AverageValue}
		}
	}
	return nil
}

func sortAutoscalers(a []autoscalingv1alpha1.DetectedAutoscaler) {
	sort.SliceStable(a, func(i, j int) bool {
		if a[i].Kind != a[j].Kind {
			return a[i].Kind < a[j].Kind
		}
		return a[i].Name < a[j].Name
	})
}

// hpaMetricDetails returns an HPA's cpu/memory Utilization targets with a
// value, and a description of its other metrics.
func hpaMetricDetails(metrics []autoscalingv2.MetricSpec) ([]autoscalingv1alpha1.UtilizationTarget, []string) {
	var targets []autoscalingv1alpha1.UtilizationTarget
	var other []string
	resourceMetric := func(name corev1.ResourceName, container string, t autoscalingv2.MetricTarget) {
		if name != corev1.ResourceCPU && name != corev1.ResourceMemory {
			other = append(other, strings.TrimSpace(fmt.Sprintf("%s %s", name, t.Type)))
			return
		}
		if t.Type != autoscalingv2.UtilizationMetricType {
			other = append(other, fmt.Sprintf("%s %s", name, t.Type))
			return
		}
		if t.AverageUtilization != nil && *t.AverageUtilization > 0 {
			targets = append(targets, autoscalingv1alpha1.UtilizationTarget{
				Resource: string(name), Container: container, AverageUtilization: *t.AverageUtilization,
			})
		}
	}
	for _, m := range metrics {
		switch {
		case m.Type == autoscalingv2.ResourceMetricSourceType && m.Resource != nil:
			resourceMetric(m.Resource.Name, "", m.Resource.Target)
		case m.Type == autoscalingv2.ContainerResourceMetricSourceType && m.ContainerResource != nil:
			resourceMetric(m.ContainerResource.Name, m.ContainerResource.Container, m.ContainerResource.Target)
		case m.Type == autoscalingv2.PodsMetricSourceType && m.Pods != nil:
			other = append(other, "Pods "+m.Pods.Metric.Name)
		case m.Type == autoscalingv2.ObjectMetricSourceType && m.Object != nil:
			other = append(other, "Object "+m.Object.Metric.Name)
		case m.Type == autoscalingv2.ExternalMetricSourceType && m.External != nil:
			other = append(other, "External "+m.External.Metric.Name)
		default:
			other = append(other, string(m.Type))
		}
	}
	sortTargets(targets)
	sort.Strings(other)
	return targets, other
}

func sortTargets(t []autoscalingv1alpha1.UtilizationTarget) {
	sort.SliceStable(t, func(i, j int) bool {
		if t[i].Resource != t[j].Resource {
			return t[i].Resource < t[j].Resource
		}
		return t[i].Container < t[j].Container
	})
}

// KEDA defaults for a ScaledObject without replica counts.
const (
	kedaDefaultMinReplicas = 0
	kedaDefaultMaxReplicas = 100
)

// scaledObjectDetails reads a KEDA ScaledObject's replica bounds and
// triggers: cpu/memory triggers with metricType Utilization become targets,
// the others are listed by type. It also returns the cpu and memory triggers.
func scaledObjectDetails(name string, obj map[string]interface{}) (autoscalingv1alpha1.DetectedAutoscaler, []scaling.Metric) {
	var metrics []scaling.Metric
	d := autoscalingv1alpha1.DetectedAutoscaler{Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: name}
	replicas := func(field string, def int32) *int32 {
		n := def
		if v, found, _ := unstructured.NestedFieldNoCopy(obj, "spec", field); found {
			if f, ok := toFloat(v); ok && f >= 0 && f <= math.MaxInt32 {
				n = int32(f)
			}
		}
		return &n
	}
	d.MinReplicas = replicas("minReplicaCount", kedaDefaultMinReplicas)
	d.MaxReplicas = replicas("maxReplicaCount", kedaDefaultMaxReplicas)

	triggers, _, _ := unstructured.NestedSlice(obj, "spec", "triggers")
	for _, raw := range triggers {
		t, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		typ, _, _ := unstructured.NestedString(t, "type")
		metricType, _, _ := unstructured.NestedString(t, "metricType")
		if metricType == "" {
			metricType, _, _ = unstructured.NestedString(t, "metadata", "type")
		}
		if typ != "cpu" && typ != "memory" {
			d.OtherMetrics = append(d.OtherMetrics, typ)
			continue
		}
		value, _, _ := unstructured.NestedString(t, "metadata", "value")
		container, _, _ := unstructured.NestedString(t, "metadata", "containerName")
		if metricType == string(autoscalingv2.AverageValueMetricType) {
			if q, err := resource.ParseQuantity(strings.TrimSpace(value)); err == nil && q.Sign() > 0 {
				metrics = append(metrics, scaling.Metric{Resource: typ, Container: container, Value: &q})
			}
		}
		pct, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if metricType != "Utilization" || err != nil || pct < 1 || pct > math.MaxInt32 || math.IsNaN(pct) {
			d.OtherMetrics = append(d.OtherMetrics, strings.TrimSpace(typ+" "+metricType))
			continue
		}
		metrics = append(metrics, scaling.Metric{Resource: typ, Container: container, Utilization: int32(math.Round(pct))})
		d.UtilizationTargets = append(d.UtilizationTargets, autoscalingv1alpha1.UtilizationTarget{
			Resource: typ, Container: container, AverageUtilization: int32(math.Round(pct)),
		})
		if !contains(d.UtilizationResources, typ) {
			d.UtilizationResources = append(d.UtilizationResources, typ)
		}
	}
	sort.Strings(d.UtilizationResources)
	sortTargets(d.UtilizationTargets)
	sort.Strings(d.OtherMetrics)
	scaling.SortMetrics(metrics)
	return d, metrics
}

func toFloat(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case int:
		return float64(n), true
	case float64:
		return n, !math.IsNaN(n)
	}
	return 0, false
}

// vpaPolicies reads the container policies of a VPA object.
func vpaPolicies(obj map[string]interface{}) []scaling.VPAPolicy {
	raw, _, _ := unstructured.NestedSlice(obj, "spec", "resourcePolicy", "containerPolicies")
	var out []scaling.VPAPolicy
	for _, r := range raw {
		p, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		pol := scaling.VPAPolicy{}
		pol.ContainerName, _, _ = unstructured.NestedString(p, "containerName")
		pol.Mode, _, _ = unstructured.NestedString(p, "mode")
		pol.ControlledResources, _, _ = unstructured.NestedStringSlice(p, "controlledResources")
		pol.MinAllowed = boundValues(p, "minAllowed")
		pol.MaxAllowed = boundValues(p, "maxAllowed")
		if pol.ContainerName != "" {
			out = append(out, pol)
		}
	}
	return out
}

func boundValues(containerPolicy map[string]interface{}, key string) *autoscalingv1alpha1.ResourceValues {
	m, _, _ := unstructured.NestedMap(containerPolicy, key)
	parse := func(res string) *resource.Quantity {
		switch v := m[res].(type) {
		case string:
			if q, err := resource.ParseQuantity(v); err == nil && q.Sign() >= 0 {
				return &q
			}
		case int64, float64, int32, int:
			if f, ok := toFloat(v); ok && f >= 0 {
				if q, err := resource.ParseQuantity(strconv.FormatFloat(f, 'f', -1, 64)); err == nil {
					return &q
				}
			}
		}
		return nil
	}
	rv := &autoscalingv1alpha1.ResourceValues{CPU: parse("cpu"), Memory: parse("memory")}
	if rv.CPU == nil && rv.Memory == nil {
		return nil
	}
	return rv
}

// utilizationResources returns the resources an HPA scales on relative to requests.
func utilizationResources(metrics []autoscalingv2.MetricSpec) []string {
	var out []string
	add := func(name corev1.ResourceName, target autoscalingv2.MetricTarget) {
		if target.Type != autoscalingv2.UtilizationMetricType {
			return
		}
		if (name == corev1.ResourceCPU || name == corev1.ResourceMemory) && !contains(out, string(name)) {
			out = append(out, string(name))
		}
	}
	for _, m := range metrics {
		switch {
		case m.Type == autoscalingv2.ResourceMetricSourceType && m.Resource != nil:
			add(m.Resource.Name, m.Resource.Target)
		case m.Type == autoscalingv2.ContainerResourceMetricSourceType && m.ContainerResource != nil:
			add(m.ContainerResource.Name, m.ContainerResource.Target)
		}
	}
	sort.Strings(out)
	return out
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
