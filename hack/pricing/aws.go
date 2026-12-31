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
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	awsPriceList   = "https://pricing.us-east-1.amazonaws.com"
	awsRegionIndex = awsPriceList + "/offers/v1.0/aws/AmazonEC2/current/region_index.json"
	awsDownloads   = 4
)

// awsRegion matches regions, not Local Zones (us-west-2-lax-1) or Wavelength
// Zones (us-east-1-wl1-bos1).
var awsRegion = regexp.MustCompile(`^[a-z]{2}(-gov)?-[a-z]+-\d$`)

// awsOnDemandLinux are the columns that select the on-demand price of a
// shared-tenancy Linux machine without extra software.
var awsOnDemandLinux = map[string]string{
	"TermType":          "OnDemand",
	"MarketOption":      "OnDemand",
	"Tenancy":           "Shared",
	"Operating System":  "Linux",
	"operation":         "RunInstances",
	"Pre Installed S/W": "NA",
	"CapacityStatus":    "Used",
	"Unit":              "Hrs",
	"Currency":          currencyUSD,
}

// fetchAWS reads the EC2 price list of every region. The lists have about
// 300 MB each and are filtered while they download. Without types it reads all.
func fetchAWS(ctx context.Context, types []string) ([]regionPrices, error) {
	var index struct {
		Regions map[string]struct {
			CurrentVersionURL string `json:"currentVersionUrl"`
		} `json:"regions"`
	}
	if err := getJSON(ctx, awsRegionIndex, &index); err != nil {
		return nil, err
	}
	var out []regionPrices
	for region, r := range index.Regions {
		if awsRegion.MatchString(region) {
			// The URL names the version of the price list, so it keeps its content.
			out = append(out, regionPrices{
				region: region,
				source: awsPriceList + strings.TrimSuffix(r.CurrentVersionURL, ".json") + ".csv",
			})
		}
	}
	errs := make([]error, len(out))
	slots := make(chan struct{}, awsDownloads)
	var wg sync.WaitGroup
	for i := range out {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			out[i].machines, errs[i] = fetchAWSRegion(ctx, out[i].source, types)
		})
	}
	wg.Wait()
	return out, errors.Join(errs...)
}

func fetchAWSRegion(ctx context.Context, source string, types []string) ([]machine, error) {
	body, err := get(ctx, source)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	machines, err := parseAWS(body, types)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	return machines, nil
}

// parseAWS reads the prices of the machine types from an EC2 price list in
// CSV format, or all prices without types: a few lines about the file, a header line and the prices.
func parseAWS(r io.Reader, types []string) ([]machine, error) {
	reader := csv.NewReader(r)
	reader.FieldsPerRecord = -1
	reader.ReuseRecord = true
	var columns map[string]int
	var machines []machine
	for {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if columns == nil {
			if record[0] == "SKU" {
				if columns, err = awsColumns(record); err != nil {
					return nil, err
				}
			}
			continue
		}
		if types != nil && !slices.Contains(types, record[columns["Instance Type"]]) || !awsMatches(record, columns) {
			continue
		}
		m, err := parseAWSMachine(record, columns)
		if err != nil {
			return nil, err
		}
		// Capacity blocks and machines that can't be bought on demand cost 0.
		if types == nil && m.PerHour == 0 {
			continue
		}
		if slices.ContainsFunc(machines, func(o machine) bool { return o.Type == m.Type }) {
			return nil, fmt.Errorf("several on-demand prices for %s", m.Type)
		}
		machines = append(machines, m)
	}
	if columns == nil {
		return nil, errors.New("no header line")
	}
	return machines, nil
}

func awsColumns(header []string) (map[string]int, error) {
	columns := make(map[string]int, len(header))
	for i, name := range header {
		columns[strings.Clone(name)] = i
	}
	required := slices.AppendSeq([]string{"Instance Type", "vCPU", "Memory", "PricePerUnit"}, maps.Keys(awsOnDemandLinux))
	for _, name := range required {
		if _, ok := columns[name]; !ok {
			return nil, fmt.Errorf("no column %q", name)
		}
	}
	return columns, nil
}

func awsMatches(record []string, columns map[string]int) bool {
	for name, want := range awsOnDemandLinux {
		if record[columns[name]] != want {
			return false
		}
	}
	return true
}

func parseAWSMachine(record []string, columns map[string]int) (machine, error) {
	m := machine{Type: strings.Clone(record[columns["Instance Type"]])}
	memory, ok := strings.CutSuffix(record[columns["Memory"]], " GiB")
	if !ok {
		return machine{}, fmt.Errorf("%s: memory %q is not in GiB", m.Type, record[columns["Memory"]])
	}
	var errs [4]error
	if i, ok := columns["GPU"]; ok && record[i] != "" && record[i] != "NA" {
		m.GPUs, errs[3] = strconv.ParseFloat(record[i], 64)
	}
	m.VCPU, errs[0] = strconv.ParseFloat(record[columns["vCPU"]], 64)
	m.MemoryGiB, errs[1] = strconv.ParseFloat(memory, 64)
	m.PerHour, errs[2] = strconv.ParseFloat(record[columns["PricePerUnit"]], 64)
	return m, errors.Join(errs[:]...)
}
