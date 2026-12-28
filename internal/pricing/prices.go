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
	"errors"
	"fmt"
	"strconv"
	"strings"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// Prices are the unit prices a savings report uses, as shown in the report.
type Prices struct {
	CPUPricePerCoreHour *float64 `json:"cpuPricePerCoreHour,omitempty"`
	MemPricePerGiBHour  *float64 `json:"memPricePerGiBHour,omitempty"`
	// Source is static when a price comes from the built-in tables, opencost
	// when one comes from OpenCost, and override when all prices were given
	// by the user.
	Source string `json:"source,omitempty"`
	// Provider, Region, Currency and AsOf describe the price of the source;
	// they are absent when all prices were given by the user. OpenCost prices
	// only have AsOf.
	Provider string `json:"provider,omitempty"`
	Region   string `json:"region,omitempty"`
	Currency string `json:"currency,omitempty"`
	AsOf     string `json:"asOf,omitempty"`
	// Note says why the configured source could not be used, or why a
	// resource has no price.
	Note string `json:"note,omitempty"`
}

// Priced tells whether at least one resource has a price.
func (p Prices) Priced() bool {
	return p.CPUPricePerCoreHour != nil || p.MemPricePerGiBHour != nil
}

func (p Prices) complete() bool {
	return p.CPUPricePerCoreHour != nil && p.MemPricePerGiBHour != nil
}

// Fill sets the prices that are still missing from u, and describes u as the
// source. It changes nothing when no price is missing.
func (p *Prices) Fill(u UnitPrice) {
	if p.complete() {
		return
	}
	if p.CPUPricePerCoreHour == nil {
		p.CPUPricePerCoreHour = &u.CPUPerCoreHour
	}
	if p.MemPricePerGiBHour == nil {
		p.MemPricePerGiBHour = &u.MemoryPerGiBHour
	}
	p.Source, p.Provider, p.Region = u.Source, u.Provider, u.Region
	p.Currency, p.AsOf = u.Currency, u.AsOf
}

// FillFromConfig sets the prices that are still missing from spec.pricing of
// an Atelier: its overrides first, then its source. openCost returns the
// OpenCost prices and is only called when they are needed. Problems never
// fail a report; they are explained in Note.
func (p *Prices) FillFromConfig(cfg *autoscalingv1alpha1.PricingConfig, openCost func() (UnitPrice, error)) {
	if cfg == nil || p.complete() {
		return
	}
	var notes []string
	note := func(err error) {
		if err != nil {
			notes = append(notes, err.Error())
		}
	}
	note(override(&p.CPUPricePerCoreHour, "cpuPerCoreHour", cfg.CPUPerCoreHour))
	note(override(&p.MemPricePerGiBHour, "memoryPerGiBHour", cfg.MemoryPerGiBHour))
	if p.Priced() && p.Source == "" {
		p.Source = SourceOverride
	}

	if !p.complete() && cfg.Source == autoscalingv1alpha1.PricingSourceOpenCost {
		price, err := openCost()
		if err == nil {
			p.Fill(price)
		} else {
			note(fmt.Errorf("OpenCost prices are not available: %w", err))
		}
	}
	if !p.complete() && cfg.Provider != "" {
		price, err := Lookup(cfg.Provider, cfg.Region)
		if err == nil {
			p.Fill(price)
		}
		note(err)
	}
	if p.CPUPricePerCoreHour == nil {
		note(errors.New("CPU has no price: set provider or cpuPerCoreHour in spec.pricing of the Atelier"))
	}
	if p.MemPricePerGiBHour == nil {
		note(errors.New("memory has no price: set provider or memoryPerGiBHour in spec.pricing of the Atelier"))
	}
	p.Note = strings.Join(notes, "; ")
}

// override sets a missing price from a decimal string of spec.pricing.
func override(price **float64, field, value string) error {
	if *price != nil || value == "" {
		return nil
	}
	v, err := strconv.ParseFloat(value, 64)
	if err != nil || !valid(v) {
		return fmt.Errorf("spec.pricing.%s %q is not a price", field, value)
	}
	*price = &v
	return nil
}

// valid also rejects NaN.
func valid(price float64) bool {
	return price >= 0 && price <= MaxPrice
}
