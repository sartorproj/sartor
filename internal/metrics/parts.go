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
	"time"
)

// TooLargeError means that a query needs more memory or samples than the backend allows.
type TooLargeError struct {
	// Cause is the answer of the backend, which can be very long.
	Cause error
	// Unexplained is set when the backend refused the query without a reason, so that it
	// was too large is only the most likely one.
	Unexplained bool
}

func (e *TooLargeError) Error() string {
	if e.Unexplained {
		return "the metrics backend refused the query without a reason (HTTP 422)"
	}
	return "the query needs more memory than the metrics backend allows"
}

func (e *TooLargeError) Unwrap() error { return e.Cause }

const (
	// mostParts and shortestPart bound how often ReadInParts asks a backend that refuses.
	mostParts    = 32
	shortestPart = time.Hour
	// partStep is the distance of the points in a window, which no part may divide.
	partStep = 5 * time.Minute
)

// ReadInParts calls read for the whole window, and for shorter parts of it after a
// TooLargeError. Each part has the given length and ends at the time before the end of the
// window. Together they cover all of it, so nothing is left out. What is read must be
// combined with the maximum, see PartQuantile. length is that of the parts, 0 at first, and
// the next query continues with it.
func ReadInParts(ctx context.Context, window time.Duration, length *time.Duration, read func(before, length time.Duration) error) error {
	if *length <= 0 || *length > window {
		*length = window
	}
	shortest := max((window/mostParts + partStep - 1).Truncate(partStep), shortestPart)
	for before := time.Duration(0); before < window; {
		part := min(*length, window-before)
		err := read(before, part)
		if err == nil {
			before += part
			continue
		}
		var tooLarge *TooLargeError
		if !errors.As(err, &tooLarge) || ctx.Err() != nil || part <= shortest {
			return err
		}
		half := (part/2 + partStep - 1).Truncate(partStep)
		*length = max(half, shortest)
	}
	return nil
}

// PartQuantile returns the quantile to read in each part, so that the highest result is at
// least the quantile q of the whole window. The same quantile is not enough: it lies
// between two samples, so it can be too low by less than one sample of each part. That is
// more the fewer samples a part has, so the result only counts where there are at least
// samples of them. The other parts need their maximum.
func PartQuantile(q float64, window, length time.Duration) (quantile float64, samples int) {
	if length >= window {
		return q, 0
	}
	// Half is enough for workloads that are down at night.
	samples = int(length / partStep / 2)
	if samples < 2 {
		return 1, 0
	}
	return min(q+1/float64(samples-1), 1), samples
}
