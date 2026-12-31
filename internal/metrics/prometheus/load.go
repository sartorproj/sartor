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

package prometheus

import (
	"context"
	"fmt"
	"time"

	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.LoadReader = (*Client)(nil)

// GetCPULoad implements metrics.LoadReader.
func (c *Client) GetCPULoad(ctx context.Context, namespace string, w Workload, container string, start, end time.Time) ([]TimeSeriesPoint, error) {
	first, last, err := metrics.LoadSteps(start, end)
	if err != nil {
		return nil, err
	}
	if err := ValidateQueryTarget(namespace, w, container); err != nil {
		return nil, err
	}
	sel, err := c.newSelector(ctx, namespace, w)
	if err != nil {
		return nil, err
	}
	containers := containerMatchers
	if container != "" {
		containers = []string{"container=" + promString(container)}
	}
	// Two scrapes of the same container count once.
	query := fmt.Sprintf(`sum(max by (namespace, pod, container) (%s))`,
		sel.scope(fmt.Sprintf(`rate(container_cpu_usage_seconds_total{%s}[5m])`, sel.matchers(containers...))))
	matrix, err := c.rangeMatrix(ctx, query, promv1.Range{Start: first, End: last, Step: metrics.LoadStep})
	if err != nil {
		return nil, fmt.Errorf("failed to query the CPU load: %w", err)
	}
	var out []TimeSeriesPoint
	for _, series := range matrix {
		for _, s := range series.Values {
			if v, ok := signalValue(float64(s.Value)); ok {
				out = append(out, TimeSeriesPoint{Timestamp: s.Timestamp.Unix(), Value: v})
			}
		}
	}
	return out, nil
}
