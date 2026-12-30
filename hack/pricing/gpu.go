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
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// gpuMachine is a machine type with NVIDIA GPUs.
type gpuMachine struct {
	Provider string `json:"provider"`
	Type     string `json:"type"`
	// Model is a key of internal/gpu/models.json. No price list names it well
	// enough: AWS and Azure don't have it, Google Cloud has one name for both
	// sizes of the A100.
	Model     string  `json:"model"`
	GPUs      float64 `json:"gpus"`
	VCPU      float64 `json:"vcpu"`
	MemoryGiB float64 `json:"memoryGiB"`
}

// gpuPrices is a row of gpu_machines.json: the machine prices of one region.
type gpuPrices struct {
	Provider string             `json:"provider"`
	Region   string             `json:"region"`
	Currency string             `json:"currency"`
	AsOf     string             `json:"asOf"`
	Source   string             `json:"source"`
	PerHour  map[string]float64 `json:"perHour"`
}

//go:embed gpu_machines.csv
var gpuMachinesCSV string

// gpuMachines are the machine types with whole NVIDIA GPUs and x86 CPUs. See
// README.md for the sources, and for what is left out.
var gpuMachines = mustParseGPUMachines(gpuMachinesCSV)

func mustParseGPUMachines(data string) []gpuMachine {
	list, err := parseGPUMachines(data)
	if err != nil {
		panic("gpu_machines.csv: " + err.Error())
	}
	return list
}

func parseGPUMachines(data string) ([]gpuMachine, error) {
	reader := csv.NewReader(strings.NewReader(data))
	reader.FieldsPerRecord = 6
	records, err := reader.ReadAll()
	if err != nil {
		return nil, err
	}
	var list []gpuMachine
	for _, r := range records[1:] {
		m := gpuMachine{Provider: r[0], Type: r[1], Model: r[2]}
		for i, field := range []*float64{&m.GPUs, &m.VCPU, &m.MemoryGiB} {
			if *field, err = strconv.ParseFloat(r[3+i], 64); err != nil {
				return nil, fmt.Errorf("%s: %w", m.Type, err)
			}
		}
		list = append(list, m)
	}
	return list, nil
}

func gpuTypes(provider string) []string {
	var types []string
	for _, m := range gpuMachines {
		if m.Provider == provider {
			types = append(types, m.Type)
		}
	}
	return types
}

// buildGPUPrices returns the machine prices of every region that has one,
// sorted by region. The sizes a price list has must be those of gpuMachines.
func buildGPUPrices(provider string, regions []regionPrices, asOf string) ([]gpuPrices, error) {
	sort.Slice(regions, func(i, j int) bool { return regions[i].region < regions[j].region })
	var rows []gpuPrices
	for _, r := range regions {
		perHour := map[string]float64{}
		for _, m := range r.machines {
			i := slices.IndexFunc(gpuMachines, func(g gpuMachine) bool { return g.Provider == provider && g.Type == m.Type })
			if i < 0 {
				continue
			}
			g := gpuMachines[i]
			if m.VCPU != g.VCPU || m.MemoryGiB != g.MemoryGiB || m.GPUs != 0 && m.GPUs != g.GPUs {
				return nil, fmt.Errorf("%s in %s: the price list has %v GPUs, %v vCPUs and %v GiB, gpuMachines has %v, %v and %v",
					m.Type, r.region, m.GPUs, m.VCPU, m.MemoryGiB, g.GPUs, g.VCPU, g.MemoryGiB)
			}
			if !(m.PerHour > 0) {
				return nil, fmt.Errorf("%s in %s: the price is %v", m.Type, r.region, m.PerHour)
			}
			perHour[m.Type] = m.PerHour
		}
		if len(perHour) > 0 {
			rows = append(rows, gpuPrices{
				Provider: provider, Region: r.region, Currency: currencyUSD, AsOf: asOf, Source: r.source, PerHour: perHour,
			})
		}
	}
	return rows, nil
}

// encodeGPUs writes one machine and one region per line. Machines without any
// price are left out.
func encodeGPUs(rows []gpuPrices) ([]byte, error) {
	var priced []gpuMachine
	for _, m := range gpuMachines {
		if slices.ContainsFunc(rows, func(r gpuPrices) bool { return r.Provider == m.Provider && r.PerHour[m.Type] > 0 }) {
			priced = append(priced, m)
		}
	}
	var buf bytes.Buffer
	buf.WriteString("{\"machines\": [\n")
	if err := encodeLines(&buf, priced); err != nil {
		return nil, err
	}
	buf.WriteString("],\n\"prices\": [\n")
	if err := encodeLines(&buf, rows); err != nil {
		return nil, err
	}
	buf.WriteString("]}\n")
	return buf.Bytes(), nil
}

// encodeLines writes one element of a JSON array per line.
func encodeLines[T any](buf *bytes.Buffer, list []T) error {
	for i, v := range list {
		var line bytes.Buffer
		enc := json.NewEncoder(&line)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			return err
		}
		buf.Write(bytes.TrimSpace(line.Bytes()))
		if i < len(list)-1 {
			buf.WriteByte(',')
		}
		buf.WriteByte('\n')
	}
	return nil
}
