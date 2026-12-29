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
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/opencost"
)

type fakeAllocations struct {
	data []map[string]*opencost.AllocationEntry
	err  error
	req  opencost.AllocationRequest
}

func (f *fakeAllocations) GetAllocations(_ context.Context, req opencost.AllocationRequest) (*opencost.AllocationResponse, error) {
	f.req = req
	return &opencost.AllocationResponse{Data: f.data}, f.err
}

func TestFromOpenCost(t *testing.T) {
	now := time.Date(2026, 12, 28, 23, 0, 0, 0, time.FixedZone("", -5*3600))
	f := &fakeAllocations{data: []map[string]*opencost.AllocationEntry{
		{
			"cluster-one": {CPUCost: 10, CPUCostAdjustment: -2, CPUCoreHours: 200, RAMCost: 3, RAMByteHours: 500 * bytesPerGiB},
			"__idle__":    {CPUCost: 99, RAMCost: 99},
			"empty":       nil,
		},
		{"cluster-one": {CPUCost: 4, CPUCoreHours: 200, RAMCost: 1, RAMCostAdjustment: 1, RAMByteHours: 500 * bytesPerGiB}},
	}}
	got, err := FromOpenCost(context.Background(), f, now)
	require.NoError(t, err)
	assert.InDelta(t, 12.0/400, got.CPUPerCoreHour, 1e-12)
	assert.InDelta(t, 5.0/1000, got.MemoryPerGiBHour, 1e-12)
	assert.Equal(t, SourceOpenCost, got.Source)
	assert.Equal(t, "2026-12-29", got.AsOf)
	assert.Empty(t, got.Currency, "OpenCost does not say which currency it uses")
	assert.Equal(t, opencost.AllocationRequest{Window: "7d", Aggregate: "cluster"}, f.req)
}

func TestFromOpenCost_Errors(t *testing.T) {
	entry := func(e opencost.AllocationEntry) []map[string]*opencost.AllocationEntry {
		return []map[string]*opencost.AllocationEntry{{"cluster-one": &e}}
	}
	tests := []struct {
		name string
		f    fakeAllocations
		want string
	}{
		{"request fails", fakeAllocations{err: errors.New("unexpected status code: 503")}, "status code: 503"},
		{"no data", fakeAllocations{}, "no CPU and memory allocations"},
		{"only CPU", fakeAllocations{data: entry(opencost.AllocationEntry{CPUCost: 1, CPUCoreHours: 1})}, "no CPU and memory allocations"},
		{"zero cost", fakeAllocations{data: entry(opencost.AllocationEntry{CPUCoreHours: 1, RAMCost: 1, RAMByteHours: bytesPerGiB})}, "no usable price"},
		{"negative cost", fakeAllocations{data: entry(opencost.AllocationEntry{
			CPUCost: 1, CPUCostAdjustment: -2, CPUCoreHours: 1, RAMCost: 1, RAMByteHours: bytesPerGiB})}, "no usable price"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := FromOpenCost(context.Background(), &tt.f, time.Now())
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

func TestFillFromConfig(t *testing.T) {
	aws, err := Lookup("aws", "eu-central-1")
	require.NoError(t, err)
	openCost := UnitPrice{CPUPerCoreHour: 0.021, MemoryPerGiBHour: 0.003, Source: SourceOpenCost, AsOf: "2026-12-28"}
	fromAWS := Prices{
		CPUPricePerCoreHour: &aws.CPUPerCoreHour, MemPricePerGiBHour: &aws.MemoryPerGiBHour,
		Source: "static", Provider: "aws", Region: "eu-central-1", Currency: "USD", AsOf: aws.AsOf,
	}
	with := func(p Prices, change func(*Prices)) Prices {
		change(&p)
		return p
	}

	tests := []struct {
		name        string
		given       Prices
		cfg         *autoscalingv1alpha1.PricingConfig
		openCostErr error
		want        Prices
	}{
		{name: "no config"},
		{name: "static", cfg: &autoscalingv1alpha1.PricingConfig{Source: "static", Provider: "aws", Region: "eu-central-1"}, want: fromAWS},
		{
			name:  "request wins over override wins over table",
			given: Prices{CPUPricePerCoreHour: ptr.To(0.5), Source: SourceOverride},
			cfg:   &autoscalingv1alpha1.PricingConfig{Provider: "aws", CPUPerCoreHour: "0.03", MemoryPerGiBHour: "0.004"},
			want:  Prices{CPUPricePerCoreHour: ptr.To(0.5), MemPricePerGiBHour: ptr.To(0.004), Source: SourceOverride},
		},
		{
			name: "one override",
			cfg:  &autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "eu-central-1", MemoryPerGiBHour: "0"},
			want: with(fromAWS, func(p *Prices) { p.MemPricePerGiBHour = ptr.To(0.0) }),
		},
		{
			name: "opencost",
			cfg:  &autoscalingv1alpha1.PricingConfig{Source: "opencost", Provider: "aws"},
			want: Prices{CPUPricePerCoreHour: ptr.To(0.021), MemPricePerGiBHour: ptr.To(0.003), Source: SourceOpenCost, AsOf: "2026-12-28"},
		},
		{
			name: "opencost falls back to the table", openCostErr: errors.New("status 503"),
			cfg:  &autoscalingv1alpha1.PricingConfig{Source: "opencost", Provider: "aws", Region: "eu-central-1"},
			want: with(fromAWS, func(p *Prices) { p.Note = "OpenCost prices are not available: status 503" }),
		},
		{
			name: "opencost without fallback", openCostErr: errors.New("status 503"),
			cfg: &autoscalingv1alpha1.PricingConfig{Source: "opencost"},
			want: Prices{Note: "OpenCost prices are not available: status 503; " +
				"CPU has no price: set provider or cpuPerCoreHour in spec.pricing of the Atelier; " +
				"memory has no price: set provider or memoryPerGiBHour in spec.pricing of the Atelier"},
		},
		{
			name: "only one price",
			cfg:  &autoscalingv1alpha1.PricingConfig{CPUPerCoreHour: "0.03"},
			want: Prices{CPUPricePerCoreHour: ptr.To(0.03), Source: SourceOverride,
				Note: "memory has no price: set provider or memoryPerGiBHour in spec.pricing of the Atelier"},
		},
		{
			name:  "nothing is missing",
			given: Prices{CPUPricePerCoreHour: ptr.To(1.0), MemPricePerGiBHour: ptr.To(2.0), Source: SourceOverride},
			cfg:   &autoscalingv1alpha1.PricingConfig{Source: "opencost"}, openCostErr: errors.New("must not be asked"),
			want: Prices{CPUPricePerCoreHour: ptr.To(1.0), MemPricePerGiBHour: ptr.To(2.0), Source: SourceOverride},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.given
			got.FillFromConfig(tt.cfg, func() (UnitPrice, error) { return openCost, tt.openCostErr })
			assert.Equal(t, tt.want, got)
		})
	}

	var p Prices
	p.FillFromConfig(&autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "mars-1", CPUPerCoreHour: "cheap"}, nil)
	assert.False(t, p.Priced())
	assert.Contains(t, p.Note, `spec.pricing.cpuPerCoreHour "cheap" is not a price`)
	assert.Contains(t, p.Note, `no built-in aws price for region "mars-1"`)
}
