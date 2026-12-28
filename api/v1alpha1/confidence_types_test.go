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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func exampleConfidence() *AnalysisConfidence {
	from := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	return &AnalysisConfidence{
		Score: 45, Level: ConfidenceLow,
		Reasons: []ConfidenceReason{{Code: ConfidenceQuietWindow, Message: "example", Impact: 55}},
		Windows: []WindowUsage{
			{Window: metav1.Duration{Duration: 168 * time.Hour}},
			{Window: metav1.Duration{Duration: 720 * time.Hour}, DataFrom: &from, Containers: []ContainerWindowUsage{
				{Name: "app", P95CPU: ptr.To(resource.MustParse("400m")), P99Memory: ptr.To(resource.MustParse("512Mi"))},
			}},
		},
	}
}

func TestAnalysisConfidence_JSON(t *testing.T) {
	raw, err := json.Marshal([]*AnalysisConfidence{exampleConfidence(), {Level: ConfidenceHigh}})
	require.NoError(t, err)
	assert.JSONEq(t, `[
		{"score":45,"level":"low","reasons":[{"code":"QuietWindow","message":"example","impact":55}],"windows":[
			{"window":"168h0m0s"},
			{"window":"720h0m0s","dataFrom":"2026-01-02T03:04:05Z","containers":[{"name":"app","p95CPU":"400m","p99Memory":"512Mi"}]}
		]},
		{"score":0,"level":"high"}
	]`, string(raw))
}

func TestAnalysisConfidence_DeepCopy(t *testing.T) {
	original := &AnalysisResult{Confidence: exampleConfidence()}
	copied := original.DeepCopy()
	require.Equal(t, original, copied)

	c := copied.Confidence
	c.Reasons[0].Impact = 1
	*c.Windows[1].DataFrom = metav1.Now()
	*c.Windows[1].Containers[0].P95CPU = resource.MustParse("9")
	assert.Equal(t, exampleConfidence(), original.Confidence)
}
