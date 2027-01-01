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

package engine

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/workload"
)

// WorkloadSource selects where the controller reads workload state from.
type WorkloadSource string

const (
	// WorkloadSourceKubernetes reads workloads, quotas and autoscalers from the
	// Kubernetes API of the cluster the controller runs in.
	WorkloadSourceKubernetes WorkloadSource = "kubernetes"
	// WorkloadSourceMetrics reads them from kube-state-metrics series in the
	// metrics backend (metrics-only mode); the target cluster's API is not used.
	WorkloadSourceMetrics WorkloadSource = "metrics"
)

// ParseWorkloadSource validates the --workload-source flag value.
func ParseWorkloadSource(s string) (WorkloadSource, error) {
	switch WorkloadSource(s) {
	case WorkloadSourceKubernetes, WorkloadSourceMetrics:
		return WorkloadSource(s), nil
	}
	return "", fmt.Errorf("invalid workload source %q: must be %q or %q", s, WorkloadSourceKubernetes, WorkloadSourceMetrics)
}

const (
	// ConditionTypeOOMKilled reports OOM kills read from metrics.
	ConditionTypeOOMKilled = "OOMKilled"
	// ConditionTypeScalingPointShifted reports that new requests move the
	// scaling point of an HPA with a Utilization target.
	ConditionTypeScalingPointShifted = "ScalingPointShifted"

	// ReasonPodsDisagree is set when a workload's pods report different
	// requests or limits; write-back is skipped until the next analysis.
	ReasonPodsDisagree = "PodsDisagree"
	// ReasonSignalsUnavailable is set when the OOM kills could not be read.
	ReasonSignalsUnavailable = "SignalsUnavailable"
)

func (e *Engine) metricsOnly() bool {
	return e.WorkloadSource == WorkloadSourceMetrics
}

// reader reads workloads from the Kubernetes API, or finds out which kinds are
// supported without it.
func (e *Engine) reader() workload.Reader {
	reader := workload.Reader{Reader: e.Cluster, Autoscalers: e.APIReader}
	if !e.metricsOnly() {
		reader.TargetKinds = e.TargetKinds
	}
	return reader
}

// readWorkload reads the target's current resources, quota and autoscalers
// from the configured source. Errors wrapping workload.ErrNotFound mean the
// target is gone, workload.ErrInvalidTarget that spec.target must be changed,
// and workload.ErrForbidden that a permission is missing; others are read
// failures.
func (e *Engine) readWorkload(
	ctx context.Context,
	t *autoscalingv1alpha1.Tailoring,
	promClient metricsapi.Source,
	logger logr.Logger,
) (*workload.Target, *analysis.WorkloadView, error) {
	reader := e.reader()
	target, err := reader.Resolve(ctx, t.TargetIdentity())
	if err != nil {
		return nil, nil, err
	}
	if e.MetricsCluster != nil {
		target.Metrics.Cluster = e.MetricsCluster(target.Metrics.Cluster)
	}
	var view *analysis.WorkloadView
	if e.metricsOnly() {
		view, err = workload.ReadFromMetrics(ctx, promClient, t.TargetNamespace(), target.Metrics)
	} else {
		view, err = reader.ReadTarget(ctx, promClient, target, logger)
	}
	return target, view, err
}

// setWorkloadStatus records the detected autoscalers and OOM kills.
func (e *Engine) setWorkloadStatus(t *autoscalingv1alpha1.Tailoring, view *analysis.WorkloadView) {
	t.Status.Autoscalers = view.Autoscalers
	t.Status.VPADetected = false
	for _, a := range view.Autoscalers {
		if a.Kind == autoscalingv1alpha1.AutoscalerKindVPA {
			t.Status.VPADetected = true
		}
	}
	if !e.metricsOnly() {
		return
	}
	t.Status.OOMKilledContainers = view.OOMKilled
	if len(view.OOMKilled) > 0 {
		e.setCondition(t, ConditionTypeOOMKilled, metav1.ConditionTrue, "LastTerminationOOMKilled",
			fmt.Sprintf("Last termination of %s was an OOM kill; memory is not lowered below the current values",
				strings.Join(view.OOMKilled, ", ")))
	} else {
		e.setCondition(t, ConditionTypeOOMKilled, metav1.ConditionFalse, "NoOOMKills", "No OOM kill reported for the target's pods")
	}
}

// assumedKeptBy returns the ScaledObjects whose triggers a raw write-back
// rescales with the requests, for analyses without a write-back result.
func assumedKeptBy(t *autoscalingv1alpha1.Tailoring) map[string]bool {
	if t.Spec.WriteBack.Type != autoscalingv1alpha1.WriteBackTypeRaw {
		return nil
	}
	kept := map[string]bool{}
	for _, a := range t.Status.Autoscalers {
		if a.Kind == autoscalingv1alpha1.AutoscalerKindScaledObject {
			kept[a.Name] = true
		}
	}
	return kept
}

// setScalingPointCondition flags HPAs whose Utilization targets are relative
// to requests the recommendation changes. keptBy names ScaledObjects whose
// triggers were rescaled in Git, so their HPAs keep the scaling point.
func (e *Engine) setScalingPointCondition(
	t *autoscalingv1alpha1.Tailoring,
	recs []strategy.Recommendation,
	current map[string]autoscalingv1alpha1.ResourceRequirements,
	keptBy map[string]bool,
) {
	hasHPA, fixed := false, true
	for i := range t.Status.Autoscalers {
		if a := &t.Status.Autoscalers[i]; a.Kind == autoscalingv1alpha1.AutoscalerKindHPA {
			hasHPA, fixed = true, fixed && writeback.FixedReplicas(a)
		}
	}
	if !hasHPA {
		meta.RemoveStatusCondition(&t.Status.Conditions, ConditionTypeScalingPointShifted)
		return
	}

	updates := make([]writer.ResourceUpdate, 0, len(recs))
	cur := map[string]*writer.ResourceValues{}
	for _, rec := range recs {
		updates = append(updates, writer.ResourceUpdate{
			ContainerName: rec.ContainerName,
			Requests:      &writer.ResourceValues{CPU: rec.Requests.CPU, Memory: rec.Requests.Memory},
		})
		if c := current[rec.ContainerName]; c.Requests != nil {
			cur[rec.ContainerName] = &writer.ResourceValues{CPU: c.Requests.CPU, Memory: c.Requests.Memory}
		}
	}
	aligned := alignedResources(t)
	changed := writeback.WithoutResources(writeback.ChangedRequests(updates, cur), slices.Concat(aligned, convertedResources(t)))
	shifted := writeback.ShiftedHPAs(t.Status.Autoscalers, changed, keptBy)
	sized := "The " + strings.Join(aligned, "/") + " requests are sized so the HPA Utilization target matches the typical per-pod usage at the typical replica count"
	moves := writeback.AlignedShift(aligned, updates, cur)
	if len(shifted) == 0 {
		switch {
		case fixed:
			e.setCondition(t, ConditionTypeScalingPointShifted, metav1.ConditionFalse, "ScalingPointKept",
				"The minimum and maximum number of replicas are the same, so the targets of the HPA have no effect")
			return
		case len(aligned) > 0 && moves != "":
			e.setCondition(t, ConditionTypeScalingPointShifted, metav1.ConditionTrue, "SizedForUtilizationTarget", sized+". "+moves)
			return
		case len(aligned) > 0:
			e.setCondition(t, ConditionTypeScalingPointShifted, metav1.ConditionFalse, "SizedForUtilizationTarget", sized+". They don't change")
			return
		}
		e.setCondition(t, ConditionTypeScalingPointShifted, metav1.ConditionFalse, "ScalingPointKept",
			"No HPA Utilization target depends on a changed request")
		return
	}
	names := make([]string, 0, len(shifted))
	for name, res := range shifted {
		names = append(names, fmt.Sprintf("%s (%s)", name, strings.Join(res, "/")))
	}
	sort.Strings(names)
	message := "HPA " + strings.Join(names, ", ") + ": Utilization targets are relative to requests; the recommended requests shift the scaling point"
	if moves != "" {
		message += ". " + moves
	}
	e.setCondition(t, ConditionTypeScalingPointShifted, metav1.ConditionTrue, "UtilizationRelativeToRequests", message)
}
