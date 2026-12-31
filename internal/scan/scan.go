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

package scan

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/nodes/collect"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/savings"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	// DefaultConcurrency is the number of workloads analyzed at a time.
	DefaultConcurrency = 10

	bytesPerGiB = 1 << 30
)

// Options configure a scan. The zero value scans the whole cluster with the
// default settings of a Tailoring.
type Options struct {
	// Cluster and MetricsSource are shown in the report.
	Cluster       string
	MetricsSource string
	// MetricsCluster is the value of the cluster label of the metrics source,
	// which is required when it has one.
	MetricsCluster string
	// Namespaces limits the scan; all namespaces when empty.
	Namespaces []string
	// Window is the usage window; analysis.DefaultWindow when zero.
	Window      time.Duration
	Concurrency int
	// Policy and SafetyRails shape the recommendations as in an Atelier.
	Policy      *autoscalingv1alpha1.RecommendationPolicy
	SafetyRails recommender.SafetyRails
	// MinChangePercent is the change from which a workload counts as over- or
	// under-provisioned; the default of the analysis when zero.
	MinChangePercent int32
	// SkipComparison leaves out the comparison with the usage of the last 30
	// days, about 30% of the time of a scan. The confidence is then only based
	// on Window.
	SkipComparison bool
	// TargetKinds are the kinds to scan besides Deployment, StatefulSet and
	// DaemonSet; nil means none. A workload that such a resource generated is
	// reported as the resource.
	TargetKinds *targetkind.Registry
	// GPU adds the GPUs of every cluster in the metrics; nil leaves them out.
	GPU *GPUOptions
	// Nodes adds what keeps nodes from being removed; nil leaves it out.
	Nodes *collect.Reader
	// Now returns the current time; time.Now when nil.
	Now func() time.Time
}

func (o *Options) setDefaults() {
	if o.Window <= 0 {
		o.Window = analysis.DefaultWindow
	}
	if o.Concurrency <= 0 {
		o.Concurrency = DefaultConcurrency
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	o.Namespaces = slices.Compact(slices.Sorted(slices.Values(o.Namespaces)))
}

// Run analyzes the Deployments, StatefulSets and DaemonSets reader lists, and
// the resources of opts.TargetKinds, with the usage in src. When ctx ends, it
// returns what is finished by then, marked as partial. It fails when the
// Deployments, StatefulSets or DaemonSets cannot be listed.
func Run(ctx context.Context, reader client.Reader, src metricsapi.Source, prices pricing.Prices, opts Options) (*Report, error) {
	opts.setDefaults()
	snap, err := takeSnapshot(ctx, reader, opts.Namespaces, opts.TargetKinds)
	if err != nil {
		return nil, err
	}
	s := &scanner{snap: snap, src: src, prices: prices, opts: opts, policy: policy.Resolve(opts.Policy, nil)}

	targets := snap.targets(ctx, opts.MetricsCluster)
	outcomes := make([]outcome, len(targets))
	next := make(chan int)
	var wg sync.WaitGroup
	var gpus *gpuData
	var gpuErr error
	wg.Go(func() { gpus, gpuErr = collectGPUs(ctx, reader, src, opts) })
	var nodes *Consolidation
	wg.Go(func() { nodes = checkNodes(ctx, opts) })
	for range min(opts.Concurrency, len(targets)) {
		wg.Go(func() {
			for i := range next {
				outcomes[i] = s.analyze(ctx, targets[i])
			}
		})
	}
	for i := range targets {
		next <- i
	}
	close(next)
	wg.Wait()
	report := s.report(outcomes)
	switch {
	case gpuErr != nil:
		// The rest of the report doesn't depend on it.
		report.Warnings = append(slices.Clone(report.Warnings), fmt.Sprintf("The use of GPUs could not be read, so they are left out: %v", gpuErr))
	case gpus != nil:
		report.GPU = buildGPUReport(gpus, opts)
	}
	report.Consolidation = nodes
	return report, nil
}

type scanner struct {
	snap   *snapshot
	src    metricsapi.Source
	prices pricing.Prices
	opts   Options
	policy policy.Config
}

// outcome is the result for one workload; workload or skipped is set.
type outcome struct {
	workload *Workload
	skipped  *Skipped
	// compared is the longer window the usage was compared with, if any.
	compared time.Duration
}

func (s *scanner) analyze(ctx context.Context, t target) outcome {
	skip := func(reason, message string) outcome {
		return outcome{skipped: &Skipped{
			Namespace: t.id.Namespace, Kind: t.id.Kind, Name: t.id.Name, Group: groupOf(t.id), Component: t.id.Component,
			Reason: reason, Message: message,
		}}
	}
	if t.skip != "" {
		return skip(t.skip, t.note)
	}
	runs := t.LastRuns()
	switch {
	case t.Suspended:
		return skip(SkippedSuspended, "")
	case runs == 0 && t.replicas <= 0:
		return skip(SkippedScaledToZero, "")
	}
	if ctx.Err() != nil {
		return skip(SkippedTimeout, "")
	}

	log := &noteSink{}
	logger := logr.New(log)
	view, err := s.snap.reader().ReadTarget(ctx, nil, t.Target, logger)
	if err != nil {
		return skip(SkippedFailed, err.Error())
	}
	if runs == 0 {
		view.Replicas = &t.replicas
	}
	var comparison time.Duration
	if s.opts.SkipComparison {
		// Without a longer window there is nothing to compare.
		comparison = s.opts.Window
	}
	rails := s.opts.SafetyRails
	if t.Definition != nil {
		rails.RequireCPU()
	}
	result, err := analysis.Analyze(logr.NewContext(ctx, logger), s.src, analysis.Input{
		Namespace:        t.id.Namespace,
		Workload:         t.Metrics,
		Containers:       t.SizedContainers(),
		LastRuns:         runs,
		View:             *view,
		Window:           s.opts.Window,
		Strategy:         strategy.StrategyNamePercentile,
		Policy:           s.policy,
		SafetyRails:      rails,
		MinChangePercent: s.opts.MinChangePercent,
		ComparisonWindow: comparison,
		Now:              s.opts.Now,
	})
	switch {
	case ctx.Err() != nil:
		// Also without an error: queries that did not finish may have been
		// replaced by coarser values.
		return skip(SkippedTimeout, "")
	case errors.Is(err, analysis.ErrNoMetrics):
		message := ""
		if runs > 0 {
			message = err.Error()
		}
		return skip(SkippedNoMetrics, message)
	case err != nil:
		return skip(SkippedFailed, err.Error())
	}

	containers := result.Analysis.Containers
	protected := result.Provisioning.Reason == analysis.ReasonOOMKilled || result.Provisioning.Reason == analysis.ReasonCPUThrottled
	w := &Workload{
		Namespace:        t.id.Namespace,
		Kind:             t.id.Kind,
		Name:             t.id.Name,
		Group:            groupOf(t.id),
		Component:        t.id.Component,
		Replicas:         t.replicas,
		Containers:       containers,
		Provisioning:     result.Provisioning.State,
		Protected:        protected,
		Signals:          result.Analysis.Signals,
		PodSecondsPerDay: result.Analysis.PodSecondsPerDay,
	}
	w.Savings = w.savings(s.prices, protected)
	if result.Provisioning.Reason != analysis.ReasonSufficient {
		w.Reason, w.Message = result.Provisioning.Reason, result.Provisioning.Message
	}
	w.Notes = append(notes(result, view), log.notes...)
	if runs > 0 && w.PodSecondsPerDay == nil {
		w.Notes = append(w.Notes, "The metrics don't tell how long the pods ran, so no saving is counted.")
	}
	if t.note != "" {
		w.Notes = append(w.Notes, t.note)
	}
	for _, o := range t.Overridden {
		w.Notes = append(w.Notes, "Something else sets the resources: "+o+".")
	}
	if protected {
		w.Notes = append(w.Notes, higherLimits(containers)...)
	}
	out := outcome{workload: w}
	if c := result.Analysis.Confidence; c != nil {
		w.Confidence = &autoscalingv1alpha1.AnalysisConfidence{Score: c.Score, Level: c.Level, Reasons: c.Reasons}
		if len(c.Windows) > 1 {
			out.compared = c.Windows[1].Window.Duration
		}
	}
	return out
}

// report assembles the report from the outcomes, the largest savings first.
func (s *scanner) report(outcomes []outcome) *Report {
	r := &Report{
		SchemaVersion: SchemaVersion,
		GeneratedAt:   s.opts.Now().UTC().Truncate(time.Second),
		Cluster:       s.opts.Cluster,
		Window:        formatDuration(s.opts.Window),
		MetricsSource: s.opts.MetricsSource,
		Pricing:       s.prices,
		Warnings:      s.snap.warnings,
		Workloads:     []Workload{},
		Skipped:       []Skipped{},
	}
	for _, o := range outcomes {
		if o.skipped != nil {
			r.Skipped = append(r.Skipped, *o.skipped)
			continue
		}
		r.Workloads = append(r.Workloads, *o.workload)
		if o.compared > 0 {
			r.ComparisonWindow = formatDuration(o.compared)
		}
	}
	r.sum()
	slices.SortStableFunc(r.Workloads, func(a, b Workload) int {
		switch x, y := a.size(), b.size(); {
		case x > y:
			return -1
		case x < y:
			return 1
		}
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	slices.SortStableFunc(r.Skipped, func(a, b Skipped) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	return r
}

// sum sets what follows from the workloads.
func (r *Report) sum() {
	r.Totals = Totals{Workloads: len(r.Workloads) + len(r.Skipped), Analyzed: len(r.Workloads)}
	r.Partial = slices.ContainsFunc(r.Skipped, func(s Skipped) bool { return s.Reason == SkippedTimeout || s.Reason == SkippedFailed })
	var reclaimable, increase, uncertain float64
	for i := range r.Workloads {
		w := &r.Workloads[i]
		counted := w.Savings
		if w.lowConfidence() {
			counted = w.savings(r.Pricing, true)
		}
		r.Totals.add(w, counted)
		if c := counted.Cost; c != nil {
			reclaimable += c.ReclaimablePerHour
			increase += c.IncreasePerHour
			uncertain += w.Cost.ReclaimablePerHour - c.ReclaimablePerHour
		}
	}
	if r.Pricing.Priced() {
		r.Totals.Cost = savings.NewCost(reclaimable, increase)
		r.Totals.LowConfidence.Cost = savings.NewCost(uncertain, 0)
	}
}

// Within returns the part of r that is about these namespaces, without what is about the
// whole cluster.
func (r *Report) Within(seen func(namespace string) bool) *Report {
	part := *r
	part.GPU, part.Warnings, part.Workloads, part.Skipped = nil, nil, []Workload{}, []Skipped{}
	for i := range r.Workloads {
		if seen(r.Workloads[i].Namespace) {
			part.Workloads = append(part.Workloads, r.Workloads[i])
		}
	}
	for _, s := range r.Skipped {
		if seen(s.Namespace) {
			part.Skipped = append(part.Skipped, s)
		}
	}
	part.sum()
	return &part
}

// add adds a workload. counted is the part of its savings in the totals: without the
// decreases when its confidence is low.
func (t *Totals) add(w *Workload, counted Savings) {
	if w.Provisioning == autoscalingv1alpha1.ProvisioningUnder {
		t.UnderProvisioned++
	}
	if w.Protected {
		t.Protected++
	}
	if w.signalsUnknown() {
		t.SignalsUnknown++
	}
	// Both are zero unless the confidence is low.
	cpu, memory := w.CPUCores-counted.CPUCores, w.MemoryGiB-counted.MemoryGiB
	if cpu > 0 || memory > 0 {
		t.LowConfidence.Workloads++
		t.LowConfidence.CPUCores += cpu
		t.LowConfidence.MemoryGiB += memory
	}
	t.Savings.add(counted)
}

func (w *Workload) lowConfidence() bool {
	return w.Confidence != nil && w.Confidence.Level == autoscalingv1alpha1.ConfidenceLow
}

// signalsUnknown reports whether the metrics leave open if a container was
// OOM-killed or throttled.
func (w *Workload) signalsUnknown() bool {
	for _, c := range w.Containers {
		i := slices.IndexFunc(w.Signals, func(s autoscalingv1alpha1.ContainerSignals) bool { return s.Name == c.Name })
		if i < 0 || w.Signals[i].OOMKills == nil || w.Signals[i].CPUThrottledPercent == nil {
			return true
		}
	}
	return false
}

func (s *Savings) add(o Savings) {
	s.CPUCores += o.CPUCores
	s.MemoryGiB += o.MemoryGiB
	s.RequestedCPUCores += o.RequestedCPUCores
	s.RequestedMemoryGiB += o.RequestedMemoryGiB
}

// size orders savings by their cost, or by their resources without prices.
func (s Savings) size() float64 {
	if s.Cost != nil {
		return s.Cost.NetPerHour
	}
	return s.CPUCores + s.MemoryGiB/8
}

// savings prices the request changes of the containers of all pods, or only those of the
// requests that grow. Init containers are reported, but a Tailoring doesn't change them by
// default.
func (w *Workload) savings(prices pricing.Prices, onlyIncreases bool) Savings {
	pods := ptr.Deref(savings.Pods(&w.Replicas, w.PodSecondsPerDay), 0)
	var out Savings
	var reclaimable, increase float64
	add := func(delta *float64, unit float64, total *float64, price *float64) {
		if delta == nil || (onlyIncreases && *delta > 0) {
			return
		}
		amount := *delta / unit
		*total += amount
		switch {
		case price == nil:
		case amount > 0:
			reclaimable += amount * *price
		default:
			increase -= amount * *price
		}
	}
	for _, c := range w.Containers {
		if c.Role != "" {
			continue
		}
		cur, rec := requests(c.Current), requests(c.Recommended)
		add(savings.RequestDelta(cur.CPU, rec.CPU, true, pods), 1000, &out.CPUCores, prices.CPUPricePerCoreHour)
		add(savings.RequestDelta(cur.Memory, rec.Memory, false, pods), bytesPerGiB, &out.MemoryGiB, prices.MemPricePerGiBHour)
		if v, ok := savings.RequestValue(cur.CPU, true); ok {
			out.RequestedCPUCores += float64(v) / 1000 * pods
		}
		if v, ok := savings.RequestValue(cur.Memory, false); ok {
			out.RequestedMemoryGiB += float64(v) / bytesPerGiB * pods
		}
	}
	if prices.Priced() {
		out.Cost = savings.NewCost(reclaimable, increase)
	}
	return out
}

func requests(r autoscalingv1alpha1.ResourceRequirements) autoscalingv1alpha1.ResourceValues {
	if r.Requests == nil {
		return autoscalingv1alpha1.ResourceValues{}
	}
	return *r.Requests
}

// notes explains what a reader of the row should know about the figures.
func notes(result *analysis.Result, view *analysis.WorkloadView) []string {
	out := []string{}
	for _, c := range result.Analysis.Containers {
		if c.Role != "" {
			out = append(out, fmt.Sprintf("Container %s is an init container (%s), so its recommendation is not counted as a saving or an increase.",
				c.Name, strings.ToLower(string(c.Role))))
			continue
		}
		cur := requests(c.Current)
		var missing []string
		if cur.CPU == nil {
			missing = append(missing, "CPU")
		}
		if cur.Memory == nil {
			missing = append(missing, "memory")
		}
		if len(missing) > 0 {
			out = append(out, fmt.Sprintf("Container %s has no %s request, so its recommendation is not counted as a saving or an increase.",
				c.Name, strings.Join(missing, " and ")))
		}
	}
	if ex := result.Analysis.Explanation; ex != nil {
		for _, c := range ex.Containers {
			for _, warning := range c.Warnings {
				out = append(out, "Container "+c.Name+": "+warning)
			}
		}
	}
	for _, a := range view.Autoscalers {
		if a.Kind == autoscalingv1alpha1.AutoscalerKindVPA && a.UpdateMode != "Off" {
			out = append(out, "VerticalPodAutoscaler "+a.Name+" changes the requests of running pods; the figures compare with the requests in the workload's spec.")
		}
	}
	if result.Scaling != nil {
		for _, c := range result.Scaling.Conflicts {
			out = append(out, c.Message)
		}
	}
	return out
}

// higherLimits lists the limits that should be raised. They cost nothing, so
// the figures of the workload don't show them.
func higherLimits(containers []autoscalingv1alpha1.ContainerRecommendation) []string {
	var out []string
	for _, c := range containers {
		cur, rec := c.Current.Limits, c.Recommended.Limits
		if cur == nil || rec == nil {
			continue
		}
		for _, l := range []struct {
			name     string
			cur, rec *resource.Quantity
		}{{"CPU", cur.CPU, rec.CPU}, {"memory", cur.Memory, rec.Memory}} {
			if l.cur != nil && l.rec != nil && l.rec.Cmp(*l.cur) > 0 {
				out = append(out, fmt.Sprintf("Raise the %s limit of container %s from %s to %s.",
					l.name, c.Name, policy.FormatQuantity(l.cur), policy.FormatQuantity(l.rec)))
			}
		}
	}
	return out
}

// noteSink is a log sink that keeps the errors an analysis logs when it falls
// back to coarser data.
type noteSink struct{ notes []string }

func (*noteSink) Init(logr.RuntimeInfo)            {}
func (*noteSink) Enabled(int) bool                 { return false }
func (*noteSink) Info(int, string, ...any)         {}
func (n *noteSink) WithValues(...any) logr.LogSink { return n }
func (n *noteSink) WithName(string) logr.LogSink   { return n }
func (n *noteSink) Error(err error, msg string, _ ...any) {
	if err != nil {
		msg += ": " + err.Error()
	}
	n.notes = append(n.notes, msg)
}

// formatDuration is d without zero minutes and seconds: 168h, not 168h0m0s.
func formatDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
