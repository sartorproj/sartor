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

// Command pricing generates internal/pricing/prices.json, gpu_machines.json
// and node_families.json from the price lists AWS, Azure and Google Cloud publish. See README.md for
// the method.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	currencyUSD = "USD"
	maxAttempts = 8
	// userAgent names this tool; cloud.google.com answers Go's default user
	// agent with an empty page.
	userAgent = "sartor-pricing (+https://github.com/sartorproj/sartor)"
)

// machine is one machine type with its hourly list price.
type machine struct {
	Type      string  `json:"type"`
	VCPU      float64 `json:"vcpu"`
	MemoryGiB float64 `json:"memoryGiB"`
	PerHour   float64 `json:"perHour"`
	// GPUs is zero when the price list doesn't have it.
	GPUs float64 `json:"-"`
}

// price is one row of prices.json. Source and AsOf tell where and when the
// prices of Machines were read; the unit prices are the fit of Machines.
type price struct {
	Provider         string    `json:"provider"`
	Region           string    `json:"region"`
	CPUPerCoreHour   float64   `json:"cpuPerCoreHour"`
	MemoryPerGiBHour float64   `json:"memoryPerGiBHour"`
	Currency         string    `json:"currency"`
	AsOf             string    `json:"asOf"`
	Source           string    `json:"source"`
	Machines         []machine `json:"machines"`
}

// regionPrices is what a provider publishes for one region.
type regionPrices struct {
	region   string
	source   string
	machines []machine
}

// provider reads the published prices of the machine types it is fitted to.
type provider struct {
	name     string
	machines []string
	fetch    func(ctx context.Context, types []string) ([]regionPrices, error)
	// fetchGPUs reads the prices of the machine types with GPUs.
	fetchGPUs func(ctx context.Context, types []string) ([]regionPrices, error)
	// fetchNodes reads the prices of all machine types; only Type and PerHour
	// have to be set.
	fetchNodes func(ctx context.Context) ([]regionPrices, error)
}

// The machine types have 4 vCPUs and 2, 4 and 8 GiB per vCPU: the compute-,
// general- and memory-optimized sizes of one generation.
var providers = []provider{
	{name: "aws", machines: []string{"c7i.xlarge", "m7i.xlarge", "r7i.xlarge"},
		fetch: fetchAWS, fetchGPUs: fetchAWS, fetchNodes: fetchAWSNodes},
	{name: "azure", machines: []string{"Standard_D4ls_v6", "Standard_D4s_v6", "Standard_E4s_v6"},
		fetch: fetchAzure, fetchGPUs: fetchAzureGPUs, fetchNodes: fetchAzureNodes},
	{name: "gcp", machines: []string{"n4-highcpu-4", "n4-standard-4", "n4-highmem-4"},
		fetch: fetchGCP, fetchGPUs: fetchGCPGPUs, fetchNodes: fetchGCPNodes},
}

func main() {
	out := flag.String("out", "internal/pricing/prices.json", "File for the CPU and memory prices; empty skips them.")
	gpuOut := flag.String("gpu-out", "internal/pricing/gpu_machines.json", "File for the GPU machines; empty skips them.")
	nodeOut := flag.String("node-out", "internal/pricing/node_families.json",
		"File for the node prices; empty skips them.")
	flag.Parse()
	for _, f := range []struct {
		path string
		run  func(ctx context.Context, out string) error
	}{{*out, run}, {*gpuOut, runGPUs}, {*nodeOut, runFamilies}} {
		if f.path == "" {
			continue
		}
		if err := f.run(context.Background(), f.path); err != nil {
			fmt.Fprintln(os.Stderr, "pricing:", err)
			os.Exit(1)
		}
	}
}

// runGPUs writes the prices of the machines with GPUs of all providers, or
// nothing when one cannot be read.
func runGPUs(ctx context.Context, out string) error {
	asOf := time.Now().UTC().Format(time.DateOnly)
	var rows []gpuPrices
	for _, p := range providers {
		regions, err := p.fetchGPUs(ctx, gpuTypes(p.name))
		if err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
		priced, err := buildGPUPrices(p.name, regions, asOf)
		if err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
		if len(priced) == 0 {
			return fmt.Errorf("%s: no region has a price of a machine with GPUs", p.name)
		}
		fmt.Fprintf(os.Stderr, "%s: GPU machines in %d regions\n", p.name, len(priced))
		rows = append(rows, priced...)
	}
	data, err := encodeGPUs(rows)
	if err != nil {
		return err
	}
	return os.WriteFile(out, data, 0o644)
}

// run writes the prices of all providers, or nothing when one cannot be read.
func run(ctx context.Context, out string) error {
	asOf := time.Now().UTC().Format(time.DateOnly)
	var rows []price
	for _, p := range providers {
		regions, err := p.fetch(ctx, p.machines)
		if err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
		priced, skipped := buildRows(p, regions, asOf)
		if len(priced) == 0 {
			return fmt.Errorf("%s: no region has a price", p.name)
		}
		fmt.Fprintf(os.Stderr, "%s: %d regions\n", p.name, len(priced))
		for _, s := range skipped {
			fmt.Fprintf(os.Stderr, "%s: left out %s\n", p.name, s)
		}
		rows = append(rows, priced...)
	}
	data, err := encode(rows)
	if err != nil {
		return err
	}
	return os.WriteFile(out, data, 0o644)
}

// buildRows derives the unit prices of every region that has a price for all
// machine types, sorted by region, and explains the regions it leaves out.
func buildRows(p provider, regions []regionPrices, asOf string) (rows []price, skipped []string) {
	sort.Slice(regions, func(i, j int) bool { return regions[i].region < regions[j].region })
	for _, r := range regions {
		if missing := missingTypes(p.machines, r.machines); len(missing) > 0 {
			skipped = append(skipped, r.region+": no price for "+strings.Join(missing, ", "))
			continue
		}
		slices.SortFunc(r.machines, func(a, b machine) int {
			return slices.Index(p.machines, a.Type) - slices.Index(p.machines, b.Type)
		})
		cpu, memory, err := fit(r.machines)
		if err != nil {
			skipped = append(skipped, r.region+": "+err.Error())
			continue
		}
		rows = append(rows, price{
			Provider: p.name, Region: r.region, CPUPerCoreHour: cpu, MemoryPerGiBHour: memory,
			Currency: currencyUSD, AsOf: asOf, Source: r.source, Machines: r.machines,
		})
	}
	return rows, skipped
}

func missingTypes(want []string, got []machine) []string {
	var missing []string
	for _, t := range want {
		if !slices.ContainsFunc(got, func(m machine) bool { return m.Type == t }) {
			missing = append(missing, t)
		}
	}
	return missing
}

// encode writes one row per line, so a price change is a one-line diff.
func encode(rows []price) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("{\"prices\": [\n")
	if err := encodeLines(&buf, rows); err != nil {
		return nil, err
	}
	buf.WriteString("]}\n")
	return buf.Bytes(), nil
}

// get opens a URL, waiting and retrying when the server limits the rate.
func get(ctx context.Context, url string) (io.ReadCloser, error) {
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK {
			return resp.Body, nil
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests || attempt == maxAttempts {
			return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
		}
		wait := 10 * time.Second
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			wait = time.Duration(s) * time.Second
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

func getJSON(ctx context.Context, url string, v any) error {
	body, err := get(ctx, url)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	if err := json.NewDecoder(body).Decode(v); err != nil {
		return fmt.Errorf("GET %s: %w", url, err)
	}
	return nil
}
