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
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/model"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.GPUReader = (*Client)(nil)

const (
	// gpuClustersWindow is how far back a cluster with GPUs is found.
	gpuClustersWindow = 7 * 24 * time.Hour
	gpuClustersStep   = time.Hour

	bytesPerMiB = 1 << 20

	resourceRequests = "kube_pod_container_resource_requests"
	initRequests     = "kube_pod_init_container_resource_requests"
	initInfo         = "kube_pod_init_container_info"
	podInfo          = "kube_pod_info"
	nodeCapacity     = "kube_node_status_capacity"
	nodeAllocatable  = "kube_node_status_allocatable"
	podPhase         = "kube_pod_status_phase"
)

// GetGPUClusters implements metrics.GPUReader. Without GPUs it is one query.
func (c *Client) GetGPUClusters(ctx context.Context) (*metrics.GPUClusters, error) {
	label := c.config.ClusterLabel
	if label != "" {
		// Checks the label itself; any cluster will do.
		if err := ValidateCluster(label, "any"); err != nil {
			return nil, err
		}
	}
	found, err := c.gpuSamples(ctx, gpuClustersQuery(label), c.gpuNow())
	if err != nil {
		return nil, fmt.Errorf("failed to find the clusters with GPUs: %w", err)
	}
	out := &metrics.GPUClusters{Names: []string{}}
	for _, s := range found {
		if name := s.Labels[label]; name != "" || label == "" {
			out.Names = append(out.Names, name)
		}
	}
	slices.Sort(out.Names)
	out.Names = slices.Compact(out.Names)
	if label == "" || len(found) == 0 {
		return out, nil
	}

	unlabelled, err := c.gpuSamples(ctx, gpuUnlabelledQuery(label), c.gpuNow())
	if err != nil {
		return nil, fmt.Errorf("failed to find series without the cluster label: %w", err)
	}
	for _, s := range unlabelled {
		out.Unlabelled = append(out.Unlabelled, s.Labels[metrics.GPULabelMetric])
	}
	slices.Sort(out.Unlabelled)
	return out, nil
}

func (c *Client) gpuNow() time.Time {
	return c.now().Truncate(metrics.GPUStep)
}

// GetGPUSnapshot implements metrics.GPUReader.
func (c *Client) GetGPUSnapshot(ctx context.Context, q metrics.GPUQuery) (*metrics.GPUSnapshot, error) {
	if err := ValidateCluster(c.config.ClusterLabel, q.Cluster); err != nil {
		return nil, err
	}
	return metrics.ReadGPUSnapshot(ctx, q, func(ctx context.Context, part metrics.GPUPart, scope metrics.GPUScope) ([]metrics.GPUSample, error) {
		var out []metrics.GPUSample
		for _, query := range newGPUQueries(c.config.ClusterLabel, scope).of(part) {
			samples, err := c.gpuSamples(ctx, query, scope.At)
			if err != nil {
				return nil, err
			}
			out = append(out, samples...)
		}
		return out, nil
	})
}

func (c *Client) gpuSamples(ctx context.Context, query string, at time.Time) ([]metrics.GPUSample, error) {
	result, warnings, _, err := c.api.Query(ctx, query, at)
	if err != nil {
		return nil, err
	}
	if len(warnings) > 0 {
		fmt.Printf("Prometheus query warnings: %v\n", warnings)
	}
	vector, ok := result.(model.Vector)
	if !ok {
		return nil, fmt.Errorf("unexpected result type: %T", result)
	}
	out := make([]metrics.GPUSample, len(vector))
	for i, s := range vector {
		labels := make(map[string]string, len(s.Metric))
		for name, value := range s.Metric {
			labels[string(name)] = string(value)
		}
		out[i] = metrics.GPUSample{Labels: labels, Value: float64(s.Value)}
	}
	return out, nil
}

// gpuQueries builds the queries of a snapshot. They all read series at the
// multiples of a step, also in the past, so that they agree on what existed.
type gpuQueries struct {
	// matcher selects the cluster; empty without a cluster label.
	matcher        string
	window, longer time.Duration
	namespaces     string
}

func newGPUQueries(clusterLabel string, scope metrics.GPUScope) gpuQueries {
	q := gpuQueries{window: scope.Window, longer: scope.Longer}
	if clusterLabel != "" {
		q.matcher = clusterLabel + "=" + promString(scope.Cluster)
	}
	if names := anyOf(scope.Namespaces); len(names) <= maxGPUNamespaceBytes {
		q.namespaces = "namespace=~" + promString(names)
	}
	return q
}

// maxGPUNamespaceBytes bounds the namespaces in a query, which has them up to
// six times. Above it the query reads every namespace.
const maxGPUNamespaceBytes = 2000

// of returns the queries of a part. Each stays below 16 KiB, VictoriaMetrics'
// default -search.maxQueryLen.
func (q gpuQueries) of(part metrics.GPUPart) []string {
	switch part {
	case metrics.GPUPartRequests:
		return []string{q.requests()}
	case metrics.GPUPartDevices:
		return []string{q.devices()}
	case metrics.GPUPartUsage:
		return []string{q.usage(), q.memory()}
	case metrics.GPUPartPods:
		return []string{q.pods()}
	case metrics.GPUPartLonger:
		return []string{q.shares(q.longer, metrics.GPULongerStep)}
	case metrics.GPUPartNodes:
		return []string{q.nodes()}
	case metrics.GPUPartNodePods:
		return []string{q.nodePods()}
	case metrics.GPUPartRoom:
		return []string{q.room()}
	case metrics.GPUPartOwners:
		return []string{q.owners()}
	case metrics.GPUPartStates:
		return []string{q.states()}
	}
	return nil
}

// gpuDCGMLabels identify a GPU, or a MIG instance, and the pod that holds it.
const gpuDCGMLabels = "gpu_namespace, gpu_pod, gpu_container, gpu_uuid, GPU_I_ID"

// gpuLabelNames are the names a label of the DCGM exporter can have. A scrape
// that doesn't honor the exporter's labels renames them to exported_*, and
// versions before 2.0 had *_name.
var gpuLabelNames = []struct {
	label string
	names []string
}{
	{metrics.GPULabelNamespace, []string{"exported_namespace", "pod_namespace", "namespace"}},
	{metrics.GPULabelPod, []string{"exported_pod", "pod_name", "pod"}},
	{metrics.GPULabelContainer, []string{"exported_container", "container_name", "container"}},
	{metrics.GPULabelUUID, []string{"UUID", "uuid"}},
}

// firstLabel sets label to the first of names that isn't empty. It only adds a
// label, so series that differ in the others stay apart.
func firstLabel(expr, label string, names ...string) string {
	return fmt.Sprintf(`label_replace(label_join(%s, "%[2]s", "/", "%[3]s"), "%[2]s", "$1", "%[2]s", "/*([^/]*).*")`,
		expr, label, strings.Join(names, `", "`))
}

func withLabel(expr, label, value string) string {
	return fmt.Sprintf(`label_replace(%s, "%s", "%s", "", "")`, expr, label, value)
}

// withMetric copies the name of the metric to a label that survives.
func withMetric(expr string) string {
	return fmt.Sprintf(`label_replace(%s, "%s", "$1", "__name__", "(.+)")`, expr, metrics.GPULabelMetric)
}

// oneOf selects the series of several metrics.
func oneOf(names ...string) string {
	return `__name__=~"` + strings.Join(names, "|") + `"`
}

// series selects series of the cluster.
func (q gpuQueries) series(metric string, matchers ...string) string {
	if q.matcher != "" {
		matchers = append([]string{q.matcher}, matchers...)
	}
	return metric + "{" + strings.Join(matchers, ", ") + "}"
}

// inNamespaces selects series of the cluster in the scope's namespaces.
func (q gpuQueries) inNamespaces(metric string, matchers ...string) string {
	if q.namespaces != "" {
		matchers = append(matchers, q.namespaces)
	}
	return q.series(metric, matchers...)
}

// dcgm selects DCGM series, with the labels of gpuDCGMLabels.
func (q gpuQueries) dcgm(metric string, matchers ...string) string {
	expr := q.series(metric, matchers...)
	for _, l := range gpuLabelNames {
		expr = firstLabel(expr, l.label, l.names...)
	}
	return expr
}

func (q gpuQueries) perDevice(metric string, matchers ...string) string {
	return "max by (" + gpuDCGMLabels + ") (" + q.dcgm(metric, matchers...) + ")"
}

// over returns the subquery of the steps in the period before the end. Whether
// the start is included differs between versions of Prometheus, so it isn't.
func over(period, step time.Duration) string {
	return fmt.Sprintf("[%ds:%ds]", int64(period/time.Second)-1, int64(step/time.Second))
}

func (q gpuQueries) steps() string { return over(q.window, metrics.GPUStep) }

// activity is how busy each GPU is, from 0 to 1: that of the graphics engine,
// else the coarser GPU utilization, which MIG instances don't have. The video
// engines aren't part of it and only count when they are busy, because alone
// they don't tell that a GPU is idle.
func (q gpuQueries) activity() string {
	const whole = `GPU_I_ID=""`
	engine := q.perDevice("", oneOf("DCGM_FI_PROF_GR_ENGINE_ACTIVE", "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"))
	util := q.perDevice("DCGM_FI_DEV_GPU_UTIL", whole) + " / 100 or " + q.perDevice("DCGM_FI_DEV_GPU_UTIL_RATIO", whole)
	video := q.perDevice("", oneOf("DCGM_FI_DEV_ENC_UTIL", "DCGM_FI_DEV_DEC_UTIL"), whole) + " / 100 or " +
		q.perDevice("", oneOf("DCGM_FI_DEV_ENC_UTIL_RATIO", "DCGM_FI_DEV_DEC_UTIL_RATIO"), whole)
	return fmt.Sprintf("max by (%s) (%s or %s)", gpuDCGMLabels,
		withLabel(engine+" or "+util, "gpu_part", "main"),
		withLabel(fmt.Sprintf("(%s) >= %g", video, metrics.GPUBusyShare), "gpu_part", "video"))
}

// memoryUsed and memoryTotal are in bytes. The total is the sum of its parts when
// the exporter doesn't report it.
func (q gpuQueries) memoryUsed() string {
	return fmt.Sprintf("(%s * %d or %s)",
		q.perDevice("DCGM_FI_DEV_FB_USED"), bytesPerMiB, q.perDevice("DCGM_FI_DEV_FB_USED_BYTES"))
}

func (q gpuQueries) memoryTotal() string {
	part := func(suffix string) string {
		names := []string{"DCGM_FI_DEV_FB_USED" + suffix, "DCGM_FI_DEV_FB_FREE" + suffix, "DCGM_FI_DEV_FB_RESERVED" + suffix}
		return fmt.Sprintf(`max by (%s, gpu_part) (label_replace(%s, "gpu_part", "$1", "__name__", "DCGM_FI_DEV_FB_([A-Z]+).*"))`,
			gpuDCGMLabels, q.dcgm("", oneOf(names...)))
	}
	parts := fmt.Sprintf("(%s * %d or %s)", part(""), bytesPerMiB, part("_BYTES"))
	return fmt.Sprintf("(%s or (sum by (%[2]s) %[3]s and count by (%[2]s) %[3]s > 1))",
		q.perDevice("DCGM_FI_DEV_FB_CAPACITY_BYTES"), gpuDCGMLabels, parts)
}

func (q gpuQueries) devices() string {
	labels := gpuDCGMLabels + ", GPU_I_PROFILE, modelName, gpu_host, vgpu, gpu_named, gpu_metric"
	series := withMetric(fmt.Sprintf(`label_join(%s, "%s", "", "exported_pod", "pod_name")`,
		firstLabel(q.dcgm("", oneOf(metrics.GPUDeviceMetrics...)), metrics.GPULabelHost, "Hostname", "hostname"), metrics.GPULabelNamed))
	at := fmt.Sprintf("(max by (%s) (%s) * 0 + time())%s", labels, series, q.steps())
	return withLabel("min_over_time("+at+")", metrics.GPULabelStat, metrics.GPUStatFirst) + " or " +
		withLabel("max_over_time("+at+")", metrics.GPULabelStat, metrics.GPUStatLast)
}

// shares counts the steps with activity and those at which the GPU was busy.
func (q gpuQueries) shares(period, step time.Duration) string {
	activity, steps := q.activity(), over(period, step)
	return withLabel("count_over_time(("+activity+")"+steps+")", metrics.GPULabelStat, metrics.GPUStatSteps) + " or " +
		withLabel(fmt.Sprintf("sum_over_time((%s >= bool %g)%s)", activity, metrics.GPUBusyShare, steps),
			metrics.GPULabelStat, metrics.GPUStatBusy)
}

func (q gpuQueries) usage() string {
	return q.shares(q.window, metrics.GPUStep) + " or " +
		withLabel("quantile_over_time(0.99, ("+q.activity()+")"+q.steps()+")", metrics.GPULabelStat, metrics.GPUStatP99)
}

func (q gpuQueries) memory() string {
	return withLabel("max_over_time("+q.memoryUsed()+q.steps()+")", metrics.GPULabelStat, metrics.GPUStatMemory) + " or " +
		withLabel("max_over_time("+q.memoryTotal()+q.steps()+")", metrics.GPULabelStat, metrics.GPUStatMemoryTotal)
}

func (q gpuQueries) pods() string {
	used := fmt.Sprintf(
		"count by (gpu_namespace, gpu_pod) (count by (gpu_namespace, gpu_pod, gpu_uuid, GPU_I_ID) (%s >= %g or %s > %g * %s))",
		q.activity(), metrics.GPUBusyShare, q.memoryUsed(), metrics.GPUIdleMemoryShare, q.memoryTotal())
	overlap := fmt.Sprintf(
		"count by (gpu_uuid, GPU_I_ID) (count by (gpu_uuid, GPU_I_ID, gpu_namespace, gpu_pod) (%s)) > 1",
		q.dcgm("", oneOf(metrics.GPUDeviceMetrics...)))
	return withLabel("max_over_time(("+used+")"+q.steps()+")", metrics.GPULabelStat, metrics.GPUStatUsed) + " or " +
		withLabel("count_over_time(("+overlap+")"+q.steps()+")", metrics.GPULabelStat, metrics.GPUStatOverlap)
}

const gpuResources = `resource=~"` + metrics.GPUResourceRegex + `"`

func (q gpuQueries) requests() string {
	return "max_over_time((max by (gpu_metric, namespace, pod, container, resource, node) (" +
		withMetric(q.series("", oneOf(resourceRequests, initRequests), gpuResources)) + "))" + q.steps() + ")"
}

// gpuNodes selects the names of the nodes with GPUs.
func (q gpuQueries) gpuNodes() string {
	return "max by (node) (" + q.series(nodeCapacity, gpuResources) + " > 0)"
}

func (q gpuQueries) nodes() string {
	onGPUNodes := " and on (node) " + q.gpuNodes()
	resources := fmt.Sprintf(`resource=~"cpu|memory|%s"`, metrics.GPUResourceRegex)
	info := func(at, offset string) string {
		return withLabel("max by (gpu_metric, node, provider_id, system_uuid) ("+
			withMetric(q.series("kube_node_info")+offset)+")"+onGPUNodes, metrics.GPULabelAt, at)
	}
	return strings.Join([]string{
		"max by (gpu_metric, node, resource) (" + withMetric(q.series("", oneOf(nodeCapacity, nodeAllocatable), resources)) + ")" + onGPUNodes,
		"max by (gpu_metric, node) (" + withMetric(q.series("kube_node_created")) + ")" + onGPUNodes,
		"max by (gpu_metric, node, " + strings.Join(metrics.GPUNodeLabels, ", ") + ") (" + withMetric(q.series("kube_node_labels")) + ")" + onGPUNodes,
		info(metrics.GPUAtNow, ""),
		info(metrics.GPUAtBefore, " offset "+formatDuration(metrics.GPUNodeOverlap)),
		`count_values("` + metrics.GPULabelCreated + `", ` + q.series("kube_namespace_created", `namespace="kube-system"`) + ")",
	}, " or ")
}

// activePods selects the pending and running pods. Finished ones are still
// reported, but don't hold what they requested.
func (q gpuQueries) activePods() string {
	return "max by (namespace, pod) (" + q.series(podPhase, `phase=~"Pending|Running"`) + " == 1)"
}

func (q gpuQueries) nodePods() string {
	selected := " and on (node) " + q.gpuNodes() + " and on (namespace, pod) " + q.activePods()
	pods := "max by (gpu_metric, namespace, pod, node, created_by_kind, created_by_name) (" +
		withMetric(q.series(podInfo)) + ")" + selected
	requests := fmt.Sprintf(
		"sum by (namespace, pod, node, resource) (max by (namespace, pod, container, node, resource) (%s))",
		q.series(resourceRequests, fmt.Sprintf(`resource=~"cpu|memory|%s"`, metrics.GPUResourceRegex)))
	init := "max by (gpu_metric, namespace, pod, container, resource, restart_policy) (" +
		withMetric(q.series("", oneOf(initRequests, initInfo), fmt.Sprintf(`resource=~"|cpu|memory|%s"`, metrics.GPUResourceRegex))) + ")"
	return pods + " or " + requests + selected + " or " + init + " and on (namespace, pod) (" + pods + ")"
}

// room counts what pods hold like the snapshot does. Only kube_pod_info tells the
// nodes of init containers.
func (q gpuQueries) room() string {
	const resources = `resource=~"cpu|memory"`
	allocatable := "max by (node, resource) (" + q.series(nodeAllocatable, resources) + ")"
	containers := "sum by (namespace, pod, node, resource) (max by (namespace, pod, container, node, resource) (" +
		q.series(resourceRequests, resources, `node!=""`) + "))"
	init := "max by (namespace, pod, container, resource) (" + q.series(initRequests, resources) + ")"
	isSidecar := " on (namespace, pod, container) " + q.series(initInfo, `restart_policy="Always"`)
	places := "max by (namespace, pod, node) (" + q.series(podInfo, `node!=""`) + ")"
	places = "(" + withLabel(places, "resource", "cpu") + " or " + withLabel(places, "resource", "memory") + ")"
	onNodes := func(amount string) string {
		return places + " * on (namespace, pod, resource) group_left () " + amount
	}
	most := "max by (namespace, pod, node, resource) (" + withLabel(containers, "gpu_part", "containers") + " or " +
		withLabel(onNodes("max by (namespace, pod, resource) ("+init+" unless"+isSidecar+")"), "gpu_part", "init") + ")"
	sidecars := onNodes("sum by (namespace, pod, resource) (" + init + " and" + isSidecar + ")")
	requested := "sum by (node, resource) ((" + withLabel(most, "gpu_part", "most") + " or " +
		withLabel(sidecars, "gpu_part", "sidecars") + ") and on (namespace, pod) " + q.activePods() + ")"
	return allocatable + " - (" + requested + " or " + allocatable + " * 0)" +
		" and on (node) " + q.series("kube_node_status_condition", `condition="Ready"`, `status="true"`) + " == 1" +
		" unless on (node) " + q.series("kube_node_spec_unschedulable") + " == 1" +
		" unless on (node) " + q.series("kube_node_spec_taint") +
		" unless on (node) " + q.gpuNodes()
}

func (q gpuQueries) owners() string {
	series := "(max by (gpu_metric, namespace, pod, replicaset, job_name, owner_kind, owner_name, owner_is_controller, created_by_kind, created_by_name) (" +
		withMetric(q.inNamespaces("", oneOf("kube_pod_owner", "kube_replicaset_owner", "kube_job_owner", podInfo))) + "))"
	query := "max_over_time(" + series + q.steps() + ")"
	if q.longer > 0 {
		query += " or max_over_time(" + series + over(q.longer, metrics.GPULongerStep) + ")"
	}
	return query
}

func (q gpuQueries) states() string {
	replicas := slices.Sorted(maps.Values(metrics.GPUReplicaMetrics))
	running := "(max by (namespace, pod) (" + q.inNamespaces(podPhase, `phase="Running"`) + " == 1) and on (namespace, pod) " +
		q.series("", oneOf(resourceRequests, initRequests), gpuResources) + ")"
	init := "(max by (gpu_metric, namespace, pod, container, node, restart_policy) (" +
		withMetric(q.inNamespaces("", oneOf(podInfo, initInfo))) + ") and on (namespace, pod) " +
		q.series(initRequests, gpuResources) + ")"
	return strings.Join([]string{
		"max by (gpu_metric, namespace, pod, deployment, statefulset, daemonset, replicaset) (" +
			withMetric(q.inNamespaces("", oneOf(append(replicas, "kube_pod_created")...))) + ")",
		"max by (gpu_metric, namespace, pod, phase) (" +
			withMetric(q.inNamespaces(podPhase, `phase=~"Pending|Running|Succeeded"`)+" == 1") + ")",
		withLabel("count_over_time("+running+q.steps()+")", metrics.GPULabelStat, metrics.GPUStatSteps),
		withLabel("max_over_time(("+running+" * 0 + time())"+q.steps()+")", metrics.GPULabelStat, metrics.GPUStatLast),
		"max_over_time(" + init + q.steps() + ")",
	}, " or ")
}

func gpuClustersQuery(label string) string {
	q, by := gpuQueries{}, ""
	if label != "" {
		by = " by (" + label + ")"
	}
	return "max_over_time((max" + by + " (" + strings.Join([]string{
		"max" + by + " (" + q.series("", oneOf(metrics.GPUDeviceMetrics...)) + ")",
		"max" + by + " (" + q.series(nodeCapacity, gpuResources) + " > 0)",
		"max" + by + " (" + q.series("", oneOf(resourceRequests, initRequests), gpuResources) + ")",
	}, " or ") + "))" + over(gpuClustersWindow, gpuClustersStep) + ")"
}

// gpuUnlabelledQuery finds the metrics that have series without the label.
func gpuUnlabelledQuery(label string) string {
	names := slices.Concat(metrics.GPUDeviceMetrics, metrics.GPUStateMetrics)
	return "count by (gpu_metric) (" + withMetric(`{`+oneOf(names...)+`, `+label+`=""}`) + ")"
}
