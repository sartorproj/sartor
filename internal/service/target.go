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
	"cmp"

	"k8s.io/apimachinery/pkg/api/meta"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
)

// targetGroup returns the API group of the target, or "" for apps, which every
// target had before other kinds were supported.
func targetGroup(t *autoscalingv1alpha1.Tailoring) string {
	if group := t.TargetIdentity().Group; group != "apps" {
		return group
	}
	return ""
}

// hideOtherTarget removes the results of the last analysis when it is of
// another workload than the one t targets now, as the controller does when it
// analyzes the new one. status.observedTarget still names the old one. Every
// Tailoring that is read to be shown or applied goes through it.
func hideOtherTarget(t *autoscalingv1alpha1.Tailoring) {
	if t.TargetChanged() {
		engine.ForgetTarget(&t.Status)
	}
}

// ForgetOtherTargets drops what the status of the items says about another
// workload than their target. It changes nothing that the items refer to.
func ForgetOtherTargets(items []autoscalingv1alpha1.Tailoring) {
	for i := range items {
		if t := &items[i]; t.TargetChanged() {
			t.Status = *t.Status.DeepCopy()
			engine.ForgetTarget(&t.Status)
		}
	}
}

// TargetGone reports whether the last analysis did not find the workload. It
// goes by the condition, because status.targetFound is also false before the
// first analysis.
func TargetGone(t *autoscalingv1alpha1.Tailoring) bool {
	return meta.IsStatusConditionFalse(t.Status.Conditions, engine.ConditionTypeTargetFound)
}

// changeTarget returns the workload c changed. A record that does not name it
// is of the workload the rest of the status is about.
func changeTarget(t *autoscalingv1alpha1.Tailoring, c *autoscalingv1alpha1.ChangeRecord) autoscalingv1alpha1.TargetIdentity {
	current := t.TargetIdentity()
	return *cmp.Or(c.Target, t.Status.ObservedTarget, &current)
}
