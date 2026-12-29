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

package pricing

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuiltinPrices(t *testing.T) {
	for provider, regions := range Providers() {
		require.NotEmpty(t, regions)
		for _, region := range regions {
			t.Run(provider+"/"+region, func(t *testing.T) {
				p, err := Lookup(provider, region)
				require.NoError(t, err)
				// The range catches misread units, such as a monthly price or a
				// price per machine, not price changes.
				assert.Greater(t, p.CPUPerCoreHour, 0.01)
				assert.Less(t, p.CPUPerCoreHour, 0.15)
				assert.Greater(t, p.MemoryPerGiBHour, 0.001)
				assert.Less(t, p.MemoryPerGiBHour, 0.02)
				assert.Equal(t, provider, p.Provider)
				assert.Equal(t, region, p.Region)
				assert.Equal(t, "USD", p.Currency)
				assert.Equal(t, SourceStatic, p.Source)
				assert.True(t, strings.HasPrefix(p.Reference, "https://"), "reference %q", p.Reference)
				_, err = time.Parse(time.DateOnly, p.AsOf)
				assert.NoError(t, err)
			})
		}
	}
}

func TestLookup(t *testing.T) {
	tests := []struct{ provider, region, wantProvider, wantRegion string }{
		{"aws", "", "aws", "us-east-1"},
		{"azure", "", "azure", "eastus"},
		{"gcp", "", "gcp", "us-central1"},
		{"aws", "eu-central-1", "aws", "eu-central-1"},
		{" AWS ", " US-East-1 ", "aws", "us-east-1"},
		{"Azure", "West Europe", "azure", "westeurope"},
		{"GCP", "   ", "gcp", "us-central1"},
	}
	for _, tt := range tests {
		p, err := Lookup(tt.provider, tt.region)
		require.NoError(t, err)
		assert.Equal(t, tt.wantProvider, p.Provider)
		assert.Equal(t, tt.wantRegion, p.Region)
	}
}

func TestLookup_Errors(t *testing.T) {
	for _, provider := range []string{"", "example"} {
		_, err := Lookup(provider, "us-east-1")
		assert.EqualError(t, err, `unknown pricing provider "`+provider+`": must be one of aws, azure, gcp`)
	}
	_, err := Lookup("aws", "eastus")
	assert.ErrorContains(t, err, `no built-in aws price for region "eastus": must be one of `)
	assert.ErrorContains(t, err, "us-east-1, us-east-2")
}

func TestProviders(t *testing.T) {
	p := Providers()
	require.Len(t, p, len(defaultRegions))
	for provider, region := range defaultRegions {
		assert.Contains(t, p[provider], region)
		assert.IsIncreasing(t, p[provider])
	}
	p["aws"][0] = "changed"
	delete(p, "gcp")
	assert.NotEqual(t, p, Providers(), "callers get a copy")
	assert.NotContains(t, Providers()["aws"], "changed")
}

func TestLoad_Errors(t *testing.T) {
	_, err := load([]byte("{"))
	require.Error(t, err)
	row := `{"provider": "aws", "region": "us-east-1"}`
	_, err = load([]byte(`{"prices": [` + row + "," + row + "]}"))
	assert.EqualError(t, err, "duplicate aws region us-east-1")
	assert.Panics(t, func() { mustLoad([]byte("{")) })
}
