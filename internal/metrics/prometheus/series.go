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

package prometheus

import (
	"fmt"
	"regexp"

	"github.com/prometheus/common/model"
)

var vpaBoundRE = regexp.MustCompile("^" + vpaBoundMetrics + "$")

// WorkloadStateOf returns the state of the workload from the latest value of
// kube-state-metrics series, for backends without PromQL. It does what the
// snapshot query does: the caller selects the series of the workload, its pods
// and its namespace, without duplicates.
//
// It fails when the series don't tell whether an autoscaler scales the
// workload, or on what: lowering a request could then make it scale out.
func WorkloadStateOf(w Workload, series model.Vector) (*WorkloadState, error) {
	vector, err := snapshotOf(w, series)
	if err != nil {
		return nil, err
	}
	return parseSnapshot(vector), nil
}

// snapshotOf returns what the snapshot query returns for the series.
func snapshotOf(w Workload, series model.Vector) (model.Vector, error) {
	wl, err := workloadLabel(w.Kind)
	if err != nil {
		return nil, err
	}
	b := snapshotBuilder{
		active:     map[model.LabelValue]bool{},
		hpas:       map[model.LabelValue]bool{},
		hpaTargets: map[model.LabelValue]bool{},
		vpas:       map[model.LabelValue]bool{},
		containers: map[containerKey]*containerValues{},
	}
	for _, s := range series {
		b.index(w, s)
	}
	for _, s := range series {
		if err := b.add(s, wl, replicaMetrics[w.Kind]); err != nil {
			return nil, err
		}
	}
	return b.finish(), nil
}

type containerKey struct {
	source              string
	container, resource model.LabelValue
}

type containerValues struct {
	max, min model.SampleValue
	pods     map[model.LabelValue]bool
}

// snapshotBuilder turns series into the result of the snapshot query.
type snapshotBuilder struct {
	// active holds the pending and running pods.
	active map[model.LabelValue]bool
	// hpas and vpas tell for each autoscaler whether it targets the
	// workload; hpaTargets holds the HPAs with a target metric.
	hpas, hpaTargets, vpas map[model.LabelValue]bool
	containers             map[containerKey]*containerValues
	out                    model.Vector
}

const (
	hpaLabel = "horizontalpodautoscaler"
	vpaLabel = "verticalpodautoscaler"
)

// index collects what other series are joined with.
func (b *snapshotBuilder) index(w Workload, s *model.Sample) {
	m := s.Metric
	isTarget := func(kind, name model.LabelName) bool {
		return string(m[kind]) == w.Kind && string(m[name]) == w.Name
	}
	switch m[model.MetricNameLabel] {
	case "kube_pod_status_phase":
		if s.Value == 1 && (m["phase"] == "Pending" || m["phase"] == "Running") {
			b.active[m["pod"]] = true
		}
	case "kube_horizontalpodautoscaler_info":
		if m["scaletargetref_kind"] != "" && m["scaletargetref_name"] != "" {
			b.hpas[m[hpaLabel]] = isTarget("scaletargetref_kind", "scaletargetref_name")
		}
	case "kube_horizontalpodautoscaler_spec_target_metric":
		b.hpaTargets[m[hpaLabel]] = true
	case "kube_verticalpodautoscaler_labels":
		if isTarget("target_kind", "target_name") {
			b.vpas[m[vpaLabel]] = true
		}
	}
}

func (b *snapshotBuilder) emit(m model.Metric, source, agg string, v model.SampleValue) {
	m = m.Clone()
	m[sourceLabel] = model.LabelValue(source)
	if agg != "" {
		m[aggLabel] = model.LabelValue(agg)
	}
	b.out = append(b.out, &model.Sample{Metric: m, Value: v})
}

func (b *snapshotBuilder) add(s *model.Sample, workloadLabel, replicaMetric string) error {
	m, name := s.Metric, string(s.Metric[model.MetricNameLabel])
	if m[hpaLabel] != "" {
		return b.addHPA(s, name)
	}
	if m[vpaLabel] != "" {
		b.addVPA(s, name)
		return nil
	}
	isComputeResource := m["resource"] == ResourceTypeCPU || m["resource"] == ResourceTypeMemory
	switch name {
	case "kube_" + workloadLabel + "_created":
		b.emit(m, srcExists, "", s.Value)
	case replicaMetric:
		b.emit(m, srcReplicas, "", s.Value)
	case "kube_pod_container_info":
		b.addContainer(srcInfo, s)
	case "kube_pod_container_resource_requests":
		if isComputeResource {
			b.addContainer(srcRequests, s)
		}
	case "kube_pod_container_resource_limits":
		if isComputeResource {
			b.addContainer(srcLimits, s)
		}
	case "kube_pod_container_status_last_terminated_reason":
		if m["reason"] == "OOMKilled" {
			b.emit(m, srcOOM, "", s.Value)
		}
	case "kube_resourcequota":
		if m["type"] == "hard" {
			b.emit(m, srcQuota, "", s.Value)
		}
	case "kube_limitrange":
		if m["type"] == "Container" && isComputeResource {
			b.emit(m, srcLimitRng, "", s.Value)
		}
	}
	return nil
}

func (b *snapshotBuilder) addHPA(s *model.Sample, name string) error {
	hpa := s.Metric[hpaLabel]
	targetsWorkload, known := b.hpas[hpa]
	switch {
	case !known:
		return fmt.Errorf("the metrics don't tell which workload the HorizontalPodAutoscaler %s scales", hpa)
	case !targetsWorkload:
		return nil
	case !b.hpaTargets[hpa]:
		return fmt.Errorf("the metrics don't tell the target utilization of the HorizontalPodAutoscaler %s, which scales this workload", hpa)
	}
	switch name {
	case "kube_horizontalpodautoscaler_info":
		b.emit(s.Metric, srcHPA, "", s.Value)
	case "kube_horizontalpodautoscaler_labels":
		if s.Metric["label_scaledobject_keda_sh_name"] != "" {
			b.emit(s.Metric, srcKEDA, "", s.Value)
		}
	case "kube_horizontalpodautoscaler_spec_min_replicas":
		b.emit(s.Metric, srcHPAMin, "", s.Value)
	case "kube_horizontalpodautoscaler_spec_max_replicas":
		b.emit(s.Metric, srcHPAMax, "", s.Value)
	case "kube_horizontalpodautoscaler_spec_target_metric":
		b.emit(s.Metric, srcHPAMetric, "", s.Value)
		metric := s.Metric["metric_name"]
		if s.Metric["metric_target_type"] == "utilization" && (metric == ResourceTypeCPU || metric == ResourceTypeMemory) {
			b.emit(s.Metric, srcHPATarget, "", s.Value)
		}
	}
	return nil
}

func (b *snapshotBuilder) addVPA(s *model.Sample, name string) {
	if !b.vpas[s.Metric[vpaLabel]] {
		return
	}
	switch name {
	case "kube_verticalpodautoscaler_labels":
		b.emit(s.Metric, srcVPA, "", s.Value)
	case "kube_verticalpodautoscaler_spec_updatepolicy_updatemode":
		if s.Value == 1 {
			b.emit(s.Metric, srcVPAMode, "", s.Value)
		}
	default:
		if match := vpaBoundRE.FindStringSubmatch(name); match != nil {
			m := s.Metric.Clone()
			m[boundLabel] = model.LabelValue(match[1] + "allowed_" + match[2])
			b.emit(m, srcVPABound, "", s.Value)
		}
	}
}

func (b *snapshotBuilder) addContainer(source string, s *model.Sample) {
	pod, k := s.Metric["pod"], containerKey{source, s.Metric["container"], s.Metric["resource"]}
	if !b.active[pod] {
		return
	}
	v := b.containers[k]
	if v == nil {
		v = &containerValues{max: s.Value, min: s.Value, pods: map[model.LabelValue]bool{}}
		b.containers[k] = v
	}
	v.max, v.min = max(v.max, s.Value), min(v.min, s.Value)
	v.pods[pod] = true
}

func (b *snapshotBuilder) finish() model.Vector {
	b.emit(model.Metric{}, srcPods, "count", model.SampleValue(len(b.active)))
	for k, v := range b.containers {
		m := model.Metric{"container": k.container}
		if k.source != srcInfo {
			m["resource"] = k.resource
		}
		b.emit(m, k.source, aggMax, v.max)
		b.emit(m, k.source, aggMin, v.min)
		b.emit(m, k.source, "count", model.SampleValue(len(v.pods)))
	}
	return b.out
}
