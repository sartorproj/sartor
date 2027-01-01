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

package metrics

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReadInParts_Cover checks that no point of the window is left out or read twice.
func TestReadInParts_Cover(t *testing.T) {
	for _, window := range []time.Duration{time.Hour, 90 * time.Minute, 25 * time.Hour, 36 * time.Hour, 7 * 24 * time.Hour, 30 * 24 * time.Hour} {
		for _, allowed := range []time.Duration{time.Hour, 5 * time.Hour, 24 * time.Hour, window} {
			var length, next time.Duration
			allowed = max(allowed, window/mostParts+partStep)
			err := ReadInParts(t.Context(), window, &length, func(before, part time.Duration) error {
				if part > allowed {
					return &TooLargeError{}
				}
				assert.Equal(t, next, before)
				assert.Zero(t, part%partStep)
				next += part
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, window, next, "%s with at most %s", window, allowed)
		}
	}
}

func TestReadInParts_Stops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	var length time.Duration
	err := ReadInParts(ctx, 24*time.Hour, &length, func(time.Duration, time.Duration) error { calls++; cancel(); return &TooLargeError{} })
	require.Error(t, err)
	assert.Equal(t, 1, calls)

	broken := errors.New("broken")
	require.ErrorIs(t, ReadInParts(t.Context(), 24*time.Hour, &length, func(time.Duration, time.Duration) error { return broken }), broken)
}

// TestPartQuantile compares the highest quantile of the parts with that of the window, also
// when there is usage for only some of the time.
func TestPartQuantile(t *testing.T) {
	quantile := func(q float64, values []float64) float64 {
		values = slices.Sorted(slices.Values(values))
		rank := q * float64(len(values)-1)
		low := int(rank)
		return values[low] + (rank-float64(low))*(values[min(low+1, len(values)-1)]-values[low])
	}
	random := rand.New(rand.NewPCG(1, 2))
	for range 300 {
		const window = 24 * time.Hour
		values := make([]float64, window/partStep)
		up := 1 + random.IntN(12)
		if random.IntN(3) == 0 {
			up = 12
		}
		for i := range values {
			values[i] = math.Pow(random.Float64(), 20)
			if random.IntN(2) == 0 && i >= 12 {
				values[i] = values[i-12] // Parts that are alike are the worst case.
			}
		}
		for _, length := range []time.Duration{time.Hour, 2 * time.Hour, 6 * time.Hour, 12 * time.Hour} {
			for _, q := range []float64{0.5, 0.9, 0.95, 0.99, 1} {
				highest := 0.0
				var all []float64
				for part := range slices.Chunk(values, int(length/partStep)) {
					var found []float64
					for i, v := range part {
						if i%12 < up {
							found = append(found, v)
						}
					}
					raised, samples := PartQuantile(q, window, length)
					if len(found) < samples {
						raised = 1
					}
					all, highest = append(all, found...), max(highest, quantile(raised, found))
				}
				assert.GreaterOrEqual(t, highest+1e-12, quantile(q, all), "%v in parts of %s, %d of 12 samples", q, length, up)
			}
		}
	}
	whole, samples := PartQuantile(0.95, time.Hour, time.Hour)
	assert.InDelta(t, 0.95, whole, 0)
	assert.Zero(t, samples)
}

func TestWindowText(t *testing.T) {
	for window, want := range map[time.Duration]string{
		168 * time.Hour: "7 days", 24 * time.Hour: "24 hours", 36 * time.Hour: "36 hours", 48 * time.Hour: "2 days",
		time.Hour: "1 hour", 90 * time.Minute: "90 minutes", time.Minute: "1 minute",
		90 * time.Second: "1m30s", 0: "0s", -time.Hour: "-1h0m0s",
	} {
		assert.Equal(t, want, WindowText(window), window)
	}
}
