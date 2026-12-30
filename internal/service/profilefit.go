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

package service

import (
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// ProfileFitSummary sums up status.profileRecommendation; its fields are
// absent before the first analysis.
type ProfileFitSummary struct {
	WorkloadPattern      string `json:"workloadPattern,omitempty"`
	RecommendedStrategy  string `json:"recommendedStrategy,omitempty"`
	ProfileConfidence    *int32 `json:"profileConfidence,omitempty"`
	ProfileMatchesActive *bool  `json:"profileMatchesActive,omitempty"`
}

func profileFitSummary(rec *autoscalingv1alpha1.ProfileRecommendation) ProfileFitSummary {
	if rec == nil {
		return ProfileFitSummary{}
	}
	return ProfileFitSummary{
		WorkloadPattern:      rec.Pattern,
		RecommendedStrategy:  rec.Strategy,
		ProfileConfidence:    &rec.Confidence,
		ProfileMatchesActive: &rec.MatchesActive,
	}
}
