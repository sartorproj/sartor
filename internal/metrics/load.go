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

// LoadStep is the time between two values of a CPU load.
const LoadStep = 5 * time.Minute

// LoadReader is implemented by sources that can add up the CPU usage of a workload. It
// is optional: check for it with a type assertion. A source that asks an older agent can
// also return ErrNotSupported.
type LoadReader interface {
	// GetCPULoad returns the CPU usage in cores of all pods of the workload together, of
	// one container or, if that is empty, of all. There is a value for each LoadStep
	// after start until end, both rounded down to a multiple of it: the average of the
	// step that ends at its time. Steps without samples are left out.
	GetCPULoad(ctx context.Context, namespace string, w Workload, container string, start, end time.Time) ([]TimeSeriesPoint, error)
}

// LoadSteps returns the first and the last time of a load.
func LoadSteps(start, end time.Time) (first, last time.Time, err error) {
	first, last = start.Truncate(LoadStep).Add(LoadStep), end.Truncate(LoadStep)
	switch {
	case first.After(last):
		return first, last, errors.New("the load needs at least one step")
	case last.Sub(first)/LoadStep >= MaxHistoryPoints:
		return first, last, errors.New("the load has too many steps")
	}
	return first, last, nil
}
