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

// ChangeVerification is what happened to the workload after a pull or merge
// request of Sartor was merged.
type ChangeVerification struct {
	// Phase is AwaitingRollout until the written values are live, then
	// Observing, and finally Verified, Regressed or Inconclusive.
	Phase VerificationPhase `json:"phase"`

	// ObserveUntil is when the observation ends. The result follows with the
	// next analysis. Unset before the written values are live.
	// +optional
	ObserveUntil *metav1.Time `json:"observeUntil,omitempty"`

	// CheckedAt is when the phase was last evaluated.
	// +optional
	CheckedAt *metav1.Time `json:"checkedAt,omitempty"`

	// Message explains the phase and names the evidence.
	// +optional
	Message string `json:"message,omitempty"`

	// After holds the signals of the written containers since RolledOutAt.
	// +listType=atomic
	// +optional
	After []ContainerSignals `json:"after,omitempty"`
}

// VerificationPhase is the state of a ChangeVerification.
// +kubebuilder:validation:Enum=AwaitingRollout;Observing;Verified;Regressed;Inconclusive
type VerificationPhase string

const (
	// VerificationAwaitingRollout means the written values are not live yet.
	VerificationAwaitingRollout VerificationPhase = "AwaitingRollout"
	// VerificationObserving means the values are live and the workload is
	// watched for OOM kills and CPU throttling.
	VerificationObserving VerificationPhase = "Observing"
	// VerificationVerified means the workload ran no shorter of CPU or memory
	// than before the change.
	VerificationVerified VerificationPhase = "Verified"
	// VerificationRegressed means it had more OOM kills or was throttled more.
	VerificationRegressed VerificationPhase = "Regressed"
	// VerificationInconclusive means it can't be told, for example because the
	// values never became live or the signals are unknown.
	VerificationInconclusive VerificationPhase = "Inconclusive"
)
