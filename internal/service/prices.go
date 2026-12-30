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
	"context"
	"errors"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/pricing"
)

// SavingsPricing echoes the prices used for the cost figures.
type SavingsPricing = pricing.Prices

// AddDefaultPrices sets the prices the request did not give from spec.pricing
// of the Atelier. Without an Atelier or without spec.pricing it changes nothing.
func (s *Service) AddDefaultPrices(ctx context.Context, p *SavingsPricing) {
	if p.CPUPricePerCoreHour != nil && p.MemPricePerGiBHour != nil {
		return
	}
	atelier, err := s.Atelier(ctx)
	var notFound *NotFoundError
	switch {
	case errors.As(err, &notFound):
	case err != nil:
		p.Note = "default prices are not available: the Atelier cannot be read: " + err.Error()
	default:
		s.addAtelierPrices(ctx, atelier, p)
	}
}

// addAtelierPrices sets the prices missing in p from spec.pricing of atelier.
func (s *Service) addAtelierPrices(ctx context.Context, atelier *autoscalingv1alpha1.Atelier, p *SavingsPricing) {
	p.FillFromConfig(atelier.Spec.Pricing, func() (pricing.UnitPrice, error) {
		return s.openCostPrice(ctx, atelier)
	})
}
