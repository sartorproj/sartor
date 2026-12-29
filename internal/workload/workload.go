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

// Package workload reads the state of a workload for an analysis, from the
// Kubernetes API or from kube-state-metrics series. It never writes.
package workload

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// ErrNotFound marks a missing workload.
var ErrNotFound = errors.New("target workload not found")

// Reader reads workloads from the Kubernetes API.
type Reader struct {
	client.Reader
	// Autoscalers reads the autoscalers and the resources with a target kind
	// definition; Reader when nil. A cached one would start a watch on each.
	Autoscalers client.Reader
	// TargetKinds are the definitions of kinds besides Deployment, StatefulSet
	// and DaemonSet; nil means that there are none.
	TargetKinds *targetkind.Registry
}

func (r Reader) autoscalerReader() client.Reader {
	if r.Autoscalers != nil {
		return r.Autoscalers
	}
	return r.Reader
}

// Read reads the workload's current resources, quota and autoscalers from the
// Kubernetes API, and its replica count from promClient when not nil. Errors
// wrapping ErrNotFound mean the workload is gone; others are read failures.
func (r Reader) Read(
	ctx context.Context,
	promClient metricsapi.Source,
	ns string,
	wl metricsapi.Workload,
	logger logr.Logger,
) (*analysis.WorkloadView, error) {
	containers, rollingOut, err := r.getContainers(ctx, ns, wl)
	if err != nil {
		if client.IgnoreNotFound(err) == nil {
			return nil, fmt.Errorf("%w: %v", ErrNotFound, err)
		}
		return nil, err
	}
	if containers == nil {
		containers = []corev1.Container{}
	}
	view := &analysis.WorkloadView{Current: containerResources(containers), Containers: containers, RollingOut: rollingOut, VPAPolicies: map[string][]scaling.VPAPolicy{}}
	r.readNamespace(ctx, ns, view, logger)
	view.Autoscalers = r.detectAutoscalers(ctx, ns, wl, logger, view.VPAPolicies)
	// The replica count only feeds reporting, so a failed query leaves it unset.
	if promClient != nil {
		if view.Replicas, err = promClient.GetReplicas(ctx, ns, wl); err != nil {
			logger.Error(err, "Failed to get replica count")
		}
	}
	return view, nil
}

// readNamespace adds the quota and limit ranges of the namespace to view.
func (r Reader) readNamespace(ctx context.Context, ns string, view *analysis.WorkloadView, logger logr.Logger) {
	var err error
	if view.Quota, err = r.getResourceQuota(ctx, ns); err != nil {
		logger.Error(err, "Failed to get ResourceQuota")
	}
	if view.LimitRanges, err = r.readLimitRanges(ctx, ns); err != nil {
		logger.Error(err, "Failed to get LimitRanges")
	}
}

// getContainers returns the containers of the workload's pod template, and
// whether pods of an earlier template are not replaced yet; init containers
// are not part of the recommendation.
func (r Reader) getContainers(ctx context.Context, ns string, target metricsapi.Workload) ([]corev1.Container, bool, error) {
	pod, rolling, err := r.getPodSpec(ctx, ns, target)
	if err != nil {
		return nil, false, err
	}
	return pod.Containers, rolling, nil
}

// getPodSpec is getContainers for the whole pod template.
func (r Reader) getPodSpec(ctx context.Context, ns string, target metricsapi.Workload) (*corev1.PodSpec, bool, error) {
	key := types.NamespacedName{Name: target.Name, Namespace: ns}
	switch target.Kind {
	case "Deployment":
		d := &appsv1.Deployment{}
		if err := r.Get(ctx, key, d); err != nil {
			return nil, false, err
		}
		return &d.Spec.Template.Spec, deploymentRolling(d), nil

	case "StatefulSet":
		s := &appsv1.StatefulSet{}
		if err := r.Get(ctx, key, s); err != nil {
			return nil, false, err
		}
		return &s.Spec.Template.Spec, statefulSetRolling(s), nil

	case "DaemonSet":
		d := &appsv1.DaemonSet{}
		if err := r.Get(ctx, key, d); err != nil {
			return nil, false, err
		}
		return &d.Spec.Template.Spec, daemonSetRolling(d), nil
	}
	return nil, false, fmt.Errorf("unsupported target kind: %s", target.Kind)
}

func deploymentRolling(d *appsv1.Deployment) bool {
	return d.Status.ObservedGeneration < d.Generation || d.Status.UpdatedReplicas < d.Status.Replicas
}

func statefulSetRolling(s *appsv1.StatefulSet) bool {
	return s.Status.ObservedGeneration < s.Generation || s.Status.CurrentRevision != s.Status.UpdateRevision
}

func daemonSetRolling(d *appsv1.DaemonSet) bool {
	return d.Status.ObservedGeneration < d.Generation || d.Status.UpdatedNumberScheduled < d.Status.DesiredNumberScheduled
}

// containerResources returns the requests and limits of the containers.
func containerResources(containers []corev1.Container) map[string]autoscalingv1alpha1.ResourceRequirements {
	resources := make(map[string]autoscalingv1alpha1.ResourceRequirements, len(containers))
	for _, container := range containers {
		resources[container.Name] = autoscalingv1alpha1.ResourceRequirements{
			Requests: convertResourceValues(container.Resources.Requests),
			Limits:   convertResourceValues(container.Resources.Limits),
		}
	}
	return resources
}

// convertResourceValues converts corev1.ResourceList to autoscalingv1alpha1.ResourceValues.
func convertResourceValues(rl corev1.ResourceList) *autoscalingv1alpha1.ResourceValues {
	if rl == nil {
		return nil
	}

	rv := &autoscalingv1alpha1.ResourceValues{}

	if cpu, ok := rl[corev1.ResourceCPU]; ok {
		rv.CPU = &cpu
	}
	if memory, ok := rl[corev1.ResourceMemory]; ok {
		rv.Memory = &memory
	}

	return rv
}

// getResourceQuota retrieves the ResourceQuota for a namespace.
func (r Reader) getResourceQuota(ctx context.Context, namespace string) (*recommender.ResourceQuota, error) {
	quotaList := &corev1.ResourceQuotaList{}
	if err := r.List(ctx, quotaList, client.InNamespace(namespace)); err != nil {
		return nil, err
	}

	if len(quotaList.Items) == 0 {
		return nil, nil
	}

	// Use the first quota's limits
	quota := &recommender.ResourceQuota{}
	spec := quotaList.Items[0].Spec

	if cpu, ok := spec.Hard[corev1.ResourceLimitsCPU]; ok {
		quota.CPULimit = &cpu
	}
	if memory, ok := spec.Hard[corev1.ResourceLimitsMemory]; ok {
		quota.MemoryLimit = &memory
	}

	return quota, nil
}

// readLimitRanges returns the Container constraints of the namespace's
// LimitRanges.
func (r Reader) readLimitRanges(ctx context.Context, ns string) ([]policy.LimitRangeItem, error) {
	list := &corev1.LimitRangeList{}
	if err := r.List(ctx, list, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	return policy.FromLimitRanges(list.Items), nil
}

// ReadFromMetrics reads the workload from the kube-state-metrics series of
// promClient, without the Kubernetes API of its cluster. Errors wrapping
// ErrNotFound mean the workload is gone; others are read failures.
func ReadFromMetrics(ctx context.Context, promClient metricsapi.Source, ns string, wl metricsapi.Workload) (*analysis.WorkloadView, error) {
	st, err := promClient.GetWorkloadState(ctx, ns, wl)
	if err != nil {
		return nil, err
	}
	if !st.Exists {
		return nil, fmt.Errorf("%w: no kube-state-metrics series for %s %s/%s", ErrNotFound, wl.Kind, ns, wl.Name)
	}
	if st.Pods == 0 || len(st.Containers) == 0 {
		return nil, fmt.Errorf("%w: %s %s/%s has no Pending or Running pods", ErrNotFound, wl.Kind, ns, wl.Name)
	}

	view := &analysis.WorkloadView{
		Current:     map[string]autoscalingv1alpha1.ResourceRequirements{},
		Replicas:    st.Replicas,
		Disagreeing: st.Disagreeing,
		OOMKilled:   st.OOMKilled,
		VPAPolicies: map[string][]scaling.VPAPolicy{},
		LimitRanges: metricsLimitRanges(st.LimitRanges),
	}
	for name, c := range st.Containers {
		view.Current[name] = autoscalingv1alpha1.ResourceRequirements{
			Requests: metricValues(c.Requests),
			Limits:   metricValues(c.Limits),
		}
	}
	if st.Quota != nil {
		view.Quota = &recommender.ResourceQuota{CPULimit: st.Quota.CPULimit, MemoryLimit: st.Quota.MemoryLimit}
	}
	seenSO := map[string]bool{}
	for _, h := range st.HPAs {
		var targets []autoscalingv1alpha1.UtilizationTarget
		for _, res := range h.UtilizationResources {
			if pct, ok := h.UtilizationTargets[res]; ok {
				targets = append(targets, autoscalingv1alpha1.UtilizationTarget{Resource: res, AverageUtilization: pct})
			}
		}
		view.Autoscalers = append(view.Autoscalers, autoscalingv1alpha1.DetectedAutoscaler{
			Kind:                 autoscalingv1alpha1.AutoscalerKindHPA,
			Name:                 h.Name,
			UtilizationResources: h.UtilizationResources,
			ManagedBy:            h.ScaledObject,
			MinReplicas:          h.MinReplicas,
			MaxReplicas:          h.MaxReplicas,
			UtilizationTargets:   targets,
			OtherMetrics:         h.OtherMetrics,
		})
		if h.ScaledObject != "" && !seenSO[h.ScaledObject] {
			seenSO[h.ScaledObject] = true
			view.Autoscalers = append(view.Autoscalers, autoscalingv1alpha1.DetectedAutoscaler{
				Kind: autoscalingv1alpha1.AutoscalerKindScaledObject,
				Name: h.ScaledObject,
			})
		}
	}
	for _, v := range st.VPAs {
		view.Autoscalers = append(view.Autoscalers, autoscalingv1alpha1.DetectedAutoscaler{
			Kind:       autoscalingv1alpha1.AutoscalerKindVPA,
			Name:       v.Name,
			UpdateMode: v.UpdateMode,
		})
		view.VPAPolicies[v.Name] = metricsVPAPolicies(v)
	}
	sortAutoscalers(view.Autoscalers)
	return view, nil
}

func metricValues(v metricsapi.ResourceValues) *autoscalingv1alpha1.ResourceValues {
	if v.CPU == nil && v.Memory == nil {
		return nil
	}
	return &autoscalingv1alpha1.ResourceValues{CPU: v.CPU, Memory: v.Memory}
}

// metricsLimitRanges converts the LimitRanges kube-state-metrics reports.
func metricsLimitRanges(in []metricsapi.LimitRangeInfo) []policy.LimitRangeItem {
	out := make([]policy.LimitRangeItem, 0, len(in))
	conv := func(v metricsapi.ResourceValues) autoscalingv1alpha1.ResourceValues {
		return autoscalingv1alpha1.ResourceValues{CPU: v.CPU, Memory: v.Memory}
	}
	for _, lr := range in {
		out = append(out, policy.LimitRangeItem{
			Name: lr.Name, Min: conv(lr.Min), Max: conv(lr.Max), Default: conv(lr.Default),
			MaxLimitRequestRatio: conv(lr.MaxLimitRequestRatio),
		})
	}
	return out
}

// metricsVPAPolicies turns the bounds kube-state-metrics reports into
// container policies; modes and controlled resources are not reported.
func metricsVPAPolicies(v metricsapi.VPAInfo) []scaling.VPAPolicy {
	names := map[string]bool{}
	for n := range v.MinAllowed {
		names[n] = true
	}
	for n := range v.MaxAllowed {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	out := make([]scaling.VPAPolicy, 0, len(sorted))
	for _, n := range sorted {
		out = append(out, scaling.VPAPolicy{
			ContainerName: n,
			MinAllowed:    metricValues(v.MinAllowed[n]),
			MaxAllowed:    metricValues(v.MaxAllowed[n]),
		})
	}
	return out
}
