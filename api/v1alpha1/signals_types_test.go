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

// TestContainerSignals_JSON pins the stored field names and that unknown
// (absent), not throttled (0) and no CPU limit (0 with noCPULimit) differ.
func TestContainerSignals_JSON(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	raw, err := json.Marshal([]ContainerSignals{
		{Name: "unknown"},
		{Name: "steady", CPUThrottledPercent: ptr.To[int32](0), OOMKills: ptr.To[int32](0), Restarts: ptr.To[int32](0)},
		{Name: "unlimited", CPUThrottledPercent: ptr.To[int32](0), NoCPULimit: true},
		{Name: "short", CPUThrottledPercent: ptr.To[int32](41), OOMKills: ptr.To[int32](2), LastOOMKill: &at, Restarts: ptr.To[int32](3)},
	})
	require.NoError(t, err)
	assert.JSONEq(t, `[
		{"name":"unknown"},
		{"name":"steady","cpuThrottledPercent":0,"oomKills":0,"restarts":0},
		{"name":"unlimited","cpuThrottledPercent":0,"noCPULimit":true},
		{"name":"short","cpuThrottledPercent":41,"oomKills":2,"lastOOMKill":"2026-01-02T03:04:05Z","restarts":3}
	]`, string(raw))
}

// TestAnalysisSignals_DeepCopy checks that a copied analysis shares no
// signals with the original, which may live in the controller's cache.
func TestAnalysisSignals_DeepCopy(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	newStatus := func() *TailoringStatus {
		return &TailoringStatus{Provisioning: ProvisioningUnder, LastAnalysis: &AnalysisResult{Signals: []ContainerSignals{{
			Name: "app", CPUThrottledPercent: ptr.To[int32](41), OOMKills: ptr.To[int32](2),
			LastOOMKill: ptr.To(metav1.NewTime(at)), Restarts: ptr.To[int32](3),
		}}}}
	}
	original := newStatus()
	copied := original.DeepCopy()
	require.Equal(t, original, copied)

	s := &copied.LastAnalysis.Signals[0]
	*s.CPUThrottledPercent, *s.OOMKills, *s.Restarts, *s.LastOOMKill = 9, 9, 9, metav1.Now()
	assert.Equal(t, newStatus(), original)
}
