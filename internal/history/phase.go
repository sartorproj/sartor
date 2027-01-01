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

package history

import (
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// Phase is how far a change is.
type Phase string

// The phases, in their order. The last one that applies counts.
const (
	Proposed     Phase = "proposed"
	Opened       Phase = "opened"
	Merged       Phase = "merged"
	RolledOut    Phase = "rolledOut"
	Verified     Phase = "verified"
	Regressed    Phase = "regressed"
	Inconclusive Phase = "inconclusive"
	Closed       Phase = "closed"
	Ignored      Phase = "ignored"
	Withdrawn    Phase = "withdrawn"
	Rejected     Phase = "rejected"
)

// PhaseOf returns the phase of a change with a pull request. A record doesn't
// tell whether a closed one is ignored.
func PhaseOf(r *autoscalingv1alpha1.ChangeRecord) Phase {
	switch r.State {
	case provider.StateClosed:
		return Closed
	case provider.StateMerged:
	default:
		return Opened
	}
	if r.Verification != nil {
		switch r.Verification.Phase {
		case autoscalingv1alpha1.VerificationVerified:
			return Verified
		case autoscalingv1alpha1.VerificationRegressed:
			return Regressed
		case autoscalingv1alpha1.VerificationInconclusive:
			return Inconclusive
		}
	}
	if r.RolledOutAt != nil {
		return RolledOut
	}
	return Merged
}
