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

// ForecastTriggerState is where the trigger that lets KEDA scale on the
// forecast stands in Git.
type ForecastTriggerState string

const (
	// ForecastTriggerProposed means that an open pull request adds it.
	ForecastTriggerProposed ForecastTriggerState = "proposed"
	// ForecastTriggerInGit means that Git has it on the base branch.
	ForecastTriggerInGit ForecastTriggerState = "inGit"
	// ForecastTriggerRemoved means that somebody took it out. Sartor doesn't
	// add it again until the mode is turned off and on again.
	ForecastTriggerRemoved ForecastTriggerState = "removed"
)

// ForecastTrigger records what Sartor did about that trigger. It is only set
// while a server writes it. When the mode stops being write, it goes away once
// Git no longer has the trigger.
type ForecastTrigger struct {
	// ScaledObject is the one that has the trigger.
	// +optional
	ScaledObject string `json:"scaledObject,omitempty"`
	// URL is where KEDA reads the forecast.
	// +optional
	URL string `json:"url,omitempty"`
	// State is proposed, inGit or removed.
	// +optional
	State ForecastTriggerState `json:"state,omitempty"`
	// PRNumber and PRUrl are of the pull request that proposes it, or without a
	// state, of the one that takes it out.
	// +optional
	PRNumber int `json:"prNumber,omitempty"`
	// +optional
	PRUrl string `json:"prUrl,omitempty"`
	// FallbackReplicas is the number of pods of the fallback that Sartor
	// wrote, so it can tell it from one somebody else wrote.
	// +optional
	FallbackReplicas *int32 `json:"fallbackReplicas,omitempty"`
	// ReplacedFallbackReplicas is the number that Git has until the pull
	// request that changes the fallback or takes it out is merged.
	// +optional
	ReplacedFallbackReplicas *int32 `json:"replacedFallbackReplicas,omitempty"`
	// Reason and Message say why the trigger isn't there, or isn't touched.
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}
