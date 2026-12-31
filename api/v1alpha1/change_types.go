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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MaxChangeRecords is how many change records a Tailoring keeps, about 70
// days at the default cooldown of 7 days.
const MaxChangeRecords = 10

// ChangeRecord is one pull or merge request (PR or MR) Sartor opened for the
// workload: the resources it changes and what became of it.
type ChangeRecord struct {
	// ID is what a Sartor server calls the change, already before there is a PR or
	// MR. The controller doesn't set it.
	// +optional
	ID string `json:"id,omitempty"`

	// Target is the workload the PR or MR changes. It can differ from
	// spec.target when that was changed later. Unset when it is not known.
	// +optional
	Target *TargetIdentity `json:"target,omitempty"`

	// Provider is the type of the Git provider, such as github or gitlab.
	// +optional
	Provider string `json:"provider,omitempty"`

	// PRNumber is the PR number, or the MR iid on GitLab. It is 0 without one.
	PRNumber int `json:"prNumber"`

	// PRUrl is the web URL of the PR or MR.
	// +optional
	PRUrl string `json:"prUrl,omitempty"`

	// State is open, merged, or closed without merging.
	// +kubebuilder:validation:Enum=open;merged;closed
	State string `json:"state"`

	// CreatedAt is when Sartor first wrote to the PR or MR. For one opened
	// before records were kept it is the last known write or merge time.
	CreatedAt metav1.Time `json:"createdAt"`

	// MergedAt is the merge time reported by the Git provider.
	// +optional
	MergedAt *metav1.Time `json:"mergedAt,omitempty"`

	// MergeCommitSHA is the commit the merge left on the base branch.
	// +optional
	MergeCommitSHA string `json:"mergeCommitSHA,omitempty"`

	// RolledOutAt is when an analysis first saw the written values live, which
	// can be up to one analysis interval after they were rolled out. That
	// includes the scaling targets.
	// +optional
	RolledOutAt *metav1.Time `json:"rolledOutAt,omitempty"`

	// Replicas is the workload's desired replica count at the last analysis
	// before the merge was seen; until then, at the last analysis before
	// CreatedAt. Unset when the metrics backend did not report it.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// PodSecondsPerDay is lastAnalysis.podSecondsPerDay at the same time as
	// Replicas, for pods that run to completion.
	// +kubebuilder:validation:Minimum=0
	// +optional
	PodSecondsPerDay *int64 `json:"podSecondsPerDay,omitempty"`

	// Before holds the live requests and limits of the written containers
	// from before Sartor's first commit. It is empty when the PR or MR was
	// opened before records were kept.
	// +listType=atomic
	Before []ContainerResourcesRecord `json:"before"`

	// Written holds the last requests and limits written to Git. A value
	// that is absent was not written. It is empty when Before is.
	// +listType=atomic
	Written []ContainerResourcesRecord `json:"written"`

	// Autoscaling holds the scaling targets that the PR or MR converts, in the
	// same commit as the resources. Unset when it changes none.
	// +optional
	Autoscaling *ChangeAutoscaling `json:"autoscaling,omitempty"`

	// Baseline holds the signals of the written containers from the last
	// analysis before the merge; until then, before Sartor's last commit. An
	// absent value is unknown.
	// +listType=atomic
	// +optional
	Baseline []ContainerSignals `json:"baseline,omitempty"`

	// BaselineWindow is the period Baseline covers.
	// +optional
	BaselineWindow *metav1.Duration `json:"baselineWindow,omitempty"`

	// Verification tells whether the workload still had enough CPU and memory
	// after the merge. Unset until the PR or MR is merged.
	// +optional
	Verification *ChangeVerification `json:"verification,omitempty"`

	// Applied is set for a change that the agent of the cluster applies without
	// Git, and nil for a PR or MR. State is open then until new pods get the
	// values, merged from then on, and closed when they don't get them any more.
	// +optional
	Applied *ChangeApplied `json:"applied,omitempty"`
}

// ChangeApplied is how far the agent is with a change. More is in the
// AppliedResources of the namespace.
type ChangeApplied struct {
	// Phase is empty until the agent has the change.
	// +optional
	Phase AppliedPhase `json:"phase,omitempty"`
	// Reason is a word for programs. It says why the change is in this phase.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message is for people.
	// +optional
	Message string `json:"message,omitempty"`
	// Since is when the last step was made.
	// +optional
	Since *metav1.Time `json:"since,omitempty"`
	// Over is true when the agent doesn't have the change any more, so nothing can become
	// of it.
	// +optional
	Over bool `json:"over,omitempty"`
}

// ChangeAutoscaling is what a change does to the scaling targets of a workload.
type ChangeAutoscaling struct {
	// Path is the file with the targets.
	Path string `json:"path"`

	// Targets are the converted targets, before and after the change.
	// +listType=atomic
	Targets []ConversionTarget `json:"targets"`

	// LiveAt is when an analysis first saw all of them in the cluster.
	// +optional
	LiveAt *metav1.Time `json:"liveAt,omitempty"`
}

// ContainerResourcesRecord is the requests and limits of one container.
type ContainerResourcesRecord struct {
	// Name is the container name.
	Name string `json:"name"`

	ResourceRequirements `json:",inline"`
}
