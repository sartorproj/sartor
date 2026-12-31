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

package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/consolidation"
)

func TestNodePrices(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(down.Close)
	s := newTestService(nil)
	assert.Equal(t, consolidation.Prices{Source: consolidation.PriceList}, s.NodePrices(t.Context(), nil))
	for _, tc := range []struct {
		name     string
		pricing  *autoscalingv1alpha1.PricingConfig
		openCost string
		source   consolidation.PriceSource
		note     string
		cpu      float64
	}{
		{name: "no prices", source: consolidation.PriceList},
		{name: "a provider", pricing: &autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "us-east-1"}, source: consolidation.PriceList},
		{
			name: "own prices", pricing: &autoscalingv1alpha1.PricingConfig{CPUPerCoreHour: "0.05", MemoryPerGiBHour: "0.01"},
			source: consolidation.PriceOwn, cpu: 0.05,
		},
		{name: "only one price", pricing: &autoscalingv1alpha1.PricingConfig{CPUPerCoreHour: "0.05"}, source: consolidation.PriceList, note: onePrice},
		{
			name: "OpenCost is away", pricing: &autoscalingv1alpha1.PricingConfig{Source: autoscalingv1alpha1.PricingSourceOpenCost}, openCost: "://user:secret@" + down.Listener.Addr().String(),
			source: consolidation.PriceList, note: "OpenCost prices are not available, so these are list prices",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			atelier := &autoscalingv1alpha1.Atelier{Spec: autoscalingv1alpha1.AtelierSpec{Pricing: tc.pricing}}
			if tc.openCost != "" {
				atelier.Spec.OpenCost = &autoscalingv1alpha1.OpenCostConfig{URL: "http" + tc.openCost}
			}
			got := s.NodePrices(t.Context(), atelier)
			assert.Equal(t, tc.source, got.Source)
			assert.Contains(t, got.Note, tc.note)
			assert.Equal(t, tc.note == "", got.Note == "", got.Note)
			assert.NotContains(t, got.Note, "secret")
			if tc.cpu > 0 {
				require.NotNil(t, got.Units.CPUPricePerCoreHour)
				assert.InDelta(t, tc.cpu, *got.Units.CPUPricePerCoreHour, 1e-9)
			} else {
				assert.Nil(t, got.Units.CPUPricePerCoreHour)
			}
		})
	}
}
