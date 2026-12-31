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
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

//go:embed node_families.json
var familiesJSON []byte

// familyPrices are the node prices of one region. PerHour has the price of one
// unit of size for a family ("m7i.*"), and of the whole machine for a type
// ("u-6tb1.112xlarge") that doesn't cost its size times the family's price.
type familyPrices struct {
	Provider string             `json:"provider"`
	Region   string             `json:"region"`
	Currency string             `json:"currency"`
	AsOf     string             `json:"asOf"`
	Source   string             `json:"source"`
	PerHour  map[string]float64 `json:"perHour"`
}

// families holds the node prices by provider and region.
var families = mustLoadFamilies(familiesJSON)

func mustLoadFamilies(data []byte) map[[2]string]familyPrices {
	t, err := loadFamilies(data)
	if err != nil {
		panic("pricing: invalid embedded node_families.json: " + err.Error())
	}
	return t
}

func loadFamilies(data []byte) (map[[2]string]familyPrices, error) {
	var file struct {
		Prices []familyPrices `json:"prices"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	t := make(map[[2]string]familyPrices, len(file.Prices))
	for _, p := range file.Prices {
		key := [2]string{p.Provider, p.Region}
		if _, ok := t[key]; ok {
			return nil, fmt.Errorf("duplicate %s region %s", p.Provider, p.Region)
		}
		for name, perHour := range p.PerHour {
			if !positive(perHour) {
				return nil, fmt.Errorf("%s in %s has the price %v", name, p.Region, perHour)
			}
		}
		t[key] = p
	}
	return t, nil
}

var (
	awsSize   = regexp.MustCompile(`^([a-z0-9-]+)\.(?:metal-)?(?:(nano|micro|small|medium|large|xlarge)|(\d+)xl(?:arge)?)$`)
	azureSize = regexp.MustCompile(`^(standard_[a-z]+)(\d+)(?:-\d+)?([a-z_].*)?$`)
	gcpSize   = regexp.MustCompile(`^([a-z0-9]+-[a-z]+-)(\d+)(-[a-z-]+)?$`)
)

// awsSmall are the sizes below 2xlarge, in units of an xlarge.
var awsSmall = map[string]float64{
	"nano": 1. / 32, "micro": 1. / 16, "small": 1. / 8, "medium": 1. / 4, "large": 1. / 2, "xlarge": 1,
}

// MachineFamily splits a machine type into its family and its size within it:
// "m7i.*" and 2 for m7i.2xlarge, "standard_d*s_v5" and 8 for Standard_D8s_v5,
// "n4-standard-*" and 16 for n4-standard-16. An Azure size with fewer active
// CPUs (Standard_E96-24s_v5) has the size, and the price, of the full one. It
// returns false for a name without a size, such as c6i.metal or e2-medium.
func MachineFamily(provider, machineType string) (family string, size float64, ok bool) {
	name := normalize(machineType)
	var number string
	switch normalize(provider) {
	case "aws":
		m := awsSize.FindStringSubmatch(name)
		if m == nil {
			return "", 0, false
		}
		if m[2] != "" {
			return m[1] + ".*", awsSmall[m[2]], true
		}
		family, number = m[1]+".*", m[3]
	case "azure":
		m := azureSize.FindStringSubmatch(name)
		if m == nil {
			return "", 0, false
		}
		family, number = m[1]+"*"+m[3], m[2]
	case "gcp":
		m := gcpSize.FindStringSubmatch(name)
		if m == nil {
			return "", 0, false
		}
		family, number = m[1]+"*"+m[3], m[2]
	default:
		return "", 0, false
	}
	size, err := strconv.ParseFloat(number, 64)
	return family, size, err == nil && size > 0
}

// MachinePrice is the on-demand list price of a machine type in a region.
type MachinePrice struct {
	PerHour                   float64
	Currency, AsOf, Reference string
}

// PriceMachine returns the on-demand Linux list price of a machine type. It
// returns false for an unknown provider, region or type, and never the price
// of another region or family.
func PriceMachine(provider, region, machineType string) (MachinePrice, bool) {
	provider, region = normalize(provider), normalize(region)
	p, ok := families[[2]string{provider, region}]
	if ok {
		out := MachinePrice{Currency: p.Currency, AsOf: p.AsOf, Reference: p.Source}
		if out.PerHour, ok = p.PerHour[normalize(machineType)]; ok {
			return out, true
		}
		if family, size, known := MachineFamily(provider, machineType); known {
			if unit, ok := p.PerHour[family]; ok {
				out.PerHour = unit * size
				return out, true
			}
		}
	}
	// The Google Cloud machines with GPUs are on a page of their own.
	for _, m := range machines[provider][region] {
		if strings.EqualFold(m.Type, normalize(machineType)) {
			return MachinePrice{PerHour: m.PerHour, Currency: m.Currency, AsOf: m.AsOf, Reference: m.Reference}, true
		}
	}
	return MachinePrice{}, false
}
