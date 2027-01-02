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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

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
	// OnlyShown says why nothing is written to Git now, so that a conversion is
	// only shown. Empty when Git is written.
	OnlyShown string
	// Check asks Git whether the targets can be converted there. It gets all of
	// them, and is only called with convert and when one is convertible. Nil
	// accepts them.
	Check func(ctx context.Context, targets []autoscalingv1alpha1.ConversionTarget) TargetCheck
}

// TargetCheck says why targets can't be converted, or not now. The zero value
// means that they can.
type TargetCheck struct {
	State           autoscalingv1alpha1.TargetConversionState
	Reason, Message string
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
	// ReasonGitDiffersFromCluster and ReasonGitUnavailable come from
	// ConversionOptions.Check.
	ReasonGitDiffersFromCluster = "GitDiffersFromCluster"
	ReasonGitUnavailable        = "GitUnavailable"
)

// Keys of the calculation steps of a conversion.
const (
	StepCPURequestFloor = "cpuRequestFloor"
	StepTargetWaiting   = "scalingTargetWaiting"
)

const (
	// maxRangeWidth is how wide the range of the request that the autoscaler
	// confirms can be, and rangeSlack how far outside the request can be.
	maxRangeWidth = 0.10
	rangeSlack    = 0.01
)

var resources = []string{scaling.ResourceCPU, scaling.ResourceMemory}

// conversion calculates what fixed scaling targets need and allow.
type conversion struct {
	in       *Input
	scaling  scaling.Input
	replicas *autoscalingv1alpha1.ReplicaRange
	hpas     []scaling.HPA
	// managed are the containers that a recommendation changes.
	managed []string
	pods    podRequests
	// out is the result, nil without a cpu or memory target.
	out *autoscalingv1alpha1.TargetConversion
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
		switch {
		case err == nil:
			c.pods.use(running, in.View.RollingOut)
		case !errors.Is(err, metricsapi.ErrNotSupported):
			logger.Error(err, "Failed to get the requests of the running pods, not converting a target now")
			c.pods.unread = true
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
	// unread is true when a query for the running pods failed.
	unread bool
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

// begin finds out which targets can be converted.
func (c *conversion) begin(ctx context.Context) {
	o := c.in.Conversion
	if o == nil || len(c.hpas) == 0 {
		return
	}
	c.out = &autoscalingv1alpha1.TargetConversion{UtilizationTargets: o.UtilizationTargets, CPURequestFloor: o.CPURequestFloor}
	if c.out.UtilizationTargets == "" {
		c.out.UtilizationTargets = autoscalingv1alpha1.UtilizationTargetsKeep
	}
	if c.out.CPURequestFloor == "" {
		c.out.CPURequestFloor = autoscalingv1alpha1.CPURequestFloorScalingPoint
	}
	for i := range c.hpas {
		c.out.Targets = append(c.out.Targets, c.targets(&c.hpas[i])...)
	}
	c.spreadProblems(c.out.Targets)
	if o.UtilizationTargets != autoscalingv1alpha1.UtilizationTargetsConvert {
		return
	}
	convertible := slices.ContainsFunc(c.out.Targets, func(t autoscalingv1alpha1.ConversionTarget) bool {
		return t.State == autoscalingv1alpha1.TargetConvertible
	})
	switch {
	case o.OnlyShown != "":
		c.out.Message = o.OnlyShown
	case convertible && o.Check != nil:
		if check := o.Check(ctx, c.out.Targets); check.State != "" {
			for _, res := range resources {
				setConvertible(c.out.Targets, res, check.State, check.Reason, check.Message)
			}
		}
	}
}

// converts reports whether the recommendation includes the conversion.
func (c *conversion) converts() bool {
	o := c.in.Conversion
	return c.out != nil && o.UtilizationTargets == autoscalingv1alpha1.UtilizationTargetsConvert && o.OnlyShown == ""
}

// size replaces the recommendations and the summary of today's sizing with those
// for converted targets, if there are any to convert. perPod are the
// recommendations before they were adjusted to the autoscalers, and in is what
// the policy is applied with. The policy is applied to the result.
func (c *conversion) size(perPod []strategy.Recommendation, now *sizing, in policy.Input) *sizing {
	h := c.autoscaler()
	if c.out == nil || h == nil || h.Details == nil {
		now.apply(in)
		return now
	}
	points := map[string][]point{}
	for _, t := range c.out.Targets {
		if t.State == autoscalingv1alpha1.TargetConvertible {
			points[t.Resource] = append(points[t.Resource], point{t.Container, t.After.AverageValue})
		}
	}
	if !c.converts() {
		c.keepRequests(h, now.recs)
		now.apply(in)
		c.out.Containers = c.show(h, points, perPod, in)
		return now
	}
	for len(points) > 0 {
		converted := c.convert(h, points, perPod, in)
		if len(c.dropUnusable(points, converted)) > 0 {
			// The others are sized again without these.
			continue
		}
		c.explainConverted(h, points, converted.summary)
		for i := range c.out.Targets {
			if t := &c.out.Targets[i]; t.State == autoscalingv1alpha1.TargetConvertible {
				t.State = autoscalingv1alpha1.TargetConverted
			}
		}
		return converted
	}
	c.keepRequests(h, now.recs)
	now.apply(in)
	return now
}

// sizing is a set of recommendations and what they were calculated with.
type sizing struct {
	recs []strategy.Recommendation
	// scaling has the autoscalers as they are with the recommendation.
	scaling scaling.Input
	summary *autoscalingv1alpha1.ScalingSummary
	policy  policy.Input
	results map[string]*policy.Result
	// cpuFloors are the cpu requests that converted targets need.
	cpuFloors map[string]*resource.Quantity
}

func (s *sizing) apply(in policy.Input) {
	s.policy, s.results = in, policy.Apply(s.recs, in)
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
	case c.pods.unread:
		wait(ReasonRequestNotConfirmed, "The %s request of the running pods can't be read now.", m.Resource)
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

// show returns the values of the containers with the targets of points converted,
// and gives the targets that wouldn't lower a request a reason.
func (c *conversion) show(h *scaling.HPA, points map[string][]point, perPod []strategy.Recommendation, in policy.Input) []autoscalingv1alpha1.ConversionContainer {
	if len(points) == 0 {
		return nil
	}
	converted := c.convert(h, points, perPod, in)
	c.dropUnusable(points, converted)
	var containers []autoscalingv1alpha1.ConversionContainer
	for _, name := range c.managed {
		rec, r := converted.of(name), autoscalingv1alpha1.ResourceRequirements{}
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

func (s *sizing) of(container string) *strategy.Recommendation {
	i := slices.IndexFunc(s.recs, func(r strategy.Recommendation) bool { return r.ContainerName == container })
	return &s.recs[i]
}

// convert sizes the containers with the targets of points converted. Without
// these, they are sized like those of a workload that nothing scales.
func (c *conversion) convert(h *scaling.HPA, points map[string][]point, perPod []strategy.Recommendation, in policy.Input) *sizing {
	out := &sizing{recs: cloneRecommendations(perPod), scaling: c.scaling}
	hpa := *h
	hpa.Targets = slices.DeleteFunc(slices.Clone(h.Targets), func(t autoscalingv1alpha1.UtilizationTarget) bool {
		return points[t.Resource] != nil
	})
	out.scaling.HPAs = []scaling.HPA{hpa}
	out.summary = scaling.Apply(out.recs, out.scaling)
	c.keepRequests(h, out.recs)

	out.cpuFloors = map[string]*resource.Quantity{}
	if c.out.CPURequestFloor == autoscalingv1alpha1.CPURequestFloorScalingPoint {
		out.cpuFloors = c.cpuRequestFloors(points[scaling.ResourceCPU])
		c.raiseToFloors(h, out.recs, out.cpuFloors)
	}
	floors := map[string]map[string]policy.LimitFloor{}
	in.Containers = maps.Clone(in.Containers)
	for res, p := range points {
		c.addLimitFloors(floors, h, res, p)
	}
	for i := range out.recs {
		name := out.recs[i].ContainerName
		ci := in.Containers[name]
		ci.LimitFloors = maps.Clone(ci.LimitFloors)
		if ci.LimitFloors == nil {
			ci.LimitFloors = map[string]policy.LimitFloor{}
		}
		for res, f := range floors[name] {
			if old, ok := ci.LimitFloors[res]; !ok || f.Target.Cmp(old.Target) < 0 {
				ci.LimitFloors[res] = f
			}
		}
		in.Containers[name] = ci
	}
	out.apply(in)
	return out
}

// dropUnusable takes the resources out of points for which a conversion isn't
// worth it or not safe, gives their targets a reason, and returns them.
func (c *conversion) dropUnusable(points map[string][]point, converted *sizing) (dropped []string) {
	for _, res := range resources {
		if points[res] == nil {
			continue
		}
		if reason, message := c.unusable(res, points[res], converted); reason != "" {
			setConvertible(c.out.Targets, res, autoscalingv1alpha1.TargetNotConvertible, reason, message)
			delete(points, res)
			dropped = append(dropped, res)
		}
	}
	return dropped
}

// explainConverted says in the summary why requests aren't sized for the
// percentage any more.
func (c *conversion) explainConverted(h *scaling.HPA, points map[string][]point, summary *autoscalingv1alpha1.ScalingSummary) {
	name := autoscalerName(h)
	if h.ManagedBy != "" {
		name = string(autoscalingv1alpha1.AutoscalerKindScaledObject) + " " + h.ManagedBy
	}
	names := []string{}
	for _, res := range resources {
		if points[res] == nil {
			continue
		}
		names = append(names, res)
		for i := range summary.Containers {
			cs := &summary.Containers[i]
			rs := cs.CPU
			if res == scaling.ResourceMemory {
				rs = cs.Memory
			}
			for _, t := range c.out.Targets {
				if rs != nil && t.Resource == res && t.State == autoscalingv1alpha1.TargetConvertible && (t.Container == "" || t.Container == cs.Name) {
					rs.Reason = fmt.Sprintf("The %d%% %s target of %s becomes %s per pod, which doesn't depend on the request: sized from usage.",
						*t.Before.AverageUtilization, res, name, policy.FormatQuantity(t.After.AverageValue))
				}
			}
		}
	}
	summary.Reason = fmt.Sprintf("The %s target of %s becomes a fixed value. %s", strings.Join(names, " and "), name, summary.Reason)
}

// keepRequests raises requests that a cpu target with a fixed value needs, and
// those of targets that are going to be converted but can't be now: lowering
// them first would change when pods are added.
func (c *conversion) keepRequests(h *scaling.HPA, recs []strategy.Recommendation) {
	o := c.in.Conversion
	if c.out.CPURequestFloor == autoscalingv1alpha1.CPURequestFloorScalingPoint && !fixedReplicas(h) &&
		(o.CPURequestFloor != "" || o.UtilizationTargets == autoscalingv1alpha1.UtilizationTargetsConvert) {
		var points []point
		for _, t := range c.out.Targets {
			if t.State == autoscalingv1alpha1.TargetFixed && t.Resource == scaling.ResourceCPU {
				points = append(points, point{t.Container, t.Before.AverageValue})
			}
		}
		if raised := c.raiseToFloors(h, recs, c.cpuRequestFloors(points)); len(raised) > 0 {
			for i := range c.out.Targets {
				if t := &c.out.Targets[i]; t.State == autoscalingv1alpha1.TargetFixed && t.Resource == scaling.ResourceCPU {
					t.Message = "Because of cpuRequestFloor scalingPoint, the cpu request stays higher than the usage needs: " + strings.Join(raised, ", ") + "."
				}
			}
		}
	}
	if !c.converts() {
		return
	}
	for _, t := range c.out.Targets {
		if t.State != autoscalingv1alpha1.TargetWaiting {
			continue
		}
		for i := range recs {
			rec := &recs[i]
			now, request := valueOf(c.in.View.Current[rec.ContainerName].Requests, t.Resource), requestOf(rec.Requests, t.Resource)
			if t.Container != "" && t.Container != rec.ContainerName || now == nil || request == nil || request.Cmp(*now) >= 0 {
				continue
			}
			v := strategy.RequestValue(t.Resource)
			rec.Explanation.Add(v, strategy.RuleStep(v, StepTargetWaiting,
				fmt.Sprintf("Kept at the current %s request until the target of the autoscaler can be converted", t.Resource), request, now, "current", now))
			setRequest(rec, t.Resource, now)
			strategy.EnsureLimitsCoverRequests(rec)
		}
	}
}

// raiseToFloors raises cpu requests to the usage at which pods are added, and
// describes those it raised.
func (c *conversion) raiseToFloors(h *scaling.HPA, recs []strategy.Recommendation, floors map[string]*resource.Quantity) (raised []string) {
	for i := range recs {
		rec := &recs[i]
		floor, before := floors[rec.ContainerName], rec.Requests.CPU
		if floor == nil || before == nil || before.Cmp(*floor) >= 0 {
			continue
		}
		after := c.withinRail(floor)
		if before.Cmp(*after) >= 0 {
			continue
		}
		rec.Explanation.Add(strategy.CPURequest, strategy.RuleStep(strategy.CPURequest, StepCPURequestFloor,
			fmt.Sprintf("Raised to the usage at which %s adds pods, but not above the current request", autoscalerName(h)), before, after, "floor", floor))
		rec.Requests.CPU = after
		strategy.EnsureLimitsCoverRequests(rec)
		raised = append(raised, fmt.Sprintf("%s for container %s instead of %s", policy.FormatQuantity(after), rec.ContainerName, policy.FormatQuantity(before)))
	}
	return raised
}

func setRequest(rec *strategy.Recommendation, res string, q *resource.Quantity) {
	if res == scaling.ResourceCPU {
		rec.Requests.CPU = ptr.To(q.DeepCopy())
	} else {
		rec.Requests.Memory = ptr.To(q.DeepCopy())
	}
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
func (c *conversion) unusable(res string, points []point, converted *sizing) (reason, message string) {
	wholePod := slices.ContainsFunc(points, func(p point) bool { return p.container == "" })
	if q := valueOf(c.in.View.PodResources.Requests, res); q != nil && wholePod {
		return ReasonNotLowered, fmt.Sprintf("The pod as a whole requests %s of %s, which Sartor doesn't change.", policy.FormatQuantity(q), res)
	}
	before, after, sized := 0.0, 0.0, false
	for _, name := range c.managed {
		if !wholePod && !slices.ContainsFunc(points, func(p point) bool { return p.container == name }) {
			continue
		}
		rec := converted.of(name)
		request := requestOf(rec.Requests, res)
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
		if floor := converted.cpuFloors[name]; res == scaling.ResourceCPU && floor != nil && request.Cmp(*floor) < 0 {
			return ReasonLimitTooLow, fmt.Sprintf("A LimitRange or safety rail keeps the cpu request of container %s at %s, below the %s it can use before pods are added.",
				name, policy.FormatQuantity(request), policy.FormatQuantity(floor))
		}
		limit := requestOf(rec.Limits, res)
		if floor, ok := converted.policy.Containers[name].LimitFloors[res]; ok && limit != nil && limit.Cmp(floor.Limit) < 0 {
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
