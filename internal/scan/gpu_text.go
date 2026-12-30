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

package scan

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/sartorproj/sartor/internal/gpu"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/pricing"
)

// Codes of GPUMessage besides those of metrics.GPUProblem and gpu.NodeResult.
const (
	// GPUWarnReadFailed: nothing of the cluster could be read.
	GPUWarnReadFailed = "readFailed"
	// GPUWarnNodesUnreadable: the Kubernetes API refused to list the nodes.
	GPUWarnNodesUnreadable = "nodesUnreadable"
	// GPUWarnUnpricedNodes: nodes that become free or could change have no price.
	GPUWarnUnpricedNodes = "unpricedNodes"
	// GPUWarnUnlabelled: series have no cluster label.
	GPUWarnUnlabelled = "unlabelledSeries"
	// GPUWarnNoPricing: there are no prices at all.
	GPUWarnNoPricing = "noPricing"
	// GPUWarnPrices: a price of spec.pricing.gpus is not used as given.
	GPUWarnPrices = "gpuPrices"

	// GPUBlockedStillNeeded: other pods need a GPU of the node.
	GPUBlockedStillNeeded = "stillNeeded"
	// GPUBlockedIncomplete: the metrics don't tell what runs on the nodes.
	GPUBlockedIncomplete = "incompleteMetrics"
)

// maxNamed bounds the names in a text.
const maxNamed = 5

var gpuBlockedTexts = map[string]string{
	gpu.BlockedUnclaimed:       "A GPU of the node is busy, but the metrics name no pod for it.",
	gpu.BlockedNoController:    "A pod on the node has no controller that would start it elsewhere.",
	gpu.BlockedJob:             "A job uses a GPU of the node from time to time.",
	gpu.BlockedHolder:          "Another workload used a GPU of the node in the analyzed period.",
	gpu.BlockedUnknownCapacity: "The metrics don't tell the GPUs, CPUs and memory of the node.",
	gpu.BlockedNoRoom:          "Pods without GPUs on the node have no room on other nodes.",
	gpu.BlockedWaiting:         "A pod that waits for a GPU would take this one.",
	GPUBlockedStillNeeded:      "Other pods still need a GPU there, and no cheaper machine was found for them.",
	GPUBlockedIncomplete:       "The metrics don't tell what else runs on the node.",
}

func gpuMessage(code, format string, args ...any) GPUMessage {
	return GPUMessage{Code: code, Message: fmt.Sprintf(format, args...)}
}

func someOf(names []string) string {
	text := strings.Join(names[:min(len(names), maxNamed)], ", ")
	if more := len(names) - maxNamed; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}

// gpuProblemMessage is the text for a problem of a snapshot, or nothing when
// another text covers it.
func gpuProblemMessage(p metricsapi.GPUProblem, label, cluster string) (GPUMessage, bool) {
	text := ""
	if reason, ok := strings.CutPrefix(p.Detail, metricsapi.GPUReadFailed); ok {
		text = gpuFailedText(p.Code) + " (" + reason + ")."
		return GPUMessage{Code: string(p.Code), Message: text}, true
	}
	switch p.Code {
	case metricsapi.GPUProblemNoNodes:
		text = "No savings are shown, only efficiency gains, because kube-state-metrics has no node or pod data. " +
			"Sartor can't tell which nodes could go."
	case metricsapi.GPUProblemNoRequests:
		text = "GPU requests are missing in kube-state-metrics. Only workloads with GPU metrics are listed, without savings."
	case metricsapi.GPUProblemNoOwners:
		switch p.Detail {
		case "kube_replicaset_owner":
			text = "ReplicaSets are listed instead of Deployments, because kube-state-metrics doesn't tell their owners (kube_replicaset_owner)."
		case "kube_job_owner":
			text = "Jobs are listed instead of CronJobs, because kube-state-metrics doesn't tell their owners (kube_job_owner)."
		default:
			text = "Pods are listed one by one, because kube-state-metrics has no owners (kube_pod_owner)."
		}
	case metricsapi.GPUProblemNoUsage:
		text = "Workloads request GPUs, but there are no GPU metrics. Check that the DCGM exporter runs and is scraped."
	case metricsapi.GPUProblemNoPodLabels:
		text = "GPU metrics don't name the pods that use the GPUs. Check that Kubernetes support is on in the DCGM exporter."
	case metricsapi.GPUProblemUnmatchedGPUs:
		text = "GPUs were busy that Sartor can't match to a node: " + p.Detail + ". No savings are shown for this cluster."
	case metricsapi.GPUProblemMixedClusters:
		if label == "" {
			text = "The metrics hold several clusters, but no cluster label is set. No savings are shown. " +
				"Set the cluster label in the Atelier, or --cluster-label."
		} else {
			text = "Several clusters share this value of the cluster label. No savings are shown."
		}
	case metricsapi.GPUProblemAPIMismatch:
		if p.Detail == "" {
			text = "The nodes in the Kubernetes API don't match the metrics of " + cmp.Or(cluster, "this cluster") +
				". Check --auto-discover-cluster, or --cluster. Node data from the Kubernetes API is ignored."
		} else {
			text = "The Kubernetes API and the metrics show different machines for " + p.Detail + ". The metrics are used."
		}
	default:
		// noNodeLabels depends on the prices; see machineWarnings.
		return GPUMessage{}, false
	}
	return GPUMessage{Code: string(p.Code), Message: text}, true
}

// gpuFailedText is for data that could not be read. It may well exist.
func gpuFailedText(code metricsapi.GPUProblemCode) string {
	switch code {
	case metricsapi.GPUProblemNoNodes:
		return "No savings are shown, only efficiency gains, because the nodes and their pods could not be read"
	case metricsapi.GPUProblemNoRequests:
		return "GPU requests could not be read. Only workloads with GPU metrics are listed, without savings"
	case metricsapi.GPUProblemNoOwners:
		return "The owners of the pods could not be read, so pods may be listed one by one"
	default:
		return "The GPU metrics could not be read"
	}
}

// machineWarnings tell which machine types are not known for sure.
func machineWarnings(s *metricsapi.GPUSnapshot, prices map[metricsapi.GPUNodeRef]*pricing.NodePrice) []GPUMessage {
	const labels = "To use the real ones, allow the node labels listed in docs/gpu.md with --metric-labels-allowlist."
	var estimated, unknown []string
	for i := range s.Nodes {
		n := &s.Nodes[i]
		if n.InstanceType != "" {
			continue
		}
		switch price := prices[n.GPUNodeRef]; {
		case price == nil:
			unknown = append(unknown, n.Name)
		case price.Basis == pricing.BasisEstimated:
			estimated = append(estimated, n.Name)
		}
	}
	of := func(names []string) string {
		if len(names) == len(s.Nodes) {
			return ""
		}
		return " of " + someOf(names)
	}
	var out []GPUMessage
	if len(estimated) > 0 {
		out = append(out, gpuMessage(string(metricsapi.GPUProblemNoNodeLabels),
			"The machine types%s are estimated from the GPU model, GPU count and CPUs, because kube-state-metrics doesn't export the node labels. %s",
			of(estimated), labels))
	}
	if len(unknown) > 0 {
		out = append(out, gpuMessage(string(metricsapi.GPUProblemNoNodeLabels),
			"The machine types%s are unknown, because kube-state-metrics doesn't export the node labels, so these nodes have no price. %s",
			of(unknown), labels))
	}
	return out
}

// gpuNotMeasuredTexts and gpuFitsTexts are by Recommendation.Reason.
var gpuNotMeasuredTexts = map[string]string{
	gpu.ReasonNoSamples:              "There are no GPU metrics for its pods.",
	gpu.ReasonShortHistory:           "It hasn't run long enough to judge its use.",
	gpu.ReasonLowCoverage:            "The GPU metrics have too many gaps to judge its use.",
	gpu.ReasonSharedGPU:              "It shares its GPUs, so the metrics don't tell which part of the use is its own.",
	gpu.ReasonMIGWithoutEngineMetric: "The use of a MIG instance can only be read from DCGM_FI_PROF_GR_ENGINE_ACTIVE, which is missing.",
	gpu.ReasonPending:                "A pod waits for a GPU, but not for long yet.",
}

var gpuFitsTexts = map[string]string{
	"":                     "No change is recommended.",
	gpu.ReasonUnknownModel: "No change is recommended. Smaller GPUs were not looked at, because Sartor doesn't know the GPU model.",
	gpu.ReasonMixedModels:  "No change is recommended. Smaller GPUs were not looked at, because its pods run on different GPU models.",
}

// gpuRecommendationText describes a recommendation in one or two sentences.
func gpuRecommendationText(w *metricsapi.GPUWorkload, r *gpu.Recommendation) string {
	busy := ""
	if w.Usage != nil {
		busy = percent(w.Usage.BusyShare)
	}
	switch r.Kind {
	case gpu.KindNeverRan:
		return "No pod has run in the analyzed period, and one still waits for a GPU. Check whether it is still needed."
	case gpu.KindIdle:
		if w.Completes {
			return "Its GPUs are busy " + busy + " of the time it runs. Remove the GPU request."
		}
		return "Its GPUs are busy " + busy + " of the time. Remove the GPU request, or stop it."
	case gpu.KindMostlyIdle:
		if w.Completes {
			return "Its GPUs are busy only " + busy + " of the time it runs."
		}
		return "Its GPUs are busy only " + busy + " of the time. Scale it down while it isn't used."
	case gpu.KindFewerGPUs:
		return fmt.Sprintf("A pod never uses more than %d of its %d GPUs at the same time. Request %d.", r.PerPod, w.PerPod, r.PerPod)
	case gpu.KindSmallerGPU:
		return fmt.Sprintf("Its memory and activity fit on a smaller GPU: %s.", modelName(r.Model))
	case gpu.KindMIG:
		return fmt.Sprintf("Its memory and activity fit on a MIG instance %s. A GPU has room for %d.", r.MIGProfile, r.PodsPerGPU)
	case gpu.KindTimeSlicing:
		return fmt.Sprintf("%d of its pods fit on one GPU with time-slicing.", r.PodsPerGPU)
	case gpu.KindNotMeasured:
		return gpuNotMeasuredTexts[r.Reason]
	default:
		return gpuFitsTexts[r.Reason]
	}
}

// percent is share as a percentage, never 0% for more than nothing.
func percent(share float64) string {
	v := share * 100
	switch {
	case v > 0 && v < 1:
		return "less than 1%"
	default:
		return strconv.Itoa(int(math.Round(v))) + "%"
	}
}

// modelName is the display name of a model.
func modelName(name string) string {
	if m, ok := gpu.ModelOf(name); ok {
		return m.Name
	}
	return name
}

func modelNames(names []string) string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, modelName(name))
	}
	return strings.Join(slices.Compact(slices.Sorted(slices.Values(out))), ", ")
}
