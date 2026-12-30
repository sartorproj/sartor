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
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestNotReadyCause(t *testing.T) {
	cond := func(conditionType string, status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{Type: conditionType, Status: status, Reason: reason, Message: reason + " message"}
	}
	const yes, no, unknown = metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionUnknown
	tests := []struct {
		name       string
		conditions []metav1.Condition
		want       string
	}{
		{name: "no conditions"},
		{name: "ready", conditions: []metav1.Condition{cond("Ready", yes, "Ready"), cond("Analyzed", yes, "AnalysisComplete")}},
		{
			name:       "ready before the last analysis failed",
			conditions: []metav1.Condition{cond("Ready", yes, "Ready"), cond("Analyzed", no, "MetricsQueryError")},
		},
		{
			name:       "status of a controller that keeps Ready for a missing target",
			conditions: []metav1.Condition{cond("Ready", yes, "Ready"), cond("TargetFound", no, "TargetNotFound")},
		},
		{
			name: "missing Atelier before a missing target",
			conditions: []metav1.Condition{
				cond("Ready", no, "AtelierNotFound"), cond("TargetFound", no, "TargetNotFound"), cond("Analyzed", no, "NoMetrics"),
			},
			want: "AtelierNotFound",
		},
		{
			name: "missing target before a failed analysis",
			conditions: []metav1.Condition{
				cond("Ready", no, "TargetNotFound"), cond("TargetFound", no, "TargetNotFound"), cond("Analyzed", no, "NoMetrics"),
			},
			want: "TargetNotFound",
		},
		{
			name: "missing target before an earlier failed write-back",
			conditions: []metav1.Condition{
				cond("Ready", no, "WriteBackFailed"), cond("TargetFound", no, "TargetNotFound"), cond("PRCreated", no, "WriteBackFailed"),
			},
			want: "TargetNotFound",
		},
		{
			name: "failed analysis before an earlier failed write-back",
			conditions: []metav1.Condition{
				cond("Ready", no, "WriteBackFailed"), cond("TargetFound", yes, "TargetFound"), cond("Analyzed", no, "MetricsQueryError"),
			},
			want: "MetricsQueryError",
		},
		{
			name: "failed write-back",
			conditions: []metav1.Condition{
				cond("Ready", no, "WriteBackFailed"), cond("Analyzed", yes, "AnalysisComplete"), cond("PRCreated", no, "WriteBackFailed"),
			},
			want: "WriteBackFailed",
		},
		{
			name:       "analysis failed before the first success",
			conditions: []metav1.Condition{cond("TargetFound", yes, "TargetFound"), cond("Analyzed", no, "NoMetrics")},
			want:       "NoMetrics",
		},
		{
			name: "conditions that say nothing about readiness",
			conditions: []metav1.Condition{
				cond("FitProfileResolved", no, "FitProfileFallback"), cond("UnderProvisioned", no, "Sufficient"),
				cond("PRMerged", no, "PullRequestOpen"), cond("SavingsVerified", unknown, "Observing"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for range max(len(tt.conditions), 1) {
				for range 2 {
					got := notReadyCause(tt.conditions)
					if tt.want == "" {
						assert.Nil(t, got)
					} else {
						require.NotNil(t, got)
						assert.Equal(t, tt.want, got.Reason)
						assert.Equal(t, tt.want+" message", got.Message)
					}
					slices.Reverse(tt.conditions)
				}
				if len(tt.conditions) > 0 {
					tt.conditions = append(tt.conditions[1:], tt.conditions[0])
				}
			}
		})
	}
}

func TestNotFoundError(t *testing.T) {
	err := &NotFoundError{message: "resource not found"}
	assert.Equal(t, "resource not found", err.Error())
}
