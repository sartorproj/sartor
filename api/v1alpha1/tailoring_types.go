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

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Intent defines the optimization intent for a workload.
// +kubebuilder:validation:Enum=Eco;Balanced;Critical
type Intent string

const (
	// IntentEco optimizes aggressively for cost savings with tighter resource bounds.
	IntentEco Intent = "Eco"
	// IntentBalanced provides a balance between cost savings and headroom.
	IntentBalanced Intent = "Balanced"
	// IntentCritical adds extra headroom for critical workloads (e.g., +40% buffer).
	IntentCritical Intent = "Critical"
)

// WriteBackType defines the type of GitOps write-back strategy.
// +kubebuilder:validation:Enum=raw;helm;kustomize;flux-helmrelease;flux-kustomization
type WriteBackType string

const (
	// WriteBackTypeRaw writes directly to Kubernetes manifest files.
	WriteBackTypeRaw WriteBackType = "raw"
	// WriteBackTypeHelm writes to Helm values.yaml files.
	WriteBackTypeHelm WriteBackType = "helm"
	// WriteBackTypeKustomize writes to Kustomize patches.
	WriteBackTypeKustomize WriteBackType = "kustomize"
	// WriteBackTypeFluxHelmRelease writes to the values of a Flux HelmRelease:
	// those in its manifest, or in the manifest of a ConfigMap it uses.
	WriteBackTypeFluxHelmRelease WriteBackType = "flux-helmrelease"
	// WriteBackTypeFluxKustomization writes to spec.patches of a Flux
	// Kustomization.
	WriteBackTypeFluxKustomization WriteBackType = "flux-kustomization"
)

// TargetRef identifies the workload to optimize.
type TargetRef struct {
	// APIVersion is the API version of the target resource. Kinds other than
	// Deployment, StatefulSet and DaemonSet need it, for example
	// argoproj.io/v1alpha1 for a Rollout.
	// +kubebuilder:default="apps/v1"
	// +optional
	APIVersion string `json:"apiVersion,omitempty"`

	// Kind is the kind of the target resource: Deployment, StatefulSet,
	// DaemonSet, or a kind with a target kind definition, such as Rollout. The
	// status of the Atelier lists those.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Z][A-Za-z0-9]*$`
	Kind string `json:"kind"`

	// Name is the name of the target resource.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Namespace is the namespace of the target workload. Defaults to the
	// Tailoring's namespace.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Component is the part of the target to size, for kinds that run several,
	// such as entity-operator of a Kafka or a node set of an Elasticsearch.
	// Required for those kinds and not allowed for others.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`
	// +optional
	Component string `json:"component,omitempty"`

	// Cluster is the value of the Atelier's prometheus.clusterLabel that
	// selects the target workload's cluster in the metrics backend.
	// Required when clusterLabel is set.
	// +optional
	Cluster string `json:"cluster,omitempty"`
}

// WriteBackConfig defines how to write recommendations back to Git.
// +kubebuilder:validation:XValidation:rule="!has(self.flux) || self.type in ['flux-helmrelease', 'flux-kustomization']",message="flux is only for the types flux-helmrelease and flux-kustomization"
// +kubebuilder:validation:XValidation:rule="!has(self.flux) || !has(self.flux.valuesConfigMap) || self.type == 'flux-helmrelease'",message="flux.valuesConfigMap is only for the type flux-helmrelease"
// +kubebuilder:validation:XValidation:rule="!has(self.containers) || self.type in ['helm', 'flux-helmrelease']",message="containers is only for the types helm and flux-helmrelease"
// +kubebuilder:validation:XValidation:rule="!has(self.containers) || !has(self.helmValuePath)",message="set either helmValuePath or containers, not both"
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaler) || !has(self.autoscaler.helmValuePath) || self.type in ['helm', 'flux-helmrelease']",message="autoscaler.helmValuePath is only for the types helm and flux-helmrelease"
// +kubebuilder:validation:XValidation:rule="self.type != 'flux-helmrelease' || has(self.containers) || has(self.helmValuePath)",message="flux-helmrelease needs helmValuePath or containers"
type WriteBackConfig struct {
	// Repository is the Git repository URL (e.g., "github.com/org/repo").
	// +kubebuilder:validation:Required
	Repository string `json:"repository"`

	// Branch is the target branch for PRs. Defaults to Atelier's prSettings.baseBranch.
	// +optional
	Branch string `json:"branch,omitempty"`

	// Path is the path to the file to modify within the repository.
	// +kubebuilder:validation:Required
	Path string `json:"path"`

	// Type is the write-back strategy type (raw, helm, kustomize,
	// flux-helmrelease, flux-kustomization).
	// +kubebuilder:validation:Required
	Type WriteBackType `json:"type"`

	// HelmValuePath is the path within values.yaml to the resource settings.
	// Only used when Type is "helm" or "flux-helmrelease", where it starts below
	// spec.values. Example: "resources" or "deployment.resources".
	// [name=x] selects an item of a list: "nodeSets[name=data].resources".
	// It has the values of one container; use Containers for several.
	// +optional
	HelmValuePath string `json:"helmValuePath,omitempty"`

	// Containers has the value path of each container, for a chart whose pods
	// run several. Only used when Type is "helm" or "flux-helmrelease", instead
	// of HelmValuePath.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	Containers []ContainerValuePath `json:"containers,omitempty"`

	// Flux selects what to change in a file with resources of Flux.
	// Only used when Type is "flux-helmrelease" or "flux-kustomization".
	// +optional
	Flux *FluxWriteBack `json:"flux,omitempty"`

	// IncludeInitContainers also writes the recommendations for native sidecars,
	// which are init containers with restartPolicy Always. Without it they are
	// only reported in the status. Other init containers are never written,
	// because their usage is not measured per run yet.
	// +optional
	IncludeInitContainers bool `json:"includeInitContainers,omitempty"`

	// Autoscaler says where the HorizontalPodAutoscaler or ScaledObject of the
	// workload is, for autoscaling.utilizationTargets convert. Without it, it is
	// looked for in the file at Path. For Helm values it is always needed.
	// +optional
	Autoscaler *AutoscalerWriteBack `json:"autoscaler,omitempty"`
}

// AutoscalerWriteBack says where Git has the scaling targets of a workload.
// +kubebuilder:validation:MinProperties=1
type AutoscalerWriteBack struct {
	// Path is the file in the repository. Defaults to the path of the workload.
	// +kubebuilder:validation:MinLength=1
	// +optional
	Path string `json:"path,omitempty"`

	// HelmValuePath is the path within the Helm values to the list of metrics of
	// the HorizontalPodAutoscaler, or of triggers of the ScaledObject, such as
	// "autoscaling.metrics". It is written like writeBack.helmValuePath. Without
	// it, the file at Path has the manifest of the autoscaler.
	// +kubebuilder:validation:MinLength=1
	// +optional
	HelmValuePath string `json:"helmValuePath,omitempty"`
}

// ContainerValuePath says where Helm values have the resources of a container.
type ContainerValuePath struct {
	// Name is the name of the container.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// ValuePath is the path of its resources, written like helmValuePath.
	// +kubebuilder:validation:MinLength=1
	ValuePath string `json:"valuePath"`
}

// FluxWriteBack selects what to change in a file with resources of Flux.
type FluxWriteBack struct {
	// Name is the name of the HelmRelease or Kustomization. It is needed when
	// the file has several.
	// +optional
	Name string `json:"name,omitempty"`

	// Namespace is the namespace of the HelmRelease or Kustomization. It is
	// needed when the file has several with the same name.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// ValuesConfigMap is the ConfigMap in the file that has the values, if the
	// HelmRelease gets them with valuesFrom. Without it, spec.values of the
	// HelmRelease is changed.
	// +optional
	ValuesConfigMap *FluxValuesConfigMap `json:"valuesConfigMap,omitempty"`
}

// FluxValuesConfigMap is a ConfigMap with Helm values.
type FluxValuesConfigMap struct {
	// Name is the name of the ConfigMap.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key is the key with the values.
	// +kubebuilder:default="values.yaml"
	// +optional
	Key string `json:"key,omitempty"`
}

// ResourceRequirements defines CPU and memory requirements.
type ResourceRequirements struct {
	// Requests describes the minimum amount of compute resources required.
	// +optional
	Requests *ResourceValues `json:"requests,omitempty"`

	// Limits describes the maximum amount of compute resources allowed.
	// +optional
	Limits *ResourceValues `json:"limits,omitempty"`
}

// ResourceValues defines CPU and memory values.
type ResourceValues struct {
	// CPU is the CPU resource value.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`

	// Memory is the memory resource value.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// ContainerRecommendation holds recommendations for a specific container.
type ContainerRecommendation struct {
	// Name is the name of the container.
	Name string `json:"name"`

	// Role is Sidecar for an init container that keeps running next to the
	// other containers (restartPolicy Always), and Init for one that ends
	// before they start. Unset for all other containers.
	// +optional
	Role ContainerRole `json:"role,omitempty"`

	// Current is the current resource configuration.
	Current ResourceRequirements `json:"current"`

	// Recommended is the recommended resource configuration.
	Recommended ResourceRequirements `json:"recommended"`

	// P95CPU is the observed P95 CPU usage.
	// +optional
	P95CPU *resource.Quantity `json:"p95CPU,omitempty"`

	// P99CPU is the observed P99 CPU usage.
	// +optional
	P99CPU *resource.Quantity `json:"p99CPU,omitempty"`

	// P95Memory is the observed P95 memory usage.
	// +optional
	P95Memory *resource.Quantity `json:"p95Memory,omitempty"`

	// P99Memory is the observed P99 memory usage.
	// +optional
	P99Memory *resource.Quantity `json:"p99Memory,omitempty"`
}

// AnalysisResult contains the results of a resource analysis.
type AnalysisResult struct {
	// Timestamp is when the analysis was performed.
	Timestamp metav1.Time `json:"timestamp"`

	// AnalysisWindow is the time window used for analysis.
	AnalysisWindow metav1.Duration `json:"analysisWindow"`

	// Containers contains per-container recommendations.
	Containers []ContainerRecommendation `json:"containers,omitempty"`

	// Replicas is the target workload's desired replica count at analysis
	// time, read from kube-state-metrics (for a DaemonSet, the desired number
	// of scheduled pods). Unset when the metrics backend did not report it.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// PodSecondsPerDay is how long all pods together ran per day, on average
	// over the analysis window. It is set instead of Replicas for pods that run
	// to completion, and 0 while the target is suspended. Unset when unknown.
	// +kubebuilder:validation:Minimum=0
	// +optional
	PodSecondsPerDay *int64 `json:"podSecondsPerDay,omitempty"`

	// Runs says what the recommendation is based on when the pods run to
	// completion. The p95 and p99 usage of the containers are the highest usage
	// in these runs then.
	// +optional
	Runs *RunSummary `json:"runs,omitempty"`

	// SavingsEstimate is the estimated monthly cost savings (if OpenCost is enabled).
	// +optional
	SavingsEstimate string `json:"savingsEstimate,omitempty"`

	// Explanation records the calculation steps of every recommended value
	// and advice on the workload's autoscalers.
	// +optional
	Explanation *RecommendationExplanation `json:"explanation,omitempty"`

	// Signals holds the CPU throttling, OOM kills and restarts of the
	// containers over the analysis window, sorted by name.
	// +listType=atomic
	// +optional
	Signals []ContainerSignals `json:"signals,omitempty"`

	// Confidence tells how far the recommendation can be trusted, and why.
	// Unset for analyses made before it was introduced.
	// +optional
	Confidence *AnalysisConfidence `json:"confidence,omitempty"`
}

// RunSummary counts the last runs of a target whose pods run to completion.
type RunSummary struct {
	// Considered is the number of runs that were looked at.
	Considered int32 `json:"considered"`

	// Complete is how many of them were measured from their start until they
	// succeeded. Fewer than three give a low confidence.
	Complete int32 `json:"complete"`

	// WithoutSamples is how many have no usage at all.
	// +optional
	WithoutSamples int32 `json:"withoutSamples,omitempty"`

	// Failed is how many failed.
	// +optional
	Failed int32 `json:"failed,omitempty"`

	// Unfinished is how many are still running.
	// +optional
	Unfinished int32 `json:"unfinished,omitempty"`

	// From is when the oldest of them started.
	// +optional
	From *metav1.Time `json:"from,omitempty"`
}

// TailoringSpec defines the desired state of Tailoring.
type TailoringSpec struct {
	// Target identifies the workload to optimize.
	// +kubebuilder:validation:Required
	Target TargetRef `json:"target"`

	// FitProfileRef references a FitProfile to use for optimization.
	// FitProfile defines the strategy and strategy-specific configuration.
	// +kubebuilder:validation:Required
	FitProfileRef FitProfileRef `json:"fitProfileRef"`

	// FitProfileMode is recommend (the default) to only report the strategy
	// settings that suit the usage pattern of the workload in
	// status.profileRecommendation, or auto to also size the workload with
	// them once two analyses in a row agree. fitProfileRef applies until then
	// and whenever the confidence is below fitProfileMinConfidence.
	// +optional
	FitProfileMode FitProfileMode `json:"fitProfileMode,omitempty"`

	// FitProfileMinConfidence is the confidence from which fitProfileMode auto
	// uses the recommended settings. Defaults to 80.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	FitProfileMinConfidence *int32 `json:"fitProfileMinConfidence,omitempty"`

	// WriteBack defines how to write recommendations back to Git.
	// +kubebuilder:validation:Required
	WriteBack WriteBackConfig `json:"writeBack"`

	// AnalysisWindow is the time window for metrics analysis.
	// Overrides the Atelier's defaultAnalysisWindow.
	// +optional
	AnalysisWindow *Duration `json:"analysisWindow,omitempty"`

	// Paused stops Sartor from creating new Cuts for this Tailoring.
	// Recommendations are still calculated and shown in status.
	// +optional
	// +kubebuilder:default=false
	Paused bool `json:"paused,omitempty"`

	// ExcludeContainers is a list of container names to exclude from optimization.
	// +optional
	ExcludeContainers []string `json:"excludeContainers,omitempty"`

	// RecommendationPolicy overrides the Atelier's recommendationPolicy for
	// this workload, field by field.
	// +optional
	RecommendationPolicy *RecommendationPolicy `json:"recommendationPolicy,omitempty"`

	// Autoscaling controls how the requests of a workload that a
	// HorizontalPodAutoscaler or KEDA scales on cpu or memory are sized.
	// +optional
	Autoscaling *AutoscalingPolicy `json:"autoscaling,omitempty"`
}

// FitProfileRef references a FitProfile resource.
type FitProfileRef struct {
	// Name is the name of the FitProfile to use.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Namespace is the namespace of the FitProfile.
	// If not specified, uses the same namespace as the Tailoring.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// AutoscalerKind is the kind of a detected autoscaler.
// +kubebuilder:validation:Enum=HorizontalPodAutoscaler;VerticalPodAutoscaler;ScaledObject
type AutoscalerKind string

const (
	AutoscalerKindHPA          AutoscalerKind = "HorizontalPodAutoscaler"
	AutoscalerKindVPA          AutoscalerKind = "VerticalPodAutoscaler"
	AutoscalerKindScaledObject AutoscalerKind = "ScaledObject"
)

// DetectedAutoscaler is an autoscaler that targets the Tailoring's workload.
type DetectedAutoscaler struct {
	// Kind is the autoscaler kind.
	Kind AutoscalerKind `json:"kind"`

	// Name is the autoscaler name. Empty when the source does not expose it.
	// +optional
	Name string `json:"name,omitempty"`

	// UpdateMode is the VPA update mode (Off, Initial, Recreate, Auto, ...).
	// +optional
	UpdateMode string `json:"updateMode,omitempty"`

	// UtilizationResources lists the resources (cpu, memory) the HPA scales
	// on with a Utilization target, i.e. relative to the requests.
	// +optional
	UtilizationResources []string `json:"utilizationResources,omitempty"`

	// ManagedBy names the ScaledObject that owns this HPA, if known.
	// +optional
	ManagedBy string `json:"managedBy,omitempty"`

	// MinReplicas is the HPA minReplicas (ScaledObject minReplicaCount).
	// Unset when the source does not expose it.
	// +optional
	MinReplicas *int32 `json:"minReplicas,omitempty"`

	// MaxReplicas is the HPA maxReplicas (ScaledObject maxReplicaCount).
	// Unset when the source does not expose it.
	// +optional
	MaxReplicas *int32 `json:"maxReplicas,omitempty"`

	// UtilizationTargets are the cpu/memory Utilization targets with a value.
	// +optional
	UtilizationTargets []UtilizationTarget `json:"utilizationTargets,omitempty"`

	// OtherMetrics lists what the HPA or ScaledObject also scales on besides
	// cpu/memory Utilization targets, e.g. "External", "cpu AverageValue" or
	// a KEDA trigger type.
	// +optional
	OtherMetrics []string `json:"otherMetrics,omitempty"`
}

// UtilizationTarget is a cpu or memory Utilization target of an HPA or of a
// KEDA cpu/memory trigger.
type UtilizationTarget struct {
	// Resource is cpu or memory.
	Resource string `json:"resource"`

	// Container is set for a ContainerResource metric (or a KEDA trigger
	// with containerName); empty means the sum over the pod's containers.
	// +optional
	Container string `json:"container,omitempty"`

	// AverageUtilization is the target in percent of the requests.
	AverageUtilization int32 `json:"averageUtilization"`
}

// ScalingSizing says how a recommended request was chosen.
// +kubebuilder:validation:Enum=PerPod;HPAUtilization;VPABaseline
type ScalingSizing string

const (
	// ScalingSizingPerPod sizes the request from the per-pod usage only.
	ScalingSizingPerPod ScalingSizing = "PerPod"
	// ScalingSizingHPAUtilization sizes the request so that the HPA
	// Utilization target matches the typical per-pod usage at the typical
	// replica count.
	ScalingSizingHPAUtilization ScalingSizing = "HPAUtilization"
	// ScalingSizingVPABaseline lowers the request to the usage baseline of a
	// spiky workload and leaves the peaks to the VPA.
	ScalingSizingVPABaseline ScalingSizing = "VPABaseline"
)

// ReplicaSource says where a replica range comes from.
// +kubebuilder:validation:Enum=History;Current;Fixed
type ReplicaSource string

const (
	// ReplicaSourceHistory is the replica count over the analysis window.
	ReplicaSourceHistory ReplicaSource = "History"
	// ReplicaSourceCurrent is the replica count at analysis time only.
	ReplicaSourceCurrent ReplicaSource = "Current"
	// ReplicaSourceFixed is an HPA with minReplicas equal to maxReplicas.
	ReplicaSourceFixed ReplicaSource = "Fixed"
)

// ReplicaRange is the replica range a recommendation assumed.
type ReplicaRange struct {
	// Min is the lowest replica count observed (within the HPA bounds).
	// +kubebuilder:validation:Minimum=0
	Min int32 `json:"min"`

	// Typical is the median replica count, the count requests are sized for.
	// +kubebuilder:validation:Minimum=0
	Typical int32 `json:"typical"`

	// Max is the highest replica count observed (within the HPA bounds).
	// +kubebuilder:validation:Minimum=0
	Max int32 `json:"max"`

	// Source says where the range comes from.
	Source ReplicaSource `json:"source"`
}

// ResourceScaling explains how one resource of one container was sized.
type ResourceScaling struct {
	// Sizing is how the recommended request was chosen.
	Sizing ScalingSizing `json:"sizing"`

	// PerPodRequest is the request sizing from per-pod usage alone gives.
	// +optional
	PerPodRequest *resource.Quantity `json:"perPodRequest,omitempty"`

	// Request is the recommended request (status.lastAnalysis).
	// +optional
	Request *resource.Quantity `json:"request,omitempty"`

	// TargetUtilization is the HPA Utilization target, in percent, the
	// request was sized for.
	// +optional
	TargetUtilization *int32 `json:"targetUtilization,omitempty"`

	// PerPodUsage is the typical per-pod usage the request was sized from.
	// +optional
	PerPodUsage *resource.Quantity `json:"perPodUsage,omitempty"`

	// PeakToBaseline is the ratio of the P99 to the P50 usage, as a decimal
	// string such as "3.20". Unset when the baseline is zero or unknown.
	// +optional
	PeakToBaseline string `json:"peakToBaseline,omitempty"`

	// Spiky is true when the usage peaks far above its baseline.
	// +optional
	Spiky bool `json:"spiky,omitempty"`

	// Impact estimates how the recommended request changes the utilization
	// a horizontal autoscaler sees and the replica count it settles at.
	// +optional
	Impact *AutoscalerImpact `json:"impact,omitempty"`

	// Reason explains the sizing in one sentence.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// AutoscalerImpact is the estimated effect of a request change on a
// horizontal autoscaler with a Utilization target.
type AutoscalerImpact struct {
	// Autoscaler is the autoscaler as Kind/name.
	Autoscaler string `json:"autoscaler"`

	// TargetUtilization is its Utilization target in percent.
	TargetUtilization int32 `json:"targetUtilization"`

	// PerPodUsage is the typical per-pod usage the estimate is based on.
	// +optional
	PerPodUsage *resource.Quantity `json:"perPodUsage,omitempty"`

	// CurrentRequest is the request the workload runs with.
	// +optional
	CurrentRequest *resource.Quantity `json:"currentRequest,omitempty"`

	// CurrentUtilization is the estimated utilization, in percent, at the
	// current request and the typical replica count.
	// +optional
	CurrentUtilization *int32 `json:"currentUtilization,omitempty"`

	// RecommendedUtilization is the estimated utilization, in percent, at
	// the recommended request and the typical replica count.
	// +optional
	RecommendedUtilization *int32 `json:"recommendedUtilization,omitempty"`

	// TypicalReplicas is the typical replica count.
	TypicalReplicas int32 `json:"typicalReplicas"`

	// EstimatedReplicas is the replica count the autoscaler is estimated to
	// settle at with the recommended request, within its bounds.
	// +optional
	EstimatedReplicas *int32 `json:"estimatedReplicas,omitempty"`

	// Message explains the estimate in one sentence.
	Message string `json:"message"`
}

// ContainerScaling explains how one container's requests were sized.
type ContainerScaling struct {
	// Name is the container name.
	Name string `json:"name"`

	// +optional
	CPU *ResourceScaling `json:"cpu,omitempty"`

	// +optional
	Memory *ResourceScaling `json:"memory,omitempty"`
}

// VPAContainerBounds are recommended VPA minAllowed/maxAllowed values of one
// container, next to the values the VPA has now.
type VPAContainerBounds struct {
	// Name is the container name.
	Name string `json:"name"`

	// MinAllowed is the recommended minAllowed.
	// +optional
	MinAllowed *ResourceValues `json:"minAllowed,omitempty"`

	// MaxAllowed is the recommended maxAllowed.
	// +optional
	MaxAllowed *ResourceValues `json:"maxAllowed,omitempty"`

	// CurrentMinAllowed is the VPA's minAllowed for the container, if known.
	// +optional
	CurrentMinAllowed *ResourceValues `json:"currentMinAllowed,omitempty"`

	// CurrentMaxAllowed is the VPA's maxAllowed for the container, if known.
	// +optional
	CurrentMaxAllowed *ResourceValues `json:"currentMaxAllowed,omitempty"`
}

// VPARecommendation holds recommended bounds for a VerticalPodAutoscaler.
type VPARecommendation struct {
	// Name is the VPA name.
	Name string `json:"name"`

	// UpdateMode is the VPA update mode.
	// +optional
	UpdateMode string `json:"updateMode,omitempty"`

	// WriteBack is true when Git write-back applies the bounds (raw
	// write-back, updateMode other than Off). With Off they are only
	// recommended.
	WriteBack bool `json:"writeBack"`

	// Containers holds the recommended bounds per container.
	// +optional
	Containers []VPAContainerBounds `json:"containers,omitempty"`

	// Reason explains the recommendation in one sentence.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// ScalingConflict is a combination of autoscalers that act on the same
// resource. Sartor flags it and does not try to resolve it.
type ScalingConflict struct {
	// Resource is cpu or memory; empty when the conflict is not about one resource.
	// +optional
	Resource string `json:"resource,omitempty"`

	// Autoscalers names the conflicting autoscalers as Kind/name.
	Autoscalers []string `json:"autoscalers"`

	// Message explains the conflict and what Sartor did.
	Message string `json:"message"`
}

// ScalingSummary is how the last recommendation accounts for the workload's
// autoscalers and usage pattern.
type ScalingSummary struct {
	// Autoscalers names the autoscalers the recommendation accounted for, as Kind/name.
	// +optional
	Autoscalers []string `json:"autoscalers,omitempty"`

	// Replicas is the replica range the recommendation assumed.
	// +optional
	Replicas *ReplicaRange `json:"replicas,omitempty"`

	// AlignedResources lists the resources (cpu, memory) whose requests were
	// sized for an HPA Utilization target. Raw write-back does not rescale
	// the matching ScaledObject Utilization triggers.
	// +optional
	AlignedResources []string `json:"alignedResources,omitempty"`

	// Containers explains the sizing of every container.
	// +optional
	Containers []ContainerScaling `json:"containers,omitempty"`

	// VPA holds recommended VPA bounds for spiky workloads.
	// +optional
	VPA []VPARecommendation `json:"vpa,omitempty"`

	// Conflicts lists autoscalers that act on the same resource.
	// +optional
	Conflicts []ScalingConflict `json:"conflicts,omitempty"`

	// Conversion shows what replacing the cpu and memory Utilization targets
	// of the autoscaler with fixed values would allow. Unset when no
	// horizontal autoscaler scales on cpu or memory.
	// +optional
	Conversion *TargetConversion `json:"conversion,omitempty"`

	// Reason summarizes the recommendation in a short sentence.
	Reason string `json:"reason"`
}

// PRState represents the state of a Pull Request.
// +kubebuilder:validation:Enum=pending;open;merged;closed
type PRState string

const (
	// PRStatePending indicates the PR has not yet been created.
	PRStatePending PRState = "pending"
	// PRStateOpen indicates the PR is open and awaiting review/merge.
	PRStateOpen PRState = "open"
	// PRStateMerged indicates the PR has been merged.
	PRStateMerged PRState = "merged"
	// PRStateClosed indicates the PR was closed without merging.
	PRStateClosed PRState = "closed"
)

// TailoringStatus defines the observed state of Tailoring.
type TailoringStatus struct {
	// Conditions represent the current state of the Tailoring resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastAnalysis contains the results of the most recent analysis.
	// +optional
	LastAnalysis *AnalysisResult `json:"lastAnalysis,omitempty"`

	// Policies are the names of the policies that the last analysis used, the
	// highest priority first. Only a server that analyzes the cluster has policies.
	// +listType=atomic
	// +optional
	Policies []string `json:"policies,omitempty"`

	// ProfileRecommendation is the usage pattern of the workload at the last
	// analysis and the strategy settings that suit it.
	// +optional
	ProfileRecommendation *ProfileRecommendation `json:"profileRecommendation,omitempty"`

	// RecommendationHistory holds one point per UTC day with a successful
	// analysis, oldest first. The controller keeps the newest 35.
	// +listType=atomic
	// +optional
	RecommendationHistory []RecommendationPoint `json:"recommendationHistory,omitempty"`

	// Changes records the pull or merge requests Sartor opened, newest first.
	// The controller keeps the newest 10.
	// +listType=atomic
	// +optional
	Changes []ChangeRecord `json:"changes,omitempty"`

	// VPADetected indicates if a VPA exists for the target workload.
	// +optional
	VPADetected bool `json:"vpaDetected,omitempty"`

	// Autoscalers lists the autoscalers detected for the target workload at
	// the last analysis.
	// +optional
	Autoscalers []DetectedAutoscaler `json:"autoscalers,omitempty"`

	// Scaling explains how the last recommendation accounts for the
	// autoscalers (HPA, KEDA, VPA) and the usage pattern of the workload.
	// +optional
	Scaling *ScalingSummary `json:"scaling,omitempty"`

	// OOMKilledContainers lists the containers whose last termination was an
	// OOM kill at the last analysis (from metrics). Their memory is not lowered.
	// +optional
	OOMKilledContainers []string `json:"oomKilledContainers,omitempty"`

	// Provisioning tells whether the workload requested too much or too
	// little at the last analysis.
	// +optional
	Provisioning ProvisioningState `json:"provisioning,omitempty"`

	// ConsecutiveFailures counts the failed analyses since the last
	// successful one; retries back off exponentially.
	// +optional
	ConsecutiveFailures int32 `json:"consecutiveFailures,omitempty"`

	// ObservedTarget is the workload that LastAnalysis and the rest of this
	// status describe. When it differs from spec.target, they do not apply to
	// the new target: they are removed when the analysis of that one starts,
	// except for the pull requests, which name their own target in Changes.
	// Unset when the status was last written by a version without this field.
	// +optional
	ObservedTarget *TargetIdentity `json:"observedTarget,omitempty"`

	// PodSource tells which objects create the pods of the target. Unset for a
	// Deployment, StatefulSet or DaemonSet, which do so themselves.
	// +optional
	PodSource *PodSource `json:"podSource,omitempty"`

	// TargetFound indicates if the target workload exists.
	// +optional
	TargetFound bool `json:"targetFound,omitempty"`

	// NextAnalysisTime is when the next analysis is scheduled.
	// +optional
	NextAnalysisTime *metav1.Time `json:"nextAnalysisTime,omitempty"`

	// ObservedGeneration is the metadata.generation of the spec that
	// LastAnalysis was computed from. Spec changes are picked up by the next
	// scheduled analysis. Only a change of the target triggers one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// PRState is the current state of the Pull Request.
	// +optional
	PRState PRState `json:"prState,omitempty"`

	// PRUrl is the URL of the Pull Request.
	// +optional
	PRUrl string `json:"prUrl,omitempty"`

	// PRNumber is the number of the Pull Request.
	// +optional
	PRNumber int `json:"prNumber,omitempty"`

	// CommitSHA is the SHA of the commit created for this recommendation.
	// +optional
	CommitSHA string `json:"commitSha,omitempty"`

	// BranchName is the name of the branch created for this recommendation.
	// +optional
	BranchName string `json:"branchName,omitempty"`

	// Ignored indicates the last pull request was closed without merging and
	// carries the sartor-ignore label. While true, Sartor keeps analyzing the
	// workload and updating its recommendation, but writes nothing to Git.
	// Reopening the pull request or removing the label clears it.
	// +optional
	Ignored bool `json:"ignored,omitempty"`

	// MergedAt is when the PR was merged.
	// +optional
	MergedAt *metav1.Time `json:"mergedAt,omitempty"`

	// PRMessage contains any error or status message.
	// +optional
	PRMessage string `json:"prMessage,omitempty"`

	// GitOps tells which GitOps tools deploy the target, as of the last analysis.
	// Unset when that was not checked, as in metrics-only mode.
	// +optional
	GitOps *GitOpsStatus `json:"gitOps,omitempty"`

	// ArgoCDApp is the name of the ArgoCD Application managing this workload,
	// if gitOps has one.
	// +optional
	ArgoCDApp string `json:"argoCDApp,omitempty"`

	// ArgoCDSyncTriggered indicates if ArgoCD sync was triggered after merge.
	// +optional
	ArgoCDSyncTriggered bool `json:"argoCDSyncTriggered,omitempty"`

	// ArgoCDSyncTime is when the ArgoCD sync was triggered.
	// +optional
	ArgoCDSyncTime *metav1.Time `json:"argoCDSyncTime,omitempty"`

	// LastPRUpdateTime is when the PR was last updated.
	// +optional
	LastPRUpdateTime *metav1.Time `json:"lastPRUpdateTime,omitempty"`

	// Summary is the short form of the last result from a Sartor server, when
	// the agent of the server runs in this cluster. The server has the rest.
	// +optional
	Summary *ResultSummary `json:"summary,omitempty"`

	// ForecastTrigger records the trigger that lets KEDA scale on the
	// forecast: where it stands in Git and what Sartor wrote for it.
	// +optional
	ForecastTrigger *ForecastTrigger `json:"forecastTrigger,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Target",type="string",JSONPath=".spec.target.name"
// +kubebuilder:printcolumn:name="Kind",type="string",JSONPath=".spec.target.kind"
// +kubebuilder:printcolumn:name="FitProfile",type="string",JSONPath=".spec.fitProfileRef.name"
// +kubebuilder:printcolumn:name="Paused",type="boolean",JSONPath=".spec.paused"
// +kubebuilder:printcolumn:name="VPA",type="boolean",JSONPath=".status.vpaDetected"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Tailoring is the Schema for the tailorings API.
// It defines the optimization settings for a specific workload.
type Tailoring struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec defines the desired state of Tailoring.
	// +kubebuilder:validation:Required
	Spec TailoringSpec `json:"spec"`

	// Status defines the observed state of Tailoring.
	// +optional
	Status TailoringStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TailoringList contains a list of Tailoring.
type TailoringList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Tailoring `json:"items"`
}

// TargetNamespace returns the namespace of the target workload:
// spec.target.namespace, or the Tailoring's own namespace when unset.
func (t *Tailoring) TargetNamespace() string {
	if t.Spec.Target.Namespace != "" {
		return t.Spec.Target.Namespace
	}
	return t.Namespace
}
