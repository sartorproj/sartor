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
	"context"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/recommender"
)

// ConditionTypeSuperseded is True when another Tailoring for the same workload
// opens its pull requests. It is only set by a server.
const ConditionTypeSuperseded = "Superseded"

// ReasonSuperseded is the reason of the Ready condition of such a Tailoring.
const ReasonSuperseded = "Superseded"

// Decided is what the policies of a server make of a Tailoring. The analysis uses
// it instead of what the Tailoring and the Atelier say.
type Decided struct {
	// Spec and Atelier are copies with what was decided elsewhere.
	Spec    autoscalingv1alpha1.TailoringSpec
	Atelier *autoscalingv1alpha1.Atelier
	// PolicySource says what the recommendationPolicy of Atelier is from, if not
	// from the Atelier alone.
	PolicySource string
	// Rails replace those of the Atelier and the FitProfile; nil keeps them.
	Rails *Rails
	// Sizing replaces the FitProfile for a workload without a Tailoring; nil otherwise.
	Sizing *Sizing
	// Policies are the names of the policies in use.
	Policies []string
	// Blocked says why nothing may be written to Git; nil when it may.
	Blocked *Blocked
	// NeedsApproval is true when somebody has to approve what is written. The GitLog makes sure
	// of it.
	NeedsApproval bool
	// Agent is set when the agent of the cluster applies the changes instead of Git.
	Agent *writeback.AgentTarget
	// Template is what the workload itself has for the containers that new pods get other values
	// for from an agent, when changes go to Git.
	Template map[string]autoscalingv1alpha1.ResourceRequirements
	// SupersededBy says which other Tailoring opens the pull requests, or "".
	SupersededBy string
	// Forecast is the mode that was decided for the forecast of the load.
	Forecast autoscalingv1alpha1.ForecastMode
}

// Sizing is a strategy with its parameters.
type Sizing struct {
	Strategy   string
	Parameters map[string]any
}

// Rails limit all values.
type Rails struct {
	recommender.SafetyRails
	MaxChangePercent *int32
}

// Blocked is why nothing is applied, for the Ready condition.
type Blocked struct{ Reason, Message string }

// DecideFunc returns what is decided about t. object is its target, or nil when
// that isn't known.
type DecideFunc func(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, object metav1.Object,
) (*Decided, error)

// ApplyDecided lets the engine work with d. The spec of t is only changed in memory:
// a store that is used with it saves nothing but the status.
func (e *Engine) ApplyDecided(t *autoscalingv1alpha1.Tailoring, d *Decided) {
	e.decided = d
	t.Spec = d.Spec
	t.Status.Policies = d.Policies
	if d.SupersededBy == "" {
		meta.RemoveStatusCondition(&t.Status.Conditions, ConditionTypeSuperseded)
		return
	}
	e.setCondition(t, ConditionTypeSuperseded, metav1.ConditionTrue, ReasonSuperseded, d.SupersededBy)
}

// decidedForecast returns the mode that was decided for the forecast, or ""
// when no server decided about t.
func (e *Engine) decidedForecast() autoscalingv1alpha1.ForecastMode {
	if e.decided == nil {
		return ""
	}
	return e.decided.Forecast
}

// blocked returns why nothing may be written to Git, or nil.
func (e *Engine) blocked() *Blocked {
	if e.decided == nil {
		return nil
	}
	return e.decided.Blocked
}

// agent returns the workload when its agent applies the changes, or nil.
func (e *Engine) agent() *writeback.AgentTarget {
	if e.decided == nil {
		return nil
	}
	return e.decided.Agent
}

// sizing returns what is used instead of the FitProfile, or nil.
func (e *Engine) sizing() *Sizing {
	if e.decided == nil {
		return nil
	}
	return e.decided.Sizing
}

// rails returns the limits of every value.
func (e *Engine) rails(atelier *autoscalingv1alpha1.Atelier, profile resolvedFitProfile) recommender.SafetyRails {
	if e.decided != nil && e.decided.Rails != nil {
		return e.decided.Rails.SafetyRails
	}
	rails := SafetyRails(atelier)
	applySafetyRailsOverride(&rails, profile.safetyRails)
	return rails
}

// limitChange lets the decided maxChangePercent replace that of the FitProfile.
func (e *Engine) limitChange(p *resolvedFitProfile) {
	if e.decided == nil || e.decided.Rails == nil {
		return
	}
	if limit := analysis.LimitChange(p.params, e.decided.Rails.MaxChangePercent, nil); limit.From == analysis.LimitFromGuardrail {
		p.params[analysis.ParamMaxChangePercent] = limit.Percent
	}
}
