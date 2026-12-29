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
	"errors"
	"fmt"
	"math"
)

// maxFitError is the largest accepted difference between a machine's list
// price and the price computed from the derived unit prices. Published prices
// fit within about 5%; more means that the prices do not belong together.
const maxFitError = 0.1

// fit splits machine prices into a price per vCPU and a price per GiB: the
// least-squares solution of price = vCPU x cpu + GiB x memory.
func fit(machines []machine) (cpu, memory float64, err error) {
	var cc, cm, mm, cp, mp float64
	for _, m := range machines {
		cc += m.VCPU * m.VCPU
		cm += m.VCPU * m.MemoryGiB
		mm += m.MemoryGiB * m.MemoryGiB
		cp += m.VCPU * m.PerHour
		mp += m.MemoryGiB * m.PerHour
	}
	det := cc*mm - cm*cm
	if math.Abs(det) < 1e-9 {
		return 0, 0, errors.New("the machines do not differ in memory per vCPU")
	}
	cpu = round((cp*mm - mp*cm) / det)
	memory = round((mp*cc - cp*cm) / det)
	if cpu <= 0 || memory <= 0 {
		return 0, 0, fmt.Errorf("the fit gives %g per vCPU and %g per GiB", cpu, memory)
	}
	if e := fitError(machines, cpu, memory); e > maxFitError {
		return 0, 0, fmt.Errorf("the fit is %.1f%% off a list price", e*100)
	}
	return cpu, memory, nil
}

// fitError returns the largest relative difference between the list price of
// a machine and its price at the given unit prices.
func fitError(machines []machine, cpu, memory float64) float64 {
	var worst float64
	for _, m := range machines {
		worst = max(worst, math.Abs((m.VCPU*cpu+m.MemoryGiB*memory)/m.PerHour-1))
	}
	return worst
}

// round keeps six decimals, more than the fit is accurate to.
func round(v float64) float64 { return math.Round(v*1e6) / 1e6 }
