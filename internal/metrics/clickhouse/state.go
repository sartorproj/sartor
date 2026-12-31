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
	"cmp"
	"context"
	"fmt"

	"github.com/prometheus/common/model"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

// GetWorkloadState implements metrics.Source. The presets return what they read
// as series of kube-state-metrics.
func (c *Client) GetWorkloadState(ctx context.Context, namespace string, w metrics.Workload) (*metrics.WorkloadState, error) {
	p, err := c.target(namespace, w, "")
	if err != nil {
		return nil, err
	}
	if !w.ReportsReplicas() {
		return nil, fmt.Errorf("the state of a %s can't be read from metrics", w.Kind)
	}
	p.setInstant(c.now(), lookback)
	rows, err := run[struct {
		Metric string            `json:"metric"`
		Labels map[string]string `json:"labels"`
		Value  number            `json:"value"`
	}](ctx, c, queryWorkloadState, p)
	if err != nil {
		return nil, err
	}
	series := make(model.Vector, 0, len(rows))
	for _, r := range rows {
		if !r.Value.valid {
			continue
		}
		m := model.Metric{model.MetricNameLabel: model.LabelValue(r.Metric)}
		for name, value := range r.Labels {
			m[model.LabelName(name)] = model.LabelValue(value)
		}
		series = append(series, &model.Sample{Metric: m, Value: model.SampleValue(r.Value.value)})
	}
	st, err := prometheus.WorkloadStateOf(w, series)
	if err != nil {
		return nil, fmt.Errorf("%w; see ClickHouse in docs/configuration.md for what the preset %s supports", err, cmp.Or(c.config.Preset, "of the agent"))
	}
	return st, nil
}

// GetLargestNodeMemory implements metrics.Source.
func (c *Client) GetLargestNodeMemory(ctx context.Context, cluster string) (*resource.Quantity, error) {
	if err := metrics.ValidateClusterAttribute(c.config.ClusterAttribute, cluster); err != nil {
		return nil, err
	}
	p := c.workloadParams("", metrics.Workload{Cluster: cluster}, "")
	p.setInstant(c.now(), lookback)
	rows, err := run[struct {
		Value number `json:"value"`
	}](ctx, c, queryNodeMemory, p)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 || rows[0].Value.value <= 0 || rows[0].Value.value > 1<<60 {
		return nil, nil
	}
	return byteQuantity(rows[0].Value), nil
}
