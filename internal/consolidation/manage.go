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

package consolidation

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

const (
	// yes is the value of labels and annotations that are set.
	yes  = "true"
	spot = "spot"

	providerGCE   = "gce"
	providerAzure = "azure"

	labelEKSNodeGroup = "eks.amazonaws.com/nodegroup"
	labelGKEPool      = "cloud.google.com/gke-nodepool"
	labelAKSPool      = "kubernetes.azure.com/agentpool"

	// oldStatus is when a Cluster Autoscaler no longer runs. It writes its status
	// every few seconds.
	oldStatus = time.Hour
)

// setting is a flag of the Cluster Autoscaler.
type setting struct {
	on bool
	// sure is false when the default is used because the value can't be read.
	sure bool
}

// caRules are the settings of the Cluster Autoscaler, with the defaults for those
// that aren't set.
type caRules struct {
	facts                    *agentv1.ClusterAutoscaler
	managed                  bool
	scaleDown, ignoreDaemons setting
	system, local, custom    setting
	threshold, gpuThreshold  float64
	thresholdSure            bool
	cutoff                   int32
	timeout                  time.Duration
	// minor is that of its version 1.x, or 0 if it isn't known.
	minor int
}

// newCARules returns nothing when the cluster has no Cluster Autoscaler.
func newCARules(f *agentv1.NodeFacts, now time.Time) *caRules {
	ca := f.ClusterAutoscaler
	if ca == nil {
		return nil
	}
	managed := ca.Name == ""
	if managed && ca.StatusAt > 0 && now.Sub(time.Unix(ca.StatusAt, 0)) > oldStatus {
		return nil
	}
	read := func(v *bool, usual bool, flag string) setting {
		if v != nil {
			return setting{*v, true}
		}
		return setting{usual, !slices.Contains(ca.Unreadable, flag)}
	}
	r := &caRules{
		facts: ca, managed: managed,
		scaleDown:     read(ca.ScaleDownEnabled, true, "scale-down-enabled"),
		ignoreDaemons: read(ca.IgnoreDaemonsetsUtilization, false, "ignore-daemonsets-utilization"),
		system:        read(ca.SkipNodesWithSystemPods, true, "skip-nodes-with-system-pods"),
		local:         read(ca.SkipNodesWithLocalStorage, true, "skip-nodes-with-local-storage"),
		custom:        read(ca.SkipNodesWithCustomControllerPods, true, "skip-nodes-with-custom-controller-pods"),
		threshold:     0.5, gpuThreshold: 0.5, cutoff: -10, timeout: time.Hour,
		thresholdSure: !slices.Contains(ca.Unreadable, "scale-down-utilization-threshold") &&
			!slices.Contains(ca.Unreadable, "scale-down-gpu-utilization-threshold"),
	}
	if ca.UtilizationThreshold != nil {
		r.threshold = *ca.UtilizationThreshold
	}
	if ca.GpuUtilizationThreshold != nil {
		r.gpuThreshold = *ca.GpuUtilizationThreshold
	}
	if ca.ExpendablePriorityCutoff != nil {
		r.cutoff = *ca.ExpendablePriorityCutoff
	}
	if ca.SystemPodTimeoutSeconds != nil {
		r.timeout = time.Duration(*ca.SystemPodTimeoutSeconds) * time.Second
	}
	if major, minor, ok := version(ca.Version); ok && major == 1 {
		r.minor = minor
	}
	if managed {
		// What the documentation of the provider says. The rest isn't known.
		provider := ""
		for _, n := range f.Nodes {
			provider = cmp.Or(provider, n.Provider)
		}
		r.custom.sure = false
		switch provider {
		case providerGCE:
			r.local, r.system.sure = setting{false, true}, false
		case providerAzure:
			r.local = setting{false, true}
		default:
			r.local.sure, r.system.sure = false, false
		}
	}
	return r
}

var versionNumbers = regexp.MustCompile(`^v?(\d+)\.(\d+)`)

func version(s string) (major, minor int, ok bool) {
	m := versionNumbers.FindStringSubmatch(s)
	if m == nil {
		return 0, 0, false
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, 0, false
	}
	minor, err = strconv.Atoi(m[2])
	return major, minor, err == nil
}

// The naming of node groups by provider.
const (
	schemeEKS = "eks"
	schemeGKE = "gke"
	schemeAKS = "aks"
)

var uuid = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// groupOf finds the group of a node by how the providers name nodes and groups. The
// scheme is empty when the name of the node says nothing.
func groupOf(n *agentv1.Node, groups []*agentv1.NodeGroup) (scheme string, group *agentv1.NodeGroup) {
	find := func(fits func(name string) bool) *agentv1.NodeGroup {
		if i := slices.IndexFunc(groups, func(g *agentv1.NodeGroup) bool { return fits(g.Name) }); i >= 0 {
			return groups[i]
		}
		return nil
	}
	if pool := n.Labels[labelEKSNodeGroup]; pool != "" {
		return schemeEKS, find(func(name string) bool {
			rest, ok := strings.CutPrefix(name, "eks-"+pool+"-")
			return ok && uuid.MatchString(rest)
		})
	}
	switch n.Provider {
	case providerGCE:
		if i := strings.LastIndexByte(n.Name, '-'); i > 0 {
			return schemeGKE, find(func(name string) bool { return name == n.Name[:i]+"-grp" })
		}
	case providerAzure:
		const digits = 6
		if len(n.Name) > digits && n.Labels[labelAKSPool] != "" {
			return schemeAKS, find(func(name string) bool { return strings.EqualFold(name, n.Name[:len(n.Name)-digits]) })
		}
	}
	return "", nil
}

// manage finds out what removes each node.
func (a *assessment) manage() {
	var groups []*agentv1.NodeGroup
	if a.ca != nil {
		groups = a.ca.facts.NodeGroups
	}
	schemes, matched := map[string]bool{}, map[*agentv1.NodeGroup]bool{}
	schemeOf := make([]string, len(a.nodes))
	for i, n := range a.nodes {
		n.spot = isSpot(n.Labels)
		n.perPod = isVirtual(n.Node) || strings.HasPrefix(n.Name, "gk3-")
		n.pool = cmp.Or(n.Labels[labelNodePool], n.Labels[labelEKSNodeGroup], n.Labels[labelGKEPool], n.Labels[labelAKSPool])
		if n.Unknown || n.perPod || n.Labels[labelNodePool] != "" {
			continue
		}
		schemeOf[i], n.group = groupOf(n.Node, groups)
		if n.group != nil {
			schemes[schemeOf[i]], matched[n.group] = true, true
			n.pool = cmp.Or(n.pool, n.group.Name)
		}
	}
	for i, n := range a.nodes {
		switch {
		case n.Unknown:
		case n.perPod:
			n.unmanaged = "The provider bills the pods on it and not the node."
		case n.Labels[labelNodePool] != "":
			n.manager = Karpenter
		case a.ca == nil && (a.missing["ConfigMap"] || a.missing["Deployment"]):
			n.unreadable = true
		case a.ca == nil:
			n.unmanaged = "Neither Karpenter nor the Cluster Autoscaler was found for it."
		case n.group == nil && (schemes[schemeOf[i]] || len(groups) > 0 && len(matched) == len(groups)):
			n.unmanaged = "It is in no node group of the Cluster Autoscaler."
		default:
			n.manager = ClusterAutoscaler
			if n.group != nil {
				a.left[n.group] = max(0, n.group.TargetSize-n.group.MinSize)
			}
		}
	}
	a.movable()
}

// movable finds out which pods need another place when their node goes.
func (a *assessment) movable() {
	for _, p := range a.pods {
		p.expendable = a.ca != nil && p.shape.Priority != nil && *p.shape.Priority < a.ca.cutoff
		if p.node == nil || p.daemon() || p.Static {
			continue
		}
		if p.node.manager == Karpenter {
			// The pod of a StatefulSet comes back only after the old one is gone.
			p.movable = p.Deleted == 0 || p.owner != nil && p.owner.Kind == kindStatefulSet
		} else {
			p.movable = p.Deleted == 0 && !p.expendable
		}
	}
}

// spotLabels are those of nodes that the provider can take back.
var spotLabels = map[string]string{
	"karpenter.sh/capacity-type": spot, "eks.amazonaws.com/capacityType": "SPOT",
	"cloud.google.com/gke-spot": yes, "cloud.google.com/gke-preemptible": yes, "cloud.google.com/gke-provisioning": spot,
	"kubernetes.azure.com/scalesetpriority": spot,
}

func isSpot(labels map[string]string) bool {
	for name, value := range spotLabels {
		if labels[name] == value {
			return true
		}
	}
	return false
}

// busy tells whether the Cluster Autoscaler leaves a node alone because of what its
// pods request, and how much that is.
func (a *assessment) busy(n *node) (float64, bool) {
	used := func(r int) float64 {
		var requested, daemons int64
		for _, p := range n.pods {
			switch {
			case p.Deleted > 0 && a.now.Unix() > p.Deleted:
			case a.ca.ignoreDaemons.on && p.daemon():
				daemons += p.amount[r]
			default:
				requested += p.amount[r]
			}
		}
		room := n.allocatable[r] - daemons
		switch {
		case requested == 0 || n.allocatable[r] <= 0:
			return 0
		case room <= 0:
			return 1
		}
		return float64(requested) / float64(room)
	}
	for _, label := range acceleratorLabels {
		if n.Labels[label] == "" {
			continue
		}
		var part float64
		for r, name := range a.names {
			if strings.HasPrefix(name, "nvidia.com/") {
				part = max(part, used(r))
			}
		}
		return part, part > a.ca.gpuThreshold
	}
	part := max(used(resCPU), used(resMemory))
	return part, part > a.ca.threshold
}

// acceleratorLabels are those by which the Cluster Autoscaler knows nodes with GPUs.
var acceleratorLabels = []string{"k8s.amazonaws.com/accelerator", "cloud.google.com/gke-accelerator", "kubernetes.azure.com/accelerator", "accelerator"}
