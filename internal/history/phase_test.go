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
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// TestPhaseOf_SQL compares PhaseOf with phaseOf for every state that a change can have.
func TestPhaseOf_SQL(t *testing.T) {
	db := databasetest.New(t)
	phases := []autoscalingv1alpha1.AppliedPhase{
		"", autoscalingv1alpha1.AppliedChecking, autoscalingv1alpha1.AppliedFirst, autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWaiting,
		autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone, autoscalingv1alpha1.AppliedUndoing, autoscalingv1alpha1.AppliedUndone,
		autoscalingv1alpha1.AppliedFailed, autoscalingv1alpha1.AppliedSuperseded,
	}
	applied := make([]*autoscalingv1alpha1.ChangeApplied, 1, 1+len(phases))
	for _, phase := range phases {
		applied = append(applied, &autoscalingv1alpha1.ChangeApplied{Phase: phase})
	}
	seen := map[Phase]bool{}
	for _, a := range applied {
		for _, state := range []string{provider.StateOpen, provider.StateMerged, provider.StateClosed} {
			for _, verified := range []autoscalingv1alpha1.VerificationPhase{
				"", autoscalingv1alpha1.VerificationAwaitingRollout, autoscalingv1alpha1.VerificationObserving,
				autoscalingv1alpha1.VerificationVerified, autoscalingv1alpha1.VerificationRegressed, autoscalingv1alpha1.VerificationInconclusive,
			} {
				for _, rolledOut := range []bool{false, true} {
					r := autoscalingv1alpha1.ChangeRecord{State: state, Applied: a}
					if verified != "" {
						r.Verification = &autoscalingv1alpha1.ChangeVerification{Phase: verified}
					}
					if rolledOut {
						r.RolledOutAt = new(at(0, 0))
					}
					encoded, err := json.Marshal(r)
					require.NoError(t, err)
					var got Phase
					require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&got) },
						"SELECT "+phaseOf+" FROM (VALUES ($1::jsonb, $2::text)) h (record, state)", string(encoded), state))
					assert.Equal(t, PhaseOf(&r), got, string(encoded))
					seen[got] = true
				}
			}
		}
	}
	for _, phase := range []Phase{Opened, Merged, RolledOut, Verified, Regressed, Inconclusive, Closed, Applying, Undone, Superseded, Failed} {
		assert.True(t, seen[phase], phase)
	}
}
