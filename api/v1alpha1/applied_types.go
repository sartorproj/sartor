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

// AppliedResourcesName is the name of the only AppliedResources of a namespace. The
// admission policy looks for nothing else.
const AppliedResourcesName = "applied"

// PausedByAgent is AppliedResources.PausedBy when the agent paused by itself.
const PausedByAgent = "agent"

// AppliedPhase is how far a change is that is applied in the cluster.
type AppliedPhase string

// The phases, in their order. After Watching come those in which a change stays.
const (
	// AppliedChecking means that nothing was changed yet.
	AppliedChecking AppliedPhase = "Checking"
	// AppliedFirst means that one running pod has the values, and is watched.
	AppliedFirst AppliedPhase = "First"
	// AppliedBatches means that new pods get the values, and running ones in groups.
	AppliedBatches AppliedPhase = "Batches"
	// AppliedWaiting means that some pods only get the values when they are replaced.
	AppliedWaiting AppliedPhase = "Waiting"
	// AppliedWatching means that all pods have the values.
	AppliedWatching AppliedPhase = "Watching"
	// AppliedDone means that nothing got worse in the time after that.
	AppliedDone AppliedPhase = "Done"
	// AppliedUndoing means that running pods are given back what they had.
	AppliedUndoing AppliedPhase = "Undoing"
	AppliedUndone  AppliedPhase = "Undone"
	// AppliedFailed means that the agent doesn't go on, and a person has to look.
	AppliedFailed AppliedPhase = "Failed"
	// AppliedSuperseded means that the workload itself has other values now.
	AppliedSuperseded AppliedPhase = "Superseded"
)

// AppliedValues are the requests and limits of a container. A value that is missing
// isn't set.
type AppliedValues struct {
	// +optional
	CPURequest *resource.Quantity `json:"cpuRequest,omitempty"`
	// +optional
	CPULimit *resource.Quantity `json:"cpuLimit,omitempty"`
	// +optional
	MemoryRequest *resource.Quantity `json:"memoryRequest,omitempty"`
	// +optional
	MemoryLimit *resource.Quantity `json:"memoryLimit,omitempty"`
}

// AppliedContainer is what a change does to a container.
type AppliedContainer struct {
	// Template is what a new pod has without the change. New pods only get other values
	// while that is so.
	Template AppliedValues `json:"template"`
	// From is what new pods had before the change. Once it is undone, it is what running
	// pods get back.
	From AppliedValues `json:"from"`
	// To is what running pods get.
	To AppliedValues `json:"to"`
	// NewPods is what new pods get while the change is active. It is the same as To once
	// one running pod has done well with it, and that of the change before until then.
	// +optional
	NewPods *AppliedValues `json:"newPods,omitempty"`
	// Earlier are other values that running pods can still have, from changes before.
	// +optional
	// +kubebuilder:validation:MaxItems=10
	Earlier []AppliedValues `json:"earlier,omitempty"`
}

// AppliedNotice is something a person should know.
type AppliedNotice struct {
	// Reason is a word for programs.
	Reason string `json:"reason"`
	// Message is for people.
	Message string `json:"message"`
	// Count is how many pods it is about.
	// +optional
	Count int32 `json:"count,omitempty"`
	// Pods are the names of some of them.
	// +optional
	// +kubebuilder:validation:MaxItems=10
	Pods []string `json:"pods,omitempty"`
}

// AppliedResizeNotPossible is the reason of a change that failed because nodes or Kubernetes didn't
// let running pods have the values, and no pod ever ran with them.
const AppliedResizeNotPossible = "ResizeNotPossible"

// AppliedNoneTried begins the message of a change that no pod could try. The cause comes after it.
const AppliedNoneTried = "No pod could try the values, so new pods don't get them. "

// AppliedWorkload is the last change of a workload.
type AppliedWorkload struct {
	// UID is that of the workload.
	UID string `json:"uid"`
	// Change is the id of the change on the server.
	// +kubebuilder:validation:MaxLength=64
	Change string `json:"change"`
	// Revision grows with each change of the workload.
	Revision int64 `json:"revision"`
	// Active is true while new pods get other values than those of the workload.
	// +optional
	Active bool `json:"active,omitempty"`
	// ActiveAt is since when they get those of this change.
	// +optional
	ActiveAt *metav1.Time `json:"activeAt,omitempty"`
	// TriedAt is when a pod had run with all values of this change for long enough, and was
	// ready. Values that only new pods can get are active before that.
	// +optional
	TriedAt *metav1.Time `json:"triedAt,omitempty"`
	// Untried is true from the beginning of a change until a pod runs with its values, however
	// short that is.
	// +optional
	Untried bool `json:"untried,omitempty"`
	// AskedPod is the UID of the pod that was asked to try the values first. It is in the record
	// before that pod is changed, so that another agent knows that a pod may have had them even
	// when it never saw it with them.
	// +optional
	AskedPod string `json:"askedPod,omitempty"`
	// HeldSince is since when a begun change may not go on, for example because of a pause.
	// +optional
	HeldSince *metav1.Time `json:"heldSince,omitempty"`
	// HeldSeconds is how long it was held before that. Neither counts towards the time that it
	// has to find a pod that does well.
	// +optional
	HeldSeconds int64 `json:"heldSeconds,omitempty"`
	// EarlierChange is the id of the change before, as long as new pods still get the
	// values of that one.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	EarlierChange string `json:"earlierChange,omitempty"`
	// EarlierUntil is until when a pod that restarts or isn't ready also counts against
	// the values of changes before. Running out of memory always does.
	// +optional
	EarlierUntil *metav1.Time `json:"earlierUntil,omitempty"`
	// Automatic is true when a policy allowed the change, and no person approved it.
	// +optional
	Automatic bool `json:"automatic,omitempty"`

	Phase AppliedPhase `json:"phase"`
	// Reason is a word for programs. It says why the change is in this phase.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message is for people.
	// +optional
	Message string `json:"message,omitempty"`
	// Since is when the last step was made.
	Since metav1.Time `json:"since"`
	// StartBefore is when the change ends if it hasn't begun.
	StartBefore metav1.Time `json:"startBefore"`
	// StartedAt is when the first pod was changed, or new pods got the values.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// RolledOutAt is when all pods had the values.
	// +optional
	RolledOutAt *metav1.Time `json:"rolledOutAt,omitempty"`
	// PodRevision is that of the pods when the change began.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	PodRevision string `json:"podRevision,omitempty"`
	// OnlyMore is true when undoing may only give running pods more.
	// +optional
	OnlyMore bool `json:"onlyMore,omitempty"`

	// Wanted is how many pods there should be, and Live how many of them have the
	// values. For a change that is superseded, these are pods that haven't been replaced.
	// +optional
	Wanted int32 `json:"wanted,omitempty"`
	// +optional
	Live int32 `json:"live,omitempty"`
	// Notices say why pods don't have the values, and what else is unusual.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	Notices []AppliedNotice `json:"notices,omitempty"`

	// Containers are those that change, by name.
	// +kubebuilder:validation:MaxProperties=50
	Containers map[string]AppliedContainer `json:"containers"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=appliedresources,singular=appliedresources
// +kubebuilder:printcolumn:name="Stopped",type="boolean",JSONPath=".stopped"
// +kubebuilder:printcolumn:name="Paused",type="boolean",JSONPath=".paused"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'applied'",message="the name has to be applied"

// AppliedResources has the requests and limits that pods of a namespace get instead of
// those of their workload. The agent writes it, and an admission policy reads it when a
// pod is created. It doesn't prove that anybody has approved the values.
//
// To stop at once, also without Sartor:
//
//	kubectl patch appliedresources applied -n NAMESPACE --type merge -p '{"stopped":true,"stoppedBy":null}'
type AppliedResources struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Stopped means that new pods get the values of their workload, and that the agent
	// doesn't change any pod.
	// +optional
	Stopped bool `json:"stopped,omitempty"`
	// StoppedBy is the id of the stop on the server. When it is missing, somebody
	// stopped it in the cluster, and only they can end it.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	StoppedBy string `json:"stoppedBy,omitempty"`
	// Paused means that no change begins or goes on. Undoing does, and new pods still
	// get the values.
	// +optional
	Paused bool `json:"paused,omitempty"`
	// PausedBy is the id of the pause on the server, or agent.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	PausedBy string `json:"pausedBy,omitempty"`
	// AgentPaused is true when the agent has begun this pause by itself, also when somebody
	// has paused the changes since. It means nothing without a pause.
	// +optional
	AgentPaused bool `json:"agentPaused,omitempty"`
	// BrakeRevision is that of the last message of the server about a pause or stop. One
	// that is older changes nothing.
	// +optional
	BrakeRevision int64 `json:"brakeRevision,omitempty"`
	// UndoneAt is when the agent has undone changes on its own.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	UndoneAt []metav1.Time `json:"undoneAt,omitempty"`

	// Notices are about all workloads of the namespace.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	Notices []AppliedNotice `json:"notices,omitempty"`
	// Workloads are by kind and name, such as Deployment/cart.
	// +optional
	// +kubebuilder:validation:MaxProperties=200
	Workloads map[string]AppliedWorkload `json:"workloads,omitempty"`
}

// +kubebuilder:object:root=true

// AppliedResourcesList contains a list of AppliedResources.
type AppliedResourcesList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AppliedResources `json:"items"`
}
