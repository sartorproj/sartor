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

package clickhouse

import (
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"
)

// gpuBase is the time of minute 0 of the GPU scenarios. The snapshots are taken
// at gpuNow, over gpuWindow and gpuLonger.
var gpuBase = time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)

const (
	gpuNow    = 720 // minutes
	gpuWindow = 4 * time.Hour
	gpuLonger = 10 * time.Hour
)

// gpuSeries is a series with a sample every minute in [from, to). It ends with a
// stale marker, unless it is lost.
type gpuSeries struct {
	metric   string
	labels   attrs
	from, to int
	value    func(minute int) float64
	lost     bool
}

// gpuWorld is a cluster as its metrics show it.
type gpuWorld struct {
	// labels are on every series: the cluster label, if any.
	labels attrs
	// replicas are the kube-state-metrics and Prometheus replicas.
	replicas []string
	// nodeLabels tells that kube-state-metrics exports them.
	nodeLabels bool
	// without lists metrics that are missing.
	without []string
	series  []gpuSeries
}

func newGPUWorld(cluster string) *gpuWorld {
	w := &gpuWorld{labels: attrs{}, replicas: []string{"a"}, nodeLabels: true}
	if cluster != "" {
		w.labels["cluster"] = cluster
	}
	return w
}

func (w *gpuWorld) add(s gpuSeries) {
	for _, metric := range w.without {
		if metric == s.metric {
			return
		}
	}
	s.labels = s.labels.with(w.labels)
	s.to = min(s.to, gpuNow+1)
	w.series = append(w.series, s)
}

// kube adds a series of kube-state-metrics.
func (w *gpuWorld) kube(metric string, labels attrs, from, to int, v float64) {
	for _, replica := range w.replicas {
		w.add(gpuSeries{metric: metric, labels: labels.with(attrs{"instance": replica}), from: from, to: to, value: constant(v)})
	}
}

const forever = math.MaxInt32

type gpuTestNode struct {
	name, id     string
	instanceType string
	labels       attrs
	resources    map[string]float64 // GPU resources
	cpu, memory  float64
	from, to     int
}

func (w *gpuWorld) node(n gpuTestNode) {
	if n.to == 0 {
		n.to = forever
	}
	node := attrs{"node": n.name}
	w.kube("kube_node_info", node.with(attrs{"provider_id": n.id, "system_uuid": "uuid-" + n.name + n.id, "kernel_version": "6.12"}), n.from, n.to, 1)
	w.kube("kube_node_created", node, n.from, n.to, float64(gpuBase.Unix()+int64(n.from)*60))
	w.kube("kube_node_status_condition", node.with(attrs{"condition": "Ready", "status": "true"}), n.from, n.to, 1)
	w.kube("kube_node_status_condition", node.with(attrs{"condition": "Ready", "status": "false"}), n.from, n.to, 0)
	w.kube("kube_node_spec_unschedulable", node, n.from, n.to, 0)
	if w.nodeLabels {
		labels := node.with(n.labels)
		if n.instanceType != "" {
			labels["label_node_kubernetes_io_instance_type"] = n.instanceType
		}
		w.kube("kube_node_labels", labels, n.from, n.to, 1)
	}
	resources := map[string]float64{"cpu": n.cpu, "memory": n.memory, "pods": 110}
	maps.Copy(resources, n.resources)
	for resource, v := range resources {
		r := node.with(attrs{"resource": resource, "unit": "integer"})
		w.kube("kube_node_status_capacity", r, n.from, n.to, v)
		switch resource {
		case "cpu":
			v -= 0.1
		case "memory":
			v -= 1e9
		}
		w.kube("kube_node_status_allocatable", r, n.from, n.to, v)
	}
}

type gpuTestPod struct {
	namespace, name, node string
	ownerKind, owner      string
	container             string
	resource              string // of the GPUs
	gpus                  float64
	cpu, memory           float64
	init                  []gpuTestInit
	// The pod is pending from from, runs from runs to ends and stays Succeeded
	// until to.
	from, runs, ends, to int
}

// gpuTestInit is an init container of a gpuTestPod.
type gpuTestInit struct {
	name              string
	sidecar           bool
	gpus, cpu, memory float64
}

func (w *gpuWorld) pod(p gpuTestPod) {
	if p.to == 0 {
		p.to = forever
	}
	if p.ends == 0 {
		p.ends = p.to
	}
	if p.runs == 0 {
		p.runs = p.from
	}
	if p.container == "" {
		p.container = "app"
	}
	pod := attrs{"namespace": p.namespace, "pod": p.name, "uid": fmt.Sprintf("%s-%d", p.name, p.from)}
	w.kube("kube_pod_info", pod.with(attrs{"node": p.node, "created_by_kind": p.ownerKind, "created_by_name": p.owner}), p.from, p.to, 1)
	w.kube("kube_pod_owner", pod.with(attrs{"owner_kind": p.ownerKind, "owner_name": p.owner, "owner_is_controller": "true"}), p.from, p.to, 1)
	w.kube("kube_pod_created", pod, p.from, p.to, float64(gpuBase.Unix()+int64(p.from)*60))
	for phase, active := range map[string]func(i int) bool{
		"Pending":   func(i int) bool { return i < p.runs },
		"Running":   func(i int) bool { return i >= p.runs && i < p.ends },
		"Succeeded": func(i int) bool { return i >= p.ends },
	} {
		for _, replica := range w.replicas {
			w.add(gpuSeries{
				metric: "kube_pod_status_phase", labels: pod.with(attrs{"phase": phase, "instance": replica}), from: p.from, to: p.to,
				value: func(i int) float64 {
					if active(i) {
						return 1
					}
					return 0
				},
			})
		}
	}
	if p.resource == "" {
		p.resource = "nvidia_com_gpu"
	}
	for resource, v := range map[string]float64{"cpu": p.cpu, "memory": p.memory, p.resource: p.gpus} {
		if v > 0 {
			r := pod.with(attrs{"container": p.container, "node": p.node, "resource": resource, "unit": "integer"})
			w.kube("kube_pod_container_resource_requests", r, p.from, p.to, v)
		}
	}
	for _, c := range p.init {
		container := pod.with(attrs{"container": c.name})
		policy := ""
		if c.sidecar {
			policy = "Always"
		}
		w.kube("kube_pod_init_container_info", container.with(attrs{"restart_policy": policy}), p.from, p.to, 1)
		// kube-state-metrics doesn't report the node here.
		for resource, v := range map[string]float64{"cpu": c.cpu, "memory": c.memory, "nvidia_com_gpu": c.gpus} {
			if v > 0 {
				w.kube("kube_pod_init_container_resource_requests", container.with(attrs{"resource": resource, "unit": "integer"}), p.from, p.to, v)
			}
		}
	}
}

// deployment adds a Deployment with one ReplicaSet and returns the prefix of its
// pods.
func (w *gpuWorld) deployment(namespace, name string, replicas float64) string {
	rs := name + "-5d4f8c7b9"
	w.kube("kube_deployment_spec_replicas", attrs{"namespace": namespace, "deployment": name}, 0, forever, replicas)
	w.kube("kube_replicaset_spec_replicas", attrs{"namespace": namespace, "replicaset": rs}, 0, forever, replicas)
	w.kube("kube_replicaset_owner", attrs{
		"namespace": namespace, "replicaset": rs, "owner_kind": "Deployment", "owner_name": name, "owner_is_controller": "true",
	}, 0, forever, 1)
	return rs
}

// cluster adds what every cluster has.
func (w *gpuWorld) cluster(created int) *gpuWorld {
	w.kube("kube_namespace_created", attrs{"namespace": "kube-system"}, 0, forever, float64(gpuBase.Unix()+int64(created)*60))
	w.kube("kube_namespace_created", attrs{"namespace": "apps"}, 0, forever, float64(gpuBase.Unix()+int64(created)*60+100))
	return w
}

// gpuExporter is a version of the DCGM exporter and how it is scraped.
type gpuExporter struct {
	// renamed is true from version 4.9.0, which changed names and units.
	renamed bool
	// hostname is the name of the host label.
	hostname string
	// engine tells that the profiling metrics are on.
	engine bool
	// honorLabels keeps the exporter's labels; otherwise they are exported_*.
	honorLabels bool
	// oldNamespace is the option --use-old-namespace.
	oldNamespace bool
}

var (
	exporter361  = gpuExporter{hostname: "Hostname"}
	exporter484  = gpuExporter{hostname: "hostname", engine: true}
	exporter4100 = gpuExporter{hostname: "hostname", engine: true, renamed: true}
)

// gpuTestDevice is a GPU or a MIG instance while one pod, or none, holds it.
type gpuTestDevice struct {
	uuid, model, host string
	instance, profile string
	pod               *gpuTestPod
	vgpu              string
	from, to          int
	// engine, util and video are from 0 to 1; nil for not reported.
	engine, util, video func(i int) float64
	usedMiB, totalMiB   float64 // zero for not reported
}

func (w *gpuWorld) device(e gpuExporter, d gpuTestDevice) {
	if d.to == 0 {
		d.to = forever
	}
	uuid := "UUID"
	if e.oldNamespace {
		uuid = "uuid"
	}
	labels := attrs{
		"gpu": "0", uuid: d.uuid, "device": "nvidia0", "pci_bus_id": "00000000:3B:00.0", "modelName": d.model, e.hostname: d.host,
		"DCGM_FI_DRIVER_VERSION": "580.95.05",
	}
	if d.instance != "" {
		labels["GPU_I_ID"], labels["GPU_I_PROFILE"] = d.instance, d.profile
	}
	if d.vgpu != "" {
		labels["vgpu"] = d.vgpu
	}
	target := attrs{"namespace": "gpu-operator", "pod": "nvidia-dcgm-exporter-" + d.host, "container": "exporter", "instance": "10.0.0.1:9400"}
	holder := attrs{}
	if d.pod != nil {
		holder = attrs{"namespace": d.pod.namespace, "pod": d.pod.name, "container": "app"}
		if d.pod.container != "" {
			holder["container"] = d.pod.container
		}
	}
	for name, value := range holder {
		if e.oldNamespace {
			name = map[string]string{"namespace": "pod_namespace", "pod": "pod_name", "container": "container_name"}[name]
		}
		if _, taken := target[name]; taken && !e.honorLabels {
			name = "exported_" + name
		}
		labels[name] = value
	}
	labels = target.with(labels)

	scale := func(v func(int) float64, factor float64) func(int) float64 {
		return func(i int) float64 { return v(i) * factor }
	}
	add := func(metric string, v func(int) float64) {
		if v != nil {
			w.add(gpuSeries{metric: metric, labels: labels, from: d.from, to: d.to, value: v})
		}
	}
	percent := func(metric string, v func(int) float64) {
		switch {
		case v == nil:
		case e.renamed:
			add(metric+"_RATIO", v)
		default:
			add(metric, scale(v, 100))
		}
	}
	percent("DCGM_FI_DEV_GPU_UTIL", d.util)
	percent("DCGM_FI_DEV_ENC_UTIL", d.video)
	if e.engine {
		if e.renamed {
			add("DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO", d.engine)
		} else {
			add("DCGM_FI_PROF_GR_ENGINE_ACTIVE", d.engine)
		}
	}
	for metric, v := range map[string]float64{
		"DCGM_FI_DEV_FB_USED": d.usedMiB, "DCGM_FI_DEV_FB_FREE": d.totalMiB - d.usedMiB - 500, "DCGM_FI_DEV_FB_RESERVED": 500,
	} {
		switch {
		case d.usedMiB == 0 || d.totalMiB == 0 && metric != "DCGM_FI_DEV_FB_USED":
		case e.renamed:
			add(metric+"_BYTES", constant(v*bytesPerMiB))
		default:
			add(metric, constant(v))
		}
	}
	if e.renamed && d.totalMiB > 0 {
		add("DCGM_FI_DEV_FB_CAPACITY_BYTES", constant(d.totalMiB*bytesPerMiB))
	}
}

// gpuPattern is busy for some minutes of every cycle.
func gpuPattern(cycle, minutes int, busy, idle float64) func(int) float64 {
	return func(i int) float64 {
		if i%cycle < minutes {
			return busy
		}
		return idle
	}
}

func gpuUUID(cluster string, i int) string { return fmt.Sprintf("GPU-%s-%04d", cluster, i) }

// gpuSamplesOf returns the data points of the worlds as the prometheus receiver
// writes them: labels are attributes, but the instance is one of the resource.
func gpuSamplesOf(worlds ...*gpuWorld) []sample {
	var out []sample
	for _, w := range worlds {
		for _, s := range w.series {
			resource, labels := attrs{"service.name": "scrape", "service.instance.id": s.labels["instance"]}, s.labels.with(nil)
			delete(labels, "instance")
			at := func(i int) time.Time { return gpuBase.Add(time.Duration(i) * time.Minute) }
			for i := s.from; i < s.to; i++ {
				out = append(out, sample{s.metric, resource, labels, at(i), s.value(i), 0})
			}
			if s.to <= gpuNow && !s.lost {
				out = append(out, sample{s.metric, resource, labels, at(s.to), math.NaN(), 0})
			}
		}
	}
	return out
}

// gpuPromInput returns the same series in promtool's notation, relative to
// gpuBase, because promtool starts at the epoch.
func gpuPromInput(worlds ...*gpuWorld) []map[string]string {
	var out []map[string]string
	for _, w := range worlds {
		for _, s := range w.series {
			var labels, values []string
			for k, v := range s.labels {
				labels = append(labels, k+"="+fmt.Sprintf("%q", v))
			}
			if s.from > 0 {
				values = append(values, fmt.Sprintf("_x%d", s.from))
			}
			for i := s.from; i < s.to; {
				v, n := s.value(i), 1
				for i+n < s.to && s.value(i+n) == v {
					n++
				}
				if strings.HasSuffix(s.metric, "_created") {
					v -= float64(gpuBase.Unix())
				}
				values = append(values, fmt.Sprintf("%sx%d", strconv.FormatFloat(v, 'f', -1, 64), n-1))
				i += n
			}
			if s.to <= gpuNow && !s.lost {
				values = append(values, "stale")
			}
			out = append(out, map[string]string{"series": s.metric + "{" + strings.Join(labels, ",") + "}", "values": strings.Join(values, " ")})
		}
	}
	return out
}

const gib = float64(1 << 30)

func p5(id string) gpuTestNode {
	return gpuTestNode{
		name: "node-1", id: "aws:///us-east-1a/" + id, instanceType: "p5.48xlarge", cpu: 192, memory: 2048 * gib,
		labels: attrs{
			"label_topology_kubernetes_io_region": "us-east-1", "label_nvidia_com_gpu_product": "NVIDIA-H100-80GB-HBM3",
			"label_nvidia_com_gpu_count": "8", "label_nvidia_com_gpu_replicas": "1", "label_karpenter_sh_nodepool": "gpu",
			"label_nvidia_com_mig_strategy": "single", "label_example_com_team": "not read",
		},
		resources: map[string]float64{"nvidia_com_gpu": 8}, from: 10,
	}
}

func g5(name, id string) gpuTestNode {
	return gpuTestNode{
		name: name, id: "aws:///eu-west-1b/" + id, instanceType: "g5.xlarge", cpu: 4, memory: 16 * gib,
		resources: map[string]float64{"nvidia_com_gpu": 1}, from: 10,
	}
}

const (
	h100 = "NVIDIA H100 80GB HBM3"
	a10g = "NVIDIA A10G"
)

// gpuWorlds are the clusters of TestGPUSnapshots.
var gpuWorlds = []func() []*gpuWorld{
	// Two clusters with the same node, pod and workload names, but other machines,
	// exporters and usage.
	func() []*gpuWorld {
		a, b := newGPUWorld("prod-a").cluster(1), newGPUWorld("prod-b").cluster(2)
		a.node(p5("i-a"))
		b.node(g5("node-1", "i-b"))
		for _, w := range []*gpuWorld{a, b} {
			gpus, busy, exporter, model, total := 8, 0.9, exporter361, h100, 81559.0
			if w == b {
				gpus, busy, exporter, model, total = 1, 0.02, exporter4100, a10g, 23028.0
				exporter.honorLabels = true
			}
			rs := w.deployment("ml", "model", 1)
			pod := gpuTestPod{
				namespace: "ml", name: rs + "-abcde", node: "node-1", ownerKind: "ReplicaSet", owner: rs, container: "server",
				gpus: float64(gpus), cpu: 2, memory: 4 * gib, from: 20, runs: 25,
			}
			w.pod(pod)
			w.pod(gpuTestPod{namespace: "kube-system", name: "agent-xyz12", node: "node-1", ownerKind: "DaemonSet", owner: "agent", cpu: 0.1, memory: 1e8, from: 11})
			w.pod(gpuTestPod{namespace: "kube-system", name: "proxy-node-1", node: "node-1", ownerKind: "Node", owner: "node-1", cpu: 0.1, from: 11})
			w.pod(gpuTestPod{namespace: "web", name: "site-0", node: "node-1", ownerKind: "StatefulSet", owner: "site", cpu: 0.5, memory: gib, from: 30})
			for i := range gpus {
				w.device(exporter, gpuTestDevice{
					uuid: gpuUUID(w.labels["cluster"], i), model: model, host: "node-1", pod: &pod, from: 26,
					engine: gpuPattern(60, 60-5*i, busy, 0), util: gpuPattern(60, 60-5*i, busy, 0), usedMiB: 5000, totalMiB: total,
				})
			}
		}
		return []*gpuWorld{a, b}
	},
	// The exporter is upgraded within the window: names, units and the host label
	// change, and nothing is measured for a while.
	func() []*gpuWorld {
		w := newGPUWorld("upgrade").cluster(1)
		w.node(g5("node-1", "i-1"))
		pod := gpuTestPod{namespace: "ml", name: "model-0", node: "node-1", ownerKind: "StatefulSet", owner: "model", gpus: 1, cpu: 1, memory: gib, from: 20}
		w.pod(pod)
		w.kube("kube_statefulset_replicas", attrs{"namespace": "ml", "statefulset": "model"}, 0, forever, 1)
		d := gpuTestDevice{
			uuid: "GPU-1", model: a10g, host: "node-1", pod: &pod, from: 21, to: 600,
			engine: constant(0.4), util: constant(0.6), usedMiB: 10000, totalMiB: 23028,
		}
		old := exporter484
		old.engine = false // only utilization before
		w.device(old, d)
		d.from, d.to = 612, 0
		w.device(exporter4100, d)
		return []*gpuWorld{w}
	},
	// MIG instances as resources of their own, one of them idle and unclaimed. The
	// whole GPU has series without a MIG label, and some versions report
	// utilization for the instances, which is that of the whole GPU.
	func() []*gpuWorld {
		w := newGPUWorld("mig-mixed").cluster(1)
		n := p5("i-1")
		n.resources = map[string]float64{"nvidia_com_gpu": 6, "nvidia_com_mig_3g_40gb": 2, "nvidia_com_mig_1g_10gb": 7}
		w.node(n)
		rs := w.deployment("ml", "small", 2)
		for i, profile := range []string{"3g.40gb", "1g.10gb", "1g.10gb"} {
			pod := &gpuTestPod{
				namespace: "ml", name: fmt.Sprintf("%s-%d", rs, i), node: "node-1", ownerKind: "ReplicaSet", owner: rs,
				resource: "nvidia_com_mig_" + strings.ReplaceAll(profile, ".", "_"), gpus: 1, cpu: 1, from: 20,
			}
			busy, uuid := 0.1*float64(i+1), "GPU-0"
			if i > 0 {
				uuid = "GPU-1"
			}
			if i == 2 {
				pod, busy = nil, 0
			} else {
				w.pod(*pod)
			}
			w.device(exporter4100, gpuTestDevice{
				uuid: uuid, model: h100, host: "node-1", instance: strconv.Itoa(i + 1), profile: profile, pod: pod, from: 21,
				engine: constant(busy), util: constant(1.0), usedMiB: 700, totalMiB: 9728,
			})
		}
		for i := range 8 {
			d := gpuTestDevice{uuid: fmt.Sprintf("GPU-%d", i), model: h100, host: "node-1", from: 21, usedMiB: 600, totalMiB: 81559, engine: constant(0.0)}
			if i < 2 {
				d.engine = constant(0.3)
			}
			w.device(exporter4100, d)
		}
		return []*gpuWorld{w}
	},
	// With the strategy single an instance is requested as a whole GPU.
	func() []*gpuWorld {
		w := newGPUWorld("mig-single").cluster(1)
		n := g5("node-1", "i-1")
		n.resources = map[string]float64{"nvidia_com_gpu": 7}
		n.labels = attrs{"label_nvidia_com_gpu_product": "NVIDIA-H100-80GB-HBM3-MIG-1g.10gb", "label_nvidia_com_gpu_count": "7", "label_nvidia_com_gpu_replicas": "1"}
		w.node(n)
		pod := gpuTestPod{namespace: "ml", name: "model-0", node: "node-1", ownerKind: "StatefulSet", owner: "model", gpus: 2, cpu: 1, from: 20}
		w.pod(pod)
		for i := range 7 {
			d := gpuTestDevice{
				uuid: "GPU-0", model: h100, host: "node-1", instance: strconv.Itoa(i + 7), profile: "1g.10gb", from: 21,
				engine: constant(0.0), usedMiB: 12, totalMiB: 9728,
			}
			if i < 2 {
				d.pod = &pod
				d.engine = gpuPattern(20, 10*i, 0.5, 0)
			}
			w.device(exporter484, d)
		}
		return []*gpuWorld{w}
	},
	// GPUs shared by time-slicing. The exporter puts all usage on one of the pods.
	func() []*gpuWorld {
		w := newGPUWorld("sliced").cluster(1)
		n := g5("node-1.example.internal", "i-1")
		n.resources = map[string]float64{"nvidia_com_gpu": 4}
		n.labels = attrs{
			"label_nvidia_com_gpu_product": "NVIDIA-A10G-SHARED", "label_nvidia_com_gpu_count": "1", "label_nvidia_com_gpu_replicas": "4",
			"label_nvidia_com_gpu_sharing_strategy": "time-slicing",
		}
		w.node(n)
		for i := range 2 {
			pod := gpuTestPod{namespace: "ml", name: fmt.Sprintf("model-%d", i), node: n.name, ownerKind: "StatefulSet", owner: "model", gpus: 1, cpu: 0.5, from: 20}
			w.pod(pod)
			if i == 0 {
				w.device(exporter484, gpuTestDevice{uuid: "GPU-0", model: a10g, host: "node-1", pod: &pod, from: 21, engine: constant(0.7), usedMiB: 9000, totalMiB: 23028})
			}
		}
		return []*gpuWorld{w}
	},
	// The same with a series for each pod, renamed resources and no node labels.
	func() []*gpuWorld {
		w := newGPUWorld("sliced-vgpu").cluster(1)
		w.nodeLabels = false
		n := g5("node-1", "i-1")
		n.resources = map[string]float64{"nvidia_com_gpu_shared": 4}
		w.node(n)
		for i := range 2 {
			pod := gpuTestPod{
				namespace: "ml", name: fmt.Sprintf("model-%d-0", i), node: n.name, ownerKind: "StatefulSet", owner: fmt.Sprintf("model-%d", i),
				resource: "nvidia_com_gpu_shared", gpus: 1, cpu: 0.5, from: 20,
			}
			w.pod(pod)
			w.device(exporter4100, gpuTestDevice{
				uuid: "GPU-0", model: a10g, host: "node-1", pod: &pod, vgpu: strconv.Itoa(i), from: 21, engine: constant(0.3 * float64(i)), usedMiB: 900, totalMiB: 23028,
			})
		}
		return []*gpuWorld{w}
	},
	// No exporter, and kube-state-metrics without node labels.
	func() []*gpuWorld {
		w := newGPUWorld("no-exporter").cluster(1)
		w.nodeLabels = false
		w.node(p5("i-1"))
		w.pod(gpuTestPod{namespace: "ml", name: "model-0", node: "node-1", ownerKind: "StatefulSet", owner: "model", gpus: 4, cpu: 1, from: 20})
		return []*gpuWorld{w}
	},
	// No kube-state-metrics. One of the GPUs has no pod, so its labels are those of
	// the exporter.
	func() []*gpuWorld {
		w := newGPUWorld("no-kube-state-metrics")
		pod := gpuTestPod{namespace: "ml", name: "model-0", container: "server"}
		w.device(exporter484, gpuTestDevice{uuid: "GPU-0", model: a10g, host: "node-1", pod: &pod, from: 500, engine: constant(0.7), usedMiB: 9000, totalMiB: 23028})
		w.device(exporter484, gpuTestDevice{uuid: "GPU-1", model: a10g, host: "node-1", from: 21, engine: constant(0.0), usedMiB: 1, totalMiB: 23028})
		old := exporter361
		old.oldNamespace = true
		pod.name = "legacy-0"
		w.device(old, gpuTestDevice{uuid: "GPU-2", model: a10g, host: "node-2", pod: &pod, from: 21, util: constant(0.7), usedMiB: 9000, totalMiB: 23028})
		return []*gpuWorld{w}
	},
	// The exporter can't tell which pod has a GPU.
	func() []*gpuWorld {
		w := newGPUWorld("no-pod-labels").cluster(1)
		w.node(g5("node-1", "i-1"))
		w.pod(gpuTestPod{namespace: "ml", name: "model-0", node: "node-1", ownerKind: "StatefulSet", owner: "model", gpus: 1, cpu: 1, from: 20})
		w.pod(gpuTestPod{namespace: "gpu-operator", name: "nvidia-dcgm-exporter-node-1", node: "node-1", ownerKind: "DaemonSet", owner: "nvidia-dcgm-exporter", from: 11})
		w.device(exporter484, gpuTestDevice{uuid: "GPU-0", model: a10g, host: "node-1", from: 21, engine: constant(0.7), usedMiB: 9000, totalMiB: 23028})
		return []*gpuWorld{w}
	},
	// Two replicas of kube-state-metrics; jobs that finished, run and wait.
	func() []*gpuWorld {
		w := newGPUWorld("jobs").cluster(1)
		w.replicas = []string{"a", "b"}
		w.node(g5("node-1", "i-1"))
		w.pod(gpuTestPod{namespace: "kube-system", name: "agent-xyz12", node: "node-1", ownerKind: "DaemonSet", owner: "agent", cpu: 0.1, memory: 1e8, from: 11})
		for i, start := range []int{100, 500, 600, 700, 710} {
			job := fmt.Sprintf("nightly-%d", i)
			w.kube("kube_job_owner", attrs{"namespace": "batch", "job_name": job, "owner_kind": "CronJob", "owner_name": "nightly", "owner_is_controller": "true"}, start, forever, 1)
			pod := gpuTestPod{namespace: "batch", name: job + "-abcde", node: "node-1", ownerKind: "Job", owner: job, gpus: 1, cpu: 1, memory: gib, from: start, runs: start + 2, ends: start + 60}
			if i == 4 {
				pod.node, pod.runs, pod.ends = "", forever, forever
			}
			w.pod(pod)
			if i < 4 {
				// The exporter has the pod's labels until it ends.
				w.device(exporter484, gpuTestDevice{uuid: "GPU-0", model: a10g, host: "node-1", pod: &pod, from: start + 2, to: start + 60, engine: constant(0.8), util: constant(0.9), usedMiB: 20000, totalMiB: 23028})
				w.device(exporter484, gpuTestDevice{uuid: "GPU-0", model: a10g, host: "node-1", from: start + 60, to: start + 80, engine: constant(0.0), util: constant(0.0), usedMiB: 5, totalMiB: 23028})
			}
		}
		w.kube("kube_job_owner", attrs{"namespace": "batch", "job_name": "once", "owner_kind": "<none>", "owner_name": "<none>", "owner_is_controller": "<none>"}, 480, forever, 1)
		w.pod(gpuTestPod{namespace: "batch", name: "once-abcde", node: "node-1", ownerKind: "Job", owner: "once", gpus: 1, from: 480, ends: 495, to: 700})
		return []*gpuWorld{w}
	},
	// node-1 was replaced minutes ago, node-2 hours ago; the series of the old
	// node-1 are still visible. A pod of a StatefulSet moved between nodes.
	func() []*gpuWorld {
		w := newGPUWorld("replaced").cluster(1)
		oldNode := g5("node-1", "i-old")
		oldNode.to = 716
		newNode := g5("node-1", "i-new")
		newNode.from = 717
		w.node(oldNode)
		for i := range w.series {
			w.series[i].lost = w.series[i].metric == "kube_node_info"
		}
		w.node(newNode)
		oldNode.name, oldNode.id, oldNode.to = "node-2", "i-old-2", 550
		w.node(oldNode)
		newNode.name, newNode.id, newNode.from = "node-2", "i-new-2", 551
		w.node(newNode)
		w.node(g5("node-3", "i-3"))

		before := gpuTestPod{namespace: "ml", name: "before-0", node: "node-2", ownerKind: "StatefulSet", owner: "before", gpus: 1, cpu: 1, from: 20, to: 545}
		w.pod(before)
		w.device(exporter484, gpuTestDevice{uuid: "GPU-2", model: a10g, host: "node-2", pod: &before, from: 21, to: 545, engine: constant(0.5), usedMiB: 900, totalMiB: 23028})
		moved := gpuTestPod{namespace: "ml", name: "moved-0", node: "node-3", ownerKind: "StatefulSet", owner: "moved", gpus: 1, cpu: 1, from: 20, to: 600}
		w.pod(moved)
		w.device(exporter484, gpuTestDevice{uuid: "GPU-3", model: a10g, host: "node-3", pod: &moved, from: 21, to: 600, engine: constant(0.5), usedMiB: 900, totalMiB: 23028})
		moved.node, moved.from, moved.to = "node-2", 602, 0
		w.pod(moved)
		w.device(exporter484, gpuTestDevice{uuid: "GPU-2b", model: a10g, host: "node-2", pod: &moved, from: 603, engine: constant(0.2), usedMiB: 900, totalMiB: 23028})
		return []*gpuWorld{w}
	},
	// Two clusters that share a value of the cluster label.
	func() []*gpuWorld {
		a, b := newGPUWorld("mixed").cluster(1), newGPUWorld("mixed")
		b.replicas = []string{"b"}
		b.cluster(2)
		a.node(g5("node-a", "i-a"))
		b.node(g5("node-b", "i-b"))
		return []*gpuWorld{a, b}
	},
	// The same without the age of kube-system: one node name with two machines.
	func() []*gpuWorld {
		a, b := newGPUWorld("mixed-nodes"), newGPUWorld("mixed-nodes")
		b.replicas = []string{"b"}
		a.node(g5("node-1", "i-a"))
		b.node(g5("node-1", "i-b"))
		return []*gpuWorld{a, b}
	},
	// Metrics that are missing in part: GPUs without memory or activity, a
	// measurement that stops, video work, and a GPU of another machine.
	func() []*gpuWorld {
		w := newGPUWorld("incomplete").cluster(1)
		w.without = []string{"kube_replicaset_owner"}
		w.node(p5("i-1"))
		n := g5("node-2", "i-2")
		n.instanceType = ""
		w.node(n)
		rs := w.deployment("ml", "model", 1)
		pod := gpuTestPod{namespace: "ml", name: rs + "-abcde", node: "node-1", ownerKind: "ReplicaSet", owner: rs, gpus: 4, cpu: 1, from: 20}
		w.pod(pod)
		w.device(exporter484, gpuTestDevice{uuid: "GPU-0", model: h100, host: "node-1", pod: &pod, from: 21, engine: constant(0.0), util: constant(0.0), usedMiB: 700, totalMiB: 81559})
		w.device(exporter484, gpuTestDevice{uuid: "GPU-1", model: h100, host: "node-1", pod: &pod, from: 21, to: 600, engine: constant(0.0), util: constant(0.0), usedMiB: 20000, totalMiB: 81559})
		w.device(exporter484, gpuTestDevice{uuid: "GPU-2", model: h100, host: "node-1", pod: &pod, from: 21, engine: constant(0.0), util: constant(0.0)})
		video := gpuTestPod{namespace: "ml", name: "video-0", node: "node-1", ownerKind: "StatefulSet", owner: "video", gpus: 1, from: 20}
		w.pod(video)
		w.device(exporter361, gpuTestDevice{uuid: "GPU-3", model: h100, host: "node-1", pod: &video, from: 21, util: constant(0.0), video: constant(0.4), usedMiB: 700, totalMiB: 81559})
		w.device(exporter484, gpuTestDevice{uuid: "GPU-9", model: a10g, host: "other-machine", from: 21, engine: constant(0.5), usedMiB: 700, totalMiB: 23028})
		return []*gpuWorld{w}
	},
	// A resource claim assigns a GPU without a request that anyone reports.
	func() []*gpuWorld {
		w := newGPUWorld("claims").cluster(1)
		w.node(p5("i-1"))
		w.pod(gpuTestPod{namespace: "ml", name: "model-0", node: "node-1", ownerKind: "StatefulSet", owner: "model", gpus: 1, cpu: 1, from: 20})
		pod := gpuTestPod{namespace: "ml", name: "claimed-0"}
		w.pod(gpuTestPod{namespace: "ml", name: "claimed-0", node: "node-1", ownerKind: "StatefulSet", owner: "claimed", cpu: 1, from: 20})
		model := gpuTestPod{namespace: "ml", name: "model-0"}
		honored := exporter484
		honored.honorLabels = true
		w.device(honored, gpuTestDevice{uuid: "GPU-0", model: h100, host: "node-1", pod: &model, from: 21, engine: constant(0.5), usedMiB: 900, totalMiB: 81559})
		w.device(honored, gpuTestDevice{uuid: "GPU-1", model: h100, host: "node-1", pod: &pod, from: 21, engine: constant(0.5), usedMiB: 900, totalMiB: 81559})
		return []*gpuWorld{w}
	},
	// GPUs, CPU and memory that init containers and sidecars request. The scrape
	// keeps the exporter's labels, so only the requests tell whose the GPUs are.
	func() []*gpuWorld {
		w := newGPUWorld("sidecars").cluster(1)
		for i := range 6 {
			n := g5(fmt.Sprintf("gpu-%d", i), fmt.Sprintf("i-%d", i))
			n.instanceType, n.cpu, n.memory, n.resources = "VM.GPU.A10.2", 30, 480*gib, map[string]float64{"nvidia_com_gpu": 2}
			w.node(n)
		}
		cpu := g5("cpu", "i-cpu")
		cpu.resources, cpu.instanceType = nil, "m5.xlarge"
		w.node(cpu)
		pod := func(name, node string, gpus float64, init ...gpuTestInit) gpuTestPod {
			p := gpuTestPod{
				namespace: "ml", name: name + "-0", node: node, ownerKind: "StatefulSet", owner: name,
				gpus: gpus, cpu: 0.5, memory: gib, init: init, from: 30,
			}
			return p
		}
		honored := exporter484
		honored.honorLabels = true
		idle := func(node, uuid string, holder gpuTestPod, container string) {
			holder.container = container
			w.device(honored, gpuTestDevice{uuid: uuid, model: a10g, host: node, pod: &holder, from: 31, to: holder.to, engine: constant(0.0), usedMiB: 700, totalMiB: 23028})
		}
		proxy := gpuTestInit{name: "proxy", sidecar: true, gpus: 1, cpu: 0.25, memory: gib}
		load := gpuTestInit{name: "load", gpus: 1, cpu: 1, memory: gib / 2}

		only := pod("only-sidecar", "gpu-0", 0, proxy)
		w.pod(only)
		idle("gpu-0", "GPU-0", only, "proxy")
		// Without this pod only the sidecar's GPU keeps the node.
		unused := pod("unused", "gpu-0", 1)
		w.pod(unused)
		idle("gpu-0", "GPU-0b", unused, "")
		// The kubelet doesn't name the pod for a GPU of an ordinary init container.
		w.pod(pod("only-init", "gpu-1", 0, load))
		both := pod("both", "gpu-2", 1, load, proxy)
		w.pod(both)
		idle("gpu-2", "GPU-2a", both, "")
		idle("gpu-2", "GPU-2b", both, "proxy")
		gone := pod("gone", "gpu-3", 0, proxy)
		gone.to = 600
		w.pod(gone)
		idle("gpu-3", "GPU-3", gone, "proxy")
		w.pod(pod("no-gpu", "gpu-4", 0, gpuTestInit{name: "proxy", sidecar: true, cpu: 0.25, memory: gib}))
		w.pod(pod("other", "cpu", 0, gpuTestInit{name: "proxy", sidecar: true, cpu: 0.25, memory: gib}, gpuTestInit{name: "load", cpu: 1, memory: gib / 2}))
		done := pod("done", "cpu", 0, proxy)
		done.ends = 60
		w.pod(done)
		return []*gpuWorld{w}
	},
	// Room on nodes without GPUs, of which some take no pods, and bare pods whose
	// owners are unknown.
	func() []*gpuWorld {
		w := newGPUWorld("room").cluster(1)
		w.without = []string{"kube_pod_owner"}
		w.node(g5("gpu-1", "i-1"))
		w.kube("kube_node_spec_taint", attrs{"node": "gpu-1", "key": "nvidia.com/gpu", "effect": "NoSchedule"}, 10, forever, 1)
		for i, name := range []string{"free", "used", "tainted", "cordoned", "down"} {
			n := g5(name, fmt.Sprintf("i-cpu-%d", i))
			n.resources, n.instanceType = nil, "m5.xlarge"
			w.node(n)
		}
		w.kube("kube_node_spec_taint", attrs{"node": "tainted", "key": "dedicated", "effect": "NoSchedule"}, 10, forever, 1)
		for i := range w.series {
			s := &w.series[i]
			if s.metric == "kube_node_spec_unschedulable" && s.labels["node"] == "cordoned" {
				s.value = constant(1.0)
			}
			if s.metric == "kube_node_status_condition" && s.labels["node"] == "down" {
				s.value = constant(0.0)
			}
		}
		w.pod(gpuTestPod{namespace: "web", name: "site-0", node: "used", ownerKind: "StatefulSet", owner: "site", cpu: 1.5, memory: 4 * gib, from: 30})
		w.pod(gpuTestPod{namespace: "web", name: "done", node: "used", ownerKind: "Job", owner: "done", cpu: 1.5, memory: 4 * gib, from: 30, ends: 60})
		w.pod(gpuTestPod{namespace: "ml", name: "bare", node: "gpu-1", ownerKind: "", owner: "", gpus: 1, cpu: 1, from: 30})
		return []*gpuWorld{w}
	},
	func() []*gpuWorld {
		w := newGPUWorld("cpu-only").cluster(1)
		n := g5("node-1", "i-1")
		n.resources = nil
		w.node(n)
		w.pod(gpuTestPod{namespace: "web", name: "site-0", node: "node-1", ownerKind: "StatefulSet", owner: "site", cpu: 1.5, memory: 4 * gib, from: 30})
		return []*gpuWorld{w}
	},
	// Series that lost the cluster label.
	func() []*gpuWorld {
		w := newGPUWorld("")
		w.kube("kube_node_info", attrs{"node": "node-1"}, 0, forever, 1)
		pod := gpuTestPod{namespace: "ml", name: "model-0"}
		w.device(exporter361, gpuTestDevice{uuid: "GPU-0", model: a10g, host: "node-1", pod: &pod, util: constant(0.9)})
		return []*gpuWorld{w}
	},
}
