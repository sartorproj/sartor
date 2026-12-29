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
)

// TestDuration_UnreadableValue: one object with an unreadable duration must
// not make the list that contains it undecodable, and its value is kept.
func TestDuration_UnreadableValue(t *testing.T) {
	const items = `{"items":[{"spec":{"analysisWindow":"7d"}},{"spec":{"analysisWindow":"168h"}},{"spec":{}}]}`
	var list TailoringList
	require.NoError(t, json.Unmarshal([]byte(items), &list))
	require.Len(t, list.Items, 3)
	_, err := list.Items[0].Spec.AnalysisWindow.Parse()
	require.Error(t, err)
	d, err := list.Items[1].Spec.AnalysisWindow.Parse()
	require.NoError(t, err)
	assert.Equal(t, 168*time.Hour, d)
	assert.Nil(t, list.Items[2].Spec.AnalysisWindow)
	raw, err := json.Marshal(list.Items[0].Spec.AnalysisWindow)
	require.NoError(t, err)
	assert.Equal(t, `"7d"`, string(raw))

	var ateliers AtelierList
	require.NoError(t, json.Unmarshal([]byte(`{"items":[{"spec":{"defaultAnalysisWindow":"7d","prSettings":{"cooldownPeriod":"1 week"}}}]}`), &ateliers))
}
