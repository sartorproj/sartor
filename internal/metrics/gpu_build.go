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
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// gpuGroup are the pods of a workload.
type gpuGroup struct {
	ref       GPUWorkloadRef
	pods      []*gpuPod
	completes bool
}

// build turns what was read into the snapshot.
func (b *gpuBuilder) build() {
	groups := b.groups()
	homes := b.deviceNodes()

	for _, name := range slices.Sorted(maps.Keys(b.nodes)) {
		b.out.Nodes = append(b.out.Nodes, b.node(b.nodes[name], homes, groups))
	}
	for name, free := range b.room {
		b.out.Room = append(b.out.Room, NodeRoom{Node: name, Free: *free})
	}
	slices.SortFunc(b.out.Room, func(x, y NodeRoom) int {
		return cmp.Or(
			cmp.Compare(y.Free.MemoryBytes, x.Free.MemoryBytes), cmp.Compare(y.Free.CPUCores, x.Free.CPUCores),
			strings.Compare(x.Node, y.Node))
	})
	b.out.Room = b.out.Room[:min(len(b.out.Room), MaxNodeRoom)]

	shared := map[string]bool{}
	for _, n := range b.out.Nodes {
		shared[n.Name] = n.Shared
	}
	longer := map[GPUWorkloadRef]gpuShare{}
	for key, share := range b.longer {
		ref, _ := b.workloadOf(key)
		sum := longer[ref]
		longer[ref] = gpuShare{sum.steps + share.steps, sum.busy + share.busy}
	}
	for _, g := range groups {
		w := b.workload(g)
		if w.Usage = b.usage(g, homes, shared); w.Usage != nil {
			if l := longer[g.ref]; l.steps > 0 {
				share := l.busy / l.steps
				w.Usage.LongerBusyShare = &share
			}
		}
		b.out.Workloads = append(b.out.Workloads, w)
	}
	b.problems(homes)
}

// workloadOf returns the topmost known owner of a pod, and whether it is
// reached through a Job.
func (b *gpuBuilder) workloadOf(key gpuPodKey) (ref GPUWorkloadRef, job bool) {
	object := gpuObject{key.namespace, kindPod, key.name}
	for object.kind == kindPod || object.kind == kindReplicaSet || object.kind == kindJob {
		job = job || object.kind == kindJob
		owner := b.owners[object]
		if owner.name == "" || owner.kind == object.kind {
			break
		}
		object.kind, object.name = owner.kind, owner.name
	}
	return GPUWorkloadRef{Cluster: b.scope.Cluster, Namespace: object.namespace, Kind: object.kind, Name: object.name}, job
}

func (b *gpuBuilder) groups() []*gpuGroup {
	byRef := map[GPUWorkloadRef]*gpuGroup{}
	for key, p := range b.pods {
		if !p.hasRequests() && len(p.devices) == 0 {
			continue
		}
		ref, job := b.workloadOf(key)
		g := byRef[ref]
		if g == nil {
			g = &gpuGroup{ref: ref}
			byRef[ref] = g
		}
		g.pods = append(g.pods, p)
		g.completes = g.completes || job || b.phases[key] == phaseSucceeded
	}
	return slices.SortedFunc(maps.Values(byRef), func(x, y *gpuGroup) int { return compareWorkloads(x.ref, y.ref) })
}

func compareWorkloads(x, y GPUWorkloadRef) int {
	return cmp.Or(
		strings.Compare(x.Namespace, y.Namespace), strings.Compare(x.Kind, y.Kind), strings.Compare(x.Name, y.Name))
}

// requested returns how many devices the pod requests.
func (p *gpuPod) requested() int32 {
	byResource := map[string]float64{}
	for _, resources := range p.requests {
		for resource, count := range resources {
			byResource[resource] += float64(count)
		}
	}
	p.init.addTo(byResource)
	return devicesOf(byResource)
}

// devicesOf returns how many of the requested resources are GPUs.
func devicesOf(requests map[string]float64) int32 {
	n := 0.0
	for resource, v := range requests {
		if strings.HasPrefix(resource, gpuResourcePrefix) {
			n += v
		}
	}
	return toInt32(n)
}

// phase returns the phase of a pod at the end of the period. Without
// kube-state-metrics a pod runs while its GPUs are measured.
func (b *gpuBuilder) phase(p *gpuPod) string {
	if len(b.phases) > 0 {
		return b.phases[p.key]
	}
	if p.lastSeen() == b.scope.At.Unix() {
		return phaseRunning
	}
	return ""
}

// lastSeen is the last step at which the pod ran; zero when unknown.
func (p *gpuPod) lastSeen() int64 {
	last := p.last
	for _, d := range p.devices {
		last = max(last, d.any.last)
	}
	return last
}

func (b *gpuBuilder) workload(g *gpuGroup) GPUWorkload {
	w := GPUWorkload{GPUWorkloadRef: g.ref, Completes: g.completes}
	containers, resources := map[string]bool{}, map[string]bool{}
	for _, p := range g.pods {
		w.PerPod = max(w.PerPod, p.requested())
		for container, requests := range p.requests {
			containers[container] = true
			for resource := range requests {
				resources[resource] = true
			}
		}
		for container, requests := range p.init.requests {
			containers[container] = true
			for resource := range requests {
				resources[resource] = true
			}
		}
		created := timeOf(b.created[p.key])
		switch b.phase(p) {
		case phaseRunning:
			w.Running++
			w.Changed = earlier(w.Changed, created)
		case phasePending:
			w.Pending++
			w.PendingSince = earlier(w.PendingSince, created)
		default:
			if g.completes && p.lastSeen() > 0 {
				w.Finished++
			}
		}
	}
	w.Containers = slices.Sorted(maps.Keys(containers))
	if names := slices.Sorted(maps.Keys(resources)); len(names) > 0 {
		w.Resource = names[0]
	}
	if n, ok := b.replicas[gpuObject{g.ref.Namespace, g.ref.Kind, g.ref.Name}]; ok {
		w.Replicas = &n
	}
	return w
}

func timeOf(unix int64) *time.Time {
	if unix <= 0 {
		return nil
	}
	t := time.Unix(unix, 0).UTC()
	return &t
}

func earlier(a, b *time.Time) *time.Time {
	if a == nil || b != nil && b.Before(*a) {
		return b
	}
	return a
}

// usage sums up how the pods used their GPUs; nil when no pod was measured.
func (b *gpuBuilder) usage(g *gpuGroup, homes map[*gpuDevice]string, sharedNodes map[string]bool) *GPUUsage {
	if b.failed[GPUPartUsage] != nil {
		return nil
	}
	u := &GPUUsage{EngineMetric: true}
	models, profiles := map[string]bool{}, map[string]bool{}
	var measured, busy, expected, covered, held float64
	first := int64(0)
	for _, p := range g.pods {
		units := map[[2]string]bool{}
		var span gpuPeriod
		var steps float64
		memoryKnown := true
		for _, d := range p.devices {
			units[[2]string{d.uuid, d.instance}] = true
			span.add(GPUStatFirst, d.any.first)
			span.add(GPUStatLast, d.any.last)
			steps += d.steps
			busy += d.busy
			if d.model != "" {
				models[d.model] = true
			}
			if d.profile != "" {
				profiles[d.profile] = true
			}
			u.Shared = u.Shared || d.shared || sharedNodes[homes[d]]
			u.EngineMetric = u.EngineMetric && (d.steps == 0 || d.onlyEngine())
			u.ActivityP99 = max(u.ActivityP99, d.p99)
			u.MemoryPeakBytes = max(u.MemoryPeakBytes, toInt64(d.memory))
			if total := toInt64(d.memoryTotal); total > 0 {
				if u.MemoryTotalBytes == 0 || total < u.MemoryTotalBytes {
					u.MemoryTotalBytes = total
				}
			} else {
				memoryKnown = false
			}
		}
		measured += steps
		if first == 0 || span.first > 0 && span.first < first {
			first = span.first
		}

		// Without its requests, a pod has the GPUs that name it. With them, it can
		// have had others before it moved to another node.
		count := cmp.Or(p.requested(), int32(len(units)))
		ran := float64(p.steps)
		if ran == 0 && span.last > 0 {
			ran = float64((span.last-span.first)/int64(GPUStep/time.Second) + 1)
		}
		expected += ran * float64(count)
		covered += min(steps, ran*float64(count))
		if p.steps > 0 {
			held += ran * float64(count)
		} else {
			held += steps
		}

		if len(units) > 0 {
			// Never too few: GPUs without a measurement may be in use.
			used := count
			if memoryKnown && b.failed[GPUPartPods] == nil {
				used = toInt32(p.used) + max(count-int32(len(units)), 0)
			}
			u.UsedPerPod = max(u.UsedPerPod, used)
		}
	}
	if first == 0 {
		return nil
	}
	u.First = time.Unix(first, 0).UTC()
	u.Models = slices.Sorted(maps.Keys(models))
	if u.Models == nil {
		u.Models = []string{}
	}
	u.MIGProfiles = slices.Sorted(maps.Keys(profiles))
	u.GPUHours = held * GPUStep.Hours()
	if expected > 0 {
		u.Coverage = covered / expected
	}
	if measured > 0 {
		u.BusyShare = min(busy/measured, 1)
	} else {
		u.EngineMetric = false
	}
	return u
}

// deviceNodes finds the node of every GPU: that of its pod, else that of another
// pod that held it, else the one the exporter names.
func (b *gpuBuilder) deviceNodes() map[*gpuDevice]string {
	short := map[string]string{}
	for name := range b.nodes {
		host, _, _ := strings.Cut(name, ".")
		if _, ok := short[host]; ok {
			short[host] = "" // ambiguous
		} else {
			short[host] = name
		}
	}
	named := func(d *gpuDevice) string {
		if b.nodes[d.host] != nil {
			return d.host
		}
		host, _, _ := strings.Cut(d.host, ".")
		return short[host]
	}

	homes, lastByUUID := map[*gpuDevice]string{}, map[string]*gpuDevice{}
	for _, p := range b.pods {
		nodes := slices.Collect(maps.Keys(p.nodes))
		for _, d := range p.devices {
			switch {
			case len(nodes) == 1:
				homes[d] = nodes[0]
			case p.nodes[named(d)]:
				homes[d] = named(d)
			default:
				continue
			}
			if last := lastByUUID[d.uuid]; last == nil || cmp.Or(
				cmp.Compare(d.any.last, last.any.last), strings.Compare(homes[d], homes[last]),
			) > 0 {
				lastByUUID[d.uuid] = d
			}
		}
	}
	for _, d := range b.devices {
		if homes[d] != "" {
			continue
		}
		if last := lastByUUID[d.uuid]; last != nil {
			homes[d] = homes[last]
		} else if node := named(d); node != "" {
			homes[d] = node
		}
	}
	return homes
}

// claimed reports whether the GPU has a pod that isn't the exporter's.
func (b *gpuBuilder) claimed(d *gpuDevice) bool {
	p := b.pods[d.pod]
	return p != nil && slices.Contains(p.devices, d)
}

func (b *gpuBuilder) node(n *gpuNode, homes map[*gpuDevice]string, groups []*gpuGroup) GPUNode {
	id := n.id()
	provider, region := providerOf(id)
	out := GPUNode{
		GPUNodeRef:   GPUNodeRef{Cluster: b.scope.Cluster, Name: n.name, ID: id},
		Created:      timeOf(n.created),
		InstanceType: n.labels[labelInstanceType],
		Region:       cmp.Or(n.labels[labelRegion], region),
		Provider:     provider,
		Capacity:     cpuMemory(n.capacity),
		Allocatable:  cpuMemory(n.allocatable),
		Pods:         []NodePod{},
	}
	for _, label := range nodePoolLabels {
		out.NodePool = cmp.Or(out.NodePool, n.labels[label])
	}
	b.addDevices(&out, n, homes)

	for key, p := range n.pods {
		if !p.listed {
			continue
		}
		ref, _ := b.workloadOf(key)
		if init := b.nodeInit[key]; init != nil {
			init.addTo(p.requests)
		}
		out.Pods = append(out.Pods, NodePod{
			Name: key.name, Workload: ref, Requests: cpuMemory(p.requests),
			// Never too few: a GPU without a known request keeps the node too.
			GPUs:    max(devicesOf(p.requests), b.heldNow(key, n, homes)),
			PerNode: ref.Kind == KindDaemonSet || ref.Kind == kindNode,
		})
	}
	slices.SortFunc(out.Pods, func(x, y NodePod) int {
		return cmp.Or(strings.Compare(x.Workload.Namespace, y.Workload.Namespace), strings.Compare(x.Name, y.Name))
	})
	for _, g := range groups {
		if slices.ContainsFunc(g.pods, func(p *gpuPod) bool { return p.heldOn(n, homes) }) {
			out.Holders = append(out.Holders, g.ref)
		}
	}
	return out
}

// heldOn reports whether the pod held a GPU of the node. What was there before
// the node was created held one of another machine with the same name.
func (p *gpuPod) heldOn(n *gpuNode, homes map[*gpuDevice]string) bool {
	last := p.lastSeen()
	if last > 0 && last < n.created {
		return false
	}
	return p.nodes[n.name] ||
		slices.ContainsFunc(p.devices, func(d *gpuDevice) bool { return homes[d] == n.name })
}

// heldNow returns how many GPUs of the node name the pod at the end.
func (b *gpuBuilder) heldNow(key gpuPodKey, n *gpuNode, homes map[*gpuDevice]string) int32 {
	p := b.pods[key]
	if p == nil {
		return 0
	}
	units := map[[2]string]bool{}
	for _, d := range p.devices {
		if homes[d] == n.name && d.any.last == b.scope.At.Unix() {
			units[[2]string{d.uuid, d.instance}] = true
		}
	}
	return int32(len(units))
}

// addDevices tells which GPUs the node has.
func (b *gpuBuilder) addDevices(out *GPUNode, n *gpuNode, homes map[*gpuDevice]string) {
	present, split, models := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for d, home := range homes {
		if home == n.name && d.any.last >= n.created && d.instance != "" {
			split[d.uuid] = true
		}
	}
	for d, home := range homes {
		if home != n.name || d.any.last < n.created {
			continue
		}
		if d.any.last == b.scope.At.Unix() {
			if d.uuid != "" {
				present[d.uuid] = true
			}
			out.MIG = out.MIG || d.instance != ""
			if d.model != "" {
				models[d.model] = true
			}
		}
		// The whole GPU of MIG instances is as busy as they are.
		if d.busy >= minGPUSteps && !b.claimed(d) && (d.instance != "" || !split[d.uuid]) {
			out.UnclaimedBusy = true
		}
	}
	addResources(out, n, int32(len(present)))
	if names := slices.Sorted(maps.Keys(models)); len(names) > 0 {
		out.Model = names[0]
	}
}

// addResources tells how many GPUs the node has and advertises, and how they are
// divided, from its resources and labels. measured GPUs have metrics.
func addResources(out *GPUNode, n *gpuNode, measured int32) {
	product, migProduct, _ := strings.Cut(n.labels[labelProduct], "-MIG-")
	single := migProduct != "" // every MIG instance is a nvidia.com/gpu
	out.MIG = out.MIG || single
	capacity, allocatable := int32(0), int32(0)
	for resource, v := range n.capacity {
		name := gpuResourceName(resource)
		if name == "" || v <= 0 {
			continue
		}
		capacity += toInt32(v)
		if devices, ok := n.allocatable[resource]; ok {
			v = devices
		}
		allocatable += toInt32(v)
		out.MIG = out.MIG || strings.HasPrefix(name, migResourcePrefix)
		out.Shared = out.Shared || strings.HasSuffix(name, ".shared")
	}
	out.Advertised = allocatable
	replicas, _ := strconv.ParseInt(n.labels[labelReplicas], 10, 32)
	sharing := n.labels[labelSharing]
	out.Shared = out.Shared || replicas > 1 || sharing != "" && sharing != "none"

	out.GPUs = measured
	if count, err := strconv.ParseInt(n.labels[labelGPUCount], 10, 32); err == nil && !single {
		out.GPUs = max(out.GPUs, int32(count))
	}
	if out.GPUs == 0 && !out.MIG {
		switch {
		case replicas > 1:
			out.GPUs = capacity / int32(replicas)
		case !out.Shared:
			out.GPUs = capacity
		}
	}
	out.Shared = out.Shared || !out.MIG && out.GPUs > 0 && capacity > out.GPUs

	out.Model = strings.TrimSuffix(product, "-SHARED")
}

// id returns the ID of the machine. A replaced node has two for a short time:
// then it is the one that wasn't there before.
func (n *gpuNode) id() string {
	best, bestRank := "", 0
	for _, id := range slices.Sorted(maps.Keys(n.ids)) {
		rank := 0
		if n.ids[id][GPUAtNow] {
			rank = 2
			if !n.ids[id][GPUAtBefore] {
				rank = 3
			}
		}
		if rank > bestRank {
			best, bestRank = id, rank
		}
	}
	return best
}

func cpuMemory(resources map[string]float64) CPUMemory {
	return CPUMemory{CPUCores: resources[ResourceTypeCPU], MemoryBytes: toInt64(resources[ResourceTypeMemory])}
}

// zoneRE finds the region in a zone, for example in us-west-2-lax-1a, eu-west-1b
// and us-central1-a.
var zoneRE = regexp.MustCompile(`^[a-z]+(-[a-z]+)+-?[0-9]+`)

// providerOf returns the cloud and the region a provider ID names.
func providerOf(id string) (provider, region string) {
	scheme, path, ok := strings.Cut(id, "://")
	if !ok {
		return "", ""
	}
	parts := strings.Split(path, "/")
	switch {
	case scheme == "aws" && len(parts) > 1:
		return "aws", zoneRE.FindString(parts[1])
	case scheme == "gce" && len(parts) > 1:
		return "gcp", zoneRE.FindString(parts[1])
	case scheme == "azure":
		return "azure", ""
	}
	return "", ""
}

const (
	gpuResourcePrefix = "nvidia.com/"
	migResourcePrefix = gpuResourcePrefix + "mig-"
)

// gpuResourceName returns the name in Kubernetes of a resource as
// kube-state-metrics writes it; empty when it isn't a GPU.
func gpuResourceName(label string) string {
	name, ok := strings.CutPrefix(label, "nvidia_com_")
	profile, isMIG := strings.CutPrefix(name, "mig_")
	switch {
	case ok && isMIG && profile != "":
		return migResourcePrefix + strings.ReplaceAll(profile, "_", ".")
	case ok && name == "gpu":
		return "nvidia.com/gpu"
	case ok && name == "gpu_shared":
		return "nvidia.com/gpu.shared"
	}
	return ""
}

// problems names what is missing.
func (b *gpuBuilder) problems(homes map[*gpuDevice]string) {
	add := func(code GPUProblemCode, detail string) {
		b.out.Problems = append(b.out.Problems, GPUProblem{Code: code, Detail: detail})
	}
	failed := func(code GPUProblemCode, parts ...GPUPart) bool {
		for _, part := range parts {
			if err := b.failed[part]; err != nil {
				add(code, GPUReadFailed+err.Error())
				return true
			}
		}
		return false
	}

	active := b.usageProblems(add, failed)
	if !failed(GPUProblemNoOwners, GPUPartOwners) {
		if metric := b.missingOwners(); metric != "" {
			add(GPUProblemNoOwners, metric)
		}
	}
	if !failed(GPUProblemNoNodes, GPUPartNodes, GPUPartNodePods, GPUPartRoom, GPUPartStates) {
		switch {
		case len(b.nodes) == 0 && active:
			add(GPUProblemNoNodes, metricNodeCapacity)
		case len(b.nodes) > 0 && !slices.ContainsFunc(b.out.Nodes, func(n GPUNode) bool { return len(n.Pods) > 0 }):
			add(GPUProblemNoNodes, metricPodInfo)
		}
	}

	var unlabelled []string
	for _, n := range b.out.Nodes {
		if n.InstanceType == "" {
			unlabelled = append(unlabelled, n.Name)
		}
	}
	if len(unlabelled) == len(b.nodes) && len(unlabelled) > 0 {
		add(GPUProblemNoNodeLabels, "")
	} else if len(unlabelled) > 0 {
		add(GPUProblemNoNodeLabels, someOf(unlabelled))
	}

	if unmatched := b.unmatched(homes); len(b.nodes) > 0 && len(unmatched) > 0 {
		add(GPUProblemUnmatchedGPUs, someOf(unmatched))
	}
	if detail := b.mixedClusters(); detail != "" {
		add(GPUProblemMixedClusters, detail)
	}
}

// usageProblems names what is missing of requests and usage. active reports
// whether GPUs are in use now.
func (b *gpuBuilder) usageProblems(
	add func(GPUProblemCode, string), failed func(GPUProblemCode, ...GPUPart) bool,
) (active bool) {
	named, ran, busy := false, false, false
	for _, p := range b.pods {
		named = named || len(p.devices) > 0
		active = active || b.phase(p) == phaseRunning
		ran = ran || p.steps >= minGPUSteps
	}
	for _, d := range b.devices {
		busy = busy || d.busy >= minGPUSteps
		active = active || d.any.last == b.scope.At.Unix()
	}

	if !failed(GPUProblemNoUsage, GPUPartDevices, GPUPartUsage, GPUPartPods) && len(b.devices) == 0 && b.hasRequests {
		add(GPUProblemNoUsage, "")
	}
	if len(b.devices) > 0 && !named && (ran || busy) {
		add(GPUProblemNoPodLabels, "")
	}
	if !failed(GPUProblemNoRequests, GPUPartRequests) && !b.hasRequests && named {
		add(GPUProblemNoRequests, "")
	}
	return active
}

// missingOwners returns the metric that would tell the owners of the GPU pods, if
// it is missing for all of them.
func (b *gpuBuilder) missingOwners() string {
	pods, known := 0, 0
	unowned, owned := map[string]bool{}, map[string]bool{}
	for key, p := range b.pods {
		if !p.hasRequests() && len(p.devices) == 0 {
			continue
		}
		pods++
		owner, ok := b.owners[gpuObject{key.namespace, kindPod, key.name}]
		if !ok {
			continue
		}
		known++
		if owner.kind == kindReplicaSet || owner.kind == kindJob {
			if _, ok := b.owners[gpuObject{key.namespace, owner.kind, owner.name}]; ok {
				owned[owner.kind] = true
			} else {
				unowned[owner.kind] = true
			}
		}
	}
	switch {
	case pods > 0 && known == 0:
		return metricPodOwner
	case unowned[kindReplicaSet] && !owned[kindReplicaSet]:
		return metricReplicaSetOwner
	case unowned[kindJob] && !owned[kindJob]:
		return metricJobOwner
	}
	return ""
}

// unmatched returns the busy GPUs that exist now but belong to no known node.
func (b *gpuBuilder) unmatched(homes map[*gpuDevice]string) []string {
	found := map[string]bool{}
	for _, d := range b.devices {
		if d.any.last != b.scope.At.Unix() || d.busy < minGPUSteps || b.nodes[homes[d]] != nil {
			continue
		}
		name := d.uuid
		if host := cmp.Or(homes[d], d.host); host != "" {
			name += " on " + host
		}
		found[name] = true
	}
	return slices.Sorted(maps.Keys(found))
}

// mixedClusters tells how the series of several clusters are recognized; empty
// when they aren't.
func (b *gpuBuilder) mixedClusters() string {
	if len(b.clusterAges) > 1 {
		return strconv.Itoa(len(b.clusterAges)) + " namespaces kube-system"
	}
	for _, name := range slices.Sorted(maps.Keys(b.nodes)) {
		machines := 0
		for _, at := range b.nodes[name].ids {
			if at[GPUAtNow] && at[GPUAtBefore] {
				machines++
			}
		}
		if machines > 1 {
			return strconv.Itoa(machines) + " nodes " + name
		}
	}
	return ""
}

func someOf(names []string) string {
	text := strings.Join(names[:min(len(names), maxNamedInProblem)], ", ")
	if more := len(names) - maxNamedInProblem; more > 0 {
		text += " and " + strconv.Itoa(more) + " more"
	}
	return text
}
