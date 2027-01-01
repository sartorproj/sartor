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
	"slices"
	"time"

	"github.com/go-logr/logr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// scalingSignalsReader reads the usage and replica statistics of a workload.
type scalingSignalsReader interface {
	GetScalingSignals(ctx context.Context, namespace string, workload metricsapi.Workload, window time.Duration) (*metricsapi.ScalingSignals, error)
}

// applyScaling adjusts recs to the workload's autoscalers and returns the
// scaling summary for the status and the input it was computed from, for
// finishScaling. Signals are only read when an autoscaler is detected;
// without them the recommendation stays per pod. An error means that the metrics
// backend has too little memory for them even in parts, as it had for the usage. The next
// analysis won't read them either, so there is no recommendation.
func applyScaling(
	ctx context.Context,
	signals scalingSignalsReader,
	in *Input,
	metrics []metricsapi.ContainerMetrics,
	recs []strategy.Recommendation,
	safety *safetyState,
	logger logr.Logger,
) (*autoscalingv1alpha1.ScalingSummary, scaling.Input, error) {
	view, rails := in.View, in.SafetyRails
	scalingIn := scaling.Input{
		WorkloadKind:    in.Workload.Kind,
		Current:         view.Current,
		Metrics:         metrics,
		CurrentReplicas: view.Replicas,
		HPAs:            horizontalAutoscalers(&view),
		VPAs:            verticalAutoscalers(view.Autoscalers, view.VPAPolicies),
		OOMKilled:       safety.oomKilled,
		MaybeOOMKilled:  safety.maybeKilled,
		Throttled:       safety.throttled,
		Rails:           scaling.Rails{MinCPU: rails.MinCPU, MaxCPU: rails.MaxCPU, MinMemory: rails.MinMemory, MaxMemory: rails.MaxMemory},
	}
	if len(view.Autoscalers) > 0 && signals != nil {
		s, err := signals.GetScalingSignals(ctx, in.Namespace, in.Workload, in.Window)
		if tooLarge := (*metricsapi.TooLargeError)(nil); errors.As(err, &tooLarge) && inParts(metrics) {
			return nil, scalingIn, err
		}
		if err != nil {
			logger.Error(err, "Failed to get scaling signals, sizing per pod")
		} else {
			scalingIn.Signals = s
		}
	}
	return scaling.Apply(recs, scalingIn), scalingIn, nil
}

func inParts(metrics []metricsapi.ContainerMetrics) bool {
	return slices.ContainsFunc(metrics, func(m metricsapi.ContainerMetrics) bool { return m.InParts })
}

// limitVPA says that VPA bounds aren't written, except by raw write-back.
func limitVPA(summary *autoscalingv1alpha1.ScalingSummary, writeBack autoscalingv1alpha1.WriteBackType) {
	if writeBack != autoscalingv1alpha1.WriteBackTypeRaw {
		for i := range summary.VPA {
			if summary.VPA[i].WriteBack {
				summary.VPA[i].WriteBack = false
				summary.VPA[i].Reason += " Only raw write-back edits VPA objects; apply the bounds by hand."
			}
		}
	}
}

// finishScaling runs once every later adjustment of recs is done: the
// summary reports the final requests and the estimated autoscaler impact,
// and the autoscaling advice is derived. in has the autoscalers as the
// recommendation leaves them, now as they are.
func finishScaling(recs []strategy.Recommendation, in, now scaling.Input, summary *autoscalingv1alpha1.ScalingSummary) *autoscalingv1alpha1.AutoscalingFit {
	byName := map[string]*strategy.Recommendation{}
	for i := range recs {
		byName[recs[i].ContainerName] = &recs[i]
	}
	for i := range summary.Containers {
		c := &summary.Containers[i]
		if rec := byName[c.Name]; rec != nil {
			if c.CPU != nil && rec.Requests.CPU != nil {
				q := rec.Requests.CPU.DeepCopy()
				c.CPU.Request = &q
			}
			if c.Memory != nil && rec.Requests.Memory != nil {
				q := rec.Requests.Memory.DeepCopy()
				c.Memory.Request = &q
			}
		}
	}
	scaling.EstimateImpact(recs, in, summary)
	return scaling.Fit(now, summary)
}

// horizontalAutoscalers returns the HPAs, plus the ScaledObjects whose HPA
// was not detected.
func horizontalAutoscalers(view *WorkloadView) []scaling.HPA {
	detected := view.Autoscalers
	managed := map[string]bool{}
	for _, a := range detected {
		if a.Kind == autoscalingv1alpha1.AutoscalerKindHPA && a.ManagedBy != "" {
			managed[a.ManagedBy] = true
		}
	}
	var out []scaling.HPA
	for _, a := range detected {
		switch {
		case a.Kind == autoscalingv1alpha1.AutoscalerKindHPA,
			a.Kind == autoscalingv1alpha1.AutoscalerKindScaledObject && !managed[a.Name]:
			out = append(out, scaling.HPA{
				Kind: a.Kind, Name: a.Name, ManagedBy: a.ManagedBy,
				MinReplicas: a.MinReplicas, MaxReplicas: a.MaxReplicas,
				Targets: a.UtilizationTargets, OtherMetrics: a.OtherMetrics,
				Details: view.autoscalerDetails(a),
			})
		}
	}
	return out
}

// autoscalerDetails returns nil in metrics-only mode. For the HPA of a
// ScaledObject, the ScaledObject says who owns it and whether it is paused.
func (v *WorkloadView) autoscalerDetails(a autoscalingv1alpha1.DetectedAutoscaler) *scaling.Details {
	d, ok := v.AutoscalerDetails[scaling.DetailsKey(a.Kind, a.Name)]
	if !ok {
		return nil
	}
	if a.ManagedBy != "" {
		if so, ok := v.AutoscalerDetails[scaling.DetailsKey(autoscalingv1alpha1.AutoscalerKindScaledObject, a.ManagedBy)]; ok {
			d.Owner, d.Paused = so.Owner, so.Paused
		}
	}
	return &d
}

func verticalAutoscalers(detected []autoscalingv1alpha1.DetectedAutoscaler, policies map[string][]scaling.VPAPolicy) []scaling.VPA {
	var out []scaling.VPA
	for _, a := range detected {
		if a.Kind == autoscalingv1alpha1.AutoscalerKindVPA {
			out = append(out, scaling.VPA{Name: a.Name, UpdateMode: a.UpdateMode, Policies: policies[a.Name]})
		}
	}
	return out
}
