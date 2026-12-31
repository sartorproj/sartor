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


// Package packing puts pods into the free room of nodes. The GPU savings and
// the consolidation report share it, so that both count room the same way.
package packing

import (
	"cmp"
	"iter"
	"slices"
	"strings"
)

// RoomShare is the part of the free room of a node that other pods may take,
// because the scheduler doesn't always pack pods that tightly.
const RoomShare = 0.9

// Size orders pods. Name makes the order of pods of one size stable.
type Size struct {
	GPUs        int64
	MemoryBytes int64
	CPUCores    float64
	Name        string
}

// LargestFirst returns the pods with the largest first: by GPUs, then memory,
// then CPU. Large pods fit in few places, so they choose first.
func LargestFirst[P any](pods []P, size func(P) Size) []P {
	return slices.SortedStableFunc(slices.Values(pods), func(a, b P) int {
		x, y := size(a), size(b)
		return cmp.Or(
			cmp.Compare(y.GPUs, x.GPUs), cmp.Compare(y.MemoryBytes, x.MemoryBytes),
			cmp.Compare(y.CPUCores, x.CPUCores), strings.Compare(x.Name, y.Name),
		)
	})
}

// Places are the places 0 to n-1 in order.
func Places(n int) iter.Seq[int] {
	return func(yield func(int) bool) {
		for i := range n {
			if !yield(i) {
				return
			}
		}
	}
}

// PlaceAll puts each pod, in the given order, into the first place for which put
// returns true; put then takes the room. PlaceAll stops at the first pod
// without a place and returns its index, or -1 when all have one. Undoing what
// put did is up to the caller.
func PlaceAll[P any](pods []P, places iter.Seq[int], put func(pod P, place int) bool) int {
	for i, p := range pods {
		found := false
		for place := range places {
			if put(p, place) {
				found = true
				break
			}
		}
		if !found {
			return i
		}
	}
	return -1
}
