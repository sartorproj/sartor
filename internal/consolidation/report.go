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

// Package consolidation finds out what keeps Karpenter or the Cluster Autoscaler
// from removing nodes, and what would be saved without it. It only works with what
// was collected, and changes nothing.
package consolidation

import (
	"slices"
	"strings"
	"time"
)

// Report is what was found in one cluster.
type Report struct {
	// CollectedAt is when the nodes and pods were read.
	CollectedAt time.Time `json:"collectedAt"`
	// Partial is true when something is missing, as Notes says.
	Partial bool `json:"partial"`
	// Missing are the kinds that couldn't be read.
	Missing []string `json:"missing,omitempty"`
	// Autoscalers is empty when nothing removes nodes.
	Autoscalers []AutoscalerInfo `json:"autoscalers"`
	Pricing     Pricing          `json:"pricing"`
	Totals      Totals           `json:"totals"`
	Notes       []string         `json:"notes,omitempty"`
	// Blockers and Nodes are sorted by the saving, the largest first.
	Blockers []Blocker `json:"blockers"`
	Nodes    []Node    `json:"nodes"`
}

// Autoscaler is what removes nodes.
type Autoscaler string

// The autoscalers.
const (
	Karpenter         Autoscaler = "karpenter"
	ClusterAutoscaler Autoscaler = "clusterAutoscaler"
)

// Valid is for parameters of the API.
func (a Autoscaler) Valid() bool { return a == Karpenter || a == ClusterAutoscaler }

// AutoscalerInfo is an autoscaler of the cluster.
type AutoscalerInfo struct {
	Name Autoscaler `json:"name"`
	// Version is empty when it isn't known.
	Version string `json:"version,omitempty"`
	// Managed is true when the provider runs it, so that its settings can't be
	// read and the documented defaults count.
	Managed bool `json:"managed"`
	Nodes   int  `json:"nodes"`
}

// Pricing says where the prices of the nodes come from.
type Pricing struct {
	// Source is that of the CPU and memory prices for own prices and OpenCost, and
	// list for the built-in ones.
	Source PriceSource `json:"source"`
	// Currency is empty for own prices, which can be in any.
	Currency string `json:"currency,omitempty"`
	// AsOf is the day of the oldest price that was used.
	AsOf string `json:"asOf,omitempty"`
	Note string `json:"note,omitempty"`
}

// PriceSource is where prices come from.
type PriceSource string

// The sources, the first that is there counts.
const (
	PriceOwn      PriceSource = "own"
	PriceOpenCost PriceSource = "openCost"
	PriceList     PriceSource = "list"
)

// Totals count every node once.
type Totals struct {
	Nodes int `json:"nodes"`
	// Blocked have a blocker, whether they could go without it or not.
	Blocked int `json:"blocked"`
	// Removable is what could go if all blockers were fixed.
	Removable Saving `json:"removable"`
	// Outcomes are how many nodes have each outcome.
	Outcomes map[Outcome]int `json:"outcomes"`
}

// Saving is about nodes that could go as a whole.
type Saving struct {
	Nodes int `json:"nodes"`
	// WithoutPrice are those of Nodes that have none, such as spot nodes.
	WithoutPrice int     `json:"withoutPrice"`
	PerMonth     float64 `json:"perMonth"`
}

// Code says what kind of blocker it is.
type Code string

// The blockers.
const (
	// CodePDBNeverAllows: a PodDisruptionBudget needs all of its pods.
	CodePDBNeverAllows Code = "pdbNeverAllows"
	// CodePDBNotNow: it allows nothing at the moment.
	CodePDBNotNow Code = "pdbNotNow"
	// CodePDBSyncFailed: Kubernetes can't work out what it allows.
	CodePDBSyncFailed Code = "pdbSyncFailed"
	// CodeSeveralPDBs: a pod has more than one, so it can't be evicted.
	CodeSeveralPDBs Code = "severalPDBs"
	// CodeDoNotDisrupt is karpenter.sh/do-not-disrupt on pods.
	CodeDoNotDisrupt Code = "doNotDisrupt"
	// CodeNotSafeToEvict is safe-to-evict: "false" on pods.
	CodeNotSafeToEvict Code = "notSafeToEvict"
	CodeLocalStorage   Code = "localStorage"
	// CodePodWithoutController: nothing would create the pod again.
	CodePodWithoutController Code = "podWithoutController"
	// CodeCustomController: the controller of the pod isn't one of Kubernetes.
	CodeCustomController Code = "customController"
	// CodeSystemPod is a pod in kube-system without a PodDisruptionBudget.
	CodeSystemPod Code = "systemPod"
	// CodeNodeAnnotation is do-not-disrupt or scale-down-disabled on a node.
	CodeNodeAnnotation Code = "nodeAnnotation"
	// CodeConsolidationOff: the NodePool or the Cluster Autoscaler removes no nodes.
	CodeConsolidationOff Code = "consolidationOff"
	// CodeOnlyEmptyNodes: the NodePool only removes nodes without pods.
	CodeOnlyEmptyNodes Code = "onlyEmptyNodes"
	// CodeBudgetZero: a budget of the NodePool allows no disruption.
	CodeBudgetZero Code = "budgetZero"
	// CodeStaticPool: the NodePool has a fixed number of nodes.
	CodeStaticPool Code = "staticPool"
	// CodePinnedToNode: a node selector or affinity only fits this node.
	CodePinnedToNode Code = "pinnedToNode"
	// CodeVolumeOnNode: a volume can only be mounted there.
	CodeVolumeOnNode Code = "volumeOnNode"
	// CodeOutdatedAnnotation is karpenter.sh/do-not-evict, which does nothing.
	CodeOutdatedAnnotation Code = "outdatedAnnotation"
)

// Codes are all codes.
var Codes = []Code{
	CodePDBNeverAllows, CodePDBNotNow, CodePDBSyncFailed, CodeSeveralPDBs, CodeDoNotDisrupt, CodeNotSafeToEvict, CodeLocalStorage,
	CodePodWithoutController, CodeCustomController, CodeSystemPod, CodeNodeAnnotation, CodeConsolidationOff, CodeOnlyEmptyNodes,
	CodeBudgetZero, CodeStaticPool, CodePinnedToNode, CodeVolumeOnNode, CodeOutdatedAnnotation,
}

// Valid is for parameters of the API.
func (c Code) Valid() bool { return slices.Contains(Codes, c) }

// Effect is what a blocker does.
type Effect string

// The effects.
const (
	Blocks Effect = "blocks"
	// Temporary blockers go by themselves.
	Temporary Effect = "temporary"
	// MayBlock: it depends on a setting that can't be read.
	MayBlock Effect = "mayBlock"
	// NoEffect: somebody seems to expect that it blocks, but it doesn't.
	NoEffect Effect = "none"
)

// Valid is for parameters of the API.
func (e Effect) Valid() bool {
	return e == Blocks || e == Temporary || e == MayBlock || e == NoEffect
}

// Object is something in the cluster.
type Object struct {
	Group     string `json:"group,omitempty"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// BlockerRef names a blocker without its details.
type BlockerRef struct {
	ID     string `json:"id"`
	Code   Code   `json:"code"`
	Effect Effect `json:"effect"`
	Object Object `json:"object"`
}

// MaxListed is how many workloads and other blockers a blocker lists.
const MaxListed = 20

// Blocker is one thing to fix, which can hold many nodes.
type Blocker struct {
	Cluster string `json:"cluster"`
	// ID stays the same as long as the blocker is there.
	ID         string     `json:"id"`
	Code       Code       `json:"code"`
	Autoscaler Autoscaler `json:"autoscaler"`
	Effect     Effect     `json:"effect"`
	// Object is what to change.
	Object Object `json:"object"`
	// Related are other objects it is about, such as the second budget.
	Related []Object `json:"related,omitempty"`
	// Workloads are the first MaxListed of those whose pods can't move, and
	// WorkloadCount is how many there are. Not for settings of nodes and pools.
	Workloads     []Object `json:"workloads,omitempty"`
	WorkloadCount int      `json:"workloadCount"`
	Message       string   `json:"message"`
	// Fix is empty for what goes by itself.
	Fix *Fix `json:"fix,omitempty"`
	// Nodes and Pods are how many it holds.
	Nodes int `json:"nodes"`
	Pods  int `json:"pods"`
	// Alone is what could go if only this was fixed, and Together what could go if
	// all other blockers of the same nodes were fixed too.
	Alone    Saving `json:"alone"`
	Together Saving `json:"together"`
	Currency string `json:"currency,omitempty"`
	// Reason is why Alone has no node, or no amount.
	Reason Reason `json:"reason,omitempty"`
	// OtherBlockers are the first MaxListed of those that hold the same nodes,
	// with ReasonOtherBlockers, and OtherBlockerCount is how many there are.
	OtherBlockers     []BlockerRef `json:"otherBlockers,omitempty"`
	OtherBlockerCount int          `json:"otherBlockerCount,omitempty"`
	// Since is when it was first seen.
	Since time.Time `json:"since"`
	// ResolvedAt is when it was found to be gone.
	ResolvedAt *time.Time `json:"resolvedAt,omitempty"`
}

// Fix is what somebody could do.
type Fix struct {
	Text string `json:"text"`
	// Warning is what can go wrong with it.
	Warning string `json:"warning,omitempty"`
	// Git is what Sartor can offer as a pull request, or nil.
	Git *GitFix `json:"git,omitempty"`
}

// GitFix is a change of the manifest of a workload, or of its PodDisruptionBudget.
type GitFix struct {
	// Annotation is one of the pods of the workload, which gets Value, or goes when that is empty.
	Annotation string `json:"annotation,omitempty"`
	Value      string `json:"value,omitempty"`
	// OneAtATime gives the PodDisruptionBudget maxUnavailable: 1 in place of what it has.
	OneAtATime bool `json:"oneAtATime,omitempty"`
}

// gitFix returns how the manifest of the workload of p has to change, or nil when
// something else has to change.
func gitFix(code Code, p *pod) *GitFix {
	if p == nil || p.owner == nil {
		return nil
	}
	switch code {
	case CodePDBNeverAllows:
		// Kubernetes needs to know how many replicas a workload wants for maxUnavailable.
		if slices.Contains(replicated, p.owner.Kind) {
			return &GitFix{OneAtATime: true}
		}
	case CodeDoNotDisrupt:
		return &GitFix{Annotation: annotationDisrupt}
	case CodeNotSafeToEvict:
		return &GitFix{Annotation: annotationSafe}
	case CodeCustomController, CodeGPU:
		return &GitFix{Annotation: annotationSafe, Value: yes}
	case CodeLocalStorage:
		volumes := localVolumes(p.shape)
		if listed := p.shape.Annotations[annotationVolumes]; listed != "" {
			volumes = append(strings.Split(listed, ","), volumes...)
		}
		return &GitFix{Annotation: annotationVolumes, Value: strings.Join(volumes, ",")}
	}
	return nil
}

// Reason is why there is no amount.
type Reason string

// The reasons.
const (
	// ReasonRecent: it hasn't lasted for a day.
	ReasonRecent Reason = "recent"
	// ReasonOtherBlockers: other things hold the same nodes.
	ReasonOtherBlockers Reason = "otherBlockers"
	// ReasonNoRoom: the pods fit nowhere else.
	ReasonNoRoom Reason = "noRoom"
	// ReasonTooBusy: the Cluster Autoscaler leaves nodes alone whose pods request
	// more than its threshold.
	ReasonTooBusy Reason = "tooBusy"
	// ReasonPoolMinimum: the pool can't get smaller.
	ReasonPoolMinimum Reason = "poolMinimum"
	ReasonTemporary   Reason = "temporary"
	// ReasonJob: the node becomes free when a job is done.
	ReasonJob Reason = "job"
	// ReasonNotSure: something about the nodes can't be judged.
	ReasonNotSure Reason = "notSure"
	// ReasonNoPrice: the nodes could go, but none has a price.
	ReasonNoPrice  Reason = "noPrice"
	ReasonNoEffect Reason = "noEffect"
)

// Outcome is what could happen to a node.
type Outcome string

// The outcomes.
const (
	// OutcomeRemovable: the node could go without its blockers.
	OutcomeRemovable Outcome = "removable"
	// OutcomeGoesAnyway: nothing holds it, so the autoscaler can remove it by itself.
	OutcomeGoesAnyway  Outcome = "goesAnyway"
	OutcomeNoRoom      Outcome = "noRoom"
	OutcomeTooBusy     Outcome = "tooBusy"
	OutcomePoolMinimum Outcome = "poolMinimum"
	OutcomeTemporary   Outcome = "temporary"
	// OutcomeRecent: the node or a blocker isn't a day old.
	OutcomeRecent  Outcome = "recent"
	OutcomeJob     Outcome = "job"
	OutcomeNotSure Outcome = "notSure"
	// OutcomeNotManaged: no autoscaler removes this node.
	OutcomeNotManaged Outcome = "notManaged"
)

// Outcomes are all outcomes.
var Outcomes = []Outcome{
	OutcomeRemovable, OutcomeGoesAnyway, OutcomeNoRoom, OutcomeTooBusy, OutcomePoolMinimum, OutcomeTemporary, OutcomeRecent,
	OutcomeJob, OutcomeNotSure, OutcomeNotManaged,
}

// Valid is for parameters of the API.
func (o Outcome) Valid() bool { return slices.Contains(Outcomes, o) }

// Node is a node and all that holds it.
type Node struct {
	Cluster string `json:"cluster"`
	Name    string `json:"name"`
	// Autoscaler is empty when none removes it.
	Autoscaler Autoscaler `json:"autoscaler,omitempty"`
	// Pool is the NodePool, or the node group of the Cluster Autoscaler.
	Pool         string    `json:"pool,omitempty"`
	InstanceType string    `json:"instanceType,omitempty"`
	Region       string    `json:"region,omitempty"`
	Zone         string    `json:"zone,omitempty"`
	Spot         bool      `json:"spot"`
	CreatedAt    time.Time `json:"createdAt"`
	// Pods don't include those that run on every node.
	Pods int `json:"pods"`
	// CPURequested and MemoryRequested are parts of what pods can request, from 0 to 1.
	CPURequested    float64 `json:"cpuRequested"`
	MemoryRequested float64 `json:"memoryRequested"`
	Outcome         Outcome `json:"outcome"`
	Message         string  `json:"message"`
	// Blockers are all of its blockers, those with the effect Blocks first.
	Blockers []BlockerRef `json:"blockers"`
	// Price is absent when it isn't known, and then NoPrice says why.
	Price   *NodePrice    `json:"price,omitempty"`
	NoPrice NoPriceReason `json:"noPrice,omitempty"`
	// SavingPerMonth is the price if the node is in the total.
	SavingPerMonth float64 `json:"savingPerMonth"`
	// Warnings are about what happens when the node goes.
	Warnings []string `json:"warnings,omitempty"`
}

// NodePrice is the price of a whole node.
type NodePrice struct {
	PerMonth float64    `json:"perMonth"`
	Basis    PriceBasis `json:"basis"`
	Currency string     `json:"currency,omitempty"`
	AsOf     string     `json:"asOf,omitempty"`
}

// PriceBasis says how a price was found.
type PriceBasis string

// The bases.
const (
	// BasisUnits are own or OpenCost prices of CPU, memory and GPUs.
	BasisUnits PriceBasis = "units"
	// BasisMachineType is the list price of the machine type, or of its family
	// multiplied by its CPUs.
	BasisMachineType PriceBasis = "machineType"
	// BasisEstimated are the average list prices of CPU and memory, because the
	// machine type has no price.
	BasisEstimated PriceBasis = "estimated"
)

// NoPriceReason is why a node has no price.
type NoPriceReason string

// The reasons.
const (
	NoPriceSpot    NoPriceReason = "spot"
	NoPriceUnknown NoPriceReason = "unknown"
	// NoPricePerPod: the provider bills pods and not nodes.
	NoPricePerPod NoPriceReason = "perPod"
)
