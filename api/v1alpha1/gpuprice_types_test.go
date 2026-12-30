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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGPUPrice(t *testing.T) {
	original := &PricingConfig{GPUs: []GPUPrice{{Model: "a100-80gb", PerHour: "1.80"}, {Model: "l4", PerHour: "0.4"}}}
	raw, err := json.Marshal(original)
	require.NoError(t, err)
	assert.JSONEq(t, `{"gpus":[{"model":"a100-80gb","perHour":"1.80"},{"model":"l4","perHour":"0.4"}]}`, string(raw))

	copied := original.DeepCopy()
	require.Equal(t, original, copied)
	copied.GPUs[0].PerHour = "9"
	assert.Equal(t, "1.80", original.GPUs[0].PerHour)

	assert.Equal(t, original.GPUs[0], *original.GPUs[0].DeepCopy())
	assert.Nil(t, (*GPUPrice)(nil).DeepCopy())
}
