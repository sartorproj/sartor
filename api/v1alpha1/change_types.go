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

	// Fix is what somebody asked for because of an alert. It stays in the open PR
	// or MR: later updates write nothing lower and keep its reason. The controller
	// doesn't set it.
	// +optional
	Fix *ChangeFix `json:"fix,omitempty"`

	// Autoscaling holds the scaling targets that the PR or MR converts, in the
	// same commit as the resources. Unset when it changes none.
	// +optional
	Autoscaling *ChangeAutoscaling `json:"autoscaling,omitempty"`

	// Trigger is what the PR or MR does to the trigger that lets KEDA scale on
	// the forecast. Unset when it changes none. With an empty Written, the PR or
	// MR changes nothing else, and there is no Verification.
	// +optional
	Trigger *ChangeTrigger `json:"trigger,omitempty"`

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
	// after the merge. Unset until the PR or MR is merged, and when it changes
	// only the trigger for the forecast.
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
	// TriedAt is when a pod had run with all values for long enough, and was ready.
	// +optional
	TriedAt *metav1.Time `json:"triedAt,omitempty"`
	// Wanted is how many pods should have the values, from the agent. Zero when the agent
	// hasn't said it, or an agent of an earlier version hasn't said it any more.
	// +optional
	Wanted int32 `json:"wanted,omitempty"`
	// Untried is true while no pod is known to have run with the values, however short that was.
	// An agent of an earlier version doesn't say it, so it is false then too.
	// +optional
	Untried bool `json:"untried,omitempty"`
	// Over is true when the agent doesn't have the change any more, so nothing can become
	// of it.
	// +optional
	Over bool `json:"over,omitempty"`
	// Automatic is true when a policy allowed the change, and no person approved it.
	// +optional
	Automatic bool `json:"automatic,omitempty"`
	// InGit says what became of the PR or MR that Sartor opens on its own for an automatic
	// change, so that Git gets the same values.
	// +optional
	InGit *AppliedInGit `json:"inGit,omitempty"`
}

// AppliedInGit is the PR or MR for a change that an agent has applied automatically.
type AppliedInGit struct {
	// State is Waiting until Git can be asked again, WaitingForApproval until somebody has approved
	// it, Opened, NotNeeded when there is nothing to write, nowhere to write it, or Sartor leaves an open
	// one as it is, or Closed when Sartor closed it after the change was undone.
	// +kubebuilder:validation:Enum=Waiting;WaitingForApproval;Opened;NotNeeded;Closed
	State InGitState `json:"state"`
	// Message says why.
	// +optional
	Message string `json:"message,omitempty"`
	// Change is the id of the change that has the PR or MR, or that waits for the approval.
	// +optional
	Change string `json:"change,omitempty"`
	// TryAt is when Git is asked again, to open the PR or MR or to close it.
	// +optional
	TryAt *metav1.Time `json:"tryAt,omitempty"`
}

// InGitState is how far the PR or MR of an automatic change is.
type InGitState string

// The values of InGitState.
const (
	InGitWaiting            InGitState = "Waiting"
	InGitWaitingForApproval InGitState = "WaitingForApproval"
	InGitOpened             InGitState = "Opened"
	InGitNotNeeded          InGitState = "NotNeeded"
	InGitClosed             InGitState = "Closed"
)

// ChangeFix is a fix for an alert in a PR or MR.
type ChangeFix struct {
	// Why explains it in the description of the PR or MR, as Markdown.
	// +optional
	Why string `json:"why,omitempty"`

	// Values are the requests and limits that were asked for.
	// +listType=atomic
	Values []ContainerResourcesRecord `json:"values"`

	// ClosedBecause says why Sartor closed the PR or MR.
	// +optional
	ClosedBecause string `json:"closedBecause,omitempty"`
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

// ChangeTriggerAction is what a change does to the trigger.
// +kubebuilder:validation:Enum=added;updated;removed
type ChangeTriggerAction string

// The actions.
const (
	ChangeTriggerAdded   ChangeTriggerAction = "added"
	ChangeTriggerUpdated ChangeTriggerAction = "updated"
	ChangeTriggerRemoved ChangeTriggerAction = "removed"
)

// ChangeTriggerResult is what was seen of the change after the merge.
// +kubebuilder:validation:Enum=notApplied;applied;read;notRead
type ChangeTriggerResult string

// The results. The last analysis has seen them.
const (
	// ChangeTriggerNotApplied means that the ScaledObject in the cluster isn't
	// changed yet.
	ChangeTriggerNotApplied ChangeTriggerResult = "notApplied"
	// ChangeTriggerApplied means that the ScaledObject is changed. For a trigger
	// that was removed it is the last one, otherwise KEDA hasn't read it yet.
	ChangeTriggerApplied ChangeTriggerResult = "applied"
	// ChangeTriggerRead means that KEDA has read the trigger after the change.
	ChangeTriggerRead ChangeTriggerResult = "read"
	// ChangeTriggerNotRead means that KEDA hasn't read the trigger for 10 minutes
	// after the ScaledObject was changed.
	ChangeTriggerNotRead ChangeTriggerResult = "notRead"
)

// ChangeTrigger is what a change does to the trigger that lets KEDA scale on the
// forecast, and what came of it.
type ChangeTrigger struct {
	// ScaledObject is the one with the trigger.
	ScaledObject string `json:"scaledObject"`

	// Action is added, updated or removed.
	Action ChangeTriggerAction `json:"action"`

	// URL is where KEDA reads the forecast. Unset when the trigger is removed.
	// +optional
	URL string `json:"url,omitempty"`

	// FallbackReplicas is the number of pods of the fallback that the change
	// writes, 0 when it takes the fallback out. Unset when it doesn't change it.
	// +optional
	FallbackReplicas *int32 `json:"fallbackReplicas,omitempty"`

	// Result is what the last analysis saw. Unset until the PR or MR is merged.
	// +optional
	Result ChangeTriggerResult `json:"result,omitempty"`

	// AppliedAt is when an analysis first saw the change in the cluster.
	// +optional
	AppliedAt *metav1.Time `json:"appliedAt,omitempty"`
}

// OnlyTrigger reports whether the change is only about the trigger for the
// forecast, so there are no requests or limits to verify.
func (c *ChangeRecord) OnlyTrigger() bool { return c.Trigger != nil && len(c.Written) == 0 }

// ContainerResourcesRecord is the requests and limits of one container.
type ContainerResourcesRecord struct {
	// Name is the container name.
	Name string `json:"name"`

	ResourceRequirements `json:",inline"`
}
