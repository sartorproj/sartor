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

// TestChangeRecord_JSON pins the stored field names. The value lists are
// required by the CRD, so they are stored even when empty.
func TestChangeRecord_JSON(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	cpu := resource.MustParse("500m")
	status := TailoringStatus{Changes: []ChangeRecord{
		{
			Provider: "github", PRNumber: 12, PRUrl: "https://example.com/pull/12", State: "merged",
			CreatedAt: at, MergedAt: &at, MergeCommitSHA: "abc", Replicas: ptr.To[int32](0),
			Before: []ContainerResourcesRecord{{Name: "app"}},
			Written: []ContainerResourcesRecord{{Name: "app", ResourceRequirements: ResourceRequirements{
				Requests: &ResourceValues{CPU: &cpu},
			}}},
		},
		{PRNumber: 11, State: "open", CreatedAt: at, Before: []ContainerResourcesRecord{}, Written: []ContainerResourcesRecord{}},
	}}
	raw, err := json.Marshal(status)
	require.NoError(t, err)
	assert.JSONEq(t, `{"changes":[
		{"provider":"github","prNumber":12,"prUrl":"https://example.com/pull/12","state":"merged",
		 "createdAt":"2026-01-02T03:04:05Z","mergedAt":"2026-01-02T03:04:05Z","mergeCommitSHA":"abc","replicas":0,
		 "before":[{"name":"app"}],"written":[{"name":"app","requests":{"cpu":"500m"}}]},
		{"prNumber":11,"state":"open","createdAt":"2026-01-02T03:04:05Z","before":[],"written":[]}
	]}`, string(raw))
}
