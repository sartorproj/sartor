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

package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/pricing"
)

// maxFamilyError is how far the list price of a machine type may be from its
// size times the price of its family. A type beyond it keeps its own price.
const maxFamilyError = 0.01

// gcpNodePricePages have the machines of Google Cloud that nodes can use.
var gcpNodePricePages = []string{
	gcpPricePage,
	"https://cloud.google.com/products/compute/pricing/compute-optimized",
	"https://cloud.google.com/products/compute/pricing/memory-optimized",
	"https://cloud.google.com/products/compute/pricing/storage-optimized",
}

// gcpMachine matches machine types, not sole-tenant nodes (c3-node-176-352).
var gcpMachine = regexp.MustCompile(`^([a-z]\d[a-z]?)-(micro|small|medium|[a-z]+-\d+(-[a-z]+)*)$`)

// familyRow is a row of node_families.json: the node prices of one region.
type familyRow struct {
	Provider string             `json:"provider"`
	Region   string             `json:"region"`
	Currency string             `json:"currency"`
	AsOf     string             `json:"asOf"`
	Source   string             `json:"source"`
	PerHour  map[string]float64 `json:"perHour"`
}

// runFamilies writes the prices of all machine types of all providers, by
// family, or nothing when one cannot be read.
func runFamilies(ctx context.Context, out string) error {
	asOf := time.Now().UTC().Format(time.DateOnly)
	var rows []familyRow
	for _, p := range providers {
		regions, err := p.fetchNodes(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
		slices.SortFunc(regions, func(a, b regionPrices) int { return cmp.Compare(a.region, b.region) })
		var types, single int
		for _, r := range regions {
			perHour := buildFamilies(p.name, r.machines)
			if len(perHour) == 0 {
				continue
			}
			types += len(r.machines)
			for name := range perHour {
				if !strings.Contains(name, "*") {
					single++
				}
			}
			rows = append(rows, familyRow{
				Provider: p.name, Region: r.region, Currency: currencyUSD, AsOf: asOf, Source: r.source, PerHour: perHour,
			})
		}
		if types == 0 {
			return fmt.Errorf("%s: no region has a price", p.name)
		}
		fmt.Fprintf(os.Stderr, "%s: %d prices of machine types, %d of them kept as they are\n", p.name, types, single)
	}
	var buf bytes.Buffer
	buf.WriteString("{\"prices\": [\n")
	if err := encodeLines(&buf, rows); err != nil {
		return err
	}
	buf.WriteString("]}\n")
	return os.WriteFile(out, buf.Bytes(), 0o644)
}

// buildFamilies returns one price per unit of size for every family that has
// one, and the prices of all other machine types.
func buildFamilies(provider string, machines []machine) map[string]float64 {
	type sized struct{ size, perHour float64 }
	families := map[string][]sized{}
	for _, m := range machines {
		if family, size, ok := pricing.MachineFamily(provider, m.Type); ok && m.PerHour > 0 {
			families[family] = append(families[family], sized{size, m.PerHour})
		}
	}
	out := map[string]float64{}
	for family, list := range families {
		// The unit price that is right for most sizes; of equal ones the lower.
		best, fits := 0.0, 0
		for _, m := range list {
			unit, n := m.perHour/m.size, 0
			for _, o := range list {
				if familyFits(unit, o.size, o.perHour) {
					n++
				}
			}
			if n > fits || n == fits && unit < best {
				best, fits = unit, n
			}
		}
		if 2*fits > len(list) {
			out[family] = rounded(best)
		}
	}
	for _, m := range machines {
		if !(m.PerHour > 0) {
			continue
		}
		family, size, ok := pricing.MachineFamily(provider, m.Type)
		if unit, has := out[family]; !ok || !has || !familyFits(unit, size, m.PerHour) {
			out[strings.ToLower(m.Type)] = m.PerHour
		}
	}
	return out
}

func familyFits(unit, size, perHour float64) bool {
	return math.Abs(unit*size/perHour-1) <= maxFamilyError
}

// rounded keeps six significant digits.
func rounded(v float64) float64 {
	r, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 6, 64), 64)
	return r
}

func fetchAWSNodes(ctx context.Context) ([]regionPrices, error) { return fetchAWS(ctx, nil) }

// azureNodeSizes selects the machine sizes, not dedicated hosts. Without what
// azureOnDemandLinux drops, there are several times fewer pages.
const azureNodeSizes = "startswith(armSkuName, 'Standard_') and contains(skuName, 'Spot') eq false and " +
	"contains(skuName, 'Low Priority') eq false and contains(productName, 'Windows') eq false and " +
	"contains(productName, 'CloudServices') eq false"

func fetchAzureNodes(ctx context.Context) ([]regionPrices, error) {
	items, err := fetchAzureItems(ctx, azureNodeSizes)
	if err != nil {
		return nil, err
	}
	current, err := currentAzure(items, azureNode, time.Now())
	if err != nil {
		return nil, err
	}
	regions := map[string][]machine{}
	for k, item := range current {
		regions[k.region] = append(regions[k.region], machine{Type: k.sku, PerHour: item.RetailPrice})
	}
	out := make([]regionPrices, 0, len(regions))
	for region, machines := range regions {
		out = append(out, regionPrices{region: region, source: azureURL(azureNodeSizes, region), machines: machines})
	}
	return out, nil
}

// azureNode leaves out what isn't a virtual machine of its own. "Easv5 Series
// CloudServices" has the machine types of the series, at the price of Windows.
func azureNode(i azureItem) bool {
	product := strings.ReplaceAll(i.ProductName, " ", "")
	return i.RetailPrice > 0 && strings.HasPrefix(i.ArmSkuName, "Standard_") &&
		!strings.Contains(product, "CloudServices") && !strings.Contains(product, "DedicatedHost")
}

func fetchGCPNodes(ctx context.Context) ([]regionPrices, error) {
	regions := map[string][]machine{}
	for _, url := range gcpNodePricePages {
		body, err := get(ctx, url)
		if err != nil {
			return nil, err
		}
		page, err := io.ReadAll(body)
		_ = body.Close()
		if err != nil {
			return nil, err
		}
		list, err := parseGCP(page, url, nil, parseGCPNodeTable)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", url, err)
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("%s: no prices", url)
		}
		for _, r := range list {
			regions[r.region] = append(regions[r.region], r.machines...)
		}
	}
	out := make([]regionPrices, 0, len(regions))
	for region, machines := range regions {
		out = append(out, regionPrices{
			region: region, source: "https://cloud.google.com/products/compute/pricing", machines: machines,
		})
	}
	return out, nil
}

// parseGCPNodeTable reads the machine types of any table that starts with
// them. The first price of a row is the one without a commitment.
func parseGCPNodeTable(header, rows any, _ []string) ([]machine, error) {
	names := gcpTexts(header)
	if len(names) == 0 || !strings.EqualFold(names[0], "machine type") && !strings.EqualFold(names[0], "vm shape") {
		return nil, nil
	}
	list, ok := rows.([]any)
	if !ok {
		return nil, errors.New("a price table without rows")
	}
	var machines []machine
	for _, row := range list {
		cells := gcpTexts(row)
		if len(cells) == 0 {
			continue
		}
		// "n1-standard-96 Skylake Platform only"
		words := strings.Fields(cells[0])
		if len(words) == 0 || !gcpMachine.MatchString(words[0]) || strings.Contains(words[0], "-node-") {
			continue
		}
		i := slices.IndexFunc(cells, func(c string) bool { return strings.HasPrefix(c, "$") })
		if i < 0 || i >= len(names) || !strings.HasPrefix(names[i], "Default") && !strings.HasPrefix(names[i], "Price") {
			continue
		}
		perHour := gcpPrice.FindStringSubmatch(cells[i])
		if perHour == nil {
			continue
		}
		v, err := strconv.ParseFloat(perHour[1], 64)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", words[0], err)
		}
		machines = append(machines, machine{Type: words[0], PerHour: v})
	}
	return machines, nil
}
