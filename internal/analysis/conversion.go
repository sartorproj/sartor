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

package analysis

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// ConversionOptions are the settings for the conversion of scaling targets.
type ConversionOptions struct {
	// UtilizationTargets and CPURequestFloor are empty when they are not set.
	UtilizationTargets autoscalingv1alpha1.UtilizationTargetMode
	CPURequestFloor    autoscalingv1alpha1.CPURequestFloor
	// Previous is the result of the last analysis, nil without one.
	Previous *autoscalingv1alpha1.TargetConversion
}

// Reasons why a target can't be converted, or not now.
const (
	ReasonContainerWithoutRequest = "ContainerWithoutRequest"
	ReasonVPAActive               = "VPAActive"
	ReasonSeveralAutoscalers      = "SeveralAutoscalers"
	ReasonOwnedByOtherTool        = "OwnedByOtherTool"
	ReasonNotLowered              = "NotLowered"
	ReasonLimitTooLow             = "LimitTooLow"
	ReasonFixedReplicas           = "FixedReplicas"
	ReasonUnsupportedKind         = "UnsupportedKind"
	ReasonMetricsOnly             = "MetricsOnly"

	ReasonRolloutInProgress   = "RolloutInProgress"
	ReasonPaused              = "Paused"
	ReasonNoRunningPods       = "NoRunningPods"
	ReasonRequestNotConfirmed = "RequestNotConfirmed"
)

const (
	// maxRangeWidth is how wide the range of the request that the autoscaler
	// confirms can be, and rangeSlack how far outside the request can be.
	maxRangeWidth = 0.10
	rangeSlack    = 0.01
)

// shownOnly tells users of the settings why nothing changes.
const shownOnly = "This version only shows what the settings in spec.autoscaling would do: " +
	"they change neither the recommendation nor what is written to Git."

var resources = []string{scaling.ResourceCPU, scaling.ResourceMemory}

// conversion calculates what fixed scaling targets need and allow. It never
// changes a recommendation itself.
type conversion struct {
	in       *Input
	scaling  scaling.Input
	replicas *autoscalingv1alpha1.ReplicaRange
	hpas     []scaling.HPA
	// managed are the containers that a recommendation changes.
	managed []string
	pods    podRequests
}

// newConversion returns a conversion without autoscalers when none scales on cpu
// or memory. Only otherwise it queries the requests of the running pods.
func newConversion(ctx context.Context, src metricsapi.Source, in *Input, s scaling.Input, summary *autoscalingv1alpha1.ScalingSummary,
	recs []strategy.Recommendation, logger logr.Logger) *conversion {
	c := &conversion{in: in, scaling: s, replicas: summary.Replicas}
	known := false
	for _, h := range s.HPAs {
		if len(h.Targets) > 0 || h.Details != nil && len(h.Details.Metrics) > 0 {
			c.hpas = append(c.hpas, h)
			known = known || h.Details != nil
		}
	}
	if len(c.hpas) == 0 {
		return c
	}
	for _, r := range recs {
		if _, ok := in.View.Current[r.ContainerName]; ok {
			c.managed = append(c.managed, r.ContainerName)
		}
	}
	slices.Sort(c.managed)
	c.pods = templateRequests(&in.View)
	if reader, ok := src.(metricsapi.PodRequestReader); ok && known && in.Conversion != nil {
		running, err := reader.GetPodRequests(ctx, in.Namespace, in.Workload)
		if err != nil {
			logger.Error(err, "Failed to get the requests of the running pods, using the pod template")
		} else {
			c.pods.use(running, in.View.RollingOut)
		}
	}
	return c
}

// podRequests are the requests of a pod by resource and container.
type podRequests struct {
	requests map[string]map[string]*resource.Quantity
	// containers are those of the pod template that keep running.
	containers []string
	// waiting says by resource why the request of the pods isn't clear now.
	waiting map[string]string
}

func templateRequests(view *WorkloadView) podRequests {
	p := podRequests{
		requests: map[string]map[string]*resource.Quantity{scaling.ResourceCPU: {}, scaling.ResourceMemory: {}},
		waiting:  map[string]string{},
	}
	add := func(c *corev1.Container) {
		if slices.Contains(p.containers, c.Name) {
			return
		}
		p.containers = append(p.containers, c.Name)
		for _, res := range resources {
			q, ok := c.Resources.Requests[corev1.ResourceName(res)]
			if !ok {
				// The API server sets the request of a pod to its limit then.
				q, ok = c.Resources.Limits[corev1.ResourceName(res)]
			}
			if ok {
				p.requests[res][c.Name] = &q
			}
		}
	}
	for i := range view.Containers {
		add(&view.Containers[i])
	}
	for i := range view.InitContainers {
		if RoleOf(&view.InitContainers[i]) == autoscalingv1alpha1.ContainerRoleSidecar {
			add(&view.InitContainers[i])
		}
	}
	for _, res := range resources {
		switch {
		case view.RollingOut:
			p.waiting[res] = "Pods of an earlier version are still running."
		case len(view.Disagreeing) > 0:
			p.waiting[res] = "The running pods have different requests."
		}
	}
	return p
}

// use replaces the requests of the template with those of the running pods.
func (p *podRequests) use(running *metricsapi.PodRequests, rollingOut bool) {
	if running == nil || running.Pods == 0 {
		return
	}
	for _, res := range resources {
		live, template := running.CPU, p.requests[res]
		if res == scaling.ResourceMemory {
			live = running.Memory
		}
		requests := make(map[string]*resource.Quantity, len(live))
		delete(p.waiting, res)
		for name, r := range live {
			requests[name] = ptr.To(r.Min)
			if r.Pods != running.Pods || r.Min.Cmp(r.Max) != 0 {
				p.waiting[res] = fmt.Sprintf("The running pods have different %s requests.", res)
			}
		}
		for _, name := range p.containers {
			q, ok := requests[name]
			switch {
			case !ok && !running.Sidecars && template[name] != nil:
				// The source may not know native sidecars.
				requests[name] = template[name]
			case rollingOut && (q == nil) != (template[name] == nil), rollingOut && q != nil && q.Cmp(*template[name]) != 0:
				p.waiting[res] = fmt.Sprintf("A rollout changes the %s requests of the pods.", res)
			}
		}
		p.requests[res] = requests
	}
}

// total returns the request of a container, or of the pod when it is empty.
func (p *podRequests) total(res, container string) *resource.Quantity {
	if container != "" {
		return p.requests[res][container]
	}
	out := resource.NewQuantity(0, resource.BinarySI)
	if res == scaling.ResourceCPU {
		out = resource.NewMilliQuantity(0, resource.DecimalSI)
	}
	for _, q := range p.requests[res] {
		out.Add(*q)
	}
	return out
}

// point is a fixed usage at which an autoscaler adds pods.
type point struct {
	container string
	value     *resource.Quantity
}

// autoscaler returns the one that decides how many pods run, or nil.
func (c *conversion) autoscaler() *scaling.HPA {
	if len(c.scaling.HPAs) != 1 || len(c.hpas) != 1 || c.in.Workload.Kind == metricsapi.KindDaemonSet {
		return nil
	}
	return &c.hpas[0]
}

func fixedReplicas(h *scaling.HPA) bool {
	return h.MaxReplicas != nil && *h.MaxReplicas == ptr.Deref(h.MinReplicas, 1)
}

// fixedLimitFloors returns the limits that targets with a fixed value need, by
// container and resource.
func (c *conversion) fixedLimitFloors() map[string]map[string]policy.LimitFloor {
	out := map[string]map[string]policy.LimitFloor{}
	h := c.autoscaler()
	if h == nil || h.Details == nil || fixedReplicas(h) {
		return out
	}
	for _, res := range resources {
		var points []point
		for _, m := range h.Details.Metrics {
			if m.Resource == res && m.Value != nil {
				points = append(points, point{m.Container, m.Value})
			}
		}
		c.addLimitFloors(out, h, res, points)
	}
	return out
}

func (c *conversion) addLimitFloors(floors map[string]map[string]policy.LimitFloor, h *scaling.HPA, res string, points []point) {
	for name, usage := range c.perContainer(res, points, scaling.Share) {
		target := scaling.Quantity(res, usage)
		limit := scaling.Quantity(res, usage*h.Details.LimitFactor())
		if cur := valueOf(c.in.View.Current[name].Limits, res); cur != nil && limit.Cmp(*cur) > 0 {
			limit = cur
		}
		if floors[name] == nil {
			floors[name] = map[string]policy.LimitFloor{}
		}
		floors[name][res] = policy.LimitFloor{Limit: *limit, Target: *target, Autoscaler: autoscalerName(h)}
	}
}

// perContainer returns the usage of each managed container at which pods are
// added. Of several points, the lowest is reached first. A point for the whole
// pod is split with share, by typical usage, after the containers that a
// recommendation doesn't change got their request.
func (c *conversion) perContainer(res string, points []point, share func(float64, map[string]float64) map[string]float64) map[string]float64 {
	out := map[string]float64{}
	add := func(name string, usage float64) {
		if old, ok := out[name]; usage > 0 && (!ok || usage < old) {
			out[name] = usage
		}
	}
	for _, p := range points {
		if p.container != "" {
			if slices.Contains(c.managed, p.container) {
				add(p.container, p.value.AsApproximateFloat64())
			}
			continue
		}
		rest := p.value.DeepCopy()
		for name, q := range c.pods.requests[res] {
			if !slices.Contains(c.managed, name) {
				rest.Sub(*q)
			}
		}
		for name, usage := range share(rest.AsApproximateFloat64(), c.weights(res)) {
			add(name, usage)
		}
	}
	return out
}

// weights returns the typical usage of the managed containers, or their requests
// when it isn't known for all of them.
func (c *conversion) weights(res string) map[string]float64 {
	usage, requests := map[string]float64{}, map[string]float64{}
	known := true
	for _, name := range c.managed {
		usage[name] = scaling.TypicalUsage(c.scaling, c.replicas, name, res)
		known = known && usage[name] > 0
		if q := c.pods.requests[res][name]; q != nil {
			requests[name] = q.AsApproximateFloat64()
		}
	}
	if known {
		return usage
	}
	return requests
}

// result returns what a conversion would allow, nil without a cpu or memory
// target. perPod are the recommendations before they were adjusted to the
// autoscalers, recs the final ones, and in what the policy was applied with.
func (c *conversion) result(perPod, recs []strategy.Recommendation, in policy.Input) *autoscalingv1alpha1.TargetConversion {
	o := c.in.Conversion
	if o == nil || len(c.hpas) == 0 {
		return nil
	}
	out := &autoscalingv1alpha1.TargetConversion{UtilizationTargets: o.UtilizationTargets, CPURequestFloor: o.CPURequestFloor}
	if out.UtilizationTargets == autoscalingv1alpha1.UtilizationTargetsConvert || out.CPURequestFloor != "" {
		out.Message = shownOnly
	}
	if out.UtilizationTargets == "" {
		out.UtilizationTargets = autoscalingv1alpha1.UtilizationTargetsKeep
	}
	if out.CPURequestFloor == "" {
		out.CPURequestFloor = autoscalingv1alpha1.CPURequestFloorScalingPoint
	}
	for i := range c.hpas {
		out.Targets = append(out.Targets, c.targets(&c.hpas[i])...)
	}
	c.spreadProblems(out.Targets)
	if h := c.autoscaler(); h != nil && h.Details != nil {
		out.Containers = c.convert(h, out, perPod, in)
		if out.Message != "" {
			c.explainFixed(h, out, recs)
		}
	}
	return out
}

// targets returns the targets of an autoscaler. Those that nothing speaks
// against yet are convertible.
func (c *conversion) targets(h *scaling.HPA) []autoscalingv1alpha1.ConversionTarget {
	metrics := []scaling.Metric{}
	if h.Details != nil {
		metrics = h.Details.Metrics
	} else {
		for _, t := range h.Targets {
			metrics = append(metrics, scaling.Metric{Resource: t.Resource, Container: t.Container, Utilization: t.AverageUtilization})
		}
	}
	out := make([]autoscalingv1alpha1.ConversionTarget, 0, len(metrics))
	for i := range metrics {
		m := &metrics[i]
		t := autoscalingv1alpha1.ConversionTarget{Kind: h.Kind, Name: h.Name, Resource: m.Resource, Container: m.Container}
		if h.ManagedBy != "" {
			t.Kind, t.Name = autoscalingv1alpha1.AutoscalerKindScaledObject, h.ManagedBy
		}
		if m.Value != nil {
			t.State, t.Before.AverageValue = autoscalingv1alpha1.TargetFixed, m.Value
			out = append(out, t)
			continue
		}
		t.Before.AverageUtilization = &m.Utilization
		t.State = autoscalingv1alpha1.TargetConvertible
		if reason, message := c.blocked(h, m); reason != "" {
			t.State, t.Reason, t.Message = autoscalingv1alpha1.TargetNotConvertible, reason, message
		} else {
			c.measure(h, m, &t)
		}
		out = append(out, t)
	}
	return out
}

// blocked returns why a target can't be converted, whatever the pods request.
func (c *conversion) blocked(h *scaling.HPA, m *scaling.Metric) (reason, message string) {
	switch {
	case c.in.Workload.Kind == metricsapi.KindDaemonSet:
		return ReasonUnsupportedKind, "An autoscaler can't change the number of pods of a DaemonSet."
	case len(c.scaling.HPAs) > 1:
		return ReasonSeveralAutoscalers, "Several autoscalers scale this workload, and Kubernetes stops scaling then."
	case h.Details == nil:
		return ReasonMetricsOnly, "The autoscaler is only known from metrics, which don't show enough about it."
	case h.Details.Owner != "":
		return ReasonOwnedByOtherTool, fmt.Sprintf("%s manages the autoscaler and would undo a change.", h.Details.Owner)
	case fixedReplicas(h):
		return ReasonFixedReplicas, "The minimum and maximum number of replicas are the same, so the target has no effect."
	}
	names := []string{m.Container}
	if m.Container == "" {
		names = slices.Sorted(maps.Keys(c.pods.requests[m.Resource]))
	}
	for _, name := range names {
		if vpa, ok := scaling.Controls(c.scaling.VPAs, name, m.Resource); ok {
			return ReasonVPAActive, fmt.Sprintf("VerticalPodAutoscaler %s also changes the %s requests.", vpa, m.Resource)
		}
	}
	return "", ""
}

// measure finds the request that the percentage refers to, checks it with the
// numbers of the autoscaler, and calculates the fixed value.
func (c *conversion) measure(h *scaling.HPA, m *scaling.Metric, t *autoscalingv1alpha1.ConversionTarget) {
	wait := func(reason, format string, args ...any) {
		t.State, t.Reason, t.Message = autoscalingv1alpha1.TargetWaiting, reason, fmt.Sprintf(format, args...)
	}
	switch {
	case h.Details.Paused:
		wait(ReasonPaused, "The ScaledObject is paused.")
		return
	case ptr.Deref(c.in.View.Replicas, 1) == 0:
		wait(ReasonNoRunningPods, "No pods are running.")
		return
	case c.pods.waiting[m.Resource] != "":
		wait(ReasonRolloutInProgress, "%s", c.pods.waiting[m.Resource])
		return
	}
	podLevel := valueOf(c.in.View.PodResources.Requests, m.Resource)
	if podLevel == nil || m.Container != "" {
		for _, name := range c.pods.containers {
			if (m.Container == "" || m.Container == name) && c.pods.requests[m.Resource][name] == nil {
				t.State, t.Reason = autoscalingv1alpha1.TargetNotConvertible, ReasonContainerWithoutRequest
				t.Message = fmt.Sprintf("Container %s has no %s request, so the percentage doesn't work now.", name, m.Resource)
				return
			}
		}
		podLevel = nil
	}
	base := podLevel
	if base == nil {
		base = c.pods.total(m.Resource, m.Container)
	}
	if base == nil || base.Sign() <= 0 {
		wait(ReasonRequestNotConfirmed, "The %s request of the running pods isn't known.", m.Resource)
		return
	}
	t.RequestBase = base
	t.ConfirmedRange = c.confirmedRange(m, t)
	switch r := t.ConfirmedRange; {
	case r == nil:
		wait(ReasonRequestNotConfirmed, "%s hasn't reported a %s usage to check the request of the pods with.", autoscalerName(h), m.Resource)
	case !within(base, r):
		wait(ReasonRequestNotConfirmed, "The running pods seem to request %s of %s, but with the numbers of %s it is %s to %s.",
			policy.FormatQuantity(base), m.Resource, autoscalerName(h), policy.FormatQuantity(&r.Min), policy.FormatQuantity(&r.Max))
	case r.Max.AsApproximateFloat64() > r.Min.AsApproximateFloat64()*(1+maxRangeWidth):
		wait(ReasonRequestNotConfirmed, "The usage is too low to check the request of the pods with the numbers of %s. More analyses can narrow it down.", autoscalerName(h))
	default:
		t.After = &autoscalingv1alpha1.TargetValue{AverageValue: scaling.PointOf(m.Resource, m.Utilization, base)}
	}
}

// within reports whether q is in the range, with some slack.
func within(q *resource.Quantity, r *autoscalingv1alpha1.QuantityRange) bool {
	v := q.AsApproximateFloat64()
	return v >= r.Min.AsApproximateFloat64()*(1-rangeSlack) && v <= r.Max.AsApproximateFloat64()*(1+rangeSlack)
}

// confirmedRange returns what the autoscaler reports about the request, narrowed
// down with the last analysis if the request is the same.
func (c *conversion) confirmedRange(m *scaling.Metric, t *autoscalingv1alpha1.ConversionTarget) *autoscalingv1alpha1.QuantityRange {
	var now, before *autoscalingv1alpha1.QuantityRange
	if m.Current != nil {
		now = m.Current.RequestRange(m.Resource)
	}
	if p := c.in.Conversion.Previous; p != nil {
		for _, old := range p.Targets {
			if old.Kind == t.Kind && old.Name == t.Name && old.Resource == t.Resource && old.Container == t.Container &&
				old.RequestBase != nil && old.RequestBase.Cmp(*t.RequestBase) == 0 &&
				old.ConfirmedRange != nil && within(t.RequestBase, old.ConfirmedRange) {
				before = old.ConfirmedRange
			}
		}
	}
	switch {
	case before == nil:
		return now
	case now == nil:
		return before
	}
	both := *now
	if before.Min.Cmp(both.Min) > 0 {
		both.Min = before.Min
	}
	if before.Max.Cmp(both.Max) < 0 {
		both.Max = before.Max
	}
	if both.Min.Cmp(both.Max) > 0 {
		return now
	}
	return &both
}

// spreadProblems keeps all targets of a resource when one of them can't be
// converted: its percentage would still depend on the request.
func (c *conversion) spreadProblems(targets []autoscalingv1alpha1.ConversionTarget) {
	for _, res := range resources {
		i := slices.IndexFunc(targets, func(t autoscalingv1alpha1.ConversionTarget) bool {
			return t.Resource == res && (t.State == autoscalingv1alpha1.TargetNotConvertible || t.State == autoscalingv1alpha1.TargetWaiting)
		})
		if i < 0 {
			continue
		}
		setConvertible(targets, res, targets[i].State, targets[i].Reason, "Another "+res+" target of the workload can't be converted: "+targets[i].Message)
	}
}

func setConvertible(targets []autoscalingv1alpha1.ConversionTarget, res string, state autoscalingv1alpha1.TargetConversionState, reason, message string) {
	for i := range targets {
		if t := &targets[i]; t.Resource == res && t.State == autoscalingv1alpha1.TargetConvertible {
			t.State, t.Reason, t.Message = state, reason, message
		}
	}
}

// convert calculates the values of the containers with the convertible targets
// converted, and gives the targets that wouldn't lower a request a reason.
func (c *conversion) convert(h *scaling.HPA, out *autoscalingv1alpha1.TargetConversion, perPod []strategy.Recommendation, in policy.Input) []autoscalingv1alpha1.ConversionContainer {
	points := map[string][]point{}
	for _, t := range out.Targets {
		if t.State == autoscalingv1alpha1.TargetConvertible {
			points[t.Resource] = append(points[t.Resource], point{t.Container, t.After.AverageValue})
		}
	}
	if len(points) == 0 {
		return nil
	}

	// Without the converted targets, the containers are sized like those of a
	// workload that nothing scales.
	recs := cloneRecommendations(perPod)
	scalingIn, converted := c.scaling, *h
	converted.Targets = slices.DeleteFunc(slices.Clone(h.Targets), func(t autoscalingv1alpha1.UtilizationTarget) bool {
		return points[t.Resource] != nil
	})
	scalingIn.HPAs = []scaling.HPA{converted}
	scaling.Apply(recs, scalingIn)

	cpuFloors := map[string]*resource.Quantity{}
	if out.CPURequestFloor == autoscalingv1alpha1.CPURequestFloorScalingPoint {
		cpuFloors = c.cpuRequestFloors(points[scaling.ResourceCPU])
	}
	floors := map[string]map[string]policy.LimitFloor{}
	in.Containers = maps.Clone(in.Containers)
	for res, p := range points {
		c.addLimitFloors(floors, h, res, p)
	}
	for i := range recs {
		rec := &recs[i]
		if floor := cpuFloors[rec.ContainerName]; floor != nil && rec.Requests.CPU != nil && rec.Requests.CPU.Cmp(*floor) < 0 {
			rec.Requests.CPU = c.withinRail(floor)
			strategy.EnsureLimitsCoverRequests(rec)
		}
		ci := in.Containers[rec.ContainerName]
		ci.LimitFloors = maps.Clone(ci.LimitFloors)
		if ci.LimitFloors == nil {
			ci.LimitFloors = map[string]policy.LimitFloor{}
		}
		for res, f := range floors[rec.ContainerName] {
			if old, ok := ci.LimitFloors[res]; !ok || f.Target.Cmp(old.Target) < 0 {
				ci.LimitFloors[res] = f
			}
		}
		in.Containers[rec.ContainerName] = ci
	}
	policy.Apply(recs, in)

	byName := map[string]*strategy.Recommendation{}
	for i := range recs {
		byName[recs[i].ContainerName] = &recs[i]
	}
	for _, res := range resources {
		if points[res] == nil {
			continue
		}
		if reason, message := c.unusable(res, points[res], byName, cpuFloors, in); reason != "" {
			setConvertible(out.Targets, res, autoscalingv1alpha1.TargetNotConvertible, reason, message)
			delete(points, res)
		}
	}
	var containers []autoscalingv1alpha1.ConversionContainer
	for _, name := range c.managed {
		rec, r := byName[name], autoscalingv1alpha1.ResourceRequirements{}
		for res := range points {
			setValueOf(&r.Requests, res, requestOf(rec.Requests, res))
			setValueOf(&r.Limits, res, requestOf(rec.Limits, res))
		}
		if r.Requests != nil {
			containers = append(containers, autoscalingv1alpha1.ConversionContainer{Name: name, Recommended: r})
		}
	}
	return containers
}

// cpuRequestFloors returns the lowest cpu requests that guarantee the containers
// what they use when pods are added, but not more than they request now.
func (c *conversion) cpuRequestFloors(points []point) map[string]*resource.Quantity {
	current := map[string]float64{}
	for _, name := range c.managed {
		if q := c.pods.requests[scaling.ResourceCPU][name]; q != nil {
			current[name] = q.AsApproximateFloat64()
		}
	}
	out := map[string]*resource.Quantity{}
	for name, usage := range c.perContainer(scaling.ResourceCPU, points, func(total float64, weights map[string]float64) map[string]float64 {
		return scaling.ShareWithin(total, weights, current)
	}) {
		out[name] = scaling.Quantity(scaling.ResourceCPU, min(usage, current[name]))
		if q := c.pods.requests[scaling.ResourceCPU][name]; q != nil && out[name].Cmp(*q) > 0 {
			out[name] = q
		}
	}
	return out
}

func (c *conversion) withinRail(q *resource.Quantity) *resource.Quantity {
	if rail := c.in.SafetyRails.MaxCPU; rail != nil && q.Cmp(*rail) > 0 {
		q = rail
	}
	return ptr.To(q.DeepCopy())
}

// unusable returns why converting the targets of a resource isn't worth it.
func (c *conversion) unusable(res string, points []point, recs map[string]*strategy.Recommendation, cpuFloors map[string]*resource.Quantity, in policy.Input) (reason, message string) {
	wholePod := slices.ContainsFunc(points, func(p point) bool { return p.container == "" })
	if q := valueOf(c.in.View.PodResources.Requests, res); q != nil && wholePod {
		return ReasonNotLowered, fmt.Sprintf("The pod as a whole requests %s of %s, which Sartor doesn't change.", policy.FormatQuantity(q), res)
	}
	before, after, sized := 0.0, 0.0, false
	for _, name := range c.managed {
		if !wholePod && !slices.ContainsFunc(points, func(p point) bool { return p.container == name }) {
			continue
		}
		rec, request := recs[name], requestOf(recs[name].Requests, res)
		now := 0.0
		if q := c.pods.requests[res][name]; q != nil {
			now = q.AsApproximateFloat64()
		}
		before += now
		if request == nil {
			after += now
			continue
		}
		after, sized = after+request.AsApproximateFloat64(), true
		if floor := cpuFloors[name]; res == scaling.ResourceCPU && floor != nil && request.Cmp(*floor) < 0 {
			return ReasonLimitTooLow, fmt.Sprintf("A LimitRange or safety rail keeps the cpu request of container %s at %s, below the %s it can use before pods are added.",
				name, policy.FormatQuantity(request), policy.FormatQuantity(floor))
		}
		limit := requestOf(rec.Limits, res)
		if floor, ok := in.Containers[name].LimitFloors[res]; ok && limit != nil && limit.Cmp(floor.Limit) < 0 {
			return ReasonLimitTooLow, fmt.Sprintf("A LimitRange or safety rail keeps the %s limit of container %s at %s, below the %s it needs to have room until pods are added.",
				res, name, policy.FormatQuantity(limit), policy.FormatQuantity(&floor.Limit))
		}
	}
	if !sized {
		return ReasonNotLowered, fmt.Sprintf("There is no %s recommendation yet.", res)
	}
	if after >= before {
		return ReasonNotLowered, fmt.Sprintf("The %s request wouldn't go down, so the target can stay.", res)
	}
	return "", ""
}

// explainFixed says on fixed cpu targets what the request floor would do.
func (c *conversion) explainFixed(h *scaling.HPA, out *autoscalingv1alpha1.TargetConversion, recs []strategy.Recommendation) {
	if out.CPURequestFloor != autoscalingv1alpha1.CPURequestFloorScalingPoint {
		return
	}
	for i := range out.Targets {
		t := &out.Targets[i]
		if t.State != autoscalingv1alpha1.TargetFixed || t.Resource != scaling.ResourceCPU || fixedReplicas(h) {
			continue
		}
		floors := c.cpuRequestFloors([]point{{t.Container, t.Before.AverageValue}})
		for _, r := range recs {
			floor := floors[r.ContainerName]
			if floor == nil || r.Requests.CPU == nil || r.Requests.CPU.Cmp(*floor) >= 0 {
				continue
			}
			if t.Message != "" {
				t.Message += " "
			}
			t.Message += fmt.Sprintf("With cpuRequestFloor scalingPoint, container %s would keep a cpu request of at least %s. The recommendation is %s.",
				r.ContainerName, policy.FormatQuantity(floor), policy.FormatQuantity(r.Requests.CPU))
		}
	}
}

func autoscalerName(h *scaling.HPA) string { return string(h.Kind) + " " + h.Name }

func valueOf(v *autoscalingv1alpha1.ResourceValues, res string) *resource.Quantity {
	switch {
	case v == nil:
		return nil
	case res == scaling.ResourceCPU:
		return v.CPU
	}
	return v.Memory
}

func requestOf(v strategy.ResourceValues, res string) *resource.Quantity {
	if res == scaling.ResourceCPU {
		return v.CPU
	}
	return v.Memory
}

func setValueOf(v **autoscalingv1alpha1.ResourceValues, res string, q *resource.Quantity) {
	if q == nil {
		return
	}
	if *v == nil {
		*v = &autoscalingv1alpha1.ResourceValues{}
	}
	if res == scaling.ResourceCPU {
		(*v).CPU = q
	} else {
		(*v).Memory = q
	}
}

// cloneRecommendations returns a copy that can be changed on its own.
func cloneRecommendations(recs []strategy.Recommendation) []strategy.Recommendation {
	clone := func(v strategy.ResourceValues) strategy.ResourceValues {
		for _, q := range []**resource.Quantity{&v.CPU, &v.Memory} {
			if *q != nil {
				*q = ptr.To((*q).DeepCopy())
			}
		}
		return v
	}
	out := slices.Clone(recs)
	for i := range out {
		out[i].Requests, out[i].Limits = clone(out[i].Requests), clone(out[i].Limits)
		out[i].Metadata = maps.Clone(out[i].Metadata)
	}
	return out
}
