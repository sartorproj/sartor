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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const gcpPricePage = "https://cloud.google.com/products/compute/pricing/general-purpose"

var (
	// gcpRegion matches the region of a price table, for example
	// "Iowa (us-central1)".
	gcpRegion = regexp.MustCompile(`\(([a-z]+-[a-z]+\d+)\)$`)
	gcpPrice  = regexp.MustCompile(`^\$([0-9.]+) / 1 hour$`)
	htmlTag   = regexp.MustCompile(`<[^>]*>`)
)

func fetchGCP(ctx context.Context, types []string) ([]regionPrices, error) {
	body, err := get(ctx, gcpPricePage)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	page, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	return parseGCP(page, types)
}

// parseGCP reads the prices from the data embedded in the pricing page, which
// has the tables of all regions; its HTML only shows one region. A table is a
// JSON array that starts with the header, the rows and the region name. Every
// table comes twice, with prices per hour and per month.
func parseGCP(page []byte, types []string) ([]regionPrices, error) {
	_, data, ok := bytes.Cut(page, []byte("AF_initDataCallback({key: 'ds:0'"))
	if ok {
		_, data, ok = bytes.Cut(data, []byte("data:"))
	}
	if !ok {
		return nil, errors.New("the pricing page has no embedded data")
	}
	var root any
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&root); err != nil {
		return nil, fmt.Errorf("embedded data of the pricing page: %w", err)
	}
	regions := map[string][]machine{}
	if err := walkGCPTables(root, types, regions); err != nil {
		return nil, err
	}
	out := make([]regionPrices, 0, len(regions))
	for region, machines := range regions {
		out = append(out, regionPrices{region: region, source: gcpPricePage, machines: machines})
	}
	return out, nil
}

func walkGCPTables(node any, types []string, regions map[string][]machine) error {
	list, ok := node.([]any)
	if !ok {
		return nil
	}
	if region := gcpTableRegion(list); region != "" {
		machines, err := parseGCPTable(gcpTexts(list[0]), gcpTexts(list[1]), types)
		if err != nil {
			return fmt.Errorf("%s: %w", region, err)
		}
		for _, m := range machines {
			i := slices.IndexFunc(regions[region], func(o machine) bool { return o.Type == m.Type })
			switch {
			case i < 0:
				regions[region] = append(regions[region], m)
			case regions[region][i] != m:
				return fmt.Errorf("several on-demand prices for %s in %s", m.Type, region)
			}
		}
		return nil
	}
	for _, child := range list {
		if err := walkGCPTables(child, types, regions); err != nil {
			return err
		}
	}
	return nil
}

// gcpTableRegion returns the region when the array is the table of one
// region, else "".
func gcpTableRegion(list []any) string {
	if len(list) < 3 {
		return ""
	}
	if _, ok := list[1].([]any); !ok {
		return ""
	}
	name, _ := list[2].(string)
	if m := gcpRegion.FindStringSubmatch(name); m != nil {
		return m[1]
	}
	return ""
}

// parseGCPTable reads machine types from the texts of a table with the
// columns machine type, vCPUs, memory, default (on-demand) price, and maybe
// more. A table with other columns or with prices per month has none.
func parseGCPTable(header, cells, types []string) ([]machine, error) {
	if len(header) < 4 || header[0] != "Machine type" || header[1] != "Virtual CPUs" ||
		header[2] != "Memory" || !strings.HasPrefix(header[3], "Default") {
		return nil, nil
	}
	var machines []machine
	for i := 0; i+3 < len(cells); i++ {
		if !slices.Contains(types, cells[i]) {
			continue
		}
		perHour := gcpPrice.FindStringSubmatch(cells[i+3])
		if perHour == nil {
			continue
		}
		memory, ok := strings.CutSuffix(cells[i+2], " GiB")
		if !ok {
			return nil, fmt.Errorf("%s: memory %q is not in GiB", cells[i], cells[i+2])
		}
		m := machine{Type: cells[i]}
		var errs [3]error
		m.VCPU, errs[0] = strconv.ParseFloat(cells[i+1], 64)
		m.MemoryGiB, errs[1] = strconv.ParseFloat(memory, 64)
		m.PerHour, errs[2] = strconv.ParseFloat(perHour[1], 64)
		if err := errors.Join(errs[:]...); err != nil {
			return nil, fmt.Errorf("%s: %w", m.Type, err)
		}
		machines = append(machines, m)
	}
	return machines, nil
}

// gcpTexts returns the texts below a node in order, without HTML tags.
func gcpTexts(node any) []string {
	switch v := node.(type) {
	case string:
		return []string{strings.TrimSpace(htmlTag.ReplaceAllString(v, ""))}
	case []any:
		var out []string
		for _, child := range v {
			out = append(out, gcpTexts(child)...)
		}
		return out
	}
	return nil
}
