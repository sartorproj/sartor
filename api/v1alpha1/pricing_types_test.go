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

func newPricedSpec() *AtelierSpec {
	return &AtelierSpec{Pricing: &PricingConfig{
		Source: PricingSourceOpenCost, Provider: "aws", Region: "us-east-1",
		CPUPerCoreHour: "0.03", MemoryPerGiBHour: "0.004",
	}}
}

// TestPricingConfig_JSON pins the field names of spec.pricing and that an
// Atelier without it is stored as before.
func TestPricingConfig_JSON(t *testing.T) {
	raw, err := json.Marshal(newPricedSpec().Pricing)
	require.NoError(t, err)
	assert.JSONEq(t, `{"source":"opencost","provider":"aws","region":"us-east-1",
		"cpuPerCoreHour":"0.03","memoryPerGiBHour":"0.004"}`, string(raw))

	empty, err := json.Marshal(AtelierSpec{})
	require.NoError(t, err)
	assert.NotContains(t, string(empty), "pricing")
}

func TestPricingConfig_DeepCopy(t *testing.T) {
	original := newPricedSpec()
	copied := original.DeepCopy()
	require.Equal(t, original, copied)
	copied.Pricing.Region = "changed"
	assert.Equal(t, newPricedSpec(), original)

	assert.Equal(t, original.Pricing, original.Pricing.DeepCopy())
	assert.Nil(t, (*PricingConfig)(nil).DeepCopy())
}
