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

package clickhouse

import (
	"context"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.LoadReader = (*Client)(nil)

// GetCPULoad implements metrics.LoadReader.
func (c *Client) GetCPULoad(
	ctx context.Context, namespace string, w metrics.Workload, container string, start, end time.Time,
) ([]metrics.TimeSeriesPoint, error) {
	first, last, err := metrics.LoadSteps(start, end)
	if err != nil {
		return nil, err
	}
	p, err := c.target(namespace, w, container)
	if err != nil {
		return nil, err
	}
	p.setGrid(grid{start: first.Unix(), end: last.Unix(), step: metrics.LoadStep})
	p.setString("container", container)
	rows, err := run[struct {
		TS  number `json:"ts"`
		CPU number `json:"cpu"`
	}](ctx, c, queryCPULoad, p)
	if err != nil {
		return nil, err
	}
	out := make([]metrics.TimeSeriesPoint, 0, len(rows))
	for _, r := range rows {
		if r.TS.valid && r.CPU.valid {
			out = append(out, metrics.TimeSeriesPoint{Timestamp: int64(r.TS.value), Value: r.CPU.value})
		}
	}
	return out, nil
}
