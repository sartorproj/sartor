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

package engine

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

const (
	// ConditionTypeReady indicates the Tailoring is ready.
	ConditionTypeReady = "Ready"
	// ConditionTypeAnalyzed indicates analysis has been performed.
	ConditionTypeAnalyzed = "Analyzed"
	// ConditionTypeTargetFound indicates the target workload exists.
	ConditionTypeTargetFound = "TargetFound"
	// ConditionTypePRCreated indicates if the PR was created.
	ConditionTypePRCreated = "PRCreated"
	// ConditionTypePRMerged indicates if the PR was merged.
	ConditionTypePRMerged = "PRMerged"
	// ConditionTypeFitProfileResolved indicates whether the referenced
	// FitProfile was used as configured.
	ConditionTypeFitProfileResolved = "FitProfileResolved"

	// ReasonFitProfileFallback is set on the FitProfileResolved and Analyzed
	// conditions when the analysis could not use the FitProfile as
	// configured and fell back to default strategy settings.
	ReasonFitProfileFallback = "FitProfileFallback"

	// ReasonInvalidAnalysisWindow is set on the Analyzed condition when the
	// configured analysis window can't be read and another one was used.
	ReasonInvalidAnalysisWindow = "InvalidAnalysisWindow"

	// ReasonAtelierNotFound is set on the Ready condition when there is no
	// Atelier to analyze with.
	ReasonAtelierNotFound = "AtelierNotFound"
	// ReasonMetricsQueryError means that the metrics backend did not answer.
	ReasonMetricsQueryError = "MetricsQueryError"

	// ReasonTargetNotFound is set on the TargetFound and Ready conditions when
	// the cluster doesn't have the target workload.
	ReasonTargetNotFound = "TargetNotFound"
	// ReasonTargetHasNoPods is set on them when the target has no pods to size,
	// for example because it is scaled to zero.
	ReasonTargetHasNoPods = "TargetHasNoPods"
	// ReasonTargetNotReported is set on them when the metrics don't have the
	// target, which can be deleted or only not scraped.
	ReasonTargetNotReported = "TargetNotReported"
	// ReasonTargetUnreadable is set on the Analyzed condition when it isn't known
	// whether the target is there, because the cluster didn't answer.
	ReasonTargetUnreadable = "TargetUnreadable"

	// ReasonSecretNamespaceNotAllowed is the condition reason used when a
	// secretRef points outside the controller namespace.
	ReasonSecretNamespaceNotAllowed = "SecretNamespaceNotAllowed"
)

// setCondition sets a condition on the Tailoring status.
func (e *Engine) setCondition(tailoring *autoscalingv1alpha1.Tailoring, conditionType string, status metav1.ConditionStatus, reason, message string) {
	condition := metav1.Condition{
		Type:               conditionType,
		Status:             status,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	}
	meta.SetStatusCondition(&tailoring.Status.Conditions, condition)
}

// clearNotReady removes a Ready condition that is False only because of reason,
// once that is resolved. A successful analysis sets Ready again; until then the
// Tailoring is like one that was never analyzed, and Ready must not blame a
// problem that is gone.
func clearNotReady(tailoring *autoscalingv1alpha1.Tailoring, reason string) {
	c := meta.FindStatusCondition(tailoring.Status.Conditions, ConditionTypeReady)
	if c != nil && c.Status == metav1.ConditionFalse && c.Reason == reason {
		meta.RemoveStatusCondition(&tailoring.Status.Conditions, ConditionTypeReady)
	}
}

// Conditions of an Atelier.
const (
	// ConditionTypeMetricsSourceConnected indicates connectivity of the
	// metrics backend, whichever it is.
	ConditionTypeMetricsSourceConnected = "MetricsSourceConnected"
	// ConditionTypePrometheusConnected indicates Prometheus connectivity. Only
	// set when Prometheus is the metrics backend.
	ConditionTypePrometheusConnected = "PrometheusConnected"
	// ConditionTypeGitProviderConnected indicates Git provider connectivity.
	ConditionTypeGitProviderConnected = "GitProviderConnected"
	// ConditionTypeArgoCDConnected indicates ArgoCD connectivity.
	ConditionTypeArgoCDConnected = "ArgoCDConnected"
	// ConditionTypeSecretRefsValid indicates all secretRefs point to Secrets
	// the controller is allowed to read.
	ConditionTypeSecretRefsValid = "SecretRefsValid"
	// ConditionTypeDurationsValid is False when a duration in the spec can't be
	// read, and absent otherwise.
	ConditionTypeDurationsValid = "DurationsValid"
	// ReasonInvalidDuration is the reason of that condition.
	ReasonInvalidDuration = "InvalidDuration"
	// ReasonConnected is the reason of a connection that needs no attention.
	ReasonConnected = "Connected"
	// ReasonTokenExpiresSoon is the reason of a working Git connection whose
	// token has to be replaced soon.
	ReasonTokenExpiresSoon = "TokenExpiresSoon"

	// ReasonConnectionFailed is the reason of a connection that doesn't work for a reason
	// without a name.
	ReasonConnectionFailed = "ConnectionFailed"

	// The next ones are only used by a server that checks Git itself.

	// ReasonTokenExpired and ReasonTokenRefused are the reasons of credentials that don't
	// work anymore. Not every provider says which of the two it is.
	ReasonTokenExpired = "TokenExpired"
	ReasonTokenRefused = "TokenRefused"
	// ReasonTokenNotAllowed is the reason of credentials that can't open pull requests anywhere.
	ReasonTokenNotAllowed = "TokenNotAllowed"
	// ReasonRepositoryNotAllowed is the reason of a working connection that can't be used
	// for some repositories.
	ReasonRepositoryNotAllowed = "RepositoryNotAllowed"
	// ReasonUnreachable is the reason of a provider that doesn't answer or has a problem.
	ReasonUnreachable = "Unreachable"
	// ReasonWriteBackDisabled is that of a server that opens no pull requests.
	ReasonWriteBackDisabled = "WriteBackDisabled"
)
