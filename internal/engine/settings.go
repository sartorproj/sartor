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
	"fmt"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/secretref"
)

// metricsSourceFailure returns the reason and message of the Analyzed
// condition for an error of factory.New.
func metricsSourceFailure(atelier *autoscalingv1alpha1.Atelier, err error) (reason, message string) {
	prefix := "MetricsSource"
	if atelier.Spec.MetricsSourceType() == autoscalingv1alpha1.MetricsSourcePrometheus {
		prefix = "Prometheus"
	}
	if !factory.IsCredentialsError(err) {
		return prefix + "ClientError", err.Error()
	}
	reason = prefix + "ConfigError"
	if secretref.IsNamespaceError(err) {
		reason = ReasonSecretNamespaceNotAllowed
	}
	return reason, fmt.Sprintf("failed to get %s secret: %v", factory.DisplayName(atelier), err)
}

// SafetyRails extracts safety rails from the Atelier.
func SafetyRails(atelier *autoscalingv1alpha1.Atelier) recommender.SafetyRails {
	rails := recommender.SafetyRails{}

	if atelier.Spec.SafetyRails != nil {
		rails.MinCPU = atelier.Spec.SafetyRails.MinCPU
		rails.MinMemory = atelier.Spec.SafetyRails.MinMemory
		rails.MaxCPU = atelier.Spec.SafetyRails.MaxCPU
		rails.MaxMemory = atelier.Spec.SafetyRails.MaxMemory
	}

	return rails
}

// applySafetyRailsOverride applies FitProfile safety rails overrides to the base safety rails.
func applySafetyRailsOverride(safetyRails *recommender.SafetyRails, override *autoscalingv1alpha1.SafetyRailsConfig) {
	if override == nil {
		return
	}
	if override.MinCPU != nil {
		safetyRails.MinCPU = override.MinCPU
	}
	if override.MinMemory != nil {
		safetyRails.MinMemory = override.MinMemory
	}
	if override.MaxCPU != nil {
		safetyRails.MaxCPU = override.MaxCPU
	}
	if override.MaxMemory != nil {
		safetyRails.MaxMemory = override.MaxMemory
	}
}

// MinChangePercent returns the minimum change percentage threshold from atelier settings.
func MinChangePercent(atelier *autoscalingv1alpha1.Atelier) int32 {
	minChangePercent := int32(analysis.DefaultMinChangePercent)
	if atelier.Spec.PRSettings != nil && atelier.Spec.PRSettings.MinChangePercent != nil {
		minChangePercent = *atelier.Spec.PRSettings.MinChangePercent
	}
	return minChangePercent
}

// KeepHigherGitValues tells whether a pull request leaves values alone that are higher in Git than
// what is running.
func KeepHigherGitValues(atelier *autoscalingv1alpha1.Atelier) bool {
	ps := atelier.Spec.PRSettings
	return ps == nil || ps.KeepHigherGitValues == nil || *ps.KeepHigherGitValues
}

// DefaultCooldown applies when the Atelier has no readable cooldownPeriod.
const DefaultCooldown = 7 * 24 * time.Hour

// checkCooldownPeriod checks if the cooldown period has elapsed since the last PR update.
func (e *Engine) checkCooldownPeriod(tailoring *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier) bool {
	if tailoring.Status.LastPRUpdateTime == nil {
		return true // No previous PR, cooldown doesn't apply
	}
	return e.Clock().Sub(tailoring.Status.LastPRUpdateTime.Time) >= Cooldown(atelier)
}

// Cooldown returns how long nothing new is written after a write.
func Cooldown(atelier *autoscalingv1alpha1.Atelier) time.Duration {
	if ps := atelier.Spec.PRSettings; ps != nil && ps.CooldownPeriod != nil {
		if d, err := ps.CooldownPeriod.Parse(); err == nil {
			return d
		}
	}
	return DefaultCooldown
}
