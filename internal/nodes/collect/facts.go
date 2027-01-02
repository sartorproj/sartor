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

package collect

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-helpers/resource"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/nodes"
)

// maxAnnotation is more than any useful value of the annotations that are kept.
const maxAnnotation = 4 << 10

// podAnnotations and nodeAnnotations are the ones an autoscaler reads. All others
// stay in the cluster.
var (
	podAnnotations = []string{
		"karpenter.sh/do-not-disrupt", "karpenter.sh/do-not-evict",
		"cluster-autoscaler.kubernetes.io/safe-to-evict", "cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes",
	}
	nodeAnnotations = []string{"karpenter.sh/do-not-disrupt", "cluster-autoscaler.kubernetes.io/scale-down-disabled"}
)

// nodeLabels are those that are always kept: what a node costs, which pool it is
// in and who manages it.
var nodeLabels = []string{
	corev1.LabelHostname, corev1.LabelArchStable, corev1.LabelOSStable,
	corev1.LabelInstanceTypeStable, corev1.LabelInstanceType,
	corev1.LabelTopologyRegion, corev1.LabelTopologyZone, corev1.LabelFailureDomainBetaRegion, corev1.LabelFailureDomainBetaZone,
	"karpenter.sh/nodepool", "karpenter.sh/capacity-type", "karpenter.sh/initialized", "karpenter.sh/registered",
	"eks.amazonaws.com/nodegroup", "eks.amazonaws.com/capacityType", "eks.amazonaws.com/compute-type",
	"cloud.google.com/gke-nodepool", "cloud.google.com/gke-spot", "cloud.google.com/gke-preemptible", "cloud.google.com/gke-provisioning",
	"kubernetes.azure.com/agentpool", "kubernetes.azure.com/scalesetpriority", "kubernetes.azure.com/mode",
	"nvidia.com/gpu.product", "nvidia.com/gpu.replicas", "nvidia.com/gpu.sharing-strategy",
	"k8s.amazonaws.com/accelerator", "cloud.google.com/gke-accelerator", "kubernetes.azure.com/accelerator", "accelerator",
}

var topologyLabels = []string{
	corev1.LabelTopologyRegion, corev1.LabelTopologyZone, corev1.LabelFailureDomainBetaRegion, corev1.LabelFailureDomainBetaZone,
}

// builder turns objects into facts. What is known of the whole cluster only at the
// end stays in it; the rest is in piece until that is taken.
type builder struct {
	piece *agentv1.NodeFacts

	shapes map[[sha256.Size]byte]int32
	owners map[ownerKey]int32

	// nodes are the numbers of nodes by name.
	nodes    map[string]int32
	allNodes []*agentv1.Node
	// nodeLabels are the labels to keep.
	nodeLabels map[string]bool
	limits     map[string]map[string]int32

	claims    map[types.NamespacedName]int32
	allClaims []*agentv1.VolumeClaim
	// volumes are the claims by the name of their volume.
	volumes map[string]*agentv1.VolumeClaim

	groups    map[string]int32
	allGroups []labelGroup

	selectors    map[string]int32
	allSelectors []podSelector

	budgets []budget
	// identify also keeps the UIDs and versions of nodes and pods.
	identify bool
	replaced func(*corev1.Pod) *corev1.Pod
}

type ownerKey struct{ namespace, group, kind, name string }

type labelGroup struct {
	namespace string
	labels    podLabels
	budgets   []int32
}

type budget struct {
	namespace string
	selector  labels.Selector
}

func newBuilder() *builder {
	b := &builder{
		piece: &agentv1.NodeFacts{}, shapes: map[[sha256.Size]byte]int32{}, owners: map[ownerKey]int32{},
		nodes: map[string]int32{}, nodeLabels: map[string]bool{}, limits: map[string]map[string]int32{},
		claims: map[types.NamespacedName]int32{}, volumes: map[string]*agentv1.VolumeClaim{},
		groups: map[string]int32{}, selectors: map[string]int32{},
	}
	for _, l := range nodeLabels {
		b.nodeLabels[l] = true
	}
	return b
}

// take returns the piece so far and starts another one.
func (b *builder) take() *agentv1.NodeFacts {
	piece := b.piece
	b.piece = &agentv1.NodeFacts{}
	return piece
}

func unix(t metav1.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func unixOf(t *metav1.Time) int64 {
	if t == nil {
		return 0
	}
	return unix(*t)
}

// keep returns the annotations or labels with these names, or nil.
func keep(all map[string]string, names []string) map[string]string {
	var out map[string]string
	for _, name := range names {
		if v, ok := all[name]; ok {
			if out == nil {
				out = map[string]string{}
			}
			out[name] = strings.ToValidUTF8(v[:min(len(v), maxAnnotation)], "")
		}
	}
	return out
}

// quantities returns thousandths for the CPU and whole units for the rest.
func quantities(list corev1.ResourceList) map[string]int64 {
	out := make(map[string]int64, len(list))
	for name, q := range list {
		n := q.Value()
		if name == corev1.ResourceCPU {
			n = q.MilliValue()
		}
		if n != 0 {
			out[string(name)] = n
		}
	}
	return out
}

// podLabels are labels in a compact form: sorted, and each one as key=value and a
// comma. Neither a key nor a value can have these characters.
type podLabels string

func newPodLabels(set map[string]string) podLabels {
	var s strings.Builder
	for _, k := range slices.Sorted(maps.Keys(set)) {
		s.WriteString(k + "=" + set[k] + ",")
	}
	return podLabels(s.String())
}

// Lookup, Has and Get implement labels.Labels.
func (l podLabels) Lookup(name string) (string, bool) {
	for rest := string(l); rest != ""; {
		var one string
		one, rest, _ = strings.Cut(rest, ",")
		if k, v, _ := strings.Cut(one, "="); k == name {
			return v, true
		}
	}
	return "", false
}

func (l podLabels) Has(name string) bool {
	_, ok := l.Lookup(name)
	return ok
}

func (l podLabels) Get(name string) string {
	v, _ := l.Lookup(name)
	return v
}

// group returns the number for the labels of a pod.
func (b *builder) group(namespace string, set map[string]string) int32 {
	key := namespace + "/" + string(newPodLabels(set))
	if n := b.groups[key]; n > 0 {
		return n
	}
	g := labelGroup{namespace: key[:len(namespace)], labels: podLabels(key[len(namespace)+1:])}
	for i, budget := range b.budgets {
		if budget.namespace == namespace && budget.selector.Matches(g.labels) {
			g.budgets = append(g.budgets, int32(i+1))
		}
	}
	b.allGroups = append(b.allGroups, g)
	n := int32(len(b.allGroups))
	b.groups[key] = n
	return n
}

// addBudget must be called for all budgets before the first pod.
func (b *builder) addBudget(p *policyv1.PodDisruptionBudget) {
	selector, err := metav1.LabelSelectorAsSelector(p.Spec.Selector)
	if err != nil {
		selector = labels.Nothing()
	}
	b.budgets = append(b.budgets, budget{namespace: p.Namespace, selector: selector})
	s := p.Status
	out := &agentv1.DisruptionBudget{
		Namespace: p.Namespace, Name: p.Name, Created: unix(p.CreationTimestamp),
		DisruptionsAllowed: s.DisruptionsAllowed, CurrentHealthy: s.CurrentHealthy, DesiredHealthy: s.DesiredHealthy, ExpectedPods: s.ExpectedPods,
		Stale: s.ObservedGeneration < p.Generation,
	}
	for _, c := range s.Conditions {
		if c.Type == policyv1.DisruptionAllowedCondition && c.Status == metav1.ConditionFalse && c.Reason == policyv1.SyncFailedReason {
			out.SyncFailed = true
		}
	}
	policy := p.Spec.UnhealthyPodEvictionPolicy
	out.AlwaysAllowUnhealthy = policy != nil && *policy == policyv1.AlwaysAllow
	b.piece.Budgets = append(b.piece.Budgets, out)
}

// addPod adds a pod, unless it has finished: such a pod holds nothing up.
func (b *builder) addPod(p *corev1.Pod) {
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return
	}
	group := b.group(p.Namespace, p.Labels)
	out := &agentv1.NodePod{
		Namespace: p.Namespace, Name: p.Name, Node: b.node(p.Spec.NodeName),
		Started: unixOf(p.Status.StartTime), Created: unix(p.CreationTimestamp), Deleted: unixOf(p.DeletionTimestamp),
		Gated: len(p.Spec.SchedulingGates) > 0, Static: p.Annotations[corev1.MirrorPodAnnotationKey] != "",
		LabelGroup: group, Budgets: b.allGroups[group-1].budgets,
	}
	if b.identify {
		out.Uid, out.ResourceVersion = string(p.UID), p.ResourceVersion
	}
	switch p.Status.Phase {
	case corev1.PodPending:
		out.Phase = agentv1.PodPhase_POD_PHASE_PENDING
	case corev1.PodRunning:
		out.Phase = agentv1.PodPhase_POD_PHASE_RUNNING
	}
	for _, c := range p.Status.Conditions {
		out.Ready = out.Ready || c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	}
	controller := metav1.GetControllerOf(p)
	if controller != nil && !out.Static { // The controller of a static pod is its node.
		out.Owner = b.owner(p, controller)
	}
	for _, v := range p.Spec.Volumes {
		switch {
		case v.PersistentVolumeClaim != nil:
			out.Claims = append(out.Claims, b.claim(p.Namespace, v.PersistentVolumeClaim.ClaimName))
		case v.Ephemeral != nil:
			out.Claims = append(out.Claims, b.claim(p.Namespace, p.Name+"-"+v.Name))
		}
	}
	shape := b.shape(p, controller)
	out.Shape = b.number(shape)
	if b.replaced != nil {
		if next := b.replaced(p); next != nil {
			other := proto.CloneOf(shape)
			other.Requests = requests(next)
			if out.Replacement = b.number(other); out.Replacement == out.Shape {
				out.Replacement = 0
			}
		}
	}
	b.piece.Pods = append(b.piece.Pods, out)
}

func (b *builder) number(shape *agentv1.PodShape) int32 {
	data, _ := nodes.Marshal(shape) // It can only fail because of a string.
	key := sha256.Sum256(data)
	n := b.shapes[key]
	if n == 0 {
		n = int32(len(b.shapes) + 1)
		b.shapes[key] = n
		b.piece.Shapes = append(b.piece.Shapes, shape)
	}
	return n
}

func requests(p *corev1.Pod) map[string]int64 {
	return quantities(resource.PodRequests(p, resource.PodResourcesOptions{
		UseStatusResources: true, InPlacePodLevelResourcesVerticalScalingEnabled: true,
	}))
}

func (b *builder) node(name string) int32 {
	if name == "" {
		return 0
	}
	n, ok := b.nodes[name]
	if !ok {
		b.allNodes = append(b.allNodes, &agentv1.Node{Name: name, Unknown: true})
		n = int32(len(b.allNodes))
		b.nodes[name] = n
	}
	return n
}

func (b *builder) claim(namespace, name string) int32 {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	n, ok := b.claims[key]
	if !ok {
		b.allClaims = append(b.allClaims, &agentv1.VolumeClaim{Namespace: namespace, Name: name, Unknown: true})
		n = int32(len(b.allClaims))
		b.claims[key] = n
	}
	return n
}

const (
	groupApps      = "apps"
	groupBatch     = "batch"
	groupArgo      = "argoproj.io"
	kindDaemonSet  = "DaemonSet"
	kindReplicaSet = "ReplicaSet"
)

func (b *builder) owner(p *corev1.Pod, controller *metav1.OwnerReference) int32 {
	group, _, found := strings.Cut(controller.APIVersion, "/")
	if !found {
		group = ""
	}
	key := ownerKey{p.Namespace, group, controller.Kind, controller.Name}
	if n := b.owners[key]; n > 0 {
		return n
	}
	out := &agentv1.PodOwner{Group: group, Kind: controller.Kind, Name: controller.Name}
	out.WorkloadGroup, out.WorkloadKind, out.WorkloadName = workloadOf(p, controller)
	n := int32(len(b.owners) + 1)
	b.owners[key] = n
	b.piece.Owners = append(b.piece.Owners, out)
	return n
}

// WorkloadOf returns what a user would change to change a pod, such as the Deployment of its
// ReplicaSet, or nothing for one without a controller.
func WorkloadOf(p *corev1.Pod) (group, kind, name string) {
	controller := metav1.GetControllerOf(p)
	if controller == nil {
		return "", "", ""
	}
	return workloadOf(p, controller)
}

func workloadOf(p *corev1.Pod, controller *metav1.OwnerReference) (group, kind, name string) {
	group, _, found := strings.Cut(controller.APIVersion, "/")
	if !found {
		group = ""
	}
	kind, name = controller.Kind, controller.Name
	made := func(hashLabel, madeGroup, madeKind string) {
		if hash := p.Labels[hashLabel]; hash != "" {
			if of, ok := strings.CutSuffix(controller.Name, "-"+hash); ok && of != "" {
				group, kind, name = madeGroup, madeKind, of
			}
		}
	}
	switch {
	case group == groupApps && controller.Kind == kindReplicaSet:
		made(appsv1.DefaultDeploymentUniqueLabelKey, groupApps, "Deployment")
		made("rollouts-pod-template-hash", groupArgo, "Rollout")
	case group == groupBatch && controller.Kind == "Job":
		if of := cronJobOf(controller.Name, p.CreationTimestamp.Time); of != "" {
			kind, name = "CronJob", of
		}
	}
	return group, kind, name
}

// cronJobOf returns the CronJob that made a Job, or an empty string. The name of
// such a Job ends with the minute it was scheduled for. That has to be shortly
// before its pod was made, because a name can end with any other number.
func cronJobOf(job string, created time.Time) string {
	i := strings.LastIndexByte(job, '-')
	if i <= 0 {
		return ""
	}
	minute, err := strconv.ParseInt(job[i+1:], 10, 64)
	if err != nil {
		return ""
	}
	if late := created.Sub(time.Unix(minute*60, 0)); late < -time.Hour || late > 7*24*time.Hour {
		return ""
	}
	return job[:i]
}

func (b *builder) shape(p *corev1.Pod, controller *metav1.OwnerReference) *agentv1.PodShape {
	spec := &p.Spec
	out := &agentv1.PodShape{
		Requests:     requests(p),
		NodeSelector: spec.NodeSelector, Scheduler: spec.SchedulerName, Priority: spec.Priority,
		ResourceClaims: len(spec.ResourceClaims) > 0, Annotations: keep(p.Annotations, podAnnotations),
	}
	for key := range spec.NodeSelector {
		b.nodeLabels[key] = true
	}
	if spec.RuntimeClassName != nil {
		out.RuntimeClass = *spec.RuntimeClassName
	}
	for _, t := range spec.Tolerations {
		out.Tolerations = append(out.Tolerations, &agentv1.Toleration{
			Key: t.Key, Operator: string(t.Operator), Value: t.Value, Effect: string(t.Effect),
		})
	}
	b.affinity(p, controller, out)
	for _, c := range spec.TopologySpreadConstraints {
		if c.WhenUnsatisfiable != corev1.DoNotSchedule {
			out.Preferences = true
			continue
		}
		b.nodeLabels[c.TopologyKey] = true
		spread := &agentv1.SpreadConstraint{
			Selector: b.selector(p, c.LabelSelector, c.MatchLabelKeys, nil, nil), TopologyKey: c.TopologyKey, MaxSkew: c.MaxSkew,
			IgnoreNodeAffinity: c.NodeAffinityPolicy != nil && *c.NodeAffinityPolicy == corev1.NodeInclusionPolicyIgnore,
			HonorNodeTaints:    c.NodeTaintsPolicy != nil && *c.NodeTaintsPolicy == corev1.NodeInclusionPolicyHonor,
		}
		if c.MinDomains != nil {
			spread.MinDomains = *c.MinDomains
		}
		out.Spread = append(out.Spread, spread)
	}
	hostPorts(spec, out)
	localVolumes(spec, out)
	return out
}

func (b *builder) affinity(p *corev1.Pod, controller *metav1.OwnerReference, out *agentv1.PodShape) {
	a := p.Spec.Affinity
	if a == nil {
		return
	}
	if n := a.NodeAffinity; n != nil {
		out.Preferences = out.Preferences || len(n.PreferredDuringSchedulingIgnoredDuringExecution) > 0
		if required := n.RequiredDuringSchedulingIgnoredDuringExecution; required != nil {
			terms := required.NodeSelectorTerms
			if controller != nil && controller.Kind == kindDaemonSet {
				// The controller names the node of each pod, which would make a shape for
				// every one of them.
				terms = slices.DeleteFunc(slices.Clone(terms), func(t corev1.NodeSelectorTerm) bool { return len(t.MatchFields) > 0 })
			}
			out.NodeAffinity = b.nodeTerms(terms)
		}
	}
	terms := func(list []corev1.PodAffinityTerm) []*agentv1.PodAffinityTerm {
		out := make([]*agentv1.PodAffinityTerm, 0, len(list))
		for _, t := range list {
			b.nodeLabels[t.TopologyKey] = true
			// The API server has already added matchLabelKeys to the selector.
			out = append(out, &agentv1.PodAffinityTerm{
				Selector: b.selector(p, t.LabelSelector, nil, t.Namespaces, t.NamespaceSelector), TopologyKey: t.TopologyKey,
			})
		}
		return out
	}
	if n := a.PodAffinity; n != nil {
		out.Preferences = out.Preferences || len(n.PreferredDuringSchedulingIgnoredDuringExecution) > 0
		out.PodAffinity = terms(n.RequiredDuringSchedulingIgnoredDuringExecution)
	}
	if n := a.PodAntiAffinity; n != nil {
		out.Preferences = out.Preferences || len(n.PreferredDuringSchedulingIgnoredDuringExecution) > 0
		out.PodAntiAffinity = terms(n.RequiredDuringSchedulingIgnoredDuringExecution)
	}
}

// nodeTerms also makes sure that the nodes have the labels in them.
func (b *builder) nodeTerms(terms []corev1.NodeSelectorTerm) []*agentv1.NodeTerm {
	requirements := func(list []corev1.NodeSelectorRequirement) []*agentv1.NodeRequirement {
		out := make([]*agentv1.NodeRequirement, 0, len(list))
		for _, r := range list {
			out = append(out, &agentv1.NodeRequirement{Key: r.Key, Operator: string(r.Operator), Values: r.Values})
		}
		return out
	}
	out := make([]*agentv1.NodeTerm, 0, len(terms))
	for _, t := range terms {
		for _, r := range t.MatchExpressions {
			b.nodeLabels[r.Key] = true
		}
		out = append(out, &agentv1.NodeTerm{Labels: requirements(t.MatchExpressions), Fields: requirements(t.MatchFields)})
	}
	return out
}

func hostPorts(spec *corev1.PodSpec, out *agentv1.PodShape) {
	add := func(c *corev1.Container) {
		for _, port := range c.Ports {
			if port.HostPort > 0 {
				out.HostPorts = append(out.HostPorts, &agentv1.HostPort{Port: port.HostPort, Protocol: string(port.Protocol), Ip: port.HostIP})
			}
		}
	}
	for i := range spec.InitContainers {
		if policy := spec.InitContainers[i].RestartPolicy; policy != nil && *policy == corev1.ContainerRestartPolicyAlways {
			add(&spec.InitContainers[i])
		}
	}
	for i := range spec.Containers {
		add(&spec.Containers[i])
	}
}

func localVolumes(spec *corev1.PodSpec, out *agentv1.PodShape) {
	for _, v := range spec.Volumes {
		var kind agentv1.LocalVolumeKind
		switch {
		case v.HostPath != nil:
			kind = agentv1.LocalVolumeKind_LOCAL_VOLUME_KIND_HOST_PATH
		case v.EmptyDir != nil && v.EmptyDir.Medium == corev1.StorageMediumMemory:
			kind = agentv1.LocalVolumeKind_LOCAL_VOLUME_KIND_MEMORY
		case v.EmptyDir != nil:
			kind = agentv1.LocalVolumeKind_LOCAL_VOLUME_KIND_EMPTY_DIR
		case v.GCEPersistentDisk != nil, v.AWSElasticBlockStore != nil, v.AzureDisk != nil, v.Cinder != nil, v.VsphereVolume != nil:
			out.InlineDisks = true
			continue
		default:
			continue
		}
		out.LocalVolumes = append(out.LocalVolumes, &agentv1.LocalVolume{Name: v.Name, Kind: kind})
	}
}

// podSelector is about the pods in these namespaces, or in all when all is true.
type podSelector struct {
	namespaces []string
	// more selects further namespaces by their name.
	more     labels.Selector
	all      bool
	unknown  bool
	selector labels.Selector
}

// selector returns the number of a selector in a rule of p. Without namespaces, it
// is about that of p.
func (b *builder) selector(
	p *corev1.Pod, s *metav1.LabelSelector, matchLabelKeys, namespaces []string, namespaceSelector *metav1.LabelSelector,
) int32 {
	selector, err := metav1.LabelSelectorAsSelector(s)
	if err != nil {
		selector = labels.Nothing()
	}
	for _, key := range matchLabelKeys {
		if value, ok := p.Labels[key]; ok && s != nil {
			if r, err := labels.NewRequirement(key, selection.In, []string{value}); err == nil {
				selector = selector.Add(*r)
			}
		}
	}
	if len(namespaces) == 0 && namespaceSelector == nil {
		namespaces = []string{p.Namespace}
	}
	out := podSelector{namespaces: slices.Sorted(slices.Values(namespaces)), selector: selector}
	var more string
	if namespaceSelector != nil {
		selected, err := metav1.LabelSelectorAsSelector(namespaceSelector)
		var requirements []labels.Requirement
		if err == nil {
			requirements, _ = selected.Requirements()
			more = selected.String()
		}
		// The collection doesn't read namespaces, so it knows nothing but their names.
		out.unknown = err != nil || slices.ContainsFunc(requirements, func(r labels.Requirement) bool { return r.Key() != corev1.LabelMetadataName })
		out.all = err == nil && selected.Empty()
		if !out.unknown && !out.all {
			out.more = selected
		}
	}
	// No pod and all pods look the same as strings.
	key := fmt.Sprintf("%q %t %t %q %t %q", out.namespaces, out.all, out.unknown, more, selector.Empty(), selector.String())
	if n := b.selectors[key]; n > 0 {
		return n
	}
	b.allSelectors = append(b.allSelectors, out)
	n := int32(len(b.allSelectors))
	b.selectors[key] = n
	return n
}

// addSelectors must be called after the last pod.
func (b *builder) addSelectors() {
	byNamespace := map[string][]int32{}
	for i, g := range b.allGroups {
		byNamespace[g.namespace] = append(byNamespace[g.namespace], int32(i+1))
	}
	for _, s := range b.allSelectors {
		namespaces := s.namespaces
		if s.all || s.more != nil {
			namespaces = nil
			for name := range byNamespace {
				if s.all || slices.Contains(s.namespaces, name) || s.more.Matches(labels.Set{corev1.LabelMetadataName: name}) {
					namespaces = append(namespaces, name)
				}
			}
		}
		out := &agentv1.PodSelector{Unknown: s.unknown}
		for _, namespace := range slices.Compact(namespaces) {
			for _, n := range byNamespace[namespace] {
				if s.selector.Matches(b.allGroups[n-1].labels) {
					out.LabelGroups = append(out.LabelGroups, n)
				}
			}
		}
		slices.Sort(out.LabelGroups)
		b.piece.Selectors = append(b.piece.Selectors, out)
	}
}

func (b *builder) addClaim(c *corev1.PersistentVolumeClaim) {
	n := b.claims[types.NamespacedName{Namespace: c.Namespace, Name: c.Name}]
	if n == 0 {
		return // No pod mounts it.
	}
	out := b.allClaims[n-1]
	if c.Status.Phase != corev1.ClaimBound || c.Spec.VolumeName == "" {
		out.Unknown = false
		return
	}
	out.Bound = true
	b.volumes[c.Spec.VolumeName] = out
}

// migrated are the CSI drivers that have taken over older kinds of volumes.
func migrated(s *corev1.PersistentVolumeSource) string {
	switch {
	case s.AWSElasticBlockStore != nil:
		return "ebs.csi.aws.com"
	case s.GCEPersistentDisk != nil:
		return "pd.csi.storage.gke.io"
	case s.AzureDisk != nil:
		return "disk.csi.azure.com"
	case s.AzureFile != nil:
		return "file.csi.azure.com"
	case s.Cinder != nil:
		return "cinder.csi.openstack.org"
	case s.VsphereVolume != nil:
		return "csi.vsphere.vmware.com"
	case s.PortworxVolume != nil:
		return "pxd.portworx.com"
	}
	return ""
}

func (b *builder) addVolume(v *corev1.PersistentVolume) {
	out := b.volumes[v.Name]
	if out == nil {
		return
	}
	out.Unknown = false
	out.Local = v.Spec.Local != nil || v.Spec.HostPath != nil
	out.Driver = migrated(&v.Spec.PersistentVolumeSource)
	if v.Spec.CSI != nil {
		out.Driver = v.Spec.CSI.Driver
	}
	out.Topology = keep(v.Labels, topologyLabels)
	if v.Spec.NodeAffinity != nil && v.Spec.NodeAffinity.Required != nil {
		out.NodeAffinity = b.nodeTerms(v.Spec.NodeAffinity.Required.NodeSelectorTerms)
	}
}

func (b *builder) addCSINode(n *storagev1.CSINode) {
	for _, d := range n.Spec.Drivers {
		if d.Allocatable == nil || d.Allocatable.Count == nil {
			continue
		}
		if b.limits[n.Name] == nil {
			b.limits[n.Name] = map[string]int32{}
		}
		b.limits[n.Name][d.Name] = *d.Allocatable.Count
	}
}

// addNode must be called when the labels that rules use are known.
func (b *builder) addNode(n *corev1.Node) {
	provider, _, ok := strings.Cut(n.Spec.ProviderID, "://")
	if !ok {
		provider = ""
	}
	out := &agentv1.Node{
		Name: n.Name, Labels: map[string]string{}, Allocatable: quantities(n.Status.Allocatable),
		Cordoned: n.Spec.Unschedulable, Created: unix(n.CreationTimestamp), Deleting: n.DeletionTimestamp != nil,
		VolumeLimits: b.limits[n.Name], Annotations: keep(n.Annotations, nodeAnnotations), Provider: provider,
	}
	if b.identify {
		out.Uid, out.ResourceVersion = string(n.UID), n.ResourceVersion
	}
	b.allNodes[b.node(n.Name)-1] = out
	for k, v := range n.Labels {
		// This is how a virtual kubelet marks its node.
		if b.nodeLabels[k] || k == "type" && v == "virtual-kubelet" {
			out.Labels[k] = v
		}
	}
	for _, t := range n.Spec.Taints {
		out.Taints = append(out.Taints, &agentv1.Taint{Key: t.Key, Value: t.Value, Effect: string(t.Effect)})
	}
	for _, c := range n.Status.Conditions {
		out.Ready = out.Ready || c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	}
}

// addCollected adds what was only complete at the end.
func (b *builder) addCollected() {
	b.piece.Claims, b.piece.Nodes = b.allClaims, b.allNodes
}

// imageVersion returns the tag of an image without a v in front.
func imageVersion(image string) string {
	image, _, _ = strings.Cut(image, "@")
	_, tag, ok := strings.Cut(image[strings.LastIndexByte(image, '/')+1:], ":")
	if !ok {
		return ""
	}
	return strings.TrimPrefix(tag, "v")
}

// imageName returns the last part of the name of an image.
func imageName(image string) string {
	image, _, _ = strings.Cut(image, "@")
	name, _, _ := strings.Cut(image[strings.LastIndexByte(image, '/')+1:], ":")
	return name
}

// karpenterVersion returns the version of Karpenter if d runs it. It can be empty.
func karpenterVersion(d *appsv1.Deployment) (version string, ok bool) {
	for _, c := range d.Spec.Template.Spec.Containers {
		if d.Labels["app.kubernetes.io/name"] == "karpenter" || strings.Contains("/"+c.Image, "/karpenter/") || imageName(c.Image) == "karpenter" {
			return cmp.Or(imageVersion(c.Image), strings.TrimPrefix(d.Labels["app.kubernetes.io/version"], "v")), true
		}
	}
	return "", false
}
