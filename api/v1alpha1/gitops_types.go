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

// GitOpsTool is a tool that applies files from Git to the cluster.
type GitOpsTool string

// The tools that Sartor detects.
const (
	GitOpsToolFlux   GitOpsTool = "flux"
	GitOpsToolArgoCD GitOpsTool = "argocd"
)

// Reasons of the warnings about how a workload is deployed.
const (
	// GitOpsNoOwner means that no tool was found.
	GitOpsNoOwner = "NoOwner"
	// GitOpsGenerated means that another resource created the target, so what
	// its labels say about a tool doesn't count.
	GitOpsGenerated = "Generated"
	// GitOpsSeveralOwners means that several tools claim the target.
	GitOpsSeveralOwners = "SeveralOwners"
	// GitOpsOtherOwner means that spec.writeBack is for a resource of Flux that
	// isn't the owner.
	GitOpsOtherOwner = "OtherOwner"
	// GitOpsReconcileDisabled means that Flux is told not to update the target.
	GitOpsReconcileDisabled = "ReconcileDisabled"
	// GitOpsSuspended means that the owner, or what applies it, is suspended.
	GitOpsSuspended = "Suspended"
	// GitOpsNotReady means that the owner failed.
	GitOpsNotReady = "NotReady"
	// GitOpsOverridden means that the HelmRelease sets the values from another
	// place, which wins.
	GitOpsOverridden = "Overridden"
	// GitOpsLivePatches means that Sartor changes the target in the cluster
	// too, which the owner can revert.
	GitOpsLivePatches = "LivePatches"
	// GitOpsOtherWriter means that a stage of Kargo replaces the resources in the
	// file that Sartor changes. Only a server with agents knows it.
	GitOpsOtherWriter = "OtherWriter"
)

// GitOpsStatus tells which GitOps tools deploy the target. It never stops a
// write-back.
type GitOpsStatus struct {
	// Owners are the resources that apply the target. Empty when none was
	// found; several when more than one tool claims it.
	// +listType=atomic
	Owners []GitOpsOwner `json:"owners"`

	// Warnings are reasons why a change in Git may not reach the target.
	// +optional
	// +listType=atomic
	Warnings []GitOpsWarning `json:"warnings,omitempty"`

	// Note says what could not be found out: about Flux although spec.flux.enabled
	// is set in the Atelier, or about the steps of Kargo.
	// +optional
	Note string `json:"note,omitempty"`
}

// GitOpsOwner is a resource of a GitOps tool.
type GitOpsOwner struct {
	// Tool is flux or argocd.
	Tool GitOpsTool `json:"tool"`

	// Kind is HelmRelease, Kustomization or Application.
	Kind string `json:"kind"`

	// Namespace is the namespace of the resource. For an Application it is only
	// known when that is not the one of Argo CD.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Name is the name of the resource.
	Name string `json:"name"`

	// Suspended is spec.suspend of a resource of Flux. Unset when it was not
	// read, which needs spec.flux.enabled in the Atelier.
	// +optional
	Suspended *bool `json:"suspended,omitempty"`

	// Ready is the Ready condition of a resource of Flux. Unset when it was not
	// read, or when Flux is still working on it.
	// +optional
	Ready *bool `json:"ready,omitempty"`
}

// GitOpsWarning is a reason why a change in Git may not reach the target.
type GitOpsWarning struct {
	// Reason is NoOwner, Generated, SeveralOwners, OtherOwner,
	// ReconcileDisabled, Suspended, NotReady, Overridden or LivePatches.
	Reason string `json:"reason"`

	// Message explains it.
	Message string `json:"message"`
}
