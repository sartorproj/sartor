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

// TestRecommendationHistory_JSON pins the stored field names and that an
// unknown value is absent while a known zero is kept: readers tell a workload
// scaled to zero from one without data.
func TestRecommendationHistory_JSON(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	status := TailoringStatus{RecommendationHistory: []RecommendationPoint{
		{Time: at},
		{Time: at, Replicas: ptr.To[int32](0), CPURequestMilli: ptr.To[int64](0), MemoryRequestMiB: ptr.To[int64](384)},
	}}
	raw, err := json.Marshal(status)
	require.NoError(t, err)
	assert.JSONEq(t, `{"recommendationHistory":[
		{"time":"2026-01-02T03:04:05Z"},
		{"time":"2026-01-02T03:04:05Z","replicas":0,"cpuRequestMilli":0,"memoryRequestMiB":384}
	]}`, string(raw))

	empty, err := json.Marshal(TailoringStatus{})
	require.NoError(t, err)
	assert.JSONEq(t, `{}`, string(empty), "a Tailoring without history is stored as before")
}

// TestRecommendationHistory_DeepCopy checks that a copied status shares no
// history with the original, which may live in the controller's cache.
func TestRecommendationHistory_DeepCopy(t *testing.T) {
	newStatus := func() *TailoringStatus {
		return &TailoringStatus{RecommendationHistory: []RecommendationPoint{{
			Time:             metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			Replicas:         ptr.To[int32](3),
			CPURequestMilli:  ptr.To[int64](250),
			MemoryRequestMiB: ptr.To[int64](384),
		}}}
	}
	original := newStatus()
	copied := original.DeepCopy()
	require.Equal(t, original, copied)

	p := &copied.RecommendationHistory[0]
	*p.Replicas, *p.CPURequestMilli, *p.MemoryRequestMiB = 9, 9, 9
	p.Time = metav1.Now()
	assert.Equal(t, newStatus(), original)
}
