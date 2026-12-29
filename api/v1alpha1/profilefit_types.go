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
	"k8s.io/apimachinery/pkg/runtime"
)

// FitProfileMode says what Sartor does with the strategy settings it
// recommends for a workload.
// +kubebuilder:validation:Enum=recommend;auto
type FitProfileMode string

const (
	// FitProfileModeRecommend only reports the recommended settings.
	FitProfileModeRecommend FitProfileMode = "recommend"
	// FitProfileModeAuto sizes the workload with the recommended settings
	// when they are certain enough, and with the FitProfile otherwise.
	FitProfileModeAuto FitProfileMode = "auto"
)

// DefaultFitProfileMinConfidence applies when spec.fitProfileMinConfidence is
// not set.
const DefaultFitProfileMinConfidence = 80

// ProfileRecommendation is the usage pattern of a workload and the strategy
// settings that suit it.
type ProfileRecommendation struct {
	// Pattern is the usage pattern: steady, bursty, seasonal, hpaDriven,
	// constrained, irregular or unknown.
	Pattern string `json:"pattern"`
	// Strategy is the recommended strategy. When the pattern is unknown it is
	// the strategy in use.
	Strategy string `json:"strategy"`
	// Parameters are the recommended strategy parameters, in the format of
	// FitProfile spec.parameters. Parameters it leaves out keep their defaults.
	// +optional
	Parameters *runtime.RawExtension `json:"parameters,omitempty"`
	// FitProfileRef is an existing FitProfile with about these settings.
	// +optional
	FitProfileRef *FitProfileRef `json:"fitProfileRef,omitempty"`
	// Confidence is how certain the pattern is.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	Confidence int32 `json:"confidence"`
	// Reason explains the recommendation in one sentence.
	Reason string `json:"reason"`
	// Evidence holds the measured values the pattern is based on.
	// +listType=atomic
	// +optional
	Evidence []PatternEvidence `json:"evidence,omitempty"`
	// MatchesActive is true when the analysis used about these settings,
	// because the FitProfile has them or because they were applied.
	MatchesActive bool `json:"matchesActive"`
	// Applied is true when the analysis used these settings instead of the
	// ones of the FitProfile. Only fitProfileMode auto does that.
	Applied bool `json:"applied"`
	// EvaluatedAt is the time of the analysis.
	EvaluatedAt metav1.Time `json:"evaluatedAt"`
}

// PatternEvidence is one measured value a usage pattern is based on.
type PatternEvidence struct {
	// Key identifies the value, for example autocorrelation24h.
	Key string `json:"key"`
	// Label describes the value.
	Label string `json:"label"`
	// Value is the measured value.
	Value string `json:"value"`
}
