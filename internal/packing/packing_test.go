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

package packing

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLargestFirst(t *testing.T) {
	pods := []Size{
		{CPUCores: 1, Name: "b"}, {CPUCores: 1, Name: "a"}, {CPUCores: 2, Name: "c"}, {MemoryBytes: 1, Name: "d"}, {GPUs: 1, Name: "e"},
	}
	given := slices.Clone(pods)
	names := make([]string, 0, len(pods))
	for _, p := range LargestFirst(pods, func(s Size) Size { return s }) {
		names = append(names, p.Name)
	}
	assert.Equal(t, []string{"e", "d", "c", "a", "b"}, names)
	assert.Equal(t, given, pods, "the given list stays as it is")
}

func TestPlaceAll(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pods, room []int
		want       int
		left       []int
	}{
		{name: "nothing to place", room: []int{1}, want: -1, left: []int{1}},
		{name: "the first place with room", pods: []int{2, 1, 1}, room: []int{1, 3}, want: -1, left: []int{0, 0}},
		{name: "one doesn't fit", pods: []int{2, 2, 1}, room: []int{3, 1}, want: 1, left: []int{1, 1}},
		{name: "no place", pods: []int{1}, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PlaceAll(tc.pods, Places(len(tc.room)), func(pod, place int) bool {
				if tc.room[place] < pod {
					return false
				}
				tc.room[place] -= pod
				return true
			})
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.left, tc.room)
		})
	}
}
