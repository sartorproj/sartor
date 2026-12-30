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

package metrics

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

// GPULongerStep is the resolution of GPUUsage.LongerBusyShare.
const GPULongerStep = time.Hour

// GPUPart is one part of what a source reads for a GPUSnapshot. Every part is a
// list of samples whose labels are named like those of kube-state-metrics, or
// GPULabel* for what the DCGM exporter reports, because its label names depend on
// how it is configured and scraped. GPULabelMetric tells which metric it is from
// where a part has several.
type GPUPart string

const (
	// GPUPartRequests are the GPU requests of containers and init containers at
	// any step in the window, by namespace, pod, container, resource and node,
	// which those of init containers don't have.
	GPUPartRequests GPUPart = "requests"
	// GPUPartDevices are the first and last step (GPUStatFirst, GPUStatLast) with
	// a sample of each GPU and metric, by all GPULabel*.
	GPUPartDevices GPUPart = "devices"
	// GPUPartUsage is how each pod used each GPU: GPUStatSteps with activity,
	// GPUStatBusy, GPUStatP99, GPUStatMemory and GPUStatMemoryTotal.
	GPUPartUsage GPUPart = "usage"
	// GPUPartPods is the most GPUs each pod used at a time (GPUStatUsed), and at
	// how many steps several pods had a sample of the same GPU
	// (GPUStatOverlap, by GPULabelUUID and GPULabelInstance).
	GPUPartPods GPUPart = "pods"
	// GPUPartLonger is GPUStatSteps and GPUStatBusy of GPUPartUsage over
	// GPUScope.Longer, every GPULongerStep.
	GPUPartLonger GPUPart = "longer"
	// GPUPartNodes are kube_node_status_capacity, kube_node_status_allocatable,
	// kube_node_created, kube_node_info and kube_node_labels of the nodes with
	// GPUs. GPULabelAt of kube_node_info tells whether a series exists now
	// (GPUAtNow) or did GPUNodeOverlap ago (GPUAtBefore). The samples with
	// GPULabelCreated hold the creation times of the namespace kube-system.
	GPUPartNodes GPUPart = "nodes"
	// GPUPartNodePods are the pending and running pods on those nodes, with the
	// labels of kube_pod_info, and the requests of their containers by namespace,
	// pod and resource. Those of init containers are also by container, without
	// the node, next to kube_pod_init_container_info.
	GPUPartNodePods GPUPart = "nodePods"
	// GPUPartRoom is what is free on the nodes without GPUs that take any pod, by
	// node and resource.
	GPUPartRoom GPUPart = "room"
	// GPUPartOwners are kube_pod_info, kube_pod_owner, kube_replicaset_owner and
	// kube_job_owner in GPUScope.Namespaces over the window and Longer.
	GPUPartOwners GPUPart = "owners"
	// GPUPartStates are kube_pod_status_phase, kube_pod_created and the desired
	// replicas of workloads in GPUScope.Namespaces. The samples with GPULabelStat
	// tell, by namespace and pod, at how many steps the pods with GPU requests ran
	// (GPUStatSteps) and at which one last (GPUStatLast). For the pods whose init
	// containers request GPUs there are also kube_pod_info and
	// kube_pod_init_container_info at any step in the window.
	GPUPartStates GPUPart = "states"
)

// Labels of the samples of a GPUPart that don't come from kube-state-metrics.
const (
	GPULabelNamespace = "gpu_namespace"
	GPULabelPod       = "gpu_pod"
	GPULabelContainer = "gpu_container"
	GPULabelUUID      = "gpu_uuid"
	GPULabelInstance  = "GPU_I_ID"
	GPULabelProfile   = "GPU_I_PROFILE"
	GPULabelModel     = "modelName"
	GPULabelHost      = "gpu_host"
	GPULabelVGPU      = "vgpu"
	// GPULabelNamed is set when the exporter names the pod in a label that
	// can't be that of its own pod.
	GPULabelNamed = "gpu_named"
	// GPULabelMetric is the name of the metric.
	GPULabelMetric  = "gpu_metric"
	GPULabelStat    = "gpu_stat"
	GPULabelAt      = "gpu_at"
	GPULabelCreated = "gpu_created"
)

// Values of GPULabelStat and GPULabelAt.
const (
	GPUStatSteps       = "steps"
	GPUStatFirst       = "first"
	GPUStatLast        = "last"
	GPUStatBusy        = "busy"
	GPUStatP99         = "p99"
	GPUStatMemory      = "memory"
	GPUStatMemoryTotal = "memoryTotal"
	GPUStatUsed        = "used"
	GPUStatOverlap     = "overlap"

	GPUAtNow    = "now"
	GPUAtBefore = "before"
)

// GPUNodeOverlap is how long a node name must have two machines to tell that the
// series are those of several clusters. A replaced node has two for a few minutes.
const GPUNodeOverlap = 10 * time.Minute

// Names of the metrics that are read for GPUs.
const (
	GPUResourceRegex = "nvidia_com_(gpu|gpu_shared|mig_.+)"

	gpuEngineMetrics = "DCGM_FI_PROF_GR_ENGINE_"
	gpuUtilMetrics   = "DCGM_FI_DEV_GPU_UTIL"

	metricNodeCapacity    = "kube_node_status_capacity"
	metricNodeAllocatable = "kube_node_status_allocatable"
	metricNodeCreated     = "kube_node_created"
	metricNodeInfo        = "kube_node_info"
	metricNodeLabels      = "kube_node_labels"
	metricPodInfo         = "kube_pod_info"
	metricPodPhase        = "kube_pod_status_phase"
	metricPodCreated      = "kube_pod_created"
	metricPodOwner        = "kube_pod_owner"
	metricReplicaSetOwner = "kube_replicaset_owner"
	metricJobOwner        = "kube_job_owner"
	metricRequests        = "kube_pod_container_resource_requests"
	metricInitRequests    = "kube_pod_init_container_resource_requests"
	metricInitInfo        = "kube_pod_init_container_info"
)

// GPUDeviceMetrics are the DCGM metrics that tell that a GPU is measured, with the
// names from before and since version 4.9.0 of the exporter.
var GPUDeviceMetrics = []string{
	"DCGM_FI_PROF_GR_ENGINE_ACTIVE", "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO",
	"DCGM_FI_DEV_GPU_UTIL", "DCGM_FI_DEV_GPU_UTIL_RATIO",
	"DCGM_FI_DEV_FB_USED", "DCGM_FI_DEV_FB_USED_BYTES",
}

// GPUStateMetrics are the kube-state-metrics metrics that are read for GPUs.
var GPUStateMetrics = []string{
	metricNodeCapacity, metricNodeAllocatable, metricNodeCreated, metricNodeInfo, metricNodeLabels,
	metricPodInfo, metricPodPhase, metricPodCreated,
	metricPodOwner, metricReplicaSetOwner, metricJobOwner, metricRequests, metricInitRequests, metricInitInfo,
}

// GPUReplicaMetrics are the metrics of the desired replicas by kind of workload.
var GPUReplicaMetrics = map[string]string{
	KindDeployment:  "kube_deployment_spec_replicas",
	KindStatefulSet: "kube_statefulset_replicas",
	KindDaemonSet:   "kube_daemonset_status_desired_number_scheduled",
	kindReplicaSet:  "kube_replicaset_spec_replicas",
}

// GPUNodeLabels are the labels of kube_node_labels that are read.
var GPUNodeLabels = append([]string{labelInstanceType, labelRegion, labelProduct, labelGPUCount, labelReplicas, labelSharing}, nodePoolLabels...)

const (
	labelInstanceType = "label_node_kubernetes_io_instance_type"
	labelRegion       = "label_topology_kubernetes_io_region"
	labelProduct      = "label_nvidia_com_gpu_product"
	labelGPUCount     = "label_nvidia_com_gpu_count"
	labelReplicas     = "label_nvidia_com_gpu_replicas"
	labelSharing      = "label_nvidia_com_gpu_sharing_strategy"
)

var nodePoolLabels = []string{
	"label_eks_amazonaws_com_nodegroup", "label_karpenter_sh_nodepool",
	"label_cloud_google_com_gke_nodepool", "label_kubernetes_azure_com_agentpool",
}

const (
	phasePending   = "Pending"
	phaseRunning   = "Running"
	phaseSucceeded = "Succeeded"

	kindReplicaSet = "ReplicaSet"
	kindPod        = "Pod"
	kindNode       = "Node"

	// minGPUSteps is at how many steps something must be seen to count, because
	// the last sample of a pod is still visible when the next one starts.
	minGPUSteps = 3
	// GPUReadFailed starts the detail of a problem with a query that failed.
	GPUReadFailed = "query failed: "

	// maxNamedInProblem bounds the names in GPUProblem.Detail.
	maxNamedInProblem = 5
)

// GPUSample is a sample of a GPUPart.
type GPUSample struct {
	Labels map[string]string
	Value  float64
}

// GPUScope is what a GPUPart is read for.
type GPUScope struct {
	Cluster string
	// At is the time of the snapshot, a multiple of GPUStep. The steps are the
	// multiples of GPUStep after At-Window until At.
	At             time.Time
	Window, Longer time.Duration
	// Namespaces restricts GPUPartOwners and GPUPartStates, sorted.
	Namespaces []string
}

// Validate checks the periods of the query.
func (q GPUQuery) Validate() error {
	switch {
	case q.Now.IsZero():
		return errors.New("the end of the period is required")
	case q.Window < GPUStep:
		return fmt.Errorf("window %s must be at least %s", q.Window, GPUStep)
	case q.Longer != 0 && q.Longer <= q.Window:
		return fmt.Errorf("the longer period %s must be longer than the window %s", q.Longer, q.Window)
	}
	return nil
}

// ReadGPUSnapshot builds the snapshot of a cluster from the parts that read
// returns. All sources share it, so they only differ in how they query.
//
// The snapshot is that of the last multiple of GPUStep before q.Now, so that all
// parts describe the same time. Without GPUs only three parts are read. A part
// that can't be read is a problem whose detail starts with GPUReadFailed.
func ReadGPUSnapshot(
	ctx context.Context, q GPUQuery, read func(context.Context, GPUPart, GPUScope) ([]GPUSample, error),
) (*GPUSnapshot, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	b := &gpuBuilder{
		scope: GPUScope{Cluster: q.Cluster, At: q.Now.UTC().Truncate(GPUStep), Window: q.Window, Longer: q.Longer},
		pods:  map[gpuPodKey]*gpuPod{}, devices: map[gpuDeviceKey]*gpuDevice{}, nodes: map[string]*gpuNode{},
		longer: map[gpuPodKey]*gpuShare{}, room: map[string]*CPUMemory{}, clusterAges: map[string]bool{},
		owners: map[gpuObject]gpuOwner{}, phases: map[gpuPodKey]string{}, created: map[gpuPodKey]int64{},
		replicas: map[gpuObject]int32{}, failed: map[GPUPart]error{}, nodeInit: map[gpuPodKey]*gpuInitContainers{},
	}
	b.out = &GPUSnapshot{
		Cluster: q.Cluster, CollectedAt: b.scope.At, WindowSeconds: int64(q.Window / time.Second),
		Nodes: []GPUNode{}, Room: []NodeRoom{}, Workloads: []GPUWorkload{},
	}
	b.read = func(part GPUPart, add func(GPUSample)) {
		if ctx.Err() != nil {
			return
		}
		samples, err := read(ctx, part, b.scope)
		if err != nil {
			b.failed[part] = err
			return
		}
		for _, s := range samples {
			if !math.IsNaN(s.Value) && !math.IsInf(s.Value, 0) {
				add(s)
			}
		}
	}
	b.collect()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(b.failed) > 0 && len(b.pods) == 0 && len(b.nodes) == 0 && len(b.devices) == 0 {
		return nil, fmt.Errorf("failed to read the GPUs: %w", errors.Join(b.errors()...))
	}
	b.build()
	return b.out, nil
}

type (
	gpuPodKey struct{ namespace, name string }
	// gpuObject is a workload or an owner in the cluster.
	gpuObject struct{ namespace, kind, name string }
	gpuOwner  struct {
		kind, name string
		// rank tells how much the source of the owner is to be trusted.
		rank int
	}
	gpuDeviceKey struct {
		pod                       gpuPodKey
		container, uuid, instance string
	}
	gpuShare struct{ steps, busy float64 }
	// gpuPeriod is the first and last step with a sample; zero when there is none.
	gpuPeriod struct{ first, last int64 }
)

type gpuPod struct {
	key gpuPodKey
	// nodes are where the pod ran. A pod of a StatefulSet can have several.
	nodes    map[string]bool
	requests map[string]map[string]int32 // devices by container and resource
	init     gpuInitContainers
	steps    int64 // how many steps the pod ran
	last     int64 // the last of them
	used     float64
	devices  []*gpuDevice
}

type gpuDevice struct {
	gpuDeviceKey
	profile, model, host string
	named, shared        bool
	engine, util, any    gpuPeriod
	gpuShare
	p99, memory, memoryTotal float64
}

type gpuNode struct {
	name                  string
	capacity, allocatable map[string]float64
	created               int64
	labels                map[string]string
	ids                   map[string]map[string]bool // values of GPULabelAt by ID
	pods                  map[gpuPodKey]*gpuNodePod
}

type gpuNodePod struct {
	// listed tells that kube_pod_info has the pod. Without that metric it is
	// unknown which pods without requests are on the node.
	listed   bool
	requests map[string]float64 // of its containers, by resource
}

// gpuInitContainers are the init containers of a pod that request something.
type gpuInitContainers struct {
	requests map[string]map[string]float64 // by container and resource
	sidecars map[string]bool
}

type gpuBuilder struct {
	scope  GPUScope
	read   func(GPUPart, func(GPUSample))
	failed map[GPUPart]error
	out    *GPUSnapshot

	// hasRequests tells that kube-state-metrics reports GPU requests.
	hasRequests bool
	pods        map[gpuPodKey]*gpuPod
	devices     map[gpuDeviceKey]*gpuDevice
	longer      map[gpuPodKey]*gpuShare
	nodes       map[string]*gpuNode
	nodeInit    map[gpuPodKey]*gpuInitContainers // of the pods on nodes
	room        map[string]*CPUMemory
	clusterAges map[string]bool
	// owners holds those of pods, ReplicaSets and Jobs.
	owners   map[gpuObject]gpuOwner
	phases   map[gpuPodKey]string
	created  map[gpuPodKey]int64
	replicas map[gpuObject]int32
}

func (b *gpuBuilder) errors() []error {
	out := make([]error, 0, len(b.failed))
	for _, part := range slices.Sorted(maps.Keys(b.failed)) {
		out = append(out, b.failed[part])
	}
	return out
}

// collect reads the parts. The later ones depend on what the first ones found.
func (b *gpuBuilder) collect() {
	b.read(GPUPartRequests, b.addRequest)
	b.read(GPUPartDevices, b.addDevice)
	b.read(GPUPartNodes, b.addNode)
	if len(b.pods) == 0 && len(b.devices) == 0 && len(b.nodes) == 0 {
		return
	}
	if len(b.nodes) > 0 {
		b.read(GPUPartNodePods, b.addNodePod)
		b.read(GPUPartRoom, b.addRoom)
	}

	namespaces := map[string]bool{}
	for key := range b.pods {
		namespaces[key.namespace] = true
	}
	for key := range b.devices {
		if key.pod.name != "" {
			namespaces[key.pod.namespace] = true
		}
	}
	if len(namespaces) > 0 {
		b.scope.Namespaces = slices.Sorted(maps.Keys(namespaces))
		b.read(GPUPartStates, b.addState)
	}
	for _, n := range b.nodes {
		for key := range n.pods {
			namespaces[key.namespace] = true
		}
	}
	if len(namespaces) > 0 {
		b.scope.Namespaces = slices.Sorted(maps.Keys(namespaces))
		b.read(GPUPartOwners, b.addOwner)
	}

	// The devices are assigned to pods first, because GPUPartPods has no other
	// way to tell the exporter's own pod from the others.
	b.assignDevices()
	if len(b.devices) > 0 {
		b.read(GPUPartUsage, b.addUsage)
		b.read(GPUPartPods, b.addPodUsage)
		if b.scope.Longer > 0 {
			b.read(GPUPartLonger, b.addLonger)
		}
	}
}

func (b *gpuBuilder) pod(key gpuPodKey) *gpuPod {
	p := b.pods[key]
	if p == nil {
		p = &gpuPod{key: key, nodes: map[string]bool{}, requests: map[string]map[string]int32{}}
		b.pods[key] = p
	}
	return p
}

func kubePod(labels map[string]string) gpuPodKey {
	return gpuPodKey{labels["namespace"], labels["pod"]}
}

func (b *gpuBuilder) addRequest(s GPUSample) {
	key := kubePod(s.Labels)
	if key.name == "" {
		return
	}
	resource := gpuResourceName(s.Labels["resource"])
	if resource == "" || s.Value < 1 {
		return
	}
	b.hasRequests = true
	p, container := b.pod(key), s.Labels["container"]
	if s.Labels[GPULabelMetric] == metricInitRequests {
		p.init.add(s)
		return
	}
	if p.requests[container] == nil {
		p.requests[container] = map[string]int32{}
	}
	p.requests[container][resource] = max(p.requests[container][resource], toInt32(s.Value))
	if node := s.Labels["node"]; node != "" {
		p.nodes[node] = true
	}
}

// hasRequests reports whether a container of the pod requests GPUs.
func (p *gpuPod) hasRequests() bool { return len(p.requests) > 0 || len(p.init.requests) > 0 }

func (c *gpuInitContainers) add(s GPUSample) {
	container, resource := s.Labels["container"], s.Labels["resource"]
	if s.Labels[GPULabelMetric] == metricInitInfo {
		if s.Labels["restart_policy"] == "Always" {
			if c.sidecars == nil {
				c.sidecars = map[string]bool{}
			}
			c.sidecars[container] = true
		}
		return
	}
	if c.requests == nil {
		c.requests = map[string]map[string]float64{}
	}
	if c.requests[container] == nil {
		c.requests[container] = map[string]float64{}
	}
	resource = cmp.Or(gpuResourceName(resource), resource)
	c.requests[container][resource] = max(c.requests[container][resource], s.Value)
}

// addTo turns the requests of the containers, by resource, into what the pod
// holds for its whole life. Sidecars run next to the containers. The other init
// containers run one by one before them, so only the largest can need more. All
// sidecars count next to it: which of them start later isn't reported.
func (c *gpuInitContainers) addTo(containers map[string]float64) {
	sidecars, largest := map[string]float64{}, map[string]float64{}
	for container, requests := range c.requests {
		for resource, v := range requests {
			if c.sidecars[container] {
				sidecars[resource] += v
			} else {
				largest[resource] = max(largest[resource], v)
			}
		}
	}
	for resource, v := range largest {
		containers[resource] = max(containers[resource], v)
	}
	for resource, v := range sidecars {
		containers[resource] += v
	}
}

func deviceKey(labels map[string]string) gpuDeviceKey {
	return gpuDeviceKey{
		gpuPodKey{labels[GPULabelNamespace], labels[GPULabelPod]},
		labels[GPULabelContainer], labels[GPULabelUUID], labels[GPULabelInstance],
	}
}

func (b *gpuBuilder) addDevice(s GPUSample) {
	key := deviceKey(s.Labels)
	d := b.devices[key]
	if d == nil {
		d = &gpuDevice{gpuDeviceKey: key}
		b.devices[key] = d
	}
	at := int64(s.Value)
	d.any.add(s.Labels[GPULabelStat], at)
	metric := s.Labels[GPULabelMetric]
	switch {
	case strings.HasPrefix(metric, gpuEngineMetrics):
		d.engine.add(s.Labels[GPULabelStat], at)
	case strings.HasPrefix(metric, gpuUtilMetrics) && key.instance == "":
		d.util.add(s.Labels[GPULabelStat], at)
	}
	d.profile = cmp.Or(s.Labels[GPULabelProfile], d.profile)
	d.model = cmp.Or(s.Labels[GPULabelModel], d.model)
	d.host = cmp.Or(s.Labels[GPULabelHost], d.host)
	d.shared = d.shared || s.Labels[GPULabelVGPU] != ""
	d.named = d.named || s.Labels[GPULabelNamed] != ""
}

func (p *gpuPeriod) add(stat string, at int64) {
	switch stat {
	case GPUStatFirst:
		if p.first == 0 || at < p.first {
			p.first = at
		}
	case GPUStatLast:
		p.last = max(p.last, at)
	}
}

// onlyEngine reports whether the activity is that of the engine at all times, and
// not GPU utilization before or after it.
func (d *gpuDevice) onlyEngine() bool {
	step := int64(GPUStep / time.Second)
	return d.engine.last != 0 && (d.util.last == 0 ||
		d.engine.first <= d.util.first+step && d.engine.last >= d.util.last-step)
}

func (b *gpuBuilder) addUsage(s GPUSample) {
	d := b.devices[deviceKey(s.Labels)]
	if d == nil {
		return
	}
	switch s.Labels[GPULabelStat] {
	case GPUStatSteps:
		d.steps = s.Value
	case GPUStatBusy:
		d.busy = s.Value
	case GPUStatP99:
		d.p99 = min(max(s.Value, 0), 1)
	case GPUStatMemory:
		d.memory = s.Value
	case GPUStatMemoryTotal:
		d.memoryTotal = s.Value
	}
}

func (b *gpuBuilder) addPodUsage(s GPUSample) {
	switch s.Labels[GPULabelStat] {
	case GPUStatUsed:
		if p := b.pods[deviceKey(s.Labels).pod]; p != nil {
			p.used = s.Value
		}
	case GPUStatOverlap:
		if s.Value < minGPUSteps {
			return
		}
		for key, d := range b.devices {
			if key.uuid == s.Labels[GPULabelUUID] && key.instance == s.Labels[GPULabelInstance] {
				d.shared = true
			}
		}
	}
}

func (b *gpuBuilder) addLonger(s GPUSample) {
	key := deviceKey(s.Labels).pod
	if b.longer[key] == nil {
		b.longer[key] = &gpuShare{}
	}
	switch s.Labels[GPULabelStat] {
	case GPUStatSteps:
		b.longer[key].steps += s.Value
	case GPUStatBusy:
		b.longer[key].busy += s.Value
	}
}

// assignDevices gives the pods their GPUs. GPUs that no pod holds stay without
// one.
func (b *gpuBuilder) assignDevices() {
	for key, d := range b.devices {
		if key.pod.name == "" || !d.named && b.isExporter(key) {
			continue
		}
		p := b.pod(key.pod)
		p.devices = append(p.devices, d)
	}
}

// isExporter reports whether the pod of a GPU is the exporter's own. Series of a
// GPU without a pod have its labels, unless the scrape honors those of the
// exporter.
//
// Requests alone don't tell: a resource claim assigns a GPU without one.
func (b *gpuBuilder) isExporter(key gpuDeviceKey) bool {
	if p := b.pods[key.pod]; p != nil && p.hasRequests() {
		return false
	}
	owner := b.owners[gpuObject{key.pod.namespace, kindPod, key.pod.name}].kind
	return strings.Contains(key.pod.name, "dcgm-exporter") || strings.Contains(key.container, "dcgm-exporter") ||
		owner == KindDaemonSet || b.hasRequests && (owner == "" || owner == kindNode)
}

func (b *gpuBuilder) addNode(s GPUSample) {
	if created := s.Labels[GPULabelCreated]; created != "" {
		b.clusterAges[created] = true
		return
	}
	name := s.Labels["node"]
	if name == "" {
		return
	}
	n := b.nodes[name]
	if n == nil {
		n = &gpuNode{
			name: name, capacity: map[string]float64{}, allocatable: map[string]float64{},
			labels: map[string]string{}, ids: map[string]map[string]bool{}, pods: map[gpuPodKey]*gpuNodePod{},
		}
		b.nodes[name] = n
	}
	switch s.Labels[GPULabelMetric] {
	case metricNodeCapacity:
		n.capacity[s.Labels["resource"]] = s.Value
	case metricNodeAllocatable:
		n.allocatable[s.Labels["resource"]] = s.Value
	case metricNodeCreated:
		n.created = max(n.created, int64(s.Value))
	case metricNodeInfo:
		if id := cmp.Or(s.Labels["provider_id"], s.Labels["system_uuid"]); id != "" {
			if n.ids[id] == nil {
				n.ids[id] = map[string]bool{}
			}
			n.ids[id][s.Labels[GPULabelAt]] = true
		}
	case metricNodeLabels:
		for _, label := range GPUNodeLabels {
			if v := s.Labels[label]; v != "" {
				n.labels[label] = v
			}
		}
	}
}

func (b *gpuBuilder) addNodePod(s GPUSample) {
	key := kubePod(s.Labels)
	if metric := s.Labels[GPULabelMetric]; metric == metricInitRequests || metric == metricInitInfo {
		if b.nodeInit[key] == nil {
			b.nodeInit[key] = &gpuInitContainers{}
		}
		b.nodeInit[key].add(s)
		return
	}
	n := b.nodes[s.Labels["node"]]
	if n == nil || key.name == "" {
		return
	}
	p := n.pods[key]
	if p == nil {
		p = &gpuNodePod{requests: map[string]float64{}}
		n.pods[key] = p
	}
	if s.Labels[GPULabelMetric] == metricPodInfo {
		p.listed = true
		b.addOwner(s)
		return
	}
	resource := s.Labels["resource"]
	p.requests[cmp.Or(gpuResourceName(resource), resource)] = s.Value
}

func (b *gpuBuilder) addRoom(s GPUSample) {
	node := s.Labels["node"]
	if node == "" || b.nodes[node] != nil {
		return
	}
	if b.room[node] == nil {
		b.room[node] = &CPUMemory{}
	}
	switch s.Labels["resource"] {
	case ResourceTypeCPU:
		b.room[node].CPUCores = max(s.Value, 0)
	case ResourceTypeMemory:
		b.room[node].MemoryBytes = max(toInt64(s.Value), 0)
	}
}

// addOwner keeps the most trusted owner: the controller, then any other owner,
// then the one of kube_pod_info.
func (b *gpuBuilder) addOwner(s GPUSample) {
	namespace := s.Labels["namespace"]
	object := gpuObject{namespace, kindPod, s.Labels["pod"]}
	owner := gpuOwner{s.Labels["owner_kind"], s.Labels["owner_name"], 2}
	if s.Labels["owner_is_controller"] == "true" {
		owner.rank++
	}
	switch s.Labels[GPULabelMetric] {
	case metricPodInfo:
		owner = gpuOwner{s.Labels["created_by_kind"], s.Labels["created_by_name"], 1}
	case metricReplicaSetOwner:
		object.kind, object.name = kindReplicaSet, s.Labels["replicaset"]
	case metricJobOwner:
		object.kind, object.name = kindJob, s.Labels["job_name"]
	}
	if owner.kind == "<none>" || owner.name == "<none>" || owner.name == "" {
		owner.kind, owner.name = "", ""
	}
	known, ok := b.owners[object]
	if !ok || cmp.Or(
		cmp.Compare(owner.rank, known.rank), strings.Compare(known.kind, owner.kind), strings.Compare(known.name, owner.name),
	) > 0 {
		b.owners[object] = owner
	}
}

func (b *gpuBuilder) addState(s GPUSample) {
	namespace := s.Labels["namespace"]
	if stat := s.Labels[GPULabelStat]; stat != "" {
		if p := b.pods[kubePod(s.Labels)]; p != nil {
			if stat == GPUStatSteps {
				p.steps = int64(s.Value)
			} else {
				p.last = int64(s.Value)
			}
		}
		return
	}
	switch metric := s.Labels[GPULabelMetric]; metric {
	case metricPodInfo, metricInitInfo:
		p := b.pods[kubePod(s.Labels)]
		if p == nil {
			return
		}
		if metric == metricInitInfo {
			p.init.add(s)
		} else if node := s.Labels["node"]; node != "" {
			p.nodes[node] = true
		}
	case metricPodPhase:
		// A pod can have two phases for a short time, for lack of a stale marker.
		if key := kubePod(s.Labels); s.Labels["phase"] > b.phases[key] {
			b.phases[key] = s.Labels["phase"]
		}
	case metricPodCreated:
		key := kubePod(s.Labels)
		b.created[key] = max(b.created[key], int64(s.Value))
	default:
		for kind, name := range GPUReplicaMetrics {
			if name == metric {
				b.replicas[gpuObject{namespace, kind, s.Labels[strings.ToLower(kind)]}] = toInt32(s.Value)
			}
		}
	}
}

func toInt32(v float64) int32 { return int32(min(max(v, 0), math.MaxInt32)) }

func toInt64(v float64) int64 { return int64(min(max(v, -1<<62), 1<<62)) }
