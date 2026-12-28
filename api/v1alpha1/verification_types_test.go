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
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestChangeVerification_JSON(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	record := ChangeRecord{
		PRNumber: 12, State: "merged", CreatedAt: at, RolledOutAt: &at,
		Before: []ContainerResourcesRecord{}, Written: []ContainerResourcesRecord{},
		Baseline:       []ContainerSignals{{Name: "app", OOMKills: ptr.To[int32](0), CPUThrottledPercent: ptr.To[int32](2)}},
		BaselineWindow: &metav1.Duration{Duration: 168 * time.Hour},
		Verification: &ChangeVerification{
			Phase: VerificationObserving, ObserveUntil: &at, CheckedAt: &at, Message: "The values are live.",
			After: []ContainerSignals{{Name: "app", OOMKills: ptr.To[int32](1)}},
		},
	}
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	assert.JSONEq(t, `{"prNumber":12,"state":"merged","createdAt":"2026-01-02T03:04:05Z","rolledOutAt":"2026-01-02T03:04:05Z",
		"before":[],"written":[],"baseline":[{"name":"app","oomKills":0,"cpuThrottledPercent":2}],"baselineWindow":"168h0m0s",
		"verification":{"phase":"Observing","observeUntil":"2026-01-02T03:04:05Z","checkedAt":"2026-01-02T03:04:05Z",
			"message":"The values are live.","after":[{"name":"app","oomKills":1}]}}`, string(raw))

	c := record.DeepCopy()
	*c.Baseline[0].OOMKills, *c.Verification.After[0].OOMKills, c.Verification.Phase = 5, 5, VerificationRegressed
	assert.Equal(t, int32(0), *record.Baseline[0].OOMKills)
	assert.Equal(t, int32(1), *record.Verification.After[0].OOMKills)
	assert.Equal(t, VerificationObserving, record.Verification.Phase)
}
